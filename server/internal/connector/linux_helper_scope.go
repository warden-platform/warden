package connector

import (
	"crypto/ed25519"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"sort"
	"time"
)

// HelperScopeTTL bounds how long a control-plane signed scope manifest stays
// usable. The Connector re-polls the pairing every second, so a healthy host
// always holds a fresh manifest; the short TTL is what makes a scope reduction
// or a revoked pairing take effect on the host without a reinstall.
const HelperScopeTTL = 10 * time.Minute

// helperScopeClockSkew tolerates small clock differences between the control
// plane and the host when validating issuedAt.
const helperScopeClockSkew = 5 * time.Minute

// HelperScopeVersion is the manifest schema version. The Helper refuses any
// other version so a future format cannot be downgraded into.
const HelperScopeVersion = 1

// HelperScope is the authoritative allowlist the control plane signs for one
// Linux host. The Helper enforces it for every privileged operation, so a
// compromised Connector cannot widen its own reach: it has no signing key and
// cannot mint a manifest, and an expired one is rejected.
type HelperScope struct {
	Version           int       `json:"version"`
	ConnectorID       string    `json:"connectorId"`
	MachineID         string    `json:"machineId"`
	AllowedServices   []string  `json:"allowedServices"`
	AllowedContainers []string  `json:"allowedContainers"`
	IssuedAt          time.Time `json:"issuedAt"`
	ExpiresAt         time.Time `json:"expiresAt"`
}

// SignedHelperScope carries the manifest as opaque bytes plus a detached
// Ed25519 signature. Signing the exact payload bytes avoids any canonical JSON
// ambiguity between signer and verifier.
type SignedHelperScope struct {
	Payload   string `json:"payload"`
	Signature string `json:"signature"`
}

// SignHelperScope serializes and signs a scope manifest.
func SignHelperScope(key ed25519.PrivateKey, scope HelperScope) (SignedHelperScope, error) {
	if len(key) != ed25519.PrivateKeySize {
		return SignedHelperScope{}, fmt.Errorf("invalid helper signing key")
	}
	scope.Version = HelperScopeVersion
	scope.AllowedServices = normalizedScope(scope.AllowedServices)
	scope.AllowedContainers = normalizedScope(scope.AllowedContainers)
	payload, err := json.Marshal(scope)
	if err != nil {
		return SignedHelperScope{}, err
	}
	return SignedHelperScope{
		Payload:   base64.RawStdEncoding.EncodeToString(payload),
		Signature: base64.RawStdEncoding.EncodeToString(ed25519.Sign(key, payload)),
	}, nil
}

// VerifyHelperScope checks the signature, the schema version, the host binding
// and the validity window. It returns the manifest only when every check
// passes; callers must treat any error as "no usable scope".
func VerifyHelperScope(publicKey ed25519.PublicKey, signed SignedHelperScope, machineID string, now time.Time) (*HelperScope, error) {
	if len(publicKey) != ed25519.PublicKeySize {
		return nil, fmt.Errorf("helper public key is not configured")
	}
	payload, err := base64.RawStdEncoding.DecodeString(signed.Payload)
	if err != nil {
		return nil, fmt.Errorf("malformed scope payload")
	}
	signature, err := base64.RawStdEncoding.DecodeString(signed.Signature)
	if err != nil || len(signature) != ed25519.SignatureSize {
		return nil, fmt.Errorf("malformed scope signature")
	}
	if !ed25519.Verify(publicKey, payload, signature) {
		return nil, fmt.Errorf("scope signature does not verify")
	}
	var scope HelperScope
	if err := json.Unmarshal(payload, &scope); err != nil {
		return nil, fmt.Errorf("malformed scope manifest")
	}
	if scope.Version != HelperScopeVersion {
		return nil, fmt.Errorf("unsupported scope version %d", scope.Version)
	}
	if scope.MachineID == "" || scope.MachineID != machineID {
		return nil, fmt.Errorf("scope manifest is bound to a different host")
	}
	if scope.ExpiresAt.IsZero() || !now.Before(scope.ExpiresAt) {
		return nil, fmt.Errorf("scope manifest expired at %s", scope.ExpiresAt.UTC().Format(time.RFC3339))
	}
	if scope.IssuedAt.After(now.Add(helperScopeClockSkew)) {
		return nil, fmt.Errorf("scope manifest is issued in the future")
	}
	scope.AllowedServices = normalizedScope(scope.AllowedServices)
	scope.AllowedContainers = normalizedScope(scope.AllowedContainers)
	return &scope, nil
}

// AllowsService reports whether the manifest authorizes a systemd unit.
func (s *HelperScope) AllowsService(unit string) bool {
	if s == nil {
		return false
	}
	for _, allowed := range s.AllowedServices {
		if allowed == unit {
			return true
		}
	}
	return false
}

// AllowsContainer reports whether the manifest authorizes a container ID.
func (s *HelperScope) AllowsContainer(id string) bool {
	if s == nil {
		return false
	}
	for _, allowed := range s.AllowedContainers {
		if allowed == id {
			return true
		}
	}
	return false
}

// normalizedScope drops empty and duplicate entries and sorts the result so
// the signed bytes are stable for an unchanged scope.
func normalizedScope(values []string) []string {
	seen := make(map[string]struct{}, len(values))
	result := make([]string, 0, len(values))
	for _, value := range values {
		if value == "" {
			continue
		}
		if _, ok := seen[value]; ok {
			continue
		}
		seen[value] = struct{}{}
		result = append(result, value)
	}
	sort.Strings(result)
	return result
}
