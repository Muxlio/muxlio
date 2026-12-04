package environments

import (
	"context"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/muxlio/muxlio-core/internal/state"
	"github.com/muxlio/muxlio-core/internal/storage/sqlite"
)

type blockCreateProvider struct {
	mu        sync.Mutex
	sandboxes map[string]bool
	created   chan struct{}
	once      sync.Once
}

func (p *blockCreateProvider) Inspect(_ context.Context, sandboxName string) (*ProviderResource, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if !p.sandboxes[sandboxName] {
		return nil, nil
	}
	return &ProviderResource{SandboxName: sandboxName, OwnershipMarker: "marker", Running: true}, nil
}

func (p *blockCreateProvider) Create(ctx context.Context, spec CreateSpec) (ProviderResource, error) {
	p.once.Do(func() { close(p.created) })
	<-ctx.Done()
	return ProviderResource{}, ctx.Err()
}

func (p *blockCreateProvider) Destroy(_ context.Context, sandboxName, _ string) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	delete(p.sandboxes, sandboxName)
	return nil
}

func testRuntimeProfile(coordinatorURL string) RuntimeProfile {
	return RuntimeProfile{
		Runtime:             RuntimeDockerSandbox,
		BaseWorkload:        "shell",
		AllowedCapabilities: []string{"command"},
		Network: EnvironmentNetworkPolicy{
			CoordinatorEndpoint: coordinatorURL,
		},
		SupervisorIsolation: state.SupervisorIsolationTrustedSandboxOnly,
		Limits: EnvironmentLimits{
			MaxConcurrent:      4,
			MaxLifetimeSeconds: 3600,
		},
	}
}

func TestEnsureRunEnvironmentContextCancelDuringCreateCleansUp(t *testing.T) {
	store, err := sqlite.Open(filepath.Join(t.TempDir(), "muxlio.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()

	profName := "cancel-test"
	prof := testRuntimeProfile("http://127.0.0.1:7600")
	prov := &blockCreateProvider{sandboxes: make(map[string]bool), created: make(chan struct{})}
	mgr := &Manager{
		Store:               store,
		Provider:            prov,
		Profiles:            map[string]RuntimeProfile{profName: prof},
		ReadinessTimeout:    time.Second,
		ReadinessPollPeriod: 5 * time.Millisecond,
	}

	run := &state.Run{
		SubmissionMetadata: state.SubmissionMetadata{EnvironmentProfile: profName},
		ID:                 "run_cancel_create",
		WorkflowName:       "wf",
		State:              "running",
		CreatedAt:          time.Now().UTC(),
		UpdatedAt:          time.Now().UTC(),
	}
	if err := store.CreateRun(run); err != nil {
		t.Fatal(err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() {
		_, err := mgr.EnsureRunEnvironment(ctx, run, 1)
		done <- err
	}()
	select {
	case <-prov.created:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for Create")
	}
	cancel()

	select {
	case err := <-done:
		if err == nil {
			t.Fatal("expected context cancellation error")
		}
	case <-time.After(5 * time.Second):
		t.Fatal("EnsureRunEnvironment did not return after cancel")
	}

	envID := DeterministicEnvironmentID(run.ID, 1)
	env, err := store.GetEnvironment(envID)
	if err != nil {
		t.Fatal(err)
	}
	if env == nil {
		t.Fatal("expected environment record")
	}
	if env.State != state.EnvStateDestroyed {
		t.Fatalf("expected destroyed environment after cancelled create, got state %q", env.State)
	}
}

func TestEnsureRunEnvironmentContextCancelDuringReadinessCleansUp(t *testing.T) {
	store, err := sqlite.Open(filepath.Join(t.TempDir(), "muxlio.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()

	profName := "cancel-readiness"
	prof := testRuntimeProfile("http://127.0.0.1:7600")
	prov := &recordingProvider{sandboxes: make(map[string]string)}
	mgr := &Manager{
		Store:               store,
		Provider:            prov,
		Profiles:            map[string]RuntimeProfile{profName: prof},
		ReadinessTimeout:    30 * time.Second,
		ReadinessPollPeriod: 5 * time.Millisecond,
	}

	run := &state.Run{
		SubmissionMetadata: state.SubmissionMetadata{EnvironmentProfile: profName},
		ID:                 "run_cancel_ready",
		WorkflowName:       "wf",
		State:              "running",
		CreatedAt:          time.Now().UTC(),
		UpdatedAt:          time.Now().UTC(),
	}
	if err := store.CreateRun(run); err != nil {
		t.Fatal(err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() {
		_, err := mgr.EnsureRunEnvironment(ctx, run, 1)
		done <- err
	}()
	time.Sleep(50 * time.Millisecond)
	cancel()

	select {
	case err := <-done:
		if err == nil {
			t.Fatal("expected context cancellation error")
		}
	case <-time.After(5 * time.Second):
		t.Fatal("EnsureRunEnvironment did not return after cancel")
	}

	sbxName := DeterministicSandboxName(run.ID, 1)
	prov.mu.Lock()
	_, sandboxLeft := prov.sandboxes[sbxName]
	prov.mu.Unlock()
	if sandboxLeft {
		t.Fatalf("expected owned sandbox %q removed after cancel", sbxName)
	}

	envID := DeterministicEnvironmentID(run.ID, 1)
	env, err := store.GetEnvironment(envID)
	if err != nil {
		t.Fatal(err)
	}
	if env == nil || env.State != state.EnvStateDestroyed {
		t.Fatalf("expected destroyed environment after readiness cancel, got %+v", env)
	}
}

type recordingProvider struct {
	mu        sync.Mutex
	sandboxes map[string]string // name -> ownership marker
}

func (p *recordingProvider) Inspect(_ context.Context, sandboxName string) (*ProviderResource, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	marker, ok := p.sandboxes[sandboxName]
	if !ok {
		return nil, nil
	}
	return &ProviderResource{SandboxName: sandboxName, OwnershipMarker: marker, Running: true}, nil
}

func (p *recordingProvider) Create(_ context.Context, spec CreateSpec) (ProviderResource, error) {
	p.mu.Lock()
	p.sandboxes[spec.SandboxName] = spec.OwnershipMarker
	p.mu.Unlock()
	return ProviderResource{
		ResourceID:      "fake:" + spec.SandboxName,
		SandboxName:     spec.SandboxName,
		OwnershipMarker: spec.OwnershipMarker,
		WorkspacePath:   "/workspace",
		Running:         true,
	}, nil
}

func (p *recordingProvider) Destroy(_ context.Context, sandboxName, expectedOwnershipMarker string) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	if marker, ok := p.sandboxes[sandboxName]; !ok || marker != expectedOwnershipMarker {
		return ErrForeignSandbox
	}
	delete(p.sandboxes, sandboxName)
	return nil
}
func TestEnvironmentLifetimeFencesWorkBeforeCancellingEngine(t *testing.T) {
	for name, open := range map[string]func(*testing.T) StoreDeps{
		"memory": func(*testing.T) StoreDeps { return state.New() },
		"sqlite": func(t *testing.T) StoreDeps {
			store, err := sqlite.Open(filepath.Join(t.TempDir(), "expiry.db"))
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = store.Close() })
			return store
		},
	} {
		t.Run(name, func(t *testing.T) {
			store := open(t)
			must := func(err error) {
				t.Helper()
				if err != nil {
					t.Fatal(err)
				}
			}
			now := time.Now()
			must(store.CreateRun(&state.Run{ID: "run"}))
			must(store.SaveEnvironment(state.ManagedEnvironment{
				ID: "env", RunID: "run", Generation: 1, State: state.EnvStateProvisioning,
				SandboxName: "sandbox", OwnershipMarker: "marker", ExpiresAt: now.Add(-time.Second),
			}))
			must(store.CreateActivation(&state.Activation{ID: "act", RunID: "run", NodeID: "node", State: "running"}))
			provider := &recordingProvider{sandboxes: map[string]string{"sandbox": "marker"}}
			cancelled := false
			manager := &Manager{Store: store, Provider: provider, CancelEngine: func(id string) {
				cancelled = true
				run, err := store.GetRun(id)
				if err != nil || run.State != "failed" {
					t.Fatalf("run before engine cancellation = %+v, %v", run, err)
				}
				act, err := store.GetActivation("act")
				if err != nil || act.State != "cancelled" {
					t.Fatalf("activation before engine cancellation = %+v, %v", act, err)
				}
			}}
			must(manager.ReconcileAll(context.Background()))
			env, err := store.GetEnvironment("env")
			if err != nil || env == nil || env.State != state.EnvStateDestroyed || !cancelled {
				t.Fatalf("expired environment = %+v, engine cancelled = %v, error = %v", env, cancelled, err)
			}
		})
	}
}
