package mcp

// automations.go exposes inbound webhook triggers and outbound event
// subscriptions through MCP tools. It reuses the existing REST API contracts
// without interpreting domain-specific fields; all business logic lives in the
// coordinator. HMAC secrets supplied to create/update tools are forwarded
// directly to the coordinator and are never included in tool results.

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strings"
)

// ---------------------------------------------------------------------------
// Schema helpers
// ---------------------------------------------------------------------------

// triggerDefinitionFields returns the shared field map for create/update trigger
// schemas. It mirrors the trigger.Trigger JSON surface without the secret
// (which must be provisioned through the operator-side secret-file mechanism).
func triggerDefinitionFields() map[string]any {
	return map[string]any{
		"id":                   map[string]any{"type": "string", "minLength": 1},
		"workflowId":           map[string]any{"type": "string"},
		"workflowDigest":       map[string]any{"type": "string"},
		"workspaceId":          map[string]any{"type": "string"},
		"environmentProfile":   map[string]any{"type": "string"},
		"secret":               map[string]any{"type": "string", "minLength": 16, "description": "HMAC signing secret (at least 16 bytes). Forwarded only to the coordinator and never returned in results."},
		"enabled":              map[string]any{"type": "boolean"},
		"signatureScheme":      map[string]any{"type": "string"},
		"signatureHeader":      map[string]any{"type": "string"},
		"signaturePrefix":      map[string]any{"type": "string"},
		"signatureEncoding":    map[string]any{"type": "string", "enum": []string{"hex", "base64"}},
		"dedupMode":            map[string]any{"type": "string", "enum": []string{"legacy", "event-id"}},
		"eventIdPointer":       map[string]any{"type": "string"},
		"payloadLimitBytes":    map[string]any{"type": "integer", "minimum": 1},
		"deduplicationSeconds": map[string]any{"type": "integer", "minimum": 1},
		"inputMapping":         map[string]any{"description": "JSON template mapping webhook payload fields to workflow input."},
		"filter":               map[string]any{"type": "object", "description": "WebhookFilter: {all:[{pointer,op,value}], any:[{pointer,op,value}]}"},
		"route":                map[string]any{"type": "object", "description": "RouteSpec: {mode,targetRunId,collectionName,signalName,signalSchema,payloadMapping}"},
		"correlation":          map[string]any{"type": "object", "description": "CorrelationSpec: {namespace,pointer,ttlSeconds}"},
		"backpressure":         map[string]any{"type": "object", "description": "AutomationBackpressure: {maxOutstandingRuns,maxDeliveriesPerMinute,countStates}"},
		"authority":            map[string]any{"type": "object", "description": "ExecutionAuthority grant constraints."},
		"expectedRevision":     map[string]any{"type": "integer", "minimum": 1},
	}
}

func triggerCreateSchema() map[string]any {
	p := triggerDefinitionFields()
	delete(p, "expectedRevision")
	// The coordinator always requires the signing secret on create;
	// requiring it here keeps schema-trusting clients from always failing.
	s := objectSchema(p, "id", "secret")
	return s
}

func triggerUpdateSchema() map[string]any {
	p := triggerDefinitionFields()
	p["triggerId"] = map[string]any{"type": "string", "minLength": 1}
	delete(p, "id")
	return objectSchema(p, "triggerId", "expectedRevision")
}

func triggerRevisionSchema() map[string]any {
	return objectSchema(map[string]any{
		"triggerId":        map[string]any{"type": "string", "minLength": 1},
		"expectedRevision": map[string]any{"type": "integer", "minimum": 1},
	}, "triggerId", "expectedRevision")
}

// subscriptionDefinitionFields mirrors subscription.Subscription JSON surface
// without the secret.
func subscriptionDefinitionFields() map[string]any {
	return map[string]any{
		"id":                map[string]any{"type": "string", "minLength": 1},
		"target":            map[string]any{"type": "string", "description": "Outbound delivery target: https://, http://, or local:<hookname>."},
		"eventTypes":        map[string]any{"type": "array", "items": map[string]any{"type": "string"}, "minItems": 1, "description": "Event type filters. Use * for all, category.* for a category, or exact types like run.succeeded."},
		"payloadMode":       map[string]any{"type": "string", "enum": []string{"event", "notification"}},
		"enabled":           map[string]any{"type": "boolean"},
		"secret":            map[string]any{"type": "string", "minLength": 16, "description": "HMAC signing secret (at least 16 bytes). Forwarded only to the coordinator and never returned in results."},
		"maxRetries":        map[string]any{"type": "integer", "minimum": 0, "maximum": 50},
		"redactFields":      map[string]any{"type": "array", "items": map[string]any{"type": "string"}, "description": "Payload fields to redact from outbound deliveries."},
		"signatureScheme":   map[string]any{"type": "string"},
		"signatureHeader":   map[string]any{"type": "string"},
		"signaturePrefix":   map[string]any{"type": "string"},
		"signatureEncoding": map[string]any{"type": "string", "enum": []string{"hex", "base64"}},
		"expectedRevision":  map[string]any{"type": "integer", "minimum": 1},
		"cancelPending":     map[string]any{"type": "boolean", "description": "Cancel pending deliveries when updating or disabling."},
	}
}

func subscriptionCreateSchema() map[string]any {
	p := subscriptionDefinitionFields()
	delete(p, "expectedRevision")
	delete(p, "cancelPending")
	return objectSchema(p, "id", "target", "eventTypes", "secret")
}

func subscriptionUpdateSchema() map[string]any {
	p := subscriptionDefinitionFields()
	p["subscriptionId"] = map[string]any{"type": "string", "minLength": 1}
	delete(p, "id")
	return objectSchema(p, "subscriptionId", "expectedRevision")
}

func subscriptionRevisionSchema() map[string]any {
	return objectSchema(map[string]any{
		"subscriptionId":   map[string]any{"type": "string", "minLength": 1},
		"expectedRevision": map[string]any{"type": "integer", "minimum": 1},
		"cancelPending":    map[string]any{"type": "boolean"},
	}, "subscriptionId", "expectedRevision")
}

// ---------------------------------------------------------------------------
// Tool definitions (appended to tools in init)
// ---------------------------------------------------------------------------

func triggerTools() []toolDef {
	return []toolDef{
		{
			Name:        "list_triggers",
			Description: "List inbound webhook triggers (paginated with limit/offset, default limit 200). Returns trigger definitions without signing secrets, previous secrets, or authorization tokens. Requires automations:read.",
			InputSchema: objectSchema(map[string]any{"limit": map[string]any{"type": "integer", "minimum": 1, "maximum": 1000}, "offset": map[string]any{"type": "integer", "minimum": 0}}),
		},
		{
			Name:        "get_trigger",
			Description: "Inspect one inbound webhook trigger and its configuration. Never returns signing secrets, previous secrets, or tokens. Requires automations:read.",
			InputSchema: objectSchema(map[string]any{"triggerId": map[string]any{"type": "string", "minLength": 1}}, "triggerId"),
		},
		{
			Name: "create_trigger",
			Description: "Create an inbound webhook trigger. Supply all definition fields including the HMAC secret (at least 16 bytes); " +
				"the secret is forwarded only to the coordinator and never returned. Requires automations:admin and submission authority.",
			InputSchema: triggerCreateSchema(),
		},
		{
			Name: "update_trigger",
			Description: "Update a trigger definition with optimistic concurrency. Omitted fields retain their current values. " +
				"expectedRevision is required to prevent lost-update conflicts. Supply secret to rotate the signing secret; " +
				"secrets are never returned. " +
				"Cannot modify deployment-managed triggers. Requires automations:admin.",
			InputSchema: triggerUpdateSchema(),
		},
		{
			Name:        "enable_trigger",
			Description: "Enable a disabled trigger with optimistic concurrency. Requires expectedRevision. Requires automations:admin.",
			InputSchema: triggerRevisionSchema(),
		},
		{
			Name:        "disable_trigger",
			Description: "Disable a trigger to stop it accepting deliveries. Requires expectedRevision. Requires automations:admin.",
			InputSchema: triggerRevisionSchema(),
		},
		{
			Name:        "archive_trigger",
			Description: "Archive a trigger permanently. Archived triggers cannot be re-enabled or modified. Requires expectedRevision. Requires automations:admin.",
			InputSchema: triggerRevisionSchema(),
		},
		{
			Name: "test_trigger",
			Description: "Dry-run a trigger against a sample payload. Evaluates filter predicates, extracts event and correlation IDs, maps the input, and validates against the pinned workflow schema. " +
				"This operation is non-mutating; no run is created. payload is required.",
			InputSchema: objectSchema(map[string]any{
				"triggerId": map[string]any{"type": "string", "minLength": 1},
				"payload":   map[string]any{"description": "Sample JSON webhook payload to evaluate."},
			}, "triggerId", "payload"),
		},
		{
			Name:        "get_trigger_deliveries",
			Description: "Inspect bounded delivery history for a trigger: accepted, filtered, rejected, and duplicate entries. Requires automations:read.",
			InputSchema: objectSchema(map[string]any{"triggerId": map[string]any{"type": "string", "minLength": 1}}, "triggerId"),
		},
	}
}

func subscriptionTools() []toolDef {
	return []toolDef{
		{
			Name:        "list_subscriptions",
			Description: "List outbound event subscriptions (paginated with limit/offset, default limit 200). Returns subscription definitions without signing secrets or authorization tokens. Requires automations:read.",
			InputSchema: objectSchema(map[string]any{"limit": map[string]any{"type": "integer", "minimum": 1, "maximum": 1000}, "offset": map[string]any{"type": "integer", "minimum": 0}}),
		},
		{
			Name:        "get_subscription",
			Description: "Inspect one outbound event subscription and its configuration. Never returns secrets or tokens. Requires automations:read.",
			InputSchema: objectSchema(map[string]any{"subscriptionId": map[string]any{"type": "string", "minLength": 1}}, "subscriptionId"),
		},
		{
			Name: "create_subscription",
			Description: "Create an outbound event subscription. Supply all definition fields including the HMAC signing secret (at least 16 bytes); " +
				"the secret is forwarded only to the coordinator and never returned. target must be an https://, http://, or local:<hookname> URL. " +
				"Destination validation and delivery security controls are enforced by the coordinator. Requires automations:admin.",
			InputSchema: subscriptionCreateSchema(),
		},
		{
			Name: "update_subscription",
			Description: "Update a subscription definition with optimistic concurrency. Omitted fields retain their current values. " +
				"expectedRevision is required. Supply secret to rotate the signing secret; secrets are never returned. Requires automations:admin.",
			InputSchema: subscriptionUpdateSchema(),
		},
		{
			Name:        "enable_subscription",
			Description: "Enable a disabled subscription with optimistic concurrency. Requires expectedRevision. Requires automations:admin.",
			InputSchema: subscriptionRevisionSchema(),
		},
		{
			Name:        "disable_subscription",
			Description: "Disable a subscription to stop outbound deliveries. cancelPending cancels in-flight deliveries. Requires expectedRevision. Requires automations:admin.",
			InputSchema: subscriptionRevisionSchema(),
		},
		{
			Name:        "archive_subscription",
			Description: "Archive a subscription permanently. Archived subscriptions cannot be re-enabled. cancelPending cancels in-flight deliveries. Requires expectedRevision. Requires automations:admin.",
			InputSchema: subscriptionRevisionSchema(),
		},
		{
			Name: "test_subscription",
			Description: "Dry-run an outbound subscription against a sample event payload. Validates the envelope, redaction, and signing configuration. " +
				"This operation is non-mutating; no actual HTTP delivery is performed.",
			InputSchema: objectSchema(map[string]any{
				"subscriptionId": map[string]any{"type": "string", "minLength": 1},
				"eventType":      map[string]any{"type": "string", "description": "Optional event type to test matching against. Defaults to run.succeeded."},
				"payload":        map[string]any{"type": "object", "description": "Optional sample payload for envelope preview and redaction check."},
			}, "subscriptionId"),
		},
		{
			Name:        "get_subscription_deliveries",
			Description: "Inspect bounded outbound delivery history for a subscription: state, attempt count, and last error. Never returns envelope contents or signing material. Requires automations:read.",
			InputSchema: objectSchema(map[string]any{"subscriptionId": map[string]any{"type": "string", "minLength": 1}}, "subscriptionId"),
		},
		{
			Name:        "list_dead_letters",
			Description: "List deliveries that exhausted all retries and are dead-lettered for operator inspection. Requires automations:read.",
			InputSchema: objectSchema(map[string]any{}),
		},
	}
}

// ---------------------------------------------------------------------------
// Dispatch
// ---------------------------------------------------------------------------

func (s *server) dispatchTriggerTool(name string, args json.RawMessage) toolCallResult {
	switch name {
	case "list_triggers":
		return s.collectionPageRequest("/v1/triggers", "triggers", args)

	case "get_trigger":
		var p struct {
			TriggerID string `json:"triggerId"`
		}
		if json.Unmarshal(args, &p) != nil || p.TriggerID == "" {
			return errResult("triggerId is required")
		}
		resp, err := s.api.get("/v1/triggers/"+url.PathEscape(p.TriggerID), nil)
		if err != nil {
			return errResult("coordinator request failed: " + err.Error())
		}
		return apiResultOrError(resp)

	case "create_trigger":
		// The definition (including any secret) is forwarded verbatim to the
		// coordinator, which validates and stores it; secrets are never
		// present in REST responses or MCP results.
		body, err := parseAutomationObject(args)
		if err != nil {
			return errResult("trigger definition must be a JSON object")
		}
		if containsDisallowedCredential(args) {
			return errResult("unsupported credential fields in trigger definition; only secret is accepted and it is never returned")
		}
		resp, err := s.api.post("/v1/triggers", body)
		if err != nil {
			return errResult("coordinator request failed: " + err.Error())
		}
		return apiResultOrError(resp)

	case "update_trigger":
		var p struct {
			TriggerID        string `json:"triggerId"`
			ExpectedRevision int64  `json:"expectedRevision"`
		}
		if json.Unmarshal(args, &p) != nil || p.TriggerID == "" || p.ExpectedRevision < 1 {
			return errResult("triggerId and expectedRevision are required")
		}
		if containsDisallowedCredential(args) {
			return errResult("unsupported credential fields in trigger update; only secret is accepted and it is never returned")
		}
		return s.scheduleRequest(http.MethodPatch, "/v1/triggers/"+url.PathEscape(p.TriggerID), stripJSONFields(args, "triggerId"))

	case "enable_trigger", "disable_trigger":
		var p struct {
			TriggerID        string `json:"triggerId"`
			ExpectedRevision int64  `json:"expectedRevision"`
		}
		if json.Unmarshal(args, &p) != nil || p.TriggerID == "" || p.ExpectedRevision < 1 {
			return errResult("triggerId and expectedRevision are required")
		}
		action := "enable"
		if name == "disable_trigger" {
			action = "disable"
		}
		body := stripJSONFields(args, "triggerId")
		return s.scheduleRequest(http.MethodPost, "/v1/triggers/"+url.PathEscape(p.TriggerID)+"/"+action, body)

	case "archive_trigger":
		var p struct {
			TriggerID        string `json:"triggerId"`
			ExpectedRevision int64  `json:"expectedRevision"`
		}
		if json.Unmarshal(args, &p) != nil || p.TriggerID == "" || p.ExpectedRevision < 1 {
			return errResult("triggerId and expectedRevision are required")
		}
		return s.scheduleRequest(http.MethodPost, "/v1/triggers/"+url.PathEscape(p.TriggerID)+"/archive", stripJSONFields(args, "triggerId"))

	case "test_trigger":
		var p struct {
			TriggerID string          `json:"triggerId"`
			Payload   json.RawMessage `json:"payload"`
		}
		if json.Unmarshal(args, &p) != nil || p.TriggerID == "" {
			return errResult("triggerId is required")
		}
		if len(p.Payload) == 0 || string(p.Payload) == "null" {
			return errResult("payload is required for trigger dry-run")
		}
		body, _ := json.Marshal(map[string]json.RawMessage{"payload": p.Payload})
		return s.scheduleRequest(http.MethodPost, "/v1/triggers/"+url.PathEscape(p.TriggerID)+"/test", body)

	case "get_trigger_deliveries":
		var p struct {
			TriggerID string `json:"triggerId"`
		}
		if json.Unmarshal(args, &p) != nil || p.TriggerID == "" {
			return errResult("triggerId is required")
		}
		resp, err := s.api.get("/v1/triggers/"+url.PathEscape(p.TriggerID)+"/deliveries", nil)
		if err != nil {
			return errResult("coordinator request failed: " + err.Error())
		}
		return apiResultOrError(resp)
	}
	return errResult("unsupported trigger operation: " + name)
}

func (s *server) dispatchSubscriptionTool(name string, args json.RawMessage) toolCallResult {
	switch name {
	case "list_subscriptions":
		return s.collectionPageRequest("/v1/subscriptions", "subscriptions", args)

	case "get_subscription":
		var p struct {
			SubscriptionID string `json:"subscriptionId"`
		}
		if json.Unmarshal(args, &p) != nil || p.SubscriptionID == "" {
			return errResult("subscriptionId is required")
		}
		resp, err := s.api.get("/v1/subscriptions/"+url.PathEscape(p.SubscriptionID), nil)
		if err != nil {
			return errResult("coordinator request failed: " + err.Error())
		}
		return apiResultOrError(resp)

	case "create_subscription":
		body, err := parseAutomationObject(args)
		if err != nil {
			return errResult("subscription definition must be a JSON object")
		}
		if containsDisallowedCredential(args) {
			return errResult("unsupported credential fields in subscription definition; only secret is accepted and it is never returned")
		}
		resp, err := s.api.post("/v1/subscriptions", body)
		if err != nil {
			return errResult("coordinator request failed: " + err.Error())
		}
		return apiResultOrError(resp)

	case "update_subscription":
		var p struct {
			SubscriptionID   string `json:"subscriptionId"`
			ExpectedRevision int64  `json:"expectedRevision"`
		}
		if json.Unmarshal(args, &p) != nil || p.SubscriptionID == "" || p.ExpectedRevision < 1 {
			return errResult("subscriptionId and expectedRevision are required")
		}
		if containsDisallowedCredential(args) {
			return errResult("unsupported credential fields in subscription update; only secret is accepted and it is never returned")
		}
		return s.scheduleRequest(http.MethodPatch, "/v1/subscriptions/"+url.PathEscape(p.SubscriptionID), stripJSONFields(args, "subscriptionId"))

	case "enable_subscription", "disable_subscription":
		var p struct {
			SubscriptionID   string `json:"subscriptionId"`
			ExpectedRevision int64  `json:"expectedRevision"`
			CancelPending    bool   `json:"cancelPending"`
		}
		if json.Unmarshal(args, &p) != nil || p.SubscriptionID == "" || p.ExpectedRevision < 1 {
			return errResult("subscriptionId and expectedRevision are required")
		}
		action := "enable"
		if name == "disable_subscription" {
			action = "disable"
		}
		return s.scheduleRequest(http.MethodPost, "/v1/subscriptions/"+url.PathEscape(p.SubscriptionID)+"/"+action, stripJSONFields(args, "subscriptionId"))

	case "archive_subscription":
		var p struct {
			SubscriptionID   string `json:"subscriptionId"`
			ExpectedRevision int64  `json:"expectedRevision"`
			CancelPending    bool   `json:"cancelPending"`
		}
		if json.Unmarshal(args, &p) != nil || p.SubscriptionID == "" || p.ExpectedRevision < 1 {
			return errResult("subscriptionId and expectedRevision are required")
		}
		return s.scheduleRequest(http.MethodPost, "/v1/subscriptions/"+url.PathEscape(p.SubscriptionID)+"/archive", stripJSONFields(args, "subscriptionId"))

	case "test_subscription":
		var p struct {
			SubscriptionID string          `json:"subscriptionId"`
			EventType      string          `json:"eventType"`
			Payload        json.RawMessage `json:"payload"`
		}
		if json.Unmarshal(args, &p) != nil || p.SubscriptionID == "" {
			return errResult("subscriptionId is required")
		}
		body := map[string]json.RawMessage{}
		if p.EventType != "" {
			body["eventType"], _ = json.Marshal(p.EventType)
		}
		if len(p.Payload) > 0 && string(p.Payload) != "null" {
			body["payload"] = p.Payload
		}
		return s.scheduleRequest(http.MethodPost, "/v1/subscriptions/"+url.PathEscape(p.SubscriptionID)+"/test", mustMarshal(body))

	case "get_subscription_deliveries":
		var p struct {
			SubscriptionID string `json:"subscriptionId"`
		}
		if json.Unmarshal(args, &p) != nil || p.SubscriptionID == "" {
			return errResult("subscriptionId is required")
		}
		resp, err := s.api.get("/v1/subscriptions/"+url.PathEscape(p.SubscriptionID)+"/deliveries", nil)
		if err != nil {
			return errResult("coordinator request failed: " + err.Error())
		}
		return stripDeliveryPayloadsResult(resp)

	case "list_dead_letters":
		resp, err := s.api.get("/v1/subscriptions/deadletters", nil)
		if err != nil {
			return errResult("coordinator request failed: " + err.Error())
		}
		return stripDeliveryPayloadsResult(resp)
	}
	return errResult("unsupported subscription operation: " + name)
}

// ---------------------------------------------------------------------------
// Helpers
// ---------------------------------------------------------------------------

// parseAutomationObject decodes raw JSON as a non-nil JSON object so
// apiClient.post can marshal it without double-encoding or silently turning
// invalid JSON into an empty object.
func parseAutomationObject(raw json.RawMessage) (map[string]json.RawMessage, error) {
	var m map[string]json.RawMessage
	if err := json.Unmarshal(raw, &m); err != nil {
		return nil, err
	}
	if m == nil {
		return nil, errors.New("expected a JSON object")
	}
	return m, nil
}

// containsDisallowedCredential rejects credential fields other than the
// signing "secret" itself, which create/update tools forward to the
// coordinator (and which is never returned in results).
func containsDisallowedCredential(raw json.RawMessage) bool {
	var fields map[string]json.RawMessage
	if json.Unmarshal(raw, &fields) != nil {
		return false
	}
	for key := range fields {
		switch strings.ToLower(key) {
		case "previoussecret", "authorization", "token", "password":
			return true
		}
	}
	return false
}

// collectionPageRequest fetches one page of a REST collection server-side
// (limit/offset forwarded) so list tools never pull unbounded payloads.
func (s *server) collectionPageRequest(path, key string, args json.RawMessage) toolCallResult {
	var page struct {
		Limit  int `json:"limit"`
		Offset int `json:"offset"`
	}
	if len(args) > 0 && json.Unmarshal(args, &page) != nil {
		return errResult("invalid pagination arguments")
	}
	if page.Limit == 0 {
		page.Limit = 200
	}
	if page.Limit < 1 || page.Limit > 1000 || page.Offset < 0 {
		return errResult("limit must be 1..1000 and offset must be non-negative")
	}
	resp, err := s.api.get(fmt.Sprintf("%s?limit=%d&offset=%d", path, page.Limit, page.Offset), nil)
	if err != nil {
		return errResult("coordinator request failed: " + err.Error())
	}
	return pagedCollectionResult(resp, key, args)
}

// pagedCollectionResult shapes one page of a REST collection envelope. When
// the envelope carries total/hasMore the records are already the requested
// page; against older coordinators without pagination metadata the full
// collection is sliced locally as a fallback, in which case total reflects
// only the fetched body and may understate the true collection size.
func pagedCollectionResult(resp *apiResponse, key string, args json.RawMessage) toolCallResult {
	if resp.isError() {
		return apiResultOrError(resp)
	}
	var page struct {
		Limit  int `json:"limit"`
		Offset int `json:"offset"`
	}
	_ = json.Unmarshal(args, &page)
	if page.Limit <= 0 {
		page.Limit = 200
	}
	if page.Limit > 1000 {
		page.Limit = 1000
	}
	if page.Offset < 0 {
		page.Offset = 0
	}
	var coll map[string]json.RawMessage
	if json.Unmarshal(resp.body, &coll) != nil {
		return errResult("coordinator returned invalid collection JSON")
	}
	var records []json.RawMessage
	_ = json.Unmarshal(coll[key], &records)
	if records == nil {
		records = []json.RawMessage{}
	}
	var meta struct {
		Total   *int `json:"total"`
		HasMore bool `json:"hasMore"`
	}
	_ = json.Unmarshal(resp.body, &meta)
	total, hasMore := len(records), false
	if meta.Total != nil {
		total, hasMore = *meta.Total, meta.HasMore
	} else {
		start := page.Offset
		if start > len(records) {
			start = len(records)
		}
		end := start + page.Limit
		if end > len(records) {
			end = len(records)
		}
		records = records[start:end]
		hasMore = end < total
	}
	b, _ := json.Marshal(map[string]any{key: records, "total": total, "hasMore": hasMore})
	return toolCallResult{Content: []contentBlock{{Type: "text", Text: string(b)}}}
}

// stripDeliveryPayloadsResult enforces the "never returns envelope contents"
// contract on delivery history even though stored copies are redacted.
func stripDeliveryPayloadsResult(resp *apiResponse) toolCallResult {
	if resp.isError() {
		return apiResultOrError(resp)
	}
	var v any
	if json.Unmarshal(resp.body, &v) != nil {
		return apiResultOrError(resp)
	}
	stripPayloadKeys(v)
	b, _ := json.Marshal(v)
	return toolCallResult{Content: []contentBlock{{Type: "text", Text: string(b)}}}
}

func stripPayloadKeys(v any) {
	switch t := v.(type) {
	case map[string]any:
		for k, val := range t {
			if k == "payload" {
				t[k] = map[string]any{"redacted": true}
				continue
			}
			stripPayloadKeys(val)
		}
	case []any:
		for _, e := range t {
			stripPayloadKeys(e)
		}
	}
}

func mustMarshal(v any) json.RawMessage {
	b, _ := json.Marshal(v)
	return b
}
