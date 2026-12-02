package adapter

import (
	"fmt"
	"strings"
	"time"
	"unicode"

	"github.com/muxlio/muxlio-adapters/contract"
)

// NativeResumeID validates a structured request against the observed runner
// identity before the adapter starts a provider turn.
func NativeResumeID(req *Request, runnerVersion string) (string, error) {
	if req.Session == nil {
		return "", nil
	}
	if err := req.CheckSession(); err != nil {
		return "", err
	}
	if runnerVersion == "" {
		return "", fmt.Errorf("runner identity is unavailable for a persistent session")
	}
	if req.Session.Mode == "create" {
		return "", nil
	}
	handle := req.Session.Handle
	if handle.RunnerVersion != runnerVersion {
		return "", fmt.Errorf("runner identity changed before session resume")
	}
	if !validNativeSessionID(handle.ID) {
		return "", fmt.Errorf("invalid provider session ID")
	}
	return handle.ID, nil
}

func validNativeSessionID(id string) bool {
	return id != "" && len(id) <= 512 && !strings.HasPrefix(id, "-") &&
		strings.IndexFunc(id, func(r rune) bool { return unicode.IsSpace(r) || unicode.IsControl(r) }) < 0
}

// ObserveNativeSessionID accepts a runner's confirmed ID and fences an
// unexpected session as soon as the runner announces it.
func ObserveNativeSessionID(req *Request, observed *string, id string) error {
	if req.Session == nil || id == "" {
		return nil
	}
	if !validNativeSessionID(id) || (*observed != "" && *observed != id) ||
		(req.Session.Mode == "resume" && (req.Session.Handle == nil || req.Session.Handle.ID != id)) {
		return fmt.Errorf("provider returned a different or invalid session ID")
	}
	*observed = id
	return nil
}

// NativeSessionResult issues a handle only for a completed turn with a
// provider-confirmed identity. The worker assigns ownership.
func NativeSessionResult(req *Request, runnerVersion, id string) (*contract.SessionHandle, error) {
	if req.Session == nil {
		return nil, nil
	}
	var observed string
	if err := ObserveNativeSessionID(req, &observed, id); err != nil {
		return nil, err
	}
	if observed == "" {
		return nil, fmt.Errorf("provider did not confirm the session ID")
	}
	if req.Session.Mode == "resume" {
		handle := *req.Session.Handle
		return &handle, nil
	}
	return &contract.SessionHandle{
		ID: observed, Executor: req.Executor, RunnerVersion: runnerVersion,
		ExpiresAt: time.Now().UTC().Add(24 * time.Hour), Recoverable: true,
	}, nil
}
