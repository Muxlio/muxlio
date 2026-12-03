package main

import (
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/muxlio/muxlio-adapters/adapter"
	"github.com/muxlio/muxlio-adapters/contract"
)

func runCodexSessionRequest(t *testing.T, bin, fakeDir, codexHome string, req adapter.Request) adapter.Response {
	t.Helper()
	rawReq, err := json.Marshal(req)
	if err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command(bin)
	cmd.Env = []string{
		"PATH=" + fakeDir + ":/bin:/usr/bin",
		"HOME=" + filepath.Dir(codexHome),
		"CODEX_HOME=" + codexHome,
	}
	cmd.Stdin = strings.NewReader(string(rawReq))
	out, err := cmd.Output()
	if err != nil {
		t.Fatalf("agent-codex process failed: %v\n%s", err, out)
	}
	var resp adapter.Response
	if err := json.Unmarshal(out, &resp); err != nil {
		t.Fatalf("invalid response JSON: %v\n%s", err, out)
	}
	return resp
}

func writeFakeSessionCodex(t *testing.T, dir, version, body string) string {
	t.Helper()
	script := "#!/bin/sh\n" +
		"if [ \"$1\" = \"--version\" ]; then echo 'codex-cli " + version + "'; exit 0; fi\n" +
		"if [ \"$1\" = \"login\" ]; then echo 'Logged in'; exit 0; fi\n" +
		body
	path := filepath.Join(dir, "codex")
	if err := os.WriteFile(path, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestCodexPersistentSessionCreateAndResumeLifecycle(t *testing.T) {
	bin := buildAgentCodex(t)
	workspace := t.TempDir()
	scratch1 := t.TempDir()
	scratch2 := t.TempDir()
	homeRoot := t.TempDir()
	codexHome := filepath.Join(homeRoot, ".codex")
	fakeDir := t.TempDir()
	argsLog := filepath.Join(fakeDir, "args.log")

	writeFakeSessionCodex(t, fakeDir, "0.170.0", fmt.Sprintf(`
printf '===CALL===\n' >> %q
printf '%%s\n' "$@" >> %q
IS_RESUME=0
RESUME_ID=""
PREV=""
for arg in "$@"; do
  if [ "$arg" = "--ephemeral" ]; then
    echo "unexpected --ephemeral in persistent mode" >&2
    exit 2
  fi
  if [ "$arg" = "--last" ]; then
    echo "forbidden --last flag used" >&2
    exit 2
  fi
  if [ "$PREV" = "--" ] && [ "$IS_RESUME" = "1" ] && [ -z "$RESUME_ID" ]; then
    RESUME_ID="$arg"
  fi
  if [ "$arg" = "resume" ]; then
    IS_RESUME=1
  fi
  PREV="$arg"
done
mkdir -p "$CODEX_HOME/sessions/2026/12/01"
if [ "$IS_RESUME" = "0" ]; then
  TID="thread-codex-1111"
  echo '{"saved":true}' > "$CODEX_HOME/sessions/2026/12/01/rollout-2026-$TID.jsonl"
  echo '{"type":"thread.started","thread_id":"'"$TID"'"}'
  echo '{"type":"item.completed","item":{"id":"i1","type":"agent_message","text":"created turn 1","phase":"final_answer"}}'
  echo '{"type":"turn.completed","usage":{"input_tokens":100,"output_tokens":20,"cached_input_tokens":0}}'
else
  echo '{"type":"thread.started","thread_id":"'"$RESUME_ID"'"}'
  echo '{"type":"item.completed","item":{"id":"i2","type":"agent_message","text":"resumed turn 2","phase":"final_answer"}}'
  echo '{"type":"turn.completed","usage":{"input_tokens":140,"output_tokens":15,"cached_input_tokens":90}}'
fi
`, argsLog, argsLog))

	// Turn 1: create
	createResp := runCodexSessionRequest(t, bin, fakeDir, codexHome, adapter.Request{
		Authorization: fixtureAuthorization(),
		Executor:      "agent/codex",
		Workspace:     workspace,
		WorkDir:       scratch1,
		Task:          "Implement step 1",
		Session:       &contract.SessionRequest{Mode: "create", TurnNumber: 1},
	})
	if createResp.Error != "" {
		t.Fatalf("create failed: %s", createResp.Error)
	}
	if !createResp.TurnCompleted || createResp.Session == nil {
		t.Fatalf("expected TurnCompleted + Session handle, got %+v", createResp)
	}
	if createResp.Session.ID != "thread-codex-1111" || createResp.Session.RunnerVersion != "0.170.0" || !createResp.Session.Recoverable {
		t.Fatalf("unexpected session handle: %+v", createResp.Session)
	}
	assertCodexAccounting(t, createResp.Accounting, "100", "20", "0")
	if len(createResp.Accounting.Sessions) != 1 || createResp.Accounting.Sessions[0].ID != "thread-codex-1111" || createResp.Accounting.Sessions[0].Isolated {
		t.Fatalf("expected non-isolated accounting session, got %+v", createResp.Accounting.Sessions)
	}

	// Stamp worker/env ownership as workers/session.go does before resume.
	handle := *createResp.Session
	handle.OwnerWorker = "worker-1"
	handle.OwnerEnvironment = "env-1"

	// Turn 2: resume
	resumeResp := runCodexSessionRequest(t, bin, fakeDir, codexHome, adapter.Request{
		Authorization: fixtureAuthorization(),
		Executor:      "agent/codex",
		Workspace:     workspace,
		WorkDir:       scratch2,
		Task:          "Fix step 2",
		Session:       &contract.SessionRequest{Mode: "resume", Handle: &handle, TurnNumber: 2},
	})
	if resumeResp.Error != "" {
		t.Fatalf("resume failed: %s", resumeResp.Error)
	}
	if resumeResp.Session == nil || !resumeResp.Session.Equal(handle) {
		t.Fatalf("resume handle mismatch: got %+v, want %+v", resumeResp.Session, handle)
	}
	// Verify historical turn 1 tokens (100/20) were NOT double-counted into turn 2 (140/15/90).
	assertCodexAccounting(t, resumeResp.Accounting, "140", "15", "90")
	if got, _ := resumeResp.Outputs["_text"].(map[string]any)["data"].(string); got != "resumed turn 2" {
		t.Fatalf("unexpected text output: %q", got)
	}
}

func TestCodexSessionFailureModesAndIsolation(t *testing.T) {
	bin := buildAgentCodex(t)
	workspace := t.TempDir()
	homeRoot := t.TempDir()
	codexHome := filepath.Join(homeRoot, ".codex")
	if err := os.MkdirAll(filepath.Join(codexHome, "sessions"), 0o700); err != nil {
		t.Fatal(err)
	}

	t.Run("scratch_home_isolation_rejected_before_dispatch", func(t *testing.T) {
		scratch := t.TempDir()
		fakeDir := t.TempDir()
		called := filepath.Join(fakeDir, "called")
		writeFakeSessionCodex(t, fakeDir, "0.170.0", "touch "+called+"\nexit 1\n")
		rawReq, _ := json.Marshal(adapter.Request{
			Authorization: fixtureAuthorization(),
			Executor:      "agent/codex",
			Workspace:     workspace,
			WorkDir:       scratch,
			Task:          "noop",
			Session:       &contract.SessionRequest{Mode: "create"},
		})
		cmd := exec.Command(bin)
		// Simulate isolated per-attempt HOME pointing inside scratch WorkDir.
		cmd.Env = []string{"PATH=" + fakeDir + ":/bin:/usr/bin", "HOME=" + scratch}
		cmd.Stdin = strings.NewReader(string(rawReq))
		out, err := cmd.Output()
		if err != nil {
			t.Fatal(err)
		}
		var resp adapter.Response
		_ = json.Unmarshal(out, &resp)
		if !strings.Contains(resp.Error, "per-attempt scratch") {
			t.Fatalf("expected scratch isolation rejection, got: %s", resp.Error)
		}
		if _, statErr := os.Stat(called); !os.IsNotExist(statErr) {
			t.Fatal("codex was invoked despite scratch-only HOME")
		}
	})

	t.Run("spurious_rollout_filename_does_not_satisfy_resume", func(t *testing.T) {
		scratch := t.TempDir()
		fakeDir := t.TempDir()
		called := filepath.Join(fakeDir, "called")
		writeFakeSessionCodex(t, fakeDir, "0.170.0", "touch "+called+"\nexit 0\n")
		rollout := filepath.Join(codexHome, "sessions", "rollout-data.jsonl")
		if err := os.WriteFile(rollout, []byte("{}"), 0o600); err != nil {
			t.Fatal(err)
		}
		handle := &contract.SessionHandle{
			ID:               "a",
			Executor:         "agent/codex",
			RunnerVersion:    "0.170.0",
			OwnerWorker:      "w1",
			OwnerEnvironment: "env1",
			ExpiresAt:        time.Now().UTC().Add(time.Hour),
			Recoverable:      true,
		}
		resp := runCodexSessionRequest(t, bin, fakeDir, codexHome, adapter.Request{
			Authorization: fixtureAuthorization(),
			Executor:      "agent/codex",
			Workspace:     workspace,
			WorkDir:       scratch,
			Task:          "resume spurious",
			Session:       &contract.SessionRequest{Mode: "resume", Handle: handle},
		})
		if !strings.Contains(resp.Error, "session state missing") {
			t.Fatalf("expected missing session state error, got: %s", resp.Error)
		}
		if _, statErr := os.Stat(called); !os.IsNotExist(statErr) {
			t.Fatal("codex was invoked despite spurious rollout filename match")
		}
	})

	t.Run("missing_session_storage_on_resume_fails_before_dispatch", func(t *testing.T) {
		scratch := t.TempDir()
		fakeDir := t.TempDir()
		called := filepath.Join(fakeDir, "called")
		writeFakeSessionCodex(t, fakeDir, "0.170.0", "touch "+called+"\nexit 0\n")
		handle := &contract.SessionHandle{
			ID:               "missing-thread-id",
			Executor:         "agent/codex",
			RunnerVersion:    "0.170.0",
			OwnerWorker:      "w1",
			OwnerEnvironment: "env1",
			ExpiresAt:        time.Now().UTC().Add(time.Hour),
			Recoverable:      true,
		}
		resp := runCodexSessionRequest(t, bin, fakeDir, codexHome, adapter.Request{
			Authorization: fixtureAuthorization(),
			Executor:      "agent/codex",
			Workspace:     workspace,
			WorkDir:       scratch,
			Task:          "resume missing",
			Session:       &contract.SessionRequest{Mode: "resume", Handle: handle},
		})
		if !strings.Contains(resp.Error, "session state missing") {
			t.Fatalf("expected missing session state error, got: %s", resp.Error)
		}
		if _, statErr := os.Stat(called); !os.IsNotExist(statErr) {
			t.Fatal("codex was invoked despite missing session state")
		}
	})

	t.Run("runner_version_change_rejected_before_dispatch", func(t *testing.T) {
		scratch := t.TempDir()
		fakeDir := t.TempDir()
		called := filepath.Join(fakeDir, "called")
		writeFakeSessionCodex(t, fakeDir, "0.171.0", "touch "+called+"\nexit 0\n")
		rollout := filepath.Join(codexHome, "sessions", "rollout-thread-ver.jsonl")
		if err := os.WriteFile(rollout, []byte("{}"), 0o600); err != nil {
			t.Fatal(err)
		}
		handle := &contract.SessionHandle{
			ID:               "thread-ver",
			Executor:         "agent/codex",
			RunnerVersion:    "0.170.0",
			OwnerWorker:      "w1",
			OwnerEnvironment: "env1",
			ExpiresAt:        time.Now().UTC().Add(time.Hour),
			Recoverable:      true,
		}
		resp := runCodexSessionRequest(t, bin, fakeDir, codexHome, adapter.Request{
			Authorization: fixtureAuthorization(),
			Executor:      "agent/codex",
			Workspace:     workspace,
			WorkDir:       scratch,
			Task:          "resume upgraded",
			Session:       &contract.SessionRequest{Mode: "resume", Handle: handle},
		})
		if !strings.Contains(resp.Error, "runner version changed") {
			t.Fatalf("expected runner version mismatch error, got: %s", resp.Error)
		}
		if _, statErr := os.Stat(called); !os.IsNotExist(statErr) {
			t.Fatal("codex was invoked despite runner version change")
		}
	})

	t.Run("mismatched_resumed_thread_id_rejected", func(t *testing.T) {
		scratch := t.TempDir()
		fakeDir := t.TempDir()
		rollout := filepath.Join(codexHome, "sessions", "rollout-expected-id.jsonl")
		_ = os.WriteFile(rollout, []byte("{}"), 0o600)
		_ = os.WriteFile(filepath.Join(codexHome, "sessions", "rollout-different-id.jsonl"), []byte("{}"), 0o600)
		writeFakeSessionCodex(t, fakeDir, "0.170.0", `
echo '{"type":"thread.started","thread_id":"different-id"}'
echo '{"type":"turn.completed"}'
`)
		handle := &contract.SessionHandle{
			ID:               "expected-id",
			Executor:         "agent/codex",
			RunnerVersion:    "0.170.0",
			OwnerWorker:      "w1",
			OwnerEnvironment: "env1",
			ExpiresAt:        time.Now().UTC().Add(time.Hour),
			Recoverable:      true,
		}
		resp := runCodexSessionRequest(t, bin, fakeDir, codexHome, adapter.Request{
			Authorization: fixtureAuthorization(),
			Executor:      "agent/codex",
			Workspace:     workspace,
			WorkDir:       scratch,
			Task:          "resume",
			Session:       &contract.SessionRequest{Mode: "resume", Handle: handle},
		})
		if !strings.Contains(resp.Error, "unexpected thread") || resp.Session != nil {
			t.Fatalf("expected mismatched thread rejection with nil session, got: %+v", resp)
		}
	})

	t.Run("malformed_thread_started_and_interrupted_turn_rejected", func(t *testing.T) {
		scratch := t.TempDir()
		fakeDir := t.TempDir()
		writeFakeSessionCodex(t, fakeDir, "0.170.0", `
echo '{"type":"thread.started","thread_id":""}'
echo '{"type":"turn.completed"}'
`)
		resp := runCodexSessionRequest(t, bin, fakeDir, codexHome, adapter.Request{
			Authorization: fixtureAuthorization(),
			Executor:      "agent/codex",
			Workspace:     workspace,
			WorkDir:       scratch,
			Task:          "create",
			Session:       &contract.SessionRequest{Mode: "create"},
		})
		if !strings.Contains(resp.Error, "malformed codex thread.started") || resp.Session != nil {
			t.Fatalf("expected malformed thread.started error, got: %+v", resp)
		}

		writeFakeSessionCodex(t, fakeDir, "0.170.0", `
mkdir -p "$CODEX_HOME/sessions"
echo '{}' > "$CODEX_HOME/sessions/rollout-interrupted.jsonl"
echo '{"type":"thread.started","thread_id":"interrupted"}'
echo '{"type":"item.started","item":{"id":"i1"}}'
exit 1
`)
		interrupted := runCodexSessionRequest(t, bin, fakeDir, codexHome, adapter.Request{
			Authorization: fixtureAuthorization(),
			Executor:      "agent/codex",
			Workspace:     workspace,
			WorkDir:       scratch,
			Task:          "create interrupted",
			Session:       &contract.SessionRequest{Mode: "create"},
		})
		if interrupted.Error == "" || interrupted.Session != nil || interrupted.TurnCompleted {
			t.Fatalf("interrupted turn must not commit session handle: %+v", interrupted)
		}
	})

	t.Run("completed_turn_with_missing_declared_output_preserves_session_handle", func(t *testing.T) {
		scratch := t.TempDir()
		fakeDir := t.TempDir()
		writeFakeSessionCodex(t, fakeDir, "0.170.0", `
mkdir -p "$CODEX_HOME/sessions"
echo '{}' > "$CODEX_HOME/sessions/rollout-turn-done.jsonl"
echo '{"type":"thread.started","thread_id":"turn-done"}'
echo '{"type":"turn.completed","usage":{"input_tokens":25,"output_tokens":5,"cached_input_tokens":0}}'
`)
		resp := runCodexSessionRequest(t, bin, fakeDir, codexHome, adapter.Request{
			Authorization: fixtureAuthorization(),
			Executor:      "agent/codex",
			Workspace:     workspace,
			WorkDir:       scratch,
			Task:          "write artifact",
			Outputs:       map[string]adapter.OutputDecl{"report": {Mime: "text/markdown", Path: "report.md"}},
			Session:       &contract.SessionRequest{Mode: "create"},
		})
		if resp.Error == "" || !resp.TurnCompleted || resp.Session == nil || resp.Session.ID != "turn-done" {
			t.Fatalf("expected TurnCompleted + Session preserved alongside missing output error, got: %+v", resp)
		}
	})

	t.Run("cumulative_usage_delta_and_concurrent_sessions", func(t *testing.T) {
		fakeDir := t.TempDir()
		writeFakeSessionCodex(t, fakeDir, "0.170.0", `
SCOPE_ID=""
IS_RESUME=0
PREV=""
for arg in "$@"; do
  if [ "$PREV" = "--" ] && [ "$IS_RESUME" = "1" ] && [ -z "$SCOPE_ID" ]; then
    SCOPE_ID="$arg"
  fi
  if [ "$arg" = "resume" ]; then
    IS_RESUME=1
  fi
  PREV="$arg"
done
mkdir -p "$CODEX_HOME/sessions"
if [ "$IS_RESUME" = "0" ]; then
  TID="concurrent-$$"
  echo '{}' > "$CODEX_HOME/sessions/rollout-$TID.jsonl"
  echo '{"type":"thread.started","thread_id":"'"$TID"'"}'
  echo '{"type":"turn.completed","cumulative":true,"usage":{"input_tokens":100,"output_tokens":30,"cached_input_tokens":10}}'
else
  echo '{"type":"thread.started","thread_id":"'"$SCOPE_ID"'"}'
  echo '{"type":"turn.completed","cumulative":true,"usage":{"input_tokens":260,"output_tokens":55,"cached_input_tokens":95}}'
fi
`)
		var wg sync.WaitGroup
		wg.Add(2)
		for i := 0; i < 2; i++ {
			go func() {
				defer wg.Done()
				ws := t.TempDir()
				sc1 := t.TempDir()
				sc2 := t.TempDir()
				c1 := runCodexSessionRequest(t, bin, fakeDir, codexHome, adapter.Request{
					Authorization: fixtureAuthorization(),
					Executor:      "agent/codex",
					Workspace:     ws,
					WorkDir:       sc1,
					Task:          "turn 1",
					Session:       &contract.SessionRequest{Mode: "create", TurnNumber: 1},
				})
				if c1.Error != "" || c1.Session == nil {
					t.Errorf("concurrent create failed: %+v", c1)
					return
				}
				h := *c1.Session
				h.OwnerWorker = "w1"
				h.OwnerEnvironment = "env1"
				c2 := runCodexSessionRequest(t, bin, fakeDir, codexHome, adapter.Request{
					Authorization: fixtureAuthorization(),
					Executor:      "agent/codex",
					Workspace:     ws,
					WorkDir:       sc2,
					Task:          "turn 2",
					Session:       &contract.SessionRequest{Mode: "resume", Handle: &h, TurnNumber: 2},
				})
				if c2.Error != "" {
					t.Errorf("concurrent resume failed: %+v", c2)
					return
				}
				assertCodexAccounting(t, c2.Accounting, "160", "25", "85")
			}()
		}
		wg.Wait()
	})
}

func TestCodexSessionRolloutFilenameMatching(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "rollout-data.jsonl"), []byte("{}"), 0o600); err != nil {
		t.Fatal(err)
	}
	if codexSessionFileExists(dir, "a") {
		t.Fatal(`thread id "a" must not match rollout-data.jsonl`)
	}
	if !codexSessionFileExists(dir, "data") {
		t.Fatal(`expected thread id "data" to match rollout-data.jsonl`)
	}
	nested := filepath.Join(dir, "2026", "12")
	if err := os.MkdirAll(nested, 0o700); err != nil {
		t.Fatal(err)
	}
	tid := "thread-codex-1111"
	if err := os.WriteFile(filepath.Join(nested, "rollout-2026-"+tid+".jsonl"), []byte("{}"), 0o600); err != nil {
		t.Fatal(err)
	}
	if !codexSessionFileExists(dir, tid) {
		t.Fatal("expected nested dated rollout file to match thread id")
	}
}

func TestLiveCodexPersistentSession(t *testing.T) {
	if os.Getenv("MUXLIO_LIVE_CODEX_SESSION_TEST") != "1" {
		t.Skip("set MUXLIO_LIVE_CODEX_SESSION_TEST=1 to run live Codex session test")
	}
	bin := buildAgentCodex(t)
	workspace := t.TempDir()
	scratch1 := t.TempDir()
	scratch2 := t.TempDir()

	rawCreate, _ := json.Marshal(adapter.Request{
		Authorization: fixtureAuthorization(),
		Executor:      "agent/codex",
		Workspace:     workspace,
		WorkDir:       scratch1,
		Task:          "Remember the token MUXLIO-CODEX-42 and reply OK.",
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
		Executor:      "agent/codex",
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
	if !strings.Contains(text, "MUXLIO-CODEX-42") {
		t.Fatalf("live resumed session forgot turn 1 token: %q", text)
	}
}
