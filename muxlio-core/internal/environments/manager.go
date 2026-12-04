package environments

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/muxlio/muxlio-core/internal/state"
	"github.com/muxlio/muxlio-core/internal/workers"
)

// StoreDeps aggregates the durable store capabilities used by Manager for
// F10 provisioning and F11 recovery, retention, and ordered cleanup.
type StoreDeps interface {
	state.Store
	state.EnvironmentStore
}

// WorkerReadyProbe lists live registered workers on the coordinator.
type WorkerReadyProbe interface {
	ListWorkers(since time.Time) ([]state.Worker, error)
}

// RunFencer cancels and fences active assignments for a run during cleanup or lifetime expiry.
type RunFencer interface {
	CancelRunWork(runID string) error
	TransitionRunState(runID string, from []string, to string) (bool, error)
}

// Manager coordinates F10 run-scoped Docker Sandbox provisioning and F11
// recovery, retention, hard-lifetime enforcement, and ordered cleanup.
type Manager struct {
	mu                  sync.Mutex
	environmentLocks    map[string]*environmentLock
	Store               StoreDeps
	Provider            Provider
	Profiles            map[string]RuntimeProfile
	ResolveHostSource   func(workspaceID string) (canonicalID, hostPath string, err error)
	BindWorkspace       func(boundWorkspaceID string, binding workers.WorkspaceBinding)
	UnbindWorkspace     func(boundWorkspaceID string)
	ExportHook          func(ctx context.Context, env state.ManagedEnvironment) error
	CancelEngine        func(runID string)
	ReadinessTimeout    time.Duration
	ReadinessPollPeriod time.Duration
	Now                 func() time.Time
}

type environmentLock struct {
	mu   sync.Mutex
	refs int
}

func (m *Manager) lockEnvironment(id string) func() {
	m.mu.Lock()
	if m.environmentLocks == nil {
		m.environmentLocks = make(map[string]*environmentLock)
	}
	lock := m.environmentLocks[id]
	if lock == nil {
		lock = &environmentLock{}
		m.environmentLocks[id] = lock
	}
	lock.refs++
	m.mu.Unlock()
	lock.mu.Lock()
	return func() {
		lock.mu.Unlock()
		m.mu.Lock()
		lock.refs--
		if lock.refs == 0 {
			delete(m.environmentLocks, id)
		}
		m.mu.Unlock()
	}
}

func (m *Manager) now() time.Time {
	if m.Now != nil {
		return m.Now().UTC()
	}
	return time.Now().UTC()
}

func (m *Manager) readinessTimeout() time.Duration {
	if m.ReadinessTimeout > 0 {
		return m.ReadinessTimeout
	}
	return 30 * time.Second
}

func (m *Manager) readinessPoll() time.Duration {
	if m.ReadinessPollPeriod > 0 {
		return m.ReadinessPollPeriod
	}
	return 25 * time.Millisecond
}

// ValidateProvisioner checks available backend capabilities without creating resources.
func (m *Manager) ValidateProvisioner(ctx context.Context, profile RuntimeProfile) error {
	if m == nil || m.Provider == nil {
		return errors.New("managed environment provisioner is unavailable")
	}
	if checker, ok := m.Provider.(interface {
		CheckProfile(context.Context, RuntimeProfile) error
	}); ok {
		return checker.CheckProfile(ctx, profile)
	}
	return nil
}

// DeterministicEnvironmentID derives a stable environment ID from (runID, generation).
func DeterministicEnvironmentID(runID string, generation int) string {
	if generation <= 0 {
		generation = 1
	}
	return fmt.Sprintf("env_%s_g%d", runID, generation)
}

// DeterministicSandboxName derives a stable Docker Sandbox name from (runID, generation).
func DeterministicSandboxName(runID string, generation int) string {
	if generation <= 0 {
		generation = 1
	}
	sum := sha256.Sum256([]byte(fmt.Sprintf("muxlio-sbx:%s:%d", runID, generation)))
	return "muxlio-" + hex.EncodeToString(sum[:8])
}

func issueScopedBootstrap(es state.WorkerEnrollmentStore, workerID string, auth state.WorkerAuthority, now time.Time) (bootstrapID, rawToken string, err error) {
	var raw [24]byte
	if _, err := rand.Read(raw[:]); err != nil {
		return "", "", err
	}
	rawToken = "mxl_wb_" + hex.EncodeToString(raw[:])
	sum := sha256.Sum256([]byte("muxlio-worker-bootstrap-v1:" + rawToken))
	tokenHash := hex.EncodeToString(sum[:])

	var idBytes [8]byte
	_, _ = rand.Read(idBytes[:])
	bootstrapID = "enroll_" + hex.EncodeToString(idBytes[:])

	if _, err := es.IssueWorkerEnrollment(bootstrapID, workerID, tokenHash, "environment-manager", auth, now.Add(15*time.Minute), now, true); err != nil {
		return "", "", err
	}
	return bootstrapID, rawToken, nil
}

// EnsureRunEnvironment provisions (or idempotently recovers after restart) the
// run-scoped Docker Sandbox and blocks until its F07-enrolled worker is ready.
func (m *Manager) EnsureRunEnvironment(ctx context.Context, run *state.Run, generation int) (*state.ManagedEnvironment, error) {
	if run == nil || strings.TrimSpace(run.EnvironmentProfile) == "" {
		return nil, nil
	}
	if m.Provider == nil {
		return nil, fmt.Errorf("MUXLIO_ENVIRONMENT_UNAVAILABLE: managed environment provider is not configured")
	}
	if generation <= 0 {
		generation = 1
	}

	profName := strings.TrimSpace(run.EnvironmentProfile)
	prof, exists := m.Profiles[profName]
	if !exists {
		return nil, fmt.Errorf("MUXLIO_ENVIRONMENT_PROFILE_UNKNOWN: environment profile %q is not configured", profName)
	}
	if err := prof.Validate(profName); err != nil {
		return nil, fmt.Errorf("MUXLIO_ENVIRONMENT_PROFILE_INVALID: %w", err)
	}
	norm := prof.Normalized()
	profRev := norm.Revision()

	// Resolve authorized source workspace (never accept untrusted paths from workflow input).
	var canonicalSourceWS, hostSourcePath string
	sourceMode := SourceModeEmpty
	if strings.TrimSpace(run.WorkspaceID) != "" {
		if m.ResolveHostSource == nil {
			return nil, fmt.Errorf("MUXLIO_WORKSPACE_UNAUTHORIZED: workspace resolution unavailable for managed environment")
		}
		var err error
		canonicalSourceWS, hostSourcePath, err = m.ResolveHostSource(run.WorkspaceID)
		if err != nil {
			return nil, fmt.Errorf("MUXLIO_WORKSPACE_UNAUTHORIZED: %w", err)
		}
		sourceMode = norm.SourceMaterialization.DefaultMode
		if sourceMode == SourceModeEmpty {
			sourceMode = SourceModeSnapshot
		}
	} else if !norm.PermitsSourceMode(SourceModeEmpty) {
		sourceMode = norm.SourceMaterialization.DefaultMode
	}
	if !norm.PermitsSourceMode(sourceMode) {
		return nil, fmt.Errorf("MUXLIO_ENVIRONMENT_SOURCE_DENIED: profile %q does not permit source mode %q", profName, sourceMode)
	}

	now := m.now()
	envID := DeterministicEnvironmentID(run.ID, generation)
	unlock := m.lockEnvironment(envID)
	defer unlock()
	sbxName := DeterministicSandboxName(run.ID, generation)
	var ownerProof [32]byte
	if _, err := rand.Read(ownerProof[:]); err != nil {
		return nil, fmt.Errorf("generating environment ownership proof: %w", err)
	}
	ownerMarker := hex.EncodeToString(ownerProof[:])
	workerID := "sbx-wkr-" + strings.TrimPrefix(sbxName, "muxlio-")
	boundWS := "__env_ws__:" + envID
	sbxWSPath := norm.SourceMaterialization.WorkspaceRoot

	initial := state.ManagedEnvironment{
		ID:                           envID,
		RunID:                        run.ID,
		Generation:                   generation,
		ProfileName:                  profName,
		ProfileRevision:              profRev,
		Provider:                     RuntimeDockerSandbox,
		SandboxName:                  sbxName,
		OwnershipMarker:              ownerMarker,
		SourceWorkspaceID:            canonicalSourceWS,
		BoundWorkspaceID:             boundWS,
		SourceMode:                   sourceMode,
		SandboxWorkspacePath:         sbxWSPath,
		WorkerID:                     workerID,
		State:                        state.EnvStateProvisioning,
		ArtifactTransferGraceSeconds: norm.Limits.ArtifactTransferGraceSeconds,
		ExpiresAt:                    now.Add(time.Duration(norm.Limits.MaxLifetimeSeconds) * time.Second),
		CreatedAt:                    now,
		UpdatedAt:                    now,
	}

	env, existed, err := m.Store.ReserveEnvironment(initial, norm.Limits.MaxConcurrent)
	if err != nil {
		return nil, fmt.Errorf("MUXLIO_ENVIRONMENT_QUOTA_EXCEEDED: %w", err)
	}
	if existed && env.State == state.EnvStateReady {
		if env.ProfileRevision != profRev {
			return nil, fmt.Errorf("MUXLIO_ENVIRONMENT_PROFILE_CHANGED: running environment uses another profile revision")
		}
		// Rebind workspace in memory if coordinator restarted!
		if m.BindWorkspace != nil {
			m.BindWorkspace(env.BoundWorkspaceID, workers.WorkspaceBinding{
				WorkerID: env.WorkerID,
				Path:     env.SandboxWorkspacePath,
			})
		}
		return &env, nil
	}
	if existed && (env.State == state.EnvStateDestroyed || env.State == state.EnvStateCleaningUp || env.State == state.EnvStateCleanupPending) {
		return nil, fmt.Errorf("MUXLIO_ENVIRONMENT_CLOSED: environment %q is already in state %q", env.ID, env.State)
	}

	if ctx.Err() != nil {
		_ = m.cleanupEnvironment(context.Background(), env.ID, false)
		return nil, ctx.Err()
	}
	if env.ProfileRevision != profRev {
		return nil, fmt.Errorf("MUXLIO_ENVIRONMENT_PROFILE_CHANGED: provisioning intent uses another profile revision")
	}
	if err := m.ValidateProvisioner(ctx, norm); err != nil {
		return nil, fmt.Errorf("MUXLIO_ENVIRONMENT_UNAVAILABLE: %w", err)
	}

	// Reconcile provider state before creating: never adopt an unrelated foreign sandbox!
	inspected, err := m.Provider.Inspect(ctx, env.SandboxName)
	if err != nil {
		env.State = state.EnvStateFailed
		env.LastError = err.Error()
		env.UpdatedAt = m.now()
		_ = m.Store.SaveEnvironment(env)
		return nil, fmt.Errorf("MUXLIO_ENVIRONMENT_PROVISION_FAILED: %w", err)
	}
	if inspected != nil && inspected.OwnershipMarker != env.OwnershipMarker {
		// Do NOT touch or delete the foreign sandbox; release our reservation cleanly as failed!
		env.State = state.EnvStateFailed
		env.LastError = ErrForeignSandbox.Error()
		env.UpdatedAt = m.now()
		_ = m.Store.SaveEnvironment(env)
		return nil, fmt.Errorf("MUXLIO_ENVIRONMENT_FOREIGN_CONFLICT: %w", ErrForeignSandbox)
	}

	// Enroll worker via F07 single-use bootstrap credential if not already live.
	var bootstrapToken string
	workerAlreadyLive := m.isWorkerReady(env.WorkerID, norm)
	if !workerAlreadyLive {
		es, ok := m.Store.(state.WorkerEnrollmentStore)
		if !ok {
			return nil, fmt.Errorf("MUXLIO_ENVIRONMENT_PROVISION_FAILED: worker enrollment store unavailable")
		}
		allowedWS := []string{env.BoundWorkspaceID}
		if env.SourceWorkspaceID != "" {
			allowedWS = append(allowedWS, env.SourceWorkspaceID)
		}
		auth := state.WorkerAuthority{
			MaxCapacity:         2,
			AllowedCapabilities: append([]string(nil), norm.AllowedCapabilities...),
			ApprovedLabels: map[string]string{
				"muxlio.dev/environment":                                    env.ID,
				workers.WorkspaceIdentityLabelPrefix + env.BoundWorkspaceID: "true",
			},
			AllowedWorkspaces:   allowedWS,
			EnvironmentID:       env.ID,
			RunID:               run.ID,
			SupervisorIsolation: norm.SupervisorIsolation,
		}
		for _, backend := range norm.IsolationBackends {
			auth.ApprovedLabels[workers.IsolationLabelPrefix+backend] = "true"
		}
		bID, tok, bErr := issueScopedBootstrap(es, env.WorkerID, auth, m.now())
		if bErr != nil {
			env.State = state.EnvStateFailed
			env.LastError = bErr.Error()
			env.UpdatedAt = m.now()
			_ = m.Store.SaveEnvironment(env)
			return nil, fmt.Errorf("MUXLIO_ENVIRONMENT_PROVISION_FAILED: %w", bErr)
		}
		env.BootstrapID = bID
		bootstrapToken = tok
		env.UpdatedAt = m.now()
		_ = m.Store.SaveEnvironment(env)
	}

	if inspected == nil || !workerAlreadyLive {
		created, cErr := m.Provider.Create(ctx, CreateSpec{
			EnvironmentID:        env.ID,
			SandboxName:          env.SandboxName,
			OwnershipMarker:      env.OwnershipMarker,
			ProfileName:          profName,
			Profile:              norm,
			SourceMode:           env.SourceMode,
			HostSourcePath:       hostSourcePath,
			SandboxWorkspacePath: env.SandboxWorkspacePath,
			WorkerID:             env.WorkerID,
			BootstrapToken:       bootstrapToken,
		})
		if cErr != nil {
			if ctx.Err() != nil {
				_ = m.cleanupEnvironment(context.Background(), env.ID, false)
				return nil, ctx.Err()
			}
			env.LastError = cErr.Error()
			env.UpdatedAt = m.now()
			if errors.Is(cErr, ErrForeignSandbox) {
				env.State = state.EnvStateFailed
				_ = m.Store.SaveEnvironment(env)
				return nil, fmt.Errorf("MUXLIO_ENVIRONMENT_FOREIGN_CONFLICT: %w", cErr)
			}
			_ = m.Store.SaveEnvironment(env)
			_ = m.cleanupEnvironment(context.Background(), env.ID, false)
			return nil, fmt.Errorf("MUXLIO_ENVIRONMENT_PROVISION_FAILED: %w", cErr)
		}
		env.ProviderResourceID = created.ResourceID
		if created.WorkspacePath != "" {
			env.SandboxWorkspacePath = created.WorkspacePath
		}
		env.UpdatedAt = m.now()
		_ = m.Store.SaveEnvironment(env)
	}

	// Wait for worker registration and capability readiness verification before launching any steps!
	waitCtx, cancel := context.WithTimeout(ctx, m.readinessTimeout())
	defer cancel()
	for {
		if waitCtx.Err() != nil {
			if ctx.Err() != nil {
				_ = m.cleanupEnvironment(context.Background(), env.ID, false)
				return nil, ctx.Err()
			}
			env.LastError = "sandbox worker failed readiness verification within timeout"
			env.UpdatedAt = m.now()
			_ = m.Store.SaveEnvironment(env)
			_ = m.cleanupEnvironment(context.Background(), env.ID, false)
			return nil, fmt.Errorf("MUXLIO_ENVIRONMENT_NOT_READY: %s", env.LastError)
		}
		ready, reason := m.verifyWorkerReadiness(env.WorkerID, norm)
		if ready {
			break
		}
		if reason != "" && strings.HasPrefix(reason, "fatal:") {
			env.LastError = strings.TrimPrefix(reason, "fatal:")
			env.UpdatedAt = m.now()
			_ = m.Store.SaveEnvironment(env)
			_ = m.cleanupEnvironment(context.Background(), env.ID, false)
			return nil, fmt.Errorf("MUXLIO_ENVIRONMENT_NOT_READY: %s", env.LastError)
		}
		select {
		case <-waitCtx.Done():
		case <-time.After(m.readinessPoll()):
		}
	}

	if m.BindWorkspace != nil {
		m.BindWorkspace(env.BoundWorkspaceID, workers.WorkspaceBinding{
			WorkerID: env.WorkerID,
			Path:     env.SandboxWorkspacePath,
		})
	}
	readyNow := m.now()
	env.State = state.EnvStateReady
	env.ReadyAt = &readyNow
	env.LastError = ""
	env.UpdatedAt = readyNow
	if err := m.Store.SaveEnvironment(env); err != nil {
		return nil, err
	}
	_ = m.Store.AppendEvent(run.ID, "environment.ready", env.ID, map[string]any{
		"profile":         env.ProfileName,
		"profileRevision": env.ProfileRevision,
		"sandboxName":     env.SandboxName,
		"workerId":        env.WorkerID,
		"sourceMode":      env.SourceMode,
	})
	return &env, nil
}

func (m *Manager) isWorkerReady(workerID string, norm RuntimeProfile) bool {
	ok, _ := m.verifyWorkerReadiness(workerID, norm)
	return ok
}

func (m *Manager) verifyWorkerReadiness(workerID string, norm RuntimeProfile) (bool, string) {
	probe, ok := m.Store.(WorkerReadyProbe)
	if !ok {
		return false, ""
	}
	live, err := probe.ListWorkers(m.now().Add(-90 * time.Second))
	if err != nil {
		return false, ""
	}
	for _, w := range live {
		if w.ID != workerID {
			continue
		}
		if w.Draining {
			return false, "fatal:enrolled sandbox worker is draining"
		}
		byCap := make(map[string]state.WorkerCapability, len(w.Capabilities))
		for _, c := range w.Capabilities {
			byCap[c.Name] = c
		}
		for _, expected := range norm.AllowedCapabilities {
			got, present := byCap[expected]
			if !present {
				return false, fmt.Sprintf("fatal:sandbox worker %q missing expected capability %q", workerID, expected)
			}
			if got.Readiness != nil && !got.Readiness.Ready {
				msg := "readiness checks failed"
				if failed := got.Readiness.Failed(); len(failed) > 0 {
					msg = failed[0].Message
				}
				return false, fmt.Sprintf("fatal:sandbox worker %q capability %q reported unready (%s)", workerID, expected, msg)
			}
			if wantVer := norm.RunnerVersions[expected]; wantVer != "" {
				matches := false
				for _, version := range got.Readiness.RunnerVersions() {
					matches = matches || version == wantVer
				}
				if !matches {
					return false, fmt.Sprintf("fatal:sandbox worker %q capability %q did not report pinned runner version %q", workerID, expected, wantVer)
				}
			}
		}
		return true, ""
	}
	return false, ""
}

// CheckEnvironmentLiveForDispatch is called before each step dispatch on a run
// with a managed environment to block new dispatches if lifetime expired or destroyed.
func (m *Manager) CheckEnvironmentLiveForDispatch(runID string) error {
	env, err := m.Store.GetRunEnvironment(runID, 0)
	if err != nil || env == nil {
		return err
	}
	now := m.now()
	if !now.Before(env.ExpiresAt) {
		return fmt.Errorf("MUXLIO_ENVIRONMENT_LIFETIME_EXPIRED: managed environment %q exceeded maxLifetimeSeconds", env.ID)
	}
	if env.State != state.EnvStateReady {
		return fmt.Errorf("MUXLIO_ENVIRONMENT_UNAVAILABLE: managed environment %q is in state %q", env.ID, env.State)
	}
	return nil
}

// OnRunTerminal transitions a run's managed environment upon run completion,
// applying F11 on-failure retention when configured or ordered cleanup otherwise.
func (m *Manager) OnRunTerminal(ctx context.Context, run *state.Run, generation int) error {
	if run == nil || strings.TrimSpace(run.EnvironmentProfile) == "" {
		return nil
	}
	unlock := m.lockEnvironment(DeterministicEnvironmentID(run.ID, generation))
	defer unlock()
	env, err := m.Store.GetRunEnvironment(run.ID, generation)
	if err != nil || env == nil {
		return err
	}
	if env.State == state.EnvStateDestroyed {
		return nil
	}
	prof := m.Profiles[env.ProfileName].Normalized()
	now := m.now()

	if (run.State == "failed" || run.State == "cancelled") &&
		prof.Limits.RetentionPolicy == RetentionOnFailure &&
		prof.Limits.OnFailureTTLSeconds > 0 &&
		now.Before(env.ExpiresAt) {
		// Fence assignments and revoke worker credentials so retained sandbox cannot
		// mutate run results, while keeping the sandbox inspectable until RetainUntil!
		if fencer, ok := m.Store.(RunFencer); ok {
			if err := fencer.CancelRunWork(run.ID); err != nil {
				return m.scheduleCleanupRetry(env, now, err)
			}
		}
		held, err := m.settleArtifactDrain(env, now, false, retentionArtifactHold)
		if held || err != nil {
			return err
		}
		if es, ok := m.Store.(state.WorkerEnrollmentStore); ok {
			if err := es.RevokeWorkerIdentity(env.WorkerID, "environment-retention", "fenced during on-failure retention", now); err != nil {
				return m.scheduleCleanupRetry(env, now, err)
			}
		}
		m.invalidateEnvironmentSessions(run.ID, env.WorkerID, env.ID, "environment_retained_fenced", now)
		retainUntil := now.Add(time.Duration(prof.Limits.OnFailureTTLSeconds) * time.Second)
		if retainUntil.After(env.ExpiresAt) {
			retainUntil = env.ExpiresAt
		}
		env.State = state.EnvStateRetaining
		env.NextCleanupAt = nil
		if !env.LostOutputs {
			env.LastError = ""
		}
		env.RetainUntil = &retainUntil
		env.UpdatedAt = now
		if err := m.Store.SaveEnvironment(*env); err != nil {
			return err
		}
		_ = m.Store.AppendEvent(run.ID, "environment.retained", env.ID, map[string]any{
			"retainUntil": retainUntil.Format(time.RFC3339),
			"reason":      run.State,
		})
		return nil
	}

	return m.cleanupEnvironment(ctx, env.ID, false)
}

func (m *Manager) invalidateEnvironmentSessions(runID, workerID, envID, reason string, now time.Time) {
	bindings, err := m.Store.ListSessionBindings(runID)
	if err != nil {
		return
	}
	for _, b := range bindings {
		expected := b
		ownsWorker := b.OwnerWorker == workerID || (b.Handle != nil && b.Handle.OwnerWorker == workerID)
		ownsEnv := b.OwnerEnvironment == envID || (b.Handle != nil && b.Handle.OwnerEnvironment == envID)
		if !ownsWorker && !ownsEnv {
			continue
		}
		if b.State == state.SessionBindingInvalidated {
			continue
		}
		b.State = state.SessionBindingInvalidated
		b.Reason = reason
		b.InFlightAttemptID = ""
		b.UpdatedAt = now
		_ = m.Store.CompareAndSaveSessionBinding(b, &expected)
	}
}

func (m *Manager) hasUnsettledEffectsOrTransfers(env state.ManagedEnvironment) (bool, string) {
	attempts, err := m.Store.ListExecutionAttempts(env.RunID, "")
	if err != nil {
		return true, "execution_evidence_unavailable"
	}
	settled := make(map[string]bool, len(attempts))
	for _, a := range attempts {
		if a.State == "awaiting_reconciliation" || a.AwaitReconciliationReason != "" {
			return true, "awaiting_external_effect_reconciliation"
		}
		if a.State == "succeeded" || a.State == "failed" || a.State == "cancelled" || a.State == "resolved" {
			settled[a.ID] = true
		}
	}
	assignments, err := m.Store.ListAssignments(env.RunID)
	if err != nil {
		return true, "execution_evidence_unavailable"
	}
	for _, as := range assignments {
		if (as.State == "active" || as.State == "uncertain") && !settled[as.AttemptID] {
			return true, "awaiting_external_effect_reconciliation"
		}
	}
	return false, ""
}

const retentionArtifactHold = "waiting for assignment artifact uploads before retention"

func (m *Manager) settleArtifactDrain(env *state.ManagedEnvironment, now time.Time, force bool, holdReason string) (bool, error) {
	transfers, ok := m.Store.(interface {
		ArtifactDrainStatus(runID, workerID string, now time.Time, force bool) (time.Time, bool, error)
	})
	if !ok {
		return false, nil
	}
	deadline, lost, err := transfers.ArtifactDrainStatus(env.RunID, env.WorkerID, now, force)
	if err != nil {
		return false, m.scheduleCleanupRetry(env, now, err)
	}
	if !deadline.IsZero() {
		retryAt := now.Add(minDuration(deadline.Sub(now), 2*time.Second))
		env.State, env.NextCleanupAt, env.LastError = state.EnvStateCleanupPending, &retryAt, holdReason
		env.UpdatedAt = now
		return true, m.Store.SaveEnvironment(*env)
	}
	if lost && !env.LostOutputs {
		env.LostOutputs = true
		env.LastError = "assignment artifact uploads did not finish during cleanup"
		_ = m.Store.AppendEvent(env.RunID, "environment.output_loss_reported", env.ID, map[string]any{
			"error": env.LastError, "forceOverride": force,
		})
	}
	return false, nil
}

// CleanupEnvironment executes F11 ordered teardown:
// stop new assignments -> fence active work -> bounded artifact/effect export ->
// revoke worker -> invalidate sessions -> destroy owned sandbox -> verify absence -> release quota.
func (m *Manager) CleanupEnvironment(ctx context.Context, envID string, forceOverride bool) error {
	unlock := m.lockEnvironment(envID)
	defer unlock()
	return m.cleanupEnvironment(ctx, envID, forceOverride)
}

func (m *Manager) cleanupEnvironment(ctx context.Context, envID string, forceOverride bool) error {
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	env, err := m.Store.GetEnvironment(envID)
	if err != nil || env == nil {
		return err
	}
	if env.State == state.EnvStateDestroyed {
		return nil
	}

	now := m.now()
	if env.State == state.EnvStateCleanupPending && env.NextCleanupAt != nil && now.Before(*env.NextCleanupAt) && !forceOverride {
		return nil
	}
	prof := m.Profiles[env.ProfileName].Normalized()
	grace := time.Duration(prof.Limits.ArtifactTransferGraceSeconds) * time.Second
	if grace <= 0 {
		grace = 30 * time.Second
	}

	// 1 & 2. Stop new assignments & fence active work before revoking transfer or destroying.
	env.State = state.EnvStateCleaningUp
	env.UpdatedAt = now
	if err := m.Store.SaveEnvironment(*env); err != nil {
		return err
	}
	if m.UnbindWorkspace != nil && env.BoundWorkspaceID != "" {
		m.UnbindWorkspace(env.BoundWorkspaceID)
	}
	if fencer, ok := m.Store.(RunFencer); ok {
		if err := fencer.CancelRunWork(env.RunID); err != nil {
			return m.scheduleCleanupRetry(env, now, err)
		}
	}

	held, err := m.settleArtifactDrain(env, now, forceOverride, "waiting for assignment artifact uploads before cleanup")
	if held || err != nil {
		return err
	}

	// 3. Complete bounded artifact export & check unknown external effects.
	if m.ExportHook != nil {
		if exportErr := m.ExportHook(ctx, *env); exportErr != nil {
			if !forceOverride && env.CleanupAttempts == 0 {
				retryAt := now.Add(minDuration(grace, 5*time.Second))
				env.State = state.EnvStateCleanupPending
				env.CleanupAttempts++
				env.NextCleanupAt = &retryAt
				env.LastError = "artifact export failed: " + exportErr.Error()
				env.UpdatedAt = now
				_ = m.Store.SaveEnvironment(*env)
				return exportErr
			}
			// Bounded grace exhausted or operator force override: record explicit lostOutputs!
			env.LostOutputs = true
			env.LastError = "lost outputs during cleanup: " + exportErr.Error()
			_ = m.Store.AppendEvent(env.RunID, "environment.output_loss_reported", env.ID, map[string]any{
				"error":         exportErr.Error(),
				"forceOverride": forceOverride,
			})
		}
	}
	if unsettled, reason := m.hasUnsettledEffectsOrTransfers(*env); unsettled && !forceOverride {
		if now.Before(env.UpdatedAt.Add(grace)) && env.CleanupAttempts == 0 {
			retryAt := now.Add(grace)
			env.State = state.EnvStateCleanupPending
			env.CleanupAttempts++
			env.NextCleanupAt = &retryAt
			env.LastError = "holding environment for bounded grace: " + reason
			env.UpdatedAt = now
			_ = m.Store.SaveEnvironment(*env)
			return nil
		}
	}

	// 4. Revoke worker access (F07) and invalidate F04 sessions!
	if es, ok := m.Store.(state.WorkerEnrollmentStore); ok && env.WorkerID != "" {
		if err := es.RevokeWorkerIdentity(env.WorkerID, "environment-cleanup", "managed environment destroyed", now); err != nil {
			return m.scheduleCleanupRetry(env, now, err)
		}
	}
	m.invalidateEnvironmentSessions(env.RunID, env.WorkerID, env.ID, "environment_destroyed", now)

	// 5. Destroy owned sandbox via provider (never delete foreign resources!).
	if m.Provider == nil {
		return m.scheduleCleanupRetry(env, now, errors.New("managed environment provisioner is unavailable"))
	}
	if err := m.Provider.Destroy(ctx, env.SandboxName, env.OwnershipMarker); err != nil {
		if errors.Is(err, ErrForeignSandbox) {
			env.State, env.LastError, env.UpdatedAt = state.EnvStateFailed, err.Error(), now
			_ = m.Store.SaveEnvironment(*env)
			return err
		}
		return m.scheduleCleanupRetry(env, now, err)
	}
	stillThere, err := m.Provider.Inspect(ctx, env.SandboxName)
	if err != nil {
		return m.scheduleCleanupRetry(env, now, err)
	}
	if stillThere != nil {
		return m.scheduleCleanupRetry(env, now, fmt.Errorf("sandbox %q still present after destroy", env.SandboxName))
	}

	// 7. Mark destroyed and release concurrency quota.
	destroyedNow := m.now()
	env.State = state.EnvStateDestroyed
	env.DestroyedAt = &destroyedNow
	env.NextCleanupAt = nil
	env.UpdatedAt = destroyedNow
	if !env.LostOutputs {
		env.LastError = ""
	}
	if err := m.Store.SaveEnvironment(*env); err != nil {
		return err
	}
	_ = m.Store.AppendEvent(env.RunID, "environment.destroyed", env.ID, map[string]any{
		"lostOutputs": env.LostOutputs,
	})
	return nil
}

func (m *Manager) scheduleCleanupRetry(env *state.ManagedEnvironment, now time.Time, cause error) error {
	env.CleanupAttempts++
	shift := env.CleanupAttempts - 1
	if shift > 6 {
		shift = 6
	}
	backoff := time.Duration(1<<shift) * time.Second
	retryAt := now.Add(backoff)
	env.State = state.EnvStateCleanupPending
	env.NextCleanupAt = &retryAt
	env.LastError = cause.Error()
	env.UpdatedAt = now
	_ = m.Store.SaveEnvironment(*env)
	_ = m.Store.AppendEvent(env.RunID, "environment.cleanup_pending", env.ID, map[string]any{
		"attempt": env.CleanupAttempts,
		"error":   cause.Error(),
		"retryAt": retryAt.Format(time.RFC3339),
	})
	return cause
}

// ReconcileAll runs on coordinator startup and periodically to enforce hard
// lifetimes, expire on-failure retentions, recover interrupted provisioning/destroy,
// and retry pending cleanups with bounded backoff.
func (m *Manager) ReconcileAll(ctx context.Context) error {
	if m == nil || m.Store == nil {
		return nil
	}
	active, err := m.Store.ListEnvironments("", true)
	if err != nil {
		return err
	}
	now := m.now()
	var firstErr error
	for _, env := range active {
		run, _ := m.Store.GetRun(env.RunID)

		// 1. Hard lifetime expiration (even for running / waiting / paused runs!).
		if !now.Before(env.ExpiresAt) {
			m.invalidateEnvironmentSessions(env.RunID, env.WorkerID, env.ID, "environment_lifetime_expired", now)
			if run != nil && !state.IsTerminalState(run.State) {
				if fencer, ok := m.Store.(RunFencer); ok {
					_ = fencer.CancelRunWork(env.RunID)
					_, _ = fencer.TransitionRunState(env.RunID, []string{"created", "running", "waiting", "paused"}, "failed")
				}
				_ = m.Store.AppendEvent(env.RunID, "environment.lifetime_expired", env.ID, map[string]any{
					"expiresAt": env.ExpiresAt.Format(time.RFC3339),
				})
			}
			if m.CancelEngine != nil {
				m.CancelEngine(env.RunID)
			}
			if cErr := m.CleanupEnvironment(ctx, env.ID, false); cErr != nil && firstErr == nil {
				firstErr = cErr
			}
			continue
		}

		// 2. Retention TTL expiration.
		if env.State == state.EnvStateRetaining && env.RetainUntil != nil && !now.Before(*env.RetainUntil) {
			if cErr := m.CleanupEnvironment(ctx, env.ID, false); cErr != nil && firstErr == nil {
				firstErr = cErr
			}
			continue
		}

		// 3. Pending cleanup backoff elapsed.
		if env.State == state.EnvStateCleanupPending || env.State == state.EnvStateCleaningUp {
			if env.NextCleanupAt == nil || !now.Before(*env.NextCleanupAt) {
				var cleanupErr error
				if env.LastError == retentionArtifactHold && run != nil {
					cleanupErr = m.OnRunTerminal(ctx, run, env.Generation)
				} else {
					cleanupErr = m.CleanupEnvironment(ctx, env.ID, false)
				}
				if cleanupErr != nil && firstErr == nil {
					firstErr = cleanupErr
				}
			}
			continue
		}

		// 4. Orphaned provisioning/ready environment whose run is already terminal or missing.
		if (env.State == state.EnvStateProvisioning || env.State == state.EnvStateReady) && (run == nil || state.IsTerminalState(run.State)) {
			_ = m.Store.AppendEvent(env.RunID, "environment.orphan_reconciled", env.ID, map[string]any{
				"priorState": env.State,
			})
			if run != nil {
				if oErr := m.OnRunTerminal(ctx, run, env.Generation); oErr != nil && firstErr == nil {
					firstErr = oErr
				}
			} else {
				if cErr := m.CleanupEnvironment(ctx, env.ID, false); cErr != nil && firstErr == nil {
					firstErr = cErr
				}
			}
		}
	}
	return firstErr
}

func minDuration(a, b time.Duration) time.Duration {
	if a < b {
		return a
	}
	return b
}
