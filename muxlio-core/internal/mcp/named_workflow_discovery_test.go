package mcp

import (
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestListWorkflowsForwardsPaginationQuery(t *testing.T) {
	var gotMethod, gotPath string
	var gotQuery string
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotMethod, gotPath = r.Method, r.URL.Path
		q := r.URL.Query().Encode()
		gotQuery = q
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"workflows":[{"workflowId":"example","currentRevision":1,"currentDigest":"sha256:d"},{"workflowId":"zeta","currentRevision":1,"currentDigest":"sha256:e"}],"offset":0,"limit":200,"hasMore":false}`))
	}))
	defer upstream.Close()
	s := &server{api: newAPIClient(upstream.URL)}
	res := s.dispatchTool("list_workflows", []byte(`{"limit":50,"offset":25}`))
	if res.IsError {
		t.Fatalf("list_workflows returned error: %s", res.Content[0].Text)
	}
	if gotMethod != http.MethodGet || gotPath != "/v1/workflows" {
		t.Fatalf("unexpected forwarding: method=%s path=%s", gotMethod, gotPath)
	}
	if !strings.Contains(gotQuery, "limit=50") || !strings.Contains(gotQuery, "offset=25") {
		t.Fatalf("pagination query not forwarded: %s", gotQuery)
	}
	if !strings.Contains(res.Content[0].Text, "workflowId") {
		t.Fatalf("list response missing workflows: %s", res.Content[0].Text)
	}
}

func TestListWorkflowsForwardsZeroValuesAsEmpty(t *testing.T) {
	var gotQuery string
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotQuery = r.URL.Query().Encode()
		_, _ = w.Write([]byte(`{"workflows":[]}`))
	}))
	defer upstream.Close()
	s := &server{api: newAPIClient(upstream.URL)}
	// offset and limit default to 0 in the tool, so they must be omitted from the query.
	s.dispatchTool("list_workflows", []byte(`{}`))
	if gotQuery != "" {
		t.Fatalf("zero pagination values should be omitted from query: %s", gotQuery)
	}
}

func TestGetAndRetireWorkflowVersionForwardImmutableEndpoints(t *testing.T) {
	for _, tc := range []struct {
		tool    string
		method  string
		wantErr bool
	}{
		{"get_workflow_version", http.MethodGet, false},
		{"retire_workflow_version", http.MethodDelete, false},
		{"get_workflow_version", http.MethodGet, true}, // missing digest
		{"retire_workflow_version", http.MethodDelete, true},
	} {
		tc := tc
		t.Run(tc.tool, func(t *testing.T) {
			var gotMethod, gotPath string
			var gotBody string
			upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				gotMethod, gotPath = r.Method, r.URL.Path
				b, _ := io.ReadAll(r.Body)
				gotBody = string(b)
				if tc.wantErr {
					w.WriteHeader(http.StatusBadRequest)
					_, _ = w.Write([]byte(`{"message":"digest is required"}`))
					return
				}
				w.Header().Set("Content-Type", "application/json")
				_, _ = w.Write([]byte(`{"digest":"sha256:deadbeef","name":"d","irVersion":"1.0"}`))
			}))
			defer upstream.Close()
			s := &server{api: newAPIClient(upstream.URL)}
			res := s.dispatchTool(tc.tool, []byte(`{"digest":"sha256:deadbeef"}`))
			if res.IsError != tc.wantErr {
				t.Fatalf("%s unexpected error result: %#v", tc.tool, res)
			}
			if gotMethod != tc.method || gotPath != "/v1/workflow-versions/sha256:deadbeef" {
				t.Fatalf("%s unexpected forwarding: method=%s path=%s (want %s)", tc.tool, gotMethod, gotPath, tc.method)
			}
			if gotBody != "" {
				t.Fatalf("%s forwarded unexpected body: %s", tc.tool, gotBody)
			}
			if !tc.wantErr && !strings.Contains(res.Content[0].Text, "sha256:deadbeef") {
				t.Fatalf("%s did not forward the plan IR payload: %s", tc.tool, res.Content[0].Text)
			}
		})
	}
	s := &server{api: newAPIClient("http://127.0.0.1:0")}
	for _, tool := range []string{"get_workflow_version", "retire_workflow_version"} {
		if res := s.dispatchTool(tool, []byte(`{}`)); !res.IsError {
			t.Fatalf("%s should fail when digest is missing", tool)
		}
	}
}

func TestNewMCPWorkflowToolsAreDeclaredReadOnly(t *testing.T) {
	byName := map[string]toolDef{}
	for _, tool := range tools {
		byName[tool.Name] = tool
	}
	for _, name := range []string{"list_workflows", "get_workflow_version"} {
		tool, ok := byName[name]
		if !ok {
			t.Fatalf("%s is missing from catalog", name)
		}
		if tool.Annotations == nil || !tool.Annotations.ReadOnly || !tool.Annotations.Idempotent || tool.Annotations.Destructive {
			t.Fatalf("%s should be declared read-only and idempotent, got %+v", name, tool.Annotations)
		}
	}
	// retire_workflow_version issues a DELETE against an immutable version, so it
	// is a state mutation and must not be advertised as read-only or idempotent.
	retire, ok := byName["retire_workflow_version"]
	if !ok {
		t.Fatalf("retire_workflow_version is missing from catalog")
	}
	if retire.Annotations == nil || retire.Annotations.ReadOnly || retire.Annotations.Idempotent || !retire.Annotations.Destructive {
		t.Fatalf("retire_workflow_version should be destructive and not read-only/idempotent, got %+v", retire.Annotations)
	}
	create, ok := byName["create_workflow"]
	if !ok {
		t.Fatalf("create_workflow is missing from catalog")
	}
	if create.Annotations == nil || create.Annotations.ReadOnly {
		t.Fatalf("create_workflow should not be read-only, got %+v", create.Annotations)
	}
}
