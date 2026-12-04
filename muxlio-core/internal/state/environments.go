package state

import "time"

// ManagedEnvironment states.
const (
	EnvStateProvisioning   = "provisioning"
	EnvStateReady          = "ready"
	EnvStateRetaining      = "retaining"
	EnvStateCleaningUp     = "cleaning_up"
	EnvStateCleanupPending = "cleanup_pending"
	EnvStateDestroyed      = "destroyed"
	EnvStateFailed         = "failed"
)

// ManagedEnvironment records durable ownership, binding, and cleanup state for
// a run-scoped managed environment (F10 & F11).
type ManagedEnvironment struct {
	ID                           string     `json:"id"`
	RunID                        string     `json:"runId"`
	Generation                   int        `json:"generation"`
	ProfileName                  string     `json:"profileName"`
	ProfileRevision              string     `json:"profileRevision"`
	Provider                     string     `json:"provider"`
	ProviderResourceID           string     `json:"providerResourceId,omitempty"`
	SandboxName                  string     `json:"sandboxName"`
	OwnershipMarker              string     `json:"ownershipMarker"`
	SourceWorkspaceID            string     `json:"sourceWorkspaceId,omitempty"`
	BoundWorkspaceID             string     `json:"boundWorkspaceId,omitempty"`
	SourceMode                   string     `json:"sourceMode"`
	SandboxWorkspacePath         string     `json:"sandboxWorkspacePath,omitempty"`
	WorkerID                     string     `json:"workerId"`
	BootstrapID                  string     `json:"bootstrapId,omitempty"`
	State                        string     `json:"state"`
	LastError                    string     `json:"lastError,omitempty"`
	LostOutputs                  bool       `json:"lostOutputs,omitempty"`
	ArtifactTransferGraceSeconds int        `json:"artifactTransferGraceSeconds,omitempty"`
	CleanupAttempts              int        `json:"cleanupAttempts,omitempty"`
	NextCleanupAt                *time.Time `json:"nextCleanupAt,omitempty"`
	ExpiresAt                    time.Time  `json:"expiresAt"`
	RetainUntil                  *time.Time `json:"retainUntil,omitempty"`
	CreatedAt                    time.Time  `json:"createdAt"`
	ReadyAt                      *time.Time `json:"readyAt,omitempty"`
	DestroyedAt                  *time.Time `json:"destroyedAt,omitempty"`
	UpdatedAt                    time.Time  `json:"updatedAt"`
}

// ConsumesQuota reports whether an environment still counts against operator
// concurrency limits (provisioning, ready, retaining, cleaning_up, cleanup_pending).
func (e ManagedEnvironment) ConsumesQuota() bool {
	switch e.State {
	case EnvStateProvisioning, EnvStateReady, EnvStateRetaining, EnvStateCleaningUp, EnvStateCleanupPending:
		return true
	default:
		return false
	}
}

// EnvironmentStore persists managed environment ownership, quota reservations,
// and cleanup state across coordinator restarts.
type EnvironmentStore interface {
	ReserveEnvironment(env ManagedEnvironment, maxConcurrent int) (ManagedEnvironment, bool, error)
	SaveEnvironment(env ManagedEnvironment) error
	SaveEnvironmentWithWorkFence(env ManagedEnvironment) error
	GetEnvironment(id string) (*ManagedEnvironment, error)
	GetRunEnvironment(runID string, generation int) (*ManagedEnvironment, error)
	ListEnvironments(profileName string, activeOnly bool) ([]ManagedEnvironment, error)
	CountActiveEnvironments(profileName string) (int, error)
}
