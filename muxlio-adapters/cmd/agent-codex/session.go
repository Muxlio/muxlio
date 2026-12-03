package main

import (
	"encoding/json"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/muxlio/muxlio-adapters/accounting"
	"github.com/muxlio/muxlio-adapters/adapter"
	"github.com/muxlio/muxlio-adapters/contract"
)

const codexSessionTTL = 24 * time.Hour

type codexSessionContext struct {
	stateRoot     string
	sessionsDir   string
	metadataDir   string
	workspaceDir  string
	runnerVersion string
	priorMeta     *codexSessionMetadata
}

type codexSessionMetadata struct {
	ThreadID       string           `json:"threadId"`
	WorkspaceDir   string           `json:"workspaceDir"`
	RunnerVersion  string           `json:"runnerVersion"`
	CompletedTurns int              `json:"completedTurns"`
	Cumulative     *codexUsageState `json:"cumulative,omitempty"`
	UpdatedAt      time.Time        `json:"updatedAt"`
}

type codexUsageState struct {
	Input      *int64 `json:"input,omitempty"`
	Output     *int64 `json:"output,omitempty"`
	CacheRead  *int64 `json:"cacheRead,omitempty"`
	CacheWrite *int64 `json:"cacheWrite,omitempty"`
	Reasoning  *int64 `json:"reasoning,omitempty"`
}

func isPathWithin(base, target string) bool {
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

func resolveCodexStateRoot(req *adapter.Request) (string, error) {
	stateRoot := strings.TrimSpace(os.Getenv("CODEX_HOME"))
	if stateRoot == "" {
		home := strings.TrimSpace(os.Getenv("HOME"))
		if home == "" {
			return "", fmt.Errorf("persistent Codex session requires HOME or CODEX_HOME")
		}
		if !filepath.IsAbs(home) {
			return "", fmt.Errorf("persistent Codex session HOME must be an absolute path")
		}
		if req.WorkDir != "" && isPathWithin(req.WorkDir, home) {
			return "", fmt.Errorf("persistent Codex session cannot store state inside per-attempt scratch directory; configure agentHome or a persistent session mount")
		}
		stateRoot = filepath.Join(home, ".codex")
	} else {
		if !filepath.IsAbs(stateRoot) {
			return "", fmt.Errorf("CODEX_HOME must be an absolute path")
		}
		if req.WorkDir != "" && isPathWithin(req.WorkDir, stateRoot) {
			return "", fmt.Errorf("CODEX_HOME cannot point inside per-attempt scratch directory")
		}
	}
	return filepath.Clean(stateRoot), nil
}

func ensureWritableDir(dir string) error {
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

func codexRolloutFileMatchesThread(base, threadID string) bool {
	if threadID == "" {
		return false
	}
	if base == threadID || base == threadID+".jsonl" {
		return true
	}
	if !strings.HasSuffix(base, ".jsonl") {
		return false
	}
	stem := strings.TrimSuffix(base, ".jsonl")
	if stem == threadID {
		return true
	}
	return strings.HasSuffix(stem, "-"+threadID)
}

func codexSessionFileExists(sessionsDir, threadID string) bool {
	if threadID == "" {
		return false
	}
	found := false
	_ = filepath.WalkDir(sessionsDir, func(_ string, d fs.DirEntry, err error) error {
		if err != nil || d == nil || d.IsDir() {
			return nil
		}
		if codexRolloutFileMatchesThread(d.Name(), threadID) {
			found = true
			return fs.SkipAll
		}
		return nil
	})
	return found
}

func prepareCodexSession(req *adapter.Request, workspaceDir, runnerVersion string) (*codexSessionContext, error) {
	if req.Session == nil {
		return nil, nil
	}
	if strings.TrimSpace(runnerVersion) == "" {
		return nil, fmt.Errorf("codex runner version unavailable; refusing persistent session execution")
	}
	stateRoot, err := resolveCodexStateRoot(req)
	if err != nil {
		return nil, err
	}
	sessionsDir := filepath.Join(stateRoot, "sessions")
	metadataDir := filepath.Join(stateRoot, ".muxlio-sessions")
	if err := ensureWritableDir(sessionsDir); err != nil {
		return nil, fmt.Errorf("codex session storage unavailable: %w", err)
	}
	if err := ensureWritableDir(metadataDir); err != nil {
		return nil, fmt.Errorf("codex session metadata storage unavailable: %w", err)
	}

	ctx := &codexSessionContext{
		stateRoot:     stateRoot,
		sessionsDir:   sessionsDir,
		metadataDir:   metadataDir,
		workspaceDir:  workspaceDir,
		runnerVersion: runnerVersion,
	}

	if req.Session.Mode == "resume" {
		if req.Session.Handle == nil || req.Session.Handle.ID == "" {
			return nil, fmt.Errorf("resume requires a Codex session handle")
		}
		if strings.ContainsAny(req.Session.Handle.ID, "/\\\x00") {
			return nil, fmt.Errorf("invalid Codex session handle ID")
		}
		if req.Session.Handle.RunnerVersion != runnerVersion {
			return nil, fmt.Errorf("codex runner version changed from %q to %q; refusing unsafe session resume", req.Session.Handle.RunnerVersion, runnerVersion)
		}
		if !codexSessionFileExists(sessionsDir, req.Session.Handle.ID) {
			return nil, fmt.Errorf("codex session state missing for thread %q; refusing to start a new conversation", req.Session.Handle.ID)
		}
		metaPath := filepath.Join(metadataDir, req.Session.Handle.ID+".json")
		if raw, err := os.ReadFile(metaPath); err == nil {
			var meta codexSessionMetadata
			if json.Unmarshal(raw, &meta) == nil {
				if meta.WorkspaceDir != "" && meta.WorkspaceDir != workspaceDir {
					return nil, fmt.Errorf("codex session %q belongs to workspace %q, not %q; refusing cross-workspace session resume", req.Session.Handle.ID, meta.WorkspaceDir, workspaceDir)
				}
				ctx.priorMeta = &meta
			}
		}
	}
	return ctx, nil
}

func isUsageMarkedCumulative(ev map[string]json.RawMessage) bool {
	if raw, ok := ev["usage_scope"]; ok {
		var scope string
		if json.Unmarshal(raw, &scope) == nil && strings.EqualFold(scope, "cumulative") {
			return true
		}
	}
	if raw, ok := ev["cumulative"]; ok {
		var cum bool
		if json.Unmarshal(raw, &cum) == nil && cum {
			return true
		}
	}
	return false
}

func parseCodexUsageState(raw json.RawMessage) (*codexUsageState, error) {
	if len(raw) == 0 || string(raw) == "null" {
		return nil, nil
	}
	var fields struct {
		Input     *int64 `json:"input_tokens"`
		Output    *int64 `json:"output_tokens"`
		Read      *int64 `json:"cached_input_tokens"`
		Write     *int64 `json:"cache_write_input_tokens"`
		Reasoning *int64 `json:"reasoning_output_tokens"`
	}
	if err := json.Unmarshal(raw, &fields); err != nil {
		return nil, err
	}
	for _, n := range []*int64{fields.Input, fields.Output, fields.Read, fields.Write, fields.Reasoning} {
		if n != nil && *n < 0 {
			return nil, fmt.Errorf("negative codex usage")
		}
	}
	return &codexUsageState{
		Input:      fields.Input,
		Output:     fields.Output,
		CacheRead:  fields.Read,
		CacheWrite: fields.Write,
		Reasoning:  fields.Reasoning,
	}, nil
}

func deltaCodexMeasures(cur, prev *codexUsageState) (*contract.TokenMeasures, error) {
	if cur == nil || prev == nil {
		return nil, nil
	}
	delta := func(c, p *int64) *contract.Reading[contract.Count] {
		if c == nil || p == nil || *c < *p {
			return nil
		}
		d := *c - *p
		return &contract.Reading[contract.Count]{
			Value:    contract.Count(strconv.FormatInt(d, 10)),
			Source:   "codex-turn-delta",
			Fidelity: "derived-exact",
		}
	}
	t := &contract.TokenMeasures{
		Input:      contract.Measure[contract.Count]{Collected: delta(cur.Input, prev.Input)},
		Output:     contract.Measure[contract.Count]{Collected: delta(cur.Output, prev.Output)},
		CacheRead:  contract.Measure[contract.Count]{Collected: delta(cur.CacheRead, prev.CacheRead)},
		CacheWrite: contract.Measure[contract.Count]{Collected: delta(cur.CacheWrite, prev.CacheWrite)},
		Reasoning:  contract.Measure[contract.Count]{Collected: delta(cur.Reasoning, prev.Reasoning)},
	}
	if t.Input.Collected == nil && t.Output.Collected == nil && t.CacheRead.Collected == nil && t.CacheWrite.Collected == nil && t.Reasoning.Collected == nil {
		return nil, nil
	}
	if t.Input.Collected != nil && t.Output.Collected != nil {
		total, err := accounting.AddCount(t.Input.Collected.Value, t.Output.Collected.Value)
		if err != nil {
			return nil, err
		}
		t.Total.Collected = &contract.Reading[contract.Count]{
			Value:    total,
			Source:   "codex-turn-delta",
			Fidelity: "derived-exact",
		}
	}
	return t, nil
}

func writeCodexSessionMetadata(metadataDir string, meta codexSessionMetadata) error {
	if strings.ContainsAny(meta.ThreadID, "/\\\x00") {
		return fmt.Errorf("invalid Codex thread ID")
	}
	raw, err := json.Marshal(meta)
	if err != nil {
		return err
	}
	target := filepath.Join(metadataDir, meta.ThreadID+".json")
	tmp := target + ".tmp"
	if err := os.WriteFile(tmp, raw, 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, target)
}

func resolveCodexTurnTokens(ctx *codexSessionContext, req *adapter.Request, rawUsage json.RawMessage, cumulative bool) (*contract.TokenMeasures, error) {
	if !cumulative || req.Session == nil || req.Session.Mode != "resume" {
		return codexTokenMeasures(rawUsage)
	}
	if ctx == nil || ctx.priorMeta == nil || ctx.priorMeta.Cumulative == nil {
		// Per F05: cumulative reports without a reliable baseline remain unknown, not zero or double-counted.
		return nil, nil
	}
	if req.Session.TurnNumber > 1 && ctx.priorMeta.CompletedTurns != req.Session.TurnNumber-1 {
		return nil, nil
	}
	state, err := parseCodexUsageState(rawUsage)
	if err != nil {
		return nil, err
	}
	return deltaCodexMeasures(state, ctx.priorMeta.Cumulative)
}

func finalizeCodexSession(
	ctx *codexSessionContext,
	req *adapter.Request,
	observedThreadID string,
	completed bool,
	runErr string,
	lastRawUsage json.RawMessage,
	lastCumulative bool,
) (*contract.SessionHandle, string) {
	if req.Session == nil || ctx == nil {
		return nil, ""
	}
	if !completed || runErr != "" {
		return nil, ""
	}
	if observedThreadID == "" {
		return nil, "codex did not emit a thread.started session identifier"
	}
	if strings.ContainsAny(observedThreadID, "/\\\x00") {
		return nil, "codex emitted an invalid thread identifier"
	}
	if req.Session.Mode == "resume" && observedThreadID != req.Session.Handle.ID {
		return nil, fmt.Sprintf("codex resumed unexpected thread %q (expected %q); refusing silent new conversation", observedThreadID, req.Session.Handle.ID)
	}
	if !codexSessionFileExists(ctx.sessionsDir, observedThreadID) {
		return nil, fmt.Sprintf("codex did not persist session state for thread %q", observedThreadID)
	}

	completedTurns := 1
	if ctx.priorMeta != nil {
		completedTurns = ctx.priorMeta.CompletedTurns + 1
	}
	meta := codexSessionMetadata{
		ThreadID:       observedThreadID,
		WorkspaceDir:   ctx.workspaceDir,
		RunnerVersion:  ctx.runnerVersion,
		CompletedTurns: completedTurns,
		UpdatedAt:      time.Now().UTC(),
	}
	if lastCumulative {
		if state, err := parseCodexUsageState(lastRawUsage); err == nil {
			meta.Cumulative = state
		}
	}
	if err := writeCodexSessionMetadata(ctx.metadataDir, meta); err != nil {
		return nil, fmt.Sprintf("persist codex session metadata: %v", err)
	}

	if req.Session.Mode == "resume" {
		cloned := *req.Session.Handle
		return &cloned, ""
	}
	return &contract.SessionHandle{
		ID:            observedThreadID,
		Executor:      "agent/codex",
		RunnerVersion: ctx.runnerVersion,
		ExpiresAt:     time.Now().UTC().Add(codexSessionTTL),
		Recoverable:   true,
	}, ""
}
