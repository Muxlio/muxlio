package main

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"testing"

	"github.com/muxlio/muxlio-adapters/adapter"
	"github.com/muxlio/muxlio-adapters/contract"
)

func TestACPPromptResultUsageBecomesCollectedTokens(t *testing.T) {
	a := newACPAccounting("backend")
	a.observePromptUsage(json.RawMessage(`{"inputTokens":120,"outputTokens":30,"cachedReadTokens":40,"thoughtTokens":5,"totalTokens":195}`))
	s := a.finish()
	if s == nil {
		t.Fatal("provider-reported prompt usage was dropped")
	}
	var tokens *contract.TokenMeasures
	for _, e := range s.Entries {
		if e.Tokens != nil {
			tokens = e.Tokens
		}
	}
	if tokens == nil {
		t.Fatalf("no token measures: %+v", s)
	}
	if tokens.Input.Collected == nil || string(tokens.Input.Collected.Value) != "160" ||
		tokens.Output.Collected == nil || string(tokens.Output.Collected.Value) != "35" ||
		tokens.CacheRead.Collected == nil || string(tokens.CacheRead.Collected.Value) != "40" {
		t.Fatalf("inclusive counters wrong: %+v", tokens)
	}
	if tokens.Reasoning.Collected == nil || string(tokens.Reasoning.Collected.Value) != "5" {
		t.Fatalf("reasoning dimension lost: %+v", tokens)
	}
	// Reasoning folds into the inclusive output dimension; the contract
	// derives totals from inclusive components and must not adopt the provider
	// total verbatim.
	if tokens.Total.Collected == nil || string(tokens.Total.Collected.Value) != "195" {
		t.Fatalf("derived total wrong: %+v", tokens)
	}
	if tokens.Total.Collected.Fidelity != "derived-exact" {
		t.Fatalf("total must be marked derived: %+v", tokens.Total)
	}
	for _, coverage := range s.Coverage {
		if coverage.Key.Kind == "tokens" && coverage.State == "partial" {
			return
		}
	}
	t.Fatalf("token coverage not marked partial: %+v", s.Coverage)
}

func TestACPPromptResultUsageWithoutDimensionsStaysUnavailable(t *testing.T) {
	a := newACPAccounting("backend")
	a.observePromptUsage(json.RawMessage(`{"requests":3}`))
	s := a.finish()
	if s != nil {
		for _, e := range s.Entries {
			if e.Tokens != nil {
				t.Fatalf("usage without token dimensions invented measures: %+v", e)
			}
		}
	}
	// Context occupancy updates must never become token consumption.
	a.started = true
	a.session = "session"
	a.observe(json.RawMessage(`{"sessionUpdate":"usage_update","used":53000,"size":200000}`))
	s = a.finish()
	if s != nil {
		for _, e := range s.Entries {
			if e.Tokens != nil {
				t.Fatalf("context occupancy became consumption: %+v", e)
			}
		}
	}
}

func TestACPPromptResultUsageAliasConflictIsRejected(t *testing.T) {
	// A provider sending both snake_case and camelCase names for the same
	// dimension with different values must be rejected — not silently truncated.
	for _, tc := range []struct {
		name string
		raw  string
	}{
		{"input conflict", `{"input_tokens":100,"inputTokens":200,"output_tokens":10}`},
		{"cached conflict", `{"inputTokens":100,"outputTokens":10,"cached_read_tokens":40,"cachedReadTokens":50}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if counters := acpPromptTokens(json.RawMessage(tc.raw)); counters != nil {
				t.Fatalf("conflicting aliases must be rejected, got: %+v", counters)
			}
		})
	}
	// Same value under both aliases is not a conflict.
	if counters := acpPromptTokens(json.RawMessage(`{"input_tokens":120,"inputTokens":120,"output_tokens":30}`)); counters == nil {
		t.Fatal("consistent aliases must be accepted")
	}
}

func TestACPPromptResultAbsentOrNullUsageDoesNotInventTokens(t *testing.T) {
	for _, tc := range []struct {
		name string
		raw  json.RawMessage
	}{
		{"absent", nil},
		{"null", json.RawMessage(`null`)},
		{"empty object", json.RawMessage(`{}`)},
		{"no token keys", json.RawMessage(`{"requests":3,"latencyMs":800}`)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			a := newACPAccounting("backend")
			if tc.raw != nil {
				a.observePromptUsage(tc.raw)
			}
			s := a.finish()
			if s != nil {
				for _, e := range s.Entries {
					if e.Tokens != nil {
						t.Fatalf("absent/null usage must not invent token measures: %+v", e)
					}
				}
			}
		})
	}
}

func TestACPModelSelectionSurvivesUnavailableCost(t *testing.T) {
	a := newACPAccounting("backend")
	a.observe(json.RawMessage(`{"sessionUpdate":"config_option_update","configOptions":[{"category":"model","currentValue":"model-1"}]}`))
	s := a.finish()
	if s == nil || !s.Final || len(s.Models) != 1 || s.Models[0] != (contract.AccountingModel{ID: "model-1", Role: "selected", Source: "acp-session-config"}) || len(s.Entries) != 0 {
		t.Fatalf("model selection lost or consumption invented: %+v", s)
	}
}

func TestACPScientificNotationPreservesExactSessionDelta(t *testing.T) {
	a := newACPAccounting("backend")
	a.session = "session"
	a.observe(json.RawMessage(`{"sessionUpdate":"usage_update","cost":{"amount":0,"currency":"USD"}}`))
	a.started = true
	a.observe(json.RawMessage(`{"sessionUpdate":"usage_update","cost":{"amount":1e-7,"currency":"USD"}}`))
	s := a.finish()
	if s == nil || len(s.Entries) != 1 || len(s.Entries[0].Costs) != 1 || s.Entries[0].Costs[0].Amount.Collected.Value != "0.0000001" {
		t.Fatalf("small monetary delta lost: %+v", s)
	}
}

func TestACPPrePromptBaselineAttributesOnlySessionDelta(t *testing.T) {
	for _, unit := range []string{"credits", "USD"} {
		t.Run(unit, func(t *testing.T) {
			dir := t.TempDir()
			program := filepath.Join(dir, "agent")
			update := func(amount string) string {
				return fmt.Sprintf(`{"jsonrpc":"2.0","method":"session/update","params":{"sessionId":"fresh-session","update":{"sessionUpdate":"usage_update","used":53000,"size":200000,"cost":{"amount":%s,"currency":%q}}}}`, amount, unit)
			}
			script := fmt.Sprintf(`#!/bin/sh
IFS= read -r request
printf '%%s\n' '{"jsonrpc":"2.0","id":1,"result":{"protocolVersion":1,"agentCapabilities":{}}}'
IFS= read -r request
printf '%%s\n' '%s'
printf '%%s\n' '{"jsonrpc":"2.0","id":2,"result":{"sessionId":"fresh-session"}}'
IFS= read -r request
printf '%%s\n' '%s'
printf '%%s\n' '%s'
printf '%%s\n' '{"jsonrpc":"2.0","id":3,"result":{"stopReason":"end_turn"}}'
`, update("4.2"), update("4.6"), update("4.6"))
			if err := os.WriteFile(program, []byte(script), 0700); err != nil {
				t.Fatal(err)
			}
			raw, _ := json.Marshal(params{Program: program, MeteringAuthority: "fixture-provider"})
			result := execute(&adapter.Request{Workspace: dir, WorkDir: t.TempDir(), HostExecutionAllowed: true, Params: raw, Task: "reply OK"})
			if result.Error != "" || result.Accounting == nil {
				t.Fatalf("missing baseline accounting: %+v", result)
			}
			entry := result.Accounting.Entries[0]
			if entry.Tokens != nil {
				t.Fatal("context occupancy became consumption")
			}
			if unit == "credits" {
				if len(entry.Credits) != 1 || entry.Credits[0].Amount.Collected.Value != "0.4" || entry.Credits[0].Unit != "credits" {
					t.Fatalf("incorrect credit delta: %+v", entry)
				}
			} else if len(entry.Costs) != 1 || entry.Costs[0].Amount.Collected.Value != "0.4" || entry.Costs[0].Basis != "unspecified" {
				t.Fatalf("incorrect cost delta: %+v", entry)
			}
		})
	}
}

func TestACPUnownedCostAndResetsNeverBecomeFreeConsumption(t *testing.T) {
	update := func(value string) json.RawMessage {
		return json.RawMessage(`{"sessionUpdate":"usage_update","used":53000,"size":200000,"cost":{"amount":` + value + `,"currency":"credits"}}`)
	}
	for _, baseline := range []bool{false, true} {
		t.Run(fmt.Sprint(baseline), func(t *testing.T) {
			a := newACPAccounting("fixture-provider")
			a.session = "fresh-session"
			if baseline {
				a.observe(update("4.2"))
			}
			a.started = true
			a.observe(update("4.6"))
			a.observe(update("1"))
			a.observe(update("4.7"))
			s := a.finish()
			if !baseline {
				if s != nil {
					t.Fatal("cost without baseline attributed")
				}
				return
			}
			if s == nil || s.Entries[0].Credits[0].Amount.Collected.Value != "0.4" {
				t.Fatal("reset discarded confirmed consumption or established a new baseline")
			}
		})
	}
}
