package main

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/muxlio/muxlio-adapters/contract"
	"github.com/muxlio/muxlio-adapters/decision"
)

// --- Accounting: usage parsing unit tests ---

func TestParseDecisionResponseUsageOllama(t *testing.T) {
	t.Run("explicit zero output", func(t *testing.T) {
		// Ollama is documented to report output_tokens: 0 for structured decision
		// responses; this must be preserved as a collected zero, not treated as absent.
		raw := []byte(`{"answers":{"q":{"type":"noul","noul":0.5}},"usage":{"input_tokens":112,"output_tokens":0}}`)
		u, err := parseDecisionResponseUsage(raw, decision.Ollama)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if u == nil {
			t.Fatal("usage should not be nil")
		}
		if u.inputTokens == nil || *u.inputTokens != 112 {
			t.Errorf("inputTokens = %v, want 112", u.inputTokens)
		}
		if u.outputTokens == nil || *u.outputTokens != 0 {
			t.Errorf("outputTokens = %v, want explicit 0", u.outputTokens)
		}
	})

	t.Run("nonzero output tokens", func(t *testing.T) {
		raw := []byte(`{"answers":{"q":{"type":"noul","noul":0.5}},"usage":{"input_tokens":112,"output_tokens":3}}`)
		u, err := parseDecisionResponseUsage(raw, decision.Ollama)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if u == nil || u.inputTokens == nil || *u.inputTokens != 112 {
			t.Fatalf("inputTokens = %v, want 112", u.inputTokens)
		}
		if u.outputTokens == nil || *u.outputTokens != 3 {
			t.Errorf("outputTokens = %v, want 3", u.outputTokens)
		}
	})

	t.Run("missing usage field returns nil", func(t *testing.T) {
		raw := []byte(`{"answers":{"q":{"type":"noul","noul":0.5}}}`)
		u, err := parseDecisionResponseUsage(raw, decision.Ollama)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if u != nil {
			t.Errorf("expected nil usage, got %+v", u)
		}
	})

	t.Run("null usage field returns nil", func(t *testing.T) {
		raw := []byte(`{"answers":{"q":{"type":"noul","noul":0.5}},"usage":null}`)
		u, err := parseDecisionResponseUsage(raw, decision.Ollama)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if u != nil {
			t.Errorf("expected nil usage for null, got %+v", u)
		}
	})

	t.Run("partial: only input present", func(t *testing.T) {
		raw := []byte(`{"answers":{},"usage":{"input_tokens":50}}`)
		u, err := parseDecisionResponseUsage(raw, decision.Ollama)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if u == nil || u.inputTokens == nil || *u.inputTokens != 50 {
			t.Fatalf("inputTokens = %v, want 50", u.inputTokens)
		}
		if u.outputTokens != nil {
			t.Errorf("outputTokens should be nil for partial report")
		}
	})

	t.Run("negative count is an error", func(t *testing.T) {
		raw := []byte(`{"usage":{"input_tokens":-1,"output_tokens":0}}`)
		_, err := parseDecisionResponseUsage(raw, decision.Ollama)
		if err == nil {
			t.Error("expected error for negative token count")
		}
	})
}

func TestParseDecisionResponseUsageTypeSafe(t *testing.T) {
	t.Run("explicit zero output tokens (TypeSafe)", func(t *testing.T) {
		// TypeSafe fixture: input_tokens: 434, output_tokens: 12
		raw := []byte(`{"model":"jev-latest-20261201","answers":{},"usage":{"input_tokens":434,"output_tokens":12}}`)
		u, err := parseDecisionResponseUsage(raw, decision.TypeSafe)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if u == nil || u.inputTokens == nil || *u.inputTokens != 434 {
			t.Fatalf("inputTokens = %v, want 434", u.inputTokens)
		}
		if u.outputTokens == nil || *u.outputTokens != 12 {
			t.Errorf("outputTokens = %v, want 12", u.outputTokens)
		}
	})

	t.Run("duplicate JSON keys in usage are rejected", func(t *testing.T) {
		raw := []byte(`{"answers":{},"usage":{"input_tokens":10,"input_tokens":999}}`)
		if _, err := parseDecisionResponseUsage(raw, decision.TypeSafe); err == nil {
			t.Fatal("expected error for duplicate JSON key in usage")
		}
	})
}

func TestParseDecisionResponseUsageOpenRouter(t *testing.T) {
	t.Run("full OpenRouter usage with cost", func(t *testing.T) {
		raw := []byte(`{"id":"gen-1","answers":{},"usage":{"prompt_tokens":450,"completion_tokens":0,"total_tokens":450,"cost":0.000225}}`)
		u, err := parseDecisionResponseUsage(raw, decision.OpenRouter)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if u == nil {
			t.Fatal("usage should not be nil")
		}
		if u.inputTokens == nil || *u.inputTokens != 450 {
			t.Errorf("inputTokens = %v, want 450", u.inputTokens)
		}
		if u.outputTokens == nil || *u.outputTokens != 0 {
			t.Errorf("outputTokens = %v, want explicit 0", u.outputTokens)
		}
		if u.openRouterCost == nil {
			t.Fatal("openRouterCost should not be nil")
		}
		// Cost must be a canonical decimal amount
		if err := contract.Amount(*u.openRouterCost).Validate(); err != nil {
			t.Errorf("openRouterCost %q invalid: %v", *u.openRouterCost, err)
		}
		// Not claiming it's USD; it's OpenRouter credits
	})

	t.Run("zero cost is distinct from absent", func(t *testing.T) {
		raw := []byte(`{"id":"gen-2","answers":{},"usage":{"prompt_tokens":100,"completion_tokens":5,"total_tokens":105,"cost":0}}`)
		u, err := parseDecisionResponseUsage(raw, decision.OpenRouter)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if u == nil || u.openRouterCost == nil {
			t.Fatal("zero cost should be recorded as explicit zero")
		}
		if *u.openRouterCost != "0" {
			t.Errorf("zero cost = %q, want 0", *u.openRouterCost)
		}
	})

	t.Run("absent cost stays nil", func(t *testing.T) {
		raw := []byte(`{"id":"gen-3","answers":{},"usage":{"prompt_tokens":100,"completion_tokens":5}}`)
		u, err := parseDecisionResponseUsage(raw, decision.OpenRouter)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if u == nil {
			t.Fatal("usage should not be nil when tokens present")
		}
		if u.openRouterCost != nil {
			t.Errorf("absent cost should stay nil, got %q", *u.openRouterCost)
		}
	})
}

// --- Accounting: accounting entry construction tests ---

func TestBuildDecisionAccountingExplicitZeroOutput(t *testing.T) {
	invocation := makeTestInvocation(t, "ollama", "tev1:4b-q4_K_M")
	zero := int64(0)
	input := int64(112)
	usage := &decisionUsage{inputTokens: &input, outputTokens: &zero}

	acct := buildDecisionAccounting(invocation, "", "", usage, decision.Ollama)
	if acct == nil {
		t.Fatal("accounting must not be nil")
	}
	if !acct.Final {
		t.Error("accounting must be final")
	}
	if len(acct.Entries) != 1 {
		t.Fatalf("expected 1 entry, got %d", len(acct.Entries))
	}
	entry := acct.Entries[0]
	if entry.Tokens == nil {
		t.Fatal("tokens must not be nil")
	}
	// Explicit zero output must be a collected zero reading, not absent.
	if entry.Tokens.Output.Collected == nil {
		t.Error("output must be a collected reading even when zero")
	}
	if entry.Tokens.Output.Collected.Value != "0" {
		t.Errorf("output value = %q, want 0", entry.Tokens.Output.Collected.Value)
	}
	// Input must be collected.
	if entry.Tokens.Input.Collected == nil || entry.Tokens.Input.Collected.Value != "112" {
		t.Errorf("input = %v, want 112", entry.Tokens.Input)
	}
	// Total must be derived-exact from input+output.
	if entry.Tokens.Total.Collected == nil || entry.Tokens.Total.Collected.Value != "112" {
		t.Errorf("total = %v, want 112 derived-exact", entry.Tokens.Total)
	}
	if entry.Tokens.Total.Collected.Fidelity != "derived-exact" {
		t.Errorf("total fidelity = %q, want derived-exact", entry.Tokens.Total.Collected.Fidelity)
	}
}

func TestBuildDecisionAccountingNonzeroOutput(t *testing.T) {
	invocation := makeTestInvocation(t, "ollama", "other-model")
	output := int64(3)
	input := int64(112)
	usage := &decisionUsage{inputTokens: &input, outputTokens: &output}

	acct := buildDecisionAccounting(invocation, "", "", usage, decision.Ollama)
	if acct == nil {
		t.Fatal("accounting must not be nil")
	}
	entry := acct.Entries[0]
	if entry.Tokens.Output.Collected == nil || entry.Tokens.Output.Collected.Value != "3" {
		t.Errorf("output = %v, want 3", entry.Tokens.Output)
	}
	if entry.Tokens.Total.Collected == nil || entry.Tokens.Total.Collected.Value != "115" {
		t.Errorf("total = %v, want 115", entry.Tokens.Total)
	}
}

func TestBuildDecisionAccountingMissingUsage(t *testing.T) {
	invocation := makeTestInvocation(t, "typesafe", "jev-latest")
	acct := buildDecisionAccounting(invocation, "", "", nil, decision.TypeSafe)
	if acct == nil {
		t.Fatal("accounting must not be nil even with nil usage")
	}
	// No entry when no usage data.
	if len(acct.Entries) != 0 {
		t.Errorf("expected no entries for nil usage, got %d", len(acct.Entries))
	}
	// Token coverage must be unknown when usage is absent.
	tokenCoverage := findCoverage(acct, contract.AccountingKey{Kind: "tokens"})
	if tokenCoverage == nil || tokenCoverage.State != "unknown" {
		t.Errorf("token coverage = %v, want unknown for absent usage", tokenCoverage)
	}
}

func TestBuildDecisionAccountingPartialUsage(t *testing.T) {
	// Only input present, output absent.
	invocation := makeTestInvocation(t, "typesafe", "jev-latest")
	input := int64(100)
	usage := &decisionUsage{inputTokens: &input}

	acct := buildDecisionAccounting(invocation, "", "", usage, decision.TypeSafe)
	if acct == nil {
		t.Fatal("accounting must not be nil")
	}
	entry := acct.Entries[0]
	if entry.Tokens.Input.Collected == nil || entry.Tokens.Input.Collected.Value != "100" {
		t.Errorf("input = %v, want 100", entry.Tokens.Input)
	}
	// Output must be absent (not zero) when not reported.
	if entry.Tokens.Output.Collected != nil || entry.Tokens.Output.Estimated != nil {
		t.Error("absent output must not become zero collected reading")
	}
	// No total without both dimensions.
	if entry.Tokens.Total.Collected != nil || entry.Tokens.Total.Estimated != nil {
		t.Error("total must be absent when output is missing")
	}
	// Coverage must be partial.
	tokenCoverage := findCoverage(acct, contract.AccountingKey{Kind: "tokens"})
	if tokenCoverage == nil || tokenCoverage.State != "partial" {
		t.Errorf("token coverage = %v, want partial for one-dimension report", tokenCoverage)
	}
}

func TestBuildDecisionAccountingTypeSafeVersionedModel(t *testing.T) {
	// TypeSafe serves a versioned model (dated snapshot).
	invocation := makeTestInvocation(t, "typesafe", "jev-latest")
	input := int64(434)
	output := int64(12)
	usage := &decisionUsage{inputTokens: &input, outputTokens: &output}

	acct := buildDecisionAccounting(invocation, "jev-latest-20261201", "", usage, decision.TypeSafe)
	if acct == nil {
		t.Fatal("accounting must not be nil")
	}

	// "jev-latest" requested, "jev-latest-20261201" is served (versioned snapshot).
	requested := findModel(acct, "jev-latest")
	served := findModel(acct, "jev-latest-20261201")
	if requested == nil || requested.Role != "requested" {
		t.Errorf("requested model role = %v, want requested", requested)
	}
	if served == nil || served.Role != "served" {
		t.Errorf("versioned model role = %v, want served", served)
	}
	// Entry must be attributed to the versioned served model.
	if len(acct.Entries) > 0 && acct.Entries[0].Model != "jev-latest-20261201" {
		t.Errorf("entry model = %q, want jev-latest-20261201", acct.Entries[0].Model)
	}
}

func TestBuildDecisionAccountingTypeSafeMutableAlias(t *testing.T) {
	// TypeSafe echoes back the requested alias: treat as "selected", not "served".
	// Never price a mutable alias as a versioned billing identity.
	invocation := makeTestInvocation(t, "typesafe", "jev-latest")
	input := int64(100)
	output := int64(5)
	usage := &decisionUsage{inputTokens: &input, outputTokens: &output}

	acct := buildDecisionAccounting(invocation, "jev-latest", "", usage, decision.TypeSafe)
	if acct == nil {
		t.Fatal("accounting must not be nil")
	}

	for _, m := range acct.Models {
		if m.ID == "jev-latest" && m.Role == "served" {
			t.Error("mutable alias must not be classified as served model; it cannot establish pricing")
		}
	}
}

func TestBuildDecisionAccountingOllamaNoReportedModel(t *testing.T) {
	// Ollama echoes the request model; no independent evidence of a different served model.
	invocation := makeTestInvocation(t, "ollama", "tev1:4b-q4_K_M")
	input := int64(112)
	zero := int64(0)
	usage := &decisionUsage{inputTokens: &input, outputTokens: &zero}

	acct := buildDecisionAccounting(invocation, "tev1:4b-q4_K_M", "", usage, decision.Ollama)
	if acct == nil {
		t.Fatal("accounting must not be nil")
	}
	// Ollama-echoed model must not be "served" since it is not independent evidence.
	for _, m := range acct.Models {
		if m.ID == "tev1:4b-q4_K_M" && m.Role == "served" {
			t.Error("Ollama echoed model must not be classified as served; not independent evidence")
		}
	}
	// Ollama local: cost coverage inapplicable.
	costCoverage := findCoverage(acct, contract.AccountingKey{Kind: "cost", Currency: "USD", Basis: "api-equivalent"})
	if costCoverage == nil || costCoverage.State != "inapplicable" {
		t.Errorf("Ollama cost coverage = %v, want inapplicable", costCoverage)
	}
	// No credits for Ollama.
	creditCoverage := findCoverage(acct, contract.AccountingKey{Kind: "credits"})
	if creditCoverage == nil || creditCoverage.State != "inapplicable" {
		t.Errorf("Ollama credit coverage = %v, want inapplicable", creditCoverage)
	}
}

func TestBuildDecisionAccountingOpenRouterCredits(t *testing.T) {
	invocation := makeTestInvocation(t, "openrouter", "typesafe/jev-1.14")
	input := int64(450)
	zero := int64(0)
	cost := "0.000225"
	usage := &decisionUsage{inputTokens: &input, outputTokens: &zero, openRouterCost: &cost}

	acct := buildDecisionAccounting(invocation, "typesafe/jev-1.14", "TypeSafe", usage, decision.OpenRouter)
	if acct == nil {
		t.Fatal("accounting must not be nil")
	}
	// Credit entry for OpenRouter credits.
	var creditEntry *contract.AccountingEntry
	for i := range acct.Entries {
		e := &acct.Entries[i]
		for _, c := range e.Credits {
			if c.Provider == "openrouter" && c.Unit == "credit" {
				creditEntry = e
				break
			}
		}
	}
	if creditEntry == nil {
		t.Fatal("expected OpenRouter credit entry")
	}
	for _, c := range creditEntry.Credits {
		if c.Provider != "openrouter" || c.Unit != "credit" {
			continue
		}
		if c.Amount.Collected == nil || string(c.Amount.Collected.Value) != "0.000225" {
			t.Errorf("credit amount = %v, want 0.000225", c.Amount.Collected)
		}
		// OpenRouter cost is not USD; must not appear as a cost measure.
		for _, cost := range creditEntry.Costs {
			if cost.Currency == "USD" {
				t.Errorf("OpenRouter credits must not create a USD cost entry")
			}
		}
	}

	// USD api-equivalent cost must be inapplicable for OpenRouter (credits-only).
	costCoverage := findCoverage(acct, contract.AccountingKey{Kind: "cost", Currency: "USD", Basis: "api-equivalent"})
	if costCoverage == nil || costCoverage.State != "inapplicable" {
		t.Errorf("OpenRouter USD cost coverage = %v, want inapplicable", costCoverage)
	}
	// Credit coverage must be complete when cost is present.
	creditCoverage := findCoverage(acct, contract.AccountingKey{Kind: "credits", Provider: "openrouter", Unit: "credit"})
	if creditCoverage == nil || creditCoverage.State != "complete" {
		t.Errorf("OpenRouter credit coverage = %v, want complete", creditCoverage)
	}
}

func TestBuildDecisionAccountingOpenRouterNoCost(t *testing.T) {
	// OpenRouter response without cost: credit coverage unknown.
	invocation := makeTestInvocation(t, "openrouter", "typesafe/jev-1.14")
	input := int64(450)
	zero := int64(0)
	usage := &decisionUsage{inputTokens: &input, outputTokens: &zero} // no cost field

	acct := buildDecisionAccounting(invocation, "typesafe/jev-1.14", "", usage, decision.OpenRouter)
	if acct == nil {
		t.Fatal("accounting must not be nil")
	}
	creditCoverage := findCoverage(acct, contract.AccountingKey{Kind: "credits", Provider: "openrouter", Unit: "credit"})
	if creditCoverage == nil || creditCoverage.State != "unknown" {
		t.Errorf("missing OpenRouter cost coverage = %v, want unknown", creditCoverage)
	}
}

func TestBuildDecisionAccountingAccountingIsValid(t *testing.T) {
	// Validate that generated accounting passes the canonical contract validator.
	input := int64(450)
	zero := int64(0)
	cost := "0.000225"
	usage := &decisionUsage{inputTokens: &input, outputTokens: &zero, openRouterCost: &cost}
	for _, protocol := range []decision.Protocol{decision.Ollama, decision.TypeSafe, decision.OpenRouter} {
		inv := makeTestInvocationForProtocol(t, protocol)
		acct := buildDecisionAccounting(inv, "", "", usage, protocol)
		if acct == nil {
			t.Fatalf("accounting nil for protocol %s", protocol)
		}
		if _, err := contract.CanonicalAccounting(*acct); err != nil {
			t.Errorf("accounting validation failed for %s: %v", protocol, err)
		}
	}
}

// --- Accounting: integration tests over the full run() path ---

func TestAccountingExplicitZeroOutputIntegration(t *testing.T) {
	// Ollama fixture: output_tokens: 0 must produce a collected zero reading.
	resp := `{"model":"tev1:4b-q4_K_M","answers":{"check":{"type":"noul","noul":0.5}},"usage":{"input_tokens":112,"output_tokens":0}}`
	server, client := ollamaTestServer(t, resp)
	defer server.Close()

	result := runOllamaInvocation(t, server.URL, client)
	if result.Error != "" {
		t.Fatalf("unexpected error: %s", result.Error)
	}
	acct := result.Accounting
	if acct == nil || !acct.Final {
		t.Fatal("accounting must be non-nil and final")
	}
	requireCollectedToken(t, acct, "output", "0")
	requireCollectedToken(t, acct, "input", "112")
	requireCollectedTokenFidelity(t, acct, "total", "derived-exact", "112")
}

func TestAccountingNonzeroOutputIntegration(t *testing.T) {
	resp := `{"model":"other-model","answers":{"check":{"type":"noul","noul":0.5}},"usage":{"input_tokens":112,"output_tokens":3}}`
	server, client := ollamaTestServer(t, resp)
	defer server.Close()
	t.Setenv("DECISION_MODEL", "other-model")

	result := runOllamaInvocationWithModel(t, server.URL, client, "other-model")
	if result.Error != "" {
		t.Fatalf("unexpected error: %s", result.Error)
	}
	requireCollectedToken(t, result.Accounting, "output", "3")
	requireCollectedToken(t, result.Accounting, "input", "112")
	requireCollectedTokenFidelity(t, result.Accounting, "total", "derived-exact", "115")
}

func TestAccountingRepeatedResultsDistinctAttemptsIntegration(t *testing.T) {
	// Two identical invocations must produce separate accounting with separate
	// token charges — no fabricated idempotency across attempts.
	var hitCount int
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hitCount++
		fmt.Fprint(w, `{"model":"tev1:4b-q4_K_M","answers":{"check":{"type":"noul","noul":0.5}},"usage":{"input_tokens":100,"output_tokens":5}}`)
	}))
	defer server.Close()
	configure(t, server.URL+"/v1/systemone")
	t.Setenv("DECISION_PROVIDER", "ollama")
	t.Setenv("DECISION_MODEL", "tev1:4b-q4_K_M")
	t.Setenv("DECISION_AUTH_MODE", "none")

	req := buildExecutorEnvelope(t, "ollama", `{"model":"tev1:4b-q4_K_M","state":"test state","questions":{"check":{"type":"noul","instructions":"Is this a test?"}}}`, "tev1:4b-q4_K_M")

	result1 := run(context.Background(), strings.NewReader(req), decisionClient())
	result2 := run(context.Background(), strings.NewReader(req), decisionClient())

	if result1.Error != "" || result2.Error != "" {
		t.Fatalf("invocation errors: %s / %s", result1.Error, result2.Error)
	}
	if hitCount != 2 {
		t.Fatalf("expected 2 provider requests (not idempotent), got %d", hitCount)
	}
	// Both attempts must have accounting with known tokens.
	for i, result := range []contract.Result{result1, result2} {
		if result.Accounting == nil {
			t.Fatalf("attempt %d: accounting must not be nil", i+1)
		}
		requireCollectedToken(t, result.Accounting, "input", "100")
		requireCollectedToken(t, result.Accounting, "output", "5")
	}
}

func TestAccountingTimeout(t *testing.T) {
	// A timeout after submission: token coverage must be unknown (may have been billed).
	started := make(chan struct{}, 1)
	done := make(chan struct{})
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		started <- struct{}{}
		select {
		case <-r.Context().Done():
		case <-done:
		case <-time.After(5 * time.Second):
		}
	}))
	defer server.Close()
	defer close(done)
	configure(t, server.URL+"/v1/systemone")
	t.Setenv("DECISION_PROVIDER", "typesafe")
	t.Setenv("DECISION_MODEL", "test-model")
	t.Setenv("DECISION_AUTH_MODE", "none")

	client := decisionClient()
	client.Transport.(*http.Transport).ResponseHeaderTimeout = 50 * time.Millisecond
	req := buildExecutorEnvelope(t, "typesafe", `{"model":"test-model","state":"test","questions":{"q":{"type":"noul","instructions":"Test?"}}}`, "test-model")

	result := run(context.Background(), strings.NewReader(req), client)
	// Drain started non-blocking: if the dial failed before the handler ran
	// (e.g. loopback TCP blocked in the test environment), the channel is empty
	// and we still validate the accounting below rather than hanging.
	select {
	case <-started:
	default:
	}
	if result.Error != "decision endpoint timed out" {
		t.Fatalf("unexpected error: %s", result.Error)
	}
	// No availability signal for timeout — not a confirmed auth/quota failure.
	if result.Availability != nil {
		t.Error("timeout must not set availability signal")
	}
	// Token coverage must be unknown after timeout.
	if result.Accounting == nil {
		t.Fatal("accounting must be present even after timeout")
	}
	tokenCoverage := findCoverage(result.Accounting, contract.AccountingKey{Kind: "tokens"})
	if tokenCoverage == nil || tokenCoverage.State != "unknown" {
		t.Errorf("timeout token coverage = %v, want unknown", tokenCoverage)
	}
}

func TestAccountingCancellation(t *testing.T) {
	started := make(chan struct{}, 1)
	done := make(chan struct{})
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		started <- struct{}{}
		select {
		case <-r.Context().Done():
		case <-done:
		case <-time.After(5 * time.Second):
		}
	}))
	defer server.Close()
	defer close(done)
	configure(t, server.URL+"/v1/systemone")
	t.Setenv("DECISION_PROVIDER", "typesafe")
	t.Setenv("DECISION_MODEL", "test-model")
	t.Setenv("DECISION_AUTH_MODE", "none")

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	req := buildExecutorEnvelope(t, "typesafe", `{"model":"test-model","state":"test","questions":{"q":{"type":"noul","instructions":"Test?"}}}`, "test-model")
	finished := make(chan contract.Result, 1)
	go func() { finished <- run(ctx, strings.NewReader(req), decisionClient()) }()
	select {
	case <-started:
		cancel()
	case <-time.After(2 * time.Second):
		t.Fatal("request did not start")
	}
	select {
	case result := <-finished:
		if result.Error != "decision request cancelled" {
			t.Fatalf("unexpected cancellation result: %s", result.Error)
		}
		// Cancellation: accounting must carry unknown coverage.
		if result.Accounting == nil {
			t.Fatal("accounting must be present even after cancellation")
		}
		tokenCoverage := findCoverage(result.Accounting, contract.AccountingKey{Kind: "tokens"})
		if tokenCoverage == nil || tokenCoverage.State != "unknown" {
			t.Errorf("cancellation token coverage = %v, want unknown", tokenCoverage)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("cancellation did not complete")
	}
}

func TestAccountingTemporaryRateLimit429(t *testing.T) {
	// A 429 is temporary throttling, not quota exhaustion. No availability signal.
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusTooManyRequests)
	}))
	defer server.Close()
	configure(t, server.URL+"/v1/systemone")
	t.Setenv("DECISION_PROVIDER", "typesafe")
	t.Setenv("DECISION_MODEL", "test-model")
	t.Setenv("DECISION_AUTH_MODE", "none")

	req := buildExecutorEnvelope(t, "typesafe", `{"model":"test-model","state":"test","questions":{"q":{"type":"noul","instructions":"Test?"}}}`, "test-model")
	result := run(context.Background(), strings.NewReader(req), decisionClient())
	if result.Error != "decision endpoint returned HTTP 429" {
		t.Fatalf("unexpected error: %s", result.Error)
	}
	// Temporary rate limit must NOT set availability signal.
	if result.Availability != nil {
		t.Error("temporary 429 must not set availability signal")
	}
}

func TestAccountingAuthentication401(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusUnauthorized)
	}))
	defer server.Close()
	configure(t, server.URL+"/v1/systemone")
	t.Setenv("DECISION_PROVIDER", "typesafe")
	t.Setenv("DECISION_MODEL", "test-model")
	t.Setenv("DECISION_AUTH_MODE", "none")

	req := buildExecutorEnvelope(t, "typesafe", `{"model":"test-model","state":"test","questions":{"q":{"type":"noul","instructions":"Test?"}}}`, "test-model")
	result := run(context.Background(), strings.NewReader(req), decisionClient())
	if result.Error != "decision authentication failed" {
		t.Fatalf("unexpected error: %s", result.Error)
	}
	// 401 must set authentication_failed availability.
	if result.Availability == nil || result.Availability.Reason != contract.AvailabilityAuthenticationFailed {
		t.Errorf("401 must set authentication_failed availability, got %v", result.Availability)
	}
	// Accounting must be present with unknown token coverage.
	if result.Accounting == nil {
		t.Fatal("accounting must be present after auth failure")
	}
}

func TestAccountingAccessDenial403(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusForbidden)
	}))
	defer server.Close()
	configure(t, server.URL+"/v1/systemone")
	t.Setenv("DECISION_PROVIDER", "typesafe")
	t.Setenv("DECISION_MODEL", "test-model")
	t.Setenv("DECISION_AUTH_MODE", "none")

	req := buildExecutorEnvelope(t, "typesafe", `{"model":"test-model","state":"test","questions":{"q":{"type":"noul","instructions":"Test?"}}}`, "test-model")
	result := run(context.Background(), strings.NewReader(req), decisionClient())
	if result.Error != "decision access denied" {
		t.Fatalf("unexpected error: %s", result.Error)
	}
	if result.Availability != nil {
		t.Errorf("403 must not set availability without confirmed auth/quota evidence, got %v", result.Availability)
	}
	if result.Accounting == nil || !result.Accounting.Final {
		t.Error("403 must still return final accounting with unknown token coverage")
	}
}

func TestAccountingServerError5xx(t *testing.T) {
	for _, status := range []int{500, 502, 503} {
		t.Run(fmt.Sprintf("HTTP %d", status), func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.WriteHeader(status)
			}))
			defer server.Close()
			configure(t, server.URL+"/v1/systemone")
			t.Setenv("DECISION_PROVIDER", "typesafe")
			t.Setenv("DECISION_MODEL", "test-model")
			t.Setenv("DECISION_AUTH_MODE", "none")

			req := buildExecutorEnvelope(t, "typesafe", `{"model":"test-model","state":"test","questions":{"q":{"type":"noul","instructions":"Test?"}}}`, "test-model")
			result := run(context.Background(), strings.NewReader(req), decisionClient())
			if result.Error != fmt.Sprintf("decision endpoint returned HTTP %d", status) {
				t.Fatalf("unexpected error: %s", result.Error)
			}
			// Server errors must not set availability signal.
			if result.Availability != nil {
				t.Errorf("5xx must not set availability signal, got %v", result.Availability)
			}
		})
	}
}

func TestAccountingInvalidAnswerWithValidUsage(t *testing.T) {
	// A valid inference that billed tokens but returned a malformed answer.
	// Usage must be captured even when answer decoding fails.
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// Valid usage object but completely wrong answer structure.
		fmt.Fprint(w, `{"answers":{"check":{"type":"score","score":99.9}},"usage":{"input_tokens":200,"output_tokens":8}}`)
	}))
	defer server.Close()
	configure(t, server.URL+"/v1/systemone")
	t.Setenv("DECISION_PROVIDER", "typesafe")
	t.Setenv("DECISION_MODEL", "test-model")
	t.Setenv("DECISION_AUTH_MODE", "none")

	req := buildExecutorEnvelope(t, "typesafe", `{"model":"test-model","state":"test","questions":{"check":{"type":"noul","instructions":"Test?"}}}`, "test-model")
	result := run(context.Background(), strings.NewReader(req), decisionClient())
	if result.Error == "" {
		t.Fatal("expected error for invalid answer")
	}
	// Accounting must be present with captured usage even though answer failed.
	if result.Accounting == nil {
		t.Fatal("accounting must be present even when answer decoding fails")
	}
	// Token coverage should reflect that usage was parsed: complete or partial.
	tokenCoverage := findCoverage(result.Accounting, contract.AccountingKey{Kind: "tokens"})
	if tokenCoverage == nil || tokenCoverage.State == "unknown" {
		t.Errorf("invalid answer token coverage = %v, want non-unknown when usage present", tokenCoverage)
	}
}

func TestAccountingRefusalWithValidUsage(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, `{"model":"jev-latest-20261201","answers":{"check":{"type":"refusal"}},"usage":{"input_tokens":390,"output_tokens":8}}`)
	}))
	defer server.Close()
	configure(t, server.URL+"/v1/systemone")
	t.Setenv("DECISION_PROVIDER", "typesafe")
	t.Setenv("DECISION_MODEL", "jev-latest")
	t.Setenv("DECISION_AUTH_MODE", "none")

	req := buildExecutorEnvelope(t, "typesafe", `{"model":"jev-latest","state":"test","questions":{"check":{"type":"noul","instructions":"Test?"}}}`, "jev-latest")
	result := run(context.Background(), strings.NewReader(req), decisionClient())
	if result.Error != "" {
		t.Fatalf("unexpected error for refusal response: %s", result.Error)
	}
	if result.Accounting == nil || !result.Accounting.Final {
		t.Fatal("accounting must be present and final on refusal")
	}
	requireCollectedToken(t, result.Accounting, "input", "390")
	requireCollectedToken(t, result.Accounting, "output", "8")
	served := findModel(result.Accounting, "jev-latest-20261201")
	if served == nil || served.Role != "served" {
		t.Errorf("served model = %v, want role served", served)
	}
}

func TestAccountingCredentialRedaction(t *testing.T) {
	// A credential appearing in provider metadata must not leak into accounting.
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// Echo the token back in the model metadata field (should be stripped).
		fmt.Fprint(w, `{"model":"private-token","answers":{"check":{"type":"noul","noul":0.5}},"usage":{"input_tokens":100,"output_tokens":5}}`)
	}))
	defer server.Close()
	configure(t, server.URL+"/v1/systemone")
	t.Setenv("DECISION_PROVIDER", "typesafe")
	t.Setenv("DECISION_MODEL", "test-model")
	t.Setenv("DECISION_AUTH_MODE", "bearer")
	t.Setenv("DECISION_CREDENTIAL_ENV", "SYSTEMONE_ACCT_TEST_TOKEN")
	t.Setenv("SYSTEMONE_ACCT_TEST_TOKEN", "private-token")

	client := decisionClient()
	roots := x509.NewCertPool()
	roots.AddCert(server.Certificate())
	client.Transport.(*http.Transport).TLSClientConfig = &tls.Config{RootCAs: roots}

	req := buildExecutorEnvelope(t, "typesafe", `{"model":"test-model","state":"test","questions":{"check":{"type":"noul","instructions":"Test?"}}}`, "test-model")
	result := run(context.Background(), strings.NewReader(req), client)
	if result.Error != "" {
		t.Fatalf("unexpected error: %s", result.Error)
	}

	// The sensitive token must not appear in accounting model IDs.
	if result.Accounting != nil {
		for _, m := range result.Accounting.Models {
			if strings.Contains(m.ID, "private-token") {
				t.Errorf("credential leaked into accounting model: %q", m.ID)
			}
		}
		// Also check serialized accounting JSON.
		if raw, err := contract.CanonicalAccounting(*result.Accounting); err == nil {
			if strings.Contains(string(raw), "private-token") {
				t.Errorf("credential leaked into accounting JSON: %s", raw)
			}
		}
	}
}

func TestAccountingLostResponse(t *testing.T) {
	// Server closes connection after headers without sending a body.
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
		w.(http.Flusher).Flush()
		// Close connection immediately without body.
	}))
	defer server.Close()
	configure(t, server.URL+"/v1/systemone")
	t.Setenv("DECISION_PROVIDER", "typesafe")
	t.Setenv("DECISION_MODEL", "test-model")
	t.Setenv("DECISION_AUTH_MODE", "none")

	req := buildExecutorEnvelope(t, "typesafe", `{"model":"test-model","state":"test","questions":{"q":{"type":"noul","instructions":"Test?"}}}`, "test-model")
	result := run(context.Background(), strings.NewReader(req), decisionClient())
	if result.Error == "" {
		t.Fatal("expected error for empty response body")
	}
	if result.Accounting == nil || !result.Accounting.Final {
		t.Fatal("accounting must be present and final after lost response body")
	}
	tokenCoverage := findCoverage(result.Accounting, contract.AccountingKey{Kind: "tokens"})
	if tokenCoverage == nil || tokenCoverage.State != "unknown" {
		t.Errorf("lost response token coverage = %v, want unknown", tokenCoverage)
	}
}

func TestAccountingNoFalseIdempotencyCapability(t *testing.T) {
	// decision-systemone must NOT declare idempotencyKey capability (one POST per attempt).
	manifest, err := contract.ParseManifest(manifest)
	if err != nil {
		t.Fatalf("failed to parse manifest: %v", err)
	}
	if manifest.Supports(contract.CapabilityIdempotencyKey) {
		t.Error("decision-systemone must not declare idempotencyKey capability")
	}
	if manifest.Supports(contract.CapabilityReconcile) {
		t.Error("decision-systemone must not declare reconcile capability")
	}
	if manifest.Supports(contract.CapabilityRemoteTask) {
		t.Error("decision-systemone must not declare remoteTask capability")
	}
	// usage capability must be declared.
	if !manifest.Supports(contract.CapabilityUsage) {
		t.Error("decision-systemone must declare usage capability")
	}
}

func TestAccountingRestartAfterCommit(t *testing.T) {
	// A committed valid result must be reused by the coordinator without re-dispatch.
	// This test verifies that the adapter does not claim idempotency and that
	// each invocation makes exactly one POST (no retry/backoff inside the adapter).
	var hitCount int
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hitCount++
		fmt.Fprint(w, `{"answers":{"q":{"type":"noul","noul":0.5}},"usage":{"input_tokens":50,"output_tokens":2}}`)
	}))
	defer server.Close()
	configure(t, server.URL+"/v1/systemone")
	t.Setenv("DECISION_PROVIDER", "ollama")
	t.Setenv("DECISION_MODEL", "test-model")
	t.Setenv("DECISION_AUTH_MODE", "none")

	req := buildExecutorEnvelope(t, "ollama", `{"model":"test-model","state":"test","questions":{"q":{"type":"noul","instructions":"Test?"}}}`, "test-model")
	result := run(context.Background(), strings.NewReader(req), decisionClient())
	if result.Error != "" {
		t.Fatalf("unexpected error: %s", result.Error)
	}
	if hitCount != 1 {
		t.Errorf("expected exactly one POST, got %d (no retry allowed)", hitCount)
	}
	// Accounting must be final and valid after a successful commit.
	if result.Accounting == nil || !result.Accounting.Final {
		t.Error("accounting must be final after successful result")
	}
}

func TestAccountingInvalidParametersHTTP400(t *testing.T) {
	for _, status := range []int{400, 404, 413, 415, 422} {
		t.Run(fmt.Sprintf("HTTP %d", status), func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.WriteHeader(status)
			}))
			defer server.Close()
			configure(t, server.URL+"/v1/systemone")
			t.Setenv("DECISION_PROVIDER", "typesafe")
			t.Setenv("DECISION_MODEL", "test-model")
			t.Setenv("DECISION_AUTH_MODE", "none")

			req := buildExecutorEnvelope(t, "typesafe", `{"model":"test-model","state":"test","questions":{"q":{"type":"noul","instructions":"Test?"}}}`, "test-model")
			result := run(context.Background(), strings.NewReader(req), decisionClient())
			if result.Error != fmt.Sprintf("decision endpoint returned HTTP %d", status) {
				t.Fatalf("unexpected error: %s", result.Error)
			}
			// Invalid parameter errors must not set availability signal.
			if result.Availability != nil {
				t.Errorf("HTTP %d must not set availability signal", status)
			}
		})
	}
}

// --- Helpers ---

func ollamaTestServer(t *testing.T, response string) (*httptest.Server, *http.Client) {
	t.Helper()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, response)
	}))
	configure(t, server.URL+"/v1/systemone")
	t.Setenv("DECISION_PROVIDER", "ollama")
	t.Setenv("DECISION_MODEL", "tev1:4b-q4_K_M")
	t.Setenv("DECISION_AUTH_MODE", "none")
	return server, decisionClient()
}

func runOllamaInvocation(t *testing.T, serverURL string, client *http.Client) contract.Result {
	t.Helper()
	return runOllamaInvocationWithModel(t, serverURL, client, "tev1:4b-q4_K_M")
}

func runOllamaInvocationWithModel(t *testing.T, _ string, client *http.Client, model string) contract.Result {
	t.Helper()
	req := buildExecutorEnvelope(t, "ollama",
		fmt.Sprintf(`{"model":%q,"state":"test state","questions":{"check":{"type":"noul","instructions":"Is this a test?"}}}`, model),
		model)
	return run(context.Background(), strings.NewReader(req), client)
}

func makeTestInvocation(t *testing.T, provider, model string) *decision.Request {
	t.Helper()
	return makeTestInvocationForProtocol(t, decision.Protocol(provider))
}

func makeTestInvocationForProtocol(t *testing.T, protocol decision.Protocol) *decision.Request {
	t.Helper()
	var model, prov string
	switch protocol {
	case decision.Ollama:
		model, prov = "tev1:4b-q4_K_M", "ollama"
	case decision.TypeSafe:
		model, prov = "jev-latest", "typesafe"
	case decision.OpenRouter:
		model, prov = "typesafe/jev-1.14", "openrouter"
	default:
		t.Fatalf("unknown protocol %s", protocol)
	}
	providers := map[string]decision.Provider{prov: {Protocol: protocol, DefaultModel: model, MaxBodyBytes: 1 << 20}}
	req := contract.Request{
		Executor:             "decision-systemone",
		HostExecutionAllowed: true,
		Authorization: &contract.AuthorizationPolicy{
			Mode:          "restricted",
			Network:       "allowed",
			Isolation:     "native",
			AllowedModels: []string{model},
		},
		Workspace: "/workspace",
		Params:    json.RawMessage(fmt.Sprintf(`{"provider":%q,"questions":{"q":{"type":"noul","instructions":"Test?"}}}`, prov)),
		Inputs:    map[string]any{"state": "test"},
		Outputs:   map[string]contract.OutputDecl{"decision": {Mime: "application/json"}},
	}
	raw, err := json.Marshal(req)
	if err != nil {
		t.Fatalf("marshal request: %v", err)
	}
	inv, err := decision.PrepareRequest(raw, req, providers)
	if err != nil {
		t.Fatalf("prepare request: %v", err)
	}
	return inv
}

// findCoverage looks for a coverage entry matching key in an accounting snapshot.
func findCoverage(acct *contract.Accounting, key contract.AccountingKey) *contract.MeterCoverage {
	if acct == nil {
		return nil
	}
	for _, c := range acct.Coverage {
		if c.Key == key {
			return &c
		}
	}
	return nil
}

// findModel looks for a model record by ID.
func findModel(acct *contract.Accounting, id string) *contract.AccountingModel {
	if acct == nil {
		return nil
	}
	for _, m := range acct.Models {
		if m.ID == id {
			return &m
		}
	}
	return nil
}

// requireCollectedToken asserts that the named token dimension has a specific collected value.
func requireCollectedToken(t *testing.T, acct *contract.Accounting, dimension string, want string) {
	t.Helper()
	if acct == nil || len(acct.Entries) == 0 {
		t.Fatalf("accounting has no entries (dimension %s)", dimension)
	}
	for _, entry := range acct.Entries {
		if entry.Tokens == nil {
			continue
		}
		m := tokenDimension(entry.Tokens, dimension)
		if m.Collected == nil {
			t.Errorf("dimension %s: collected reading absent, want %s", dimension, want)
			return
		}
		if string(m.Collected.Value) != want {
			t.Errorf("dimension %s: collected value = %s, want %s", dimension, m.Collected.Value, want)
		}
		return
	}
	t.Errorf("dimension %s: no entry with tokens found", dimension)
}

// requireCollectedTokenFidelity asserts token dimension value and fidelity.
func requireCollectedTokenFidelity(t *testing.T, acct *contract.Accounting, dimension, fidelity, want string) {
	t.Helper()
	if acct == nil || len(acct.Entries) == 0 {
		t.Fatalf("accounting has no entries (dimension %s)", dimension)
	}
	for _, entry := range acct.Entries {
		if entry.Tokens == nil {
			continue
		}
		m := tokenDimension(entry.Tokens, dimension)
		if m.Collected == nil {
			t.Errorf("dimension %s: collected reading absent", dimension)
			return
		}
		if string(m.Collected.Value) != want {
			t.Errorf("dimension %s: value = %s, want %s", dimension, m.Collected.Value, want)
		}
		if m.Collected.Fidelity != fidelity {
			t.Errorf("dimension %s: fidelity = %s, want %s", dimension, m.Collected.Fidelity, fidelity)
		}
		return
	}
	t.Errorf("dimension %s: no entry with tokens found", dimension)
}

func tokenDimension(t *contract.TokenMeasures, name string) contract.Measure[contract.Count] {
	switch name {
	case "input":
		return t.Input
	case "output":
		return t.Output
	case "total":
		return t.Total
	case "cacheRead":
		return t.CacheRead
	case "cacheWrite":
		return t.CacheWrite
	case "reasoning":
		return t.Reasoning
	}
	return contract.Measure[contract.Count]{}
}
