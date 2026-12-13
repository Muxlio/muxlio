package workers

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
)

// WorkspaceBinding is operator authority, never a client-supplied path. A
// workspace has one owner; other machines must not substitute their checkout.
type WorkspaceBinding struct {
	// Digest pins prepared contents, independent of the worker-local path.
	Digest   string   `json:"digest,omitempty"`
	WorkerID string   `json:"workerId"`
	Path     string   `json:"path"`
	Aliases  []string `json:"aliases,omitempty"`
	// Keep the directory identity as well as its path. Recreating a checkout
	// at the same pathname must not retarget a running worker's authority.
	directoryInfo os.FileInfo
}

// DefaultWorkspaceID is the reserved workspace identity the server always
// ensures. An omitted workspaceId at submission resolves to it, so absent
// and explicit "default" authorize identically. It is the single source of
// truth for the reserved ID across the coordinator, CLI, and workers.
const DefaultWorkspaceID = "default"

type WorkspaceRegistry map[string]WorkspaceBinding

// Clone returns an independent copy of the registry: the map and each
// binding's Aliases slice are copied (the pinned directoryInfo identity is
// preserved) so the clone can be handed to an executor, a worker config, or
// a comparison baseline without aliasing the caller's authority. Mutating
// either registry afterwards never retargets the other. A nil registry
// clones to nil.
func (r WorkspaceRegistry) Clone() WorkspaceRegistry {
	if r == nil {
		return nil
	}
	out := make(WorkspaceRegistry, len(r))
	for id, binding := range r {
		if binding.Aliases != nil {
			binding.Aliases = append([]string(nil), binding.Aliases...)
		}
		out[id] = binding
	}
	return out
}

const WorkspaceIdentityLabelPrefix = "muxlio.dev/workspace-id/"

// CheckWorkspaceInput checks the conventional workspace port against operator
// authority. Remote client paths cannot be resolved on the coordinator host.
func CheckWorkspaceInput(inputs map[string]any, authorized string, local bool) error {
	input := workspaceFromExecuteInputs(inputs)
	if input == "" {
		if value, present := inputs["workspace"]; present && value != "" {
			return fmt.Errorf("workspace input must be an authorized absolute directory path")
		}
		return nil
	}
	if local {
		resolved, err := CanonicalWorkspace(input)
		if err != nil {
			return err
		}
		input = resolved
	}
	if input != authorized {
		return fmt.Errorf("input workspace %q is not authorized; select the project by workspaceId", input)
	}
	return nil
}

func (r WorkspaceRegistry) Validate() error {
	names := map[string]bool{}
	for id, binding := range r {
		if err := ValidateWorkspaceDigest(binding.Digest); err != nil {
			return err
		}
		for _, name := range append([]string{id}, binding.Aliases...) {
			if strings.TrimSpace(name) == "" || strings.ContainsAny(name, "/\\") || names[name] {
				return fmt.Errorf("invalid or duplicate workspace identity %q", name)
			}
			names[name] = true
		}
		if binding.WorkerID == "" || !filepath.IsAbs(binding.Path) {
			return fmt.Errorf("workspace %q requires a workerId and absolute path", id)
		}
	}
	return nil
}

func (r WorkspaceRegistry) Resolve(id string) (string, WorkspaceBinding, error) {
	if err := r.Validate(); err != nil {
		return "", WorkspaceBinding{}, err
	}
	for canonical, binding := range r {
		if id == canonical {
			return canonical, binding, nil
		}
		for _, alias := range binding.Aliases {
			if alias == id {
				return canonical, binding, nil
			}
		}
	}
	return "", WorkspaceBinding{}, fmt.Errorf("workspace %q is not authorized; request an operator-configured workspace ID", id)
}

// CanonicalWorkspace resolves the entire symlink chain and requires a directory.
func CanonicalWorkspace(path string) (string, error) {
	if !filepath.IsAbs(path) {
		return "", fmt.Errorf("workspace must be an absolute path")
	}
	resolved, err := filepath.EvalSymlinks(path)
	if err != nil {
		return "", fmt.Errorf("workspace %q is unavailable: %w", path, err)
	}
	info, err := os.Stat(resolved)
	if err != nil {
		return "", err
	}
	if !info.IsDir() {
		return "", fmt.Errorf("workspace %q is not a directory", path)
	}
	return resolved, nil
}

// LocalBindings pins real paths at startup. Revalidation before execution
// detects a replaced symlink, removed worktree, or a changed owner.
func (r WorkspaceRegistry) LocalBindings(workerID string) (WorkspaceRegistry, error) {
	if err := r.Validate(); err != nil {
		return nil, err
	}
	local := WorkspaceRegistry{}
	paths := map[string]string{}
	for id, binding := range r {
		if binding.WorkerID != workerID {
			continue
		}
		path, err := CanonicalWorkspace(binding.Path)
		if err != nil {
			return nil, fmt.Errorf("workspace %q: %w", id, err)
		}
		if err := checkPreparedWorkspace(path, binding.Digest); err != nil {
			return nil, fmt.Errorf("workspace %q: %w", id, err)
		}
		binding.Path = path
		info, err := os.Stat(path)
		if err != nil {
			return nil, err
		}
		if binding.directoryInfo != nil && !os.SameFile(binding.directoryInfo, info) {
			return nil, fmt.Errorf("workspace %q binding changed", id)
		}
		binding.directoryInfo = info
		if previous, exists := paths[path]; exists {
			return nil, fmt.Errorf("workspaces %q and %q resolve to the same directory; configure aliases on one identity", previous, id)
		}
		paths[path] = id
		local[id] = binding
	}
	return local, nil
}

func ApplyAuthorizedWorkspace(req ExecuteRequest, workerID string, registry WorkspaceRegistry, fallback string) (ExecuteRequest, error) {
	if req.WorkspaceMode == "empty" || req.Action == "poll" || req.Action == "reconcile" {
		req.Workspace = ""
		return req, nil
	}
	if req.WorkspaceDigest != "" && req.WorkspaceID == "" {
		return req, fmt.Errorf("workspaceDigest requires an explicit workspaceId")
	}
	if req.WorkspaceID == "" {
		// Compatibility for the operator's single-workspace flag. This is
		// still an exact allowlist; an input cannot select another checkout.
		if binding, ok := registry[DefaultWorkspaceID]; len(registry) == 1 && ok && fallback != "" && binding.WorkerID == workerID {
			req.WorkspaceID, req.WorkspaceWorkerID = DefaultWorkspaceID, workerID
		} else {
			if len(registry) > 0 {
				return req, fmt.Errorf("workspaceId is required")
			}
			return ApplyWorkerWorkspace(req, fallback)
		}
	}
	id, binding, err := registry.Resolve(req.WorkspaceID)
	if err != nil {
		return req, err
	}
	if binding.WorkerID != workerID || req.WorkspaceWorkerID != workerID {
		return req, fmt.Errorf("workspace %q is not owned by worker %q", id, workerID)
	}
	if req.WorkspaceDigest != binding.Digest {
		return req, fmt.Errorf("workspace %q prepared digest does not match the execution request", id)
	}
	path, err := CanonicalWorkspace(binding.Path)
	if err != nil {
		return req, err
	}
	info, err := os.Stat(path)
	if err != nil {
		return req, err
	}
	// When the binding was pinned at startup, verify the directory identity has
	// not changed (symlink retargeted, worktree replaced). Unpinned bindings
	// (e.g. dynamically added workspaces) are validated by existence alone.
	if binding.directoryInfo != nil && !os.SameFile(binding.directoryInfo, info) {
		return req, fmt.Errorf("workspace %q binding changed", id)
	}
	if err := checkPreparedWorkspace(path, req.WorkspaceDigest); err != nil {
		return req, err
	}
	if err := CheckWorkspaceInput(req.Inputs, path, true); err != nil {
		return req, err
	}
	req.WorkspaceID, req.Workspace = id, path
	// Inputs are data, not authority. Adapters consuming this conventional port
	// receive the same worker-local binding as the execution envelope.
	inputs := make(map[string]any, len(req.Inputs)+1)
	for k, v := range req.Inputs {
		inputs[k] = v
	}
	inputs["workspace"] = path
	req.Inputs = inputs
	return req, nil
}

// SharedWorkspaceRegistry is a concurrency-safe WorkspaceRegistry for a
// worker that runs in-process with the coordinator. Bindings added through
// Set are visible to Resolve/Snapshot/LocalBindings immediately and bump
// Version so the worker can re-advertise its workspace identity labels.
type SharedWorkspaceRegistry struct {
	mu       sync.RWMutex
	bindings WorkspaceRegistry
	version  atomic.Uint64
}

func NewSharedWorkspaceRegistry(bindings WorkspaceRegistry) *SharedWorkspaceRegistry {
	clone := bindings.Clone()
	if clone == nil {
		clone = WorkspaceRegistry{}
	}
	return &SharedWorkspaceRegistry{bindings: clone}
}

func (s *SharedWorkspaceRegistry) Snapshot() WorkspaceRegistry {
	s.mu.RLock()
	defer s.mu.RUnlock()
	clone := s.bindings.Clone()
	if clone == nil {
		clone = WorkspaceRegistry{}
	}
	return clone
}

func (s *SharedWorkspaceRegistry) Resolve(idOrAlias string) (string, WorkspaceBinding, error) {
	return s.Snapshot().Resolve(idOrAlias)
}

func (s *SharedWorkspaceRegistry) LocalBindings(workerID string) (WorkspaceRegistry, error) {
	return s.Snapshot().LocalBindings(workerID)
}

// LocalBindingsWithVersion snapshots the local bindings together with the
// registry version they correspond to, atomically. Callers that advertise
// the snapshot must record exactly this version as registered: a version
// read separately from the snapshot can name a later state whose bindings
// the snapshot does not contain.
func (s *SharedWorkspaceRegistry) LocalBindingsWithVersion(workerID string) (WorkspaceRegistry, uint64, error) {
	s.mu.RLock()
	clone := s.bindings.Clone()
	if clone == nil {
		clone = WorkspaceRegistry{}
	}
	version := s.version.Load()
	s.mu.RUnlock()
	bindings, err := clone.LocalBindings(workerID)
	return bindings, version, err
}

func (s *SharedWorkspaceRegistry) Set(id string, binding WorkspaceBinding) {
	s.mu.Lock()
	if s.bindings == nil {
		s.bindings = WorkspaceRegistry{}
	}
	s.bindings[id] = binding
	// Bump under the lock so a snapshot+version pair can never observe the
	// new binding with the old version (or vice versa).
	s.version.Add(1)
	s.mu.Unlock()
}

func (s *SharedWorkspaceRegistry) Delete(id string) {
	s.mu.Lock()
	_, existed := s.bindings[id]
	if existed {
		delete(s.bindings, id)
		s.version.Add(1)
	}
	s.mu.Unlock()
}

func (s *SharedWorkspaceRegistry) Version() uint64 {
	return s.version.Load()
}
