package control

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
)

// The topology tree embeds the connector and integration inventory (names,
// types, versions and endpoints). Those lists are tenant-admin data on their
// own endpoints (GET /connectors, GET /integrations), so the topology route
// must not be reachable with only warden:resources:read.
func TestTopologyRouteRequiresTenantAdmin(t *testing.T) {
	h := &Handler{} // pool is nil: a request that passes the gate returns 503

	cases := []struct {
		name       string
		identity   *AuthenticatedIdentity
		wantStatus int
	}{
		{
			name:       "resource reader is rejected",
			identity:   &AuthenticatedIdentity{Scopes: []string{"warden:resources:read"}},
			wantStatus: http.StatusForbidden,
		},
		{
			name:       "execution-only principal is rejected",
			identity:   &AuthenticatedIdentity{Scopes: []string{"warden:executions:create", "warden:executions:read:self"}},
			wantStatus: http.StatusForbidden,
		},
		{
			name:       "tenant admin passes the gate",
			identity:   &AuthenticatedIdentity{Scopes: []string{"warden:resources:read", "warden:tenant:admin"}},
			wantStatus: http.StatusServiceUnavailable, // reached the handler, no DB
		},
		{
			name:       "platform admin passes the gate",
			identity:   &AuthenticatedIdentity{Scopes: []string{"warden:admin"}},
			wantStatus: http.StatusServiceUnavailable,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			req := httptest.NewRequest(http.MethodGet, "/api/v1/topology", nil)
			req = req.WithContext(context.WithValue(req.Context(), identityContextKey{}, tc.identity))
			rec := httptest.NewRecorder()

			RequireTenantAdmin(h.GetTopology)(rec, req)

			if rec.Code != tc.wantStatus {
				t.Fatalf("status = %d, want %d (body: %s)", rec.Code, tc.wantStatus, rec.Body.String())
			}
		})
	}
}

// Guards against the route registration drifting back to a weaker scope: the
// wiring lives in a long NewHandler body that no behavioural test can reach
// without a database, so assert the registered gate directly.
func TestTopologyRouteRegistrationUsesTenantAdmin(t *testing.T) {
	source, err := os.ReadFile("handler.go")
	if err != nil {
		t.Fatalf("read handler.go: %v", err)
	}
	const route = `"GET /api/v1/topology"`
	for _, line := range strings.Split(string(source), "\n") {
		if !strings.Contains(line, route) {
			continue
		}
		if !strings.Contains(line, "RequireTenantAdmin(h.GetTopology)") {
			t.Fatalf("topology route must be registered with RequireTenantAdmin, got: %s", strings.TrimSpace(line))
		}
		return
	}
	t.Fatalf("route %s not found in handler.go", route)
}
