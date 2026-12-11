package api

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"net/http"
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
	resolved, ok := resolveAutomationLaunchContext(
		w, store, runner, caller,
		d.WorkflowID, d.WorkflowDigest, d.WorkspaceID, d.EnvironmentProfile,
		d.Input, d.Authority,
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
		writeError(w, http.StatusBadRequest, CodeInvalidJSON, err.Error())
		return
	}
	var extra any
	if err := dec.Decode(&extra); err != io.EOF {
		writeError(w, http.StatusBadRequest, CodeInvalidJSON, "expected exactly one JSON value")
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
	if _, ok := validateScheduleAndLaunch(w, store, runner, CallerFromRequest(r), &d); !ok {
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
				writeJSON(w, 200, map[string]any{"schedules": items})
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
				effPlanJSON, ok := validateScheduleAndLaunch(w, store, runner, CallerFromRequest(r), &d)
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
			writeJSON(w, 200, map[string]any{"fires": fires})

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
				ExpectedRevision int64  `json:"expectedRevision,omitempty"`
				MissedFirePolicy string `json:"missedFirePolicy,omitempty"`
			}
			if r.ContentLength > 0 {
				if decodeOperationalRequest(w, r, &req) != nil {
					writeError(w, 400, CodeInvalidJSON, "invalid request JSON")
					return
				}
			}
			updated, err := adminStore.SetSchedulePaused(id, action == "pause", req.ExpectedRevision, req.MissedFirePolicy, time.Now().UTC())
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
				Input         json.RawMessage `json:"input,omitempty"`
				BypassOverlap bool            `json:"bypassOverlap,omitempty"`
			}
			if r.ContentLength > 0 {
				if decodeOperationalRequest(w, r, &req) != nil {
					writeError(w, 400, CodeInvalidJSON, "invalid run-now request JSON")
					return
				}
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
