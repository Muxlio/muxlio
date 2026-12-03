package main

import (
	"encoding/json"
	"os"
	"strings"
	"testing"

	"github.com/muxlio/muxlio-adapters/accounting"
	"github.com/muxlio/muxlio-adapters/contract"
)

func checkPiTotal(t *testing.T, snapshot *contract.Accounting, want string) accounting.AccountingSummary {
	t.Helper()
	if snapshot == nil {
		t.Fatal("accounting snapshot missing")
	}
	if err := snapshot.Validate(); err != nil {
		t.Fatal(err)
	}
	summary, err := accounting.SummarizeAccounting([]accounting.AttemptView{{State: "completed", Accounting: snapshot}})
	if err != nil {
		t.Fatal(err)
	}
	total := summary.Tokens.KnownSubtotal
	if want == "" && total != nil || want != "" && (total == nil || *total != want) {
		t.Fatalf("known subtotal = %v, want %q (snapshot %+v)", total, want, snapshot)
	}
	if summary.Tokens.EffectiveTotal != nil {
		t.Fatal("Pi reported full token coverage")
	}
	return summary
}

func decodePiStats(t *testing.T, tokens string) *piStats {
	t.Helper()
	var stats piStats
	if err := json.Unmarshal([]byte(`{"sessionId":"session","tokens":`+tokens+`,"cost":0,"contextUsage":{"tokens":12345}}`), &stats); err != nil {
		t.Fatal(err)
	}
	return &stats
}

func TestPiStatsDelta(t *testing.T) {
	baseline := decodePiStats(t, `{"input":100,"output":20,"cacheRead":10,"cacheWrite":5,"total":135}`)
	for _, tc := range []struct {
		name, final, want                 string
		baselineMissing, differentSession bool
	}{
		{name: "resumed", final: `{"input":120,"output":30,"cacheRead":13,"cacheWrite":7,"total":170}`, want: "35"},
		{name: "missing baseline", final: `{"total":170}`, baselineMissing: true},
		{name: "different session", final: `{"total":170}`, differentSession: true},
		{name: "missing stats", final: `null`},
		{name: "missing counters", final: `{}`},
		{name: "negative", final: `{"input":-1,"total":170}`},
		{name: "regression", final: `{"input":99,"total":170}`},
		{name: "inconsistent", final: `{"input":120,"output":30,"cacheRead":13,"cacheWrite":7,"total":171}`},
		{name: "explicit zero", final: `{"input":100,"output":20,"cacheRead":10,"cacheWrite":5,"total":135}`, want: "0"},
		{name: "partial counters", final: `{"input":120,"output":30,"total":170}`, want: "35"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			start, end := baseline, decodePiStats(t, tc.final)
			if tc.baselineMissing {
				start = nil
			}
			if tc.differentSession {
				end.SessionID = "another-session"
			}
			a := newPiAccounting("1.0.0", piParams{})
			a.reconcile(start, end, "session", false)
			snapshot := a.finish()
			summary := checkPiTotal(t, snapshot, tc.want)
			if tc.name == "partial counters" && summary.TokenDimensions.Input.KnownSubtotal != nil {
				t.Fatal("inclusive input inferred with missing cache counters")
			}
			for _, entry := range snapshot.Entries {
				if len(entry.Costs) != 0 || len(entry.Credits) != 0 {
					t.Fatal("unverified local cost became known")
				}
			}
		})
	}
}

func TestPiAccountingReconcilesAndRetainsPartialUsage(t *testing.T) {
	for _, tc := range []struct{ name, final, want string }{
		{"reconciled", `{"input":20,"output":8,"cacheRead":10,"cacheWrite":2,"total":40}`, "40"},
		{"regressed", `{"input":2,"output":1,"cacheRead":0,"cacheWrite":0,"total":3}`, "20"},
		{"missing", `null`, "20"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			a := newPiAccounting("1.0.0", piParams{Provider: "local", Model: "alias"})
			message := rpcMessage{
				Role: "assistant", Provider: "local", Model: "alias", ResponseModel: "concrete", ResponseID: "response",
				Usage: json.RawMessage(`{"input":4,"output":3,"cacheRead":2,"cacheWrite":1,"totalTokens":10,"reasoning":1}`),
			}
			a.message(message)
			first, _ := a.recorder.Snapshot()
			a.message(message)
			duplicate, _ := a.recorder.Snapshot()
			if first.Revision != duplicate.Revision {
				t.Fatal("duplicate observation advanced the revision")
			}
			checkPiTotal(t, first, "10")
			a.message(rpcMessage{Role: "toolResult", ToolCallID: "call", Timestamp: 17,
				Usage: json.RawMessage(`{"input":3,"output":2,"cacheRead":0,"cacheWrite":0,"totalTokens":5}`)})
			a.compaction("compaction", json.RawMessage(`{"input":4,"output":1,"cacheRead":0,"cacheWrite":0,"totalTokens":5}`))
			a.reconcile(decodePiStats(t, `{"input":0,"output":0,"cacheRead":0,"cacheWrite":0,"total":0}`),
				decodePiStats(t, tc.final), "session", false)
			end := a.finish()
			checkPiTotal(t, end, tc.want)
			if !end.Final || end.Revision <= first.Revision || len(end.Models) != 3 {
				t.Fatalf("final accounting: %+v", end)
			}
		})
	}
}

func TestPiAccountingPreservesIncompleteCallDimensions(t *testing.T) {
	a := newPiAccounting("1.0.0", piParams{})
	a.message(rpcMessage{
		Role: "assistant", Provider: "fixture", ResponseID: "response",
		Usage: json.RawMessage(`{"input":5,"output":0,"totalTokens":5}`),
	})
	a.reconcile(decodePiStats(t, `{"input":0,"output":0,"cacheRead":0,"cacheWrite":0,"total":0}`),
		decodePiStats(t, `{"input":5,"output":0,"cacheRead":2,"cacheWrite":0,"total":7}`), "session", false)
	summary := checkPiTotal(t, a.finish(), "5")
	if output := summary.TokenDimensions.Output.KnownSubtotal; output == nil || *output != "0" {
		t.Fatal("explicit zero output was lost")
	}
	if summary.TokenDimensions.Input.KnownSubtotal != nil {
		t.Fatal("inclusive input inferred with missing cache counters")
	}
}

func TestPiCapturedUsage(t *testing.T) {
	raw, err := os.ReadFile("testdata/pi-1.0.0-usage.json")
	if err != nil {
		t.Fatal(err)
	}
	var fixture struct {
		Cases []struct {
			Name          string
			Before, After piStats
			Events        []json.RawMessage
		}
		HistoricalCacheWrite piUsage
	}
	if err := json.Unmarshal(raw, &fixture); err != nil {
		t.Fatal(err)
	}
	expected := map[string]struct {
		total, input, cacheRead string
		sources                 []string
	}{
		"ephemeral": {"1032", "1015", "0", []string{"pi-assistant-usage"}},
		"create":    {"1033", "1015", "1011", []string{"pi-assistant-usage"}},
		"tool":      {"2680", "2579", "1262", []string{"pi-assistant-usage", "pi-tool-usage"}},
		"automatic": {"2655", "2085", "1208", []string{"pi-assistant-usage", "pi-compaction-usage"}},
	}
	if len(fixture.Cases) != len(expected) {
		t.Fatalf("capture count = %d", len(fixture.Cases))
	}
	for _, capture := range fixture.Cases {
		t.Run(capture.Name, func(t *testing.T) {
			want := expected[capture.Name]
			a := newPiAccounting("1.0.0", piParams{})
			run := rpcRun{usage: a, promptStarted: true, active: true}
			for _, event := range capture.Events {
				if err := run.handle(event); err != nil {
					t.Fatal(err)
				}
			}
			partial, err := a.recorder.Snapshot()
			if err != nil {
				t.Fatal(err)
			}
			checkPiTotal(t, partial, want.total)
			a.reconcile(&capture.Before, &capture.After, "sanitized", false)
			final := a.finish()
			summary := checkPiTotal(t, final, want.total)
			for value, expected := range map[*string]string{
				summary.TokenDimensions.Input.KnownSubtotal:     want.input,
				summary.TokenDimensions.CacheRead.KnownSubtotal: want.cacheRead,
			} {
				if value == nil || *value != expected {
					t.Fatalf("missing or wrong captured dimension, want %s", expected)
				}
			}
			sources := make(map[string]bool)
			for _, entry := range final.Entries {
				sources[entry.Tokens.Total.Collected.Source] = true
				if len(entry.Costs) != 0 {
					t.Fatal("configured local zero rate was published")
				}
			}
			if len(sources) != len(want.sources) {
				t.Fatalf("sources = %v, want %v", sources, want.sources)
			}
			for _, source := range want.sources {
				if !sources[source] {
					t.Fatalf("missing source %s", source)
				}
			}
			// A runner without uniquely attributable events uses the same
			// captured before/after stats and leaves reasoning unavailable.
			fallback := newPiAccounting("1.0.0", piParams{})
			fallback.reconcile(&capture.Before, &capture.After, "sanitized", false)
			delta := checkPiTotal(t, fallback.finish(), want.total)
			if delta.TokenDimensions.Reasoning.KnownSubtotal != nil {
				t.Fatal("reasoning inferred from session stats")
			}
		})
	}
	usage := fixture.HistoricalCacheWrite
	counts := usage.counters(usage.Total)
	if !counts.valid() {
		t.Fatal("captured cache-write usage violates Pi's token identity")
	}
	measures := counts.measures("pi-assistant-usage", "1.0.0", usage.Reasoning)
	if measures.Input.Collected.Value != "41232" || measures.CacheWrite.Collected.Value != "7594" ||
		measures.Total.Collected.Value != "43758" || measures.Reasoning.Collected != nil {
		t.Fatalf("invalid normalization of captured cache-write usage: %+v", measures)
	}
}

func TestPiSnapshotsUseExistingBudgetPolicy(t *testing.T) {
	a := newPiAccounting("1.0.0", piParams{})
	a.message(rpcMessage{
		Role: "assistant", Provider: "fixture", ResponseID: "response",
		Usage: json.RawMessage(`{"input":5,"output":1,"cacheRead":0,"cacheWrite":0,"cost":{"total":0.000123}}`),
	})
	views := []accounting.AttemptView{{State: "completed", Accounting: a.finish()}}
	for _, tc := range []struct {
		limit accounting.Limit
		want  string
	}{
		{accounting.Limit{Kind: "tokens", Maximum: "6"}, "budget-exhausted"},
		{accounting.Limit{Kind: "tokens", Maximum: "7"}, "missing-accounting"},
		{accounting.Limit{Kind: "tokens", Maximum: "6", Fidelity: "metered"}, "missing-accounting"},
		{accounting.Limit{Kind: "cost", Currency: "USD", Basis: "api-equivalent", Maximum: "1"}, "missing-accounting"},
	} {
		if err := accounting.CheckLimit(views, tc.limit, true); err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("limit %+v returned %v, want %s", tc.limit, err, tc.want)
		}
	}
}

func TestPiCostExtraction(t *testing.T) {
	for _, tc := range []struct {
		name       string
		usage      string
		wantCost   bool
		wantAmount string
	}{
		{"positive cost", `{"input":5,"output":1,"cost":{"total":0.000123}}`, true, "0.000123"},
		{"zero cost not published", `{"input":5,"output":1,"cost":{"total":0}}`, false, ""},
		{"negative cost rejected", `{"input":5,"output":1,"cost":{"total":-0.01}}`, false, ""},
		{"missing cost", `{"input":5,"output":1}`, false, ""},
		{"null cost", `{"input":5,"output":1,"cost":null}`, false, ""},
		{"large cost", `{"input":100,"output":50,"cost":{"total":12.345678}}`, true, "12.345678"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			a := newPiAccounting("1.0.0", piParams{})
			a.message(rpcMessage{
				Role: "assistant", Provider: "test", ResponseID: "resp-1",
				Usage: json.RawMessage(tc.usage),
			})
			snapshot := a.finish()
			hasCost := false
			for _, entry := range snapshot.Entries {
				if len(entry.Costs) > 0 {
					hasCost = true
					if tc.wantCost {
						if entry.Costs[0].Currency != "USD" {
							t.Errorf("currency = %s, want USD", entry.Costs[0].Currency)
						}
						if entry.Costs[0].Basis != "unspecified" {
							t.Errorf("basis = %s, want unspecified", entry.Costs[0].Basis)
						}
						if entry.Costs[0].Amount.Collected == nil {
							t.Fatal("cost reading missing")
						}
						if string(entry.Costs[0].Amount.Collected.Value) != tc.wantAmount {
							t.Errorf("amount = %s, want %s", entry.Costs[0].Amount.Collected.Value, tc.wantAmount)
						}
						if entry.Costs[0].Amount.Collected.Fidelity != "provider-estimate" {
							t.Errorf("fidelity = %s, want provider-estimate", entry.Costs[0].Amount.Collected.Fidelity)
						}
					}
				}
			}
			if hasCost != tc.wantCost {
				t.Errorf("cost published = %v, want %v", hasCost, tc.wantCost)
			}
		})
	}
}

func TestPiNonmonotonicCountersRejected(t *testing.T) {
	for _, tc := range []struct {
		name   string
		before string
		after  string
		want   string
	}{
		{"normal increase", `{"input":10,"output":5,"cacheRead":2,"cacheWrite":1,"total":18}`,
			`{"input":15,"output":8,"cacheRead":4,"cacheWrite":2,"total":29}`, "11"},
		{"regression rejected", `{"input":10,"output":5,"cacheRead":2,"cacheWrite":1,"total":18}`,
			`{"input":8,"output":5,"cacheRead":2,"cacheWrite":1,"total":16}`, ""},
		{"missing counters after", `{"input":10,"output":5,"cacheRead":2,"cacheWrite":1,"total":18}`, `{}`, ""},
		{"session id changed", `{"input":10,"output":5,"cacheRead":2,"cacheWrite":1,"total":18}`,
			`{"input":15,"output":8,"cacheRead":4,"cacheWrite":2,"total":29}`, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			a := newPiAccounting("1.0.0", piParams{})
			before := decodePiStats(t, tc.before)
			after := decodePiStats(t, tc.after)
			if tc.name == "session id changed" {
				after.SessionID = "different-session"
			}
			a.reconcile(before, after, "session", false)
			checkPiTotal(t, a.finish(), tc.want)
		})
	}
}

func TestPiAbsentVsExplicitZero(t *testing.T) {
	a := newPiAccounting("1.0.0", piParams{})
	// Message with explicit zero output and all cache fields present
	a.message(rpcMessage{
		Role: "assistant", Provider: "test", ResponseID: "resp-1",
		Usage: json.RawMessage(`{"input":5,"output":0,"cacheRead":0,"cacheWrite":0,"totalTokens":5}`),
	})
	snapshot := a.finish()
	summary, err := accounting.SummarizeAccounting([]accounting.AttemptView{{State: "completed", Accounting: snapshot}})
	if err != nil {
		t.Fatal(err)
	}
	// Explicit zero output should be preserved as a known zero
	if output := summary.TokenDimensions.Output.KnownSubtotal; output == nil || *output != "0" {
		t.Errorf("explicit zero output lost, got %v", output)
	}
	// Explicit zero cache read is a known zero (the provider confirmed no cache reads)
	if summary.TokenDimensions.CacheRead.KnownSubtotal == nil || *summary.TokenDimensions.CacheRead.KnownSubtotal != "0" {
		t.Errorf("explicit zero cacheRead was lost, got %v", summary.TokenDimensions.CacheRead.KnownSubtotal)
	}

	// A message with absent (nil) cache dimensions should leave them unknown
	b := newPiAccounting("1.0.0", piParams{})
	b.message(rpcMessage{
		Role: "assistant", Provider: "test", ResponseID: "resp-2",
		// totalTokens present but cache fields absent
		Usage: json.RawMessage(`{"output":3,"totalTokens":3}`),
	})
	bSnapshot := b.finish()
	bSummary, err := accounting.SummarizeAccounting([]accounting.AttemptView{{State: "completed", Accounting: bSnapshot}})
	if err != nil {
		t.Fatal(err)
	}
	// Absent cache reads from piCounts (nil pointer) should remain unavailable
	if bSummary.TokenDimensions.CacheRead.KnownSubtotal != nil {
		t.Error("absent cache read became known when dimensions were missing")
	}
	// Absent input (no normalization possible without cacheRead/cacheWrite) should remain unavailable
	if bSummary.TokenDimensions.Input.KnownSubtotal != nil {
		t.Error("inclusive input inferred with missing cache dimensions")
	}
}

func TestPiCompactionUsageAttribution(t *testing.T) {
	a := newPiAccounting("1.0.0", piParams{})
	// First assistant message
	a.message(rpcMessage{
		Role: "assistant", Provider: "test", Model: "model-1", ResponseModel: "model-1", ResponseID: "resp-1",
		Usage: json.RawMessage(`{"input":10,"output":5,"cacheRead":0,"cacheWrite":0,"totalTokens":15}`),
	})
	// Compaction happens
	a.compaction("entry-kept", json.RawMessage(`{"input":8,"output":3,"cacheRead":0,"cacheWrite":0,"totalTokens":11}`))
	// Another assistant message
	a.message(rpcMessage{
		Role: "assistant", Provider: "test", Model: "model-1", ResponseModel: "model-1", ResponseID: "resp-2",
		Usage: json.RawMessage(`{"input":6,"output":2,"cacheRead":0,"cacheWrite":0,"totalTokens":8}`),
	})
	
	snapshot := a.finish()
	checkPiTotal(t, snapshot, "34")
	
	// Verify we have entries from multiple sources
	sources := make(map[string]bool)
	for _, entry := range snapshot.Entries {
		if entry.Tokens != nil && entry.Tokens.Total.Collected != nil {
			sources[entry.Tokens.Total.Collected.Source] = true
		}
	}
	for _, want := range []string{"pi-assistant-usage", "pi-compaction-usage"} {
		if !sources[want] {
			t.Errorf("missing source %s", want)
		}
	}
}

func TestPiDuplicateEventsIgnored(t *testing.T) {
	a := newPiAccounting("1.0.0", piParams{})
	msg := rpcMessage{
		Role: "assistant", Provider: "test", ResponseID: "resp-1",
		Usage: json.RawMessage(`{"input":10,"output":5,"cacheRead":0,"cacheWrite":0,"totalTokens":15}`),
	}
	// Record same message twice
	a.message(msg)
	first, _ := a.recorder.Snapshot()
	a.message(msg)
	second, _ := a.recorder.Snapshot()
	
	if first.Revision != second.Revision {
		t.Error("duplicate observation advanced revision")
	}
	checkPiTotal(t, first, "15")
	checkPiTotal(t, second, "15")
}

func TestPiMissingBaselineWithResumedSession(t *testing.T) {
	a := newPiAccounting("1.0.0", piParams{})
	// No baseline (nil), but we have final stats
	// Without a reliable baseline, the delta remains unknown
	a.reconcile(nil, decodePiStats(t, `{"input":10,"output":5,"cacheRead":2,"cacheWrite":1,"total":18}`), "session", false)
	snapshot := a.finish()
	
	// Without a reliable baseline, the delta remains unknown
	checkPiTotal(t, snapshot, "")
}

func TestPiPartialFailurePreservesUsage(t *testing.T) {
	a := newPiAccounting("1.0.0", piParams{})
	// Record partial usage before failure
	a.message(rpcMessage{
		Role: "assistant", Provider: "test", ResponseID: "resp-1",
		Usage: json.RawMessage(`{"input":10,"output":5,"cacheRead":0,"cacheWrite":0,"totalTokens":15}`),
	})
	// Failed reconciliation should not lose the observed usage
	a.reconcile(
		decodePiStats(t, `{"input":0,"output":0,"cacheRead":0,"cacheWrite":0,"total":0}`),
		decodePiStats(t, `{"input":8,"output":3,"cacheRead":0,"cacheWrite":0,"total":11}`),
		"session", false)
	
	snapshot := a.finish()
	// Should have at least the observed 15 tokens
	checkPiTotal(t, snapshot, "15")
}
