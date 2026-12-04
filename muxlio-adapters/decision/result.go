package decision

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"maps"
	"math/big"
	"strconv"
	"strings"
	"unicode"

	"github.com/muxlio/muxlio-adapters/contract"
)

// Output is the versioned value written directly to the decision port.
type Output struct {
	Version          string            `json:"version"`
	Provider         string            `json:"provider"`
	RequestedModel   string            `json:"requestedModel"`
	ReportedModel    string            `json:"reportedModel,omitempty"`
	UpstreamProvider string            `json:"upstreamProvider,omitempty"`
	RequestID        string            `json:"requestId,omitempty"`
	Answers          map[string]Answer `json:"answers"`
}

// Answer is discriminated by Type. Numbers retain their wire precision.
type Answer struct {
	Type          string                 `json:"type"`
	Noul          json.Number            `json:"noul,omitempty"`
	Choice        string                 `json:"choice,omitempty"`
	Score         json.Number            `json:"score,omitempty"`
	Legend        map[string]string      `json:"legend,omitempty"`
	Probabilities map[string]json.Number `json:"probabilities,omitempty"`
	Confidence    json.Number            `json:"confidence,omitempty"`
}

// ReadResult decodes a successful provider response body. Callers handle
// transport status separately. Invalid bodies produce an executor failure.
func (r *Request) ReadResult(reader io.Reader) contract.Result {
	out, err := r.decodeResponse(reader)
	if err != nil {
		return contract.Result{Error: err.Error()}
	}
	return contract.Result{Outputs: map[string]any{OutputPort: out}}
}

func (r *Request) decodeResponse(reader io.Reader) (Output, error) {
	if r == nil || len(r.body) == 0 {
		return Output{}, fmt.Errorf("uninitialized decision request")
	}
	raw, err := readJSON(reader)
	if err != nil {
		return Output{}, err
	}
	fields, ok := decodeObject(raw)
	if !ok || fields["error"] != nil {
		return Output{}, fmt.Errorf("invalid decision provider response")
	}
	out := Output{
		Version: Version, Provider: r.provider, RequestedModel: r.wire.Model,
		Answers: make(map[string]Answer, len(r.wire.Questions)),
	}
	for key, dst := range map[string]*string{"model": &out.ReportedModel, "provider": &out.UpstreamProvider, "id": &out.RequestID} {
		value, present := fields[key]
		if !present || bytes.Equal(bytes.TrimSpace(value), []byte("null")) {
			continue
		}
		text, ok := nonblank(value)
		if !ok || len(text) > 512 || strings.ContainsFunc(text, unicode.IsControl) {
			return Output{}, fmt.Errorf("invalid decision response metadata")
		}
		if r.protocol == OpenRouter || (key == "model" && r.protocol == TypeSafe) {
			*dst = text
		}
	}
	answers, ok := decodeObject(fields["answers"])
	if !ok || len(answers) != len(r.wire.Questions) {
		return Output{}, fmt.Errorf("decision response must answer exactly the requested questions")
	}
	for name, question := range r.wire.Questions {
		answer, err := parseAnswer(answers[name], question, r.protocol == OpenRouter)
		if err != nil {
			return Output{}, fmt.Errorf("decision answer %q: %w", name, err)
		}
		out.Answers[name] = answer
	}
	return out, nil
}

func parseAnswer(raw json.RawMessage, question question, optionalDistribution bool) (Answer, error) {
	fields, ok := decodeObject(raw)
	kind, _ := nonblank(fields["type"])
	if !ok {
		return Answer{}, fmt.Errorf("missing or malformed answer")
	}
	answer := Answer{Type: kind}
	if kind == "refusal" && hasOnly(fields, "type") {
		return answer, nil
	}
	if kind != question.Type {
		return Answer{}, fmt.Errorf("unexpected answer type")
	}
	if raw := fields["confidence"]; raw != nil {
		number, value := exactNumber(raw)
		if !inRange(value, 1) {
			return Answer{}, fmt.Errorf("invalid confidence")
		}
		answer.Confidence = number
	}
	switch kind {
	case "noul":
		number, value := exactNumber(fields["noul"])
		if !inRange(value, 1) || !hasOnly(fields, "type", "noul", "confidence") {
			return Answer{}, fmt.Errorf("invalid noul")
		}
		answer.Noul = number
	case "choice":
		choice, ok := nonblank(fields["choice"])
		criteria := question.Criteria.(map[string]string)
		if !ok || criteria[choice] == "" || !hasOnly(fields, "type", "choice", "probabilities", "confidence") {
			return Answer{}, fmt.Errorf("invalid choice")
		}
		answer.Choice = choice
		numbers, values, err := distribution(fields["probabilities"], criteria, optionalDistribution)
		if err != nil {
			return Answer{}, err
		}
		for _, value := range values {
			if value.Cmp(values[choice]) > 0 {
				return Answer{}, fmt.Errorf("chosen option does not have maximum probability")
			}
		}
		answer.Probabilities = numbers
	case "score":
		if !hasOnly(fields, "type", "score", "legend", "probabilities", "confidence") {
			return Answer{}, fmt.Errorf("invalid score fields")
		}
		levels := question.Criteria.([]string)
		number, value := exactNumber(fields["score"])
		if !inRange(value, len(levels)-1) {
			return Answer{}, fmt.Errorf("score is outside the authored scale")
		}
		legend := make(map[string]string, len(levels))
		for i, level := range levels {
			legend[strconv.Itoa(i)] = level
		}
		if raw := fields["legend"]; raw != nil {
			reported, ok := stringMap(raw)
			if !ok || !maps.Equal(reported, legend) {
				return Answer{}, fmt.Errorf("score legend does not match the authored scale")
			}
		}
		numbers, values, err := distribution(fields["probabilities"], legend, optionalDistribution)
		if err != nil {
			return Answer{}, err
		}
		if values != nil {
			weighted := new(big.Rat)
			for i := range levels {
				term := new(big.Rat).Mul(big.NewRat(int64(i), 1), values[strconv.Itoa(i)])
				weighted.Add(weighted, term)
			}
			roundingUnits := 1 + len(levels)*(len(levels)-1)/2
			if !withinRounding(value, weighted, roundingUnits) {
				return Answer{}, fmt.Errorf("score disagrees with its weighted distribution")
			}
		}
		answer.Score, answer.Legend, answer.Probabilities = number, legend, numbers
	}
	return answer, nil
}

func distribution(raw json.RawMessage, labels map[string]string, optional bool) (map[string]json.Number, map[string]*big.Rat, error) {
	if raw == nil && optional {
		return nil, nil, nil
	}
	fields, ok := decodeObject(raw)
	if !ok || len(fields) != len(labels) {
		return nil, nil, fmt.Errorf("distribution must contain every authored option")
	}
	numbers := make(map[string]json.Number, len(labels))
	values := make(map[string]*big.Rat, len(labels))
	total := new(big.Rat)
	for label := range labels {
		number, value := exactNumber(fields[label])
		if !inRange(value, 1) {
			return nil, nil, fmt.Errorf("invalid or missing distribution probability")
		}
		numbers[label], values[label] = number, value
		total.Add(total, value)
	}
	if !withinRounding(total, big.NewRat(1, 1), len(labels)) {
		return nil, nil, fmt.Errorf("distribution does not sum to one within rounding tolerance")
	}
	return numbers, values, nil
}

func exactNumber(raw json.RawMessage) (json.Number, *big.Rat) {
	raw = bytes.TrimSpace(raw)
	if len(raw) == 0 || len(raw) > 1024 || (raw[0] != '-' && (raw[0] < '0' || raw[0] > '9')) {
		return "", nil
	}
	// The raw scanner has already checked JSON number syntax. Bound the
	// exponent before rational conversion to keep validation work bounded.
	number := string(raw)
	if offset := strings.IndexAny(number, "eE"); offset >= 0 {
		exponent, err := strconv.Atoi(number[offset+1:])
		if err != nil || exponent < -1024 || exponent > 1024 {
			return "", nil
		}
	}
	value, ok := new(big.Rat).SetString(number)
	if !ok {
		return "", nil
	}
	return json.Number(number), value
}

func inRange(value *big.Rat, upper int) bool {
	return value != nil && value.Sign() >= 0 && value.Cmp(big.NewRat(int64(upper), 1)) <= 0
}

func withinRounding(actual, expected *big.Rat, units int) bool {
	difference := new(big.Rat).Sub(actual, expected)
	return difference.Abs(difference).Cmp(big.NewRat(int64(units), 20000)) <= 0
}
