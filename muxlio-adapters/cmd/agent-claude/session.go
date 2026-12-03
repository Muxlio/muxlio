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

const claudeSessionTTL = 24 * time.Hour

type claudeSessionContext struct {
	stateRoot     string
	projectsDir   string
	metadataDir   string
	workspaceDir  string
	projectSlug   string
	runnerVersion string
	priorMeta     *claudeSessionMetadata
}

type claudeSessionMetadata struct {
	SessionID      string            `json:"sessionId"`
	WorkspaceDir   string            `json:"workspaceDir"`
	ProjectSlug    string            `json:"projectSlug"`
	RunnerVersion  string            `json:"runnerVersion"`
	CompletedTurns int               `json:"completedTurns"`
	Cumulative     *claudeUsageState `json:"cumulative,omitempty"`
	UpdatedAt      time.Time         `json:"updatedAt"`
}

type claudeUsageState struct {
	Input      *int64 `json:"input,omitempty"`
	Output     *int64 `json:"output,omitempty"`
	CacheRead  *int64 `json:"cacheRead,omitempty"`
	CacheWrite *int64 `json:"cacheWrite,omitempty"`
	Reasoning  *int64 `json:"reasoning,omitempty"`
	CostUSD    string `json:"costUsd,omitempty"`
}

// encodeClaudeProjectSlug mirrors Claude Code's project path slugging, where
// non-alphanumeric path characters (such as '/', '.', '_') become '-'.
func encodeClaudeProjectSlug(workspaceDir string) string {
	clean := filepath.Clean(workspaceDir)
	var b strings.Builder
	b.Grow(len(clean))
	for _, r := range clean {
		if (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') || r == '-' {
			b.WriteRune(r)
		} else {
			b.WriteByte('-')
		}
	}
	return b.String()
}

func isClaudePathWithin(base, target string) bool {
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

func resolveClaudeStateRoot(req *adapter.Request) (string, error) {
	stateRoot := strings.TrimSpace(os.Getenv("CLAUDE_CONFIG_DIR"))
	if stateRoot == "" {
		home := strings.TrimSpace(os.Getenv("HOME"))
		if home == "" {
			return "", fmt.Errorf("persistent Claude session requires HOME or CLAUDE_CONFIG_DIR")
		}
		if !filepath.IsAbs(home) {
			return "", fmt.Errorf("persistent Claude session HOME must be an absolute path")
		}
		if req.WorkDir != "" && isClaudePathWithin(req.WorkDir, home) {
			return "", fmt.Errorf("persistent Claude session cannot store state inside per-attempt scratch directory; configure agentHome or a persistent session mount")
		}
		stateRoot = filepath.Join(home, ".claude")
	} else {
		if !filepath.IsAbs(stateRoot) {
			return "", fmt.Errorf("CLAUDE_CONFIG_DIR must be an absolute path")
		}
		if req.WorkDir != "" && isClaudePathWithin(req.WorkDir, stateRoot) {
			return "", fmt.Errorf("CLAUDE_CONFIG_DIR cannot point inside per-attempt scratch directory")
		}
	}
	return filepath.Clean(stateRoot), nil
}

func ensureClaudeWritableDir(dir string) error {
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

// findClaudeSessionFiles finds conversation files matching sessionID under projectsDir,
// returning whether one exists in expectedProjectSlug and any other project slugs found.
func findClaudeSessionFiles(projectsDir, expectedProjectSlug, sessionID string) (inExpected bool, otherProjectSlugs []string) {
	if sessionID == "" {
		return false, nil
	}
	_ = filepath.WalkDir(projectsDir, func(path string, d fs.DirEntry, err error) error {
		if err != nil || d == nil || d.IsDir() {
			return nil
		}
		base := d.Name()
		if base != sessionID+".jsonl" && base != sessionID && !strings.HasPrefix(base, sessionID+".") {
			return nil
		}
		rel, relErr := filepath.Rel(projectsDir, path)
		if relErr != nil {
			return nil
		}
		parts := strings.Split(rel, string(filepath.Separator))
		slug := ""
		if len(parts) > 1 {
			slug = parts[0]
		}
		if slug == "" || slug == expectedProjectSlug {
			inExpected = true
		} else {
			otherProjectSlugs = append(otherProjectSlugs, slug)
		}
		return nil
	})
	return inExpected, otherProjectSlugs
}

func prepareClaudeSession(req *adapter.Request, workspaceDir, runnerVersion string) (*claudeSessionContext, error) {
	if req.Session == nil {
		return nil, nil
	}
	if strings.TrimSpace(runnerVersion) == "" {
		return nil, fmt.Errorf("claude runner version unavailable; refusing persistent session execution")
	}
	stateRoot, err := resolveClaudeStateRoot(req)
	if err != nil {
		return nil, err
	}
	projectsDir := filepath.Join(stateRoot, "projects")
	metadataDir := filepath.Join(stateRoot, ".muxlio-sessions")
	if err := ensureClaudeWritableDir(projectsDir); err != nil {
		return nil, fmt.Errorf("claude session storage unavailable: %w", err)
	}
	if err := ensureClaudeWritableDir(metadataDir); err != nil {
		return nil, fmt.Errorf("claude session metadata storage unavailable: %w", err)
	}

	projectSlug := encodeClaudeProjectSlug(workspaceDir)
	ctx := &claudeSessionContext{
		stateRoot:     stateRoot,
		projectsDir:   projectsDir,
		metadataDir:   metadataDir,
		workspaceDir:  workspaceDir,
		projectSlug:   projectSlug,
		runnerVersion: runnerVersion,
	}

	if req.Session.Mode == "resume" {
		if req.Session.Handle == nil || req.Session.Handle.ID == "" {
			return nil, fmt.Errorf("resume requires a Claude session handle")
		}
		if strings.ContainsAny(req.Session.Handle.ID, "/\\\x00") {
			return nil, fmt.Errorf("invalid Claude session handle ID")
		}
		if !time.Now().Before(req.Session.Handle.ExpiresAt) {
			return nil, fmt.Errorf("claude session %q expired at %s; refusing to start a new conversation", req.Session.Handle.ID, req.Session.Handle.ExpiresAt.UTC().Format(time.RFC3339))
		}
		if req.Session.Handle.RunnerVersion != runnerVersion {
			return nil, fmt.Errorf("claude runner version changed from %q to %q; refusing unsafe session resume", req.Session.Handle.RunnerVersion, runnerVersion)
		}
		metaPath := filepath.Join(metadataDir, req.Session.Handle.ID+".json")
		if raw, err := os.ReadFile(metaPath); err == nil {
			var meta claudeSessionMetadata
			if json.Unmarshal(raw, &meta) == nil {
				if meta.WorkspaceDir != "" && meta.WorkspaceDir != workspaceDir {
					return nil, fmt.Errorf("claude session %q belongs to project directory %q, not %q; refusing cross-directory session resume", req.Session.Handle.ID, meta.WorkspaceDir, workspaceDir)
				}
				ctx.priorMeta = &meta
			}
		}
		inExpected, otherSlugs := findClaudeSessionFiles(projectsDir, projectSlug, req.Session.Handle.ID)
		if !inExpected {
			if len(otherSlugs) > 0 {
				return nil, fmt.Errorf("claude session %q belongs to project %q, not current project %q (%s); refusing cross-directory session resume", req.Session.Handle.ID, otherSlugs[0], projectSlug, workspaceDir)
			}
			return nil, fmt.Errorf("claude conversation state missing for session %q; refusing to start a new conversation", req.Session.Handle.ID)
		}
	}
	return ctx, nil
}

func isClaudeUsageCumulative(ev map[string]json.RawMessage) bool {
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

func extractClaudeUsageState(entry contract.AccountingEntry) *claudeUsageState {
	if entry.Tokens == nil && len(entry.Costs) == 0 {
		return nil
	}
	parseCount := func(m contract.Measure[contract.Count]) *int64 {
		if m.Collected == nil {
			return nil
		}
		v, err := strconv.ParseInt(string(m.Collected.Value), 10, 64)
		if err != nil {
			return nil
		}
		return &v
	}
	st := &claudeUsageState{}
	if entry.Tokens != nil {
		st.Input = parseCount(entry.Tokens.Input)
		st.Output = parseCount(entry.Tokens.Output)
		st.CacheRead = parseCount(entry.Tokens.CacheRead)
		st.CacheWrite = parseCount(entry.Tokens.CacheWrite)
		st.Reasoning = parseCount(entry.Tokens.Reasoning)
	}
	for _, c := range entry.Costs {
		if c.Currency == "USD" && c.Amount.Collected != nil {
			st.CostUSD = string(c.Amount.Collected.Value)
			break
		}
	}
	return st
}

func subtractClaudeDecimal(cur, prev string) (contract.Amount, bool) {
	if cur == "" || prev == "" {
		return "", false
	}
	delta, err := accounting.SubtractAmount(contract.Amount(cur), contract.Amount(prev))
	if err != nil {
		return "", false
	}
	return delta, true
}

func resolveClaudeTurnAccounting(ctx *claudeSessionContext, req *adapter.Request, entry contract.AccountingEntry, cumulative bool) (contract.AccountingEntry, *claudeUsageState, error) {
	rawState := extractClaudeUsageState(entry)
	if !cumulative || req.Session == nil || req.Session.Mode != "resume" {
		return entry, rawState, nil
	}
	// Cumulative session report on resume: convert ONLY with a verified baseline from the immediately preceding turn.
	if ctx == nil || ctx.priorMeta == nil || ctx.priorMeta.Cumulative == nil {
		return contract.AccountingEntry{ID: entry.ID, Model: entry.Model}, rawState, nil
	}
	if req.Session.TurnNumber != ctx.priorMeta.CompletedTurns+1 {
		return contract.AccountingEntry{ID: entry.ID, Model: entry.Model}, rawState, nil
	}
	prev := ctx.priorMeta.Cumulative
	out := contract.AccountingEntry{ID: entry.ID, Model: entry.Model}
	if rawState != nil {
		deltaReading := func(c, p *int64) contract.Measure[contract.Count] {
			if c == nil || p == nil || *c < *p {
				return contract.Measure[contract.Count]{}
			}
			return contract.Measure[contract.Count]{
				Collected: &contract.Reading[contract.Count]{
					Value:    contract.Count(strconv.FormatInt(*c-*p, 10)),
					Source:   "claude-session-delta",
					Fidelity: "derived-exact",
				},
			}
		}
		tm := &contract.TokenMeasures{
			Input:      deltaReading(rawState.Input, prev.Input),
			Output:     deltaReading(rawState.Output, prev.Output),
			CacheRead:  deltaReading(rawState.CacheRead, prev.CacheRead),
			CacheWrite: deltaReading(rawState.CacheWrite, prev.CacheWrite),
			Reasoning:  deltaReading(rawState.Reasoning, prev.Reasoning),
		}
		if tm.Input.Collected != nil && tm.Output.Collected != nil {
			if total, err := accounting.AddCount(tm.Input.Collected.Value, tm.Output.Collected.Value); err == nil {
				tm.Total.Collected = &contract.Reading[contract.Count]{
					Value:    total,
					Source:   "claude-session-delta",
					Fidelity: "derived-exact",
				}
			}
		}
		if tm.Input.Collected != nil || tm.Output.Collected != nil || tm.CacheRead.Collected != nil || tm.CacheWrite.Collected != nil || tm.Reasoning.Collected != nil {
			out.Tokens = tm
		}
		if deltaAmt, ok := subtractClaudeDecimal(rawState.CostUSD, prev.CostUSD); ok {
			out.Costs = []contract.CostMeasure{{
				Currency: "USD",
				Basis:    "unspecified",
				Amount: contract.Measure[contract.Amount]{
					Collected: &contract.Reading[contract.Amount]{
						Value:    deltaAmt,
						Source:   "claude-session-delta",
						Fidelity: "provider-estimate",
					},
				},
			}}
		}
	}
	return out, rawState, nil
}

func writeClaudeSessionMetadata(metadataDir string, meta claudeSessionMetadata) error {
	if strings.ContainsAny(meta.SessionID, "/\\\x00") {
		return fmt.Errorf("invalid Claude session ID")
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

func finalizeClaudeSession(
	ctx *claudeSessionContext,
	req *adapter.Request,
	observedSessionID string,
	completed bool,
	runErr string,
	cumulativeState *claudeUsageState,
	cumulative bool,
) (*contract.SessionHandle, string) {
	if req.Session == nil || ctx == nil {
		return nil, ""
	}
	if !completed || runErr != "" {
		return nil, ""
	}
	if observedSessionID == "" {
		return nil, "claude stream did not report a session_id"
	}
	if strings.ContainsAny(observedSessionID, "/\\\x00") {
		return nil, "claude reported an invalid session_id"
	}
	if req.Session.Mode == "resume" && observedSessionID != req.Session.Handle.ID {
		return nil, fmt.Sprintf("claude resumed unexpected session %q (expected %q); refusing silent new conversation", observedSessionID, req.Session.Handle.ID)
	}
	inExpected, otherSlugs := findClaudeSessionFiles(ctx.projectsDir, ctx.projectSlug, observedSessionID)
	if !inExpected {
		if len(otherSlugs) > 0 {
			return nil, fmt.Sprintf("claude persisted session %q under unexpected project %q instead of %q", observedSessionID, otherSlugs[0], ctx.projectSlug)
		}
		return nil, fmt.Sprintf("claude did not persist conversation state for session %q", observedSessionID)
	}

	completedTurns := 1
	if ctx.priorMeta != nil {
		completedTurns = ctx.priorMeta.CompletedTurns + 1
	}
	meta := claudeSessionMetadata{
		SessionID:      observedSessionID,
		WorkspaceDir:   ctx.workspaceDir,
		ProjectSlug:    ctx.projectSlug,
		RunnerVersion:  ctx.runnerVersion,
		CompletedTurns: completedTurns,
		UpdatedAt:      time.Now().UTC(),
	}
	if cumulative {
		meta.Cumulative = cumulativeState
	}
	if err := writeClaudeSessionMetadata(ctx.metadataDir, meta); err != nil {
		return nil, fmt.Sprintf("persist claude session metadata: %v", err)
	}

	if req.Session.Mode == "resume" {
		cloned := *req.Session.Handle
		return &cloned, ""
	}
	return &contract.SessionHandle{
		ID:            observedSessionID,
		Executor:      "agent/claude",
		RunnerVersion: ctx.runnerVersion,
		ExpiresAt:     time.Now().UTC().Add(claudeSessionTTL),
		Recoverable:   true,
	}, ""
}
