package main

import (
	"encoding/json"
	"fmt"
	"strconv"
	"strings"

	"github.com/muxlio/muxlio-adapters/accounting"
	"github.com/muxlio/muxlio-adapters/contract"
	"github.com/muxlio/muxlio-adapters/decision"
)

// decisionUsage holds the usage dimensions parsed from one provider response.
// All token fields are optional; absent means unavailable, not zero.
type decisionUsage struct {
	inputTokens  *int64
	outputTokens *int64
	// OpenRouter cost field: reported credits (OpenRouter credit units, not USD).
	openRouterCost *string
}

// parseDecisionResponseUsage decodes the usage object from a decoded provider
// response. The raw parameter is the full response body (already validated JSON).
// Returns nil when the usage field is absent or null.
//
// Field coverage by protocol:
//   - Ollama:     usage.input_tokens, usage.output_tokens
//   - TypeSafe:   usage.input_tokens, usage.output_tokens
//   - OpenRouter: usage.prompt_tokens, usage.completion_tokens, usage.total_tokens, usage.cost
func parseDecisionResponseUsage(raw []byte, protocol decision.Protocol) (*decisionUsage, error) {
	if err := decision.ValidateJSON(raw); err != nil {
		return nil, err
	}
	fields, ok := decodeResponseObject(raw)
	if !ok {
		return nil, nil
	}
	usageRaw, present := fields["usage"]
	if !present || isJSONNull(usageRaw) {
		return nil, nil
	}
	usageFields, ok := decodeResponseObject(usageRaw)
	if !ok {
		return nil, fmt.Errorf("usage must be an object")
	}

	readCount := func(keys ...string) (*int64, error) {
		for _, key := range keys {
			raw, ok := usageFields[key]
			if !ok {
				continue
			}
			if isJSONNull(raw) {
				continue
			}
			var n json.Number
			if err := json.Unmarshal(raw, &n); err != nil {
				return nil, fmt.Errorf("usage.%s: %w", key, err)
			}
			v, err := n.Int64()
			if err != nil {
				return nil, fmt.Errorf("usage.%s: not an integer", key)
			}
			if v < 0 {
				return nil, fmt.Errorf("usage.%s: negative token count", key)
			}
			return &v, nil
		}
		return nil, nil
	}

	u := &decisionUsage{}
	var err error

	switch protocol {
	case decision.Ollama, decision.TypeSafe:
		u.inputTokens, err = readCount("input_tokens")
		if err != nil {
			return nil, err
		}
		u.outputTokens, err = readCount("output_tokens")
		if err != nil {
			return nil, err
		}

	case decision.OpenRouter:
		// OpenRouter uses prompt_tokens/completion_tokens OpenAI-style naming.
		u.inputTokens, err = readCount("prompt_tokens")
		if err != nil {
			return nil, err
		}
		u.outputTokens, err = readCount("completion_tokens")
		if err != nil {
			return nil, err
		}
		// OpenRouter cost is reported in OpenRouter credits (not USD).
		if costRaw, ok := usageFields["cost"]; ok && !isJSONNull(costRaw) {
			amount, err := accounting.ParseJSONAmount(costRaw)
			if err != nil {
				return nil, fmt.Errorf("usage.cost: %w", err)
			}
			s := string(amount)
			u.openRouterCost = &s
		}
	}

	if u.inputTokens == nil && u.outputTokens == nil && u.openRouterCost == nil {
		return nil, nil
	}
	return u, nil
}

// buildDecisionAccounting constructs the final per-attempt accounting snapshot.
//
// Token accounting:
//   - Exact non-negative counters are collected with fidelity "metered"
//   - Explicit zero is included as a collected reading (zero ≠ absent)
//   - When both input and output are known, a derived-exact total is added
//   - Missing dimensions are absent from the entry (not zero)
//
// Model identity:
//   - The requested model is always reported with role "requested"
//   - The reported/served model from the provider is recorded with role "served"
//     only when the protocol confirms independent serving identity evidence:
//     TypeSafe echoes a dated snapshot version; OpenRouter echoes the upstream
//     model. Ollama echoes the request name, which is not independent evidence.
//   - Mutable aliases (like "jev-latest") are reported as "selected" to avoid
//     pricing a moving alias as a versioned model.
//
// OpenRouter cost:
//   - usage.cost is OpenRouter credit units, not USD
//   - Recorded as credits with provider "openrouter", unit "credit"
//   - Never used to derive USD pricing
//
// Local Ollama:
//   - No external API charge (local deployment, no energy/hardware measurement)
//   - No cost entry generated; coverage reflects inapplicability
//
// Coverage:
//   - Token coverage: "complete" when both input and output are reported
//   - Token coverage: "partial" when only one dimension is present
//   - Token coverage: "unknown" when no token usage is present
//   - Cost coverage: "inapplicable" for Ollama local
//   - Cost coverage: "partial" for OpenRouter when credits present but no audit
//   - Cost coverage: "unknown" for TypeSafe (no cost field documented)
func buildDecisionAccounting(
	invocation *decision.Request,
	reportedModel string, // from provider response (may be empty)
	upstreamProvider string, // OpenRouter upstream (may be empty)
	usage *decisionUsage,
	protocol decision.Protocol,
) *contract.Accounting {
	r := accounting.NewRecorder()

	// Record model identities before any error short-circuits.
	requestedModel := invocation.Model()

	// Requested model: always known from the invocation.
	_ = r.ReportModel(contract.AccountingModel{
		ID:     requestedModel,
		Role:   "requested",
		Source: "decision-request",
	})

	// Served/selected model from provider response.
	if reportedModel != "" {
		role, source := servedModelRole(requestedModel, reportedModel, protocol)
		_ = r.ReportModel(contract.AccountingModel{
			ID:     reportedModel,
			Role:   role,
			Source: source,
		})
	}

	entry := contract.AccountingEntry{ID: "decision"}

	// Token dimensions from usage.
	if usage != nil {
		source := decisionUsageSource(protocol)
		tokens := &contract.TokenMeasures{}
		if usage.inputTokens != nil {
			tokens.Input = collectedCount(*usage.inputTokens, source)
		}
		if usage.outputTokens != nil {
			tokens.Output = collectedCount(*usage.outputTokens, source)
		}
		// Derive total only when both input and output are known.
		if usage.inputTokens != nil && usage.outputTokens != nil {
			total, err := accounting.AddCount(
				contract.Count(strconv.FormatInt(*usage.inputTokens, 10)),
				contract.Count(strconv.FormatInt(*usage.outputTokens, 10)),
			)
			if err == nil {
				tokens.Total = contract.Measure[contract.Count]{
					Collected: &contract.Reading[contract.Count]{
						Value:    total,
						Source:   source,
						Fidelity: "derived-exact",
					},
				}
			}
		}
		if usage.inputTokens != nil || usage.outputTokens != nil {
			entry.Tokens = tokens
		}
	}

	// OpenRouter credits from usage.cost.
	if protocol == decision.OpenRouter && usage != nil && usage.openRouterCost != nil {
		entry.Credits = []contract.CreditMeasure{{
			Provider: "openrouter",
			Unit:     "credit",
			Amount: contract.Measure[contract.Amount]{
				Collected: &contract.Reading[contract.Amount]{
					Value:    contract.Amount(*usage.openRouterCost),
					Source:   "openrouter-usage",
					Fidelity: "provider-estimate",
				},
			},
		}}
	}

	// Assign served model to the entry for providers with independent serving evidence.
	if reportedModel != "" {
		role, _ := servedModelRole(requestedModel, reportedModel, protocol)
		if role == "served" {
			entry.Provider = providerSlugFor(protocol)
			entry.Model = reportedModel
		}
	}

	// Record the entry when it carries useful data.
	if entry.Tokens != nil || len(entry.Credits) > 0 || len(entry.Costs) > 0 {
		_ = r.Record(accounting.Part{Scope: "invocation", Entry: entry})
	}

	// Token coverage.
	tokenCoverage, tokenReason := decisionTokenCoverage(usage)
	_ = r.SetCoverage(contract.AccountingKey{Kind: "tokens"}, tokenCoverage, tokenReason)

	// Credit coverage.
	if protocol == decision.OpenRouter {
		if usage != nil && usage.openRouterCost != nil {
			_ = r.SetCoverage(
				contract.AccountingKey{Kind: "credits", Provider: "openrouter", Unit: "credit"},
				"complete", "openrouter-usage-cost",
			)
		} else {
			_ = r.SetCoverage(
				contract.AccountingKey{Kind: "credits", Provider: "openrouter", Unit: "credit"},
				"unknown", "usage-cost-absent",
			)
		}
	} else {
		// Non-OpenRouter providers have no credit billing.
		_ = r.SetCoverage(contract.AccountingKey{Kind: "credits"}, "inapplicable", "")
	}

	// Cost coverage.
	switch protocol {
	case decision.Ollama:
		// Local Ollama: no external API billing charge. This applies only to
		// confirmed local deployment (loopback endpoint enforced by config).
		_ = r.SetCoverage(
			contract.AccountingKey{Kind: "cost", Currency: "USD", Basis: "api-equivalent"},
			"inapplicable", "local-ollama",
		)
	case decision.TypeSafe:
		// TypeSafe does not currently document a cost field.
		_ = r.SetCoverage(
			contract.AccountingKey{Kind: "cost", Currency: "USD", Basis: "api-equivalent"},
			"unknown", "no-documented-cost-field",
		)
	case decision.OpenRouter:
		// OpenRouter credit cost is reported, not USD api-equivalent.
		_ = r.SetCoverage(
			contract.AccountingKey{Kind: "cost", Currency: "USD", Basis: "api-equivalent"},
			"inapplicable", "openrouter-credits-only",
		)
	}

	// Context from OpenRouter upstream provider for model source clarity.
	if upstreamProvider != "" && protocol == decision.OpenRouter {
		_ = r.ReportModel(contract.AccountingModel{
			ID:     upstreamProvider,
			Role:   "selected",
			Source: "openrouter-upstream",
		})
	}

	a, err := r.Finish()
	if err != nil {
		return nil
	}
	return a
}

// decisionTokenCoverage returns coverage state and reason for token accounting.
func decisionTokenCoverage(usage *decisionUsage) (string, string) {
	if usage == nil {
		return "unknown", "usage-absent"
	}
	if usage.inputTokens != nil && usage.outputTokens != nil {
		return "complete", ""
	}
	if usage.inputTokens != nil || usage.outputTokens != nil {
		return "partial", "partial-token-report"
	}
	return "unknown", "no-token-counts-reported"
}

// servedModelRole classifies a reported model's role and source. TypeSafe
// echoes a dated version snapshot (independent serving evidence). OpenRouter
// echoes the upstream routing model (independent serving evidence). Ollama
// echoes the request model name, which is not independent evidence of a
// different served model.
//
// A mutable alias (no dot-separated date in the identifier) from TypeSafe is
// classified as "selected" rather than "served" to avoid pricing a moving
// alias as a versioned model. Only version-qualified identities may be "served".
func servedModelRole(requested, reported string, protocol decision.Protocol) (string, string) {
	switch protocol {
	case decision.TypeSafe:
		// TypeSafe returns serving model version (e.g. "jev-latest-20261201").
		// A versioned identifier has a distinguishable structure from the alias.
		// Never price the mutable alias as a versioned billing identity.
		if isVersionedModelID(reported) {
			return "served", "typesafe-model-response"
		}
		return "selected", "typesafe-model-response"
	case decision.OpenRouter:
		// OpenRouter echoes the routing model identifier from the response.
		return "served", "openrouter-model-response"
	default:
		// Ollama: echoes the request name, not independent serving evidence.
		return "selected", "ollama-model-response"
	}
}

// isVersionedModelID returns true when a TypeSafe model identifier includes
// an explicit version suffix (e.g. "jev-latest-20261201"). Mutable aliases
// like "jev-latest" (no date suffix) return false.
func isVersionedModelID(id string) bool {
	parts := strings.Split(id, "-")
	if len(parts) < 2 {
		return false
	}
	last := parts[len(parts)-1]
	// A date suffix is 8 digits (YYYYMMDD).
	if len(last) == 8 {
		for _, c := range last {
			if c < '0' || c > '9' {
				return false
			}
		}
		return true
	}
	return false
}

// decisionUsageSource returns the accounting source name for a protocol.
func decisionUsageSource(protocol decision.Protocol) string {
	switch protocol {
	case decision.TypeSafe:
		return "typesafe-usage"
	case decision.OpenRouter:
		return "openrouter-usage"
	default:
		return "ollama-usage"
	}
}

// providerSlugFor returns the canonical provider name for an entry.
func providerSlugFor(protocol decision.Protocol) string {
	switch protocol {
	case decision.TypeSafe:
		return "typesafe"
	case decision.OpenRouter:
		return "openrouter"
	default:
		return "ollama"
	}
}

// collectedCount builds a metered collected reading from a non-negative count.
func collectedCount(n int64, source string) contract.Measure[contract.Count] {
	return contract.Measure[contract.Count]{
		Collected: &contract.Reading[contract.Count]{
			Value:    contract.Count(strconv.FormatInt(n, 10)),
			Source:   source,
			Fidelity: "metered",
		},
	}
}

// decodeResponseObject decodes a JSON object without converting number precision.
func decodeResponseObject(raw []byte) (map[string]json.RawMessage, bool) {
	var fields map[string]json.RawMessage
	err := json.Unmarshal(raw, &fields)
	return fields, err == nil && fields != nil
}

// isJSONNull reports whether a raw JSON value is null or empty.
func isJSONNull(raw json.RawMessage) bool {
	trimmed := strings.TrimSpace(string(raw))
	return trimmed == "" || trimmed == "null"
}

// buildTimeoutAccounting builds an accounting snapshot for a timeout/cancellation
// outcome where token usage may have been consumed but cannot be collected.
// The coverage reflects the ambiguity: a timeout after submission may have incurred
// charges that are not measurable without a reconciliation query.
func buildTimeoutAccounting(invocation *decision.Request, protocol decision.Protocol, reason string) *contract.Accounting {
	r := accounting.NewRecorder()
	if invocation != nil {
		_ = r.ReportModel(contract.AccountingModel{
			ID:     invocation.Model(),
			Role:   "requested",
			Source: "decision-request",
		})
	}
	_ = r.SetCoverage(contract.AccountingKey{Kind: "tokens"}, "unknown", reason)
	switch protocol {
	case decision.Ollama:
		_ = r.SetCoverage(contract.AccountingKey{Kind: "cost", Currency: "USD", Basis: "api-equivalent"}, "inapplicable", "local-ollama")
		_ = r.SetCoverage(contract.AccountingKey{Kind: "credits"}, "inapplicable", "")
	case decision.TypeSafe:
		_ = r.SetCoverage(contract.AccountingKey{Kind: "cost", Currency: "USD", Basis: "api-equivalent"}, "unknown", reason)
		_ = r.SetCoverage(contract.AccountingKey{Kind: "credits"}, "inapplicable", "")
	case decision.OpenRouter:
		_ = r.SetCoverage(contract.AccountingKey{Kind: "cost", Currency: "USD", Basis: "api-equivalent"}, "inapplicable", "openrouter-credits-only")
		_ = r.SetCoverage(contract.AccountingKey{Kind: "credits", Provider: "openrouter", Unit: "credit"}, "unknown", reason)
	}
	a, err := r.Finish()
	if err != nil {
		return nil
	}
	return a
}
