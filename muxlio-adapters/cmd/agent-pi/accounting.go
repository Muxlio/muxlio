package main

import (
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"math"
	"strconv"

	"github.com/muxlio/muxlio-adapters/accounting"
	"github.com/muxlio/muxlio-adapters/adapter"
	"github.com/muxlio/muxlio-adapters/contract"
)

// Pi v1.0.0 Usage and getSessionStats use disjoint uncached input, cache
// read, cache write and output. getSessionStats scans the full append-only
// entry list, including inactive branches, and drops the reasoning split.
// Input + cacheRead + cacheWrite = inclusive input only when verified disjoint.
// Reasoning is a subset of output only when the source supports it.
type piCounts struct {
	Input      *int64 `json:"input"`
	Output     *int64 `json:"output"`
	CacheRead  *int64 `json:"cacheRead"`
	CacheWrite *int64 `json:"cacheWrite"`
}

type piUsage struct {
	piCounts
	Total     *int64 `json:"totalTokens"`
	Reasoning *int64 `json:"reasoning"`
}

type piStats struct {
	SessionID   string `json:"sessionId"`
	SessionFile string `json:"sessionFile"`
	Tokens      *struct {
		piCounts
		Total *int64 `json:"total"`
	} `json:"tokens"`
	Cost         *float64 `json:"cost,omitempty"`
	ContextUsage *struct {
		Tokens        *int64   `json:"tokens"`
		ContextWindow *int64   `json:"contextWindow"`
		Percent       *float64 `json:"percent"`
	} `json:"contextUsage,omitempty"`
}

type piCounters [5]*int64

func (s *piStats) empty() bool {
	if s == nil || s.Tokens == nil {
		return false
	}
	c := s.Tokens.counters(s.Tokens.Total)
	return c.complete() && c.valid() && !c.positive()
}

func (s *piStats) validate() bool {
	if s == nil || s.SessionID == "" || s.Tokens == nil {
		return false
	}
	c := s.Tokens.counters(s.Tokens.Total)
	return c.valid()
}

func (c piCounts) counters(total *int64) piCounters {
	return piCounters{c.Input, c.Output, c.CacheRead, c.CacheWrite, total}
}

func (c piCounters) valid() bool {
	var sum int64
	for i, value := range c {
		// Pi represents counts as JavaScript numbers.
		if value == nil {
			continue
		}
		if *value < 0 || *value > 1<<53-1 {
			return false
		}
		if i < 4 {
			sum += *value
		}
	}
	return c[4] == nil || (sum <= *c[4] && (!c.complete() || sum == *c[4]))
}

func (c piCounters) complete() bool {
	return c[0] != nil && c[1] != nil && c[2] != nil && c[3] != nil
}

func (c piCounters) measures(source, version string, reasoning *int64) *contract.TokenMeasures {
	reading := func(value *int64) contract.Measure[contract.Count] {
		if value == nil {
			return contract.Measure[contract.Count]{}
		}
		return contract.Measure[contract.Count]{Collected: &contract.Reading[contract.Count]{
			Value: contract.Count(strconv.FormatInt(*value, 10)), Source: source,
			Version: version, Fidelity: "derived-exact",
		}}
	}
	// Normalize exclusive input + cache read + cache write into inclusive input
	// only when verified disjoint. Per upstream source semantics, these are
	// non-overlapping components.
	var input *int64
	if c[0] != nil && c[2] != nil && c[3] != nil {
		value := *c[0] + *c[2] + *c[3]
		input = &value
	}
	total := c[4]
	if total == nil && input != nil && c[1] != nil {
		value := *input + *c[1]
		total = &value
	}
	if input == nil && c[1] == nil && c[2] == nil && c[3] == nil && total == nil {
		return nil
	}
	// Reasoning is a subset of output only when available and within bounds
	if reasoning != nil && (*reasoning < 0 || c[1] == nil || *reasoning > *c[1]) {
		reasoning = nil
	}
	return &contract.TokenMeasures{
		Input: reading(input), Output: reading(c[1]), CacheRead: reading(c[2]),
		CacheWrite: reading(c[3]), Total: reading(total), Reasoning: reading(reasoning),
	}
}

func piStatsDelta(before, after *piStats, sessionID string) piCounters {
	var delta piCounters
	// Validate both stats are present, from the same session, and have valid structure
	if before == nil || after == nil || !before.validate() || !after.validate() {
		return delta
	}
	// Session identity must match
	if before.SessionID != after.SessionID || (sessionID != "" && before.SessionID != sessionID) {
		return delta
	}
	// Session file must be stable once observed. Pi may omit the path on an
	// early stats reply before it is reported by get_state.
	if before.SessionFile != "" && after.SessionFile != "" && before.SessionFile != after.SessionFile {
		return delta
	}
	
	start := before.Tokens.counters(before.Tokens.Total)
	end := after.Tokens.counters(after.Tokens.Total)
	if !start.valid() || !end.valid() {
		return delta
	}
	
	// Compute non-negative deltas, handling missing counters and non-monotonic values
	for i, value := range end {
		if start[i] == nil || value == nil {
			continue
		}
		if *value < *start[i] {
			// Non-monotonic: reject the entire delta
			return piCounters{}
		}
		difference := *value - *start[i]
		delta[i] = &difference
	}
	if !delta.valid() {
		return piCounters{}
	}
	return delta
}

type piAccounting struct {
	recorder         *accounting.Recorder
	publisher        *adapter.AccountingPublisher
	version          string
	seen             map[string]bool
	streamed         [4]int64
	incompleteStream bool
}

var piTokenKey = contract.AccountingKey{Kind: "tokens"}

func newPiAccounting(version string, params piParams) *piAccounting {
	a := &piAccounting{
		recorder: accounting.NewRecorder(), publisher: adapter.NewAccountingPublisher(),
		version: version, seen: make(map[string]bool),
	}
	_ = a.recorder.SetCoverage(piTokenKey, "unknown", "no-attributable-pi-usage")
	_ = a.recorder.SetCoverage(contract.AccountingKey{Kind: "cost", Currency: "USD", Basis: "api-equivalent"},
		"unknown", "served-model-and-tariff-unverified")
	a.model(params.Provider, params.Model, "requested", "adapter-params")
	return a
}

func (a *piAccounting) model(provider, id, role, source string) {
	if a == nil || id == "" {
		return
	}
	if provider != "" {
		id = provider + "/" + id
	}
	_ = a.recorder.ReportModel(contract.AccountingModel{ID: id, Role: role, Source: source})
}

func (a *piAccounting) publish() {
	if snapshot, err := a.recorder.Snapshot(); err == nil {
		_ = a.publisher.Publish(*snapshot, false)
	}
}

func (a *piAccounting) message(m rpcMessage) {
	if a == nil {
		return
	}
	switch m.Role {
	case "assistant":
		a.model(m.Provider, m.Model, "selected", "pi-assistant-message")
		a.model(m.Provider, m.ResponseModel, "served", "pi-response-model")
		if m.Provider != "" && m.ResponseID != "" {
			entry := contract.AccountingEntry{Provider: m.Provider, Model: m.ResponseModel}
			// Extract cost if present in usage
			entry = a.extractCost(m.Usage, entry)
			a.observe("pi-assistant-usage", m.Provider+"/"+m.ResponseID, m.Usage, entry,
				m.StopReason == "error" || m.StopReason == "aborted" || m.StopReason == "deferred")
		}
	case "toolResult":
		if m.ToolCallID != "" {
			entry := contract.AccountingEntry{}
			entry = a.extractCost(m.Usage, entry)
			a.observe("pi-tool-usage", fmt.Sprintf("%s/%d", m.ToolCallID, m.Timestamp), m.Usage, entry, false)
		}
	}
}

func (a *piAccounting) extractCost(raw json.RawMessage, entry contract.AccountingEntry) contract.AccountingEntry {
	if len(raw) == 0 {
		return entry
	}
	var usage struct {
		Cost *struct {
			Total *float64 `json:"total"`
		} `json:"cost"`
	}
	if json.Unmarshal(raw, &usage) != nil || usage.Cost == nil || usage.Cost.Total == nil {
		return entry
	}
	// Pi cost is tariff-derived, not an invoice debit. Only record positive
	// non-zero costs; a zero cost from a locally-hosted endpoint cannot be
	// asserted as proof of zero electricity, hosting or tool API cost.
	cost := *usage.Cost.Total
	if cost <= 0 {
		return entry
	}
	// Convert to decimal string with appropriate precision
	costStr := strconv.FormatFloat(cost, 'f', -1, 64)
	entry.Costs = []contract.CostMeasure{{
		Currency: "USD",
		Basis:    "unspecified",
		Amount: contract.Measure[contract.Amount]{
			Collected: &contract.Reading[contract.Amount]{
				Value:    contract.Amount(costStr),
				Source:   "pi-turn",
				Fidelity: "provider-estimate",
				Version:  a.version,
			},
		},
	}}
	return entry
}

func (a *piAccounting) compaction(firstKeptEntryID string, raw json.RawMessage) {
	// Pi emits the result after appending the compaction entry, but does
	// not include that entry's ID. Suppress repeated copies of the result.
	a.observe("pi-compaction-usage", firstKeptEntryID+"/"+string(raw), raw, contract.AccountingEntry{}, false)
}

func (a *piAccounting) observe(source, id string, raw json.RawMessage, entry contract.AccountingEntry, requirePositive bool) {
	if a == nil || len(raw) == 0 {
		return
	}
	var usage piUsage
	if json.Unmarshal(raw, &usage) != nil {
		return
	}
	counts := usage.counters(usage.Total)
	if !counts.valid() || (requirePositive && !counts.positive()) {
		return
	}
	key := fmt.Sprintf("%s-%x", source, sha256.Sum256([]byte(id)))
	if a.seen[key] {
		return
	}
	sum := a.streamed
	for i := range sum {
		if counts[i] == nil {
			continue
		}
		if *counts[i] > math.MaxInt64-sum[i] {
			return
		}
		sum[i] += *counts[i]
	}
	entry.ID = key
	entry.Tokens = counts.measures(source, a.version, usage.Reasoning)
	if entry.Tokens == nil {
		return
	}
	if err := a.recorder.ObserveDelta(accounting.Part{Scope: "pi-turn", Entry: entry}); err != nil {
		return
	}
	a.seen[key] = true
	a.streamed = sum
	a.incompleteStream = a.incompleteStream || !counts.complete()
	_ = a.recorder.SetCoverage(piTokenKey, "partial", "pi-reported-usage")
	a.publish()
}

func (c piCounters) positive() bool {
	for _, value := range c {
		if value != nil && *value > 0 {
			return true
		}
	}
	return false
}

func (a *piAccounting) reconcile(before, after *piStats, sessionID string, requirePositive bool) {
	if a == nil {
		return
	}
	counts := piStatsDelta(before, after, sessionID)
	// Failed or interrupted calls can leave Pi's zero-initialized totals
	// unchanged even when the provider did work. requirePositive filters these.
	if requirePositive && !counts.positive() {
		return
	}
	
	// When we have per-call observations, reconcile them against the session stats
	if len(a.seen) > 0 {
		// If either source has incomplete dimensions, we cannot safely reconcile
		if a.incompleteStream || !counts.complete() {
			return
		}
		// The stats delta should contain the streamed observations. Publish only
		// the unclassified remainder, and keep the original evidence intact
		// if the aggregate is smaller than any observed component.
		var remainder int64
		for i, observed := range a.streamed {
			if counts[i] == nil || *counts[i] < observed {
				// Stats don't reconcile with observations; don't add conflicting data
				return
			}
			value := *counts[i] - observed
			counts[i] = &value
			remainder += value
		}
		// If reconciliation leaves nothing unaccounted, we're done
		if remainder == 0 {
			return
		}
		// Don't compute a synthetic total for the remainder
		counts[4] = nil
	}
	
	// Publish the delta (or remainder) as a separate entry
	if t := counts.measures("pi-session-stats-delta", a.version, nil); t != nil {
		if a.recorder.ObserveDelta(accounting.Part{Scope: "pi-turn", Entry: contract.AccountingEntry{ID: "pi-stats-remainder", Tokens: t}}) == nil {
			_ = a.recorder.SetCoverage(piTokenKey, "partial", "pi-reported-usage")
			a.publish()
		}
	}
}

func (a *piAccounting) finish() *contract.Accounting {
	result, err := adapter.FinalizeAccounting(a.recorder, a.publisher)
	if err != nil {
		adapter.AppendLogChunk("stderr", "pi-accounting-finalization-failed")
	}
	return result
}
