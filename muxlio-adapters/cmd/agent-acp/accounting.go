package main

import (
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"regexp"

	"github.com/muxlio/muxlio-adapters/accounting"
	"github.com/muxlio/muxlio-adapters/acp"
	"github.com/muxlio/muxlio-adapters/adapter"
	"github.com/muxlio/muxlio-adapters/contract"
)

type acpAccounting struct {
	session, authority string
	started            bool
	counters           *accounting.AmountCounterTracker
	recorder           *accounting.Recorder
	publisher          *adapter.AccountingPublisher
}

func newACPAccounting(authority string) *acpAccounting {
	return &acpAccounting{authority: authority, counters: accounting.NewAmountCounterTracker(), recorder: accounting.NewRecorder(), publisher: adapter.NewAccountingPublisher()}
}

var currencyCode = regexp.MustCompile(`^[A-Z]{3}$`)

// acpPromptCountKeys are the session/prompt usage dimensions ACP agents may
// report. Provider totals are excluded: reasoning tokens can make a provider
// total exceed input+output, and the shared contract derives totals from
// inclusive components instead.
var acpPromptCountKeys = []string{"input_tokens", "inputTokens", "output_tokens", "outputTokens",
	"cached_read_tokens", "cachedReadTokens", "cached_input_tokens", "cachedInputTokens", "thought_tokens", "thoughtTokens"}

// acpPromptTokens maps a provider-reported prompt-result usage object into
// inclusive counters: cached reads fold into input and reasoning tokens fold
// into output, exactly as the native adapters normalize provider usage, so the
// derived total matches the provider's own total. Reasoning and cache-read
// dimensions remain visible as subsets of their inclusive parents. A usage
// object without token dimensions is unavailable, never zero.
func acpPromptTokens(raw json.RawMessage) *adapter.TokenCounters {
	if len(raw) == 0 || string(raw) == "null" {
		return nil
	}
	var values map[string]json.RawMessage
	if err := json.Unmarshal(raw, &values); err != nil {
		return nil
	}
	read := func(keys ...string) (*int64, bool) {
		var found *int64
		for _, key := range keys {
			b, ok := values[key]
			if !ok {
				continue
			}
			var n *int64
			if json.Unmarshal(b, &n) != nil || n == nil || *n < 0 {
				return nil, true // malformed value
			}
			if found != nil && *found != *n {
				return nil, true // conflicting aliases for the same dimension
			}
			found = n
		}
		return found, false
	}
	for _, key := range acpPromptCountKeys {
		if _, ok := values[key]; ok {
			if _, invalid := read(key); invalid {
				return nil
			}
		}
	}
	uncached, uncachedInvalid := read("input_tokens", "inputTokens")
	output, outputInvalid := read("output_tokens", "outputTokens")
	cachedRead, cachedInvalid := read("cached_read_tokens", "cachedReadTokens", "cached_input_tokens", "cachedInputTokens")
	reasoning, reasoningInvalid := read("thought_tokens", "thoughtTokens")
	if uncachedInvalid || outputInvalid || cachedInvalid || reasoningInvalid {
		return nil
	}
	if uncached == nil && output == nil && cachedRead == nil && reasoning == nil {
		return adapter.UnavailableTokenCounters()
	}
	var in *int64
	if uncached != nil {
		input := *uncached
		if cachedRead != nil {
			input += *cachedRead
		}
		in = &input
	} else if cachedRead != nil {
		in = cachedRead
	}
	var out *int64
	if output != nil {
		inclusive := *output
		if reasoning != nil {
			inclusive += *reasoning
		}
		out = &inclusive
	} else if reasoning != nil {
		out = reasoning
	}
	counters := adapter.NewTokenCounters(in, out, cachedRead)
	if counters == nil {
		counters = adapter.UnavailableTokenCounters()
	}
	if reasoning != nil {
		counters.Reasoning = reasoning
	}
	return counters
}

// observePromptUsage records provider-reported turn token consumption from the
// session/prompt result. Unavailable dimensions stay unavailable; the entry is
// dropped rather than invented.
func (a *acpAccounting) observePromptUsage(raw json.RawMessage) {
	counters := acpPromptTokens(raw)
	if counters == nil {
		adapter.AppendLogChunk("stderr", "accounting-observation-rejected")
		return
	}
	if !counters.AnyReported() {
		_ = a.recorder.SetCoverage(contract.AccountingKey{Kind: "tokens"}, "unknown", "provider-usage-without-token-dimensions")
		a.publish()
		return
	}
	entry := contract.AccountingEntry{ID: "invocation", Tokens: adapter.CollectedTokenMeasures(counters, "acp-prompt-usage")}
	if err := (&contract.Accounting{Revision: 1, Entries: []contract.AccountingEntry{entry}}).Validate(); err != nil {
		adapter.AppendLogChunk("stderr", "accounting-observation-rejected")
		return
	}
	if err := a.recorder.ObserveCumulative(accounting.Part{Scope: "invocation", Entry: entry}); err != nil {
		adapter.AppendLogChunk("stderr", "accounting-observation-rejected")
		return
	}
	_ = a.recorder.SetCoverage(contract.AccountingKey{Kind: "tokens"}, "partial", "source-coverage-unverified")
	a.publish()
}

func (a *acpAccounting) observe(raw json.RawMessage) {
	for _, model := range acp.SelectedModels(raw) {
		_ = a.recorder.ReportModel(contract.AccountingModel{ID: model, Role: "selected", Source: "acp-session-config"})
	}
	var v struct {
		Kind string `json:"sessionUpdate"`
		Cost *struct {
			Amount   json.RawMessage `json:"amount"`
			Currency string          `json:"currency"`
		} `json:"cost"`
	}
	if json.Unmarshal(raw, &v) != nil || v.Kind != "usage_update" || v.Cost == nil || a.session == "" {
		return
	}
	amount, err := accounting.ParseJSONAmount(v.Cost.Amount)
	if err != nil {
		adapter.AppendLogChunk("stderr", "accounting-observation-rejected")
		return
	}
	key := contract.AccountingKey{Kind: "credits", Provider: a.authority, Unit: v.Cost.Currency}
	if currencyCode.MatchString(v.Cost.Currency) {
		key = contract.AccountingKey{Kind: "cost", Currency: v.Cost.Currency, Basis: "unspecified"}
	}
	if err := (&contract.Accounting{Revision: 1, Coverage: []contract.MeterCoverage{{Key: key, State: "partial"}}}).Validate(); err != nil {
		return
	}
	scope := fmt.Sprintf("session-meter-%x", sha256.Sum256([]byte(v.Cost.Currency)))
	if !a.started {
		_ = a.counters.Baseline(scope, a.session, amount)
		return
	}
	delta, owned, err := a.counters.SinceBaseline(scope, a.session, amount)
	if err != nil {
		_ = a.recorder.SetCoverage(key, "partial", "cumulative-counter-reset")
		adapter.AppendLogChunk("stderr", "accounting-cumulative-counter-reset")
		a.publish()
		return
	}
	if !owned {
		return
	} // No pre-execution baseline: session cost remains diagnostic.
	m := contract.Measure[contract.Amount]{Collected: &contract.Reading[contract.Amount]{Value: delta, Source: "acp-session-meter", Fidelity: "derived-exact"}}
	entry := contract.AccountingEntry{ID: scope}
	if key.Kind == "cost" {
		entry.Costs = []contract.CostMeasure{{Currency: key.Currency, Basis: key.Basis, Amount: m}}
	} else {
		entry.Credits = []contract.CreditMeasure{{Provider: key.Provider, Unit: key.Unit, Amount: m}}
	}
	if err := a.recorder.ObserveCumulative(accounting.Part{Scope: scope, Entry: entry}); err != nil {
		adapter.AppendLogChunk("stderr", "accounting-observation-rejected")
		return
	}
	_ = a.recorder.SetCoverage(contract.AccountingKey{Kind: "tokens"}, "unknown", "context-is-not-consumption")
	_ = a.recorder.SetCoverage(key, "partial", "source-coverage-unverified")
	a.publish()
}
func (a *acpAccounting) publish() {
	if s, err := a.recorder.Snapshot(); err == nil && (len(s.Entries) > 0 || len(s.Models) > 0) {
		_ = a.publisher.Publish(*s, false)
	}
}
func (a *acpAccounting) finish() *contract.Accounting {
	if s, err := a.recorder.Snapshot(); err == nil && len(s.Entries) == 0 && len(s.Models) == 0 {
		_ = a.publisher.Close()
		return nil
	}
	s, err := adapter.FinalizeAccounting(a.recorder, a.publisher)
	if err != nil || s == nil || (len(s.Entries) == 0 && len(s.Models) == 0) {
		return nil
	}
	return s
}
