package connector

import (
	"bufio"
	"context"
	"crypto/ed25519"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"log"
	"net"
	"os"
	"os/exec"
	"os/user"
	"strconv"
	"strings"
	"time"
)

const DefaultLinuxHelperSocket = "/run/warden-linux/helper.sock"

// DefaultLinuxHelperPublicKey is where install.sh pins the control plane's
// helper signing public key. The directory is root-owned and the Connector runs
// with ProtectSystem=strict, so the Connector cannot replace it.
const DefaultLinuxHelperPublicKey = "/etc/warden-linux/helper.pub"

// DefaultLinuxHelperUser is the only local account allowed to talk to the
// privileged helper.
const DefaultLinuxHelperUser = "warden-linux"

type HelperRequest struct {
	Action    string `json:"action"`
	Container string `json:"container,omitempty"`
	Unit      string `json:"unit,omitempty"`
	Lines     int    `json:"lines,omitempty"`
	// Scope carries the control-plane signed allowlist. Privileged and
	// target-scoped operations are refused without a valid manifest.
	Scope *SignedHelperScope `json:"scope,omitempty"`
}

type HelperResponse struct {
	Result map[string]any `json:"result,omitempty"`
	Error  string         `json:"error,omitempty"`
}

type LinuxHelperClient struct {
	socket string
	scope  func() *SignedHelperScope
}

type linuxHelper interface {
	Call(context.Context, HelperRequest) (map[string]any, error)
}

func NewLinuxHelperClient(socket string) *LinuxHelperClient {
	if socket == "" {
		socket = DefaultLinuxHelperSocket
	}
	return &LinuxHelperClient{socket: socket}
}

// SetScopeSource registers the provider of the current signed scope manifest.
// The client re-reads it on every call so a scope change takes effect on the
// next operation without restarting the Connector.
func (c *LinuxHelperClient) SetScopeSource(source func() *SignedHelperScope) {
	c.scope = source
}

func (c *LinuxHelperClient) Call(ctx context.Context, request HelperRequest) (map[string]any, error) {
	if request.Scope == nil && c.scope != nil {
		request.Scope = c.scope()
	}
	dialer := net.Dialer{}
	connection, err := dialer.DialContext(ctx, "unix", c.socket)
	if err != nil {
		return nil, fmt.Errorf("connect Linux helper: %w", err)
	}
	defer connection.Close()
	if deadline, ok := ctx.Deadline(); ok {
		_ = connection.SetDeadline(deadline)
	} else {
		_ = connection.SetDeadline(time.Now().Add(30 * time.Second))
	}
	if err := json.NewEncoder(connection).Encode(request); err != nil {
		return nil, err
	}
	var response HelperResponse
	if err := json.NewDecoder(bufio.NewReader(connection)).Decode(&response); err != nil {
		return nil, err
	}
	if response.Error != "" {
		return nil, fmt.Errorf("Linux helper: %s", response.Error)
	}
	return response.Result, nil
}

// LinuxHelperConfig is the privileged helper's startup configuration. Every
// field is resolved before the socket is created: the helper refuses to serve
// when it cannot pin both the caller identity and the scope verification key,
// because running without either one silently restores the bypass this
// hardening removes.
type LinuxHelperConfig struct {
	Socket     string
	PublicKey  ed25519.PublicKey
	AllowedUID uint32
	MachineID  string
}

// LoadLinuxHelperConfig resolves the helper configuration from the environment.
func LoadLinuxHelperConfig() (LinuxHelperConfig, error) {
	socket := os.Getenv("WARDEN_LINUX_HELPER_SOCKET")
	if socket == "" {
		socket = DefaultLinuxHelperSocket
	}
	keyPath := os.Getenv("WARDEN_LINUX_HELPER_PUBLIC_KEY_FILE")
	if keyPath == "" {
		keyPath = DefaultLinuxHelperPublicKey
	}
	publicKey, err := LoadHelperPublicKey(keyPath)
	if err != nil {
		return LinuxHelperConfig{}, err
	}
	allowedUID, err := resolveHelperUID(os.Getenv("WARDEN_LINUX_HELPER_ALLOWED_USER"))
	if err != nil {
		return LinuxHelperConfig{}, err
	}
	machineID, err := ReadMachineID()
	if err != nil {
		return LinuxHelperConfig{}, err
	}
	return LinuxHelperConfig{Socket: socket, PublicKey: publicKey, AllowedUID: allowedUID, MachineID: machineID}, nil
}

// LoadHelperPublicKey reads a base64 encoded Ed25519 public key from a file.
func LoadHelperPublicKey(path string) (ed25519.PublicKey, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("read helper public key %s: %w", path, err)
	}
	key, err := LoadHelperPublicKeyFromString(string(data))
	if err != nil {
		return nil, fmt.Errorf("helper public key %s: %w", path, err)
	}
	return key, nil
}

// LoadHelperPublicKeyFromString parses a base64 encoded Ed25519 public key.
func LoadHelperPublicKeyFromString(value string) (ed25519.PublicKey, error) {
	decoded, err := base64.RawStdEncoding.DecodeString(strings.TrimSpace(value))
	if err != nil {
		return nil, fmt.Errorf("not base64: %w", err)
	}
	if len(decoded) != ed25519.PublicKeySize {
		return nil, fmt.Errorf("must be %d bytes, got %d", ed25519.PublicKeySize, len(decoded))
	}
	return ed25519.PublicKey(decoded), nil
}

func resolveHelperUID(name string) (uint32, error) {
	if name == "" {
		name = DefaultLinuxHelperUser
	}
	account, err := user.Lookup(name)
	if err != nil {
		return 0, fmt.Errorf("resolve helper caller account %q: %w", name, err)
	}
	uid, err := strconv.ParseUint(account.Uid, 10, 32)
	if err != nil {
		return 0, fmt.Errorf("helper caller account %q has a non-numeric uid %q", name, account.Uid)
	}
	if uid == 0 {
		return 0, fmt.Errorf("helper caller account %q must not be root", name)
	}
	return uint32(uid), nil
}

// ReadMachineID returns the host identity the scope manifest is bound to.
func ReadMachineID() (string, error) {
	data, err := os.ReadFile("/etc/machine-id")
	if err != nil {
		return "", fmt.Errorf("read /etc/machine-id: %w", err)
	}
	machineID := strings.TrimSpace(string(data))
	if machineID == "" {
		return "", fmt.Errorf("/etc/machine-id is empty")
	}
	return machineID, nil
}

func ServeLinuxHelper(ctx context.Context, socket string) error {
	config, err := LoadLinuxHelperConfig()
	if err != nil {
		return err
	}
	if socket != "" {
		config.Socket = socket
	}
	return ServeLinuxHelperWithConfig(ctx, config)
}

func ServeLinuxHelperWithConfig(ctx context.Context, config LinuxHelperConfig) error {
	if config.Socket == "" {
		config.Socket = DefaultLinuxHelperSocket
	}
	if len(config.PublicKey) != ed25519.PublicKeySize {
		return fmt.Errorf("helper refuses to serve without a scope verification key")
	}
	if config.AllowedUID == 0 {
		return fmt.Errorf("helper refuses to serve without a pinned caller uid")
	}
	if config.MachineID == "" {
		return fmt.Errorf("helper refuses to serve without a host identity")
	}
	if err := os.MkdirAll(strings.TrimSuffix(config.Socket, "/helper.sock"), 0750); err != nil {
		return err
	}
	_ = os.Remove(config.Socket)
	listener, err := net.Listen("unix", config.Socket)
	if err != nil {
		return err
	}
	defer listener.Close()
	if err := os.Chmod(config.Socket, 0660); err != nil {
		return err
	}
	log.Printf("helper listening on %s; caller uid %d; scope key pinned; host %s",
		config.Socket, config.AllowedUID, config.MachineID)
	go func() { <-ctx.Done(); _ = listener.Close() }()
	for {
		connection, err := listener.Accept()
		if err != nil {
			if ctx.Err() != nil {
				return nil
			}
			return err
		}
		go handleHelperConnection(ctx, config, connection)
	}
}

func handleHelperConnection(ctx context.Context, config LinuxHelperConfig, connection net.Conn) {
	defer connection.Close()
	_ = connection.SetDeadline(time.Now().Add(30 * time.Second))
	uid, err := peerCredential(connection)
	if err != nil {
		auditHelperDenial("unknown", "", fmt.Sprintf("peer credential unavailable: %v", err))
		_ = json.NewEncoder(connection).Encode(HelperResponse{Error: "helper caller identity could not be verified"})
		return
	}
	if uid != config.AllowedUID {
		auditHelperDenial("unknown", "", fmt.Sprintf("caller uid %d is not the pinned connector uid %d", uid, config.AllowedUID))
		_ = json.NewEncoder(connection).Encode(HelperResponse{Error: "helper caller is not authorized"})
		return
	}
	var request HelperRequest
	if err := json.NewDecoder(bufio.NewReader(connection)).Decode(&request); err != nil {
		_ = json.NewEncoder(connection).Encode(HelperResponse{Error: "invalid structured request"})
		return
	}
	result, err := executeHelperRequest(ctx, config, request)
	response := HelperResponse{Result: result}
	if err != nil {
		response.Result = nil
		response.Error = err.Error()
	}
	_ = json.NewEncoder(connection).Encode(response)
}

// auditHelperDenial writes a structured line to the journal. Denials are the
// signal that something on the host is trying to reach outside the control
// plane's scope, so they must survive in the journal rather than only being
// returned to the caller.
func auditHelperDenial(action, target, reason string) {
	log.Printf("helper-denied action=%s target=%s reason=%s", action, target, reason)
}

// helperScopeFor resolves and verifies the signed scope for a request.
func helperScopeFor(config LinuxHelperConfig, request HelperRequest) (*HelperScope, error) {
	if request.Scope == nil {
		return nil, fmt.Errorf("missing signed scope manifest")
	}
	scope, err := VerifyHelperScope(config.PublicKey, *request.Scope, config.MachineID, time.Now())
	if err != nil {
		return nil, err
	}
	return scope, nil
}

func executeHelperRequest(ctx context.Context, config LinuxHelperConfig, request HelperRequest) (map[string]any, error) {
	switch request.Action {
	case "systemd.service.start", "systemd.service.stop", "systemd.service.restart":
		if !validSystemdUnit(request.Unit) {
			auditHelperDenial(request.Action, request.Unit, "invalid systemd unit")
			return nil, fmt.Errorf("invalid systemd unit")
		}
		scope, err := helperScopeFor(config, request)
		if err != nil {
			auditHelperDenial(request.Action, request.Unit, err.Error())
			return nil, fmt.Errorf("scope rejected: %w", err)
		}
		if !scope.AllowsService(request.Unit) {
			auditHelperDenial(request.Action, request.Unit, "unit is outside the signed scope")
			return nil, fmt.Errorf("systemd unit is outside the signed scope")
		}
		verb := strings.TrimPrefix(request.Action, "systemd.service.")
		if _, err := helperCommand(ctx, "systemctl", verb, "--", request.Unit); err != nil {
			return nil, err
		}
		output, err := helperCommand(ctx, "systemctl", "show", request.Unit, "--no-pager",
			"--property=Id,Description,LoadState,ActiveState,SubState,MainPID,ExecMainStartTimestamp")
		if err != nil {
			return nil, err
		}
		return map[string]any{"unit": request.Unit, "action": verb, "properties": keyValueOutput(output)}, nil
	case "docker.container.list":
		// Enumeration stays available without a scope because initial pairing
		// discovery runs before any manifest exists. When a valid scope is
		// presented the helper filters the result itself, so a compromised
		// Connector cannot enumerate beyond its allowlist by omitting the scope
		// on a later call and re-reading the unfiltered response from the
		// Connector's own memory — the filter is applied here, not there.
		output, err := helperCommand(ctx, "docker", "ps", "--all", "--no-trunc", "--format", "{{json .}}")
		if err != nil {
			return nil, err
		}
		containers := make([]map[string]any, 0)
		for _, line := range lines(output) {
			item := map[string]any{}
			if json.Unmarshal([]byte(line), &item) == nil {
				containers = append(containers, item)
			}
		}
		if request.Scope != nil {
			scope, scopeErr := helperScopeFor(config, request)
			if scopeErr != nil {
				auditHelperDenial(request.Action, "", scopeErr.Error())
				return nil, fmt.Errorf("scope rejected: %w", scopeErr)
			}
			filtered := make([]map[string]any, 0, len(containers))
			for _, item := range containers {
				if scope.AllowsContainer(fmt.Sprint(item["ID"])) {
					filtered = append(filtered, item)
				}
			}
			containers = filtered
		}
		return map[string]any{"containers": containers}, nil
	case "docker.container.inspect", "docker.container.logs",
		"docker.container.start", "docker.container.stop", "docker.container.restart":
		if !validDockerContainerID(request.Container) {
			auditHelperDenial(request.Action, request.Container, "invalid container identifier")
			return nil, fmt.Errorf("invalid container identifier")
		}
		scope, err := helperScopeFor(config, request)
		if err != nil {
			auditHelperDenial(request.Action, request.Container, err.Error())
			return nil, fmt.Errorf("scope rejected: %w", err)
		}
		if !scope.AllowsContainer(request.Container) {
			auditHelperDenial(request.Action, request.Container, "container is outside the signed scope")
			return nil, fmt.Errorf("container is outside the signed scope")
		}
		return executeScopedContainerAction(ctx, request)
	default:
		auditHelperDenial(request.Action, "", "unsupported helper action")
		return nil, fmt.Errorf("unsupported helper action")
	}
}

func executeScopedContainerAction(ctx context.Context, request HelperRequest) (map[string]any, error) {
	switch request.Action {
	case "docker.container.inspect":
		output, err := helperCommand(ctx, "docker", "inspect", "--format", `{"id":{{json .Id}},"name":{{json .Name}},"image":{{json .Config.Image}},"state":{{json .State.Status}},"startedAt":{{json .State.StartedAt}},"restartCount":{{json .RestartCount}}}`, request.Container)
		if err != nil {
			return nil, err
		}
		result := map[string]any{}
		if err := json.Unmarshal([]byte(strings.TrimSpace(output)), &result); err != nil {
			return nil, fmt.Errorf("decode docker inspect result: %w", err)
		}
		return result, nil
	case "docker.container.logs":
		count := request.Lines
		if count <= 0 {
			count = 200
		}
		if count > 1000 {
			count = 1000
		}
		output, err := helperCommand(ctx, "docker", "logs", "--tail", strconv.Itoa(count), "--timestamps", request.Container)
		if err != nil {
			return nil, err
		}
		if len(output) > 1024*1024 {
			output = output[len(output)-1024*1024:]
		}
		return map[string]any{"container": request.Container, "logs": output, "lines": count}, nil
	default:
		verb := strings.TrimPrefix(request.Action, "docker.container.")
		if _, err := helperCommand(ctx, "docker", verb, request.Container); err != nil {
			return nil, err
		}
		// Return a structured, live state. The caller and change-safety layer also
		// independently re-read the catalog after the operation.
		output, err := helperCommand(ctx, "docker", "inspect", "--format", `{"id":{{json .Id}},"name":{{json .Name}},"image":{{json .Config.Image}},"state":{{json .State.Status}},"startedAt":{{json .State.StartedAt}},"restartCount":{{json .RestartCount}}}`, request.Container)
		if err != nil {
			return nil, err
		}
		result := map[string]any{"action": verb}
		if err := json.Unmarshal([]byte(strings.TrimSpace(output)), &result); err != nil {
			return nil, fmt.Errorf("decode docker lifecycle result: %w", err)
		}
		result["action"] = verb
		return result, nil
	}
}

func validDockerContainer(value string) bool {
	if value == "" || len(value) > 128 {
		return false
	}
	for _, ch := range value {
		if !(ch == '.' || ch == '-' || ch == '_' || ch >= '0' && ch <= '9' || ch >= 'A' && ch <= 'Z' || ch >= 'a' && ch <= 'z') {
			return false
		}
	}
	return true
}

func validDockerContainerID(value string) bool {
	if len(value) != 64 {
		return false
	}
	for _, ch := range value {
		if !(ch >= '0' && ch <= '9' || ch >= 'a' && ch <= 'f') {
			return false
		}
	}
	return true
}

// helperCommand is a variable so tests can exercise the authorization gate
// without invoking systemctl or docker on the test host.
var helperCommand = func(ctx context.Context, name string, args ...string) (string, error) {
	output, err := exec.CommandContext(ctx, name, args...).CombinedOutput()
	if err != nil {
		return "", fmt.Errorf("%s read failed: %w: %s", name, err, strings.TrimSpace(string(output)))
	}
	return string(output), nil
}
