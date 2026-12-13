package api

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"sync"
	"time"

	"github.com/muxlio/muxlio-adapters/contract"
	"github.com/muxlio/muxlio-core/internal/artifacts"
	"github.com/muxlio/muxlio-core/internal/coordinatorlog"
	"github.com/muxlio/muxlio-core/internal/diagnostic"
	"github.com/muxlio/muxlio-core/internal/environments"
	"github.com/muxlio/muxlio-core/internal/state"
	"github.com/muxlio/muxlio-core/internal/subsystemhealth"
	"github.com/muxlio/muxlio-core/internal/telemetry"
	"github.com/muxlio/muxlio-core/internal/workers"
)

// WorkerHeartbeatWindow is how long after last_seen a worker is considered live.
const WorkerHeartbeatWindow = 90 * time.Second

// dispatchStore is implemented by durable stores that support worker polling.
type dispatchStore interface {
	state.SessionQueueStore
	GetRun(string) (*state.Run, error)
	AssignmentRequest(string) ([]byte, error)
	CancelAttemptWork(string) error
	FenceLostAttempt(string, int64, []byte) error
	ExpireExecutingAttempt(string, time.Time) (bool, error)
	ExpireQueuedAttempt(string, time.Time) (bool, error)
	RegisterWorker(state.Worker) error
	ListWorkers(time.Time) ([]state.Worker, error)
	EnqueueDispatch(state.Dispatch) error
	ClaimDispatchForEpoch(string, time.Time, int64) (*state.Dispatch, int64, error)
	CompleteWorkerAssignment(state.Assignment, string, time.Time, ...[]byte) (bool, error)
	ListAssignments(string) ([]state.Assignment, error)
	ReconcileUncertainDispatch(string) error
	StartCoordinator() (int64, error)
	RenewWorkerLeases(string, []state.AssignmentLease, time.Time, time.Time) error
	RecoverWorkerLeases() error
	AppendWorkerLogChunk(state.Assignment, state.LogChunk) (bool, error)
	RecordWorkerAccountingSnapshot(state.Assignment, contract.Accounting) (bool, error)
	WorkerResult(string) ([]byte, error)
	LookupWorkerAssignment(string, string) (*state.Assignment, error)
	RecordFencedWorkerCompletion(state.Assignment, string, []byte, bool) error
	RecordWorkerExecutionDuration(state.Assignment, int64) error
	WorkerDiagnostic(string) ([]byte, error)
}

// Coordinator implements the worker protocol over durable worker and dispatch state.
type Coordinator struct {
	completionMu sync.Mutex
	// Serialize registration with heartbeat snapshots so a late heartbeat cannot
	// restore a replaced process identity or overwrite its capacity.
	workerMu          sync.Mutex
	draining          bool
	StorageAvailable  func() bool
	receiptOutboxes   map[string]subsystemhealth.SubsystemReading
	dynamicWsMu       sync.RWMutex
	dynamicWorkspaces workers.WorkspaceRegistry
	// workspaces is the configured (base) registry. It is guarded by
	// dynamicWsMu together with dynamicWorkspaces; external callers must
	// use SetWorkspaces / WorkspaceRegistrySnapshot, never the field.
	workspaces           workers.WorkspaceRegistry
	EnvironmentProfiles  map[string]environments.RuntimeProfile
	EnvironmentManager   *environments.Manager
	ProtectedProfiles    map[string]workers.ProtectedProfile
	LiveAuthorityChecker func(string, *state.ExecutionAuthority) (*state.ExecutionAuthority, string, error)
	Context              context.Context
	store                dispatchStore
	Artifacts            artifacts.Driver
	lease                time.Duration
	heartbeat            time.Duration
	epoch                int64
	initErr              error
}

func NewCoordinator(store state.Store) *Coordinator {
	d, _ := store.(dispatchStore)
	c := &Coordinator{store: d, lease: 30 * time.Second, heartbeat: WorkerHeartbeatWindow}
	if d != nil {
		c.epoch, c.initErr = d.StartCoordinator()
	}
	return c
}

// InitializationError reports a failure to establish the coordinator epoch.
func (c *Coordinator) InitializationError() error { return c.initErr }

func (c *Coordinator) enrollmentStore() state.WorkerEnrollmentStore {
	if c == nil || c.store == nil {
		return nil
	}
	es, _ := c.store.(state.WorkerEnrollmentStore)
	return es
}

type workerRevokedProtocolError struct{}

func (workerRevokedProtocolError) Error() string { return "worker identity has been revoked" }
func (workerRevokedProtocolError) ProtocolError() (int, string, string) {
	return http.StatusUnauthorized, CodeWorkerRevoked, "worker identity has been revoked"
}

func (c *Coordinator) Register(req WorkerRegistration) (WorkerRegistrationResult, error) {
	c.workerMu.Lock()
	defer c.workerMu.Unlock()
	if c.store == nil {
		return WorkerRegistrationResult{}, errors.New("worker dispatch storage unavailable")
	}
	if c.initErr != nil {
		return WorkerRegistrationResult{}, c.initErr
	}
	caps := make([]state.WorkerCapability, 0, len(req.Capabilities))
	for _, capability := range req.Capabilities {
		if capability.Contract != nil {
			if err := capability.Contract.Check(capability.Name, capability.Version, "", nil); err != nil {
				return WorkerRegistrationResult{}, err
			}
			if capability.Version == "" {
				capability.Version = capability.Contract.ExecutorVersion
			}
		}
		caps = append(caps, state.WorkerCapability{Name: capability.Name, Version: capability.Version, Contract: capability.Contract, Readiness: capability.Readiness})
	}
	w := state.Worker{ID: req.WorkerID, InstanceID: req.InstanceID, Capacity: req.Capacity, Capabilities: caps, Labels: req.Labels, LastSeen: time.Now()}
	if req.authority != nil {
		state.ConstrainWorkerByAuthority(&w, req.authority)
	}
	if err := c.store.RegisterWorker(w); err != nil {
		if errors.Is(err, state.ErrEnrollmentRevoked) {
			return WorkerRegistrationResult{}, workerRevokedProtocolError{}
		}
		return WorkerRegistrationResult{}, err
	}
	delete(c.receiptOutboxes, req.WorkerID)
	return WorkerRegistrationResult{CoordinatorEpoch: c.epoch, HeartbeatSeconds: 10}, nil
}

func (c *Coordinator) Heartbeat(workerID string, req WorkerHeartbeat) (WorkerHeartbeatResult, error) {
	c.workerMu.Lock()
	defer c.workerMu.Unlock()
	if c.store == nil {
		return WorkerHeartbeatResult{}, errors.New("worker dispatch storage unavailable")
	}
	if c.initErr != nil {
		return WorkerHeartbeatResult{}, c.initErr
	}
	workers, err := c.store.ListWorkers(time.Now().Add(-c.heartbeat))
	if err != nil {
		return WorkerHeartbeatResult{}, err
	}
	for _, w := range workers {
		if w.ID == workerID {
			if w.InstanceID != req.InstanceID {
				return WorkerHeartbeatResult{}, workerInstanceMismatchError{}
			}
			if req.Capacity != nil {
				if *req.Capacity < 0 {
					return WorkerHeartbeatResult{}, errors.New("capacity must be non-negative")
				}
				w.Capacity = *req.Capacity
			}
			if req.authority != nil {
				state.ConstrainWorkerByAuthority(&w, req.authority)
			} else if w.Authority != nil {
				state.ConstrainWorkerByAuthority(&w, w.Authority)
			}
			w.Draining = req.Draining
			w.LastSeen = time.Now()
			if err := c.store.RenewWorkerLeases(workerID, req.Leases, w.LastSeen, w.LastSeen.Add(c.lease)); err != nil {
				return WorkerHeartbeatResult{}, err
			}
			if err = c.store.RegisterWorker(w); err != nil {
				if errors.Is(err, state.ErrEnrollmentRevoked) {
					return WorkerHeartbeatResult{}, workerRevokedProtocolError{}
				}
				return WorkerHeartbeatResult{}, err
			}
			if err := c.acknowledgeLiveInputs(workerID, req.InputReceipts); err != nil {
				return WorkerHeartbeatResult{}, err
			}
			commands, err := c.heartbeatCommands(workerID, req.Active, req.Leases)
			if err != nil {
				return WorkerHeartbeatResult{}, err
			}
			c.recordReceiptOutbox(workerID, req.ReceiptOutbox, w.LastSeen)
			return WorkerHeartbeatResult{CoordinatorEpoch: c.epoch, LeaseSeconds: int(c.lease.Seconds()), Commands: commands}, nil
		}
	}
	return WorkerHeartbeatResult{}, workerNotRegisteredError{}
}

func (c *Coordinator) heartbeatCommands(workerID string, active []string, leases []state.AssignmentLease) ([]any, error) {
	if len(active) == 0 {
		return nil, nil
	}
	var commands []any
	for _, assignmentID := range active {
		a, err := c.store.LookupWorkerAssignment(workerID, assignmentID)
		if err != nil {
			return nil, err
		}
		mismatched := false
		for _, lease := range leases {
			if lease.AssignmentID == assignmentID && (a == nil || lease.Generation != a.Generation || lease.CoordinatorEpoch != a.CoordinatorEpoch) {
				mismatched = true
			}
		}
		if mismatched || a == nil || a.State != "active" || !a.LeaseUntil.After(time.Now()) || a.CoordinatorEpoch != c.epoch {
			commands = append(commands, map[string]any{"cancel": map[string]any{"assignmentId": assignmentID}})
			continue
		}
		command, err := c.liveInputCommand(a)
		if err != nil {
			return nil, err
		}
		if command != nil {
			commands = append(commands, command)
		}
		if rs, ok := c.store.(interface {
			GetRun(string) (*state.Run, error)
		}); ok {
			run, err := rs.GetRun(a.RunID)
			if err != nil {
				return nil, err
			}
			if run != nil && run.State == "paused" {
				commands = append(commands, map[string]any{"pause": map[string]any{"assignmentId": assignmentID}})
			}
		}
	}
	return commands, nil
}

// StartDrain stops new dispatch claims while allowing already admitted work
// to finish and report completions.
func (c *Coordinator) StartDrain() {
	c.workerMu.Lock()
	defer c.workerMu.Unlock()
	c.draining = true
}

func (c *Coordinator) NextAssignment(workerID string) (*WorkerAssignment, error) {
	return c.NextAssignmentForInstance(workerID, "")
}

// NextAssignmentForInstance serializes identity validation and admission with
// replacement registration. Legacy workers use an empty instance identity.
func (c *Coordinator) NextAssignmentForInstance(workerID, instanceID string) (*WorkerAssignment, error) {
	c.workerMu.Lock()
	defer c.workerMu.Unlock()
	if c.draining {
		return nil, nil
	}
	if c.StorageAvailable != nil && !c.StorageAvailable() {
		return nil, nil
	}
	if c.store == nil {
		return nil, errors.New("worker dispatch storage unavailable")
	}
	if c.initErr != nil {
		return nil, c.initErr
	}
	registeredWorkers, err := c.store.ListWorkers(time.Now().Add(-c.heartbeat))
	if err != nil {
		return nil, err
	}
	var worker *state.Worker
	for i := range registeredWorkers {
		if registeredWorkers[i].ID == workerID {
			worker = &registeredWorkers[i]
			break
		}
	}
	if worker == nil {
		return nil, workerNotRegisteredError{}
	}
	if worker.InstanceID != instanceID {
		return nil, workerInstanceMismatchError{}
	}
	d, generation, err := c.store.ClaimDispatchForEpoch(workerID, time.Now().Add(c.lease), c.epoch)
	if err != nil || d == nil {
		return nil, err
	}
	var envelope workers.ExecuteRequest
	if err := contract.DecodeJSON(d.Request, &envelope); err != nil {
		return nil, err
	}
	if err := c.checkDispatchAuthority(d.RunID, envelope); err != nil {
		raw, marshallingErr := json.Marshal(workers.ExecuteResult{Error: err.Error()})
		if marshallingErr != nil {
			return nil, marshallingErr
		}
		assignment := state.Assignment{CoordinatorEpoch: c.epoch, RunID: d.RunID, ActivationID: d.ActivationID,
			WorkerID: workerID, Generation: generation, AssignmentID: d.AssignmentID, AttemptID: d.AttemptID}
		_, completeErr := c.store.CompleteWorkerAssignment(assignment, "failed", time.Now(), raw)
		return nil, completeErr
	}
	if envelope.QueuedAt != nil {
		telemetry.Duration(telemetry.Extract(context.Background(), envelope.TraceContext), "muxlio.queue.delay", time.Since(*envelope.QueuedAt), d.Executor)
	}
	return &WorkerAssignment{AssignmentID: d.AssignmentID, RunID: d.RunID, ActivationID: d.ActivationID, AttemptID: d.AttemptID, CoordinatorEpoch: c.epoch, Generation: generation, LeaseUntil: time.Now().Add(c.lease).UTC().Format(time.RFC3339), Request: json.RawMessage(d.Request)}, nil
}

func (c *Coordinator) checkDispatchAuthority(runID string, req workers.ExecuteRequest) error {
	if req.AuthorizationRevision == "" && req.ProtectedProfileName == "" {
		return nil
	}
	run, err := c.store.GetRun(runID)
	if err != nil {
		return err
	}
	if store, ok := c.store.(state.PrincipalAuthorityStore); ok {
		identities := []string{run.CallerID}
		if run.Authority != nil && run.Authority.GrantID != "" {
			identities = append(identities, run.Authority.GrantID, "grant:"+run.Authority.GrantID)
		}
		for _, identity := range identities {
			revoked, err := store.IsPrincipalRevoked(identity)
			if err != nil {
				return err
			}
			if revoked {
				return state.ErrPrincipalRevoked
			}
		}
	}
	revision := run.AuthRevision
	if c.LiveAuthorityChecker != nil {
		_, liveRevision, err := c.LiveAuthorityChecker(run.CallerID, run.Authority)
		if err != nil {
			return err
		}
		if liveRevision != "" {
			revision = liveRevision
		}
	}
	if revision == "" && (run.Authority != nil || run.CallerID != "") {
		revision = state.ComputeAuthRevision(run.CallerID, run.Authority == nil, run.Authority)
	}
	if req.AuthorizationRevision != revision {
		return fmt.Errorf("%w: execution authority changed while queued", state.ErrAuthorityDenied)
	}
	if req.ProtectedProfileName != "" {
		profile, exists := c.ProtectedProfiles[req.ProtectedProfileName]
		if !exists || profile.Revision() != req.ProtectedProfileRevision {
			return fmt.Errorf("%w: protected profile changed while queued", state.ErrAuthorityDenied)
		}
		if req.Action == "" && profile.Approval != nil && profile.Approval.Required &&
			(req.ApprovalExpiresAt == nil || !time.Now().Before(*req.ApprovalExpiresAt)) {
			return fmt.Errorf("%w: exact-input approval expired while queued", state.ErrAuthorityDenied)
		}
	} else if run.EnvironmentProfile != "" && c.EnvironmentManager != nil {
		return c.EnvironmentManager.CheckEnvironmentLiveForDispatch(runID)
	}
	return nil
}

type workerCompletionEvidence struct {
	workers.ExecuteResult
	Diagnostic       *diagnostic.Diagnostic `json:"diagnostic,omitempty"`
	ReceiptDigest    string                 `json:"receiptDigest,omitempty"`
	Assignment       *state.Assignment      `json:"assignment,omitempty"`
	ExecutorReturned *bool                  `json:"executorReturned,omitempty"`
}

func (c *Coordinator) Complete(workerID string, req WorkerCompletion) error {
	_, err := c.CompleteWithDisposition(workerID, req)
	return err
}

// CompleteWithDisposition processes a worker completion and returns a machine-readable
// disposition indicating how the completion was handled. Workers should use the
// disposition to decide when a pending outbox receipt may be safely removed.
func (c *Coordinator) CompleteWithDisposition(workerID string, req WorkerCompletion) (string, error) {
	if c.store == nil {
		return "", errors.New("worker dispatch storage unavailable")
	}
	if c.initErr != nil {
		return "", c.initErr
	}
	c.completionMu.Lock()
	defer c.completionMu.Unlock()
	assignment := state.Assignment{CoordinatorEpoch: req.CoordinatorEpoch, RunID: req.RunID, ActivationID: req.ActivationID, WorkerID: workerID, Generation: req.Generation, AssignmentID: req.AssignmentID, AttemptID: req.AttemptID}
	if req.ExecutionDurationMS != nil && *req.ExecutionDurationMS < 0 {
		return "", invalidCompletionError{message: "executionDurationMs must be non-negative"}
	}
	legacyDiagnostic := req.receiptDigest == "" && req.CoordinatorEpoch == c.epoch && req.State != "cancelled" && req.Session == nil
	var known *state.Assignment
	var retired bool
	var err error
	history, hasHistory := c.store.(interface {
		LookupCompletionAssignment(state.Assignment) (*state.Assignment, bool, error)
		ArchivedAssignmentRequest(state.Assignment) ([]byte, error)
		RecordWorkerDiagnostic(string, []byte) error
	})
	if hasHistory {
		known, retired, err = history.LookupCompletionAssignment(assignment)
	}
	if !hasHistory || (err == nil && known == nil && legacyDiagnostic) {
		known, err = c.store.LookupWorkerAssignment(workerID, req.AssignmentID)
	}
	if err != nil {
		return "", err
	}
	if known == nil || known.RunID != req.RunID || known.ActivationID != req.ActivationID ||
		known.AttemptID != req.AttemptID || known.CoordinatorEpoch != req.CoordinatorEpoch {
		// The timing store also recognizes retired assignment identities.
		if known == nil {
			if err := c.recordExecutionDuration(assignment, req.ExecutionDurationMS); err != nil {
				return "", err
			}
		}
		return state.CompletionRejected, staleAssignmentError{}
	}
	fencedGeneration := known.Generation == req.Generation+1 &&
		(known.State == "uncertain" || known.State == "cancelled" || known.State == "failed")
	if known.Generation != req.Generation && !fencedGeneration && !legacyDiagnostic {
		return state.CompletionRejected, staleAssignmentError{}
	}
	saved, err := c.store.WorkerResult(req.AttemptID)
	if err != nil {
		return "", err
	}
	exactIdentity := known.Generation == req.Generation && known.State == req.State
	if len(saved) != 0 && exactIdentity && req.receiptDigest != "" {
		var previous struct {
			ReceiptDigest string `json:"receiptDigest"`
		}
		if err := json.Unmarshal(saved, &previous); err != nil {
			return "", err
		}
		if previous.ReceiptDigest == req.receiptDigest {
			if retired {
				return state.CompletionDuplicate, nil
			}
			return c.duplicateCompletion(req.AssignmentID, saved)
		}
	}
	if req.Accounting != nil {
		if _, err := contract.CanonicalAccounting(*req.Accounting); err != nil {
			return "", invalidCompletionError{message: "invalid completion accounting: " + err.Error()}
		}
	}
	if err := req.RemoteAccounting.Validate(); err != nil {
		return "", invalidCompletionError{message: "invalid remote completion accounting: " + err.Error()}
	}
	result := workers.ExecuteResult{OutputErrors: req.OutputErrors, AcknowledgedInputs: req.AcknowledgedInputs, Outputs: req.Outputs, Logs: req.Logs, Accounting: req.Accounting, RemoteAccounting: req.RemoteAccounting, Session: req.Session, SessionUnavailable: req.SessionUnavailable, TurnCompleted: req.TurnCompleted, FirstOutputAt: req.FirstOutputAt, Reconciliation: req.Reconciliation, RemoteTask: req.RemoteTask, ExecutionDurationMS: req.ExecutionDurationMS, WorkerStartedAt: req.WorkerStartedAt, Availability: req.Availability}
	if result.Session != nil && (result.Session.OwnerWorker == "" || result.Session.OwnerEnvironment == "") {
		cp := *result.Session
		if cp.OwnerWorker == "" {
			cp.OwnerWorker = workerID
		}
		if cp.OwnerEnvironment == "" {
			if liveWorkers, lwErr := c.store.ListWorkers(time.Now().Add(-c.heartbeat)); lwErr == nil {
				for _, w := range liveWorkers {
					if w.ID == workerID {
						if envLbl := w.Labels[workers.SessionEnvironmentLabel]; envLbl != "" {
							cp.OwnerEnvironment = envLbl
						}
						break
					}
				}
			}
		}
		result.Session = &cp
	}
	if req.Error != nil {
		result.Error = req.Error.Message
	}
	if result.Availability != nil {
		if err := result.Availability.Validate(); err != nil {
			return "", invalidCompletionError{message: "invalid completion availability: " + err.Error()}
		}
	}
	if req.State != "succeeded" && result.Error == "" {
		result.Error = "worker assignment " + req.State
	}
	if len(req.Outputs) != 0 {
		if req.scopedWorker && c.Artifacts != nil {
			if as, ok := c.store.(state.AssignmentArtifactStore); ok {
				if err := as.VerifyAssignmentCommittedArtifacts(workerID, req.AssignmentID, req.Generation, collectOutputDigests(req.Outputs)); err != nil {
					return "", invalidCompletionError{message: err.Error()}
				}
			}
		}
		if err := workers.VerifyOutputArtifacts(c.Artifacts, req.Outputs); err != nil {
			return "", invalidCompletionError{message: err.Error()}
		}
	}
	var detail *diagnostic.Diagnostic
	if req.Error != nil {
		detail = req.Error.Diagnostic
	}
	evidence := workerCompletionEvidence{ExecuteResult: result, Diagnostic: detail, ReceiptDigest: req.receiptDigest}
	raw, err := json.Marshal(evidence)
	if err != nil {
		return "", err
	}
	if req.State != "succeeded" && req.State != "failed" && req.State != "cancelled" {
		return "", invalidCompletionError{message: "invalid worker completion state"}
	}
	if req.EvidenceOnly && (req.State != "failed" || !req.TurnCompleted || result.Session == nil ||
		len(req.Outputs) != 0 || req.Accounting != nil || len(req.AcknowledgedInputs) != 0) {
		return "", invalidCompletionError{message: "invalid recovered session evidence"}
	}
	var persisted *workers.ExecuteRequest
	if result.Session != nil || result.SessionUnavailable || result.TurnCompleted || len(result.AcknowledgedInputs) > 0 {
		persisted, err = c.assignmentRequest(req.AssignmentID)
		if retired && err == nil {
			rawRequest, lookupErr := history.ArchivedAssignmentRequest(assignment)
			if lookupErr != nil {
				return "", lookupErr
			}
			if rawRequest != nil {
				persisted = &workers.ExecuteRequest{}
				err = contract.DecodeJSON(rawRequest, persisted)
			}
		}
		if err != nil {
			return "", err
		}
	}
	if result.SessionUnavailable && (persisted == nil || persisted.Session == nil || persisted.Session.Mode != "create" ||
		!persisted.Session.AllowStateless || result.Session != nil || result.TurnCompleted || len(result.AcknowledgedInputs) > 0) {
		return "", invalidCompletionError{message: "stateless fallback does not match an optional session assignment"}
	}
	if len(result.AcknowledgedInputs) > 0 {
		if persisted == nil || persisted.Session == nil || persisted.Session.Mode != "resume" || persisted.Session.Handle == nil {
			return "", invalidCompletionError{message: "input acknowledgment requires a resumed session assignment"}
		}
		if err := state.CheckSessionInputAcknowledgments(persisted.SessionInputs, result.AcknowledgedInputs); err != nil {
			return "", invalidCompletionError{message: err.Error()}
		}
	}
	var receipt *state.SessionTurnReceipt
	if persisted != nil && persisted.Session != nil && persisted.SessionLogicalKey != "" && result.Session != nil {
		if err := result.Session.Validate(); err != nil || result.Session.OwnerWorker != workerID ||
			result.Session.Executor != persisted.Executor ||
			(persisted.Session.Handle != nil && !result.Session.Equal(*persisted.Session.Handle)) {
			return "", invalidCompletionError{message: "session completion does not match the assigned session"}
		}
		receipt = &state.SessionTurnReceipt{
			AttemptID: req.AttemptID, RunID: req.RunID, ActivationID: req.ActivationID,
			SessionGeneration: persisted.Session.Generation, TurnNumber: persisted.Session.TurnNumber,
			Mode: persisted.Session.Mode, LogicalKey: persisted.SessionLogicalKey, AssignmentID: req.AssignmentID, AssignmentGeneration: req.Generation,
			CoordinatorEpoch: req.CoordinatorEpoch, WorkerID: workerID, Executor: persisted.Executor,
			Handle: result.Session, ProviderCompleted: result.TurnCompleted || req.State == "succeeded",
			FirstOutputAt: result.FirstOutputAt, RecordedAt: time.Now().UTC(),
		}
	}
	if req.EvidenceOnly && receipt == nil {
		return "", invalidCompletionError{message: "recovered evidence requires an assigned managed session"}
	}
	if exactIdentity && bytes.Equal(saved, raw) {
		if retired {
			return state.CompletionDuplicate, nil
		}
		return c.duplicateCompletion(req.AssignmentID, saved)
	}
	if err := c.recordExecutionDuration(assignment, req.ExecutionDurationMS); err != nil {
		return "", err
	}
	if !retired && !req.EvidenceOnly && req.CoordinatorEpoch == c.epoch && known.Generation == req.Generation && len(saved) == 0 {
		ok, err := c.store.CompleteWorkerAssignment(assignment, req.State, time.Now(), raw)
		if err != nil {
			return "", err
		}
		if ok {
			if persisted != nil && (result.Session != nil || len(result.AcknowledgedInputs) > 0) {
				if err := c.applySessionInputResult(*persisted, result); err != nil {
					return "", err
				}
			}
			return state.CompletionCommitted, nil
		}
	}
	// A fenced turn can prove the conversation advanced. Only bindings
	// that still identify that exact turn are eligible for reconciliation.
	if !retired && receipt != nil && receipt.ProviderCompleted && (known.State == "uncertain" || known.State == "cancelled") {
		if store, ok := c.store.(state.SessionBindingStore); ok {
			bindings, err := store.ListSessionBindings(assignment.RunID)
			if err != nil {
				return "", err
			}
			for _, binding := range bindings {
				if binding.LogicalKey != receipt.LogicalKey || binding.InFlightAttemptID != assignment.AttemptID || binding.Generation != receipt.SessionGeneration ||
					binding.LastCommittedTurn+1 != receipt.TurnNumber ||
					binding.InFlightAssignmentID != assignment.AssignmentID || binding.InFlightGeneration != assignment.Generation {
					continue
				}
				if err := store.RecordSessionTurnReceipt(*receipt); err != nil {
					return "", err
				}
				break
			}
		}
	}
	assignment.State = req.State
	evidence.Assignment = &assignment
	executorReturned := !req.EvidenceOnly
	evidence.ExecutorReturned = &executorReturned
	raw, err = json.Marshal(evidence)
	if err != nil {
		return "", err
	}
	if retired {
		if err := history.RecordWorkerDiagnostic(assignment.AttemptID, raw); err != nil {
			return "", err
		}
		return state.CompletionDiagnostic, nil
	}
	return c.recordDiagnosticCompletion(assignment, req.State, raw, executorReturned)
}

func (c *Coordinator) duplicateCompletion(assignmentID string, saved []byte) (string, error) {
	var result workers.ExecuteResult
	if err := contract.DecodeJSON(saved, &result); err != nil {
		return "", err
	}
	if result.Session != nil || len(result.AcknowledgedInputs) != 0 {
		req, err := c.assignmentRequest(assignmentID)
		if err != nil {
			return "", err
		}
		if req != nil {
			if err := c.applySessionInputResult(*req, result); err != nil {
				return "", err
			}
		}
	}
	return state.CompletionDuplicate, nil
}

func (c *Coordinator) recordExecutionDuration(a state.Assignment, duration *int64) error {
	if duration == nil {
		return nil
	}
	return c.store.RecordWorkerExecutionDuration(a, *duration)
}

func (c *Coordinator) recordDiagnosticCompletion(a state.Assignment, terminalState string, raw []byte, executorReturned bool) (string, error) {
	ackState := terminalState
	if ackState == "succeeded" {
		ackState = "cancelled"
	}
	if err := c.store.RecordFencedWorkerCompletion(a, ackState, raw, executorReturned); err != nil {
		return "", err
	}
	return state.CompletionDiagnostic, nil
}

func (c *Coordinator) AppendWorkerLog(workerID string, req WorkerLogAppend) error {
	if c.store == nil {
		return errors.New("worker dispatch storage unavailable")
	}
	if c.initErr != nil {
		return c.initErr
	}
	if req.CoordinatorEpoch != c.epoch {
		return staleAssignmentError{}
	}
	if req.Snapshot != nil {
		ref := req.Snapshot
		if c.Artifacts == nil || ref.Name == "" || len(ref.Name) > 256 || ref.Size < 0 || ref.Size > 4<<20 || len(ref.Mime) > 256 {
			return errors.New("invalid artifact snapshot")
		}
		if req.scopedWorker {
			if as, ok := c.store.(state.AssignmentArtifactStore); ok {
				if err := as.VerifyAssignmentCommittedArtifacts(workerID, req.AssignmentID, req.Generation, []string{ref.Digest}); err != nil {
					return invalidCompletionError{message: err.Error()}
				}
			}
		}
		stream, stored, err := c.Artifacts.GetStream(context.Background(), ref.Digest)
		if err != nil {
			return err
		}
		stream.Close()
		if ref.Size != stored.Size {
			return errors.New("snapshot size does not match stored content")
		}
	}
	ok, err := c.store.AppendWorkerLogChunk(state.Assignment{
		CoordinatorEpoch: req.CoordinatorEpoch, RunID: req.RunID, ActivationID: req.ActivationID,
		WorkerID: workerID, AssignmentID: req.AssignmentID, AttemptID: req.AttemptID, Generation: req.Generation,
	}, state.LogChunk{RunID: req.RunID, ActivationID: req.ActivationID, Stream: req.Stream,
		Seq: req.Seq, Data: req.Data, Snapshot: req.Snapshot, Timestamp: time.Now()})
	if err != nil {
		return err
	}
	if !ok {
		return staleAssignmentError{}
	}
	return nil
}

func (c *Coordinator) RecordWorkerAccounting(workerID string, req WorkerAccountingAppend) error {
	if c.store == nil {
		return errors.New("worker dispatch storage unavailable")
	}
	if c.initErr != nil {
		return c.initErr
	}
	if req.CoordinatorEpoch != c.epoch {
		return staleAssignmentError{}
	}
	if err := req.Accounting.Validate(); err != nil {
		return err
	}
	ok, err := c.store.RecordWorkerAccountingSnapshot(state.Assignment{CoordinatorEpoch: req.CoordinatorEpoch, RunID: req.RunID, ActivationID: req.ActivationID, WorkerID: workerID, AssignmentID: req.AssignmentID, AttemptID: req.AttemptID, Generation: req.Generation}, req.Accounting)
	if err != nil {
		return err
	}
	if !ok {
		return staleAssignmentError{}
	}
	return nil
}

type workerInstanceMismatchError struct{}

func (workerInstanceMismatchError) Error() string { return "worker process has been replaced" }
func (workerInstanceMismatchError) ProtocolError() (int, string, string) {
	return 403, "MUXLIO_WORKER_INSTANCE_MISMATCH", "worker process has been replaced"
}

type workerNotRegisteredError struct{}

func (workerNotRegisteredError) Error() string { return "worker is not registered" }
func (workerNotRegisteredError) ProtocolError() (int, string, string) {
	return 409, CodeWorkerNotRegistered, "worker must register first"
}

type staleAssignmentError struct{}

func (staleAssignmentError) Error() string { return fmt.Sprintf("assignment generation is stale") }
func (staleAssignmentError) ProtocolError() (int, string, string) {
	return 409, CodeStaleAssignment, "assignment is no longer active"
}

type invalidCompletionError struct{ message string }

func (e invalidCompletionError) Error() string { return e.message }
func (e invalidCompletionError) ProtocolError() (int, string, string) {
	return 400, CodeInvalidCompletion, e.message
}

// EnqueueDispatch makes a generic execute request available to matching workers.
func (c *Coordinator) EnqueueDispatch(d state.Dispatch) error {
	if c.store == nil {
		return errors.New("worker dispatch storage unavailable")
	}
	return c.store.EnqueueDispatch(d)
}

func (c *Coordinator) ExecuteQueued(req workers.ExecuteRequest) (workers.ExecuteResult, error) {
	return c.Execute(req)
}

func (c *Coordinator) Execute(req workers.ExecuteRequest) (workers.ExecuteResult, error) {
	if len(req.Secrets) != 0 {
		return workers.ExecuteResult{}, errors.New("durable dispatch requires secret handles instead of credential values")
	}
	if c.initErr != nil {
		return workers.ExecuteResult{}, c.initErr
	}
	if c.store == nil {
		return workers.ExecuteResult{}, errors.New("dispatch storage unavailable")
	}
	if req.RunID == "" || req.ActivationID == "" || req.AttemptID == "" {
		return workers.ExecuteResult{}, errors.New("remote execution requires workflow identity")
	}
	ctx := req.Context
	if ctx == nil {
		ctx = c.Context
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if req.Deadline != nil {
		var cancel context.CancelFunc
		ctx, cancel = context.WithDeadline(ctx, *req.Deadline)
		defer cancel()
	}
	if err := ctx.Err(); err != nil {
		return workers.ExecuteResult{}, err
	}
	if deadline, ok := ctx.Deadline(); ok {
		req.Deadline = &deadline
	}
	queueSeconds := workers.EffectiveQueueTimeoutSeconds(req.QueueTimeoutSeconds)
	req.QueueTimeoutSeconds = &queueSeconds
	if req.QueueDeadline == nil {
		deadline := time.Now().Add(time.Duration(queueSeconds * float64(time.Second)))
		req.QueueDeadline = &deadline
	}
	defer func() {
		if ctx.Err() != nil && (req.LifetimeContext == nil || req.LifetimeContext.Err() == nil) {
			_ = c.store.CancelAttemptWork(req.AttemptID)
		}
	}()
	guarded, err := workers.GuardSelectionRequest(req)
	if err != nil {
		return workers.ExecuteResult{}, err
	}
	coordinatorlog.RegisterSecrets(guarded.Secrets)
	if len(guarded.Secrets) != 0 {
		return workers.ExecuteResult{}, fmt.Errorf("durable dispatch requires secret handles instead of credential values")
	}
	persistedRequest, err := c.assignmentRequest(req.AttemptID)
	if err != nil {
		return workers.ExecuteResult{}, err
	}
	reattaching := persistedRequest != nil
	if reattaching {
		// Follow the admitted request and its original queue deadline. Workspace
		// preparation and availability checks apply to new dispatches.
		guarded = *persistedRequest
		if guarded.QueueDeadline != nil {
			req.QueueDeadline = guarded.QueueDeadline
		} else {
			guarded.QueueDeadline = req.QueueDeadline
		}
	} else {
		guarded, err = c.authorizeDispatchWorkspace(guarded, true)
		if err != nil {
			return workers.ExecuteResult{}, err
		}
		if workers.IsAnyAgent(guarded.Executor) {
			if err := c.prepareAgentSelection(&guarded, false); err != nil {
				return workers.ExecuteResult{}, err
			}
		}
		guarded.TraceContext = telemetry.Inject(ctx)
		queuedAt := time.Now()
		guarded.QueuedAt = &queuedAt
		guarded = workers.PrepareRemoteDispatch(guarded)
		guarded = workers.StripInlineArtifactBytes(guarded)
		if guarded.Session != nil && guarded.Session.Mode == "resume" {
			s := c.store
			// Reuse the persisted batch on recovery; newly accepted input waits for the
			// next turn instead of changing an already dispatched attempt.
			q, queueErr := s.GetSessionQueue(req.RunID, guarded.Session.Handle.ID)
			if queueErr != nil && !errors.Is(queueErr, state.ErrSessionQueueNotFound) {
				return workers.ExecuteResult{}, queueErr
			}
			if q != nil && !q.Handle.Equal(*guarded.Session.Handle) {
				return workers.ExecuteResult{}, errors.New("session queue identity conflict")
			}
			inputs, inputErr := state.BoundaryInputs(s, req.RunID, guarded.Session.Handle.ID, req.AttemptID)
			if inputErr != nil && !errors.Is(inputErr, state.ErrSessionQueueNotFound) {
				return workers.ExecuteResult{}, inputErr
			}
			guarded.SessionInputs = inputs
		}
	}
	raw, err := json.Marshal(guarded)
	if err != nil {
		return workers.ExecuteResult{}, err
	}

	// Use the persisted lease transition. A lease that expires after the sweep
	// is handled on the next poll, when fencing can see the same state.
	isUncertain := func() (bool, error) {
		if err := c.store.RecoverWorkerLeases(); err != nil {
			return false, err
		}
		assignments, listErr := c.store.ListAssignments(req.RunID)
		if listErr != nil {
			return false, listErr
		}
		for _, assignment := range assignments {
			if assignment.AttemptID == req.AttemptID && assignment.State == "uncertain" {
				return true, nil
			}
		}
		return false, nil
	}

	read := func() (workers.ExecuteResult, bool, error) {
		raw, err := c.store.WorkerResult(req.AttemptID)
		if err != nil {
			return workers.ExecuteResult{}, false, err
		}
		if raw == nil {
			return workers.ExecuteResult{}, false, nil
		}
		var result workers.ExecuteResult
		err = contract.DecodeJSON(raw, &result)
		if err == nil {
			persisted, lookupErr := c.assignmentRequest(req.AttemptID)
			if lookupErr != nil {
				return result, true, lookupErr
			}
			if persisted == nil {
				persisted = &guarded
			}
			if inputErr := c.applySessionInputResult(*persisted, result); inputErr != nil {
				return result, true, inputErr
			}
		}
		if err == nil {
			var envelope struct {
				Diagnostic *diagnostic.Diagnostic `json:"diagnostic"`
			}
			if contract.DecodeJSON(raw, &envelope) == nil && envelope.Diagnostic != nil && result.Error != "" {
				return result, true, envelope.Diagnostic
			}
		}
		return result, true, err
	}
	readSessionEvidence := func() (workers.ExecuteResult, bool, error) {
		session := guarded.Session
		store, ok := c.store.(state.SessionBindingStore)
		if !ok || session == nil || guarded.SessionLogicalKey == "" {
			return workers.ExecuteResult{}, false, nil
		}
		receipt, err := store.GetSessionTurnReceipt(req.AttemptID)
		if err != nil || receipt == nil || !receipt.ProviderCompleted || receipt.Handle == nil ||
			receipt.RunID != req.RunID || receipt.ActivationID != req.ActivationID || receipt.LogicalKey != guarded.SessionLogicalKey ||
			receipt.SessionGeneration != session.Generation || receipt.TurnNumber != session.TurnNumber {
			return workers.ExecuteResult{}, false, err
		}
		return workers.ExecuteResult{
			Session: receipt.Handle, TurnCompleted: true, FirstOutputAt: receipt.FirstOutputAt,
			Error: "provider turn completed, but workflow outputs were unavailable during worker recovery",
		}, true, nil
	}
	handleUncertain := func() (workers.ExecuteResult, error) {
		if r, found, err := readSessionEvidence(); found || err != nil {
			return r, err
		}
		if req.FenceOnWorkerLoss {
			message := "worker lease expired; assignment revoked and external effect completion unconfirmed"
			detail := diagnostic.New("MUXLIO_WORKER_LEASE_EXPIRED", "runtime", message, "")
			raw, err := json.Marshal(struct {
				Error      string                `json:"error"`
				Diagnostic diagnostic.Diagnostic `json:"diagnostic"`
			}{message, detail})
			if err != nil {
				return workers.ExecuteResult{}, err
			}
			if err := c.store.FenceLostAttempt(req.AttemptID, c.epoch, raw); err != nil {
				return workers.ExecuteResult{}, err
			}
			if r, found, err := read(); found || err != nil {
				return r, err
			}
			if r, found, err := readSessionEvidence(); found || err != nil {
				return r, err
			}
		}
		return workers.ExecuteResult{}, workers.UncertainExecutionError{}
	}
	if r, found, err := read(); found || err != nil {
		return r, err
	}
	// Recover uncertain execution before checking current worker availability.
	// An offline owner does not prove that its previous session turn never ran.
	uncertain, err := isUncertain()
	if err != nil {
		return workers.ExecuteResult{}, err
	}
	if uncertain && (req.Effect != "" || req.Session != nil || len(workers.ExclusiveDispatchKeys(req)) > 0) && req.Action != "reconcile" {
		return handleUncertain()
	}
	// An uncertain dispatch remains held until reconciliation or context cancellation.
	if (req.Action == "reconcile" || (req.Session != nil && req.Session.Mode == "create")) && !reattaching {
		candidates, err := c.store.ListWorkers(time.Now().Add(-c.heartbeat))
		if err != nil {
			return workers.ExecuteResult{}, err
		}
		supported := false
		for _, worker := range candidates {
			if workers.MatchWorkerDispatch(worker.ID, req.Executor, raw, worker.Capabilities, worker.Labels) {
				supported = true
				break
			}
		}
		if !supported {
			return workers.ExecuteResult{}, fmt.Errorf("no available compatible worker supports the requested session or reconciliation")
		}
	}
	if !uncertain {
		if err := c.EnqueueDispatch(state.Dispatch{AssignmentID: req.AttemptID, RunID: req.RunID, ActivationID: req.ActivationID, AttemptID: req.AttemptID, Executor: req.Executor, Request: raw, ArtifactInputCeiling: guarded.ArtifactInputCeiling}); err != nil {
			return workers.ExecuteResult{}, err
		}
		persisted, err := c.assignmentRequest(req.AttemptID)
		if err != nil {
			return workers.ExecuteResult{}, err
		}
		if persisted != nil && persisted.QueueDeadline != nil {
			req.QueueDeadline = persisted.QueueDeadline
		}
	}
	ticker := time.NewTicker(100 * time.Millisecond)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return workers.ExecuteResult{}, ctx.Err()
		case <-ticker.C:
			if req.Session != nil && req.Session.Mode == "resume" && !time.Now().Before(req.Session.Handle.ExpiresAt) {
				if r, found, err := read(); found || err != nil {
					return r, err
				}
				if err := c.store.CancelAttemptWork(req.AttemptID); err != nil {
					return workers.ExecuteResult{}, err
				}
				// Cancellation and claim are serialized. A completion may also
				// have committed between the first read and cancellation.
				if r, found, err := read(); found || err != nil {
					return r, err
				}
				assignments, err := c.store.ListAssignments(req.RunID)
				if err != nil {
					return workers.ExecuteResult{}, err
				}
				for _, assignment := range assignments {
					if assignment.AttemptID == req.AttemptID {
						return workers.ExecuteResult{}, fmt.Errorf("session expired during execution: %w", context.DeadlineExceeded)
					}
				}
				return workers.ExecuteResult{Error: "session expired before admission"}, nil
			}
			expired, err := c.store.ExpireExecutingAttempt(req.AttemptID, time.Now())
			if err != nil {
				return workers.ExecuteResult{}, err
			}
			if expired {
				return workers.ExecuteResult{}, fmt.Errorf("execution timeout; assignment revoked, termination and external effects unconfirmed: %w", context.DeadlineExceeded)
			}
			if req.QueueDeadline != nil {
				expired, err := c.store.ExpireQueuedAttempt(req.AttemptID, time.Now())
				if err != nil {
					return workers.ExecuteResult{}, err
				}
				if expired {
					return workers.ExecuteResult{}, workers.QueueTimeoutError{Deadline: *req.QueueDeadline}
				}
			}
			if r, found, err := read(); found || err != nil {
				return r, err
			}
			stillUncertain, err := isUncertain()
			if err != nil {
				return workers.ExecuteResult{}, err
			}
			if stillUncertain {
				if (req.Effect != "" || req.Session != nil || len(workers.ExclusiveDispatchKeys(req)) > 0) && req.Action != "reconcile" {
					return handleUncertain()
				}
				// Worker may already have run the step; wait for reconciliation.
				uncertain = true
				continue
			}
			if uncertain {
				// A completion can become visible between result and assignment
				// reads; check once more before releasing the held dispatch.
				if r, found, err := read(); found || err != nil {
					return r, err
				}
				if err := c.store.ReconcileUncertainDispatch(req.ActivationID); err != nil {
					return workers.ExecuteResult{}, err
				}
				if err := c.EnqueueDispatch(state.Dispatch{AssignmentID: req.AttemptID, RunID: req.RunID, ActivationID: req.ActivationID, AttemptID: req.AttemptID, Executor: req.Executor, Request: raw}); err != nil {
					return workers.ExecuteResult{}, err
				}
				uncertain = false
			}
		}
	}
}

// recordReceiptOutbox is called under workerMu after validating the worker instance.
func (c *Coordinator) recordReceiptOutbox(id string, reading *subsystemhealth.SubsystemReading, now time.Time) {
	for workerID, latest := range c.receiptOutboxes {
		if now.Sub(latest.UpdatedAt) > c.heartbeat {
			delete(c.receiptOutboxes, workerID)
		}
	}
	if reading == nil {
		delete(c.receiptOutboxes, id)
		return
	}
	if reading.Status != subsystemhealth.StatusOK && reading.Status != subsystemhealth.StatusDegraded && reading.Status != subsystemhealth.StatusStuck {
		return
	}
	if c.receiptOutboxes == nil {
		c.receiptOutboxes = make(map[string]subsystemhealth.SubsystemReading)
	}
	copy := *reading
	copy.Name = "worker_receipt_outbox"
	copy.LatestFailure = subsystemhealth.BoundedFailure(reading.LatestFailure)
	copy.UpdatedAt = now.UTC()
	c.receiptOutboxes[id] = copy
}

func (c *Coordinator) receiptOutboxSnapshot() map[string]subsystemhealth.SubsystemReading {
	c.workerMu.Lock()
	defer c.workerMu.Unlock()
	out := make(map[string]subsystemhealth.SubsystemReading)
	for id, reading := range c.receiptOutboxes {
		if time.Since(reading.UpdatedAt) <= c.heartbeat {
			out[id] = reading
		}
	}
	return out
}
