// Package decision validates text-only System One invocations and translates
// their request and response bodies without performing transport.
package decision

import (
	"encoding/json"
	"fmt"
	"io"
	"regexp"
	"slices"
	"strings"
	"unicode/utf8"

	"github.com/muxlio/muxlio-adapters/contract"
)

const (
	OutputPort = "decision"
	Version    = "1"
)

type Protocol string

const (
	Ollama     Protocol = "ollama"
	TypeSafe   Protocol = "typesafe"
	OpenRouter Protocol = "openrouter"
)

// Provider is operator configuration. Zero limits use the portable defaults.
type Provider struct {
	Protocol       Protocol
	DefaultModel   string
	MaxBodyBytes   int
	MaxQuestions   int
	MaxChoices     int
	MaxScoreLevels int
}

// Request is a validated invocation. Its zero value cannot encode or decode.
type Request struct {
	provider string
	protocol Protocol
	wire     wireRequest
	body     []byte
}

type wireRequest struct {
	Model     string              `json:"model"`
	State     string              `json:"state"`
	Questions map[string]question `json:"questions"`
}

type question struct {
	Type         string `json:"type"`
	Instructions string `json:"instructions"`
	Criteria     any    `json:"criteria,omitempty"`
}

// ReadRequest reads the raw adapter stdin envelope, then validates and prepares
// the provider request. Configured providers and authorization are operator-owned.
func ReadRequest(reader io.Reader, providers map[string]Provider) (*Request, error) {
	raw, err := readJSON(reader)
	if err != nil {
		return nil, err
	}
	var req contract.Request
	if err := contract.DecodeJSON(raw, &req); err != nil {
		return nil, fmt.Errorf("invalid decision executor request")
	}
	return PrepareRequest(raw, req, providers)
}

// PrepareRequest checks the raw envelope shape and prepares the inference body.
// Raw must already have passed ValidateJSON and req must be decoded from raw.
func PrepareRequest(raw []byte, req contract.Request, providers map[string]Provider) (*Request, error) {
	fields, ok := decodeObject(raw)
	if !ok || !hasOnly(fields, "authorization", "traceContext", "environment",
		"sessionInputs", "session", "action", "operationAttemptId", "effect", "idempotencyKey",
		"contractVersion", "requiredCapabilities", "remoteTask", "secrets", "hostExecutionAllowed",
		"workspace", "runId", "activationId", "attemptId", "executorVersion", "executor", "task",
		"params", "inputs", "outputs", "scopePath", "nodeId", "workDir") {
		return nil, fmt.Errorf("invalid decision executor envelope")
	}
	outputs, _ := decodeObject(fields["outputs"])
	output, ok := decodeObject(outputs[OutputPort])
	if len(outputs) != 1 || !ok || !hasOnly(output, "mime", "path", "schema") {
		return nil, fmt.Errorf("decision requires one inline JSON output port")
	}
	for _, name := range []string{"mime", "path"} {
		if value, present := output[name]; present && !strings.HasPrefix(strings.TrimSpace(string(value)), `"`) {
			return nil, fmt.Errorf("invalid decision output declaration")
		}
	}
	return prepare(req, providers)
}

func prepare(req contract.Request, providers map[string]Provider) (*Request, error) {
	if req.Session != nil || len(req.SessionInputs) != 0 || req.RemoteTask != nil || req.Action != "" ||
		req.IdempotencyKey != "" || req.Effect == "reconcilable" || req.Effect == "idempotency-key" || req.Effect == "idempotent-with-key" {
		return nil, fmt.Errorf("decision does not support session or remote operations")
	}
	if req.ContractVersion != "" && req.ContractVersion != contract.Version || len(req.RequiredCapabilities) != 0 {
		return nil, fmt.Errorf("unsupported decision executor contract requirements")
	}
	decl, exists := req.Outputs[OutputPort]
	if len(req.Outputs) != 1 || !exists || decl.Path != "" || (decl.Mime != "" && decl.Mime != "application/json") {
		return nil, fmt.Errorf("decision requires one inline JSON output port")
	}
	params, ok := decodeObject(req.Params)
	if !ok || !hasOnly(params, "provider", "model", "questions", "executionPolicy", "secretRefs", "isolation", "requireSupervisorIsolation") {
		return nil, fmt.Errorf("invalid decision params")
	}
	name, ok := nonblank(params["provider"])
	provider, configured := providers[name]
	if !ok || !configured {
		return nil, fmt.Errorf("decision requires an explicitly configured provider")
	}
	switch provider.Protocol {
	case Ollama, TypeSafe, OpenRouter:
	default:
		return nil, fmt.Errorf("unsupported decision protocol")
	}
	if provider.MaxBodyBytes < 0 || provider.MaxQuestions < 0 || provider.MaxChoices < 0 || provider.MaxScoreLevels < 0 {
		return nil, fmt.Errorf("invalid decision provider limits")
	}
	model := provider.DefaultModel
	if raw, present := params["model"]; present {
		model, ok = nonblank(raw)
		if !ok || req.Authorization == nil ||
			(!slices.Contains(req.Authorization.AllowedModels, model) &&
				!slices.Contains(req.Authorization.AllowedModels, name+"/"+model)) {
			return nil, fmt.Errorf("decision model selection is unauthorized")
		}
	}
	if strings.TrimSpace(model) == "" || strings.TrimSpace(model) != model || !utf8.ValidString(model) {
		return nil, fmt.Errorf("decision requires a valid requested model")
	}
	var state string
	switch value := req.Inputs["state"].(type) {
	case string:
		state = value
	case map[string]any, []any:
		data, err := json.Marshal(value)
		if err != nil {
			return nil, fmt.Errorf("invalid decision state")
		}
		state = string(data)
	}
	if strings.TrimSpace(state) == "" {
		return nil, fmt.Errorf("decision inputs.state must be nonblank text, an object or an array")
	}
	rawQuestions, ok := decodeObject(params["questions"])
	if !ok || len(rawQuestions) < 1 || len(rawQuestions) > limit(provider.MaxQuestions, 64) {
		return nil, fmt.Errorf("decision question count is outside supported limits")
	}
	wire := wireRequest{Model: model, State: state, Questions: make(map[string]question, len(rawQuestions))}
	for key, raw := range rawQuestions {
		if !questionName.MatchString(key) || slices.Contains(prototypeNames, key) {
			return nil, fmt.Errorf("invalid decision question name")
		}
		q, err := parseQuestion(raw, provider)
		if err != nil {
			return nil, fmt.Errorf("decision question %q: %w", key, err)
		}
		wire.Questions[key] = q
	}
	body, err := json.Marshal(wire)
	if err != nil {
		return nil, fmt.Errorf("could not encode decision request")
	}
	maxBody := limit(provider.MaxBodyBytes, MaxJSONBytes)
	if provider.Protocol == Ollama {
		maxBody = min(maxBody, 64<<10)
	}
	if len(body) > maxBody {
		return nil, fmt.Errorf("decision provider request exceeds %d bytes", maxBody)
	}
	return &Request{provider: name, protocol: provider.Protocol, wire: wire, body: body}, nil
}

var questionName = regexp.MustCompile(`^[A-Za-z0-9_-]{1,64}$`)
var prototypeNames = []string{
	"__proto__", "constructor", "prototype", "toString", "toLocaleString", "valueOf",
	"hasOwnProperty", "isPrototypeOf", "propertyIsEnumerable", "__defineGetter__",
	"__defineSetter__", "__lookupGetter__", "__lookupSetter__",
}

func limit(configured, portable int) int {
	if configured == 0 {
		return portable
	}
	return min(configured, portable)
}

func parseQuestion(raw json.RawMessage, provider Provider) (question, error) {
	fields, ok := decodeObject(raw)
	instructions, validText := nonblank(fields["instructions"])
	if !ok || !validText || !hasOnly(fields, "type", "instructions", "criteria") {
		return question{}, fmt.Errorf("expected a type, nonblank instructions and supported criteria")
	}
	kind, _ := nonblank(fields["type"])
	q := question{Type: kind, Instructions: instructions}
	criteria := fields["criteria"]
	switch kind {
	case "noul":
		if criteria == nil {
			return q, nil
		}
		values, ok := stringMap(criteria)
		if ok && len(values) == 2 && values["true"] != "" && values["false"] != "" {
			q.Criteria = values
			return q, nil
		}
	case "choice":
		values, ok := stringMap(criteria)
		if ok && len(values) >= 2 && len(values) <= limit(provider.MaxChoices, 26) {
			q.Criteria = values
			return q, nil
		}
	case "score":
		var levels []string
		if json.Unmarshal(criteria, &levels) == nil && len(levels) >= 2 && len(levels) <= limit(provider.MaxScoreLevels, 10) {
			seen := make(map[string]bool, len(levels))
			for _, level := range levels {
				if strings.TrimSpace(level) == "" || seen[level] {
					return question{}, fmt.Errorf("score levels must be nonblank and distinct")
				}
				seen[level] = true
			}
			q.Criteria = levels
			return q, nil
		}
	default:
		return question{}, fmt.Errorf("unsupported question type")
	}
	return question{}, fmt.Errorf("invalid %s criteria", kind)
}

// Encode returns the provider JSON body for a validated request.
func (r *Request) Encode() ([]byte, error) {
	if r == nil || len(r.body) == 0 {
		return nil, fmt.Errorf("uninitialized decision request")
	}
	return slices.Clone(r.body), nil
}

// Model returns the effective model selected for the invocation.
func (r *Request) Model() string { return r.wire.Model }

// InputStrings returns the question instruction strings from the wire request.
// These are values the adapter sends to the provider and that should not be
// reflected back in provider-reported metadata without sanitization.
func (r *Request) InputStrings() []string {
	if r == nil {
		return nil
	}
	out := make([]string, 0, len(r.wire.Questions))
	for _, q := range r.wire.Questions {
		if q.Instructions != "" {
			out = append(out, q.Instructions)
		}
	}
	return out
}
