package contract

import (
	"encoding/json"
	"strings"
	"testing"
	"time"
)

func TestPersistentSessionContractFailsClosed(t *testing.T) {
	manifest := &AdapterManifest{Executor: "test", Capabilities: map[string]bool{CapabilitySession: true}}
	valid := SessionHandle{ID: "opaque", Executor: "test", RunnerVersion: "runner-1", OwnerWorker: "worker", OwnerEnvironment: "environment", ExpiresAt: time.Now().Add(time.Hour), Recoverable: true}
	for _, mode := range []string{"create", "resume"} {
		req := Request{Executor: "test", Session: &SessionRequest{Mode: mode}}
		if mode == "resume" {
			req.Session.Handle = &valid
		}
		if err := req.Check(manifest); err != nil {
			t.Fatalf("%s: %v", mode, err)
		}
	}
	for _, scenario := range []string{"absent", "expired", "ownership", "runner", "executor", "mode", "create-handle"} {
		t.Run(scenario, func(t *testing.T) {
			handle := valid
			req := Request{Executor: "test", Session: &SessionRequest{Mode: "resume", Handle: &handle}}
			switch scenario {
			case "absent":
				req.Session.Handle = nil
			case "expired":
				handle.ExpiresAt = time.Now().Add(-time.Second)
			case "ownership":
				handle.OwnerWorker = ""
			case "runner":
				handle.RunnerVersion = ""
			case "executor":
				handle.Executor = "other"
			case "mode":
				req.Session.Mode = "unknown"
			case "create-handle":
				req.Session.Mode = "create"
			}
			if err := req.Check(manifest); err == nil {
				t.Fatal("unsafe session accepted")
			}
		})
	}
	req := Request{Executor: "test", Session: &SessionRequest{Mode: "create"}}
	if err := req.Check(nil); err == nil {
		t.Fatal("adapter without session support accepted a create request")
	}
	req.RequiredCapabilities = map[string]string{CapabilitySession: "previous"}
	if err := req.Check(manifest); err != nil {
		t.Fatalf("stored session capability pin must not affect compatibility: %v", err)
	}
	if err := (&Request{Executor: "test"}).Check(nil); err != nil {
		t.Fatalf("one-shot default: %v", err)
	}
}

func TestBareSessionIDIsUnsupported(t *testing.T) {
	var req Request
	if err := DecodeJSON([]byte(`{"executor":"test","sessionId":"bare-id"}`), &req); err == nil || !strings.Contains(err.Error(), "sessionId is unsupported") {
		t.Fatalf("expected the request decoder to reject a bare session ID, got %v", err)
	}
	if _, err := ParseResult([]byte(`{"sessionId":"bare-id"}`)); err == nil || !strings.Contains(err.Error(), "sessionId is unsupported") {
		t.Fatalf("expected the result decoder to reject a bare session ID, got %v", err)
	}
	for _, session := range []*SessionRequest{nil, {Mode: "create"}} {
		req := Request{Executor: "test", Session: session, Params: json.RawMessage(`{"sessionId":"bare-id"}`)}
		if err := req.Check(&AdapterManifest{Capabilities: map[string]bool{CapabilitySession: true}}); err == nil || !strings.Contains(err.Error(), "params.sessionId is unsupported") {
			t.Fatalf("expected the contract to reject a bare session ID in params, got %v", err)
		}
	}
}

func TestLegacySessionIDCaseVariantsAreRejected(t *testing.T) {
	manifest := &AdapterManifest{Capabilities: map[string]bool{
		CapabilitySession: true, CapabilityRemoteTask: true, CapabilityReconcile: true,
	}}
	for _, field := range []string{"SessionID", "SESSIONID"} {
		t.Run(field, func(t *testing.T) {
			raw := []byte(`{"` + field + `":"bare-id"}`)
			var req Request
			if err := DecodeJSON(raw, &req); err == nil {
				t.Error("request accepted a bare session ID")
			}
			if _, err := ParseResult(raw); err == nil {
				t.Error("result accepted a bare session ID")
			}
			requests := []Request{
				{Params: raw},
				{Params: raw, Session: &SessionRequest{Mode: "create"}},
				{Params: raw, Action: "poll", RemoteTask: &RemoteTaskReference{ID: "remote"}},
			}
			for _, request := range requests {
				if err := request.Check(manifest); err == nil || !strings.Contains(err.Error(), "params.sessionId is unsupported") {
					t.Errorf("request accepted legacy params or returned the wrong error: %v", err)
				}
			}
		})
	}
}
