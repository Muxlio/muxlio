package contract

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"strings"
	"time"
)

// SessionHandle is opaque provider state, never a transcript or a portable
// conversation. RunnerVersion identifies the actual provider runner. Adapters
// must verify it and the provider state before resuming, and fail if either is
// missing or incompatible. Recoverable permits reuse after worker restart on
// the same environment; it never permits migration to another worker.
type SessionHandle struct {
	ID               string    `json:"id"`
	Executor         string    `json:"executor"`
	RunnerVersion    string    `json:"runnerVersion"`
	OwnerWorker      string    `json:"ownerWorker"`
	OwnerEnvironment string    `json:"ownerEnvironment"`
	ExpiresAt        time.Time `json:"expiresAt"`
	Recoverable      bool      `json:"recoverable"`
}

type SessionRequest struct {
	// AllowStateless lets an optional create execute a fresh turn if the
	// provider cannot offer persistence.
	AllowStateless    bool              `json:"allowStateless,omitempty"`
	Mode              string            `json:"mode"` // create or resume; omission means one-shot
	Handle            *SessionHandle    `json:"handle,omitempty"`
	Generation        int               `json:"generation,omitempty"`
	TurnNumber        int               `json:"turnNumber,omitempty"`
	PriorInputDigests map[string]string `json:"priorInputDigests,omitempty"`
}

// Equal compares handle identity across JSON round trips. Time zone and
// monotonic-clock representation are not part of an expiration instant.
func (s SessionHandle) Equal(other SessionHandle) bool {
	return s.ID == other.ID && s.Executor == other.Executor &&
		s.RunnerVersion == other.RunnerVersion && s.OwnerWorker == other.OwnerWorker &&
		s.OwnerEnvironment == other.OwnerEnvironment && s.ExpiresAt.Equal(other.ExpiresAt) &&
		s.Recoverable == other.Recoverable
}

func (s *SessionHandle) Validate() error {
	if s.ID == "" || s.Executor == "" || s.RunnerVersion == "" || s.ExpiresAt.IsZero() {
		return fmt.Errorf("session requires provider handle, executor, runner version and expiration")
	}
	return nil
}

func (r *Request) CheckSession() error {
	if len(r.Params) > 0 {
		var params map[string]json.RawMessage
		if err := json.Unmarshal(r.Params, &params); err != nil {
			return fmt.Errorf("invalid execute params: %w", err)
		}
		for field := range params {
			if strings.EqualFold(field, "sessionId") {
				return fmt.Errorf("params.sessionId is unsupported; use a structured session request")
			}
		}
	}
	if r.Session == nil {
		return nil
	}
	s := r.Session
	if _, required := r.RequiredCapabilities[CapabilitySession]; s.AllowStateless && (s.Mode != "create" || required) {
		return fmt.Errorf("stateless fallback requires an optional session create")
	}
	if s.Generation < 0 || s.TurnNumber < 0 {
		return fmt.Errorf("session generation and turnNumber must be non-negative")
	}
	switch s.Mode {
	case "create":
		if s.Handle != nil {
			return fmt.Errorf("new session cannot supply an existing handle")
		}
	case "resume":
		if s.Handle == nil {
			return fmt.Errorf("resume requires a session handle; refusing to start a new conversation")
		}
		if err := s.Handle.Validate(); err != nil {
			return err
		}
		if s.Handle.OwnerWorker == "" || s.Handle.OwnerEnvironment == "" {
			return fmt.Errorf("resume requires session ownership")
		}
		if s.Handle.Executor != r.Executor {
			return fmt.Errorf("session executor mismatch")
		}
		if !time.Now().Before(s.Handle.ExpiresAt) {
			return fmt.Errorf("session expired; refusing to start a new conversation")
		}
	default:
		return fmt.Errorf("session mode must be create or resume")
	}
	return nil
}

// ComputeSessionInputDigests identifies input values across session turns.
// Artifact digests survive worker staging, which can add an attempt-local path.
func ComputeSessionInputDigests(inputs map[string]any) map[string]string {
	if len(inputs) == 0 {
		return nil
	}
	digests := make(map[string]string, len(inputs))
	for name, value := range inputs {
		if name == "workspace" {
			continue
		}
		if object, ok := value.(map[string]any); ok {
			if _, artifact := object["mime"]; artifact {
				if digest, ok := object["digest"].(string); ok && digest != "" {
					digests[name] = digest
					continue
				}
			}
		}
		if raw, err := json.Marshal(value); err == nil {
			sum := sha256.Sum256(raw)
			digests[name] = "sha256:" + hex.EncodeToString(sum[:])
		}
	}
	return digests
}
