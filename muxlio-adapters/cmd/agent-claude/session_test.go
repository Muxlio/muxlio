package main

import (
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/muxlio/muxlio-adapters/adapter"
	"github.com/muxlio/muxlio-adapters/contract"
)

// sessionTestWorkspace roots authorized workspaces for session slugs that mirror
// Claude's on-disk layout. t.TempDir() can sit under a very deep TMPDIR (Muxlio
// recipe runs), and encoded project paths would exceed filesystem limits.
func sessionTestWorkspace(t *testing.T) string {
	t.Helper()
	base := "/tmp"
	if runtime.GOOS == "windows" {
		base = os.TempDir()
	}
	dir, err := os.MkdirTemp(base, "muxlio-claude-sess-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	return dir
}

func runClaudeSessionRequest(t *testing.T, bin, fakeCLI, claudeConfigDir string, req adapter.Request) adapter.Response {
	t.Helper()
	rawReq, err := json.Marshal(req)
	if err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command(bin)
	cmd.Env = []string{
		"PATH=/bin:/usr/bin",
		"CLAUDE_CLI=" + fakeCLI,
		"HOME=" + filepath.Dir(claudeConfigDir),
		"CLAUDE_CONFIG_DIR=" + claudeConfigDir,
	}
	cmd.Stdin = strings.NewReader(string(rawReq))
	out, err := cmd.Output()
	if err != nil {
		t.Fatalf("agent-claude process failed: %v\n%s", err, out)
	}
	var resp adapter.Response
	if err := json.Unmarshal(out, &resp); err != nil {
		t.Fatalf("invalid response JSON: %v\n%s", err, out)
	}
	return resp
}

func writeFakeSessionClaude(t *testing.T, dir, version, body string) string {
	t.Helper()
	script := "#!/bin/sh\n" +
		"if [ \"$1\" = \"--version\" ]; then echo '" + version + " (Claude Code)'; exit 0; fi\n" +
		"if [ \"$1\" = \"auth\" ]; then echo 'authenticated'; exit 0; fi\n" +
		body
	path := filepath.Join(dir, "claude")
	if err := os.WriteFile(path, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestClaudePersistentSessionCreateAndResumeLifecycle(t *testing.T) {
	bin := buildAgentClaude(t)
	workspace := sessionTestWorkspace(t)
	resolvedWorkspace, _ := filepath.EvalSymlinks(workspace)
	if resolvedWorkspace == "" {
		resolvedWorkspace = workspace
	}
	projectSlug := encodeClaudeProjectSlug(resolvedWorkspace)
	scratch1 := t.TempDir()
	scratch2 := t.TempDir()
	homeRoot := t.TempDir()
	claudeDir := filepath.Join(homeRoot, ".claude")
	fakeDir := t.TempDir()

	fakeCLI := writeFakeSessionClaude(t, fakeDir, "2.1.311", fmt.Sprintf(`
RESUME_ID=""
NO_PERSIST=0
PREV=""
for arg in "$@"; do
  if [ "$arg" = "--continue" ] || [ "$arg" = "-c" ]; then
    echo "forbidden --continue/-c flag used" >&2
    exit 2
  fi
  if [ "$arg" = "--no-session-persistence" ]; then
    NO_PERSIST=1
  fi
  if [ "$PREV" = "--resume" ]; then
    RESUME_ID="$arg"
  fi
  PREV="$arg"
done
if [ "$NO_PERSIST" = "1" ]; then
  echo '{"type":"system","model":"claude-sonnet"}'
  echo '{"type":"result","result":"stateless ok","usage":{"input_tokens":10,"output_tokens":5,"cache_read_input_tokens":0,"cache_creation_input_tokens":0}}'
  exit 0
fi
PROJ_DIR="$CLAUDE_CONFIG_DIR/projects/%s"
mkdir -p "$PROJ_DIR"
if [ -z "$RESUME_ID" ]; then
  SID="claude-sess-777"
  echo '{"turn":1}' > "$PROJ_DIR/$SID.jsonl"
  echo '{"type":"system","session_id":"'"$SID"'","model":"claude-sonnet-4-6"}'
  echo '{"type":"assistant","session_id":"'"$SID"'","message":{"model":"claude-sonnet-4-6","content":"created turn 1"}}'
  echo '{"type":"result","session_id":"'"$SID"'","result":"created turn 1","modelUsage":{"claude-sonnet-4-6":{"inputTokens":20,"outputTokens":10,"cacheReadInputTokens":0,"cacheCreationInputTokens":80}},"total_cost_usd":0.0012}'
else
  echo '{"type":"system","session_id":"'"$RESUME_ID"'","model":"claude-sonnet-4-6"}'
  echo '{"type":"assistant","session_id":"'"$RESUME_ID"'","message":{"model":"claude-sonnet-4-6","content":"resumed turn 2"}}'
  echo '{"type":"result","session_id":"'"$RESUME_ID"'","result":"resumed turn 2","modelUsage":{"claude-sonnet-4-6":{"inputTokens":15,"outputTokens":8,"cacheReadInputTokens":80,"cacheCreationInputTokens":10}},"total_cost_usd":0.0004}'
fi
`, projectSlug))

	// Stateless request uses --no-session-persistence and returns nil Session.
	statelessResp := runClaudeSessionRequest(t, bin, fakeCLI, claudeDir, adapter.Request{
		Authorization: fixtureAuthorization(),
		Executor:      "agent/claude",
		Workspace:     workspace,
		WorkDir:       scratch1,
		Task:          "stateless call",
	})
	if statelessResp.Error != "" || statelessResp.Session != nil {
		t.Fatalf("unexpected stateless response: %+v", statelessResp)
	}

	// Turn 1: create persistent session.
	createResp := runClaudeSessionRequest(t, bin, fakeCLI, claudeDir, adapter.Request{
		Authorization: fixtureAuthorization(),
		Executor:      "agent/claude",
		Workspace:     workspace,
		WorkDir:       scratch1,
		Task:          "Implement turn 1",
		Session:       &contract.SessionRequest{Mode: "create", TurnNumber: 1},
	})
	if createResp.Error != "" || !createResp.TurnCompleted || createResp.Session == nil {
		t.Fatalf("create failed: %+v", createResp)
	}
	if createResp.Session.ID != "claude-sess-777" || createResp.Session.RunnerVersion != "2.1.311" || !createResp.Session.Recoverable {
		t.Fatalf("unexpected Claude session handle: %+v", createResp.Session)
	}
	if createResp.Accounting == nil || len(createResp.Accounting.Sessions) != 1 || createResp.Accounting.Sessions[0].ID != "claude-sess-777" || createResp.Accounting.Sessions[0].Isolated {
		t.Fatalf("missing Claude accounting session: %+v", createResp.Accounting)
	}
	if got := createResp.Accounting.Entries[0].Tokens; got.Input.Collected.Value != "100" || got.CacheWrite.Collected.Value != "80" {
		t.Fatalf("unexpected turn 1 tokens: %+v", got)
	}

	handle := *createResp.Session
	handle.OwnerWorker = "worker-1"
	handle.OwnerEnvironment = "env-1"

	// Turn 2: resume persistent session.
	resumeResp := runClaudeSessionRequest(t, bin, fakeCLI, claudeDir, adapter.Request{
		Authorization: fixtureAuthorization(),
		Executor:      "agent/claude",
		Workspace:     workspace,
		WorkDir:       scratch2,
		Task:          "Fix turn 2",
		Session:       &contract.SessionRequest{Mode: "resume", Handle: &handle, TurnNumber: 2},
	})
	if resumeResp.Error != "" {
		t.Fatalf("resume failed: %s", resumeResp.Error)
	}
	if resumeResp.Session == nil || !resumeResp.Session.Equal(handle) {
		t.Fatalf("resume handle mismatch: got %+v, want %+v", resumeResp.Session, handle)
	}
	if got := resumeResp.Accounting.Entries[0].Tokens; got.Input.Collected.Value != "105" || got.CacheRead.Collected.Value != "80" || got.CacheWrite.Collected.Value != "10" {
		t.Fatalf("unexpected turn 2 tokens: %+v", got)
	}
}

func TestClaudeSessionFailureModes(t *testing.T) {
	bin := buildAgentClaude(t)
	workspace := sessionTestWorkspace(t)
	resolvedWorkspace, _ := filepath.EvalSymlinks(workspace)
	if resolvedWorkspace == "" {
		resolvedWorkspace = workspace
	}
	projectSlug := encodeClaudeProjectSlug(resolvedWorkspace)
	homeRoot := t.TempDir()
	claudeDir := filepath.Join(homeRoot, ".claude")

	validHandle := func(id string) *contract.SessionHandle {
		return &contract.SessionHandle{
			ID:               id,
			Executor:         "agent/claude",
			RunnerVersion:    "2.1.311",
			OwnerWorker:      "w1",
			OwnerEnvironment: "env1",
			ExpiresAt:        time.Now().UTC().Add(time.Hour),
			Recoverable:      true,
		}
	}

	t.Run("deleted_conversation_rejected_before_dispatch", func(t *testing.T) {
		fakeDir := t.TempDir()
		called := filepath.Join(fakeDir, "called")
		fakeCLI := writeFakeSessionClaude(t, fakeDir, "2.1.311", "touch "+called+"\nexit 0\n")
		resp := runClaudeSessionRequest(t, bin, fakeCLI, claudeDir, adapter.Request{
			Authorization: fixtureAuthorization(),
			Executor:      "agent/claude",
			Workspace:     workspace,
			WorkDir:       t.TempDir(),
			Task:          "resume deleted",
			Session:       &contract.SessionRequest{Mode: "resume", Handle: validHandle("deleted-sess")},
		})
		if !strings.Contains(resp.Error, "conversation state missing") {
			t.Fatalf("expected deleted conversation error, got: %s", resp.Error)
		}
		if _, err := os.Stat(called); !os.IsNotExist(err) {
			t.Fatal("claude CLI invoked despite deleted conversation")
		}
	})

	t.Run("wrong_project_dir_rejected_before_dispatch", func(t *testing.T) {
		otherWorkspace := sessionTestWorkspace(t)
		resolvedOther, _ := filepath.EvalSymlinks(otherWorkspace)
		otherSlug := encodeClaudeProjectSlug(resolvedOther)
		otherProjDir := filepath.Join(claudeDir, "projects", otherSlug)
		if err := os.MkdirAll(otherProjDir, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(otherProjDir, "wrong-proj-sess.jsonl"), []byte("{}"), 0o600); err != nil {
			t.Fatal(err)
		}
		fakeDir := t.TempDir()
		called := filepath.Join(fakeDir, "called")
		fakeCLI := writeFakeSessionClaude(t, fakeDir, "2.1.311", "touch "+called+"\nexit 0\n")
		resp := runClaudeSessionRequest(t, bin, fakeCLI, claudeDir, adapter.Request{
			Authorization: fixtureAuthorization(),
			Executor:      "agent/claude",
			Workspace:     workspace,
			WorkDir:       t.TempDir(),
			Task:          "resume in wrong dir",
			Session:       &contract.SessionRequest{Mode: "resume", Handle: validHandle("wrong-proj-sess")},
		})
		if !strings.Contains(resp.Error, "cross-directory session resume") {
			t.Fatalf("expected wrong project dir rejection, got: %s", resp.Error)
		}
		if _, err := os.Stat(called); !os.IsNotExist(err) {
			t.Fatal("claude CLI invoked despite wrong project dir")
		}
	})

	t.Run("expired_handle_rejected_before_dispatch", func(t *testing.T) {
		fakeDir := t.TempDir()
		called := filepath.Join(fakeDir, "called")
		fakeCLI := writeFakeSessionClaude(t, fakeDir, "2.1.311", "touch "+called+"\nexit 0\n")
		expired := validHandle("expired-sess")
		expired.ExpiresAt = time.Now().UTC().Add(-time.Minute)
		resp := runClaudeSessionRequest(t, bin, fakeCLI, claudeDir, adapter.Request{
			Authorization: fixtureAuthorization(),
			Executor:      "agent/claude",
			Workspace:     workspace,
			WorkDir:       t.TempDir(),
			Task:          "resume expired",
			Session:       &contract.SessionRequest{Mode: "resume", Handle: expired},
		})
		if !strings.Contains(resp.Error, "expired") {
			t.Fatalf("expected expired handle rejection, got: %s", resp.Error)
		}
		if _, err := os.Stat(called); !os.IsNotExist(err) {
			t.Fatal("claude CLI invoked despite expired handle")
		}
	})

	t.Run("invalid_credential_and_unsupported_cli_surface_actionable_errors", func(t *testing.T) {
		projDir := filepath.Join(claudeDir, "projects", projectSlug)
		_ = os.MkdirAll(projDir, 0o700)
		_ = os.WriteFile(filepath.Join(projDir, "auth-sess.jsonl"), []byte("{}"), 0o600)

		fakeDir := t.TempDir()
		authCLI := writeFakeSessionClaude(t, fakeDir, "2.1.311", `
echo '{"type":"result","session_id":"auth-sess","is_error":true,"error":"Invalid API key · Please run /login","total_cost_usd":0}'
echo 'authentication failed' >&2
exit 1
`)
		authResp := runClaudeSessionRequest(t, bin, authCLI, claudeDir, adapter.Request{
			Authorization: fixtureAuthorization(),
			Executor:      "agent/claude",
			Workspace:     workspace,
			WorkDir:       t.TempDir(),
			Task:          "resume bad auth",
			Session:       &contract.SessionRequest{Mode: "resume", Handle: validHandle("auth-sess")},
		})
		if !strings.Contains(authResp.Error, "claude auth login") || authResp.Session != nil || authResp.Availability == nil {
			t.Fatalf("expected auth failure classification without session commit, got: %+v", authResp)
		}

		unsupportedCLI := writeFakeSessionClaude(t, fakeDir, "2.1.311", `
echo 'error: unknown option --resume' >&2
exit 1
`)
		unsupportedResp := runClaudeSessionRequest(t, bin, unsupportedCLI, claudeDir, adapter.Request{
			Authorization: fixtureAuthorization(),
			Executor:      "agent/claude",
			Workspace:     workspace,
			WorkDir:       t.TempDir(),
			Task:          "resume old cli",
			Session:       &contract.SessionRequest{Mode: "resume", Handle: validHandle("auth-sess")},
		})
		if !strings.Contains(unsupportedResp.Error, "compatible") || unsupportedResp.Session != nil {
			t.Fatalf("expected unsupported CLI compatibility error, got: %+v", unsupportedResp)
		}
	})

	t.Run("cumulative_usage_fixture_and_missing_output_on_completed_turn", func(t *testing.T) {
		fakeDir := t.TempDir()
		fakeCLI := writeFakeSessionClaude(t, fakeDir, "2.1.311", fmt.Sprintf(`
RESUME_ID=""
PREV=""
for arg in "$@"; do
  if [ "$PREV" = "--resume" ]; then RESUME_ID="$arg"; fi
  PREV="$arg"
done
PROJ_DIR="$CLAUDE_CONFIG_DIR/projects/%s"
mkdir -p "$PROJ_DIR"
if [ -z "$RESUME_ID" ]; then
  SID="cum-sess-1"
  echo '{}' > "$PROJ_DIR/$SID.jsonl"
  echo '{"type":"result","session_id":"'"$SID"'","result":"t1","cumulative":true,"modelUsage":{"claude-sonnet-4-6":{"inputTokens":20,"outputTokens":10,"cacheReadInputTokens":0,"cacheCreationInputTokens":80}},"total_cost_usd":0.0010}'
else
  echo '{"type":"result","session_id":"'"$RESUME_ID"'","result":"t2","cumulative":true,"modelUsage":{"claude-sonnet-4-6":{"inputTokens":35,"outputTokens":18,"cacheReadInputTokens":80,"cacheCreationInputTokens":90}},"total_cost_usd":0.0016}'
fi
`, projectSlug))

		c1 := runClaudeSessionRequest(t, bin, fakeCLI, claudeDir, adapter.Request{
			Authorization: fixtureAuthorization(),
			Executor:      "agent/claude",
			Workspace:     workspace,
			WorkDir:       t.TempDir(),
			Task:          "turn 1",
			Session:       &contract.SessionRequest{Mode: "create", TurnNumber: 1},
		})
		if c1.Error != "" || c1.Session == nil {
			t.Fatalf("turn 1 failed: %+v", c1)
		}
		h := *c1.Session
		h.OwnerWorker = "w1"
		h.OwnerEnvironment = "env1"

		// Turn 2 also declares a missing artifact file to verify TurnCompleted + Session preservation.
		c2 := runClaudeSessionRequest(t, bin, fakeCLI, claudeDir, adapter.Request{
			Authorization: fixtureAuthorization(),
			Executor:      "agent/claude",
			Workspace:     workspace,
			WorkDir:       t.TempDir(),
			Task:          "turn 2",
			Outputs:       map[string]adapter.OutputDecl{"notes": {Mime: "text/markdown", Path: "notes.md"}},
			Session:       &contract.SessionRequest{Mode: "resume", Handle: &h, TurnNumber: 2},
		})
		if c2.Error == "" || !c2.TurnCompleted || c2.Session == nil || !c2.Session.Equal(h) {
			t.Fatalf("expected TurnCompleted + Session preserved on missing output, got: %+v", c2)
		}
		// Turn 1 total input = 100 (20+0+80), Turn 2 cumulative total input = 205 (35+80+90) -> delta = 105!
		tokens := c2.Accounting.Entries[0].Tokens
		if tokens.Input.Collected.Value != "105" || tokens.Output.Collected.Value != "8" || tokens.CacheRead.Collected.Value != "80" || tokens.CacheWrite.Collected.Value != "10" {
			t.Fatalf("unexpected cumulative delta tokens: %+v", tokens)
		}
		if c2.Accounting.Entries[0].Costs[0].Amount.Collected.Value != "0.0006" {
			t.Fatalf("unexpected cumulative delta cost: %+v", c2.Accounting.Entries[0].Costs)
		}

		// Turn 4 skipping Turn 3 has non-contiguous baseline -> cumulative report must stay unknown (nil), not guessed!
		cSkip := runClaudeSessionRequest(t, bin, fakeCLI, claudeDir, adapter.Request{
			Authorization: fixtureAuthorization(),
			Executor:      "agent/claude",
			Workspace:     workspace,
			WorkDir:       t.TempDir(),
			Task:          "turn 4 skipped baseline",
			Session:       &contract.SessionRequest{Mode: "resume", Handle: &h, TurnNumber: 4},
		})
		if len(cSkip.Accounting.Entries) != 0 {
			t.Fatalf("non-contiguous cumulative baseline must remain unknown, got entries: %+v", cSkip.Accounting.Entries)
		}
	})

	t.Run("cumulative_resume_omitted_turnNumber_skips_delta", func(t *testing.T) {
		fakeDir := t.TempDir()
		fakeCLI := writeFakeSessionClaude(t, fakeDir, "2.1.311", fmt.Sprintf(`
RESUME_ID=""
PREV=""
for arg in "$@"; do
  if [ "$PREV" = "--resume" ]; then RESUME_ID="$arg"; fi
  PREV="$arg"
done
PROJ_DIR="$CLAUDE_CONFIG_DIR/projects/%s"
mkdir -p "$PROJ_DIR"
if [ -z "$RESUME_ID" ]; then
  SID="omit-turn-sess"
  echo '{}' > "$PROJ_DIR/$SID.jsonl"
  echo '{"type":"result","session_id":"'"$SID"'","result":"t1","cumulative":true,"modelUsage":{"claude-sonnet-4-6":{"inputTokens":20,"outputTokens":10,"cacheReadInputTokens":0,"cacheCreationInputTokens":80}},"total_cost_usd":0.0010}'
else
  echo '{"type":"result","session_id":"'"$RESUME_ID"'","result":"t4","cumulative":true,"modelUsage":{"claude-sonnet-4-6":{"inputTokens":35,"outputTokens":18,"cacheReadInputTokens":80,"cacheCreationInputTokens":90}},"total_cost_usd":0.0016}'
fi
`, projectSlug))
		c1 := runClaudeSessionRequest(t, bin, fakeCLI, claudeDir, adapter.Request{
			Authorization: fixtureAuthorization(),
			Executor:      "agent/claude",
			Workspace:     workspace,
			WorkDir:       t.TempDir(),
			Task:          "turn 1",
			Session:       &contract.SessionRequest{Mode: "create", TurnNumber: 1},
		})
		if c1.Error != "" || c1.Session == nil {
			t.Fatalf("turn 1 failed: %+v", c1)
		}
		h := *c1.Session
		h.OwnerWorker = "w1"
		h.OwnerEnvironment = "env1"
		cOmit := runClaudeSessionRequest(t, bin, fakeCLI, claudeDir, adapter.Request{
			Authorization: fixtureAuthorization(),
			Executor:      "agent/claude",
			Workspace:     workspace,
			WorkDir:       t.TempDir(),
			Task:          "turn 4 with omitted turn number",
			Session:       &contract.SessionRequest{Mode: "resume", Handle: &h},
		})
		if len(cOmit.Accounting.Entries) != 0 {
			t.Fatalf("omitted turnNumber must not derive cumulative delta, got entries: %+v", cOmit.Accounting.Entries)
		}
	})
}

func TestLiveClaudePersistentSession(t *testing.T) {
	if os.Getenv("MUXLIO_LIVE_CLAUDE_SESSION_TEST") != "1" {
		t.Skip("set MUXLIO_LIVE_CLAUDE_SESSION_TEST=1 to run live Claude session test")
	}
	bin := buildAgentClaude(t)
	workspace := t.TempDir()
	scratch1 := t.TempDir()
	scratch2 := t.TempDir()

	rawCreate, _ := json.Marshal(adapter.Request{
		Authorization: fixtureAuthorization(),
		Executor:      "agent/claude",
		Workspace:     workspace,
		WorkDir:       scratch1,
		Task:          "Remember the token MUXLIO-CLAUDE-99 and reply OK.",
		Session:       &contract.SessionRequest{Mode: "create", TurnNumber: 1},
	})
	cmd1 := exec.Command(bin)
	cmd1.Stdin = strings.NewReader(string(rawCreate))
	out1, err := cmd1.Output()
	if err != nil {
		t.Fatalf("live create failed: %v\n%s", err, out1)
	}
	var resp1 adapter.Response
	if err := json.Unmarshal(out1, &resp1); err != nil || resp1.Error != "" || resp1.Session == nil {
		t.Fatalf("live create response: %v %+v", err, resp1)
	}
	h := *resp1.Session
	h.OwnerWorker = "live-worker"
	h.OwnerEnvironment = "live-env"
	rawResume, _ := json.Marshal(adapter.Request{
		Authorization: fixtureAuthorization(),
		Executor:      "agent/claude",
		Workspace:     workspace,
		WorkDir:       scratch2,
		Task:          "Reply with the exact token from turn 1.",
		Session:       &contract.SessionRequest{Mode: "resume", Handle: &h, TurnNumber: 2},
	})
	cmd2 := exec.Command(bin)
	cmd2.Stdin = strings.NewReader(string(rawResume))
	out2, err := cmd2.Output()
	if err != nil {
		t.Fatalf("live resume failed: %v\n%s", err, out2)
	}
	var resp2 adapter.Response
	if err := json.Unmarshal(out2, &resp2); err != nil || resp2.Error != "" {
		t.Fatalf("live resume response: %v %+v", err, resp2)
	}
	text, _ := resp2.Outputs["_text"].(map[string]any)["data"].(string)
	if !strings.Contains(text, "MUXLIO-CLAUDE-99") {
		t.Fatalf("live resumed session forgot turn 1 token: %q", text)
	}
}
