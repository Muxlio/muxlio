package mcp

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"

	"github.com/muxlio/muxlio-core/internal/api"
	"github.com/muxlio/muxlio-core/internal/state"
)

func TestMCPEnvironmentProfileDiscoveryUsesPermissionCheckedProjection(t *testing.T) {
	store := state.New()
	coordinator := api.NewCoordinator(store)
	upstream := newTestServer(t, api.WithAuth(api.NewRouter(store, workspaceCatalogRunner{Coordinator: coordinator}), "admin", "worker",
		api.AccessGrant{Token: "env-reader", Permissions: []string{"environments:read"}},
		api.AccessGrant{Token: "submitter", Permissions: []string{"submit"}},
	))
	for _, tc := range []struct {
		token   string
		wantErr bool
	}{{"env-reader", false}, {"submitter", true}} {
		s := &server{api: newAPIClient(upstream.URL, tc.token)}
		result := s.dispatchTool("list_environment_profiles", json.RawMessage(`{}`))
		if result.IsError != tc.wantErr {
			t.Fatalf("token %s error=%v response=%+v", tc.token, result.IsError, result)
		}
		if !tc.wantErr && (len(result.Content) != 1 || !strings.Contains(result.Content[0].Text, `"profiles": []`)) {
			t.Fatalf("empty profile catalog: %+v", result)
		}
	}
	for _, tool := range tools {
		if tool.Name == "list_environment_profiles" {
			if tool.Annotations == nil || !tool.Annotations.ReadOnly || tool.Annotations.Destructive {
				t.Fatalf("unexpected annotations: %+v", tool.Annotations)
			}
			return
		}
	}
	t.Fatal("list_environment_profiles missing from tools")
}

func TestMCPManagedEnvironmentProjectionOmitsProtectedDetails(t *testing.T) {
	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/environments" {
			t.Fatalf("path %s", r.URL.Path)
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"environments":[{"id":"env1","profileName":"sandbox","profileRevision":"rev1","state":"ready","boundWorkspaceId":"ws","ownershipMarker":"secret-marker","sandboxWorkspacePath":"/private/path","providerResourceId":"host-secret","lastError":"secret error"}],"cleanupPendingCount":0,"retainingCount":0}`))
	})
	upstream := newTestServer(t, handler)
	s := &server{api: newAPIClient(upstream.URL)}
	result := s.dispatchTool("list_managed_environments", json.RawMessage(`{"profile":"sandbox"}`))
	if result.IsError || len(result.Content) != 1 {
		t.Fatalf("result %+v", result)
	}
	text := result.Content[0].Text
	for _, secret := range []string{"secret-marker", "/private/path", "host-secret", "secret error"} {
		if strings.Contains(text, secret) {
			t.Fatalf("sensitive field leaked: %s", text)
		}
	}
	for _, safe := range []string{"env1", "sandbox", "rev1", "ready", "ws"} {
		if !strings.Contains(text, safe) {
			t.Fatalf("safe status field %q missing: %s", safe, text)
		}
	}
	for _, tool := range tools {
		if tool.Name == "list_managed_environments" {
			if tool.Annotations == nil || !tool.Annotations.ReadOnly || tool.Annotations.Destructive {
				t.Fatalf("unexpected annotations: %+v", tool.Annotations)
			}
			return
		}
	}
	t.Fatal("list_managed_environments missing from tools")
}

func TestMCPManagedEnvironmentDiscoveryUsesPermissionCheckedProjection(t *testing.T) {
	store := state.New()
	coordinator := api.NewCoordinator(store)
	upstream := newTestServer(t, api.WithAuth(api.NewRouter(store, workspaceCatalogRunner{Coordinator: coordinator}), "admin", "worker",
		api.AccessGrant{Token: "env-reader", Permissions: []string{"environments:read"}},
		api.AccessGrant{Token: "submitter", Permissions: []string{"submit"}},
	))
	for _, tc := range []struct {
		token   string
		wantErr bool
	}{
		{token: "env-reader"},
		{token: "submitter", wantErr: true},
	} {
		s := &server{api: newAPIClient(upstream.URL, tc.token)}
		result := s.dispatchTool("list_managed_environments", json.RawMessage(`{}`))
		if result.IsError != tc.wantErr {
			t.Fatalf("token %s error=%v response=%+v", tc.token, result.IsError, result)
		}
		if !tc.wantErr && (len(result.Content) != 1 || !strings.Contains(result.Content[0].Text, `"environments":[]`)) {
			t.Fatalf("empty environment catalog: %+v", result)
		}
	}
	s := &server{api: newAPIClient(upstream.URL, "env-reader")}
	result := s.dispatchTool("list_managed_environments", json.RawMessage(`{"profile":"not-configured"}`))
	if result.IsError || len(result.Content) != 1 || !strings.Contains(result.Content[0].Text, `"environments":[]`) {
		t.Fatalf("unknown profile filter should yield an empty projection: %+v", result)
	}
}

func TestMCPManagedEnvironmentFiltersForwardUnknownArgumentsRejected(t *testing.T) {
	var seenQuery string
	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		seenQuery = r.URL.RawQuery
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"environments":[],"cleanupPendingCount":0,"retainingCount":0}`))
	})
	upstream := newTestServer(t, handler)
	s := &server{api: newAPIClient(upstream.URL)}
	result := s.dispatchTool("list_managed_environments", json.RawMessage(`{"profile":"sandbox","active":true}`))
	if result.IsError || len(result.Content) != 1 {
		t.Fatalf("result %+v", result)
	}
	if seenQuery != "active=true&profile=sandbox" {
		t.Fatalf("filters not forwarded: %q", seenQuery)
	}
	rejected := s.dispatchTool("list_managed_environments", json.RawMessage(`{"bogus":true}`))
	if !rejected.IsError {
		t.Fatalf("unknown argument should be rejected: %+v", rejected)
	}
}
