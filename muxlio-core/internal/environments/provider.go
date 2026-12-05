package environments

import "context"

// ProviderResource describes an inspected sandbox instance on the designated Docker host.
type ProviderResource struct {
	ResourceID      string `json:"resourceId"`
	SandboxName     string `json:"sandboxName"`
	OwnershipMarker string `json:"ownershipMarker"`
	WorkspacePath   string `json:"workspacePath"`
	Running         bool   `json:"running"`
}

// CreateSpec carries the validated material needed to create a named Docker Sandbox,
// materialize an authorized workspace without host-home mounts, and launch a worker
// enrolled exclusively with a single-use F07 bootstrap credential.
type CreateSpec struct {
	EnvironmentID        string
	BoundWorkspaceID     string
	SandboxName          string
	OwnershipMarker      string
	ProfileName          string
	Profile              RuntimeProfile
	SourceMode           string // "empty", "snapshot", or "clone"
	HostSourcePath       string // authorized host directory for snapshot/clone only
	SandboxWorkspacePath string
	WorkerID             string
	BootstrapToken       string // single-use F07 bootstrap credential (never cluster/admin token)
}

// Provider is the small internal integration interface for Docker Sandbox (F10/F11).
// Do not expose as a public plugin protocol.
type Provider interface {
	// Inspect returns (nil, nil) when sandboxName does not exist on the host.
	Inspect(ctx context.Context, sandboxName string) (*ProviderResource, error)
	// Create creates or resumes the owned sandbox and starts the enrolled worker.
	Create(ctx context.Context, spec CreateSpec) (ProviderResource, error)
	// Destroy removes an owned sandbox after verifying OwnershipMarker matches.
	Destroy(ctx context.Context, sandboxName, expectedOwnershipMarker string) error
}
