package api

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"time"

	"github.com/muxlio/muxlio-core/internal/plan"
	"github.com/muxlio/muxlio-core/internal/schedule"
	"github.com/muxlio/muxlio-core/internal/state"
)

type scheduleEffectivePlanStore interface {
	CreateScheduleWithEffectivePlan(schedule.Definition, []byte) error
}

type scheduleWriteRequest struct {
	schedule.Definition
	ExpectedRevision int64  `json:"expectedRevision,omitempty"`
	MissedFirePolicy string `json:"missedFirePolicy,omitempty"`
}

func validateScheduleAndLaunch(
	w http.ResponseWriter,
	store state.Store,
	runner Runner,
	caller Caller,
	d *schedule.Definition,
) ([]byte, bool) {
	return validateScheduleAndLaunchOpts(w, store, runner, caller, d, false)
}

func validateScheduleAndLaunchOpts(
	w http.ResponseWriter,
	store state.Store,
	runner Runner,
	caller Caller,
	d *schedule.Definition,
	allowPinned bool,
) ([]byte, bool) {
	resolved, ok := resolveAutomationLaunchContextOpts(
		w, store, runner, caller,
		d.WorkflowID, d.WorkflowDigest, d.WorkspaceID, d.EnvironmentProfile,
		d.Input, d.Authority, allowPinned,
	)
	if !ok {
		return nil, false
	}
	d.WorkflowID = resolved.WorkflowID
	d.WorkflowDigest = resolved.AuthoredDigest
	d.EffectivePlanDigest = resolved.EffectiveDigest
	d.WorkspaceID = resolved.CanonicalWorkspace
	d.EnvironmentProfile = resolved.EnvironmentProfile
	d.Authority = resolved.Authority

	if err := plan.ValidateSchedule(*d, &resolved.AuthoredPlan); err != nil {
		writeError(w, http.StatusBadRequest, CodeBadRequest, err.Error())
		return nil, false
	}
	return resolved.EffectivePlanJSON, true
}

func previewSchedule(w http.ResponseWriter, r *http.Request, store state.Store, runner Runner) {
	var req struct {
		schedule.Definition
		Count int        `json:"count,omitempty"`
		From  *time.Time `json:"from,omitempty"`
	}
	dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, 8<<20))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&req); err != nil {
		writeJSON(w, http.StatusOK, map[string]any{"valid": false, "error": err.Error()})
		return
	}
	var extra any
	if err := dec.Decode(&extra); err != io.EOF {
		writeJSON(w, http.StatusOK, map[string]any{"valid": false, "error": "expected exactly one JSON value"})
		return
	}
	d := req.Definition
	if d.ID == "" {
		d.ID = "preview"
	}
	if d.WorkflowID == "" {
		if err := d.Validate(); err != nil {
			writeJSON(w, http.StatusOK, map[string]any{"valid": false, "error": err.Error()})
			return
		}
	}
	// Preview always answers 200 {valid:false} for validation failures,
	// including launch-resolution failures, so callers see one contract.
	rec := httptest.NewRecorder()
	if _, ok := validateScheduleAndLaunch(rec, store, runner, CallerFromRequest(r), &d); !ok {
		var apiErr APIError
		msg := "validation failed"
		if err := json.Unmarshal(rec.Body.Bytes(), &apiErr); err == nil && apiErr.Message != "" {
			msg = apiErr.Message
		}
		writeJSON(w, http.StatusOK, map[string]any{"valid": false, "error": msg})
		return
	}
	from := time.Now().UTC()
	if req.From != nil {
		from = req.From.UTC()
	}
	nextTimes, err := d.NextOccurrences(from, req.Count)
	if err != nil {
		writeJSON(w, http.StatusOK, map[string]any{"valid": false, "error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"valid":               true,
		"workflowId":          d.WorkflowID,
		"workflowDigest":      d.WorkflowDigest,
		"effectivePlanDigest": d.EffectivePlanDigest,
		"workspaceId":         d.WorkspaceID,
		"environmentProfile":  d.EnvironmentProfile,
		"nextOccurrences":     nextTimes,
	})
}

func writeScheduleMutationError(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, state.ErrAutomationRevisionConflict):
		writeError(w, http.StatusConflict, CodeAutomationRevisionConflict, err.Error())
	case errors.Is(err, state.ErrAutomationArchived):
		writeError(w, http.StatusConflict, CodeAutomationArchived, err.Error())
	case errors.Is(err, state.ErrPrincipalRevoked):
		writeError(w, http.StatusForbidden, CodeAuthorityRevoked, err.Error())
	case errors.Is(err, state.ErrAutomationBackpressure):
		w.Header().Set("Retry-After", "5")
		writeError(w, http.StatusTooManyRequests, CodeAutomationBackpressure, err.Error())
	case strings.Contains(err.Error(), "not found"):
		writeError(w, http.StatusNotFound, CodeNotFound, err.Error())
	case strings.Contains(err.Error(), "active overlapping"):
		writeError(w, http.StatusConflict, CodeRunControlRejected, err.Error())
	default:
		writeError(w, http.StatusBadRequest, CodeBadRequest, err.Error())
	}
}

func paginateQuery[T any](items []T, r *http.Request) ([]T, int, bool) {
	q := r.URL.Query()
	if !q.Has("limit") && !q.Has("offset") {
		return items, len(items), false
	}
	limit, limitErr := strconv.Atoi(q.Get("limit"))
	offset, _ := strconv.Atoi(q.Get("offset"))
	if limit < 1 || limitErr != nil {
		// Matches normalizePageOptions: an explicit but invalid/zero limit
		// falls back to the default page size instead of the whole list.
		limit = 50
	}
	if offset < 0 {
		offset = 0
	}
	if offset > len(items) {
		offset = len(items)
	}
	// Clamp against the remaining length before adding so a huge limit
	// cannot overflow offset+limit into a negative slice bound.
	if remaining := len(items) - offset; limit > remaining {
		limit = remaining
	}
	end := offset + limit
	return items[offset:end], len(items), end < len(items)
}

func registerSchedules(mux *http.ServeMux, store state.Store, runners ...Runner) {
	var runner Runner
	if len(runners) > 0 {
		runner = runners[0]
	}
	handler := func(w http.ResponseWriter, r *http.Request) {
		s, ok := store.(schedule.Store)
		if !ok {
			writeError(w, 503, CodeStoreError, "durable schedule storage unavailable")
			return
		}
		adminStore, hasAdmin := store.(schedule.AdminStore)
		effStore, _ := store.(scheduleEffectivePlanStore)

		path := strings.TrimPrefix(r.URL.Path, "/v1/schedules")
		if path == "" {
			switch r.Method {
			case http.MethodGet:
				items, err := s.ListSchedules()
				if err != nil {
					writeError(w, 500, CodeStoreError, err.Error())
					return
				}
				page, total, hasMore := paginateQuery(items, r)
				writeJSON(w, 200, map[string]any{"schedules": page, "total": total, "hasMore": hasMore})
			case http.MethodPost:
				var d schedule.Definition
				dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, 8<<20))
				dec.DisallowUnknownFields()
				if err := dec.Decode(&d); err != nil {
					writeError(w, 400, CodeInvalidJSON, err.Error())
					return
				}
				var extra any
				if err := dec.Decode(&extra); err != io.EOF {
					writeError(w, 400, CodeInvalidJSON, "expected exactly one JSON value")
					return
				}
				d.ManagedBy = ""
				d.Archived = false
				d.ArchivedAt = nil
				effPlanJSON, ok := validateScheduleAndLaunch(w, store, runner, CallerFromRequest(r), &d)
				if !ok {
					return
				}
				var createErr error
				if effStore != nil {
					createErr = effStore.CreateScheduleWithEffectivePlan(d, effPlanJSON)
				} else {
					createErr = s.CreateSchedule(d)
				}
				if createErr != nil {
					writeError(w, 400, CodeBadRequest, createErr.Error())
					return
				}
				d.Revision = 1
				writeJSON(w, http.StatusCreated, d)
			default:
				w.Header().Set("Allow", "GET, POST")
				writeError(w, 405, CodeMethodNotAllowed, "use GET or POST")
			}
			return
		}

		parts := strings.Split(strings.TrimPrefix(path, "/"), "/")
		if len(parts) == 0 || parts[0] == "" || len(parts) > 2 {
			writeError(w, 404, CodeNotFound, "unknown schedule endpoint")
			return
		}
		if len(parts) == 1 && parts[0] == "preview" && r.Method == http.MethodPost {
			previewSchedule(w, r, store, runner)
			return
		}
		id := parts[0]

		if len(parts) == 1 {
			if !hasAdmin {
				writeError(w, 404, CodeNotFound, "unknown schedule endpoint")
				return
			}
			switch r.Method {
			case http.MethodGet:
				item, err := adminStore.GetSchedule(id)
				if err != nil {
					writeError(w, 404, CodeNotFound, "schedule not found")
					return
				}
				writeJSON(w, 200, item)
			case http.MethodPut, http.MethodPatch:
				cur, err := adminStore.GetSchedule(id)
				if err != nil {
					writeError(w, 404, CodeNotFound, "schedule not found")
					return
				}
				if cur.Archived {
					writeError(w, http.StatusConflict, CodeAutomationArchived, "archived schedule cannot be modified")
					return
				}
				rawBody, err := io.ReadAll(http.MaxBytesReader(w, r.Body, 8<<20))
				if err != nil {
					writeError(w, 400, CodeInvalidJSON, err.Error())
					return
				}
				base := scheduleWriteRequest{Definition: cur.Definition}
				if r.Method == http.MethodPut {
					base = scheduleWriteRequest{Definition: schedule.Definition{ID: id}}
				}
				dec := json.NewDecoder(bytes.NewReader(rawBody))
				dec.DisallowUnknownFields()
				if err := dec.Decode(&base); err != nil || dec.Decode(new(any)) != io.EOF {
					writeError(w, 400, CodeInvalidJSON, "invalid schedule update JSON")
					return
				}
				if base.ID != "" && base.ID != id {
					writeError(w, 400, CodeBadRequest, "schedule id cannot be changed")
					return
				}
				d := base.Definition
				d.ID = id
				var patchKeys map[string]json.RawMessage
				_ = json.Unmarshal(rawBody, &patchKeys)
				_, hasInterval := patchKeys["intervalSeconds"]
				_, hasCron := patchKeys["cron"]
				_, hasDigest := patchKeys["workflowDigest"]
				_, hasWorkflowID := patchKeys["workflowId"]
				_, hasMissedFirePolicy := patchKeys["missedFirePolicy"]
				// Kind fields are mutually exclusive: a PATCH that changes
				// kind must not retain the previous kind's fields. An
				// explicit kind in the body wins over key-presence
				// inference from possibly stale echoed fields.
				var explicitKind string
				if rawKind, ok := patchKeys["kind"]; ok {
					_ = json.Unmarshal(rawKind, &explicitKind)
				}
				switch {
				case explicitKind != "":
					d.Kind = explicitKind
					switch explicitKind {
					case "interval":
						d.Cron = ""
						d.Timezone = ""
					case "cron":
						d.IntervalSeconds = 0
					case "once":
						d.IntervalSeconds = 0
						d.Cron = ""
						d.Timezone = ""
					}
				case hasInterval && !hasCron:
					d.Kind = "interval"
					d.Cron = ""
					d.Timezone = ""
				case hasCron && !hasInterval:
					d.Kind = "cron"
					d.IntervalSeconds = 0
				default:
					switch d.Kind {
					case "interval":
						d.Cron = ""
						d.Timezone = ""
					case "cron":
						d.IntervalSeconds = 0
					case "once":
						d.IntervalSeconds = 0
						d.Cron = ""
						d.Timezone = ""
					}
				}
				// Retaining the stored pin verbatim permits unrelated edits
				// after a newer version becomes current.
				allowPinned := d.WorkflowID != "" && d.WorkflowID == cur.WorkflowID && d.WorkflowDigest == cur.WorkflowDigest
				if hasDigest && !hasWorkflowID && d.WorkflowDigest != cur.WorkflowDigest {
					d.WorkflowID = ""
					d.EffectivePlanDigest = ""
				}
				if hasWorkflowID && !hasDigest && strings.TrimSpace(d.WorkflowID) != strings.TrimSpace(cur.WorkflowID) {
					// Re-pointing at a different named workflow without a
					// digest resolves to that workflow's current digest,
					// not the stale pin of the previous workflow.
					d.WorkflowDigest = ""
					d.EffectivePlanDigest = ""
				}
				// The effective digest is derived from the resolved
				// (workflow, workspace, environment) tuple by
				// validateScheduleAndLaunchOpts below; never carry the
				// stored or client-supplied value across any change of
				// workflow identity (including an explicit digest-only
				// detach with workflowId:""), or it would describe the
				// previous named-workflow resolution next to the new pin.
				if d.WorkflowID != cur.WorkflowID || d.WorkflowDigest != cur.WorkflowDigest {
					d.EffectivePlanDigest = ""
				}
				// ManagedBy is server-managed deployment ownership: clients
				// cannot set or clear it, and edits preserve the stored
				// owner (matching triggers/subscriptions). Any
				// client-supplied managedBy is stripped here, mirroring
				// the MCP dispatcher's stripJSONFields.
				d.ManagedBy = cur.ManagedBy
				d.Archived = false
				d.ArchivedAt = nil
				// Validate the request delta, not the merged value: an
				// explicit "missedFirePolicy":"" (or null, or any bogus
				// value) is not a valid policy and must be rejected
				// rather than silently defaulting. Omission retains the
				// store's default handling for the update.
				if hasMissedFirePolicy && base.MissedFirePolicy != "catch_up" && base.MissedFirePolicy != "skip" {
					writeError(w, 400, CodeBadRequest, "missedFirePolicy must be catch_up or skip")
					return
				}
				effPlanJSON, ok := validateScheduleAndLaunchOpts(w, store, runner, CallerFromRequest(r), &d, allowPinned)
				if !ok {
					return
				}
				updated, err := adminStore.UpdateSchedule(d, base.ExpectedRevision, base.MissedFirePolicy, effPlanJSON, time.Now().UTC())
				if err != nil {
					writeScheduleMutationError(w, err)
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
		case "fires":
			if r.Method != http.MethodGet {
				w.Header().Set("Allow", "GET")
				writeError(w, 405, CodeMethodNotAllowed, "use GET")
				return
			}
			if hasAdmin {
				if _, err := adminStore.GetSchedule(id); err != nil {
					writeError(w, 404, CodeNotFound, "schedule not found")
					return
				}
			} else {
				items, err := s.ListSchedules()
				if err != nil {
					writeError(w, 500, CodeStoreError, err.Error())
					return
				}
				found := false
				for _, item := range items {
					if item.ID == id {
						found = true
						break
					}
				}
				if !found {
					writeError(w, 404, CodeNotFound, "schedule not found")
					return
				}
			}
			fires, err := s.ListScheduleFires(id)
			if err != nil {
				writeError(w, 500, CodeStoreError, err.Error())
				return
			}
			page, total, hasMore := paginateQuery(fires, r)
			writeJSON(w, 200, map[string]any{"fires": page, "total": total, "hasMore": hasMore})

		case "pause", "resume":
			if r.Method != http.MethodPost {
				w.Header().Set("Allow", "POST")
				writeError(w, 405, CodeMethodNotAllowed, "use POST")
				return
			}
			if !hasAdmin {
				writeError(w, 503, CodeStoreError, "schedule administration unavailable")
				return
			}
			var req struct {
				ExpectedRevision int64   `json:"expectedRevision,omitempty"`
				MissedFirePolicy *string `json:"missedFirePolicy,omitempty"`
			}
			if r.ContentLength > 0 {
				if decodeOperationalRequest(w, r, &req) != nil {
					writeError(w, 400, CodeInvalidJSON, "invalid request JSON")
					return
				}
			}
			// A pointer distinguishes an explicit policy (including "")
			// from omission: only catch_up/skip may be sent explicitly.
			missedFirePolicy := ""
			if req.MissedFirePolicy != nil {
				if *req.MissedFirePolicy != "catch_up" && *req.MissedFirePolicy != "skip" {
					writeError(w, 400, CodeBadRequest, "missedFirePolicy must be catch_up or skip")
					return
				}
				missedFirePolicy = *req.MissedFirePolicy
			}
			updated, err := adminStore.SetSchedulePaused(id, action == "pause", req.ExpectedRevision, missedFirePolicy, time.Now().UTC())
			if err != nil {
				writeScheduleMutationError(w, err)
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
				writeError(w, 503, CodeStoreError, "schedule administration unavailable")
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
			updated, err := adminStore.ArchiveSchedule(id, req.ExpectedRevision, time.Now().UTC())
			if err != nil {
				writeScheduleMutationError(w, err)
				return
			}
			writeJSON(w, 200, updated)

		case "test":
			if r.Method != http.MethodPost {
				w.Header().Set("Allow", "POST")
				writeError(w, 405, CodeMethodNotAllowed, "use POST")
				return
			}
			if !hasAdmin {
				writeError(w, 503, CodeStoreError, "schedule administration unavailable")
				return
			}
			cur, err := adminStore.GetSchedule(id)
			if err != nil {
				writeError(w, 404, CodeNotFound, "schedule not found")
				return
			}
			var req struct {
				Count int        `json:"count,omitempty"`
				From  *time.Time `json:"from,omitempty"`
			}
			if r.ContentLength > 0 {
				if decodeOperationalRequest(w, r, &req) != nil {
					writeError(w, 400, CodeInvalidJSON, "invalid test request JSON")
					return
				}
			}
			from := time.Now().UTC()
			if req.From != nil {
				from = req.From.UTC()
			}
			nextTimes, err := cur.Definition.NextOccurrences(from, req.Count)
			if err != nil {
				writeJSON(w, 200, map[string]any{"valid": false, "revision": cur.Revision, "error": err.Error()})
				return
			}
			writeJSON(w, 200, map[string]any{
				"valid":               true,
				"revision":            cur.Revision,
				"paused":              cur.Paused,
				"archived":            cur.Archived,
				"workflowDigest":      cur.WorkflowDigest,
				"effectivePlanDigest": cur.EffectivePlanDigest,
				"workspaceId":         cur.WorkspaceID,
				"environmentProfile":  cur.EnvironmentProfile,
				"nextOccurrences":     nextTimes,
			})

		case "run-now":
			if r.Method != http.MethodPost {
				w.Header().Set("Allow", "POST")
				writeError(w, 405, CodeMethodNotAllowed, "use POST")
				return
			}
			if !hasAdmin {
				writeError(w, 503, CodeStoreError, "schedule administration unavailable")
				return
			}
			cur, err := adminStore.GetSchedule(id)
			if err != nil {
				writeError(w, 404, CodeNotFound, "schedule not found")
				return
			}
			if cur.Archived {
				writeError(w, http.StatusConflict, CodeAutomationArchived, "schedule is archived")
				return
			}
			var req struct {
				Input            json.RawMessage `json:"input,omitempty"`
				BypassOverlap    bool            `json:"bypassOverlap,omitempty"`
				ExpectedRevision *int64          `json:"expectedRevision,omitempty"`
			}
			if r.ContentLength > 0 {
				if decodeOperationalRequest(w, r, &req) != nil {
					writeError(w, 400, CodeInvalidJSON, "invalid run-now request JSON")
					return
				}
			}
			if req.ExpectedRevision != nil && *req.ExpectedRevision != cur.Revision {
				writeError(w, http.StatusConflict, CodeAutomationRevisionConflict, fmt.Sprintf("schedule changed (revision %d); reload before running", cur.Revision))
				return
			}
			caller := CallerFromRequest(r)
			if req.BypassOverlap && caller.ScopedGrant && !caller.IsAdmin {
				writeError(w, http.StatusForbidden, CodeSubmissionUnauthorized, "bypassOverlap requires administrator authorization")
				return
			}
			runInput := cur.Input
			if len(req.Input) > 0 {
				runInput = req.Input
			}
			live, lErr := activeAutomationAuthority(store, runner, "schedule:"+cur.ID, cur.Authority)
			if lErr != nil {
				writeScheduleMutationError(w, lErr)
				return
			}
			effPlan, chosenRaw, _, lErr := revalidateAutomationLaunchAtFire(
				store, runner, cur.WorkflowID, cur.WorkflowDigest, cur.WorkspaceID, cur.EnvironmentProfile,
				nil, runInput, live,
			)
			if lErr != nil {
				writeScheduleMutationError(w, lErr)
				return
			}
			if vErr := plan.ValidateInput(effPlan, runInput); vErr != nil {
				writeError(w, 400, CodeBadRequest, vErr.Error())
				return
			}
			fire, fErr := adminStore.RunScheduleNow(id, schedule.ManualRunOptions{
				Input:             runInput,
				EffectivePlanJSON: chosenRaw,
				ExpectedRevision:  cur.Revision,
				Authority:         live,
				BypassOverlap:     req.BypassOverlap,
				Now:               time.Now().UTC(),
			})
			if fErr != nil {
				writeScheduleMutationError(w, fErr)
				return
			}
			if starter, ok := runner.(persistedRunStarter); ok && fire.RunID != "" {
				_ = starter.StartPersistedRun(fire.RunID)
			}
			writeJSON(w, http.StatusCreated, fire)

		default:
			writeError(w, 404, CodeNotFound, "unknown schedule endpoint")
		}
	}
	mux.HandleFunc("/v1/schedules", handler)
	mux.HandleFunc("/v1/schedules/", handler)
}
