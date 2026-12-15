package main

import (
	"bufio"
	"crypto/rand"
	"encoding/json"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/muxlio/muxlio-adapters/adapter"
	"github.com/muxlio/muxlio-adapters/contract"
)

const piSessionTTL = 24 * time.Hour

type piSessionContext struct {
	stateRoot       string
	sessionsDir     string
	metadataDir     string
	workspaceDir    string
	runnerVersion   string
	executorVersion string
	effectiveConfig piEffectiveConfig
	allocSessionID  string
	priorMeta       *piSessionMetadata
}

type piEffectiveConfig struct {
	Provider        string `json:"provider"`
	Model           string `json:"model"`
	ProjectApproved bool   `json:"projectApproved"`
}

type piSessionMetadata struct {
	SessionID       string            `json:"sessionId"`
	SessionFile     string            `json:"sessionFile"`
	WorkspaceDir    string            `json:"workspaceDir"`
	RunnerVersion   string            `json:"runnerVersion"`
	ExecutorVersion string            `json:"executorVersion"`
	EffectiveConfig piEffectiveConfig `json:"effectiveConfig"`
	CompletedTurns  int               `json:"completedTurns"`
	UpdatedAt       time.Time         `json:"updatedAt"`
}

func isPiPathWithin(base, target string) bool {
	if base == "" || target == "" {
		return false
	}
	cleanBase := filepath.Clean(base)
	cleanTarget := filepath.Clean(target)
	if rBase, err := filepath.EvalSymlinks(cleanBase); err == nil {
		cleanBase = rBase
	}
	if rTarget, err := filepath.EvalSymlinks(cleanTarget); err == nil {
		cleanTarget = rTarget
	}
	rel, err := filepath.Rel(cleanBase, cleanTarget)
	if err != nil {
		return false
	}
	return rel == "." || (rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)))
}

func resolvePiStateRoot(req *adapter.Request) (string, error) {
	stateRoot := strings.TrimSpace(os.Getenv("PI_CODING_AGENT_SESSION_DIR"))
	if stateRoot == "" {
		stateRoot = strings.TrimSpace(os.Getenv("MUXLIO_PI_SESSION_DIR"))
	}
	if stateRoot != "" {
		if !filepath.IsAbs(stateRoot) {
			return "", fmt.Errorf("PI_CODING_AGENT_SESSION_DIR and MUXLIO_PI_SESSION_DIR must be absolute paths")
		}
		if req.WorkDir != "" && isPiPathWithin(req.WorkDir, stateRoot) {
			return "", fmt.Errorf("persistent Pi session cannot store state inside per-attempt scratch directory")
		}
		return filepath.Clean(stateRoot), nil
	}
	home := strings.TrimSpace(os.Getenv("HOME"))
	if home == "" {
		return "", fmt.Errorf("persistent Pi session requires HOME, PI_CODING_AGENT_SESSION_DIR, or MUXLIO_PI_SESSION_DIR")
	}
	if !filepath.IsAbs(home) {
		return "", fmt.Errorf("persistent Pi session HOME must be an absolute path")
	}
	if req.WorkDir != "" && isPiPathWithin(req.WorkDir, home) {
		return "", fmt.Errorf("persistent Pi session cannot store state inside per-attempt scratch directory; configure agentHome or a persistent session mount")
	}
	return filepath.Join(home, ".muxlio", "pi-sessions"), nil
}

func piSessionDirs(stateRoot string) (sessions, metadata string) {
	return filepath.Join(stateRoot, "agent", "sessions"), filepath.Join(stateRoot, ".muxlio-sessions")
}

func ensurePiWritableDir(dir string) error {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	probe, err := os.CreateTemp(dir, ".muxlio-write-check-*")
	if err != nil {
		return err
	}
	name := probe.Name()
	_ = probe.Close()
	if err := os.Remove(name); err != nil && !os.IsNotExist(err) {
		return err
	}
	return nil
}

func validPiSessionID(id string) bool {
	if id == "" || strings.ContainsAny(id, "/\\\x00") {
		return false
	}
	first := id[0]
	last := id[len(id)-1]
	isAlnum := func(b byte) bool {
		return (b >= 'a' && b <= 'z') || (b >= 'A' && b <= 'Z') || (b >= '0' && b <= '9')
	}
	if !isAlnum(first) || !isAlnum(last) {
		return false
	}
	for i := 0; i < len(id); i++ {
		c := id[i]
		if !isAlnum(c) && c != '.' && c != '_' && c != '-' {
			return false
		}
	}
	return true
}

func newPiSessionID() (string, error) {
	var raw [16]byte
	if _, err := rand.Read(raw[:]); err != nil {
		return "", err
	}
	return fmt.Sprintf("muxlio%s", fmt.Sprintf("%x", raw)), nil
}

func piEffectiveConfigFor(req *adapter.Request, auth *contract.AuthorizationPolicy) (piEffectiveConfig, error) {
	p, err := decodePiParams(req.Params)
	if err != nil {
		return piEffectiveConfig{}, err
	}
	approved := auth != nil && auth.Mode == "trusted" && auth.WorkspaceWrite
	return piEffectiveConfig{Provider: p.Provider, Model: p.Model, ProjectApproved: approved}, nil
}

func configsCompatible(want, have piEffectiveConfig) bool {
	return want.Provider == have.Provider && want.Model == have.Model && want.ProjectApproved == have.ProjectApproved
}

func readPiSessionHeaderID(path string) (string, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer f.Close()
	var header struct {
		Type string `json:"type"`
		ID   string `json:"id"`
	}
	scanner := bufio.NewScanner(f)
	if !scanner.Scan() {
		return "", fmt.Errorf("empty Pi session file")
	}
	if json.Unmarshal(scanner.Bytes(), &header) != nil || header.Type != "session" || header.ID == "" {
		return "", fmt.Errorf("invalid Pi session header")
	}
	return header.ID, nil
}

func findPiSessionFile(sessionsDir, sessionID string) (string, error) {
	if !validPiSessionID(sessionID) {
		return "", fmt.Errorf("invalid Pi session ID")
	}
	// Keep the filename prefilter narrow and cheap, but do not count a
	// candidate as a match on its name alone: session IDs can be prefixes
	// of other IDs (for example sess-1 and sess-10), so a filename that
	// merely contains the requested ID may belong to a different session.
	var candidates []string
	_ = filepath.WalkDir(sessionsDir, func(path string, d fs.DirEntry, err error) error {
		if err != nil || d == nil || d.IsDir() {
			return nil
		}
		if !strings.HasSuffix(d.Name(), ".jsonl") {
			return nil
		}
		if !strings.Contains(d.Name(), sessionID) {
			return nil
		}
		if !isPiPathWithin(sessionsDir, path) {
			return nil
		}
		candidates = append(candidates, path)
		return nil
	})
	// Read every eligible header before counting matches. A valid header
	// for another ID is ignored, but unreadable or malformed candidate
	// state is preserved as an error rather than silently discounted.
	var matches []string
	for _, path := range candidates {
		headerID, err := readPiSessionHeaderID(path)
		if err != nil {
			return "", fmt.Errorf("unreadable or malformed Pi session candidate %q for session %q: %w", path, sessionID, err)
		}
		if headerID != sessionID {
			continue
		}
		matches = append(matches, path)
	}
	switch len(matches) {
	case 0:
		return "", fmt.Errorf("pi conversation state missing for session %q; refusing to start a new conversation", sessionID)
	case 1:
		return matches[0], nil
	default:
		return "", fmt.Errorf("ambiguous Pi session files for %q", sessionID)
	}
}

func preparePiSession(req *adapter.Request, workspaceDir, runnerVersion, executorVersion string) (*piSessionContext, error) {
	if req.Session == nil {
		return nil, nil
	}
	if strings.TrimSpace(runnerVersion) == "" {
		return nil, fmt.Errorf("pi runner version unavailable; refusing persistent session execution")
	}
	stateRoot, err := resolvePiStateRoot(req)
	if err != nil {
		return nil, err
	}
	sessionsDir, metadataDir := piSessionDirs(stateRoot)
	if err := ensurePiWritableDir(sessionsDir); err != nil {
		return nil, fmt.Errorf("pi session storage unavailable: %w", err)
	}
	if err := ensurePiWritableDir(metadataDir); err != nil {
		return nil, fmt.Errorf("pi session metadata storage unavailable: %w", err)
	}
	cfg, err := piEffectiveConfigFor(req, req.Authorization)
	if err != nil {
		return nil, err
	}
	ctx := &piSessionContext{
		stateRoot:       stateRoot,
		sessionsDir:     sessionsDir,
		metadataDir:     metadataDir,
		workspaceDir:    workspaceDir,
		runnerVersion:   runnerVersion,
		executorVersion: executorVersion,
		effectiveConfig: cfg,
	}
	if req.Session.Mode == "resume" {
		if req.Session.Handle == nil || req.Session.Handle.ID == "" {
			return nil, fmt.Errorf("resume requires a Pi session handle")
		}
		if !validPiSessionID(req.Session.Handle.ID) {
			return nil, fmt.Errorf("invalid Pi session handle ID")
		}
		if !time.Now().Before(req.Session.Handle.ExpiresAt) {
			return nil, fmt.Errorf("pi session %q expired at %s; refusing to start a new conversation", req.Session.Handle.ID, req.Session.Handle.ExpiresAt.UTC().Format(time.RFC3339))
		}
		if req.Session.Handle.RunnerVersion != runnerVersion {
			return nil, fmt.Errorf("pi runner version changed from %q to %q; refusing unsafe session resume", req.Session.Handle.RunnerVersion, runnerVersion)
		}
		metaPath := filepath.Join(metadataDir, req.Session.Handle.ID+".json")
		raw, err := os.ReadFile(metaPath)
		if err != nil {
			return nil, fmt.Errorf("pi session metadata missing for %q; refusing to start a new conversation", req.Session.Handle.ID)
		}
		var meta piSessionMetadata
		if json.Unmarshal(raw, &meta) != nil {
			return nil, fmt.Errorf("pi session metadata for %q is unreadable", req.Session.Handle.ID)
		}
		if meta.WorkspaceDir != "" && meta.WorkspaceDir != workspaceDir {
			return nil, fmt.Errorf("pi session %q belongs to workspace %q, not %q; refusing cross-workspace session resume", req.Session.Handle.ID, meta.WorkspaceDir, workspaceDir)
		}
		if meta.ExecutorVersion != "" && executorVersion != "" && meta.ExecutorVersion != executorVersion {
			return nil, fmt.Errorf("pi adapter version changed; refusing unsafe session resume")
		}
		if !configsCompatible(cfg, meta.EffectiveConfig) {
			return nil, fmt.Errorf("pi provider, model, or tool policy changed; refusing unsafe session resume")
		}
		sessionFile := meta.SessionFile
		if sessionFile == "" {
			found, findErr := findPiSessionFile(sessionsDir, req.Session.Handle.ID)
			if findErr != nil {
				return nil, findErr
			}
			sessionFile = found
		}
		if !isPiPathWithin(sessionsDir, sessionFile) {
			return nil, fmt.Errorf("pi session file path escapes authorized storage")
		}
		if _, err := os.Stat(sessionFile); err != nil {
			return nil, fmt.Errorf("pi session state missing for %q; refusing to start a new conversation", req.Session.Handle.ID)
		}
		headerID, err := readPiSessionHeaderID(sessionFile)
		if err != nil || headerID != req.Session.Handle.ID {
			return nil, fmt.Errorf("pi session identity mismatch for %q; refusing to start a new conversation", req.Session.Handle.ID)
		}
		meta.SessionFile = sessionFile
		ctx.priorMeta = &meta
		return ctx, nil
	}
	id, err := newPiSessionID()
	if err != nil {
		return nil, err
	}
	ctx.allocSessionID = id
	return ctx, nil
}

func writePiSessionMetadata(metadataDir string, meta piSessionMetadata) error {
	if !validPiSessionID(meta.SessionID) {
		return fmt.Errorf("invalid Pi session ID")
	}
	if meta.SessionFile != "" && strings.Contains(meta.SessionFile, "\x00") {
		return fmt.Errorf("invalid Pi session file path")
	}
	raw, err := json.Marshal(meta)
	if err != nil {
		return err
	}
	target := filepath.Join(metadataDir, meta.SessionID+".json")
	tmp := target + ".tmp"
	if err := os.WriteFile(tmp, raw, 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, target)
}

func finalizePiSession(
	ctx *piSessionContext,
	req *adapter.Request,
	observedSessionID, observedSessionFile string,
	completed bool,
	runErr string,
) (*contract.SessionHandle, string) {
	if req.Session == nil || ctx == nil {
		return nil, ""
	}
	if !completed || runErr != "" {
		return nil, ""
	}
	if observedSessionID == "" {
		return nil, "pi did not report a session identifier"
	}
	if !validPiSessionID(observedSessionID) {
		return nil, "pi reported an invalid session identifier"
	}
	if req.Session.Mode == "create" && ctx.allocSessionID != "" && observedSessionID != ctx.allocSessionID {
		return nil, fmt.Sprintf("pi created unexpected session %q (expected %q); refusing silent new conversation", observedSessionID, ctx.allocSessionID)
	}
	if req.Session.Mode == "resume" && observedSessionID != req.Session.Handle.ID {
		return nil, fmt.Sprintf("pi resumed unexpected session %q (expected %q); refusing silent new conversation", observedSessionID, req.Session.Handle.ID)
	}
	sessionFile := observedSessionFile
	if sessionFile == "" && ctx.priorMeta != nil {
		sessionFile = ctx.priorMeta.SessionFile
	}
	if sessionFile == "" {
		found, err := findPiSessionFile(ctx.sessionsDir, observedSessionID)
		if err != nil {
			return nil, err.Error()
		}
		sessionFile = found
	}
	if !isPiPathWithin(ctx.sessionsDir, sessionFile) {
		return nil, "pi session file path escapes authorized storage"
	}
	if _, err := os.Stat(sessionFile); err != nil {
		return nil, fmt.Sprintf("pi did not persist session state for %q", observedSessionID)
	}
	headerID, err := readPiSessionHeaderID(sessionFile)
	if err != nil || headerID != observedSessionID {
		return nil, fmt.Sprintf("pi session identity mismatch for %q", observedSessionID)
	}
	completedTurns := 1
	if ctx.priorMeta != nil {
		completedTurns = ctx.priorMeta.CompletedTurns + 1
	}
	meta := piSessionMetadata{
		SessionID:       observedSessionID,
		SessionFile:     sessionFile,
		WorkspaceDir:    ctx.workspaceDir,
		RunnerVersion:   ctx.runnerVersion,
		ExecutorVersion: ctx.executorVersion,
		EffectiveConfig: ctx.effectiveConfig,
		CompletedTurns:  completedTurns,
		UpdatedAt:       time.Now().UTC(),
	}
	if err := writePiSessionMetadata(ctx.metadataDir, meta); err != nil {
		return nil, fmt.Sprintf("persist pi session metadata: %v", err)
	}
	if req.Session.Mode == "resume" {
		cloned := *req.Session.Handle
		return &cloned, ""
	}
	return &contract.SessionHandle{
		ID:            observedSessionID,
		Executor:      "agent/pi",
		RunnerVersion: ctx.runnerVersion,
		ExpiresAt:     time.Now().UTC().Add(piSessionTTL),
		Recoverable:   true,
	}, ""
}

func piChildEnv(base []string, stateRoot string) []string {
	if stateRoot == "" {
		return base
	}
	return append(append([]string(nil), base...), "PI_CODING_AGENT_SESSION_DIR="+stateRoot)
}
