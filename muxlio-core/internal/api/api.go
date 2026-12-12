// Package api implements the Muxlio HTTP API for the coordinator.
//
// Endpoints:
//
//	GET  /v1/runs                   list all runs
//	POST /v1/runs                   submit and start a run
//	GET  /v1/runs/:id               get a single run
//	POST /v1/runs/:id/fork          fork original inputs and selected pure outputs
//	GET  /v1/runs/:id/compare       compare with ?other=<runId>
//	POST /v1/runs/:id/start         explicitly start a created run
//	GET  /v1/runs/:id/events        paginated event log (after=, limit=, subjectId=)
//	GET  /v1/runs/:id/activations   materialized activations
//	GET  /v1/runs/:id/graph         materialized scopes and activations
//	GET  /v1/runs/:id/logs          worker logs
//	POST /v1/runs/:id/signals/:name deliver a signal to a waiting run
//	GET  /v1/workers                active worker assignments and live registered workers
//	GET  /healthz                   liveness probe
package api

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"github.com/muxlio/muxlio-core/internal/diagnostic"
	"io"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/muxlio/muxlio-core/internal/artifacts"
	"github.com/muxlio/muxlio-core/internal/plan"
	"github.com/muxlio/muxlio-core/internal/state"
)

// Runner creates and executes runs submitted through the API.
type Runner interface {
	CreateRun(input json.RawMessage) (string, error)
	Run(runID string) error
}

type planRunner interface {
	CreatePlanRun(p *plan.Plan, input json.RawMessage) (string, error)
}

// idempotentRunner is the optional extension interface for runners that support
// caller-scoped idempotency for run creation.  workspaceID may be empty.
type idempotentRunner interface {
	CreateIdempotentRun(p *plan.Plan, input json.RawMessage, workspaceID, idempotencyKey string) (runID string, duplicate bool, err error)
}

// registeredRunner accepts verified registry bytes without rewriting the plan.
// The authorized workspace is separate run metadata; an empty idempotency key
// creates an independent run on every submission.
type registeredRunner interface {
	CreateRegisteredRun(pinned []byte, input json.RawMessage, workspaceID, idempotencyKey string) (runID string, duplicate bool, err error)
}

type runController interface {
	ControlRun(runID, action string) error
}

// NewRouter builds and returns the HTTP mux for the coordinator API.
func NewRouter(store state.Store, runner Runner, workerProtocol ...http.Handler) http.Handler {
	return newRouter(store, runner, nil, nil, workerProtocol...)
}

// NewRouterWithArtifacts builds the coordinator API with an artifact driver.
func NewRouterWithArtifacts(store state.Store, runner Runner, driver artifacts.Driver, workerProtocol ...http.Handler) http.Handler {
	return newRouter(store, runner, driver, nil, workerProtocol...)
}

// NewRouterWithArtifactsAndHealth builds the coordinator API with an artifact
// driver and a subsystem health provider. When health is non-nil,
// GET /v1/operations?kind=subsystems returns live subsystem readiness.
func NewRouterWithArtifactsAndHealth(store state.Store, runner Runner, driver artifacts.Driver, health SubsystemHealthProvider, workerProtocol ...http.Handler) http.Handler {
	return newRouter(store, runner, driver, health, workerProtocol...)
}

func readArtifactHead(stream io.Reader) ([]byte, error) {
	head := make([]byte, 512)
	n, err := io.ReadFull(stream, head)
	if err == io.EOF || err == io.ErrUnexpectedEOF {
		err = nil
	}
	return head[:n], err
}

// Artifact bytes are untrusted and served from the UI origin, where loopback
// browsers receive operator credentials. They must never render as active
// content, whatever MIME an uploader supplied.
func setArtifactHeaders(w http.ResponseWriter, ref artifacts.Ref, head []byte) {
	mime := ref.Mime
	if mime == "" {
		mime = http.DetectContentType(head)
		if strings.HasPrefix(mime, "text/") {
			mime = "text/plain; charset=utf-8"
		}
	}
	w.Header().Set("Content-Type", mime)
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("Content-Security-Policy", "sandbox")
	w.Header().Set("Content-Disposition", "attachment")
	w.Header().Set("X-Artifact-SHA256", ref.Digest)
}

func newRouter(store state.Store, runner Runner, artifactDriver artifacts.Driver, health SubsystemHealthProvider, workerProtocol ...http.Handler) http.Handler {
	return newRouterWithQuota(store, runner, artifactDriver, health, state.AssignmentArtifactQuota{}, workerProtocol...)
}

func newRouterWithQuota(store state.Store, runner Runner, artifactDriver artifacts.Driver, health SubsystemHealthProvider, quota state.AssignmentArtifactQuota, workerProtocol ...http.Handler) http.Handler {
	mux := http.NewServeMux()
	registerSchedules(mux, store, runner)
	registerSubscriptions(mux, store)
	registerTriggers(mux, store, runner)
	registerCorrelations(mux, store)
	registerDeployments(mux, store, runner)
	registerOperations(mux, store, artifactDriver, health)
	registerAnalytics(mux, store)
	registerAvailability(mux, store)
	mux.HandleFunc(workspaceCatalogPath, func(w http.ResponseWriter, r *http.Request) {
		handleWorkspaceCatalog(w, r, runner)
	})
	mux.HandleFunc(workspaceCatalogPrefix, func(w http.ResponseWriter, r *http.Request) {
		handleWorkspaceItem(w, r, runner)
	})
	mux.HandleFunc(runtimeConfigPath, func(w http.ResponseWriter, r *http.Request) {
		handleRuntimeConfig(w, r, runner, store, health)
	})
	if artifactDriver != nil {
		registerArtifactRoutes(mux, store, artifactDriver, quota)
	}
	var workerHandler http.Handler
	if len(workerProtocol) > 0 && workerProtocol[0] != nil {
		workerHandler = workerProtocol[0]
	}
	registerWorkerEnrollmentRoutes(mux, store, workerHandler)
	registerPrincipalAuthorityRoutes(mux, store)
	registerEnvironmentRoutes(mux, store, runner)
	registerProtectedProfileRoutes(mux, store, runner)
	mux.HandleFunc("/healthz", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet {
			w.Header().Set("Allow", http.MethodGet)
			writeError(w, http.StatusMethodNotAllowed, CodeMethodNotAllowed, "use GET")
			return
		}
		writeJSON(w, http.StatusOK, map[string]string{"status": "ok"})
	})

	// Workflow Versions registry (DESIGN.md 8.2)
	mux.HandleFunc("/v1/workflow-versions", func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet {
			list, err := store.ListWorkflowVersions()
			if err != nil {
				writeError(w, http.StatusInternalServerError, CodeStoreError, err.Error())
				return
			}
			writeJSON(w, http.StatusOK, map[string]any{"workflowVersions": list})
			return
		}
		if r.Method != http.MethodPost {
			writeError(w, http.StatusMethodNotAllowed, CodeMethodNotAllowed, "use GET or POST")
			return
		}
		data, err := io.ReadAll(http.MaxBytesReader(w, r.Body, maxWorkflowPlanBytes))
		if err != nil {
			writeError(w, http.StatusBadRequest, CodeInvalidJSON, err.Error())
			return
		}
		p, data, ok := validateWorkflowPlan(w, data)
		if !ok {
			return
		}
		if err := store.SaveWorkflowVersion(p.Digest, data); err != nil {
			writeError(w, http.StatusInternalServerError, CodeStoreError, err.Error())
			return
		}
		writeJSON(w, http.StatusCreated, map[string]string{"digest": p.Digest, "name": p.Name})
	})

	mux.HandleFunc("/v1/workflow-versions/", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet && r.Method != http.MethodDelete {
			writeError(w, http.StatusMethodNotAllowed, CodeMethodNotAllowed, "use GET or DELETE")
			return
		}
		digest := strings.TrimPrefix(r.URL.Path, "/v1/workflow-versions/")
		if digest == "" {
			writeError(w, http.StatusBadRequest, CodeInvalidJSON, "missing digest")
			return
		}
		if r.Method == http.MethodDelete {
			if err := store.RetireWorkflowVersion(digest); err != nil {
				if errors.Is(err, state.ErrWorkflowVersionPinned) {
					writeError(w, http.StatusConflict, CodeWorkflowVersionPinned, err.Error())
				} else if errors.Is(err, state.ErrWorkflowVersionCurrent) {
					writeError(w, http.StatusConflict, CodeWorkflowVersionCurrent, err.Error())
				} else {
					writeError(w, http.StatusNotFound, CodeNotFound, err.Error())
				}
				return
			}
			writeJSON(w, http.StatusOK, map[string]any{"digest": digest, "retired": true})
			return
		}
		raw, err := store.GetWorkflowVersion(digest)
		if err != nil {
			if errors.Is(err, state.ErrWorkflowVersionRetired) {
				writeError(w, http.StatusGone, CodeWorkflowVersionRetired, err.Error())
			} else {
				writeError(w, http.StatusNotFound, CodeNotFound, err.Error())
			}
			return
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write(raw)
	})

	registerNamedWorkflows(mux, store)

	mux.HandleFunc("/v1/outputs", func(w http.ResponseWriter, r *http.Request) { handleRunOutputs(w, r, store, "") })
	mux.HandleFunc("/v1/runs/preflight", func(w http.ResponseWriter, r *http.Request) {
		handlePreflightRun(w, r, store, runner)
	})

	mux.HandleFunc("/v1/runs", func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPost {
			handleCreateRun(w, r, runner, store)
			return
		}
		if r.Method != http.MethodGet {
			writeError(w, http.StatusMethodNotAllowed, CodeMethodNotAllowed, "use GET or POST")
			return
		}
		filter, err := discoveryFilter(r)
		if err != nil {
			writeError(w, 400, CodeInvalidJSON, err.Error())
			return
		}
		if filter.WorkspaceID != "" {
			if resolver, ok := runner.(interface{ ResolveRunWorkspaceID(string) (string, error) }); ok {
				id, err := resolver.ResolveRunWorkspaceID(filter.WorkspaceID)
				if err != nil {
					writeError(w, 400, "MUXLIO_WORKSPACE_UNAUTHORIZED", err.Error())
					return
				}
				filter.WorkspaceID = id
			}
		}
		if filter.CallerID != "" {
			caller := CallerFromRequest(r)
			if filter.CallerID == "me" {
				filter.CallerID = caller.ID
				if caller.ID == "" {
					writeError(w, 403, CodeUnauthorized, "caller scope requires an authenticated identity")
					return
				}
			}
			if filter.CallerID != caller.ID && !caller.IsAdmin {
				writeError(w, 403, CodeUnauthorized, "only an administrator may select another caller")
				return
			}
		}
		if r.URL.Query().Has("limit") {
			if index, ok := store.(state.RunIndexStore); ok {
				offset, limit := pageOptions(r)
				runs, total, counts, err := index.ListRunPage(offset, limit+1, r.URL.Query().Get("q"), r.URL.Query().Get("state"), r.URL.Query().Get("sort"), filter)
				if err != nil {
					writeError(w, 500, CodeStoreError, err.Error())
					return
				}
				page := pageResult(runs, offset, limit, "runs")
				page["total"] = total
				page["states"] = counts
				writeJSON(w, 200, page)
				return
			}
		}
		runs, err := store.ListRuns()
		if err != nil {
			writeError(w, http.StatusInternalServerError, CodeStoreError, err.Error())
			return
		}
		items := []*state.Run{}
		for _, run := range runs {
			if filter.Matches(run) && (r.URL.Query().Get("state") == "" || run.State == r.URL.Query().Get("state")) {
				items = append(items, run)
			}
		}
		writeJSON(w, http.StatusOK, map[string]any{"runs": items})
	})

	mux.HandleFunc("/v1/runs/", func(w http.ResponseWriter, r *http.Request) {
		// strip prefix and split path
		path := strings.TrimPrefix(r.URL.Path, "/v1/runs/")
		parts := strings.SplitN(path, "/", 3)
		runID := parts[0]
		if runID == "" {
			writeError(w, http.StatusBadRequest, CodeMissingRunID, "missing run id")
			return
		}

		if len(parts) == 2 && parts[1] == "summary" {
			handleRunOutcome(w, r, store, runID)
			return
		}

		if len(parts) == 2 && parts[1] == "start" && r.Method == http.MethodPost {
			handleStartRun(w, r, store, runner, runID)
			return
		}
		if len(parts) == 2 && parts[1] == "fork" && r.Method == http.MethodPost {
			handleForkRun(w, r, store, runner, runID)
			return
		}
		if len(parts) == 2 && parts[1] == "compare" && r.Method == http.MethodGet {
			handleCompareRuns(w, r, store, runID)
			return
		}
		if len(parts) == 2 && parts[1] == "sessions" {
			handleGetRunSessions(w, r, store, runID)
			return
		}
		if len(parts) == 2 && parts[1] == "protected-effects" {
			handleGetRunProtectedEffects(w, r, store, runID)
			return
		}
		if len(parts) == 3 && parts[1] == "sessions" && parts[2] == "reset" {
			handleResetRunSession(w, r, store, runID)
			return
		}
		if len(parts) == 3 && parts[1] == "sessions" {
			handleSessionInputs(w, r, store, runID, parts[2])
			return
		}

		if len(parts) >= 2 && parts[1] == "collections" {
			collectionPath := ""
			if len(parts) == 3 {
				collectionPath = parts[2]
			}
			handleRunCollection(w, r, store, runID, collectionPath)
			return
		}

		if len(parts) >= 2 && parts[1] == "input-requests" {
			handleInputRequests(w, r, store, runID, parts[2:])
			return
		}

		// POST /v1/runs/:id/signals/:name
		if len(parts) == 3 && parts[1] == "signals" {
			signalName := parts[2]
			if r.Method != http.MethodPost {
				writeError(w, http.StatusMethodNotAllowed, CodeMethodNotAllowed, "use POST")
				return
			}
			handleSendSignal(w, r, store, runID, signalName)
			return
		}

		// POST /v1/runs/:id/{pause,resume,cancel}
		if len(parts) == 2 && (parts[1] == "pause" || parts[1] == "resume" || parts[1] == "cancel" || parts[1] == "retry") {
			if r.Method != http.MethodPost {
				w.Header().Set("Allow", http.MethodPost)
				writeError(w, http.StatusMethodNotAllowed, CodeMethodNotAllowed, "use POST")
				return
			}
			controller, ok := runner.(runController)
			if !ok {
				writeError(w, http.StatusServiceUnavailable, CodeRunControlUnavailable, "run controls are unavailable")
				return
			}
			if err := controller.ControlRun(runID, parts[1]); err != nil {
				status := http.StatusConflict
				if strings.Contains(err.Error(), "not found") {
					status = http.StatusNotFound
				}
				writeError(w, status, CodeRunControlRejected, err.Error())
				return
			}
			writeJSON(w, http.StatusOK, map[string]any{"ok": true, "runId": runID, "action": parts[1]})
			return
		}

		// GET /v1/runs/:id/events, /events/stream, and /stream (SSE live stream)
		if len(parts) == 2 && parts[1] == "snapshots" {
			if r.Method != http.MethodGet {
				writeError(w, http.StatusMethodNotAllowed, CodeMethodNotAllowed, "use GET")
				return
			}
			if _, err := runHeader(store, runID); err != nil {
				writeError(w, http.StatusNotFound, CodeNotFound, "run not found")
				return
			}
			after, ok := nonNegativeEventSeq(w, r.URL.Query().Get("after"))
			if !ok {
				return
			}
			_, limit := pageOptions(r)
			var page []state.Event
			var err error
			if views, ok := store.(state.RunViewStore); ok {
				page, err = views.SnapshotPage(runID, r.URL.Query().Get("activationId"), r.URL.Query().Get("attemptId"), after, limit+1, r.URL.Query().Get("current") == "true")
			} else {
				err = fmt.Errorf("paged reads unavailable")
			}
			if err != nil {
				writeError(w, 500, CodeStoreError, err.Error())
				return
			}

			more := len(page) > limit
			if more {
				page = page[:limit]
			}
			next := after
			if len(page) > 0 {
				next = page[len(page)-1].Seq
			}
			writeJSON(w, http.StatusOK, map[string]any{"snapshots": page, "nextAfter": next, "hasMore": more})
			return
		}
		if len(parts) == 2 && parts[1] == "stream" {
			if r.Method != http.MethodGet {
				w.Header().Set("Allow", http.MethodGet)
				writeError(w, http.StatusMethodNotAllowed, CodeMethodNotAllowed, "use GET")
				return
			}
			handleStreamEvents(w, r, store, runID)
			return
		}
		if (len(parts) == 2 && parts[1] == "events") || (len(parts) == 3 && parts[1] == "events" && parts[2] == "stream") {
			if r.Method != http.MethodGet {
				w.Header().Set("Allow", http.MethodGet)
				writeError(w, http.StatusMethodNotAllowed, CodeMethodNotAllowed, "use GET")
				return
			}
			if len(parts) == 3 {
				handleStreamEvents(w, r, store, runID)
				return
			}
			handleGetEvents(w, r, store, runID)
			return
		}
		if len(parts) == 2 && parts[1] == "outputs" {
			handleRunOutputs(w, r, store, runID)
			return
		}
		if len(parts) == 3 && parts[1] == "activations" && r.Method == http.MethodGet {
			a, err := store.GetActivation(parts[2])
			if err != nil || a.RunID != runID {
				writeError(w, 404, CodeNotFound, "activation not found")
				return
			}
			writeJSON(w, 200, a)
			return
		}
		if len(parts) == 2 && parts[1] == "activations" {
			if r.Method != http.MethodGet {
				writeError(w, http.StatusMethodNotAllowed, CodeMethodNotAllowed, "use GET")
				return
			}
			handleGetActivations(w, store, runID)
			return
		}
		if len(parts) == 3 && parts[1] == "attempts" && strings.HasSuffix(parts[2], "/resolve") {
			if r.Method != http.MethodPost {
				writeError(w, http.StatusMethodNotAllowed, CodeMethodNotAllowed, "use POST")
				return
			}
			var resolution state.AttemptResolution
			decoder := json.NewDecoder(r.Body)
			decoder.UseNumber()
			if err := decoder.Decode(&resolution); err != nil {
				writeError(w, http.StatusBadRequest, "MUXLIO_BAD_RESOLUTION", err.Error())
				return
			}
			attemptID := strings.TrimSuffix(parts[2], "/resolve")
			if err := resolution.Validate(); err != nil {
				writeError(w, http.StatusConflict, "MUXLIO_RECONCILIATION_REQUIRED", err.Error())
				return
			}
			if resolution.Outcome == "completed" {
				if err := validateCompletedResolution(r.Context(), store, artifactDriver, runID, attemptID, resolution); err != nil {
					writeError(w, http.StatusBadRequest, "MUXLIO_BAD_RESOLUTION", err.Error())
					return
				}
			}
			if err := store.ResolveExecutionAttempt(runID, attemptID, resolution); err != nil {
				writeError(w, http.StatusConflict, "MUXLIO_RECONCILIATION_REQUIRED", err.Error())
				return
			}
			writeJSON(w, http.StatusOK, map[string]any{"resolved": true})
			return
		}
		if len(parts) == 3 && parts[1] == "attempts" && r.Method == http.MethodGet {
			views, ok := store.(state.RunViewStore)
			if !ok {
				writeError(w, 503, CodeStoreError, "paged reads unavailable")
				return
			}
			a, err := views.GetAttempt(runID, parts[2])
			if err != nil {
				writeError(w, 404, CodeNotFound, "attempt not found")
				return
			}
			writeJSON(w, 200, a)
			return
		}
		if len(parts) == 2 && parts[1] == "attempts" {
			if r.Method != http.MethodGet {
				writeError(w, http.StatusMethodNotAllowed, CodeMethodNotAllowed, "use GET")
				return
			}
			handleGetAttempts(w, r, store, runID)
			return
		}
		if len(parts) == 2 && parts[1] == "graph" {
			if r.Method != http.MethodGet {
				writeError(w, http.StatusMethodNotAllowed, CodeMethodNotAllowed, "use GET")
				return
			}
			handleGetGraph(w, r, store, runID)
			return
		}
		if len(parts) == 2 && parts[1] == "logs" {
			if r.Method != http.MethodGet {
				writeError(w, http.StatusMethodNotAllowed, CodeMethodNotAllowed, "use GET")
				return
			}
			handleGetLogs(w, r, store, runID)
			return
		}

		// GET /v1/runs/:id
		if len(parts) == 1 {
			if r.Method != http.MethodGet {
				writeError(w, http.StatusMethodNotAllowed, CodeMethodNotAllowed, "use GET")
				return
			}
			handleGetRun(w, r, store, runID)
			return
		}

		writeError(w, http.StatusNotFound, CodeNotFound, fmt.Sprintf("unknown path /v1/runs/%s", path))
	})

	mux.HandleFunc("/v1/workers", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet {
			writeError(w, http.StatusMethodNotAllowed, CodeMethodNotAllowed, "use GET")
			return
		}
		runs, err := store.ListRuns()
		if err != nil {
			writeError(w, http.StatusInternalServerError, CodeStoreError, err.Error())
			return
		}
		assignments := make([]state.Assignment, 0)
		for _, run := range runs {
			runAssignments, err := store.ListAssignments(run.ID)
			if err != nil {
				writeError(w, http.StatusInternalServerError, CodeStoreError, err.Error())
				return
			}
			for _, assignment := range runAssignments {
				if assignment.State == "active" {
					assignments = append(assignments, assignment)
				}
			}
		}
		registered := make([]state.Worker, 0)
		if registry, ok := store.(workerRegistry); ok {
			since := time.Now().Add(-WorkerHeartbeatWindow)
			if r.URL.Query().Get("includeStale") == "true" {
				since = time.Time{}
			}
			registered, err = registry.ListWorkers(since)
			if err != nil {
				writeError(w, http.StatusInternalServerError, CodeStoreError, err.Error())
				return
			}
			if registered == nil {
				registered = []state.Worker{}
			}
		}
		response := map[string]any{"workers": assignments, "registeredWorkers": registered, "heartbeatWindowSeconds": WorkerHeartbeatWindow.Seconds(), "serverTime": time.Now().UTC()}
		if provider, ok := runner.(interface{ Coordinator() *Coordinator }); ok && provider.Coordinator() != nil {
			response["receiptOutboxes"] = provider.Coordinator().receiptOutboxSnapshot()
		}
		writeJSON(w, http.StatusOK, response)
	})

	return storeBoundRouter{Handler: mux, store: store}
}

type workerRegistry interface {
	ListWorkers(time.Time) ([]state.Worker, error)
}

func handleGetAttempts(w http.ResponseWriter, r *http.Request, store state.Store, runID string) {
	if _, err := runHeader(store, runID); err != nil {
		writeError(w, http.StatusNotFound, CodeNotFound, err.Error())
		return
	}
	activationID := r.URL.Query().Get("activationId")
	if activationID != "" {
		a, err := store.GetActivation(activationID)
		if err != nil || a.RunID != runID {
			writeError(w, http.StatusNotFound, CodeNotFound, fmt.Sprintf("activation %q not found for run %q", activationID, runID))
			return
		}
	}
	var attempts []state.ExecutionAttempt
	var err error
	offset, limit := pageOptions(r)
	paged := r.URL.Query().Has("limit")
	if views, ok := store.(state.RunViewStore); ok && paged {
		attempts, err = views.ListExecutionAttemptPage(runID, activationID, offset, limit+1, r.URL.Query().Get("details") != "false")
	} else {
		attempts, err = store.ListExecutionAttempts(runID, activationID)
		if paged {
			attempts = pageWindow(attempts, offset, limit)
		}
	}
	if err != nil {
		writeError(w, http.StatusInternalServerError, CodeStoreError, err.Error())
		return
	}
	if paged {
		writeJSON(w, 200, pageResult(attempts, offset, limit, "attempts"))
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"attempts": attempts})
}

func handleCreateRun(w http.ResponseWriter, r *http.Request, runner Runner, store state.Store) {
	var request struct {
		OriginLabel        string          `json:"originLabel,omitempty"`
		WorkspaceID        string          `json:"workspaceId,omitempty"`
		EnvironmentProfile string          `json:"environmentProfile,omitempty"`
		Plan               *plan.Plan      `json:"plan"`
		PlanDigest         string          `json:"planDigest,omitempty"`
		WorkflowID         string          `json:"workflowId,omitempty"`
		Input              json.RawMessage `json:"input"`
	}
	decoder := json.NewDecoder(r.Body)
	if err := decoder.Decode(&request); err != nil {
		writeError(w, http.StatusBadRequest, CodeInvalidJSON, err.Error())
		return
	}
	var extra any
	if err := decoder.Decode(&extra); err != io.EOF {
		writeError(w, http.StatusBadRequest, CodeInvalidJSON, "request body must contain one JSON object")
		return
	}
	hasInlinePlan := request.Plan != nil
	resolvedPlan, registered, resolvedDigest, ok := resolveSubmittedPlanSelector(w, store, request.Plan, request.PlanDigest, request.WorkflowID)
	if !ok {
		return
	}
	request.Plan = resolvedPlan
	// Match preflight and MCP submission defaults on every submission path.
	if len(request.Input) == 0 {
		request.Input = json.RawMessage(`{}`)
	}
	if errs := plan.Validate(request.Plan); plan.HasErrors(errs) {
		writeValidationErrors(w, plan.ErrorsOnly(errs))
		return
	}
	if err := plan.ValidateInput(request.Plan, request.Input); err != nil {
		writeError(w, http.StatusBadRequest, string(plan.InputValidationFailed), err.Error())
		return
	}
	submissionMeta, ok := authorizeSubmissionRequest(
		w, CallerFromRequest(r), runner, request.Plan, hasInlinePlan,
		resolvedDigest, request.WorkflowID, request.WorkspaceID, request.EnvironmentProfile, request.OriginLabel,
	)
	if !ok {
		return
	}
	if submissionMeta.EnvironmentProfile != "" {
		if coord := coordinatorFromRunner(runner); coord != nil {
			prof, exists := coord.EnvironmentProfiles[submissionMeta.EnvironmentProfile]
			if !exists {
				writeError(w, http.StatusBadRequest, CodeBadRequest, fmt.Sprintf("environment profile %q is not configured", submissionMeta.EnvironmentProfile))
				return
			}
			if vErr := prof.Validate(submissionMeta.EnvironmentProfile); vErr != nil {
				writeError(w, http.StatusBadRequest, CodeBadRequest, vErr.Error())
				return
			}
			effectiveWS := request.WorkspaceID
			if effectiveWS == "" {
				effectiveWS = request.Plan.WorkspaceID
			}
			if effectiveWS == "" && !prof.PermitsSourceMode("empty") {
				writeError(w, http.StatusBadRequest, CodeBadRequest, fmt.Sprintf("environment profile %q requires an authorized workspaceId", submissionMeta.EnvironmentProfile))
				return
			}
			if effectiveWS != "" && !prof.PermitsSourceMode("snapshot") && !prof.PermitsSourceMode("clone") {
				writeError(w, http.StatusBadRequest, CodeBadRequest, fmt.Sprintf("environment profile %q only permits empty sandbox workspaces", submissionMeta.EnvironmentProfile))
				return
			}
		}
	}
	if runner == nil {
		writeError(w, http.StatusInternalServerError, CodeRunnerUnavailable, "run execution is unavailable")
		return
	}

	idempotencyKey := strings.TrimSpace(r.Header.Get("Idempotency-Key"))
	// Separate authenticated callers as well as authorized workspaces.
	if caller := CallerFromRequest(r); caller.ID != "" && idempotencyKey != "" {
		scope, _ := json.Marshal([]string{caller.ID, idempotencyKey})
		idempotencyKey = fmt.Sprintf("sha256:%x", sha256.Sum256(scope))
	}

	var runID string
	var duplicate bool
	var err error
	submitted, supportsSubmission := runner.(submittedRunner)
	switch {
	case supportsSubmission:
		runID, duplicate, err = submitted.CreateSubmittedRun(request.Plan, registered, request.Input, request.WorkspaceID, idempotencyKey, submissionMeta)
	case registered != nil:
		rr, ok := runner.(registeredRunner)
		if !ok {
			writeError(w, http.StatusServiceUnavailable, CodeRunnerUnavailable, "runner does not support registered workflow submission")
			return
		}
		runID, duplicate, err = rr.CreateRegisteredRun(registered, request.Input, request.WorkspaceID, idempotencyKey)
	case idempotencyKey != "":
		ir, ok := runner.(idempotentRunner)
		if !ok {
			writeError(w, http.StatusServiceUnavailable, CodeRunnerUnavailable, "runner does not support idempotent submission")
			return
		}
		if err := request.Plan.VerifyDigest(); err != nil {
			writeError(w, http.StatusBadRequest, CodeInvalidJSON, err.Error())
			return
		}
		if _, err = request.Plan.ComputeDigest(); err != nil {
			writeError(w, http.StatusBadRequest, CodeInvalidJSON, "computing plan digest: "+err.Error())
			return
		}
		runID, duplicate, err = ir.CreateIdempotentRun(request.Plan, request.Input, request.WorkspaceID, idempotencyKey)
	case request.WorkspaceID != "":
		targeted, ok := runner.(interface {
			CreateWorkspacePlanRun(*plan.Plan, json.RawMessage, string) (string, error)
		})
		if !ok {
			writeError(w, 400, "MUXLIO_WORKSPACE_UNAUTHORIZED", "runner does not support workspace selection")
			return
		}
		runID, err = targeted.CreateWorkspacePlanRun(request.Plan, request.Input, request.WorkspaceID)
	default:
		if planRunner, ok := runner.(planRunner); ok {
			runID, err = planRunner.CreatePlanRun(request.Plan, request.Input)
		} else {
			runID, err = runner.CreateRun(request.Input)
		}
	}
	if err != nil {
		if errors.Is(err, state.ErrIdempotencyKeyConflict) {
			writeError(w, http.StatusConflict, CodeIdempotencyKeyConflict, err.Error())
			return
		}
		if e, ok := err.(interface{ ProtocolError() (int, string, string) }); ok {
			status, code, message := e.ProtocolError()
			writeError(w, status, code, message)
			return
		}
		writeError(w, http.StatusInternalServerError, CodeRunError, err.Error())
		return
	}
	if duplicate {
		response := map[string]string{"runId": runID}
		if run, err := runHeader(store, runID); err == nil {
			response["state"] = run.State
		}
		writeJSON(w, http.StatusOK, response)
		return
	}
	go func() { _ = runner.Run(runID) }()
	writeJSON(w, http.StatusCreated, map[string]string{"runId": runID, "state": plan.RunRunning})
}

func handleGetRun(w http.ResponseWriter, r *http.Request, store state.Store, runID string) {
	var run *state.Run
	var err error
	if views, ok := store.(state.RunViewStore); ok && r.URL.Query().Get("summary") == "true" {
		run, err = views.GetRunHeader(runID)
	} else {
		run, err = store.GetRun(runID)
	}
	if err != nil {
		writeError(w, http.StatusNotFound, CodeNotFound, err.Error())
		return
	}
	if r.URL.Query().Get("summary") == "true" {
		handleRunSummary(w, r, store, run)
		return
	}
	attempts, err := store.ListExecutionAttempts(runID, "")
	if err != nil {
		writeError(w, http.StatusInternalServerError, CodeStoreError, err.Error())
		return
	}
	safe := *run
	safe.Error = diagnostic.Redact(safe.Error)
	accountingSummary, summaryErr := state.SummarizeAccounting(attempts)
	if summaryErr != nil {
		writeError(w, http.StatusInternalServerError, CodeStoreError, "accounting summary unavailable")
		return
	}
	writeJSON(w, http.StatusOK, struct {
		*state.Run
		Diagnostics []diagnostic.Diagnostic `json:"diagnostics,omitempty"`
		Accounting  any                     `json:"accounting"`
	}{&safe, state.AttemptDiagnostics(attempts), accountingSummary})
}

func handleGetEvents(w http.ResponseWriter, r *http.Request, store state.Store, runID string) {
	after := 0
	if v := r.URL.Query().Get("after"); v != "" {
		var ok bool
		after, ok = nonNegativeEventSeq(w, v)
		if !ok {
			return
		}
	}
	limit := 100
	if v := r.URL.Query().Get("limit"); v != "" {
		if n, err := strconv.Atoi(v); err == nil && n > 0 {
			limit = min(n, maxEventPage)
		}
	}
	if _, err := runHeader(store, runID); err != nil {
		writeError(w, http.StatusNotFound, CodeNotFound, err.Error())
		return
	}
	var events []state.Event
	var err error
	subjectID := r.URL.Query().Get("subjectId")
	if subjectID == "" && r.URL.Query().Get("order") == "desc" {
		views, ok := store.(state.RunViewStore)
		if !ok {
			writeError(w, 503, CodeStoreError, "paged reads unavailable")
			return
		}
		_, limit = pageOptions(r)
		before := 0
		if v := r.URL.Query().Get("before"); v != "" {
			var ok bool
			before, ok = nonNegativeEventSeq(w, v)
			if !ok {
				return
			}
		}
		events, err = views.EventsBefore(runID, before, limit+1)
		if err != nil {
			writeError(w, 500, CodeStoreError, err.Error())
			return
		}
		more := len(events) > limit
		if more {
			events = events[:limit]
		}
		next := before
		if len(events) > 0 {
			next = events[len(events)-1].Seq
		}
		writeJSON(w, 200, map[string]any{"events": events, "nextBefore": next, "hasMore": more, "limit": limit})
		return
	}
	if subjectID != "" {
		views, ok := store.(interface {
			GetSubjectEvents(string, string, int, int) ([]state.Event, error)
		})
		if !ok {
			writeError(w, 503, CodeStoreError, "subject event reads unavailable")
			return
		}
		events, err = views.GetSubjectEvents(runID, subjectID, after, limit+1)
	} else if views, ok := store.(state.RunViewStore); ok && r.URL.Query().Get("tail") == "true" {
		events, err = views.RecentEvents(runID, limit)
	} else {
		events, err = store.GetEvents(runID, after, limit+1)
	}
	if err != nil {
		writeError(w, http.StatusInternalServerError, CodeStoreError, err.Error())
		return
	}
	hasMore := len(events) > limit
	if hasMore {
		events = events[:limit]
	}
	nextAfter := after
	if len(events) > 0 {
		nextAfter = events[len(events)-1].Seq
	}
	writeJSON(w, http.StatusOK, map[string]any{"events": events, "after": after, "limit": limit, "nextAfter": nextAfter, "hasMore": hasMore})
}

func handleStreamEvents(w http.ResponseWriter, r *http.Request, store state.Store, runID string) {
	if _, err := runHeader(store, runID); err != nil {
		writeError(w, http.StatusNotFound, CodeNotFound, err.Error())
		return
	}
	cursor := r.URL.Query().Get("after")
	if cursor == "" {
		cursor = r.Header.Get("Last-Event-ID")
	}
	after, ok := nonNegativeEventSeq(w, cursor)
	if !ok {
		return
	}
	flusher, ok := w.(http.Flusher)
	if !ok {
		writeError(w, http.StatusInternalServerError, CodeStreamUnsupported, "streaming responses are unavailable")
		return
	}
	responseController := http.NewResponseController(w)
	setWriteDeadline := func() { _ = responseController.SetWriteDeadline(time.Now().Add(10 * time.Second)) }
	setWriteDeadline()
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache, no-transform")
	w.Header().Set("X-Accel-Buffering", "no")
	w.WriteHeader(http.StatusOK)
	flusher.Flush()
	ticker := time.NewTicker(500 * time.Millisecond)
	defer ticker.Stop()
	for {
		events, err := store.GetEvents(runID, after, 100)
		if err != nil {
			return
		}
		for _, event := range events {
			payload, err := json.Marshal(event)
			if err != nil {
				return
			}
			if _, err := fmt.Fprintf(w, "id: %d\nevent: %s\ndata: %s\n\n", event.Seq, event.Type, payload); err != nil {
				return
			}
			after = event.Seq
		}
		flusher.Flush()
		setWriteDeadline()
		if len(events) == 100 {
			continue
		}
		run, err := runHeader(store, runID)
		if err != nil || isTerminalRun(run.State) {
			return
		}
		select {
		case <-r.Context().Done():
			return
		case <-ticker.C:
			if len(events) == 0 {
				if _, err := io.WriteString(w, ": keepalive\n\n"); err != nil {
					return
				}
				flusher.Flush()
				setWriteDeadline()
			}
		}
	}
}

func isTerminalRun(state string) bool {
	return state == plan.RunSucceeded || state == plan.RunFailed || state == plan.RunCancelled
}

func handleGetActivations(w http.ResponseWriter, store state.Store, runID string) {
	if _, err := runHeader(store, runID); err != nil {
		writeError(w, http.StatusNotFound, CodeNotFound, err.Error())
		return
	}
	activations, err := store.ListActivations(runID)
	if err != nil {
		writeError(w, http.StatusInternalServerError, CodeStoreError, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"activations": activations})
}

func handleGetGraph(w http.ResponseWriter, r *http.Request, store state.Store, runID string) {
	if _, err := runHeader(store, runID); err != nil {
		writeError(w, http.StatusNotFound, CodeNotFound, err.Error())
		return
	}
	var activations []state.Activation
	var err error
	offset, limit := pageOptions(r)
	paged := r.URL.Query().Has("limit")
	if views, ok := store.(state.RunViewStore); ok && paged {
		if r.URL.Query().Get("focus") == "true" {
			offset, err = views.ActiveActivationOffset(runID, limit)
		}
		if err == nil {
			activations, err = views.ListActivationPage(runID, offset, limit+1, false)
		}
	} else {
		if views, ok := store.(state.RunViewStore); ok {
			activations, err = views.ListActivationPage(runID, 0, -1, false)
		} else {
			activations, err = store.ListActivations(runID)
		}
		if paged {
			activations = pageWindow(activations, offset, limit)
		}
	}
	var response map[string]any
	if paged {
		response = pageResult(activations, offset, limit, "activations")
		activations = response["activations"].([]state.Activation)
	}
	if err != nil {
		writeError(w, http.StatusInternalServerError, CodeStoreError, err.Error())
		return
	}
	type scope struct {
		Path []string `json:"path"`
	}
	scopes := make([]scope, 0)
	seen := map[string]bool{}
	for _, a := range activations {
		for i := 1; i <= len(a.ScopePath); i++ {
			path := append([]string(nil), a.ScopePath[:i]...)
			key, _ := json.Marshal(path)
			if !seen[string(key)] {
				seen[string(key)] = true
				scopes = append(scopes, scope{Path: path})
			}
		}
	}
	if !paged {
		response = map[string]any{"activations": activations}
	}
	response["scopes"] = scopes
	writeJSON(w, http.StatusOK, response)
}

func handleGetLogs(w http.ResponseWriter, r *http.Request, store state.Store, runID string) {
	if _, err := runHeader(store, runID); err != nil {
		writeError(w, http.StatusNotFound, CodeNotFound, err.Error())
		return
	}
	activationID := r.URL.Query().Get("activationId")
	if activationID != "" {
		a, err := store.GetActivation(activationID)
		if err != nil || a.RunID != runID {
			writeError(w, http.StatusNotFound, CodeNotFound, fmt.Sprintf("activation %q not found for run %q", activationID, runID))
			return
		}
	}
	var logs []state.LogChunk
	var err error
	offset, limit := pageOptions(r)
	paged := r.URL.Query().Has("limit")
	attemptID := r.URL.Query().Get("attemptId")
	current := r.URL.Query().Get("current") == "true"
	if attemptID != "" || current {
		views, ok := store.(interface {
			GetAttemptLogPage(string, string, string, bool, int, int) ([]state.LogChunk, error)
		})
		if !ok {
			writeError(w, http.StatusServiceUnavailable, CodeStoreError, "attempt log views unavailable")
			return
		}
		count := -1
		if paged {
			count = limit + 1
		}
		logs, err = views.GetAttemptLogPage(runID, activationID, attemptID, current, offset, count)
	} else if views, ok := store.(state.RunViewStore); ok && paged {
		logs, err = views.GetLogChunkPage(runID, activationID, offset, limit+1)
	} else {
		logs, err = store.GetLogChunks(runID, activationID)
		if paged {
			logs = pageWindow(logs, offset, limit)
		}
	}
	if err != nil {
		writeError(w, http.StatusInternalServerError, CodeStoreError, err.Error())
		return
	}
	if paged {
		writeJSON(w, 200, pageResult(logs, offset, limit, "logs"))
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"logs": logs})
}

func handleSendSignal(w http.ResponseWriter, r *http.Request, store state.Store, runID, name string) {
	var payload map[string]any
	if r.Body != nil {
		dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, 4<<20))
		if err := dec.Decode(&payload); err != nil && err != io.EOF {
			writeError(w, http.StatusBadRequest, CodeInvalidJSON, "signal payload must be a JSON object")
			return
		}
		var extra any
		if err := dec.Decode(&extra); err != io.EOF {
			writeError(w, http.StatusBadRequest, CodeInvalidJSON, "expected one JSON object")
			return
		}
	}
	ikey := strings.TrimSpace(r.Header.Get("Idempotency-Key"))
	if err := store.SendSignal(runID, name, payload, ikey); err != nil {
		writeError(w, http.StatusInternalServerError, CodeStoreError, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "runId": runID, "signal": name})
}

func writeJSON(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	if code >= 400 {
		b, _ := diagnostic.JSON(v)
		_, _ = w.Write(b)
	} else {
		_ = json.NewEncoder(w).Encode(v)
	}
}

// writeError writes a structured APIError envelope. errCode must be one of
// the MUXLIO_* constants defined in errors.go; the fix is looked up
// automatically and may be overridden by callers that pass additional details.
func writeError(w http.ResponseWriter, httpStatus int, errCode, message string) {
	d := diagnostic.New(errCode, "request", message, codeFix[errCode])
	env := APIError{ID: d.ID, Severity: "error", Phase: "request", Code: errCode, Message: message, Fix: codeFix[errCode]}
	writeJSON(w, httpStatus, env)
}

// writeValidationErrors writes a 422 response whose details[] array contains
// one ErrorDetail per plan validation error.
func writeValidationErrors(w http.ResponseWriter, errs []plan.ValidationError) {
	details := errs
	env := APIError{
		ID:       diagnostic.New(CodeValidationError, "plan", "", "").ID,
		Severity: "error", Phase: "plan",
		Code:    CodeValidationError,
		Message: fmt.Sprintf("plan has %d validation error(s)", len(errs)),
		Fix:     codeFix[CodeValidationError],
		Details: details,
	}
	writeJSON(w, http.StatusUnprocessableEntity, env)
}

type submittedRunner interface {
	CreateSubmittedRun(*plan.Plan, []byte, json.RawMessage, string, string, state.SubmissionMetadata) (string, bool, error)
}

func discoveryFilter(r *http.Request) (state.RunFilter, error) {
	q := r.URL.Query()
	f := state.RunFilter{WorkspaceID: q.Get("workspaceId"), PlanDigest: q.Get("planDigest"), CallerID: q.Get("callerId")}
	for _, field := range []struct {
		name   string
		target *time.Time
	}{{"createdAfter", &f.CreatedAfter}, {"createdBefore", &f.CreatedBefore}} {
		if q.Has(field.name) {
			value, err := time.Parse(time.RFC3339Nano, q.Get(field.name))
			if err != nil {
				return f, fmt.Errorf("%s must be an RFC3339 timestamp", field.name)
			}
			*field.target = value
		}
	}
	if !f.CreatedAfter.IsZero() && !f.CreatedBefore.IsZero() && !f.CreatedAfter.Before(f.CreatedBefore) {
		return f, fmt.Errorf("createdAfter must precede createdBefore")
	}
	return f, nil
}

func validateCompletedResolution(ctx context.Context, store state.Store, driver artifacts.Driver, runID, attemptID string, resolution state.AttemptResolution) error {
	if resolution.Result == nil {
		return fmt.Errorf("completed resolution requires a successful result")
	}
	run, err := store.GetRun(runID)
	if err != nil {
		return err
	}
	if len(run.PlanJSON) == 0 {
		return nil
	}
	var p plan.Plan
	if err := json.Unmarshal(run.PlanJSON, &p); err != nil {
		return err
	}
	attempts, err := store.ListExecutionAttempts(runID, "")
	if err != nil {
		return err
	}
	var actID string
	for _, a := range attempts {
		if a.ID == attemptID {
			actID = a.ActivationID
			break
		}
	}
	if actID == "" {
		return nil
	}
	act, err := store.GetActivation(actID)
	if err != nil {
		return err
	}
	node := plan.ActivationNode(&p, *act)
	if node == nil || node.Kind != plan.KindExecute {
		return fmt.Errorf("attempt has no pinned execution declaration")
	}
	if err := plan.ValidateExecuteOutputs(node.Outputs, resolution.Result.Outputs); err != nil {
		return err
	}
	for port, decl := range node.Outputs {
		if decl.Path == "" {
			continue
		}
		val, ok := resolution.Result.Outputs[port]
		if !ok {
			return fmt.Errorf("completed resolution missing artifact port %q", port)
		}
		raw, err := json.Marshal(val)
		if err != nil {
			return fmt.Errorf("invalid artifact reference for port %q: %w", port, err)
		}
		var ref struct {
			Digest string `json:"digest"`
			Size   *int64 `json:"size"`
			Mime   string `json:"mime"`
		}
		if json.Unmarshal(raw, &ref) != nil || ref.Digest == "" || ref.Size == nil || driver == nil {
			return fmt.Errorf("artifact port %q requires a stored artifact reference", port)
		}
		reader, stored, err := driver.GetStream(ctx, ref.Digest)
		if err != nil {
			return fmt.Errorf("artifact port %q: %w", port, err)
		}
		reader.Close()
		if *ref.Size != stored.Size || (decl.Mime != "" && ref.Mime != decl.Mime) {
			return fmt.Errorf("artifact port %q has incompatible size or media type", port)
		}
	}
	return nil
}
