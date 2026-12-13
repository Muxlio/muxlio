package api

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/muxlio/muxlio-core/internal/diagnostic"
	"github.com/muxlio/muxlio-core/internal/identity"
	"github.com/muxlio/muxlio-core/internal/plan"
	"github.com/muxlio/muxlio-core/internal/state"
	"github.com/muxlio/muxlio-core/internal/trigger"
)

// persistedRunStarter attaches execution to a run already committed by a trigger.
// Creation and idempotency must share a transaction, before execution starts.
type persistedRunStarter interface{ StartPersistedRun(string) error }

type triggerEffectivePlanStore interface {
	CreateTriggerWithEffectivePlan(trigger.Trigger, []byte) error
	GetTriggerEffectivePlan(string) ([]byte, error)
}

type webhookPayloadError struct{ error }

type webhookLaunchError struct{ error }

func (e webhookLaunchError) Unwrap() error { return e.error }

type triggerWriteRequest struct {
	trigger.Trigger
	Secret           string `json:"secret,omitempty"`
	Enabled          *bool  `json:"enabled,omitempty"`
	ExpectedRevision int64  `json:"expectedRevision,omitempty"`
}

func validateTriggerConfigAndLaunch(
	w http.ResponseWriter,
	store state.Store,
	runner Runner,
	caller Caller,
	tr *trigger.Trigger,
) ([]byte, bool) {
	return validateTriggerConfigAndLaunchOpts(w, store, runner, caller, tr, false)
}

func validateTriggerConfigAndLaunchOpts(
	w http.ResponseWriter,
	store state.Store,
	runner Runner,
	caller Caller,
	tr *trigger.Trigger,
	allowPinned bool,
) ([]byte, bool) {
	mode := tr.EffectiveMode()
	needsWorkflow := mode == trigger.RouteModeStart || mode == trigger.RouteModeStartOrSignal || mode == trigger.RouteModeStartOrAppend || tr.WorkflowID != "" || tr.WorkflowDigest != ""

	var effPlanJSON []byte
	if needsWorkflow {
		resolved, ok := resolveAutomationLaunchContextOpts(
			w, store, runner, caller,
			tr.WorkflowID, tr.WorkflowDigest, tr.WorkspaceID, tr.EnvironmentProfile,
			nil, tr.Authority, allowPinned,
		)
		if !ok {
			return nil, false
		}
		tr.WorkflowID = resolved.WorkflowID
		tr.WorkflowDigest = resolved.AuthoredDigest
		tr.EffectivePlanDigest = resolved.EffectiveDigest
		tr.WorkspaceID = resolved.CanonicalWorkspace
		tr.EnvironmentProfile = resolved.EnvironmentProfile
		tr.Authority = resolved.Authority
		effPlanJSON = resolved.EffectivePlanJSON

		if mode == trigger.RouteModeStartOrAppend && tr.Route != nil {
			if _, ok := resolved.EffectivePlan.CollectionNode(tr.Route.CollectionName); !ok {
				writeError(w, http.StatusBadRequest, CodeBadRequest, fmt.Sprintf("workflow has no appendable collection %q", tr.Route.CollectionName))
				return nil, false
			}
		}
	}
	if tr.Route != nil && tr.Route.TargetRunID != "" {
		targetRun, err := store.GetRun(tr.Route.TargetRunID)
		if err != nil {
			writeError(w, http.StatusBadRequest, CodeBadRequest, fmt.Sprintf("targetRunId %q not found", tr.Route.TargetRunID))
			return nil, false
		}
		if caller.ScopedGrant && !caller.IsAdmin {
			ceiling := tr.Authority
			if !needsWorkflow {
				ceiling = caller.SubmissionAuthority
			}
			if ceiling == nil || !ceiling.PermitsWorkflowDigest(targetRun.PlanDigest) ||
				!ceiling.PermitsWorkspace(targetRun.WorkspaceID) ||
				!ceiling.PermitsEnvironmentProfile(targetRun.EnvironmentProfile) {
				writeError(w, http.StatusForbidden, CodeSubmissionUnauthorized, "fixed webhook target is outside the caller's authority")
				return nil, false
			}
			if !needsWorkflow {
				pinned := ceiling.Normalized()
				pinned.GrantID = caller.GrantID
				if pinned.GrantID == "" {
					pinned.GrantID = caller.ID
				}
				tr.Authority = &pinned
			}
		}
		if mode == trigger.RouteModeAppend && len(targetRun.PlanJSON) > 0 {
			var tp plan.Plan
			if json.Unmarshal(targetRun.PlanJSON, &tp) == nil {
				if _, ok := tp.CollectionNode(tr.Route.CollectionName); !ok {
					writeError(w, http.StatusBadRequest, CodeBadRequest, fmt.Sprintf("target run %q has no appendable collection %q", tr.Route.TargetRunID, tr.Route.CollectionName))
					return nil, false
				}
			}
		}
	}

	if tr.Correlation != nil && tr.Correlation.Namespace != "" && tr.Correlation.Namespace != "trigger:"+tr.ID {
		allowedShared := !caller.ScopedGrant || caller.IsAdmin || (tr.ManagedBy != "" && tr.Correlation.Namespace == "deployment:"+tr.ManagedBy)
		if !allowedShared {
			writeError(w, http.StatusForbidden, CodeSubmissionUnauthorized, "explicit shared correlation namespace requires administrator authorization")
			return nil, false
		}
	}
	if caller.ScopedGrant && !caller.IsAdmin && !needsWorkflow && (tr.Route == nil || tr.Route.TargetRunID == "") {
		writeError(w, http.StatusForbidden, CodeSubmissionUnauthorized, "scoped webhook routing requires an authorized workflow or fixed run")
		return nil, false
	}

	if err := tr.Normalize(); err != nil {
		writeError(w, http.StatusBadRequest, CodeBadRequest, err.Error())
		return nil, false
	}
	return effPlanJSON, true
}

func writeTriggerMutationError(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, state.ErrAutomationRevisionConflict):
		writeError(w, http.StatusConflict, CodeAutomationRevisionConflict, err.Error())
	case errors.Is(err, state.ErrAutomationArchived):
		writeError(w, http.StatusConflict, CodeAutomationArchived, err.Error())
	case strings.Contains(err.Error(), "not found"):
		writeError(w, http.StatusNotFound, CodeNotFound, err.Error())
	default:
		writeError(w, http.StatusBadRequest, CodeBadRequest, err.Error())
	}
}

func mapWebhookSignalPayload(tr *trigger.Trigger, body []byte) (json.RawMessage, error) {
	payload, err := tr.MapRoutedPayload(body)
	if err != nil {
		return nil, err
	}
	if tr.Route != nil && len(tr.Route.SignalSchema) > 0 {
		var value any
		dec := json.NewDecoder(bytes.NewReader(payload))
		dec.UseNumber()
		if err := dec.Decode(&value); err != nil {
			return nil, err
		}
		if err := plan.ValidateInputResponse(tr.Route.SignalSchema, value); err != nil {
			return nil, err
		}
	}
	return payload, nil
}

func registerTriggers(mux *http.ServeMux, store state.Store, runner Runner) {
	management := func(w http.ResponseWriter, r *http.Request) {
		s, ok := store.(trigger.Store)
		if !ok {
			writeError(w, 503, CodeStoreError, "durable trigger storage unavailable")
			return
		}
		adminStore, hasAdmin := store.(trigger.AdminStore)
		effStore, _ := store.(triggerEffectivePlanStore)

		if r.URL.Path == "/v1/triggers" {
			switch r.Method {
			case http.MethodGet:
				items, err := s.ListTriggers()
				if err != nil {
					writeError(w, 500, CodeStoreError, err.Error())
					return
				}
				if items == nil {
					items = []trigger.Trigger{}
				}
				page, total, hasMore := paginateQuery(items, r)
				writeJSON(w, 200, map[string]any{"triggers": page, "total": total, "hasMore": hasMore})
			case http.MethodPost:
				var req triggerWriteRequest
				dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<20))
				dec.DisallowUnknownFields()
				if err := dec.Decode(&req); err != nil {
					writeError(w, 400, CodeInvalidJSON, err.Error())
					return
				}
				var extra any
				if err := dec.Decode(&extra); err != io.EOF {
					writeError(w, 400, CodeInvalidJSON, "expected exactly one JSON value")
					return
				}
				tr := req.Trigger
				tr.ManagedBy = ""
				// Archived state is server-managed via the archive endpoint;
				// a create cannot be born archived.
				tr.Archived = false
				tr.ArchivedAt = nil
				tr.Secret = req.Secret
				tr.Enabled = req.Enabled == nil || *req.Enabled
				effPlanJSON, ok := validateTriggerConfigAndLaunch(w, store, runner, CallerFromRequest(r), &tr)
				if !ok {
					return
				}
				var createErr error
				if effStore != nil {
					createErr = effStore.CreateTriggerWithEffectivePlan(tr, effPlanJSON)
				} else {
					createErr = s.CreateTrigger(tr)
				}
				if createErr != nil {
					writeError(w, 400, CodeBadRequest, createErr.Error())
					return
				}
				tr.Revision = 1
				writeJSON(w, 201, tr)
			default:
				w.Header().Set("Allow", "GET, POST")
				writeError(w, 405, CodeMethodNotAllowed, "use GET or POST")
			}
			return
		}

		parts := strings.Split(strings.TrimPrefix(r.URL.Path, "/v1/triggers/"), "/")
		if len(parts) == 0 || parts[0] == "" || len(parts) > 2 {
			writeError(w, 404, CodeNotFound, "unknown trigger endpoint")
			return
		}
		id := parts[0]

		if len(parts) == 1 {
			switch r.Method {
			case http.MethodGet:
				tr, err := s.GetTrigger(id)
				if err != nil {
					writeError(w, 404, CodeNotFound, "trigger not found")
					return
				}
				writeJSON(w, 200, tr)
			case http.MethodPut, http.MethodPatch:
				if !hasAdmin {
					writeError(w, 503, CodeStoreError, "trigger administration unavailable")
					return
				}
				cur, err := s.GetTrigger(id)
				if err != nil {
					writeError(w, 404, CodeNotFound, "trigger not found")
					return
				}
				if cur.Archived {
					writeError(w, http.StatusConflict, CodeAutomationArchived, "archived trigger cannot be modified")
					return
				}
				rawBody, err := io.ReadAll(http.MaxBytesReader(w, r.Body, 1<<20))
				if err != nil {
					writeError(w, 400, CodeInvalidJSON, err.Error())
					return
				}
				base := triggerWriteRequest{Trigger: cur}
				if r.Method == http.MethodPut {
					base = triggerWriteRequest{
						Trigger: trigger.Trigger{
							ID:      cur.ID,
							Enabled: cur.Enabled,
						},
					}
				}
				dec := json.NewDecoder(bytes.NewReader(rawBody))
				dec.DisallowUnknownFields()
				if err := dec.Decode(&base); err != nil || dec.Decode(new(any)) != io.EOF {
					writeError(w, 400, CodeInvalidJSON, "invalid trigger update JSON")
					return
				}
				if base.ID != "" && base.ID != id {
					writeError(w, 400, CodeBadRequest, "trigger id cannot be changed")
					return
				}
				tr := base.Trigger
				tr.ID = id
				tr.ManagedBy = cur.ManagedBy
				// Archived state is server-managed via the archive endpoint;
				// a PATCH cannot forge or clear it.
				tr.Archived = cur.Archived
				tr.ArchivedAt = cur.ArchivedAt
				var patchKeys map[string]json.RawMessage
				_ = json.Unmarshal(rawBody, &patchKeys)
				_, hasDigest := patchKeys["workflowDigest"]
				_, hasWorkflowID := patchKeys["workflowId"]
				allowPinned := tr.WorkflowID != "" && tr.WorkflowID == cur.WorkflowID && tr.WorkflowDigest == cur.WorkflowDigest
				if hasDigest && !hasWorkflowID && tr.WorkflowDigest != cur.WorkflowDigest {
					tr.WorkflowID = ""
				}
				if hasWorkflowID && !hasDigest && strings.TrimSpace(tr.WorkflowID) != strings.TrimSpace(cur.WorkflowID) {
					tr.WorkflowDigest = ""
				}
				if base.Secret != "" {
					tr.Secret = base.Secret
				} else {
					tr.Secret = cur.Secret
				}
				if base.Enabled != nil {
					tr.Enabled = *base.Enabled
				} else if r.Method == http.MethodPatch {
					tr.Enabled = cur.Enabled
				}
				effPlanJSON, ok := validateTriggerConfigAndLaunchOpts(w, store, runner, CallerFromRequest(r), &tr, allowPinned)
				if !ok {
					return
				}
				updated, err := adminStore.UpdateTrigger(tr, base.ExpectedRevision, effPlanJSON)
				if err != nil {
					writeTriggerMutationError(w, err)
					return
				}
				writeJSON(w, 200, updated)
			default:
				w.Header().Set("Allow", "GET, PUT, PATCH")
				writeError(w, 405, CodeMethodNotAllowed, "use GET, PUT, or PATCH")
			}
			return
		}

		action := parts[1]
		switch action {
		case "deliveries":
			if r.Method != http.MethodGet {
				w.Header().Set("Allow", "GET")
				writeError(w, 405, CodeMethodNotAllowed, "use GET")
				return
			}
			tr, err := s.GetTrigger(id)
			if err != nil {
				writeError(w, 404, CodeNotFound, "trigger not found")
				return
			}
			items, err := s.ListDeliveries(tr.ID)
			if err != nil {
				writeError(w, 500, CodeStoreError, err.Error())
				return
			}
			writeJSON(w, 200, map[string]any{"deliveries": items})

		case "enable", "disable":
			if r.Method != http.MethodPost {
				w.Header().Set("Allow", "POST")
				writeError(w, 405, CodeMethodNotAllowed, "use POST")
				return
			}
			if !hasAdmin {
				writeError(w, 503, CodeStoreError, "trigger administration unavailable")
				return
			}
			var req struct {
				ExpectedRevision int64 `json:"expectedRevision,omitempty"`
			}
			if r.ContentLength > 0 {
				if decodeOperationalRequest(w, r, &req) != nil {
					writeError(w, 400, CodeInvalidJSON, "invalid request JSON")
					return
				}
			}
			updated, err := adminStore.SetTriggerEnabledCAS(id, action == "enable", req.ExpectedRevision)
			if err != nil {
				writeTriggerMutationError(w, err)
				return
			}
			writeJSON(w, 200, updated)

		case "archive":
			if r.Method != http.MethodPost {
				w.Header().Set("Allow", "POST")
				writeError(w, 405, CodeMethodNotAllowed, "use POST")
				return
			}
			if !hasAdmin {
				writeError(w, 503, CodeStoreError, "trigger administration unavailable")
				return
			}
			var req struct {
				ExpectedRevision int64 `json:"expectedRevision,omitempty"`
			}
			if r.ContentLength > 0 {
				if decodeOperationalRequest(w, r, &req) != nil {
					writeError(w, 400, CodeInvalidJSON, "invalid request JSON")
					return
				}
			}
			updated, err := adminStore.ArchiveTrigger(id, req.ExpectedRevision)
			if err != nil {
				writeTriggerMutationError(w, err)
				return
			}
			writeJSON(w, 200, updated)

		case "rotate-secret":
			if r.Method != http.MethodPost {
				w.Header().Set("Allow", "POST")
				writeError(w, 405, CodeMethodNotAllowed, "use POST")
				return
			}
			if !hasAdmin {
				writeError(w, 503, CodeStoreError, "trigger administration unavailable")
				return
			}
			var req struct {
				Secret           string `json:"secret"`
				GraceSeconds     int    `json:"graceSeconds,omitempty"`
				ExpectedRevision int64  `json:"expectedRevision,omitempty"`
			}
			if decodeOperationalRequest(w, r, &req) != nil {
				writeError(w, 400, CodeInvalidJSON, "invalid rotate-secret request JSON")
				return
			}
			updated, err := adminStore.RotateTriggerSecret(id, req.Secret, req.GraceSeconds, req.ExpectedRevision)
			if err != nil {
				writeTriggerMutationError(w, err)
				return
			}
			writeJSON(w, 200, updated)

		case "test":
			if r.Method != http.MethodPost {
				w.Header().Set("Allow", "POST")
				writeError(w, 405, CodeMethodNotAllowed, "use POST")
				return
			}
			tr, err := s.GetTrigger(id)
			if err != nil {
				writeError(w, 404, CodeNotFound, "trigger not found")
				return
			}
			var req struct {
				Payload json.RawMessage `json:"payload"`
			}
			if decodeOperationalRequest(w, r, &req) != nil || len(req.Payload) == 0 {
				writeError(w, 400, CodeInvalidJSON, "payload JSON is required for trigger dry-run")
				return
			}
			matched, fErr := tr.EvaluateFilter(req.Payload)
			if fErr != nil {
				writeJSON(w, 200, map[string]any{"valid": false, "revision": tr.Revision, "error": fErr.Error()})
				return
			}
			if !matched {
				writeJSON(w, 200, map[string]any{"valid": true, "filtered": true, "matched": false, "revision": tr.Revision})
				return
			}
			eventID, evErr := tr.ExtractEventID(req.Payload)
			if evErr != nil {
				writeJSON(w, 200, map[string]any{"valid": false, "revision": tr.Revision, "error": evErr.Error()})
				return
			}
			corrKey, cErr := tr.ExtractCorrelationKey(req.Payload)
			if cErr != nil {
				writeJSON(w, 200, map[string]any{"valid": false, "revision": tr.Revision, "error": cErr.Error()})
				return
			}
			mode := tr.EffectiveMode()
			out := map[string]any{"valid": true, "matched": true, "filtered": false, "revision": tr.Revision, "routeMode": mode, "eventId": eventID, "correlationKey": corrKey}
			fail := func(err error) {
				writeJSON(w, http.StatusOK, map[string]any{"valid": false, "revision": tr.Revision, "error": err.Error()})
			}
			if mode == trigger.RouteModeStart || mode == trigger.RouteModeStartOrSignal || mode == trigger.RouteModeStartOrAppend {
				input, err := tr.MapInput(req.Payload)
				if err != nil {
					fail(err)
					return
				}
				var workflow []byte
				if effStore != nil {
					workflow, _ = effStore.GetTriggerEffectivePlan(tr.ID)
				}
				if len(workflow) == 0 {
					workflow, err = store.GetWorkflowVersion(tr.WorkflowDigest)
					if err != nil {
						fail(err)
						return
					}
				}
				var p plan.Plan
				if err := json.Unmarshal(workflow, &p); err != nil {
					fail(err)
					return
				}
				if err := plan.ValidateInput(&p, input); err != nil {
					fail(err)
					return
				}
				out["mappedInput"] = input
			}
			if mode != trigger.RouteModeStart {
				var payload json.RawMessage
				var err error
				if mode == trigger.RouteModeSignal || mode == trigger.RouteModeStartOrSignal {
					payload, err = mapWebhookSignalPayload(&tr, req.Payload)
				} else {
					payload, err = tr.MapRoutedPayload(req.Payload)
				}
				if err != nil {
					fail(err)
					return
				}
				out["routedPayload"] = payload
			}
			writeJSON(w, http.StatusOK, out)

		case "run-now":
			if r.Method != http.MethodPost {
				w.Header().Set("Allow", "POST")
				writeError(w, 405, CodeMethodNotAllowed, "use POST")
				return
			}
			if !hasAdmin {
				writeError(w, 503, CodeStoreError, "trigger administration unavailable")
				return
			}
			tr, err := s.GetTrigger(id)
			if err != nil {
				writeError(w, 404, CodeNotFound, "trigger not found")
				return
			}
			if tr.Archived {
				writeError(w, http.StatusConflict, CodeAutomationArchived, "trigger is archived")
				return
			}
			if tr.WorkflowDigest == "" {
				writeError(w, 400, CodeBadRequest, "trigger has no startable workflowDigest")
				return
			}
			var req struct {
				Input json.RawMessage `json:"input,omitempty"`
			}
			if r.ContentLength > 0 {
				if decodeOperationalRequest(w, r, &req) != nil {
					writeError(w, 400, CodeInvalidJSON, "invalid run-now request JSON")
					return
				}
			}
			if len(req.Input) == 0 {
				req.Input = json.RawMessage(`{}`)
			}
			var effPlanBytes []byte
			if effStore != nil {
				effPlanBytes, _ = effStore.GetTriggerEffectivePlan(tr.ID)
			}
			live, authErr := activeAutomationAuthority(store, runner, "trigger:"+tr.ID, tr.Authority)
			if authErr != nil {
				writeError(w, http.StatusForbidden, CodeAuthorityRevoked, authErr.Error())
				return
			}
			effPlan, chosenRaw, effDigest, lErr := revalidateAutomationLaunchAtFire(
				store, runner, tr.WorkflowID, tr.WorkflowDigest, tr.WorkspaceID, tr.EnvironmentProfile,
				effPlanBytes, req.Input, live,
			)
			if lErr != nil {
				if errors.Is(lErr, state.ErrPrincipalRevoked) {
					writeError(w, http.StatusForbidden, CodeAuthorityRevoked, lErr.Error())
				} else {
					writeError(w, http.StatusForbidden, CodeSubmissionUnauthorized, lErr.Error())
				}
				return
			}
			if vErr := plan.ValidateInput(effPlan, req.Input); vErr != nil {
				writeError(w, 400, CodeBadRequest, vErr.Error())
				return
			}
			manualKey := identity.New()
			routedRes, rErr := adminStore.RouteWebhook(trigger.RoutedWebhookRequest{
				Manual:               true,
				TriggerID:            tr.ID,
				TriggerRevision:      tr.Revision,
				DedupMode:            trigger.DedupModeEventID,
				EventID:              manualKey,
				DeduplicationSeconds: tr.DeduplicationSeconds,
				RouteMode:            trigger.RouteModeStart,
				WorkflowID:           tr.WorkflowID,
				WorkflowDigest:       tr.WorkflowDigest,
				EffectivePlanDigest:  effDigest,
				WorkflowName:         effPlan.Name,
				PlanJSON:             chosenRaw,
				WorkspaceID:          effPlan.WorkspaceID,
				EnvironmentProfile:   tr.EnvironmentProfile,
				StartInput:           req.Input,
				Authority:            live,
				Backpressure:         tr.Backpressure,
				OriginLabel:          "trigger:" + tr.ID + ":manual",
			})
			if rErr != nil {
				if errors.Is(rErr, state.ErrAutomationRevisionConflict) {
					writeTriggerMutationError(w, rErr)
					return
				}
				if errors.Is(rErr, state.ErrAutomationBackpressure) {
					w.Header().Set("Retry-After", "5")
					writeError(w, http.StatusTooManyRequests, CodeAutomationBackpressure, rErr.Error())
					return
				}
				writeError(w, 500, CodeStoreError, rErr.Error())
				return
			}
			_ = s.RecordDelivery(trigger.Delivery{
				TriggerID:      tr.ID,
				Revision:       tr.Revision,
				RunID:          routedRes.RunID,
				WorkflowDigest: tr.WorkflowDigest,
				RouteMode:      "manual",
				State:          trigger.DeliveryManual,
			})
			if starter, ok := runner.(persistedRunStarter); ok && routedRes.RunID != "" {
				_ = starter.StartPersistedRun(routedRes.RunID)
			}
			writeJSON(w, http.StatusCreated, map[string]any{
				"runId":               routedRes.RunID,
				"workflowDigest":      tr.WorkflowDigest,
				"effectivePlanDigest": effDigest,
				"revision":            tr.Revision,
				"triggerKind":         "manual",
			})

		default:
			writeError(w, 404, CodeNotFound, "unknown trigger endpoint")
		}
	}
	mux.HandleFunc("/v1/triggers", management)
	mux.HandleFunc("/v1/triggers/", management)
	// This data-plane route uses trigger-specific HMAC authentication even on
	// loopback. It never accepts the control-plane bearer token as a substitute.
	mux.HandleFunc("/webhooks/", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			w.Header().Set("Allow", "POST")
			writeError(w, 405, CodeMethodNotAllowed, "use POST")
			return
		}
		s, ok := store.(trigger.Store)
		if !ok {
			writeError(w, 503, CodeStoreError, "durable trigger storage unavailable")
			return
		}
		adminStore, hasAdmin := store.(trigger.AdminStore)
		effStore, _ := store.(triggerEffectivePlanStore)

		id := strings.TrimPrefix(r.URL.Path, "/webhooks/")
		if id == "" || strings.Contains(id, "/") {
			writeError(w, 404, CodeNotFound, "trigger not found")
			return
		}
		tr, err := s.GetTrigger(id)
		if err != nil {
			writeError(w, 404, CodeNotFound, "trigger not found")
			return
		}
		key := r.Header.Get("Idempotency-Key")
		reject := func(status int, code, reason string) {
			safeReason := diagnostic.Redact(reason)
			if len(safeReason) > 512 {
				safeReason = safeReason[:512]
			}
			if err := s.RecordDelivery(trigger.Delivery{
				TriggerID:      id,
				Revision:       tr.Revision,
				WorkflowDigest: tr.WorkflowDigest,
				RouteMode:      tr.EffectiveMode(),
				State:          trigger.DeliveryRejected,
				Reason:         safeReason,
			}); err != nil {
				writeError(w, 500, CodeStoreError, "could not record rejected delivery")
				return
			}
			writeError(w, status, code, reason)
		}

		// Nothing is recorded, and enabled and disabled/archived triggers answer
		// alike, until the sender proves it holds the trigger secret.
		body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, int64(tr.PayloadLimitBytes)))
		if err != nil {
			var tooLarge *http.MaxBytesError
			if errors.As(err, &tooLarge) {
				writeError(w, 413, CodeBadRequest, "webhook payload exceeds limit")
			} else {
				writeError(w, 400, CodeBadRequest, "could not read webhook payload")
			}
			return
		}
		verifier := tr
		verifier.Enabled = true
		verifier.Archived = false
		if err := verifier.VerifySignatureAt(body, r.Header.Get(tr.SignatureHeader), time.Now().UTC()); err != nil {
			writeError(w, 401, CodeUnauthorized, "invalid or missing webhook signature")
			return
		}
		if tr.Archived {
			reject(http.StatusForbidden, CodeAutomationArchived, "trigger archived")
			return
		}
		if !tr.Enabled {
			reject(403, CodeUnauthorized, "trigger disabled")
			return
		}
		live, authErr := activeAutomationAuthority(store, runner, "trigger:"+id, tr.Authority)
		if authErr != nil {
			reject(http.StatusForbidden, CodeAuthorityRevoked, "trigger authority is unavailable or revoked")
			return
		}
		tr.Authority = live
		if len(key) > 256 {
			reject(400, CodeBadRequest, "idempotency key exceeds 256 bytes")
			return
		}

		eventID, evErr := tr.ExtractEventID(body)
		sum := sha256.Sum256(body)
		bodyHex := hex.EncodeToString(sum[:])
		if hasAdmin {
			replay, replayErr := adminStore.RouteWebhook(trigger.RoutedWebhookRequest{
				ProbeReplay: true, TriggerID: id, TriggerRevision: tr.Revision, DedupMode: tr.DedupMode,
				EventID: eventID, IdempotencyKey: key, BodyDigest: bodyHex,
				DeduplicationSeconds: tr.DeduplicationSeconds, RouteMode: tr.EffectiveMode(),
			})
			switch {
			case errors.Is(replayErr, state.ErrAutomationRevisionConflict):
				writeTriggerMutationError(w, replayErr)
				return
			case errors.Is(replayErr, trigger.ErrIdempotencyConflict):
				writeError(w, http.StatusConflict, CodeIdempotencyKeyConflict, "delivery identity was reused with a different body")
				return
			case replayErr != nil:
				writeError(w, http.StatusInternalServerError, CodeStoreError, replayErr.Error())
				return
			case replay.Duplicate:
				if starter, ok := runner.(persistedRunStarter); ok && replay.RunID != "" {
					if err := starter.StartPersistedRun(replay.RunID); err != nil {
						writeError(w, http.StatusServiceUnavailable, CodeStoreError, "run persisted; execution startup failed, retry delivery")
						return
					}
				}
				writeJSON(w, http.StatusOK, replay)
				return
			}
		}

		// Evaluate filters only for deliveries that have no durable prior result.
		matched, fErr := tr.EvaluateFilter(body)
		if fErr != nil {
			reject(400, CodeBadRequest, fErr.Error())
			return
		}
		if !matched {
			_ = s.RecordDelivery(trigger.Delivery{
				TriggerID:      id,
				Revision:       tr.Revision,
				IdempotencyKey: key,
				WorkflowDigest: tr.WorkflowDigest,
				RouteMode:      tr.EffectiveMode(),
				State:          trigger.DeliveryFiltered,
				Reason:         "payload did not match trigger filter",
			})
			writeJSON(w, http.StatusAccepted, map[string]any{"filtered": true, "revision": tr.Revision})
			return
		}

		if evErr != nil {
			reject(400, CodeBadRequest, evErr.Error())
			return
		}
		corrKey, corrErr := tr.ExtractCorrelationKey(body)
		if corrErr != nil {
			reject(400, CodeBadRequest, corrErr.Error())
			return
		}

		mode := tr.EffectiveMode()
		var startInput json.RawMessage
		var effPlan *plan.Plan
		var chosenPlanBytes []byte
		var effDigest string
		var startErr error
		writeRouteError := func(err error) {
			var payloadErr webhookPayloadError
			var protocolErr interface {
				error
				ProtocolError() (int, string, string)
			}
			switch {
			case errors.As(err, &payloadErr):
				reject(http.StatusBadRequest, CodeBadRequest, payloadErr.Error())
			case errors.Is(err, state.ErrPrincipalRevoked):
				reject(http.StatusForbidden, CodeAuthorityRevoked, err.Error())
			case errors.Is(err, state.ErrAuthorityDenied):
				reject(http.StatusForbidden, CodeSubmissionUnauthorized, err.Error())
			case errors.As(err, &protocolErr):
				status, code, message := protocolErr.ProtocolError()
				reject(status, code, message)
			case errors.As(err, new(webhookLaunchError)):
				reject(http.StatusInternalServerError, CodeStoreError, "pinned workflow unavailable: "+err.Error())
			default:
				writeError(w, http.StatusInternalServerError, CodeStoreError, err.Error())
			}
		}
		if mode == trigger.RouteModeStart || mode == trigger.RouteModeStartOrSignal || mode == trigger.RouteModeStartOrAppend {
			effDigest = tr.EffectivePlanDigest
			startInput, err = tr.MapInput(body)
			if err != nil {
				startErr = webhookPayloadError{err}
			} else {
				var storedEff []byte
				if effStore != nil {
					storedEff, _ = effStore.GetTriggerEffectivePlan(tr.ID)
				}
				var launchDigest string
				effPlan, chosenPlanBytes, launchDigest, startErr = revalidateAutomationLaunchAtFire(
					store, runner, tr.WorkflowID, tr.WorkflowDigest, tr.WorkspaceID, tr.EnvironmentProfile,
					storedEff, startInput, tr.Authority,
				)
				if startErr != nil {
					startErr = webhookLaunchError{startErr}
				} else {
					effDigest = launchDigest
					if err := plan.ValidateInput(effPlan, startInput); err != nil {
						startErr = webhookPayloadError{err}
					}
				}
			}
		}

		resolveSignal := func() (json.RawMessage, error) {
			payload, err := mapWebhookSignalPayload(&tr, body)
			if err != nil {
				return nil, webhookPayloadError{err}
			}
			return payload, nil
		}

		resolveCollection := func(run *state.Run) (state.CollectionSpec, state.CollectionAction, error) {
			var rp plan.Plan
			if err := json.Unmarshal(run.PlanJSON, &rp); err != nil {
				return state.CollectionSpec{}, state.CollectionAction{}, err
			}
			node, ok := rp.CollectionNode(tr.Route.CollectionName)
			if !ok {
				return state.CollectionSpec{}, state.CollectionAction{}, webhookPayloadError{fmt.Errorf("run %q has no appendable collection %q", run.ID, tr.Route.CollectionName)}
			}
			spec, err := rp.CollectionSpec(node, run)
			if err != nil {
				return state.CollectionSpec{}, state.CollectionAction{}, err
			}
			action := state.CollectionAction{Append: &state.CollectionItem{}}
			payload, err := tr.MapRoutedPayload(body)
			if err == nil {
				var value any
				dec := json.NewDecoder(bytes.NewReader(payload))
				dec.UseNumber()
				if err = dec.Decode(&value); err == nil {
					if err = node.ValidateCollectionItem(value); err == nil {
						*action.Append, err = node.CollectionItem(value)
					}
				}
			}
			if err != nil {
				action.InvalidItem = webhookPayloadError{err}
			}
			return spec, action, nil
		}

		if !hasAdmin {
			if mode != trigger.RouteModeStart {
				writeError(w, http.StatusServiceUnavailable, CodeStoreError, "transactional webhook routing unavailable")
				return
			}
			if startErr != nil {
				writeRouteError(startErr)
				return
			}
			res, dErr := s.DeliverWebhook(trigger.WebhookDeliveryRequest{
				TriggerID: id, IdempotencyKey: key, WorkflowDigest: tr.WorkflowDigest,
				WorkflowName: effPlan.Name, PlanJSON: chosenPlanBytes, Input: startInput,
				DeduplicationSeconds: tr.DeduplicationSeconds, BodyDigest: bodyHex, Authority: tr.Authority,
			})
			if errors.Is(dErr, trigger.ErrIdempotencyConflict) {
				reject(http.StatusConflict, CodeIdempotencyKeyConflict, "idempotency key was reused with a different body")
				return
			}
			if dErr != nil {
				writeError(w, 500, CodeStoreError, dErr.Error())
				return
			}
			if starter, ok := runner.(persistedRunStarter); ok {
				if err := starter.StartPersistedRun(res.RunID); err != nil {
					writeError(w, 503, CodeStoreError, "run persisted; execution startup failed, retry delivery")
					return
				}
			}
			st := http.StatusCreated
			if res.Duplicate {
				st = http.StatusOK
			}
			writeJSON(w, st, map[string]any{"runId": res.RunID, "workflowDigest": res.WorkflowDigest, "duplicate": res.Duplicate})
			return
		}

		routeReq := trigger.RoutedWebhookRequest{
			TriggerID:            id,
			TriggerRevision:      tr.Revision,
			DedupMode:            tr.DedupMode,
			EventID:              eventID,
			IdempotencyKey:       key,
			BodyDigest:           bodyHex,
			DeduplicationSeconds: tr.DeduplicationSeconds,
			RouteMode:            mode,
			CorrelationNamespace: tr.EffectiveCorrelationNamespace(),
			CorrelationKey:       corrKey,
			WorkflowID:           tr.WorkflowID,
			WorkflowDigest:       tr.WorkflowDigest,
			EffectivePlanDigest:  effDigest,
			PlanJSON:             chosenPlanBytes,
			WorkspaceID:          tr.WorkspaceID,
			EnvironmentProfile:   tr.EnvironmentProfile,
			StartInput:           startInput,
			StartError:           startErr,
			ResolveSignal:        resolveSignal,
			ResolveCollection:    resolveCollection,
			Authority:            tr.Authority,
			Backpressure:         tr.Backpressure,
			OriginLabel:          "trigger:" + id,
		}
		if effPlan != nil {
			routeReq.WorkflowName = effPlan.Name
			if effPlan.WorkspaceID != "" {
				routeReq.WorkspaceID = effPlan.WorkspaceID
			}
		}
		if tr.Route != nil {
			routeReq.FirstEventPolicy = tr.Route.FirstEventPolicy
			routeReq.OnMissingTarget = tr.Route.OnMissingTarget
			routeReq.OnClosedTarget = tr.Route.OnClosedTarget
			routeReq.TargetRunID = tr.Route.TargetRunID
			routeReq.SignalName = tr.Route.SignalName
			routeReq.CollectionName = tr.Route.CollectionName
		}
		if tr.Correlation != nil {
			routeReq.MaxActiveKeys = tr.Correlation.MaxActiveKeys
			routeReq.RetentionSeconds = tr.Correlation.RetentionSeconds
		}

		routed, err := adminStore.RouteWebhook(routeReq)
		switch {
		case errors.Is(err, state.ErrAutomationRevisionConflict):
			writeTriggerMutationError(w, err)
			return
		case errors.Is(err, state.ErrPrincipalRevoked):
			writeError(w, http.StatusForbidden, CodeAuthorityRevoked, err.Error())
			return
		case errors.Is(err, state.ErrAuthorityDenied):
			writeError(w, http.StatusForbidden, CodeSubmissionUnauthorized, "correlation target is outside the trigger authority")
			return
		case errors.Is(err, trigger.ErrIdempotencyConflict):
			writeError(w, http.StatusConflict, CodeIdempotencyKeyConflict, "idempotency key or signed eventId was reused with a different body")
			return
		case errors.Is(err, state.ErrCollectionConflict):
			writeError(w, http.StatusConflict, "MUXLIO_COLLECTION_ITEM_CONFLICT", err.Error())
			return
		case errors.Is(err, state.ErrCollectionCapacity):
			writeError(w, http.StatusConflict, "MUXLIO_COLLECTION_CAPACITY", err.Error())
			return
		case errors.Is(err, state.ErrAutomationBackpressure):
			w.Header().Set("Retry-After", "5")
			writeError(w, http.StatusTooManyRequests, CodeAutomationBackpressure, err.Error())
			return
		case errors.Is(err, state.ErrCorrelationCapacity):
			w.Header().Set("Retry-After", "5")
			writeError(w, http.StatusTooManyRequests, CodeCorrelationCapacity, err.Error())
			return
		case errors.Is(err, state.ErrWebhookTargetMissing):
			if tr.Route != nil && tr.Route.OnMissingTarget == "retryable" {
				w.Header().Set("Retry-After", "2")
				writeError(w, http.StatusServiceUnavailable, CodeWebhookTargetMissing, err.Error())
			} else {
				writeError(w, http.StatusNotFound, CodeWebhookTargetMissing, err.Error())
			}
			return
		case errors.Is(err, state.ErrWebhookTargetClosed):
			writeError(w, http.StatusConflict, CodeWebhookTargetClosed, err.Error())
			return
		case err != nil:
			writeRouteError(err)
			return
		}

		if routed.RunID != "" && (routed.CreatedRun || routed.Duplicate) {
			if starter, ok := runner.(persistedRunStarter); ok {
				if err := starter.StartPersistedRun(routed.RunID); err != nil {
					writeError(w, 503, CodeStoreError, "run persisted; execution startup failed, retry delivery")
					return
				}
			}
		}

		status := http.StatusOK
		if routed.State == trigger.DeliveryIgnored {
			status = http.StatusAccepted
		} else if !routed.Duplicate && routed.CreatedRun {
			status = http.StatusCreated
		}
		writeJSON(w, status, routed)
	})
}
