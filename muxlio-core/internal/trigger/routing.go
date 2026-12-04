package trigger

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"math/big"
	"reflect"
	"strings"

	"github.com/muxlio/muxlio-core/internal/state"
)

// Additional delivery states for F13-F16.
const (
	DeliveryFiltered       = "filtered"
	DeliveryConflict       = "conflict"
	DeliveryCapacityDenied = "capacity_denied"
	DeliveryTargetMissing  = "target_missing"
	DeliveryTargetClosed   = "target_closed"
	DeliveryIgnored        = "ignored"
	DeliveryManual         = "manual"
)

// Route modes (F15 & F16).
const (
	RouteModeStart         = "start"
	RouteModeSignal        = "signal"
	RouteModeAppend        = "append"
	RouteModeStartOrSignal = "start-or-signal"
	RouteModeStartOrAppend = "start-or-append"
)

// Dedup modes (F15).
const (
	DedupModeLegacy  = "legacy"
	DedupModeEventID = "event-id"
)

// FilterPredicate evaluates one deterministic RFC 6901 JSON Pointer check
// against a signed JSON webhook payload without executing user code.
type FilterPredicate struct {
	Pointer string          `json:"pointer"`
	Op      string          `json:"op"` // "eq", "neq", "in", "exists", "prefix"
	Value   json.RawMessage `json:"value,omitempty"`
}

// WebhookFilter combines deterministic predicates over a signed JSON body.
// When All is non-empty, every predicate in All must match. When Any is
// non-empty, at least one predicate in Any must match.
type WebhookFilter struct {
	All []FilterPredicate `json:"all,omitempty"`
	Any []FilterPredicate `json:"any,omitempty"`
}

// RouteSpec defines operator-authorized event routing for a trigger (F15 & F16).
// External webhook payloads can NEVER choose targetRunId, signalName, or
// collectionName; those are pinned on the trigger definition by the operator.
type RouteSpec struct {
	Mode             string          `json:"mode"` // "start", "signal", "append", "start-or-signal", "start-or-append"
	TargetRunID      string          `json:"targetRunId,omitempty"`
	SignalName       string          `json:"signalName,omitempty"`
	SignalSchema     json.RawMessage `json:"signalSchema,omitempty"`
	CollectionName   string          `json:"collectionName,omitempty"`
	ItemMapping      json.RawMessage `json:"itemMapping,omitempty"`
	FirstEventPolicy string          `json:"firstEventPolicy,omitempty"` // "input-only" (default) or "input-and-route"
	OnMissingTarget  string          `json:"onMissingTarget,omitempty"`  // "reject" (default), "ignore", "retryable"
	OnClosedTarget   string          `json:"onClosedTarget,omitempty"`   // "reject" (default), "ignore", "new-generation"
}

// CorrelationSpec binds multiple inbound events for an external entity to a
// single authorized run within an isolated namespace (F16).
type CorrelationSpec struct {
	Namespace        string `json:"namespace,omitempty"`
	KeyPointer       string `json:"keyPointer"`
	MaxActiveKeys    int    `json:"maxActiveKeys,omitempty"`
	RetentionSeconds int    `json:"retentionSeconds,omitempty"`
}

// EffectiveMode returns the normalized route mode (defaulting to "start").
func (t *Trigger) EffectiveMode() string {
	if t == nil || t.Route == nil || t.Route.Mode == "" {
		return RouteModeStart
	}
	return t.Route.Mode
}

// EffectiveCorrelationNamespace returns the isolated correlation namespace.
func (t *Trigger) EffectiveCorrelationNamespace() string {
	if t == nil || t.Correlation == nil {
		return ""
	}
	if ns := strings.TrimSpace(t.Correlation.Namespace); ns != "" {
		return ns
	}
	return "trigger:" + t.ID
}

func validateFilterPredicate(p FilterPredicate) error {
	if p.Pointer != "" && !strings.HasPrefix(p.Pointer, "/") {
		return fmt.Errorf("muxlio: filter pointer %q must start with '/'", p.Pointer)
	}
	switch p.Op {
	case "exists":
		return nil
	case "eq", "neq":
		if len(p.Value) == 0 || !json.Valid(p.Value) {
			return fmt.Errorf("muxlio: filter op %q requires a valid JSON value", p.Op)
		}
		return nil
	case "prefix":
		var s string
		if len(p.Value) == 0 || json.Unmarshal(p.Value, &s) != nil {
			return errors.New("muxlio: filter op \"prefix\" requires a JSON string value")
		}
		return nil
	case "in":
		var arr []any
		if len(p.Value) == 0 || json.Unmarshal(p.Value, &arr) != nil || len(arr) == 0 || len(arr) > 128 {
			return errors.New("muxlio: filter op \"in\" requires a non-empty JSON array of at most 128 values")
		}
		return nil
	default:
		return fmt.Errorf("muxlio: unsupported filter op %q", p.Op)
	}
}

func validateFilter(f *WebhookFilter) error {
	if f == nil {
		return nil
	}
	if len(f.All) == 0 && len(f.Any) == 0 {
		return errors.New("muxlio: filter must declare at least one predicate in all or any")
	}
	if len(f.All)+len(f.Any) > 64 {
		return errors.New("muxlio: filter may contain at most 64 predicates")
	}
	for _, p := range f.All {
		if err := validateFilterPredicate(p); err != nil {
			return err
		}
	}
	for _, p := range f.Any {
		if err := validateFilterPredicate(p); err != nil {
			return err
		}
	}
	return nil
}

func validateRoutingAndCorrelation(t *Trigger) error {
	switch t.DedupMode {
	case "", DedupModeLegacy:
		if t.EventIDPointer != "" {
			return errors.New("muxlio: eventIdPointer requires dedupMode=\"event-id\"")
		}
	case DedupModeEventID:
		if !strings.HasPrefix(t.EventIDPointer, "/") {
			return errors.New("muxlio: dedupMode=\"event-id\" requires eventIdPointer starting with '/'")
		}
	default:
		return fmt.Errorf("muxlio: unsupported dedupMode %q", t.DedupMode)
	}

	if err := validateFilter(t.Filter); err != nil {
		return err
	}

	if t.Correlation != nil {
		if !strings.HasPrefix(t.Correlation.KeyPointer, "/") {
			return errors.New("muxlio: correlation.keyPointer must start with '/'")
		}
		if len(t.Correlation.Namespace) > MaxIDLen {
			return fmt.Errorf("muxlio: correlation.namespace exceeds %d characters", MaxIDLen)
		}
		if t.Correlation.MaxActiveKeys < 0 || t.Correlation.MaxActiveKeys > 100000 {
			return errors.New("muxlio: correlation.maxActiveKeys must be between 0 and 100000")
		}
		if t.Correlation.RetentionSeconds < 0 || t.Correlation.RetentionSeconds > MaxDeduplicationSeconds {
			return fmt.Errorf("muxlio: correlation.retentionSeconds must be between 0 and %d", MaxDeduplicationSeconds)
		}
	}

	mode := t.EffectiveMode()
	if t.Route == nil {
		if t.Correlation != nil {
			t.Route = &RouteSpec{Mode: RouteModeStart}
		}
		return nil
	}
	switch mode {
	case RouteModeStart:
		if t.Route.TargetRunID != "" || t.Route.SignalName != "" || t.Route.CollectionName != "" {
			return errors.New("muxlio: start route mode does not accept targetRunId, signalName, or collectionName")
		}
	case RouteModeSignal, RouteModeStartOrSignal:
		if strings.TrimSpace(t.Route.SignalName) == "" || strings.Contains(t.Route.SignalName, "/") {
			return errors.New("muxlio: signal route requires a valid signalName")
		}
		if t.Route.CollectionName != "" {
			return errors.New("muxlio: signal route cannot set collectionName")
		}
		if len(t.Route.SignalSchema) > 0 && !json.Valid(t.Route.SignalSchema) {
			return errors.New("muxlio: route.signalSchema must be valid JSON")
		}
		if mode == RouteModeSignal && t.Route.TargetRunID == "" && t.Correlation == nil {
			return errors.New("muxlio: signal route requires targetRunId or correlation")
		}
		if mode == RouteModeStartOrSignal {
			if t.Correlation == nil {
				return errors.New("muxlio: start-or-signal route requires correlation")
			}
			if t.Route.TargetRunID != "" {
				return errors.New("muxlio: start-or-signal route uses correlation rather than fixed targetRunId")
			}
		}
	case RouteModeAppend, RouteModeStartOrAppend:
		if strings.TrimSpace(t.Route.CollectionName) == "" || strings.Contains(t.Route.CollectionName, "/") {
			return errors.New("muxlio: append route requires a valid collectionName")
		}
		if t.Route.SignalName != "" {
			return errors.New("muxlio: append route cannot set signalName")
		}
		if mode == RouteModeAppend && t.Route.TargetRunID == "" && t.Correlation == nil {
			return errors.New("muxlio: append route requires targetRunId or correlation")
		}
		if mode == RouteModeStartOrAppend {
			if t.Correlation == nil {
				return errors.New("muxlio: start-or-append route requires correlation")
			}
			if t.Route.TargetRunID != "" {
				return errors.New("muxlio: start-or-append route uses correlation rather than fixed targetRunId")
			}
		}
	default:
		return fmt.Errorf("muxlio: unsupported route mode %q", mode)
	}

	if len(t.Route.ItemMapping) > 0 && !json.Valid(t.Route.ItemMapping) {
		return ErrInvalidMapping
	}
	switch t.Route.FirstEventPolicy {
	case "", "input-only", "input-and-route":
	default:
		return fmt.Errorf("muxlio: unsupported firstEventPolicy %q", t.Route.FirstEventPolicy)
	}
	switch t.Route.OnMissingTarget {
	case "", "reject", "ignore", "retryable":
	default:
		return fmt.Errorf("muxlio: unsupported onMissingTarget %q", t.Route.OnMissingTarget)
	}
	switch t.Route.OnClosedTarget {
	case "", "reject", "ignore", "new-generation":
		if t.Route.OnClosedTarget == "new-generation" && mode != RouteModeStartOrSignal && mode != RouteModeStartOrAppend {
			return errors.New("muxlio: onClosedTarget=\"new-generation\" is only valid for start-or-signal and start-or-append")
		}
	default:
		return fmt.Errorf("muxlio: unsupported onClosedTarget %q", t.Route.OnClosedTarget)
	}
	return nil
}

func decodeJSONWithNumbers(raw []byte) (any, error) {
	if !json.Valid(raw) {
		return nil, ErrInvalidPayload
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	var v any
	if err := dec.Decode(&v); err != nil {
		return nil, ErrInvalidPayload
	}
	return v, nil
}

func jsonValuesEqual(a, b any) bool {
	if na, ok := a.(json.Number); ok {
		if nb, ok := b.(json.Number); ok {
			return jsonNumbersEqual(na, nb)
		}
	}
	switch va := a.(type) {
	case map[string]any:
		vb, ok := b.(map[string]any)
		if !ok || len(va) != len(vb) {
			return false
		}
		for key, item := range va {
			if !jsonValuesEqual(item, vb[key]) {
				return false
			}
		}
		return true
	case []any:
		vb, ok := b.([]any)
		if !ok || len(va) != len(vb) {
			return false
		}
		for i := range va {
			if !jsonValuesEqual(va[i], vb[i]) {
				return false
			}
		}
		return true
	default:
		return reflect.DeepEqual(a, b)
	}
}

func jsonNumbersEqual(a, b json.Number) bool {
	ra, ok1 := new(big.Rat).SetString(string(a))
	rb, ok2 := new(big.Rat).SetString(string(b))
	return ok1 && ok2 && ra.Cmp(rb) == 0
}

func evalPredicate(doc any, p FilterPredicate) (bool, error) {
	val, err := resolvePointer(doc, p.Pointer)
	exists := err == nil
	if p.Op == "exists" {
		want := true
		if len(p.Value) > 0 {
			_ = json.Unmarshal(p.Value, &want)
		}
		return exists == want, nil
	}
	if !exists {
		if p.Op == "neq" {
			return true, nil
		}
		return false, nil
	}
	wantVal, decErr := decodeJSONWithNumbers(p.Value)
	if decErr != nil {
		return false, decErr
	}
	switch p.Op {
	case "eq":
		return jsonValuesEqual(val, wantVal), nil
	case "neq":
		return !jsonValuesEqual(val, wantVal), nil
	case "prefix":
		s, ok1 := val.(string)
		pfx, ok2 := wantVal.(string)
		return ok1 && ok2 && strings.HasPrefix(s, pfx), nil
	case "in":
		arr, ok := wantVal.([]any)
		if !ok {
			return false, nil
		}
		for _, item := range arr {
			if jsonValuesEqual(val, item) {
				return true, nil
			}
		}
		return false, nil
	default:
		return false, fmt.Errorf("unsupported op %q", p.Op)
	}
}

// EvaluateFilter deterministically evaluates the trigger's filter predicates
// against a signed JSON payload. Returns true when no filter is configured.
func (t *Trigger) EvaluateFilter(payload []byte) (bool, error) {
	if t == nil || t.Filter == nil {
		return true, nil
	}
	doc, err := decodeJSONWithNumbers(payload)
	if err != nil {
		return false, err
	}
	for _, p := range t.Filter.All {
		ok, err := evalPredicate(doc, p)
		if err != nil {
			return false, err
		}
		if !ok {
			return false, nil
		}
	}
	if len(t.Filter.Any) > 0 {
		matchedAny := false
		for _, p := range t.Filter.Any {
			ok, err := evalPredicate(doc, p)
			if err != nil {
				return false, err
			}
			if ok {
				matchedAny = true
				break
			}
		}
		if !matchedAny {
			return false, nil
		}
	}
	return true, nil
}

func extractScalarID(payload []byte, ptr string, label string) (string, error) {
	doc, err := decodeJSONWithNumbers(payload)
	if err != nil {
		return "", err
	}
	val, err := resolvePointer(doc, ptr)
	if err != nil {
		return "", fmt.Errorf("muxlio: %s pointer %q not found in payload", label, ptr)
	}
	s, err := scalarToString(val)
	if err != nil {
		return "", fmt.Errorf("muxlio: %s pointer %q must resolve to a scalar string/number", label, ptr)
	}
	s = strings.TrimSpace(s)
	if s == "" || len(s) > 256 {
		return "", fmt.Errorf("muxlio: %s must be between 1 and 256 bytes", label)
	}
	return s, nil
}

// ExtractEventID resolves the signed event ID when DedupMode == "event-id".
func (t *Trigger) ExtractEventID(payload []byte) (string, error) {
	if t == nil || t.DedupMode != DedupModeEventID {
		return "", nil
	}
	return extractScalarID(payload, t.EventIDPointer, "eventId")
}

// ExtractCorrelationKey resolves the canonical correlation key when Correlation != nil.
func (t *Trigger) ExtractCorrelationKey(payload []byte) (string, error) {
	if t == nil || t.Correlation == nil {
		return "", nil
	}
	return extractScalarID(payload, t.Correlation.KeyPointer, "correlationKey")
}

// MapRoutedPayload maps the webhook payload for a signal or collection item,
// using Route.ItemMapping when present or falling back to InputMapping.
func (t *Trigger) MapRoutedPayload(payload []byte) (json.RawMessage, error) {
	if t != nil && t.Route != nil && len(t.Route.ItemMapping) > 0 {
		clone := *t
		clone.InputMapping = t.Route.ItemMapping
		return clone.MapInput(payload)
	}
	return t.MapInput(payload)
}

// RoutedWebhookRequest carries the start candidate and route-specific validation
// for atomic deduplication, backpressure admission, correlation, and delivery.
type RoutedWebhookRequest struct {
	ProbeReplay          bool
	Manual               bool
	TriggerID            string
	TriggerRevision      int64
	DedupMode            string
	EventID              string
	IdempotencyKey       string
	BodyDigest           string
	DeduplicationSeconds int
	RouteMode            string
	FirstEventPolicy     string
	OnMissingTarget      string
	OnClosedTarget       string
	TargetRunID          string
	SignalName           string
	CollectionName       string
	CorrelationNamespace string
	CorrelationKey       string
	MaxActiveKeys        int
	RetentionSeconds     int
	WorkflowID           string
	WorkflowDigest       string // Authored workflow digest
	EffectivePlanDigest  string // Workspace-bound effective plan digest
	WorkflowName         string
	PlanJSON             []byte
	WorkspaceID          string
	EnvironmentProfile   string
	StartInput           json.RawMessage
	StartError           error
	RoutedPayload        json.RawMessage
	ResolveSignal        func() (json.RawMessage, error)
	ResolveCollection    func(*state.Run) (state.CollectionSpec, state.CollectionAction, error)
	Authority            *state.ExecutionAuthority
	Backpressure         *state.AutomationBackpressure
	OriginLabel          string
}

// RoutedWebhookResult reports the durable outcome of RouteWebhook.
type RoutedWebhookResult struct {
	State                 string `json:"state"` // "delivered", "duplicate", "ignored"
	RouteMode             string `json:"routeMode"`
	CreatedRun            bool   `json:"createdRun,omitempty"`
	RoutedSignal          bool   `json:"routedSignal,omitempty"`
	RoutedAppend          bool   `json:"routedAppend,omitempty"`
	AcceptedItem          bool   `json:"acceptedItem,omitempty"`
	Duplicate             bool   `json:"duplicate"`
	RunID                 string `json:"runId,omitempty"`
	WorkflowDigest        string `json:"workflowDigest,omitempty"`
	EffectivePlanDigest   string `json:"effectivePlanDigest,omitempty"`
	Revision              int64  `json:"revision"`
	CorrelationNamespace  string `json:"correlationNamespace,omitempty"`
	CorrelationKey        string `json:"correlationKey,omitempty"`
	CorrelationGeneration int64  `json:"correlationGeneration,omitempty"`
	SignalName            string `json:"signalName,omitempty"`
	CollectionName        string `json:"collectionName,omitempty"`
	ItemID                string `json:"itemId,omitempty"`
}

// AdminStore extends trigger.Store with F13-F16 revisioned lifecycle, secret
// rotation, correlation inspection, and atomic routed webhook ingestion.
type AdminStore interface {
	Store
	UpdateTrigger(tr Trigger, expectedRevision int64, effectivePlanJSON []byte) (Trigger, error)
	SetTriggerEnabledCAS(id string, enabled bool, expectedRevision int64) (Trigger, error)
	RotateTriggerSecret(id, newSecret string, graceSeconds int, expectedRevision int64) (Trigger, error)
	ArchiveTrigger(id string, expectedRevision int64) (Trigger, error)
	RouteWebhook(req RoutedWebhookRequest) (RoutedWebhookResult, error)
	ListCorrelations(namespace string) ([]state.CorrelationRecord, error)
	GetCorrelation(namespace, key string) (state.CorrelationRecord, error)
}
