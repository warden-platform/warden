package connector

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/json"
	"net"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"
)

const helperTestMachineID = "machine-a"

// helperTestFixture pairs a verification key with its signing key so tests can
// mint manifests the helper under test will accept.
type helperTestFixture struct {
	config  LinuxHelperConfig
	private ed25519.PrivateKey
}

func newHelperTestFixture(t *testing.T, machineID string) helperTestFixture {
	t.Helper()
	public, private, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	return helperTestFixture{
		config:  LinuxHelperConfig{PublicKey: public, AllowedUID: 997, MachineID: machineID},
		private: private,
	}
}

func (f helperTestFixture) sign(t *testing.T, scope HelperScope) *SignedHelperScope {
	t.Helper()
	signed, err := SignHelperScope(f.private, scope)
	if err != nil {
		t.Fatal(err)
	}
	return &signed
}

func (f helperTestFixture) validScope(services, containers []string) HelperScope {
	now := time.Now().UTC()
	return HelperScope{
		ConnectorID:       "connector-a",
		MachineID:         f.config.MachineID,
		AllowedServices:   services,
		AllowedContainers: containers,
		IssuedAt:          now,
		ExpiresAt:         now.Add(HelperScopeTTL),
	}
}

// stubHelperCommand replaces the privileged command runner and records calls.
func stubHelperCommand(t *testing.T, output string) *[]string {
	t.Helper()
	original := helperCommand
	calls := make([]string, 0, 4)
	helperCommand = func(_ context.Context, name string, args ...string) (string, error) {
		calls = append(calls, name+" "+strings.Join(args, " "))
		return output, nil
	}
	t.Cleanup(func() { helperCommand = original })
	return &calls
}

func TestHelperRefusesPrivilegedWorkWithoutSignedScope(t *testing.T) {
	fixture := newHelperTestFixture(t, helperTestMachineID)
	calls := stubHelperCommand(t, "")
	containerID := strings.Repeat("a", 64)

	for _, request := range []HelperRequest{
		{Action: "systemd.service.restart", Unit: "api.service"},
		{Action: "systemd.service.stop", Unit: "api.service"},
		{Action: "docker.container.restart", Container: containerID},
		{Action: "docker.container.inspect", Container: containerID},
		{Action: "docker.container.logs", Container: containerID},
	} {
		if _, err := executeHelperRequest(context.Background(), fixture.config, request); err == nil {
			t.Fatalf("privileged request without a signed scope was accepted: %#v", request)
		} else if !strings.Contains(err.Error(), "scope rejected") {
			t.Fatalf("unexpected error for %#v: %v", request, err)
		}
	}
	if len(*calls) != 0 {
		t.Fatalf("helper executed commands without a scope: %v", *calls)
	}
}

func TestHelperRefusesScopeThatIsExpiredForgedOrForAnotherHost(t *testing.T) {
	fixture := newHelperTestFixture(t, helperTestMachineID)
	calls := stubHelperCommand(t, "")
	containerID := strings.Repeat("a", 64)

	expired := fixture.validScope([]string{"api.service"}, []string{containerID})
	expired.IssuedAt = time.Now().UTC().Add(-2 * HelperScopeTTL)
	expired.ExpiresAt = time.Now().UTC().Add(-time.Minute)

	otherHost := fixture.validScope([]string{"api.service"}, []string{containerID})
	otherHost.MachineID = "machine-b"

	_, attackerKey, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	forged, err := SignHelperScope(attackerKey, fixture.validScope([]string{"api.service"}, []string{containerID}))
	if err != nil {
		t.Fatal(err)
	}

	for name, scope := range map[string]*SignedHelperScope{
		"expired":   fixture.sign(t, expired),
		"otherHost": fixture.sign(t, otherHost),
		"forged":    &forged,
	} {
		request := HelperRequest{Action: "systemd.service.restart", Unit: "api.service", Scope: scope}
		if _, err := executeHelperRequest(context.Background(), fixture.config, request); err == nil {
			t.Fatalf("%s scope was accepted", name)
		}
	}
	if len(*calls) != 0 {
		t.Fatalf("helper executed commands for a rejected scope: %v", *calls)
	}
}

func TestHelperRefusesTargetOutsideSignedScope(t *testing.T) {
	fixture := newHelperTestFixture(t, helperTestMachineID)
	calls := stubHelperCommand(t, "")
	allowedContainer := strings.Repeat("a", 64)
	scope := fixture.sign(t, fixture.validScope([]string{"api.service"}, []string{allowedContainer}))

	for _, request := range []HelperRequest{
		{Action: "systemd.service.restart", Unit: "other.service", Scope: scope},
		{Action: "docker.container.stop", Container: strings.Repeat("b", 64), Scope: scope},
	} {
		if _, err := executeHelperRequest(context.Background(), fixture.config, request); err == nil {
			t.Fatalf("out-of-scope target was accepted: %#v", request)
		} else if !strings.Contains(err.Error(), "outside the signed scope") {
			t.Fatalf("unexpected error for %#v: %v", request, err)
		}
	}
	if len(*calls) != 0 {
		t.Fatalf("helper executed commands for an out-of-scope target: %v", *calls)
	}
}

func TestHelperExecutesTargetInsideSignedScope(t *testing.T) {
	fixture := newHelperTestFixture(t, helperTestMachineID)
	calls := stubHelperCommand(t, "Id=api.service\nLoadState=loaded\n")
	containerID := strings.Repeat("a", 64)
	scope := fixture.sign(t, fixture.validScope([]string{"api.service"}, []string{containerID}))

	if _, err := executeHelperRequest(context.Background(), fixture.config,
		HelperRequest{Action: "systemd.service.restart", Unit: "api.service", Scope: scope}); err != nil {
		t.Fatalf("in-scope systemd request was refused: %v", err)
	}
	if len(*calls) == 0 || !strings.HasPrefix((*calls)[0], "systemctl restart") {
		t.Fatalf("helper did not run the lifecycle command: %v", *calls)
	}
}

func TestHelperFiltersContainerListToSignedScope(t *testing.T) {
	fixture := newHelperTestFixture(t, helperTestMachineID)
	allowed := strings.Repeat("a", 64)
	denied := strings.Repeat("b", 64)
	listOutput := `{"ID":"` + allowed + `","Names":"/api"}` + "\n" + `{"ID":"` + denied + `","Names":"/db"}`
	stubHelperCommand(t, listOutput)

	// Without a scope the helper returns everything, which is what initial
	// pairing discovery needs before any manifest exists.
	result, err := executeHelperRequest(context.Background(), fixture.config, HelperRequest{Action: "docker.container.list"})
	if err != nil {
		t.Fatal(err)
	}
	if len(result["containers"].([]map[string]any)) != 2 {
		t.Fatalf("unscoped list should be unfiltered: %#v", result)
	}

	scope := fixture.sign(t, fixture.validScope(nil, []string{allowed}))
	result, err = executeHelperRequest(context.Background(), fixture.config,
		HelperRequest{Action: "docker.container.list", Scope: scope})
	if err != nil {
		t.Fatal(err)
	}
	containers := result["containers"].([]map[string]any)
	if len(containers) != 1 || containers[0]["ID"] != allowed {
		t.Fatalf("scoped list leaked a container outside the scope: %#v", containers)
	}
}

func TestHelperRefusesToServeWithoutPinnedKeyCallerOrHost(t *testing.T) {
	public, _, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	for name, config := range map[string]LinuxHelperConfig{
		"noKey":    {Socket: filepath.Join(t.TempDir(), "helper.sock"), AllowedUID: 997, MachineID: "m"},
		"noCaller": {Socket: filepath.Join(t.TempDir(), "helper.sock"), PublicKey: public, MachineID: "m"},
		"noHost":   {Socket: filepath.Join(t.TempDir(), "helper.sock"), PublicKey: public, AllowedUID: 997},
	} {
		if err := ServeLinuxHelperWithConfig(context.Background(), config); err == nil {
			t.Fatalf("helper served with %s", name)
		}
	}
}

func TestHelperRejectsCallerThatIsNotThePinnedConnector(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("SO_PEERCRED caller verification only exists on Linux")
	}
	if os.Getuid() == 0 {
		t.Skip("running as root; the pinned non-root uid cannot be simulated")
	}
	fixture := newHelperTestFixture(t, helperTestMachineID)
	socket := filepath.Join(t.TempDir(), "helper.sock")
	fixture.config.Socket = socket
	// The test process uid is never the pinned connector uid, so every
	// connection must be refused before the request body is even read.
	fixture.config.AllowedUID = uint32(os.Getuid() + 1)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- ServeLinuxHelperWithConfig(ctx, fixture.config) }()
	waitForSocket(t, socket)

	connection, err := net.Dial("unix", socket)
	if err != nil {
		t.Fatal(err)
	}
	defer connection.Close()
	_ = connection.SetDeadline(time.Now().Add(5 * time.Second))
	var response HelperResponse
	if err := json.NewDecoder(connection).Decode(&response); err != nil {
		t.Fatal(err)
	}
	if response.Error == "" || !strings.Contains(response.Error, "not authorized") {
		t.Fatalf("unauthorized caller got %#v", response)
	}
}

func waitForSocket(t *testing.T, socket string) {
	t.Helper()
	for attempt := 0; attempt < 100; attempt++ {
		if _, err := os.Stat(socket); err == nil {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatalf("helper socket %s never appeared", socket)
}
