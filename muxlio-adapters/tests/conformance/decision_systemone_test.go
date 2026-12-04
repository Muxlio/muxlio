package conformance_test

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os/exec"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/muxlio/muxlio-adapters/conformancetest"
	"github.com/muxlio/muxlio-adapters/contract"
)

func decisionSystemOneFixture() conformancetest.Fixture {
	return conformancetest.Fixture{
		Executor:  "decision-systemone",
		Binary:    "decision-systemone",
		Lifecycle: decisionSystemOneLifecycle,
	}
}

const decisionRequest = `{
  "executor":"decision-systemone","executorVersion":"1","contractVersion":"1",
  "hostExecutionAllowed":true,
  "authorization":{"mode":"restricted","network":"allowed","isolation":"native","allowedModels":["fixture-model"]},
  "workspace":"/unused","task":"conformance task",
  "inputs":{"state":{"value":42}},
  "params":{"provider":"typesafe","questions":{"check":{"type":"noul","instructions":"Conformance check"}}},
  "outputs":{"decision":{"mime":"application/json"}}
}`

const decisionAnswer = `{"answers":{"check":{"type":"noul","noul":0.75}},"usage":{"input_tokens":120,"output_tokens":30}}`

func decisionSystemOneLifecycle(t *testing.T, binary string, m *contract.AdapterManifest) {
	t.Helper()

	// Verify the manifest declares requiresHostExecution and probeVersion.
	if !m.RequiresHostExecution {
		t.Error("decision-systemone must declare requiresHostExecution")
	}
	if m.ProbeVersion == "" {
		t.Error("decision-systemone must declare probeVersion")
	}
	if !m.Supports(contract.CapabilityUsage) {
		t.Error("decision-systemone must declare usage capability")
	}

	invokeBinary := func(env map[string]string, input string, args ...string) ([]byte, int) {
		t.Helper()
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		cmd := exec.CommandContext(ctx, binary, args...)
		if input != "" {
			cmd.Stdin = strings.NewReader(input)
		} else {
			cmd.Stdin = strings.NewReader("")
		}
		e := []string{"HOME=/tmp"}
		for k, v := range env {
			e = append(e, k+"="+v)
		}
		cmd.Env = e
		var stdout bytes.Buffer
		cmd.Stdout = &stdout
		_ = cmd.Run()
		return stdout.Bytes(), 0
	}

	// --- Probe: missing config must report not-ready. ---
	t.Run("probe_missing_config", func(t *testing.T) {
		out, _ := invokeBinary(nil, "", "--muxlio-probe")
		probe, err := contract.ParseProbeResult(out)
		if err != nil {
			t.Fatalf("probe output invalid: %v\n%s", err, out)
		}
		if probe.Ready {
			t.Fatal("probe must not be ready without operator configuration")
		}
	})

	// --- Main lifecycle tests require a live fake provider. ---
	var requestCount atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requestCount.Add(1)
		body, _ := io.ReadAll(r.Body)
		var fields map[string]json.RawMessage
		if err := json.Unmarshal(body, &fields); err != nil || fields["state"] == nil || fields["model"] == nil || fields["questions"] == nil {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		fmt.Fprint(w, decisionAnswer)
	}))
	defer server.Close()

	baseEnv := map[string]string{
		"DECISION_PROVIDER":           "typesafe",
		"DECISION_ENDPOINT":           server.URL + "/decisions",
		"DECISION_MODEL":              "fixture-model",
		"DECISION_AUTH_MODE":          "none",
		"DECISION_CREDENTIAL_ENV":     "",
		"DECISION_OPENROUTER_ROUTING": "",
	}

	// --- Probe: valid config must be ready. ---
	t.Run("probe_valid_config", func(t *testing.T) {
		out, _ := invokeBinary(baseEnv, "", "--muxlio-probe")
		probe, err := contract.ParseProbeResult(out)
		if err != nil {
			t.Fatalf("probe output invalid: %v\n%s", err, out)
		}
		if !probe.Ready {
			t.Fatalf("probe must be ready with valid config: %+v", probe)
		}
		if requestCount.Load() != 0 {
			t.Fatal("probe must not contact the provider")
		}
	})

	// --- Success: a valid request returns a decision result. ---
	t.Run("success", func(t *testing.T) {
		before := requestCount.Load()
		out, _ := invokeBinary(baseEnv, decisionRequest)
		var result contract.Result
		if err := json.Unmarshal(out, &result); err != nil || result.Error != "" {
			t.Fatalf("expected success: %v\n%s", err, out)
		}
		if requestCount.Load() != before+1 {
			t.Fatal("expected exactly one provider POST")
		}
		if result.Outputs == nil || result.Outputs["decision"] == nil {
			t.Fatal("missing decision output")
		}
		if result.Accounting == nil || !result.Accounting.Final {
			t.Fatal("success must return final per-attempt accounting")
		}
		if _, err := contract.CanonicalAccounting(*result.Accounting); err != nil {
			t.Fatalf("accounting must be canonical: %v", err)
		}
		if len(result.Accounting.Entries) != 1 || result.Accounting.Entries[0].Tokens == nil {
			t.Fatal("expected token entry from provider usage")
		}
		tokens := result.Accounting.Entries[0].Tokens
		if tokens.Input.Collected == nil || string(tokens.Input.Collected.Value) != "120" {
			t.Fatalf("input tokens = %v, want 120", tokens.Input)
		}
		if tokens.Output.Collected == nil || string(tokens.Output.Collected.Value) != "30" {
			t.Fatalf("output tokens = %v, want 30", tokens.Output)
		}
	})

	// --- Duplicate key in stdin must fail before any network call. ---
	t.Run("duplicate_key_in_state", func(t *testing.T) {
		before := requestCount.Load()
		duplicate := strings.Replace(decisionRequest, `"value":42`, `"value":1,"value":2`, 1)
		out, _ := invokeBinary(baseEnv, duplicate)
		var result contract.Result
		if err := json.Unmarshal(out, &result); err != nil || result.Error == "" {
			t.Fatalf("expected failure for duplicate key: %v\n%s", err, out)
		}
		if requestCount.Load() != before {
			t.Fatal("duplicate key reached the provider")
		}
	})

	// --- Trailing JSON document in stdin must fail. ---
	t.Run("trailing_document", func(t *testing.T) {
		before := requestCount.Load()
		out, _ := invokeBinary(baseEnv, decisionRequest+"  {}")
		var result contract.Result
		if err := json.Unmarshal(out, &result); err != nil || result.Error == "" {
			t.Fatalf("expected failure for trailing JSON: %v\n%s", err, out)
		}
		if requestCount.Load() != before {
			t.Fatal("trailing document reached the provider")
		}
	})

	// --- Policy checks must deny before any network call. ---
	for _, tc := range []struct {
		name string
		mod  func(string) string
	}{
		{"host_exec_denied", func(s string) string {
			return strings.Replace(s, `"hostExecutionAllowed":true`, `"hostExecutionAllowed":false`, 1)
		}},
		{"no_authorization", func(s string) string {
			return strings.Replace(s, `"authorization":{"mode":"restricted","network":"allowed","isolation":"native","allowedModels":["fixture-model"]},`, "", 1)
		}},
		{"network_none", func(s string) string {
			return strings.Replace(s, `"network":"allowed"`, `"network":"none"`, 1)
		}},
		{"model_not_allowed", func(s string) string {
			return strings.Replace(s, `"allowedModels":["fixture-model"]`, `"allowedModels":["other-model"]`, 1)
		}},
	} {
		t.Run("denied_"+tc.name, func(t *testing.T) {
			before := requestCount.Load()
			out, _ := invokeBinary(baseEnv, tc.mod(decisionRequest))
			var result contract.Result
			if err := json.Unmarshal(out, &result); err != nil || result.Error == "" {
				t.Fatalf("expected denial for %s: %v\n%s", tc.name, err, out)
			}
			if requestCount.Load() != before {
				t.Fatalf("denied invocation %s contacted the provider", tc.name)
			}
		})
	}

	// --- Provider mismatch fails closed. ---
	t.Run("provider_mismatch", func(t *testing.T) {
		before := requestCount.Load()
		mismatch := strings.Replace(decisionRequest, `"provider":"typesafe"`, `"provider":"ollama"`, 1)
		e := make(map[string]string, len(baseEnv))
		for k, v := range baseEnv {
			e[k] = v
		}
		e["DECISION_ENDPOINT"] = "http://127.0.0.1:19999/decisions" // loopback required for Ollama
		out, _ := invokeBinary(e, mismatch)
		var result contract.Result
		if err := json.Unmarshal(out, &result); err != nil || result.Error == "" {
			t.Fatalf("expected provider mismatch failure: %v\n%s", err, out)
		}
		if requestCount.Load() != before {
			t.Fatal("provider mismatch reached the provider")
		}
	})

	// --- Credential redaction: secret must not appear in error output. ---
	t.Run("credential_redaction", func(t *testing.T) {
		e := make(map[string]string, len(baseEnv))
		for k, v := range baseEnv {
			e[k] = v
		}
		e["DECISION_AUTH_MODE"] = "bearer"
		input := strings.Replace(decisionRequest,
			`"workspace":"/unused"`,
			`"secrets":{"decision_api_key":"super-secret-credential"}`, 1)
		out, _ := invokeBinary(e, input)
		if bytes.Contains(out, []byte("super-secret-credential")) {
			t.Fatal("credential leaked into output")
		}
	})

	// --- Oversize stdin must be rejected before any network call. ---
	t.Run("oversize_stdin", func(t *testing.T) {
		before := requestCount.Load()
		large := strings.Repeat("x", (1<<20)+1)
		out, _ := invokeBinary(baseEnv, large)
		var result contract.Result
		if err := json.Unmarshal(out, &result); err != nil || result.Error == "" {
			t.Fatalf("expected failure for oversize stdin: %v\n%s", err, out)
		}
		if requestCount.Load() != before {
			t.Fatal("oversize stdin reached the provider")
		}
	})

	// --- Invalid config is rejected without a network call. ---
	t.Run("invalid_config_no_network", func(t *testing.T) {
		before := requestCount.Load()
		e := make(map[string]string, len(baseEnv))
		for k, v := range baseEnv {
			e[k] = v
		}
		e["DECISION_ENDPOINT"] = "http://example.invalid/decisions" // non-loopback http
		out, _ := invokeBinary(e, decisionRequest)
		var result contract.Result
		if err := json.Unmarshal(out, &result); err != nil || result.Error == "" {
			t.Fatalf("expected failure for invalid config: %v\n%s", err, out)
		}
		if requestCount.Load() != before {
			t.Fatal("invalid config reached the server")
		}
	})
}
