package api

import (
	"encoding/json"
	"fmt"
	"strings"
	"time"

	"github.com/muxlio/muxlio-core/internal/plan"
	"github.com/muxlio/muxlio-core/internal/workers"
)

// WorkspaceAuthorizationError reports submission preflight failures without
// creating a run or granting filesystem authority to an input path.
type WorkspaceAuthorizationError struct{ Message string }

func (e WorkspaceAuthorizationError) Error() string { return e.Message }
func (e WorkspaceAuthorizationError) ProtocolError() (int, string, string) {
	return 400, "MUXLIO_WORKSPACE_UNAUTHORIZED", e.Message
}

func (c *Coordinator) BindDynamicWorkspace(id string, binding workers.WorkspaceBinding) {
	c.dynamicWsMu.Lock()
	defer c.dynamicWsMu.Unlock()
	if c.dynamicWorkspaces == nil {
		c.dynamicWorkspaces = make(workers.WorkspaceRegistry)
	}
	c.dynamicWorkspaces[id] = binding
}

func (c *Coordinator) UnbindDynamicWorkspace(id string) {
	c.dynamicWsMu.Lock()
	defer c.dynamicWsMu.Unlock()
	delete(c.dynamicWorkspaces, id)
}

func (c *Coordinator) RemoveWorkspaceBinding(id string) {
	c.dynamicWsMu.Lock()
	defer c.dynamicWsMu.Unlock()
	delete(c.dynamicWorkspaces, id)
	if _, exists := c.workspaces[id]; exists {
		next := make(workers.WorkspaceRegistry, len(c.workspaces)-1)
		for k, v := range c.workspaces {
			if k != id {
				next[k] = v
			}
		}
		c.workspaces = next
	}
}

// SetWorkspaces replaces the configured (base) workspace registry with a
// clone of reg. Callers outside the coordinator must use it (rather than
// assigning a registry directly) so the map is never shared with or mutated
// concurrently with workspaceRegistry readers.
func (c *Coordinator) SetWorkspaces(reg workers.WorkspaceRegistry) {
	c.dynamicWsMu.Lock()
	defer c.dynamicWsMu.Unlock()
	c.workspaces = cloneWorkspaceRegistry(reg)
}

func (c *Coordinator) ResolveHostWorkspaceSource(workspaceID string) (string, string, error) {
	// Consult the merged registry so workspaces added live through the
	// catalog API resolve here too, not only startup-configured ones.
	reg := c.workspaceRegistry()
	if len(reg) == 0 {
		return "", "", fmt.Errorf("workspace %q is not configured", workspaceID)
	}
	canon, binding, err := reg.Resolve(workspaceID)
	if err != nil {
		return "", "", err
	}
	// Ephemeral per-run environment bindings live in the merged registry
	// too, but they are execution sandboxes, not operator-configured host
	// sources: never resolve one as another run's environment source.
	if strings.HasPrefix(canon, "__env_ws__:") {
		return "", "", fmt.Errorf("workspace %q is not configured", workspaceID)
	}
	return canon, binding.Path, nil
}

func cloneWorkspaceRegistry(in workers.WorkspaceRegistry) workers.WorkspaceRegistry {
	return in.Clone()
}

func (c *Coordinator) workspaceRegistry() workers.WorkspaceRegistry {
	// Clone both the base registry and the dynamic overlay while holding
	// the read lock; merging after unlocking would race with concurrent
	// Bind/UnbindDynamicWorkspace writers on the dynamic map.
	c.dynamicWsMu.RLock()
	base := cloneWorkspaceRegistry(c.workspaces)
	dyn := cloneWorkspaceRegistry(c.dynamicWorkspaces)
	c.dynamicWsMu.RUnlock()

	if len(dyn) == 0 {
		return base
	}
	merged := make(workers.WorkspaceRegistry, len(base)+len(dyn))
	for k, v := range base {
		merged[k] = v
	}
	for k, v := range dyn {
		merged[k] = v
	}
	return merged
}

// WorkspaceRegistrySnapshot returns a merged copy of the configured and
// dynamically bound workspace registries.
func (c *Coordinator) WorkspaceRegistrySnapshot() workers.WorkspaceRegistry {
	return c.workspaceRegistry()
}

// AuthorizePlanWorkspaceForEnvironment validates workspace authority for a run
// that provisions a managed environmentProfile. Unlike host execution, omitting
// workspaceId is valid (empty sandbox directory), and source workspaces do not
// require their host worker to be currently online before sandbox provisioning.
func (c *Coordinator) AuthorizePlanWorkspaceForEnvironment(p *plan.Plan, input json.RawMessage) error {
	if err := p.VerifyDigest(); err != nil {
		return err
	}
	var inputs map[string]any
	_ = json.Unmarshal(input, &inputs)
	if err := workers.CheckWorkspaceInput(inputs, "", false); err != nil {
		return WorkspaceAuthorizationError{err.Error()}
	}
	if p.WorkspaceID == "" {
		return nil
	}
	req, err := c.authorizeDispatchWorkspace(workers.ExecuteRequest{
		WorkspaceID:     p.WorkspaceID,
		WorkspaceDigest: p.WorkspaceDigest,
		Inputs:          inputs,
	}, false)
	if err != nil {
		return WorkspaceAuthorizationError{err.Error()}
	}
	if p.WorkspaceID != req.WorkspaceID {
		p.WorkspaceID = req.WorkspaceID
		_, err = p.ComputeDigest()
	}
	return err
}

// planNeedsWorkspace reports whether any execute node runs outside an empty
// sandbox, i.e. submission must pin a host workspace identity.
func planNeedsWorkspace(p *plan.Plan) bool {
	if p == nil {
		return false
	}
	for _, graph := range p.Subgraphs {
		for _, node := range graph.Nodes {
			if node.Kind == "execute" && node.WorkspaceMode != "empty" {
				return true
			}
		}
	}
	return false
}

// validationWorkspace resolves an omitted workspace ID to the reserved
// default for authority validation when the plan needs a workspace and one
// is configured. It does not mutate the plan; run creation still pins the
// identity via AuthorizePlanWorkspace. Without this, submission-time
// allowlist checks would evaluate "" (always permitted) and restricted
// callers would only fail late at dispatch instead of at submission.
//
// Exception: under an environment profile that permits empty sandboxes, an
// omitted workspaceId means "no host source" (AuthorizePlanWorkspaceFor-
// Environment accepts "" as the empty sandbox), never the reserved
// default, so it must not acquire a default-permission requirement.
func (c *Coordinator) validationWorkspace(ws string, p *plan.Plan, environmentProfile string) string {
	if ws != "" || c == nil || !planNeedsWorkspace(p) {
		return ws
	}
	if environmentProfile != "" {
		if prof, ok := c.EnvironmentProfiles[environmentProfile]; ok && prof.PermitsSourceMode("empty") {
			return ws
		}
	}
	if canon, _, err := c.workspaceRegistry().Resolve(workers.DefaultWorkspaceID); err == nil {
		return canon
	}
	return ws
}

// AuthorizePlanWorkspace pins the canonical identity into the immutable plan
// stored with the run. Aliases never produce a second run workspace identity.
func (c *Coordinator) AuthorizePlanWorkspace(p *plan.Plan, input json.RawMessage) error {
	if err := p.VerifyDigest(); err != nil {
		return err
	}
	registry := c.workspaceRegistry()
	id := p.WorkspaceID
	needsWorkspace := planNeedsWorkspace(p)
	if !needsWorkspace {
		if id != "" {
			canonical, _, err := registry.Resolve(id)
			if err != nil {
				return WorkspaceAuthorizationError{err.Error()}
			}
			if p.WorkspaceID != canonical {
				p.WorkspaceID = canonical
				_, err = p.ComputeDigest()
				return err
			}
		}
		return nil
	}
	var inputs map[string]any
	_ = json.Unmarshal(input, &inputs)
	req, err := c.authorizeWorkspace(workers.ExecuteRequest{WorkspaceID: id, WorkspaceDigest: p.WorkspaceDigest, Inputs: inputs})
	if err != nil {
		return WorkspaceAuthorizationError{err.Error()}
	}
	// Resolve statically known workspace inputs before creating the run. Ports
	// that depend on earlier outputs are checked again before dispatch.
	for _, graph := range p.Subgraphs {
		for _, node := range graph.Nodes {
			binding, ok := node.Inputs["workspace"]
			if !ok || node.Kind != "execute" || node.WorkspaceMode == "empty" {
				continue
			}
			value, resolveErr := binding.Resolve(&plan.EvalContext{Input: inputs})
			if resolveErr != nil {
				continue
			}
			if _, err := c.authorizeWorkspace(workers.ExecuteRequest{WorkspaceID: req.WorkspaceID, WorkspaceDigest: p.WorkspaceDigest, Inputs: map[string]any{"workspace": value}}); err != nil {
				return WorkspaceAuthorizationError{err.Error()}
			}
		}
	}
	if p.WorkspaceID != req.WorkspaceID {
		p.WorkspaceID = req.WorkspaceID
		_, err = p.ComputeDigest()
	}
	return err
}

func (c *Coordinator) authorizeWorkspace(req workers.ExecuteRequest) (workers.ExecuteRequest, error) {
	return c.authorizeDispatchWorkspace(req, true)
}

func (c *Coordinator) authorizeDispatchWorkspace(req workers.ExecuteRequest, checkAvailability bool) (workers.ExecuteRequest, error) {
	registry := c.workspaceRegistry()
	if req.WorkspaceMode == "empty" || req.Action == "poll" || req.Action == "reconcile" {
		return req, nil
	}
	// An omitted workspaceId means the reserved default workspace when one is
	// configured; absent and explicit "default" therefore authorize (and
	// pin) identically, including digest-pinned plans (the digest is then
	// validated against the default binding below). Resolution also matches
	// a binding that merely aliases "default".
	if req.WorkspaceID == "" {
		if _, _, err := registry.Resolve(workers.DefaultWorkspaceID); err == nil {
			req.WorkspaceID = workers.DefaultWorkspaceID
		}
	}
	if req.WorkspaceDigest != "" && req.WorkspaceID == "" {
		return req, fmt.Errorf("workspaceDigest requires an explicit workspaceId")
	}
	if req.WorkspaceID == "" && len(registry) == 0 {
		return req, workers.CheckWorkspaceInput(req.Inputs, "", false)
	}
	id, binding, err := registry.Resolve(req.WorkspaceID)
	if err != nil {
		return req, err
	}
	if err := workers.ValidateWorkspaceDigest(req.WorkspaceDigest); err != nil {
		return req, err
	}
	if req.WorkspaceDigest != binding.Digest {
		return req, fmt.Errorf("workspace %q prepared digest does not match the plan; pin workspaceDigest and provision matching contents", id)
	}
	req.WorkspaceID, req.WorkspaceWorkerID = id, binding.WorkerID
	if binding.WorkerID == "local" {
		// Validate input path aliases without shipping coordinator paths to a
		// different host. The worker independently repeats this preflight.
		if _, err := workers.ApplyAuthorizedWorkspace(req, "local", registry, ""); err != nil {
			return req, fmt.Errorf("workspace %q could not be prepared on its owning worker; check the binding, inputs, and prepared contents", id)
		}
		return req, nil
	}
	if err := workers.CheckWorkspaceInput(req.Inputs, binding.Path, false); err != nil {
		return req, err
	}
	if !checkAvailability {
		return req, nil
	}
	if c.store != nil {
		available, err := c.store.ListWorkers(time.Now().Add(-c.heartbeat))
		if err != nil {
			return req, fmt.Errorf("could not check the owning worker for workspace %q", id)
		}
		for _, worker := range available {
			if worker.ID != binding.WorkerID {
				continue
			}
			if worker.Labels[workers.WorkspaceIdentityLabelPrefix+id] != "true" {
				return req, fmt.Errorf("owning worker %q does not advertise workspace %q. Configure and advertise the binding on that worker", binding.WorkerID, id)
			}
			if req.WorkspaceDigest != "" && worker.Labels[workers.WorkspaceDigestLabelPrefix+id] != req.WorkspaceDigest {
				return req, fmt.Errorf("owning worker %q advertises a mismatched digest for workspace %q. Provision and advertise the plan's pinned contents", binding.WorkerID, id)
			}
			return req, nil
		}
	}
	return req, fmt.Errorf("workspace %q has no available owning worker %q. Confirm the worker is registered and sending heartbeats", id, binding.WorkerID)
}

// ResolveRunWorkspaceID resolves current aliases for discovery. Unknown selectors
// remain exact metadata filters so retained runs outlive their execution bindings.
// It grants no filesystem authority and performs no execution.
func (c *Coordinator) ResolveRunWorkspaceID(id string) (string, error) {
	registry := c.workspaceRegistry()
	if err := registry.Validate(); err != nil {
		return "", err
	}
	if canonical, _, err := registry.Resolve(id); err == nil {
		return canonical, nil
	}
	return id, nil
}
