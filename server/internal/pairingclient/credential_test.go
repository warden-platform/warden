package pairingclient

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

var errNetwork = errors.New("dial tcp: connection refused")

func TestNeedsRotation(t *testing.T) {
	now := time.Date(2026, 12, 14, 0, 0, 0, 0, time.UTC)
	cases := []struct {
		name       string
		credential Credential
		want       bool
	}{
		{"no token yet", Credential{}, true},
		{"bootstrap compat without expiry", Credential{Token: "bootstrap"}, false},
		{"fresh 30d credential", Credential{Token: "woc_a", IssuedAt: now, ExpiresAt: now.Add(30 * 24 * time.Hour)}, false},
		{"30d credential inside 24h window", Credential{Token: "woc_a", IssuedAt: now.Add(-29 * 24 * time.Hour), ExpiresAt: now.Add(20 * time.Hour)}, true},
		{"already expired", Credential{Token: "woc_a", IssuedAt: now.Add(-31 * 24 * time.Hour), ExpiresAt: now.Add(-time.Hour)}, true},
		// 1 小时 TTL：窗口必须收缩到寿命的 1/5，否则一上线就进入每次轮询都换发的循环。
		{"1h credential with 50m left", Credential{Token: "woc_a", IssuedAt: now.Add(-10 * time.Minute), ExpiresAt: now.Add(50 * time.Minute)}, false},
		{"1h credential with 10m left", Credential{Token: "woc_a", IssuedAt: now.Add(-50 * time.Minute), ExpiresAt: now.Add(10 * time.Minute)}, true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := NeedsRotation(tc.credential, now); got != tc.want {
				t.Fatalf("NeedsRotation = %v, want %v", got, tc.want)
			}
		})
	}
}

func TestExchangeReturnsCredential(t *testing.T) {
	issuedAt := time.Now().UTC().Truncate(time.Second)
	expiresAt := issuedAt.Add(30 * 24 * time.Hour)
	var gotAuth, gotPath string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotAuth = r.Header.Get("Authorization")
		gotPath = r.URL.Path
		_ = json.NewEncoder(w).Encode(map[string]any{
			"credentialId": "cred-1", "credentialToken": "woc_token", "tokenPrefix": "woc_token",
			"taskSigningKey": "c2lnbmluZy1rZXk=", "issuedAt": issuedAt, "expiresAt": expiresAt,
		})
	}))
	defer server.Close()

	result, err := Exchange(context.Background(), server.Client(), server.URL, "pairing-1", "bootstrap-token")
	if err != nil {
		t.Fatal(err)
	}
	if gotAuth != "Bearer bootstrap-token" {
		t.Fatalf("authorization header = %q", gotAuth)
	}
	if gotPath != "/api/v1/operator/pairings/pairing-1/credentials" {
		t.Fatalf("request path = %q", gotPath)
	}
	if result.CredentialToken != "woc_token" || result.TaskSigningKey == "" {
		t.Fatalf("unexpected exchange result: %+v", result)
	}
	credential := result.Credential()
	if credential.Token != "woc_token" || !credential.ExpiresAt.Equal(expiresAt) {
		t.Fatalf("unexpected credential: %+v", credential)
	}
}

func TestExchangeClassifiesControlPlaneErrors(t *testing.T) {
	cases := []struct {
		name         string
		status       int
		code         string
		unsupported  bool
		retired      bool
		unauthorized bool
		rateLimited  bool
	}{
		{name: "old control plane", status: http.StatusNotFound, unsupported: true},
		{name: "method not allowed", status: http.StatusMethodNotAllowed, unsupported: true},
		{name: "retired bootstrap", status: http.StatusForbidden, code: "BOOTSTRAP_TOKEN_RETIRED", retired: true},
		{name: "invalid credential", status: http.StatusUnauthorized, code: "INVALID_PAIRING_TOKEN", unauthorized: true},
		{name: "rate limited", status: http.StatusTooManyRequests, code: "PAIRING_RATE_LIMITED", rateLimited: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.WriteHeader(tc.status)
				_ = json.NewEncoder(w).Encode(map[string]string{"error": tc.code, "message": "boom"})
			}))
			defer server.Close()
			_, err := Exchange(context.Background(), server.Client(), server.URL, "pairing-1", "token")
			if err == nil {
				t.Fatal("exchange succeeded on an error response")
			}
			statusErr, ok := AsStatusError(err)
			if !ok {
				t.Fatalf("error is not a StatusError: %v", err)
			}
			if statusErr.Status != tc.status || statusErr.Code != tc.code {
				t.Fatalf("unexpected status error: %+v", statusErr)
			}
			if statusErr.Unsupported() != tc.unsupported || statusErr.Retired() != tc.retired ||
				statusErr.Unauthorized() != tc.unauthorized || statusErr.RateLimited() != tc.rateLimited {
				t.Fatalf("wrong classification for %+v", statusErr)
			}
		})
	}
}

func TestExchangeRejectsEmptyResponseToken(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{"credentialId": "cred-1"})
	}))
	defer server.Close()
	if _, err := Exchange(context.Background(), server.Client(), server.URL, "pairing-1", "token"); err == nil {
		t.Fatal("exchange accepted a response without a credential token")
	}
}

func TestTokensAttemptFallsBackOnlyOnAuthFailure(t *testing.T) {
	tokens := Tokens{Credential: "woc_credential", Bootstrap: "bootstrap"}
	unauthorized := &StatusError{Status: http.StatusUnauthorized, Code: "INVALID_PAIRING_TOKEN"}
	retired := &StatusError{Status: http.StatusForbidden, Code: "BOOTSTRAP_TOKEN_RETIRED"}

	cases := []struct {
		name         string
		primaryErr   error
		fallbackErr  error
		wantFallback bool
		wantAttempts int
	}{
		{name: "primary works", wantAttempts: 1},
		{name: "credential revoked", primaryErr: unauthorized, fallbackErr: retired, wantAttempts: 2},
		{name: "rolled back control plane", primaryErr: unauthorized, wantFallback: true, wantAttempts: 2},
		{name: "server error is not retried", primaryErr: &StatusError{Status: http.StatusInternalServerError}, wantAttempts: 1},
		{name: "network error is not retried", primaryErr: errNetwork, wantAttempts: 1},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var tried []string
			usedFallback, err := tokens.Attempt(func(token string) error {
				tried = append(tried, token)
				if len(tried) == 1 {
					return tc.primaryErr
				}
				return tc.fallbackErr
			})
			if usedFallback != tc.wantFallback {
				t.Fatalf("usedFallback = %v, want %v", usedFallback, tc.wantFallback)
			}
			// 回退失败时必须返回主凭证的错误，而不是 bootstrap 的错误。
			if !tc.wantFallback && err != tc.primaryErr {
				t.Fatalf("err = %v, want the primary error %v", err, tc.primaryErr)
			}
			if tc.wantFallback && err != nil {
				t.Fatalf("fallback succeeded but err = %v", err)
			}
			if len(tried) != tc.wantAttempts {
				t.Fatalf("attempts = %v, want %d", tried, tc.wantAttempts)
			}
		})
	}
}

func TestTokensAttemptSkipsFallbackWithoutBootstrap(t *testing.T) {
	tokens := Tokens{Credential: "woc_credential"}
	attempts := 0
	_, err := tokens.Attempt(func(string) error {
		attempts++
		return &StatusError{Status: http.StatusUnauthorized}
	})
	if err == nil || attempts != 1 {
		t.Fatalf("attempts = %d, err = %v", attempts, err)
	}
}

func TestTokensPrimaryPrefersCredential(t *testing.T) {
	if got := (Tokens{Credential: "woc_a", Bootstrap: "b"}).Primary(); got != "woc_a" {
		t.Fatalf("primary = %q", got)
	}
	if got := (Tokens{Bootstrap: "b"}).Primary(); got != "b" {
		t.Fatalf("primary without credential = %q", got)
	}
}
