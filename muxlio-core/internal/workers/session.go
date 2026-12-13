package workers

import (
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"time"

	"github.com/muxlio/muxlio-adapters/contract"
	"github.com/muxlio/muxlio-core/internal/state"
)

const SessionEnvironmentLabel = "muxlio.dev/session-environment"

// SessionEnvironment identifies local state storage and operator configuration.
// No credential values or provider-specific details leave the worker.
func (s *ScriptExecutor) SessionEnvironment() string {
	envID := os.Getenv("MUXLIO_ENVIRONMENT_ID")
	host, _ := os.Hostname()
	home := s.AgentHome
	if home == "" {
		home, _ = os.UserHomeDir()
	}
	envKeys := func(env map[string]string) []string {
		keys := make([]string, 0, len(env))
		for key := range env {
			keys = append(keys, key)
		}
		sort.Strings(keys)
		return keys
	}
	config := make(map[string]any, len(s.Executors))
	for name, executor := range s.Executors {
		config[name] = []any{executor.Authorization, executor.Allow, executor.ExecutablePath,
			executor.ExecutableSHA256, envKeys(executor.Env), executor.SecretEnv, executor.SessionConfigRevision}
	}
	raw, _ := json.Marshal([]any{envID, host, s.workBase, s.adapterDir, home, s.Workspace, envKeys(s.WorkerEnv), config})
	return fmt.Sprintf("%x", sha256.Sum256(raw))
}

// sessionOwner is the worker identity recorded in session handles.
func (s *ScriptExecutor) sessionOwner() string {
	if s.WorkerID != "" {
		return s.WorkerID
	}
	return "local:" + s.SessionEnvironment()
}

// AvailabilityWorkerID is the worker side of the durable unavailability binding.
func (s *ScriptExecutor) AvailabilityWorkerID() string { return s.sessionOwner() }

type sessionRecord struct {
	Environment string `json:"environment"`
	Handle      contract.SessionHandle `json:"handle"`
	ExecutorVersion string             `json:"executorVersion"`
	Instance    string                 `json:"instance"`
	Workspace   string                 `json:"workspace"`
	// PreparedWorkspace is the attempt workspace directory the creating turn
	// executed in. Resumed turns reuse it so providers that anchor durable
	// conversation state to a working directory keep continuity.
	PreparedWorkspace string `json:"preparedWorkspace,omitempty"`
}

type localSessionTurnIntent struct {
	AttemptID string    `json:"attemptId"`
	Executor  string    `json:"executor"`
	Mode      string    `json:"mode"`
	StartedAt time.Time `json:"startedAt"`
}

type localSessionTurnReceipt struct {
	AttemptID         string                  `json:"attemptId"`
	Executor          string                  `json:"executor"`
	Mode              string                  `json:"mode"`
	Handle            *contract.SessionHandle `json:"handle,omitempty"`
	ProviderCompleted bool                    `json:"providerCompleted"`
	RecordedAt        time.Time               `json:"recordedAt"`
	Completion        *remoteCompletion       `json:"completion,omitempty"`
}

func (s *ScriptExecutor) sessionPath(executor, id string) string {
	key := sha256.Sum256([]byte(executor + "\x00" + id))
	return filepath.Join(s.workBase, "sessions", fmt.Sprintf("%x.json", key))
}

func (s *ScriptExecutor) sessionIntentPath(attemptID string) string {
	if attemptID == "" {
		return ""
	}
	return filepath.Join(s.workBase, "session-intents", safePathPart(attemptID)+".json")
}

func (s *ScriptExecutor) sessionReceiptPath(attemptID string) string {
	if attemptID == "" {
		return ""
	}
	return filepath.Join(s.workBase, "session-receipts", safePathPart(attemptID)+".json")
}

func writeAtomicWorkerJSON(path string, v any) error {
	if path == "" {
		return nil
	}
	if err := makeWorkerDirectory(filepath.Dir(path)); err != nil {
		return err
	}
	raw, err := json.Marshal(v)
	if err != nil {
		return err
	}
	tmp, err := os.CreateTemp(filepath.Dir(path), ".worker-state-*")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name())
	_, writeErr := tmp.Write(raw)
	syncErr := tmp.Sync()
	closeErr := tmp.Close()
	if err := errors.Join(writeErr, syncErr, closeErr); err != nil {
		return err
	}
	if err := os.Rename(tmp.Name(), path); err != nil {
		return err
	}
	return syncWorkerDirectory(filepath.Dir(path))
}

func syncWorkerDirectory(path string) error {
	dir, err := os.Open(path)
	if err != nil {
		return err
	}
	defer dir.Close()
	return dir.Sync()
}

// Sync newly created directory entries before relying on files inside them.
func makeWorkerDirectory(path string) error {
	parent := filepath.Dir(path)
	info, err := os.Stat(path)
	if errors.Is(err, os.ErrNotExist) {
		if err := makeWorkerDirectory(parent); err != nil {
			return err
		}
		if err := os.Mkdir(path, 0o700); err != nil && !errors.Is(err, os.ErrExist) {
			return err
		}
	} else if err != nil {
		return err
	} else if !info.IsDir() {
		return errors.New("worker state path is not a directory")
	}
	// Sync the parent on retries too. An earlier mkdir may have succeeded
	// before its directory sync failed.
	return syncWorkerDirectory(parent)
}

// executeSession fences local mutable state across attempts and processes.
// Removing the checkpoint before a nonmultiplexed prompt ensures a crashed or
// cancelled turn cannot later be presented as a known conversation checkpoint.
func (s *ScriptExecutor) executeSession(req ExecuteRequest) (ExecuteResult, error) {
	if req.Action == "steer" {
		// The adapter owns the live transport. Never acquire or mutate the turn
		// checkpoint while delivering an out-of-band message.
		if req.Session == nil || req.Session.Handle == nil {
			return ExecuteResult{Error: "steer requires an owned session"}, nil
		}
		h := req.Session.Handle
		if h.OwnerWorker != s.sessionOwner() || h.OwnerEnvironment != s.SessionEnvironment() {
			return ExecuteResult{Error: "session owner unavailable"}, nil
		}
		// Read-only: keep steering inside the conversation's anchored working
		// directory without acquiring or mutating the turn checkpoint.
		if raw, readErr := os.ReadFile(s.sessionPath(req.Executor, h.ID)); readErr == nil {
			var record sessionRecord
			if json.Unmarshal(raw, &record) == nil && record.Handle.Equal(*h) && record.PreparedWorkspace != "" {
				req.preparedWorkspace = record.PreparedWorkspace
			}
		}
		return s.execute(req, nil)
	}
	if req.Session == nil {
		result, err := s.execute(req, nil)
		if result.Session != nil || result.SessionUnavailable {
			return ExecuteResult{Error: "adapter returned unsolicited session metadata"}, nil
		}
		return result, err
	}
	manifest, err := s.Descriptor(req.Executor)
	if err != nil {
		return ExecuteResult{}, err
	}
	if err := CheckAdapterCapabilities(req, manifest); err != nil {
		return ExecuteResult{}, incompatibleRequirements(req, manifest, err)
	}
	if optionalSessionUnavailable(req, manifest) {
		req.Session = nil
		result, err := s.executeSession(req)
		result.SessionUnavailable = result.WorkerStartedAt != nil
		return result, err
	}
	req, err = ApplyAuthorizedWorkspace(req, s.WorkerID, s.Workspaces, s.Workspace)
	if err != nil {
		return ExecuteResult{Error: err.Error()}, nil
	}
	var params struct {
		Isolation *isolationPolicy `json:"isolation"`
	}
	if len(req.Params) > 0 {
		if err := json.Unmarshal(req.Params, &params); err != nil {
			return ExecuteResult{Error: err.Error()}, nil
		}
	}
	authorization := s.Executors[req.Executor].Authorization
	if len(req.SecretRefs) != 0 && s.Executors[req.Executor].SessionConfigRevision == "" {
		return ExecuteResult{Error: "persistent session credential bindings require an operator sessionConfigRevision"}, nil
	}
	if (params.Isolation != nil && params.Isolation.Mode == "required") || (authorization != nil && authorization.Isolation == "required") {
		return ExecuteResult{Error: "persistent session cannot be dispatched under per-attempt scratch-only isolation; configure a persistent session environment or fresh stateless policy"}, nil
	}
	invocation, _ := json.Marshal([]any{req.Workspace, req.WorkspaceMode, params.Isolation})
	invocationEnvironment := fmt.Sprintf("%x", sha256.Sum256(invocation))
	owner := s.sessionOwner()
	environment := s.SessionEnvironment()
	ctx, cancel := s.attemptContext(req)
	defer cancel()
	req.Context = ctx
	var path string
	var priorRecordBytes []byte
	var release func()
	multiplex := manifest.Supports(contract.CapabilitySessionMultiplex)
	if req.Session.Mode == "resume" {
		handle := req.Session.Handle
		if handle.OwnerWorker != owner || handle.OwnerEnvironment != environment {
			return ExecuteResult{Error: "session owner worker or environment unavailable"}, nil
		}
		path = s.sessionPath(req.Executor, handle.ID)
		release, err = lockSession(ctx, path+".lock", multiplex)
		if err != nil {
			return ExecuteResult{Error: err.Error()}, nil
		}
		defer release()
		raw, readErr := os.ReadFile(path)
		var record sessionRecord
		if readErr != nil || json.Unmarshal(raw, &record) != nil || !record.Handle.Equal(*handle) || record.Environment != invocationEnvironment || record.ExecutorVersion != manifest.ExecutorVersion || record.Workspace != req.Workspace || (!handle.Recoverable && record.Instance != s.sessionInstance) {
			return ExecuteResult{Error: "session state missing, incompatible or unrecoverable; refusing to start a new conversation"}, nil
		}
		if record.PreparedWorkspace != "" {
			req.preparedWorkspace = record.PreparedWorkspace
		}
		if !time.Now().Before(handle.ExpiresAt) {
			return ExecuteResult{Error: "session expired"}, nil
		}
		priorRecordBytes = raw
		if !multiplex {
			if err := os.Remove(path); err != nil {
				return ExecuteResult{}, err
			}
		}
	}
	intentPath := s.sessionIntentPath(req.AttemptID)
	if err := writeAtomicWorkerJSON(intentPath, localSessionTurnIntent{
		AttemptID: req.AttemptID,
		Executor:  req.Executor,
		Mode:      req.Session.Mode,
		StartedAt: time.Now().UTC(),
	}); err != nil {
		if len(priorRecordBytes) != 0 && !multiplex {
			_ = os.WriteFile(path, priorRecordBytes, 0o600)
		}
		return ExecuteResult{Error: "persisting session turn intent: " + err.Error()}, nil
	}

	var preparedWorkspace string
	result, err := s.execute(req, &preparedWorkspace)
	fail := func(message string) (ExecuteResult, error) {
		if result.WorkerStartedAt == nil && path != "" && len(priorRecordBytes) > 0 && !multiplex {
			// Launch never happened; restore the pre-turn checkpoint so a safe
			// pre-launch failure does not destroy a valid prior conversation.
			_ = os.WriteFile(path, priorRecordBytes, 0o600)
			_ = os.Remove(intentPath)
		} else if path != "" && !(multiplex && req.Session.Mode == "resume") {
			_ = os.Remove(path)
		}
		result.Session = nil
		result.SessionUnavailable = false
		result.TurnCompleted = false
		result.Error = message
		return result, err
	}
	if result.SessionUnavailable {
		if req.Session.Mode != "create" || !req.Session.AllowStateless || result.Session != nil || result.TurnCompleted || len(result.AcknowledgedInputs) != 0 {
			return fail("adapter returned invalid stateless fallback metadata")
		}
		if removeErr := os.Remove(intentPath); removeErr != nil && !errors.Is(removeErr, os.ErrNotExist) {
			return fail("clearing stateless fallback intent: " + removeErr.Error())
		}
		return result, err
	}
	// Preserve session continuity on confirmed provider turn completion even when
	// downstream declared output collection fails (e.g. missing output file).
	if err != nil || (result.Error != "" && !result.TurnCompleted) {
		return fail(result.Error)
	}
	if result.Session == nil {
		return fail("adapter did not return the requested session; conversation continuity unavailable")
	}
	handle := *result.Session
	handle.OwnerWorker, handle.OwnerEnvironment = owner, environment
	result.Session = &handle
	result.TurnCompleted = true
	if err := handle.Validate(); err != nil {
		return fail(err.Error())
	}
	if handle.Executor != req.Executor || !time.Now().Before(handle.ExpiresAt) {
		return fail("adapter returned an incompatible or expired session")
	}
	if req.Session.Mode == "resume" && !handle.Equal(*req.Session.Handle) {
		return fail("adapter changed the resumed session; refusing false conversation continuity")
	}
	if req.Session.Mode == "create" {
		path = s.sessionPath(req.Executor, handle.ID)
		release, err = lockSession(ctx, path+".lock", false)
		if err != nil {
			result.Session = nil
			result.TurnCompleted = false
			result.Error = err.Error()
			return result, nil
		}
		defer release()
		if _, err := os.Stat(path); !os.IsNotExist(err) {
			result.Session = nil
			result.TurnCompleted = false
			result.Error = "adapter returned an existing session for create"
			return result, nil
		}
	}
	if !(multiplex && req.Session.Mode == "resume") {
		record := sessionRecord{Environment: invocationEnvironment, ExecutorVersion: manifest.ExecutorVersion, Handle: handle, Instance: s.sessionInstance, Workspace: req.Workspace, PreparedWorkspace: preparedWorkspace}
		if err := writeAtomicWorkerJSON(path, record); err != nil {
			return fail(err.Error())
		}
	}
	receipt := localSessionTurnReceipt{
		AttemptID:         req.AttemptID,
		Executor:          req.Executor,
		Mode:              req.Session.Mode,
		Handle:            &handle,
		ProviderCompleted: true,
		RecordedAt:        time.Now().UTC(),
	}
	if a := req.sessionAssignment; a != nil {
		receipt.Completion = &remoteCompletion{
			AssignmentID: a.AssignmentID, RunID: a.RunID, ActivationID: a.ActivationID,
			AttemptID: a.AttemptID, CoordinatorEpoch: a.CoordinatorEpoch, Generation: a.Generation,
			State: "failed", Session: &handle, TurnCompleted: true, EvidenceOnly: true,
			FirstOutputAt: result.FirstOutputAt, WorkerStartedAt: result.WorkerStartedAt,
			Error: &remoteError{Code: "session_outputs_unavailable", Message: "provider turn completed before the worker could persist its workflow outputs"},
		}
	}
	if err := writeAtomicWorkerJSON(s.sessionReceiptPath(req.AttemptID), receipt); err != nil {
		if req.sessionAssignment != nil {
			// The full completion outbox can still retain the confirmed turn.
			result.Error = "persisting session turn receipt: " + err.Error()
			return result, nil
		}
		return fail("persisting session turn receipt: " + err.Error())
	}
	if intentPath != "" {
		_ = os.Remove(intentPath)
	}
	return result, nil
}

// ExclusiveDispatchKeys includes implicit workspace and session reservations.
// The coordinator conservatively serializes even multiplex-capable adapters;
// local workers can use shared session locks only with an explicit adapter declaration.
func ExclusiveDispatchKeys(req ExecuteRequest) []string {
	keys := append([]string(nil), req.ConcurrencyKeys...)
	if req.WorkspaceMode == "shared-write" && req.Action != "poll" && req.Action != "reconcile" {
		// Workspace IDs are canonicalized by operator authorization, including
		// aliases. The owner scopes identities to independent worker worktrees.
		raw, _ := json.Marshal([]string{req.WorkspaceWorkerID, req.WorkspaceID})
		keys = append(keys, fmt.Sprintf("muxlio:workspace:%x", sha256.Sum256(raw)))
	}
	if req.Session != nil && req.Session.Mode == "resume" && req.Session.Handle != nil {
		h := req.Session.Handle
		raw, _ := json.Marshal([]string{h.Executor, h.OwnerWorker, h.OwnerEnvironment, h.ID})
		keys = append(keys, fmt.Sprintf("muxlio:session:%x", sha256.Sum256(raw)))
	}
	return keys
}

// MatchWorkerDispatch adds nonportable session ownership to generic matching.
func MatchWorkerDispatch(workerID, executor string, raw []byte, caps []state.WorkerCapability, labels map[string]string) bool {
	return ExplainWorkerDispatch(workerID, executor, raw, caps, labels) == nil
}

// ExplainWorkerDispatch includes workspace and nonportable session ownership.
func ExplainWorkerDispatch(workerID, executor string, raw []byte, caps []state.WorkerCapability, labels map[string]string) *DispatchMismatch {
	var req ExecuteRequest
	if contract.DecodeJSON(raw, &req) != nil {
		return mismatch("invalid_execution_request", "Invalid execution request.")
	}
	if IsAnyAgent(executor) {
		if len(CompatibleAgents(req, state.Worker{ID: workerID, Capabilities: caps, Labels: labels})) > 0 {
			return nil
		}
		return mismatch("no_compatible_agent", "Register a ready agent satisfying the execution requirements and policy.")
	}
	if req.WorkspaceID != "" && req.WorkspaceMode != "empty" && req.Action != "poll" && req.Action != "reconcile" {
		if req.WorkspaceWorkerID != workerID || labels[WorkspaceIdentityLabelPrefix+req.WorkspaceID] != "true" {
			return mismatch("workspace_owner_mismatch", "Select the worker that owns and advertises this workspace.")
		}
	}
	if req.WorkspaceDigest != "" && req.WorkspaceMode != "empty" && req.Action != "poll" && req.Action != "reconcile" && labels[WorkspaceDigestLabelPrefix+req.WorkspaceID] != req.WorkspaceDigest {
		return mismatch("workspace_revision_mismatch", "Provision and advertise the matching prepared workspace content revision.")
	}
	if req.Session != nil && req.Session.Mode == "resume" {
		h := req.Session.Handle
		if h == nil || h.OwnerWorker != workerID || h.OwnerEnvironment != labels[SessionEnvironmentLabel] {
			return mismatch("session_owner_mismatch", "Resume on the original worker and session environment.")
		}
	}
	return ExplainDispatch(executor, raw, caps, labels)
}
