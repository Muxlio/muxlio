package state

import (
	"bytes"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"strings"
	"time"
)

var (
	ErrArtifactUnauthorized    = errors.New("artifact reference is not authorized for this assignment")
	ErrArtifactStaleAssignment = errors.New("assignment is stale or no longer active")
	ErrArtifactQuotaExceeded   = errors.New("assignment artifact upload quota exceeded")
	ErrArtifactGrantExpired    = errors.New("artifact upload grant is invalid or expired")
	ErrArtifactSizeConflict    = errors.New("artifact upload size conflicts with existing reservation")
)

// Default per-assignment artifact upload limits when not overridden by policy.
const (
	DefaultAssignmentUploadMaxBytes   int64 = 256 << 20
	DefaultAssignmentUploadMaxObjects int   = 64
	DefaultAssignmentUploadGrantTTL         = 5 * time.Minute
)

// AssignmentArtifactScope binds an artifact operation to a leased worker slot.
type AssignmentArtifactScope struct {
	WorkerID         string
	AssignmentID     string
	RunID            string
	ActivationID     string
	AttemptID        string
	CoordinatorEpoch int64
	Generation       int64
}

// Valid reports whether all mandatory fencing identifiers are populated.
func (s AssignmentArtifactScope) Valid() bool {
	return s.WorkerID != "" && s.AssignmentID != "" && s.AttemptID != "" && s.CoordinatorEpoch >= 1 && s.Generation >= 1
}

// AssignmentArtifactQuota bounds aggregate uploads per assignment generation.
type AssignmentArtifactQuota struct {
	MaxBytes   int64
	MaxObjects int
	GrantTTL   time.Duration
}

func (q AssignmentArtifactQuota) Normalized() AssignmentArtifactQuota {
	out := q
	if out.MaxBytes <= 0 {
		out.MaxBytes = DefaultAssignmentUploadMaxBytes
	}
	if out.MaxObjects <= 0 {
		out.MaxObjects = DefaultAssignmentUploadMaxObjects
	}
	if out.GrantTTL <= 0 || out.GrantTTL > DefaultAssignmentUploadGrantTTL {
		out.GrantTTL = DefaultAssignmentUploadGrantTTL
	}
	return out
}

// AssignmentArtifactUpload tracks one reserved/staged/committed output artifact.
type AssignmentArtifactUpload struct {
	AssignmentID     string    `json:"assignmentId"`
	AttemptID        string    `json:"attemptId"`
	RunID            string    `json:"runId"`
	ActivationID     string    `json:"activationId"`
	WorkerID         string    `json:"workerId"`
	Generation       int64     `json:"generation"`
	CoordinatorEpoch int64     `json:"coordinatorEpoch"`
	Digest           string    `json:"digest"`
	DeclaredSize     int64     `json:"declaredSize"`
	Mime             string    `json:"mime,omitempty"`
	StageID          string    `json:"stageId"`
	TokenHash        string    `json:"-"`
	State            string    `json:"state"` // reserved, staged, committed, retained, aborted
	ExpiresAt        time.Time `json:"expiresAt"`
	CreatedAt        time.Time `json:"createdAt"`
	UpdatedAt        time.Time `json:"updatedAt"`
}

// AssignmentArtifactStore enforces assignment-scoped artifact read/upload authority.
type AssignmentArtifactStore interface {
	AuthorizeAssignmentArtifactRead(scope AssignmentArtifactScope, digest string, now time.Time) (time.Time, error)
	ReserveAssignmentArtifactUpload(scope AssignmentArtifactScope, digest, mime, stageID, tokenHash string, declaredSize int64, quota AssignmentArtifactQuota, now time.Time) (*AssignmentArtifactUpload, error)
	MarkAssignmentArtifactStaged(scope AssignmentArtifactScope, digest, tokenHash string, actualSize int64, now time.Time) (*AssignmentArtifactUpload, error)
	FinalizeAssignmentArtifactUpload(scope AssignmentArtifactScope, digest, tokenHash string, promote func(stageID string, declaredSize int64, mime string) error, now time.Time) (*AssignmentArtifactUpload, error)
	VerifyAssignmentCommittedArtifacts(workerID, assignmentID string, generation int64, digests []string) error
	ReconcileIncompleteArtifactTransfers(now time.Time) ([]string, error)
	ConfirmArtifactStagingCleaned(stageID string, now time.Time) error
}

// AssignmentArtifactInputs reads the coordinator-populated provenance list.
func AssignmentArtifactInputs(requestJSON []byte) map[string]bool {
	var envelope struct {
		Authorized []string `json:"authorizedArtifactInputs"`
	}
	out := make(map[string]bool)
	if json.Unmarshal(requestJSON, &envelope) == nil {
		for _, digest := range envelope.Authorized {
			out[digest] = true
		}
	}
	return out
}

// ArtifactDigests finds candidate references without interpreting unrelated values.
func ArtifactDigests(value any) map[string]bool {
	out := make(map[string]bool)
	collectArtifactDigests(value, out)
	return out
}

func ArtifactDigestsInJSON(raw []byte) (map[string]bool, error) {
	var value any
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.UseNumber()
	if err := decoder.Decode(&value); err != nil {
		return nil, err
	}
	return ArtifactDigests(value), nil
}

func collectArtifactDigests(v any, out map[string]bool) {
	switch typed := v.(type) {
	case map[string]any:
		if d, ok := typed["digest"].(string); ok && isCanonicalSHA256(d) {
			out[d] = true
		}
		for _, child := range typed {
			collectArtifactDigests(child, out)
		}
	case []any:
		for _, elem := range typed {
			collectArtifactDigests(elem, out)
		}
	}
}

func isCanonicalSHA256(d string) bool {
	if len(d) != 71 || !strings.HasPrefix(d, "sha256:") {
		return false
	}
	for _, c := range d[7:] {
		if !((c >= '0' && c <= '9') || (c >= 'a' && c <= 'f')) {
			return false
		}
	}
	return true
}

func tokenHashEqual(got, want string) bool {
	if got == "" || want == "" || len(got) != len(want) {
		return false
	}
	return subtle.ConstantTimeCompare([]byte(got), []byte(want)) == 1
}
