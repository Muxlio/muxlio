package api

import (
	"context"
	"encoding/json"
	"path/filepath"
	"testing"
	"time"

	"github.com/muxlio/muxlio-core/internal/environments"
	"github.com/muxlio/muxlio-core/internal/plan"
	"github.com/muxlio/muxlio-core/internal/state"
	"github.com/muxlio/muxlio-core/internal/storage/sqlite"
	"github.com/muxlio/muxlio-core/internal/workers"
)

func TestWorkspaceSubmissionPreflight(t *testing.T) {
	root, outside := t.TempDir(), t.TempDir()
	c := &Coordinator{workspaces: workers.WorkspaceRegistry{
		"project": {WorkerID: "local", Path: root, Aliases: []string{"client-alias"}},
		"remote":  {WorkerID: "remote", Path: "/missing/worktree"},
	}}
	for _, tc := range []struct {
		name, id, mode string
		path           any
		wantError      bool
	}{
		{name: "alias", id: "client-alias", path: root},
		{name: "outside", id: "project", path: outside, wantError: true},
		{name: "relative", id: "project", path: ".", wantError: true},
		{name: "malformed", id: "project", path: 42, wantError: true},
		{name: "missing-id", wantError: true},
		{name: "unknown", id: "unknown", wantError: true},
		{name: "empty-needs-no-source", id: "remote", mode: "empty"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			node := plan.Node{ID: "work", Kind: "execute", Executor: "test", WorkspaceMode: tc.mode}
			if tc.path != nil {
				value, _ := json.Marshal(tc.path)
				node.Inputs = map[string]plan.Binding{"workspace": {Expr: &plan.Expr{Op: "literal", Value: value}}}
			}
			p := &plan.Plan{WorkspaceID: tc.id, Subgraphs: map[string]plan.Subgraph{"root": {Nodes: []plan.Node{node}}}}
			_, _ = p.ComputeDigest()
			err := c.AuthorizePlanWorkspace(p, json.RawMessage(`{}`))
			if (err != nil) != tc.wantError {
				t.Fatalf("preflight error = %v", err)
			}
			if err == nil {
				if err := p.VerifyDigest(); err != nil {
					t.Fatal(err)
				}
				if tc.id == "client-alias" && p.WorkspaceID != "project" {
					t.Fatal("alias not canonicalized")
				}
			}
		})
	}
	// Without operator authority, a client path cannot grant a workspace.
	if _, err := (&Coordinator{}).authorizeWorkspace(workers.ExecuteRequest{Inputs: map[string]any{"workspace": root}}); err == nil {
		t.Fatal("client path granted filesystem authority")
	}
}

// TestAuthorizePlanWorkspaceEmptyIDResolvesDefault pins the equivalence the
// workspace picker relies on: an omitted workspaceId resolves to the reserved
// default workspace and pins identically to an explicit "default".
func TestAuthorizePlanWorkspaceEmptyIDResolvesDefault(t *testing.T) {
	root := t.TempDir()
	c := &Coordinator{workspaces: workers.WorkspaceRegistry{
		"default": {WorkerID: "local", Path: root},
		"project": {WorkerID: "local", Path: t.TempDir()},
	}}
	newPlan := func(id string) *plan.Plan {
		node := plan.Node{ID: "work", Kind: "execute", Executor: "test"}
		p := &plan.Plan{WorkspaceID: id, Subgraphs: map[string]plan.Subgraph{"root": {Nodes: []plan.Node{node}}}}
		_, _ = p.ComputeDigest()
		return p
	}
	implicit := newPlan("")
	if err := c.AuthorizePlanWorkspace(implicit, json.RawMessage(`{}`)); err != nil {
		t.Fatal(err)
	}
	if implicit.WorkspaceID != "default" {
		t.Fatalf("empty workspaceId pinned %q, want default", implicit.WorkspaceID)
	}
	explicit := newPlan("default")
	if err := c.AuthorizePlanWorkspace(explicit, json.RawMessage(`{}`)); err != nil {
		t.Fatal(err)
	}
	if implicit.Digest != explicit.Digest {
		t.Fatalf("absent and explicit default digests differ: %q vs %q", implicit.Digest, explicit.Digest)
	}
	if err := implicit.VerifyDigest(); err != nil {
		t.Fatal(err)
	}
}

// TestAuthorizePlanWorkspaceOmittedIDWithDigestResolvesDefault pins that a
// digest-pinned plan with an omitted workspaceId resolves (and validates
// the digest against) the reserved default, identically to an explicit
// "default" — the digest check runs after omitted-ID resolution.
func TestAuthorizePlanWorkspaceOmittedIDWithDigestResolvesDefault(t *testing.T) {
	digest := "sha256:0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"
	store, err := sqlite.Open(filepath.Join(t.TempDir(), "coordinator.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	c := NewCoordinator(store)
	c.workspaces = workers.WorkspaceRegistry{"default": {WorkerID: "mini", Path: "/only/on/mini", Digest: digest}}
	if _, err := c.Register(WorkerRegistration{WorkerID: "mini", Capacity: 1, Labels: map[string]string{
		workers.WorkspaceIdentityLabelPrefix + "default": "true",
		workers.WorkspaceDigestLabelPrefix + "default":   digest,
	}}); err != nil {
		t.Fatal(err)
	}
	p := &plan.Plan{WorkspaceDigest: digest, Subgraphs: map[string]plan.Subgraph{"root": {Nodes: []plan.Node{{ID: "work", Kind: "execute", Executor: "generic"}}}}}
	_, _ = p.ComputeDigest()
	if err := c.AuthorizePlanWorkspace(p, json.RawMessage(`{}`)); err != nil {
		t.Fatal(err)
	}
	if p.WorkspaceID != "default" {
		t.Fatalf("omitted id with digest pinned %q, want default", p.WorkspaceID)
	}
	if err := p.VerifyDigest(); err != nil {
		t.Fatal(err)
	}
}

// TestValidationWorkspaceResolvesDefaultOnlyWhenNeeded pins the
// submission-time authority resolution: an omitted workspaceId validates
// against the reserved default only when the plan actually needs a host
// workspace and a default is configured.
func TestValidationWorkspaceResolvesDefaultOnlyWhenNeeded(t *testing.T) {
	c := &Coordinator{workspaces: workers.WorkspaceRegistry{"default": {WorkerID: "local", Path: t.TempDir()}}}
	needs := &plan.Plan{Subgraphs: map[string]plan.Subgraph{"root": {Nodes: []plan.Node{{ID: "work", Kind: "execute"}}}}}
	emptyOnly := &plan.Plan{Subgraphs: map[string]plan.Subgraph{"root": {Nodes: []plan.Node{{ID: "work", Kind: "execute", WorkspaceMode: "empty"}}}}}
	if got := c.validationWorkspace("", needs, ""); got != "default" {
		t.Fatalf("omitted id with workspace need resolved %q, want default", got)
	}
	if got := c.validationWorkspace("", emptyOnly, ""); got != "" {
		t.Fatalf("empty-mode plan resolved %q, want empty", got)
	}
	if got := c.validationWorkspace("project", needs, ""); got != "project" {
		t.Fatalf("explicit id resolved %q, want project", got)
	}
	noDefault := &Coordinator{workspaces: workers.WorkspaceRegistry{"project": {WorkerID: "local", Path: t.TempDir()}}}
	if got := noDefault.validationWorkspace("", needs, ""); got != "" {
		t.Fatalf("omitted id without configured default resolved %q, want empty", got)
	}
	var nilCoord *Coordinator
	if got := nilCoord.validationWorkspace("", needs, ""); got != "" {
		t.Fatalf("nil coordinator resolved %q, want empty", got)
	}
	// Under an empty-capable environment profile an omitted id means the
	// empty sandbox, never the reserved default; a snapshot/clone-only
	// profile still resolves the default as the source workspace.
	c.EnvironmentProfiles = map[string]environments.RuntimeProfile{
		"empty-ok": {SourceMaterialization: environments.SourceMaterializationRule{DefaultMode: "empty", AllowedModes: []string{"empty"}}},
		"snapshot": {SourceMaterialization: environments.SourceMaterializationRule{DefaultMode: "snapshot", AllowedModes: []string{"snapshot"}}},
	}
	if got := c.validationWorkspace("", needs, "empty-ok"); got != "" {
		t.Fatalf("empty-capable profile resolved %q, want empty", got)
	}
	if got := c.validationWorkspace("", needs, "snapshot"); got != "default" {
		t.Fatalf("snapshot-only profile resolved %q, want default", got)
	}
	// A binding that merely aliases "default" also makes an omitted id
	// resolve (to the binding's canonical ID).
	aliasDefault := &Coordinator{workspaces: workers.WorkspaceRegistry{"primary": {WorkerID: "local", Path: t.TempDir(), Aliases: []string{"default"}}}}
	if got := aliasDefault.validationWorkspace("", needs, ""); got != "primary" {
		t.Fatalf("alias-named default resolved %q, want primary", got)
	}
}

func TestRemoteDispatchOmitsCoordinatorWorkspace(t *testing.T) {
	store, err := sqlite.Open(filepath.Join(t.TempDir(), "coordinator.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	if err := store.CreateRun(&state.Run{ID: "run"}); err != nil {
		t.Fatal(err)
	}
	c := NewCoordinator(store)
	digest := "sha256:0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"
	c.workspaces = workers.WorkspaceRegistry{"project": {WorkerID: "worker", Path: "/coordinator/authorized", Digest: digest}}
	if _, err := c.Register(WorkerRegistration{WorkerID: "worker", Labels: map[string]string{workers.WorkspaceIdentityLabelPrefix + "project": "true", workers.WorkspaceDigestLabelPrefix + "project": digest}, Capacity: 1, Capabilities: []WorkerCapability{{Name: "test"}}}); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	defer func() { cancel(); <-done }()
	go func() {
		defer close(done)
		_, _ = c.Execute(workers.ExecuteRequest{WorkspaceID: "project", WorkspaceDigest: digest, Context: ctx, RunID: "run", ActivationID: "activation", AttemptID: "attempt", Executor: "test"})
	}()
	var assignment *WorkerAssignment
	deadline := time.Now().Add(time.Second)
	for assignment == nil && time.Now().Before(deadline) {
		assignment, err = c.NextAssignment("worker")
		if err != nil {
			t.Fatal(err)
		}
		if assignment == nil {
			time.Sleep(time.Millisecond)
		}
	}
	if assignment == nil {
		t.Fatal("no assignment")
	}
	var payload workers.ExecuteRequest
	if err := json.Unmarshal(assignment.Request, &payload); err != nil {
		t.Fatal(err)
	}
	if payload.WorkspaceDigest != digest || payload.WorkspaceWorkerID != "worker" {
		t.Fatal("durable dispatch lost content revision or worker placement")
	}
	if payload.Workspace != "" {
		t.Fatalf("dispatch included workspace %q", payload.Workspace)
	}
	cancel()
}

func TestWorkspaceWriteIdentityAcrossClients(t *testing.T) {
	root := t.TempDir()
	c := &Coordinator{workspaces: workers.WorkspaceRegistry{
		"project":     {WorkerID: "local", Path: root, Aliases: []string{"client-one", "client-two"}},
		"independent": {WorkerID: "local", Path: t.TempDir()},
	}}
	var keys []string
	for _, id := range []string{"client-one", "client-two", "independent"} {
		req, err := c.authorizeWorkspace(workers.ExecuteRequest{WorkspaceID: id, WorkspaceMode: "shared-write"})
		if err != nil {
			t.Fatal(err)
		}
		if err := workers.ValidateDispatchWorkspace(req); err != nil {
			t.Fatal(err)
		}
		keys = append(keys, workers.ExclusiveDispatchKeys(req)[0])
	}
	if keys[0] != keys[1] || keys[0] == keys[2] {
		t.Fatalf("workspace keys do not follow resolved authority: %v", keys)
	}
}

// TestCoordinatorWorkspacesGatedAccess pins that the base registry is
// only reachable through SetWorkspaces / WorkspaceRegistrySnapshot, both
// of which clone, so caller-side or snapshot-side mutation cannot retarget
// the coordinator's authority.
func TestCoordinatorWorkspacesGatedAccess(t *testing.T) {
	c := &Coordinator{}
	projectPath := t.TempDir()
	reg := workers.WorkspaceRegistry{"project": {WorkerID: "local", Path: projectPath}}
	c.SetWorkspaces(reg)
	reg["project"] = workers.WorkspaceBinding{WorkerID: "local", Path: "/elsewhere"}
	reg["injected"] = workers.WorkspaceBinding{WorkerID: "local", Path: "/injected"}

	snap := c.WorkspaceRegistrySnapshot()
	if got := snap["project"]; got.Path != projectPath {
		t.Fatalf("caller mutation leaked into coordinator: %+v", got)
	}
	if _, ok := snap["injected"]; ok {
		t.Fatalf("caller-injected workspace leaked into coordinator: %+v", snap)
	}
	snap["injected"] = workers.WorkspaceBinding{WorkerID: "local", Path: "/injected"}
	if _, ok := c.WorkspaceRegistrySnapshot()["injected"]; ok {
		t.Fatal("snapshot mutation leaked into coordinator")
	}

	c.SetWorkspaces(nil)
	if got := c.WorkspaceRegistrySnapshot(); len(got) != 0 {
		t.Fatalf("nil registry must clear the base, got %+v", got)
	}
	// Dynamic bindings still merge over an empty base.
	c.BindDynamicWorkspace("dynamic", workers.WorkspaceBinding{WorkerID: "local", Path: projectPath})
	if _, ok := c.WorkspaceRegistrySnapshot()["dynamic"]; !ok {
		t.Fatal("dynamic workspace must merge over the base registry")
	}
}

func TestPreparedWorkspaceSubmissionRevision(t *testing.T) {
	digest := "sha256:0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"
	store, err := sqlite.Open(filepath.Join(t.TempDir(), "coordinator.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	c := NewCoordinator(store)
	c.workspaces = workers.WorkspaceRegistry{"prepared": {WorkerID: "mini", Path: "/only/on/mini", Digest: digest}}
	labels := map[string]string{workers.WorkspaceIdentityLabelPrefix + "prepared": "true"}
	for _, advertised := range []string{"", "sha256:wrong", digest} {
		labels[workers.WorkspaceDigestLabelPrefix+"prepared"] = advertised
		if _, err := c.Register(WorkerRegistration{WorkerID: "mini", Capacity: 1, Labels: labels}); err != nil {
			t.Fatal(err)
		}
		for _, required := range []string{"", "bad", digest} {
			p := &plan.Plan{WorkspaceID: "prepared", WorkspaceDigest: required, Subgraphs: map[string]plan.Subgraph{"root": {Nodes: []plan.Node{{ID: "work", Kind: "execute", Executor: "generic"}}}}}
			_, _ = p.ComputeDigest()
			err := c.AuthorizePlanWorkspace(p, json.RawMessage(`{}`))
			wantOK := advertised == digest && required == digest
			if (err == nil) != wantOK {
				t.Fatalf("advertised=%q required=%q error=%v", advertised, required, err)
			}
			if err == nil && p.VerifyDigest() != nil {
				t.Fatal("authorization invalidated pinned plan")
			}
		}
	}
}
