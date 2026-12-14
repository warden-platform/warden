package control

import (
	"crypto/ed25519"
	"encoding/base64"
	"fmt"
	"strings"
	"time"

	"gitee.com/warden-platform/warden/server/internal/config"
	"gitee.com/warden-platform/warden/server/internal/connector"
)

// loadHelperSigningKey resolves the Ed25519 seed used to sign Linux helper
// scope manifests. It is optional at startup so an existing deployment keeps
// serving; while it is unset the control plane issues no manifest, and a host
// running the hardened helper refuses to serve privileged operations until the
// key is configured and the host is reinstalled. That keeps the rollout
// fail-closed on the host without turning a missing secret into a control
// plane outage.
func loadHelperSigningKey() (ed25519.PrivateKey, error) {
	value, err := config.Secret("WARDEN_LINUX_HELPER_SIGNING_KEY")
	if err != nil {
		return nil, err
	}
	if strings.TrimSpace(value) == "" {
		return nil, nil
	}
	seed, err := base64.RawStdEncoding.DecodeString(strings.TrimSpace(value))
	if err != nil {
		return nil, fmt.Errorf("WARDEN_LINUX_HELPER_SIGNING_KEY is not base64: %w", err)
	}
	if len(seed) != ed25519.SeedSize {
		return nil, fmt.Errorf("WARDEN_LINUX_HELPER_SIGNING_KEY must decode to %d bytes, got %d", ed25519.SeedSize, len(seed))
	}
	return ed25519.NewKeyFromSeed(seed), nil
}

// helperPublicKey renders the verification key install.sh pins on the host.
func (h *Handler) helperPublicKey() string {
	if len(h.helperSigningKey) != ed25519.PrivateKeySize {
		return ""
	}
	public, ok := h.helperSigningKey.Public().(ed25519.PublicKey)
	if !ok {
		return ""
	}
	return base64.RawStdEncoding.EncodeToString(public)
}

// signedHelperScope builds and signs the manifest for one Linux pairing. It
// returns nil when signing is not configured, which the hardened helper treats
// as "no usable scope" and therefore refuses privileged work.
func (h *Handler) signedHelperScope(connectorID, machineID string, services, containers []string) (*connector.SignedHelperScope, error) {
	if len(h.helperSigningKey) != ed25519.PrivateKeySize {
		return nil, nil
	}
	if connectorID == "" || machineID == "" {
		return nil, nil
	}
	now := time.Now().UTC()
	scope := connector.HelperScope{
		Version:           connector.HelperScopeVersion,
		ConnectorID:       connectorID,
		MachineID:         machineID,
		AllowedServices:   services,
		AllowedContainers: containers,
		IssuedAt:          now,
		ExpiresAt:         now.Add(connector.HelperScopeTTL),
	}
	signed, err := connector.SignHelperScope(h.helperSigningKey, scope)
	if err != nil {
		return nil, err
	}
	return &signed, nil
}
