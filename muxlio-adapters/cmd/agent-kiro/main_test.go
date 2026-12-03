package main

import (
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/muxlio/muxlio-adapters/adapter"
	"github.com/muxlio/muxlio-adapters/contract"
)

func TestParseKiroUsageFromStructuredResultMetadata(t *testing.T) {
	got := parseKiroUsage(json.RawMessage(`{"status":"success","metadata":{"usage":{"input_tokens":100,"output_tokens":40,"cached_input_tokens":12}}}`))
	if got == nil || got.Input != 100 || got.Output != 40 || got.Cached != 12 {
		t.Fatalf("usage = %+v, want input=100 output=40 cached=12", got)
	}
}

func TestParseKiroOptionalNumericMetadata(t *testing.T) {
	// These shapes exercise optional token counts understood by Kiro's client;
	// they are not evidence that its credit-only completion reports tokens.
	for _, container := range []string{"tokenUsage", "usage", "metrics"} {
		raw := `{"update":{"sessionUpdate":"session_info_update","_meta":{"kiro":{"kind":"turn_completion","` + container + `":{"uncachedInputTokens":88,"outputTokens":40,"cacheReadInputTokens":12}}}}}`
		got := parseKiroUsage(json.RawMessage(raw))
		if got == nil || got.Input != 100 || got.Output != 40 || got.Cached != 12 {
			t.Fatalf("ACP %s usage = %+v", container, got)
		}
	}
	for _, raw := range []string{
		`{"update":{"_meta":{"kiro":{"kind":"turn_completion","promptTurnSummaries":[{"unit":"credit","usage":0.1}]}}}}`,
		`{"update":{"_meta":{"kiro":{"kind":"context_usage","contextUsage":{"usagePercentage":10},"breakdown":{"yourPrompts":{"tokens":1000}}}}}}`,
	} {
		if got := parseKiroUsage(json.RawMessage(raw)); got != nil {
			t.Fatalf("credits/context size must not become token usage: %+v", got)
		}
	}
}

func TestParseKiroUsageFromFailedResult(t *testing.T) {
	got := parseKiroUsage(json.RawMessage(`{"status":"error","metadata":{"inputTokens":7,"outputTokens":3,"cachedTokens":2}}`))
	if got == nil || got.Input != 7 || got.Output != 3 || got.Cached != 2 {
		t.Fatalf("usage = %+v, want input=7 output=3 cached=2", got)
	}
}

func TestParseKiroUsageLeavesUnreportedCountsUnavailable(t *testing.T) {
	got := parseKiroUsage(json.RawMessage(`{"status":"success","metadata":{"usage":{"input_tokens":9}}}`))
	if got == nil || got.Input != 9 {
		t.Fatalf("usage = %+v, want reported input=9", got)
	}
	if _, outOK := got.ReportedOutput(); outOK {
		t.Fatalf("usage = %+v, want missing output unavailable", got)
	}
	if _, cachedOK := got.ReportedCached(); cachedOK {
		t.Fatalf("usage = %+v, want missing output and cached unavailable", got)
	}
	if absent := parseKiroUsage(json.RawMessage(`{"status":"success","metadata":{}}`)); absent != nil {
		t.Fatalf("usage = %+v, want absent", absent)
	}
}

func TestParseKiroUsageFromRunFinishedUsageAndDirectMetadata(t *testing.T) {
	for _, tc := range []struct {
		name string
		data string
	}{
		{"direct usage", `{"usage":{"input_tokens":11,"output_tokens":5,"cached_input_tokens":2}}`},
		{"direct metadata fields", `{"metadata":{"input_tokens":13,"output_tokens":6,"cached_input_tokens":3}}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := parseKiroUsage(json.RawMessage(tc.data))
			if got == nil || got.Input == 0 || got.Output == 0 || got.Cached == 0 {
				t.Fatalf("usage = %+v, want all direct counts parsed", got)
			}
		})
	}
}

func TestParseKiroUsageKeepsAnyReportedTerminalCounts(t *testing.T) {
	prior := parseKiroUsage(json.RawMessage(`{"metadata":{"usage":{"input_tokens":11}}}`))
	later := parseKiroUsage(json.RawMessage(`{"status":"success","metadata":{}}`))
	prior = mergeTerminalUsage(prior, later)
	if prior == nil || prior.Input != 11 {
		t.Fatalf("usage after empty terminal metadata = %+v, want prior reported input=11", prior)
	}
}

func TestMergeTerminalUsageOverlaysPartialSessionUpdate(t *testing.T) {
	prior := parseKiroUsage(json.RawMessage(`{"update":{"_meta":{"kiro":{"tokenUsage":{"input_tokens":120,"output_tokens":30,"cached_input_tokens":40}}}}}`))
	later := parseKiroUsage(json.RawMessage(`{"update":{"_meta":{"kiro":{"tokenUsage":{"input_tokens":99}}}}}`))
	got := mergeTerminalUsage(prior, later)
	want := parseKiroUsage(json.RawMessage(`{"update":{"_meta":{"kiro":{"tokenUsage":{"input_tokens":99,"output_tokens":30,"cached_input_tokens":40}}}}}`))
	if got == nil || want == nil || !got.Equal(*want) {
		t.Fatalf("merged usage = %+v, want %+v", got, want)
	}
}

func TestKiroStreamMergesPartialSessionUsage(t *testing.T) {
	bin := buildAgentKiro(t)
	workDir := t.TempDir()
	binDir := t.TempDir()
	stream := `{"type":"sessionUpdate","data":{"update":{"sessionUpdate":"session_info_update","_meta":{"kiro":{"kind":"turn_completion","tokenUsage":{"input_tokens":120,"output_tokens":30,"cached_input_tokens":40}}}}}}
{"type":"sessionUpdate","data":{"update":{"sessionUpdate":"session_info_update","_meta":{"kiro":{"kind":"turn_completion","tokenUsage":{"input_tokens":99}}}}}}
{"type":"runFinished","data":{"status":"success","finalText":"done"}}
`
	cli := filepath.Join(binDir, "kiro-cli")
	script := "#!/bin/sh\n/bin/cat <<'EOF'\n" + stream + "EOF\n"
	if err := os.WriteFile(cli, []byte(versionedFixture(script)), 0o700); err != nil {
		t.Fatal(err)
	}
	req, err := json.Marshal(map[string]any{
		"authorization":        fixtureAuthorization(),
		"contractVersion":      "1",
		"workspace":            workDir,
		"workDir":              workDir,
		"executor":             "agent/kiro",
		"task":                 "partial-usage",
		"hostExecutionAllowed": true,
	})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, bin)
	cmd.Env = []string{"PATH=" + binDir, "HOME=" + workDir, "KIRO_CLI=" + cli}
	cmd.Stdin = strings.NewReader(string(req))
	raw, err := cmd.Output()
	if err != nil {
		t.Fatalf("adapter process failed: %v", err)
	}
	var resp struct {
		Accounting *contract.Accounting `json:"accounting"`
	}
	if err := json.Unmarshal(raw, &resp); err != nil {
		t.Fatalf("invalid adapter JSON: %v\n%s", err, raw)
	}
	if resp.Accounting == nil || len(resp.Accounting.Entries) != 1 {
		t.Fatalf("missing accounting: %s", raw)
	}
	tokens := resp.Accounting.Entries[0].Tokens
	if tokens == nil || tokens.Input.Collected.Value != "99" || tokens.Output.Collected.Value != "30" || tokens.CacheRead.Collected.Value != "40" {
		t.Fatalf("unexpected token accounting: %s", raw)
	}
}

func TestKiroStreamReportsCreditsWithEstimatedOutput(t *testing.T) {
	bin := buildAgentKiro(t)
	workDir := t.TempDir()
	binDir := t.TempDir()
	stream, err := os.ReadFile(filepath.Join("testdata", "credit-only.stream.jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	cli := filepath.Join(binDir, "kiro-cli")
	script := "#!/bin/sh\n/bin/cat <<'EOF'\n" + string(stream) + "EOF\n"
	if err := os.WriteFile(cli, []byte(versionedFixture(script)), 0o700); err != nil {
		t.Fatal(err)
	}
	req, err := json.Marshal(map[string]any{
		"authorization":        fixtureAuthorization(),
		"contractVersion":      "1",
		"workspace":            workDir,
		"workDir":              workDir,
		"executor":             "agent/kiro",
		"task":                 "credit-only",
		"hostExecutionAllowed": true,
	})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, bin)
	cmd.Env = []string{"PATH=" + binDir, "HOME=" + workDir, "KIRO_CLI=" + cli}
	cmd.Stdin = strings.NewReader(string(req))
	raw, err := cmd.Output()
	if err != nil {
		t.Fatalf("adapter process failed: %v", err)
	}
	var resp struct {
		Accounting *contract.Accounting `json:"accounting"`
	}
	if err := json.Unmarshal(raw, &resp); err != nil {
		t.Fatalf("invalid adapter JSON: %v\n%s", err, raw)
	}
	if resp.Accounting == nil || !resp.Accounting.Final || len(resp.Accounting.Entries) != 2 {
		t.Fatalf("missing accounting: %s", raw)
	}
	var credits, estimates bool
	for _, entry := range resp.Accounting.Entries {
		if len(entry.Credits) == 1 {
			credits = entry.Credits[0].Provider == "kiro" && entry.Credits[0].Amount.Collected.Value == "0.18065595854063016"
		}
		if entry.Tokens != nil {
			x := entry.Tokens
			estimates = x.Output.Collected == nil && x.Output.Estimated != nil && x.Output.Estimated.Value == "1" && x.Output.Estimated.Fidelity == "proxy" && x.Input.Estimated == nil && x.Total.Estimated == nil
		}
	}
	if !credits || !estimates {
		t.Fatalf("unexpected credit/output accounting: %s", raw)
	}
}

func TestTailBufferKeepsLastLimitBytes(t *testing.T) {
	buffer := &tailBuffer{limit: 8}
	_, _ = buffer.Write([]byte("012345"))
	_, _ = buffer.Write([]byte("6789"))
	if got, want := buffer.String(), "23456789"; got != want {
		t.Fatalf("tailBuffer.String() = %q, want %q", got, want)
	}
}

func TestTailBufferTruncatesLargeWrite(t *testing.T) {
	buffer := &tailBuffer{limit: 8}
	_, _ = buffer.Write([]byte("0123456789abcdef"))
	if got, want := buffer.String(), "89abcdef"; got != want {
		t.Fatalf("tailBuffer.String() = %q, want %q", got, want)
	}
}

func TestWithStderr(t *testing.T) {
	tests := []struct {
		name, reason, stderr, want string
	}{
		{name: "detail", reason: "process failed", stderr: " MONTHLY_REQUEST_COUNT\n", want: "process failed (stderr: MONTHLY_REQUEST_COUNT)"},
		{name: "empty stderr", reason: "process failed", want: "process failed"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := withStderr(tt.reason, tt.stderr); got != tt.want {
				t.Fatalf("withStderr() = %q, want %q", got, tt.want)
			}
		})
	}
}

func TestStderrTailIsBounded(t *testing.T) {
	buffer := &tailBuffer{limit: 8 * 1024}
	_, _ = buffer.Write([]byte(strings.Repeat("x", 9*1024)))
	if got := len(buffer.String()); got != 8*1024 {
		t.Fatalf("stderr tail length = %d, want %d", got, 8*1024)
	}
}

func buildAgentKiro(t *testing.T) string {
	t.Helper()
	bin := filepath.Join(t.TempDir(), "agent-kiro")
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	cmd := exec.CommandContext(ctx, "go", "build", "-o", bin, ".")
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("build: %v\n%s", err, out)
	}
	return bin
}

func TestKiroStreamCapturesFlatSessionUpdateText(t *testing.T) {
	bin := buildAgentKiro(t)
	workDir := t.TempDir()
	binDir := t.TempDir()
	stream := `{"type":"sessionUpdate","data":{"sessionUpdate":"agent_message_chunk","content":{"type":"text","text":"flat-chunk"}}}
{"type":"runFinished","data":{"status":"success"}}
`
	cli := filepath.Join(binDir, "kiro-cli")
	script := "#!/bin/sh\n/bin/cat <<'EOF'\n" + stream + "EOF\n"
	if err := os.WriteFile(cli, []byte(versionedFixture(script)), 0o700); err != nil {
		t.Fatal(err)
	}
	req, err := json.Marshal(map[string]any{
		"authorization":        fixtureAuthorization(),
		"contractVersion":      "1",
		"workspace":            workDir,
		"workDir":              workDir,
		"executor":             "agent/kiro",
		"task":                 "flat-chunk",
		"hostExecutionAllowed": true,
	})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, bin)
	cmd.Env = []string{"PATH=" + binDir, "HOME=" + workDir, "KIRO_CLI=" + cli}
	cmd.Stdin = strings.NewReader(string(req))
	raw, err := cmd.Output()
	if err != nil {
		t.Fatalf("adapter process failed: %v", err)
	}
	var resp struct {
		Outputs map[string]any `json:"outputs"`
	}
	if err := json.Unmarshal(raw, &resp); err != nil {
		t.Fatal(err)
	}
	text, _ := resp.Outputs["_text"].(map[string]any)
	if text == nil || text["data"] != "flat-chunk" {
		t.Fatalf("_text = %+v", resp.Outputs)
	}
}

func TestKiroStreamReportsModelFromFlatConfigUpdate(t *testing.T) {
	bin := buildAgentKiro(t)
	workDir := t.TempDir()
	binDir := t.TempDir()
	stream := `{"type":"sessionUpdate","data":{"sessionUpdate":"config_option_update","configOptions":[{"category":"model","currentValue":"sonnet-flat"}]}}
{"type":"runFinished","data":{"status":"success","finalText":"done"}}
`
	cli := filepath.Join(binDir, "kiro-cli")
	script := "#!/bin/sh\n/bin/cat <<'EOF'\n" + stream + "EOF\n"
	if err := os.WriteFile(cli, []byte(versionedFixture(script)), 0o700); err != nil {
		t.Fatal(err)
	}
	req, err := json.Marshal(map[string]any{
		"authorization":        fixtureAuthorization(),
		"contractVersion":      "1",
		"workspace":            workDir,
		"workDir":              workDir,
		"executor":             "agent/kiro",
		"task":                 "flat-config",
		"hostExecutionAllowed": true,
		"params":               json.RawMessage(`{"model":"auto"}`),
	})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, bin)
	cmd.Env = []string{"PATH=" + binDir, "HOME=" + workDir, "KIRO_CLI=" + cli}
	cmd.Stdin = strings.NewReader(string(req))
	raw, err := cmd.Output()
	if err != nil {
		t.Fatalf("adapter process failed: %v", err)
	}
	var resp struct {
		Accounting *contract.Accounting `json:"accounting"`
	}
	if err := json.Unmarshal(raw, &resp); err != nil {
		t.Fatal(err)
	}
	for _, m := range resp.Accounting.Models {
		if m.Role == "selected" && m.ID == "sonnet-flat" {
			return
		}
	}
	t.Fatalf("selected model missing: %+v", resp.Accounting.Models)
}

func runKiroFixture(t *testing.T, stream string, extra map[string]any) (contract.Result, string) {
	t.Helper()
	bin := buildAgentKiro(t)
	workDir := t.TempDir()
	binDir := t.TempDir()
	cli := filepath.Join(binDir, "kiro-cli")
	script := "#!/bin/sh\n/bin/cat <<'EOF'\n" + stream + "EOF\n"
	if err := os.WriteFile(cli, []byte(versionedFixture(script)), 0o700); err != nil {
		t.Fatal(err)
	}
	fields := map[string]any{
		"authorization":        fixtureAuthorization(),
		"contractVersion":      "1",
		"workspace":            workDir,
		"workDir":              workDir,
		"executor":             "agent/kiro",
		"task":                 "fixture",
		"hostExecutionAllowed": true,
	}
	for k, v := range extra {
		fields[k] = v
	}
	req, err := json.Marshal(fields)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, bin)
	cmd.Env = []string{"PATH=" + binDir, "HOME=" + workDir, "KIRO_CLI=" + cli}
	cmd.Stdin = strings.NewReader(string(req))
	raw, err := cmd.Output()
	if err != nil {
		t.Fatalf("adapter process failed: %v", err)
	}
	var resp contract.Result
	if err := json.Unmarshal(raw, &resp); err != nil {
		t.Fatalf("invalid adapter JSON: %v\n%s", err, raw)
	}
	return resp, workDir
}

func TestKiroRunFinishedKeepsEveryFailureReason(t *testing.T) {
	stream := `{"type":"runFinished","data":{"status":"failed","exitCode":3,"error":"quota exhausted"}}` + "\n"
	got, _ := runKiroFixture(t, stream, nil)
	for _, want := range []string{"status failed", "code 3", "quota exhausted"} {
		if !strings.Contains(got.Error, want) {
			t.Fatalf("error %q lost %q", got.Error, want)
		}
	}
}

func TestKiroDiagnosticStreamIsRedacted(t *testing.T) {
	stream := `{"type":"text","data":{"content":"token s3cr3t-kiro"}}` + "\n" + `{"type":"runError","data":{"message":"failed"}}` + "\n"
	_, workDir := runKiroFixture(t, stream, map[string]any{"secrets": map[string]string{"TOKEN": "s3cr3t-kiro"}})
	saved, err := os.ReadFile(filepath.Join(workDir, "kiro-stream.jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(saved), "s3cr3t-kiro") || !strings.Contains(string(saved), "[REDACTED]") {
		t.Fatalf("diagnostic stream not redacted: %s", saved)
	}
}

func TestInvalidKiroParamsFail(t *testing.T) {
	stream := `{"type":"runFinished","data":{"status":"success"}}` + "\n"
	got, _ := runKiroFixture(t, stream, map[string]any{"params": json.RawMessage(`{"model":7}`)})
	if !strings.Contains(got.Error, "invalid params") {
		t.Fatalf("error = %q, want invalid params failure", got.Error)
	}
}

func TestKiroTerminalFailureAvailability(t *testing.T) {
	const quotaMessage = "You've reached your monthly usage limit."
	const quotaFailure = quotaMessage + ` Please return next month to continue building. (Request ID: fixture) (code -32000): {"errorType":"UsageLimitReachedError","retryErrorType":"CLIENT_ERROR","requestId":"fixture","actions":["upgradePlan"]}`
	reset := time.Now().Add(time.Hour).UTC().Truncate(time.Second)
	for _, tc := range []struct {
		name, failure, prefix, reason string
		retryAt                       *time.Time
	}{
		{name: "monthly quota", failure: quotaFailure, reason: contract.AvailabilityQuotaExhausted},
		{name: "provider reset", failure: strings.TrimSuffix(quotaFailure, "}") + `,"resetAt":"` + reset.Format(time.RFC3339) + `"}`, reason: contract.AvailabilityQuotaExhausted, retryAt: &reset},
		{name: "invalid reset", failure: strings.TrimSuffix(quotaFailure, "}") + `,"resetAt":"next month"}`, reason: contract.AvailabilityQuotaExhausted},
		{name: "transient rate limit", failure: `Too many requests. Try again shortly. (code -32000): {"errorType":"ThrottlingException","retryErrorType":"THROTTLING"}`},
		{name: "quota quoted by assistant", failure: "connection closed", prefix: `{"type":"text","data":{"content":"You've reached your monthly usage limit. (code -32000): {\"errorType\":\"UsageLimitReachedError\"}"}}` + "\n"},
		{name: "authentication", failure: "not logged in", reason: contract.AvailabilityAuthenticationFailed},
	} {
		t.Run(tc.name, func(t *testing.T) {
			message, err := json.Marshal(tc.failure)
			if err != nil {
				t.Fatal(err)
			}
			stream := tc.prefix + `{"type":"runError","data":{"stage":"prompt","message":` + string(message) + `,"usage":{"input_tokens":7}}}` + "\n"
			got, _ := runKiroFixture(t, stream, nil)
			if !strings.HasPrefix(got.Error, "agent-kiro: "+tc.failure) {
				t.Fatalf("error = %q, want original failure %q", got.Error, tc.failure)
			}
			if tc.reason == "" {
				if got.Availability != nil {
					t.Fatalf("unexpected availability: %+v", got.Availability)
				}
				return
			}
			if got.Availability == nil || got.Availability.Reason != tc.reason {
				t.Fatalf("availability = %+v, want %q", got.Availability, tc.reason)
			}
			retryAt := got.Availability.RetryAt
			if tc.retryAt == nil && retryAt != nil || tc.retryAt != nil && (retryAt == nil || !retryAt.Equal(*tc.retryAt)) {
				t.Fatalf("retryAt = %v, want %v", retryAt, tc.retryAt)
			}
			if got.Accounting == nil || !got.Accounting.Final {
				t.Fatalf("missing final accounting: %+v", got.Accounting)
			}
			for _, entry := range got.Accounting.Entries {
				if entry.Tokens != nil && entry.Tokens.Input.Collected != nil && entry.Tokens.Input.Collected.Value == "7" {
					return
				}
			}
			t.Fatalf("missing reported input usage: %+v", got.Accounting.Entries)
		})
	}
}

func TestKiroAdapterTreatsRunErrorAsTerminalEvent(t *testing.T) {
	bin := buildAgentKiro(t)
	workDir := t.TempDir()
	binDir := t.TempDir()
	stream := `{"type":"runError","data":{"stage":"interrupted","message":"run was interrupted"}}` + "\n"
	cli := filepath.Join(binDir, "kiro-cli")
	script := "#!/bin/sh\n/bin/cat <<'EOF'\n" + stream + "EOF\n"
	if err := os.WriteFile(cli, []byte(versionedFixture(script)), 0o700); err != nil {
		t.Fatal(err)
	}
	req, err := json.Marshal(map[string]any{
		"authorization":        fixtureAuthorization(),
		"contractVersion":      "1",
		"workspace":            workDir,
		"workDir":              workDir,
		"executor":             "agent/kiro",
		"task":                 "run-error",
		"hostExecutionAllowed": true,
	})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, bin)
	cmd.Env = []string{"PATH=" + binDir, "HOME=" + workDir, "KIRO_CLI=" + cli}
	cmd.Stdin = strings.NewReader(string(req))
	raw, err := cmd.Output()
	if err != nil {
		t.Fatalf("adapter process failed: %v", err)
	}
	var resp struct {
		Error string `json:"error"`
	}
	if err := json.Unmarshal(raw, &resp); err != nil {
		t.Fatalf("invalid adapter JSON: %v\n%s", err, raw)
	}
	if resp.Error == "" {
		t.Fatal("expected adapter error for runError terminal event")
	}
	if !strings.Contains(resp.Error, "run was interrupted") {
		t.Fatalf("error = %q, want provider runError message", resp.Error)
	}
	if strings.Contains(resp.Error, "stream ended without a completion event") {
		t.Fatalf("runError must be a completion event: %q", resp.Error)
	}
}

func TestKiroFailureRetainsLaterAvailabilityAndUsage(t *testing.T) {
	bin := buildAgentKiro(t)
	dir := t.TempDir()
	cli := filepath.Join(dir, "kiro-cli")
	script := versionedFixture(`#!/bin/sh
/bin/cat <<'JSONL'
{"type":"runError","data":{"message":"provider request failed"}}
{"type":"runFinished","data":{"status":"error","error":"not logged in","usage":{"input_tokens":7}}}
JSONL
`)
	if err := os.WriteFile(cli, []byte(script), 0700); err != nil {
		t.Fatal(err)
	}
	req, err := json.Marshal(map[string]any{
		"authorization": fixtureAuthorization(), "contractVersion": "1",
		"workspace": dir, "workDir": dir, "executor": "agent/kiro",
		"task": "report failure", "hostExecutionAllowed": true,
	})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, bin)
	cmd.Env = []string{"PATH=" + dir, "HOME=" + dir, "KIRO_CLI=" + cli}
	cmd.Stdin = strings.NewReader(string(req))
	raw, err := cmd.Output()
	if err != nil {
		t.Fatal(err)
	}
	var resp adapter.Response
	if err := json.Unmarshal(raw, &resp); err != nil {
		t.Fatalf("invalid adapter response: %v\n%s", err, raw)
	}
	if resp.Error == "" || resp.Availability == nil || resp.Availability.Reason != contract.AvailabilityAuthenticationFailed ||
		resp.Accounting == nil || len(resp.Accounting.Entries) != 1 || resp.Accounting.Entries[0].Tokens == nil ||
		resp.Accounting.Entries[0].Tokens.Input.Collected == nil || resp.Accounting.Entries[0].Tokens.Input.Collected.Value != "7" {
		t.Fatalf("missing terminal failure details or usage: %s", raw)
	}
}
