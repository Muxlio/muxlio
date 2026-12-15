package main

import (
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/muxlio/muxlio-adapters/adapter"
	"github.com/muxlio/muxlio-adapters/contract"
)

func runPiSessionRequest(t *testing.T, bin, fakeDir, sessionRoot, home, workspace, scratch string, req adapter.Request) adapter.Response {
	t.Helper()
	rawReq, err := json.Marshal(req)
	if err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command(bin)
	cmd.Env = []string{
		"PATH=" + fakeDir + ":/bin:/usr/bin",
		"HOME=" + home,
		"MUXLIO_PI_SESSION_DIR=" + sessionRoot,
	}
	cmd.Stdin = strings.NewReader(string(rawReq))
	out, err := cmd.Output()
	if err != nil {
		t.Fatalf("agent-pi process failed: %v\n%s", err, out)
	}
	var resp adapter.Response
	if err := json.Unmarshal(out, &resp); err != nil {
		t.Fatalf("invalid response JSON: %v\n%s", err, out)
	}
	return resp
}

func writePiSessionHeader(t *testing.T, path, id, cwd string) {
	t.Helper()
	line := fmt.Sprintf(`{"type":"session","version":3,"id":%q,"timestamp":"2024-12-03T14:00:00.000Z","cwd":%q}`, id, cwd) + "\n"
	if err := os.WriteFile(path, []byte(line), 0o600); err != nil {
		t.Fatal(err)
	}
}

func writeFakeSessionPi(t *testing.T, dir, version, body string) {
	t.Helper()
	script := "#!/bin/sh\n" +
		"if [ \"$1\" = \"--version\" ]; then echo '" + version + "'; exit 0; fi\n" +
		body
	path := filepath.Join(dir, "pi")
	if err := os.WriteFile(path, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
}

func TestPiPersistentSessionCreateAndResume(t *testing.T) {
	bin := buildAgentPi(t)
	workspace := t.TempDir()
	scratch1 := t.TempDir()
	scratch2 := t.TempDir()
	homeRoot := t.TempDir()
	sessionRoot := filepath.Join(homeRoot, "pi-sessions")
	fakeDir := t.TempDir()
	script, err := os.ReadFile("testdata/pi-session.sh")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(fakeDir, "pi"), script, 0o700); err != nil {
		t.Fatal(err)
	}

	create := runPiSessionRequest(t, bin, fakeDir, sessionRoot, homeRoot, workspace, scratch1, adapter.Request{
		Authorization:        fixtureAuthorization(),
		Executor:             "agent/pi",
		ExecutorVersion:      "1",
		Workspace:            workspace,
		WorkDir:              scratch1,
		HostExecutionAllowed: true,
		Task:                 "turn 1",
		Session:              &contract.SessionRequest{Mode: "create", TurnNumber: 1},
	})
	if create.Error != "" || !create.TurnCompleted || create.Session == nil {
		t.Fatalf("create failed: %+v", create)
	}
	checkPiTotal(t, create.Accounting, "135")
	if create.Session.Executor != "agent/pi" || !create.Session.Recoverable {
		t.Fatalf("handle: %+v", create.Session)
	}

	handle := *create.Session
	handle.OwnerWorker = "worker-1"
	handle.OwnerEnvironment = "env-1"

	resume1 := runPiSessionRequest(t, bin, fakeDir, sessionRoot, homeRoot, workspace, scratch2, adapter.Request{
		Authorization:        fixtureAuthorization(),
		Executor:             "agent/pi",
		ExecutorVersion:      "1",
		Workspace:            workspace,
		WorkDir:              scratch2,
		HostExecutionAllowed: true,
		Task:                 "turn 2",
		Session:              &contract.SessionRequest{Mode: "resume", Handle: &handle, TurnNumber: 2},
	})
	if resume1.Error != "" || !resume1.TurnCompleted || resume1.Session == nil || !resume1.Session.Equal(handle) {
		t.Fatalf("resume1: %+v", resume1)
	}
	checkPiTotal(t, resume1.Accounting, "35")
	text, _ := resume1.Outputs["_text"].(map[string]any)
	if text == nil || text["data"] != "resumed turn" {
		t.Fatalf("resume text: %+v", resume1.Outputs["_text"])
	}

	resume2 := runPiSessionRequest(t, bin, fakeDir, sessionRoot, homeRoot, workspace, t.TempDir(), adapter.Request{
		Authorization:        fixtureAuthorization(),
		Executor:             "agent/pi",
		ExecutorVersion:      "1",
		Workspace:            workspace,
		WorkDir:              t.TempDir(),
		HostExecutionAllowed: true,
		Task:                 "turn 3",
		Session:              &contract.SessionRequest{Mode: "resume", Handle: &handle, TurnNumber: 3},
	})
	if resume2.Error != "" || !resume2.TurnCompleted {
		t.Fatalf("resume2: %+v", resume2)
	}
	checkPiTotal(t, resume2.Accounting, "35")
}

func TestPiSessionFailureModes(t *testing.T) {
	bin := buildAgentPi(t)
	workspace, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	homeRoot := t.TempDir()
	sessionRoot := filepath.Join(homeRoot, "pi-sessions")
	metadataDir := filepath.Join(sessionRoot, ".muxlio-sessions")
	sessionsDir := filepath.Join(sessionRoot, "agent", "sessions")
	_ = os.MkdirAll(metadataDir, 0o700)
	_ = os.MkdirAll(sessionsDir, 0o700)

	t.Run("scratch_home_rejected", func(t *testing.T) {
		scratch := t.TempDir()
		fakeDir := t.TempDir()
		called := filepath.Join(fakeDir, "called")
		writeFakeSessionPi(t, fakeDir, "1.0.0", "touch "+called+"\nexit 1\n")
		raw, _ := json.Marshal(adapter.Request{
			Authorization: fixtureAuthorization(), Executor: "agent/pi", Workspace: workspace,
			WorkDir: scratch, HostExecutionAllowed: true, Session: &contract.SessionRequest{Mode: "create"},
		})
		cmd := exec.Command(bin)
		cmd.Env = []string{"PATH=" + fakeDir + ":/bin:/usr/bin", "HOME=" + scratch}
		cmd.Stdin = strings.NewReader(string(raw))
		out, _ := cmd.Output()
		var resp adapter.Response
		_ = json.Unmarshal(out, &resp)
		if !strings.Contains(resp.Error, "per-attempt scratch") {
			t.Fatalf("got: %s", resp.Error)
		}
		if _, err := os.Stat(called); !os.IsNotExist(err) {
			t.Fatal("pi invoked despite scratch HOME")
		}
	})

	t.Run("missing_metadata_before_dispatch", func(t *testing.T) {
		fakeDir := t.TempDir()
		called := filepath.Join(fakeDir, "called")
		writeFakeSessionPi(t, fakeDir, "1.0.0", "touch "+called+"\n")
		h := &contract.SessionHandle{
			ID: "missing123", Executor: "agent/pi", RunnerVersion: "1.0.0",
			OwnerWorker: "w1", OwnerEnvironment: "e1",
			ExpiresAt: time.Now().UTC().Add(time.Hour), Recoverable: true,
		}
		resp := runPiSessionRequest(t, bin, fakeDir, sessionRoot, homeRoot, workspace, t.TempDir(), adapter.Request{
			Authorization: fixtureAuthorization(), Executor: "agent/pi", Workspace: workspace,
			WorkDir: t.TempDir(), HostExecutionAllowed: true,
			Session: &contract.SessionRequest{Mode: "resume", Handle: h},
		})
		if !strings.Contains(resp.Error, "metadata missing") {
			t.Fatalf("got: %s", resp.Error)
		}
		if _, err := os.Stat(called); !os.IsNotExist(err) {
			t.Fatal("pi invoked")
		}
	})

	t.Run("runner_version_mismatch", func(t *testing.T) {
		id := "runnerver1"
		sessionFile := filepath.Join(sessionsDir, "--"+id+"--", "2024_"+id+".jsonl")
		_ = os.MkdirAll(filepath.Dir(sessionFile), 0o700)
		writePiSessionHeader(t, sessionFile, id, workspace)
		meta, _ := json.Marshal(piSessionMetadata{
			SessionID: id, SessionFile: sessionFile, WorkspaceDir: workspace,
			RunnerVersion: "1.0.0", ExecutorVersion: "1", CompletedTurns: 1,
		})
		_ = os.WriteFile(filepath.Join(metadataDir, id+".json"), meta, 0o600)
		fakeDir := t.TempDir()
		writeFakeSessionPi(t, fakeDir, "9.9.9", "exit 0\n")
		h := &contract.SessionHandle{
			ID: id, Executor: "agent/pi", RunnerVersion: "1.0.0",
			OwnerWorker: "w1", OwnerEnvironment: "e1",
			ExpiresAt: time.Now().UTC().Add(time.Hour), Recoverable: true,
		}
		resp := runPiSessionRequest(t, bin, fakeDir, sessionRoot, homeRoot, workspace, t.TempDir(), adapter.Request{
			Authorization: fixtureAuthorization(), Executor: "agent/pi", Workspace: workspace,
			WorkDir: t.TempDir(), HostExecutionAllowed: true,
			Session: &contract.SessionRequest{Mode: "resume", Handle: h},
		})
		if !strings.Contains(resp.Error, "Pi RPC requires") && !strings.Contains(resp.Error, "runner version") {
			t.Fatalf("got: %s", resp.Error)
		}
	})

	t.Run("wrong_workspace", func(t *testing.T) {
		id := "wrkspace1"
		sessionFile := filepath.Join(sessionsDir, "--"+id+"--", "2024_"+id+".jsonl")
		_ = os.MkdirAll(filepath.Dir(sessionFile), 0o700)
		writePiSessionHeader(t, sessionFile, id, workspace)
		meta, _ := json.Marshal(piSessionMetadata{SessionID: id, SessionFile: sessionFile, WorkspaceDir: workspace, RunnerVersion: "1.0.0", ExecutorVersion: "1"})
		_ = os.WriteFile(filepath.Join(metadataDir, id+".json"), meta, 0o600)
		fakeDir := t.TempDir()
		writeFakeSessionPi(t, fakeDir, "1.0.0", "exit 0\n")
		h := &contract.SessionHandle{
			ID: id, Executor: "agent/pi", RunnerVersion: "1.0.0",
			OwnerWorker: "w1", OwnerEnvironment: "e1",
			ExpiresAt: time.Now().UTC().Add(time.Hour), Recoverable: true,
		}
		other := t.TempDir()
		resp := runPiSessionRequest(t, bin, fakeDir, sessionRoot, homeRoot, other, t.TempDir(), adapter.Request{
			Authorization: fixtureAuthorization(), Executor: "agent/pi", Workspace: other,
			WorkDir: t.TempDir(), HostExecutionAllowed: true,
			Session: &contract.SessionRequest{Mode: "resume", Handle: h},
		})
		if !strings.Contains(resp.Error, "cross-workspace") {
			t.Fatalf("got: %s", resp.Error)
		}
	})

	t.Run("expired_handle", func(t *testing.T) {
		id := "expired01"
		sessionFile := filepath.Join(sessionsDir, "--"+id+"--", "2024_"+id+".jsonl")
		_ = os.MkdirAll(filepath.Dir(sessionFile), 0o700)
		writePiSessionHeader(t, sessionFile, id, workspace)
		meta, _ := json.Marshal(piSessionMetadata{SessionID: id, SessionFile: sessionFile, WorkspaceDir: workspace, RunnerVersion: "1.0.0", ExecutorVersion: "1"})
		_ = os.WriteFile(filepath.Join(metadataDir, id+".json"), meta, 0o600)
		h := &contract.SessionHandle{
			ID: id, Executor: "agent/pi", RunnerVersion: "1.0.0",
			OwnerWorker: "w1", OwnerEnvironment: "e1",
			ExpiresAt: time.Now().UTC().Add(-time.Minute), Recoverable: true,
		}
		fakeDir := t.TempDir()
		writeFakeSessionPi(t, fakeDir, "1.0.0", "exit 0\n")
		resp := runPiSessionRequest(t, bin, fakeDir, sessionRoot, homeRoot, workspace, t.TempDir(), adapter.Request{
			Authorization: fixtureAuthorization(), Executor: "agent/pi", Workspace: workspace,
			WorkDir: t.TempDir(), HostExecutionAllowed: true,
			Session: &contract.SessionRequest{Mode: "resume", Handle: h},
		})
		if !strings.Contains(resp.Error, "expired") {
			t.Fatalf("got: %s", resp.Error)
		}
	})

	t.Run("model_config_change", func(t *testing.T) {
		id := "modelcfg1"
		sessionFile := filepath.Join(sessionsDir, "--"+id+"--", "2024_"+id+".jsonl")
		_ = os.MkdirAll(filepath.Dir(sessionFile), 0o700)
		writePiSessionHeader(t, sessionFile, id, workspace)
		meta, _ := json.Marshal(piSessionMetadata{
			SessionID: id, SessionFile: sessionFile, WorkspaceDir: workspace,
			RunnerVersion: "1.0.0", ExecutorVersion: "1",
			EffectiveConfig: piEffectiveConfig{Provider: "anthropic", Model: "claude-sonnet", ProjectApproved: true},
		})
		_ = os.WriteFile(filepath.Join(metadataDir, id+".json"), meta, 0o600)
		auth := fixtureAuthorization()
		auth.AllowedModels = []string{"openai/gpt-4"}
		raw, _ := json.Marshal(map[string]string{"provider": "openai", "model": "gpt-4"})
		h := &contract.SessionHandle{
			ID: id, Executor: "agent/pi", RunnerVersion: "1.0.0",
			OwnerWorker: "w1", OwnerEnvironment: "e1",
			ExpiresAt: time.Now().UTC().Add(time.Hour), Recoverable: true,
		}
		fakeDir := t.TempDir()
		writeFakeSessionPi(t, fakeDir, "1.0.0", "exit 0\n")
		resp := runPiSessionRequest(t, bin, fakeDir, sessionRoot, homeRoot, workspace, t.TempDir(), adapter.Request{
			Authorization: auth, Executor: "agent/pi", Workspace: workspace, Params: raw,
			WorkDir: t.TempDir(), HostExecutionAllowed: true,
			Session: &contract.SessionRequest{Mode: "resume", Handle: h},
		})
		if !strings.Contains(resp.Error, "provider, model, or tool policy changed") {
			t.Fatalf("got: %s", resp.Error)
		}
	})

	t.Run("failed_output_preserves_session", func(t *testing.T) {
		fakeDir := t.TempDir()
		writeFakeSessionPi(t, fakeDir, "1.0.0", `
SESSION_DIR=""
SESSION_ID=""
PREV=""
for i in "$@"; do
  case "$PREV" in
    --session-dir) SESSION_DIR="$i" ;;
    --session-id) SESSION_ID="$i" ;;
  esac
  PREV="$i"
done
mkdir -p "$SESSION_DIR/--$SESSION_ID--"
SESSION_FILE="$SESSION_DIR/--$SESSION_ID--/2024_$SESSION_ID.jsonl"
echo '{"type":"session","version":3,"id":"'"$SESSION_ID"'","timestamp":"2024-12-03T14:00:00.000Z","cwd":"/tmp"}' > "$SESSION_FILE"
read -r STATE_LINE
printf '{"type":"response","id":"muxlio-state","command":"get_state","success":true,"data":{"model":{"provider":"fixture","id":"fixture-model"},"sessionId":"%s","sessionFile":"%s"}}\n' "$SESSION_ID" "$SESSION_FILE"
read -r BASELINE_LINE
printf '{"type":"response","id":"muxlio-baseline-stats","command":"get_session_stats","success":true,"data":{"tokens":{"input":0,"output":0,"total":0}}}\n'
read -r PROMPT_LINE
printf '{"type":"response","id":"muxlio-prompt","command":"prompt","success":true,"data":{"disposition":"started"}}\n'
printf '{"type":"agent_start"}\n{"type":"agent_end","messages":[{"role":"assistant","stopReason":"stop","content":[{"type":"text","text":"ok"}]}],"willRetry":false}\n{"type":"agent_settled"}\n'
read -r FINAL_LINE
printf '{"type":"response","id":"muxlio-final-state","command":"get_state","success":true,"data":{"sessionId":"%s","sessionFile":"%s"}}\n' "$SESSION_ID" "$SESSION_FILE"
read -r FINAL_STATS_LINE
printf '{"type":"response","id":"muxlio-final-stats","command":"get_session_stats","success":true,"data":{"tokens":{"input":10,"output":5,"total":15}}}\n'
`)
		resp := runPiSessionRequest(t, bin, fakeDir, sessionRoot, homeRoot, workspace, t.TempDir(), adapter.Request{
			Authorization: fixtureAuthorization(), Executor: "agent/pi", ExecutorVersion: "1",
			Workspace: workspace, WorkDir: t.TempDir(), HostExecutionAllowed: true, Task: "x",
			Session: &contract.SessionRequest{Mode: "create"},
			Outputs: map[string]adapter.OutputDecl{"missing": {Path: "absent.txt"}},
		})
		if !resp.TurnCompleted || resp.Session == nil || !strings.Contains(resp.Error, "missing") {
			t.Fatalf("F04: %+v", resp)
		}
	})
}

func writePiSessionFileAt(t *testing.T, path, id string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	writePiSessionHeader(t, path, id, "/workspace")
}

func writePiSessionRawAt(t *testing.T, path, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
}

func piExactHeaderFixture(t *testing.T) (stateRoot, sessionsDir, metadataDir, workspace string) {
	t.Helper()
	stateRoot = t.TempDir()
	sessionsDir, metadataDir = piSessionDirs(stateRoot)
	for _, dir := range []string{sessionsDir, metadataDir} {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	workspace = t.TempDir()
	return stateRoot, sessionsDir, metadataDir, workspace
}

func piExactHeaderResumeRequest(id string) *adapter.Request {
	return &adapter.Request{
		Authorization: fixtureAuthorization(),
		Session: &contract.SessionRequest{Mode: "resume", TurnNumber: 2, Handle: &contract.SessionHandle{
			ID: id, Executor: "agent/pi", RunnerVersion: "1.0.0",
			OwnerWorker: "worker-1", OwnerEnvironment: "env-1",
			ExpiresAt: time.Now().UTC().Add(time.Hour), Recoverable: true,
		}},
	}
}

func writePiStoredMetadata(t *testing.T, metadataDir, workspace, sessionFile string) {
	t.Helper()
	meta := piSessionMetadata{
		SessionID:       "sess-1",
		SessionFile:     sessionFile,
		WorkspaceDir:    workspace,
		RunnerVersion:   "1.0.0",
		ExecutorVersion: "1",
		EffectiveConfig: piEffectiveConfig{ProjectApproved: true},
		CompletedTurns:  1,
	}
	if err := writePiSessionMetadata(metadataDir, meta); err != nil {
		t.Fatal(err)
	}
}

func readPiPersistedMetadata(t *testing.T, metadataDir, id string) piSessionMetadata {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join(metadataDir, id+".json"))
	if err != nil {
		t.Fatal(err)
	}
	var meta piSessionMetadata
	if err := json.Unmarshal(raw, &meta); err != nil {
		t.Fatal(err)
	}
	return meta
}

func TestFindPiSessionFileExactHeaderID(t *testing.T) {
	t.Run("selects_only_exact_header_among_filename_prefixes", func(t *testing.T) {
		sessionsDir := t.TempDir()
		want := filepath.Join(sessionsDir, "2024_sess-1.jsonl")
		other := filepath.Join(sessionsDir, "2024_sess-10.jsonl")
		writePiSessionFileAt(t, want, "sess-1")
		writePiSessionFileAt(t, other, "sess-10")

		got, err := findPiSessionFile(sessionsDir, "sess-1")
		if err != nil {
			t.Fatalf("find sess-1: %v", err)
		}
		if got != want {
			t.Fatalf("got %q, want only the exact sess-1 file %q", got, want)
		}
	})

	t.Run("two_genuine_matches_are_ambiguous", func(t *testing.T) {
		sessionsDir := t.TempDir()
		writePiSessionFileAt(t, filepath.Join(sessionsDir, "2024_sess-1.jsonl"), "sess-1")
		writePiSessionFileAt(t, filepath.Join(sessionsDir, "nested", "2025_sess-1.jsonl"), "sess-1")
		writePiSessionFileAt(t, filepath.Join(sessionsDir, "2024_sess-10.jsonl"), "sess-10")

		got, err := findPiSessionFile(sessionsDir, "sess-1")
		if got != "" || err == nil || !strings.Contains(err.Error(), "ambiguous") {
			t.Fatalf("got %q err %v, want ambiguous error", got, err)
		}
	})

	t.Run("no_exact_match_is_missing", func(t *testing.T) {
		sessionsDir := t.TempDir()
		writePiSessionFileAt(t, filepath.Join(sessionsDir, "2024_sess-10.jsonl"), "sess-10")

		got, err := findPiSessionFile(sessionsDir, "sess-1")
		if got != "" || err == nil || !strings.Contains(err.Error(), "missing") ||
			!strings.Contains(err.Error(), "refusing to start a new conversation") {
			t.Fatalf("got %q err %v, want missing-state error", got, err)
		}
	})

	t.Run("malformed_header_is_an_error", func(t *testing.T) {
		sessionsDir := t.TempDir()
		writePiSessionFileAt(t, filepath.Join(sessionsDir, "2024_sess-1.jsonl"), "sess-1")
		writePiSessionRawAt(t, filepath.Join(sessionsDir, "2024_sess-1-malformed.jsonl"), "not a session header\n")

		got, err := findPiSessionFile(sessionsDir, "sess-1")
		if got != "" || err == nil || !strings.Contains(err.Error(), "malformed") {
			t.Fatalf("got %q err %v, want malformed candidate error", got, err)
		}
	})
}

func TestPreparePiSessionFallbackUsesExactHeaderID(t *testing.T) {
	stateRoot, sessionsDir, metadataDir, workspace := piExactHeaderFixture(t)
	t.Setenv("PI_CODING_AGENT_SESSION_DIR", "")
	t.Setenv("MUXLIO_PI_SESSION_DIR", stateRoot)

	want := filepath.Join(sessionsDir, "--workspace--", "2024_sess-1.jsonl")
	writePiSessionFileAt(t, want, "sess-1")
	writePiSessionFileAt(t, filepath.Join(sessionsDir, "--workspace--", "2024_sess-10.jsonl"), "sess-10")
	// Stored path empty: prepare must fall back to the exact-header file.
	writePiStoredMetadata(t, metadataDir, workspace, "")

	req := piExactHeaderResumeRequest("sess-1")
	req.WorkDir = t.TempDir()
	ctx, err := preparePiSession(req, workspace, "1.0.0", "1")
	if err != nil {
		t.Fatalf("prepare: %v", err)
	}
	if ctx == nil || ctx.priorMeta == nil {
		t.Fatalf("prepare returned no prior metadata: %+v", ctx)
	}
	if ctx.priorMeta.SessionFile != want {
		t.Fatalf("fallback selected %q, want only the exact sess-1 file %q", ctx.priorMeta.SessionFile, want)
	}
}

func piFinalizeExactHeaderContext(sessionsDir, metadataDir, workspace string) *piSessionContext {
	return &piSessionContext{
		sessionsDir:     sessionsDir,
		metadataDir:     metadataDir,
		workspaceDir:    workspace,
		runnerVersion:   "1.0.0",
		executorVersion: "1",
	}
}

func TestFinalizePiSessionFallbackUsesExactHeaderID(t *testing.T) {
	t.Run("create_with_empty_observed_path", func(t *testing.T) {
		_, sessionsDir, metadataDir, workspace := piExactHeaderFixture(t)
		want := filepath.Join(sessionsDir, "--workspace--", "2024_sess-1.jsonl")
		writePiSessionFileAt(t, want, "sess-1")
		writePiSessionFileAt(t, filepath.Join(sessionsDir, "--workspace--", "2024_sess-10.jsonl"), "sess-10")

		ctx := piFinalizeExactHeaderContext(sessionsDir, metadataDir, workspace)
		ctx.allocSessionID = "sess-1"
		req := &adapter.Request{Session: &contract.SessionRequest{Mode: "create", TurnNumber: 1}}

		handle, errStr := finalizePiSession(ctx, req, "sess-1", "", true, "")
		if errStr != "" || handle == nil || handle.ID != "sess-1" {
			t.Fatalf("finalize handle=%+v err=%q", handle, errStr)
		}
		if meta := readPiPersistedMetadata(t, metadataDir, "sess-1"); meta.SessionFile != want {
			t.Fatalf("persisted session file %q, want only the exact sess-1 file %q", meta.SessionFile, want)
		}
	})

	t.Run("resume_with_empty_stored_and_observed_paths", func(t *testing.T) {
		_, sessionsDir, metadataDir, workspace := piExactHeaderFixture(t)
		want := filepath.Join(sessionsDir, "--workspace--", "2024_sess-1.jsonl")
		writePiSessionFileAt(t, want, "sess-1")
		writePiSessionFileAt(t, filepath.Join(sessionsDir, "--workspace--", "2024_sess-10.jsonl"), "sess-10")

		ctx := piFinalizeExactHeaderContext(sessionsDir, metadataDir, workspace)
		ctx.priorMeta = &piSessionMetadata{SessionID: "sess-1", SessionFile: "", CompletedTurns: 2}
		req := piExactHeaderResumeRequest("sess-1")

		handle, errStr := finalizePiSession(ctx, req, "sess-1", "", true, "")
		if errStr != "" || handle == nil || handle.ID != "sess-1" {
			t.Fatalf("finalize handle=%+v err=%q", handle, errStr)
		}
		meta := readPiPersistedMetadata(t, metadataDir, "sess-1")
		if meta.SessionFile != want {
			t.Fatalf("persisted session file %q, want only the exact sess-1 file %q", meta.SessionFile, want)
		}
		if meta.CompletedTurns != 3 {
			t.Fatalf("completed turns %d, want 3", meta.CompletedTurns)
		}
	})
}

func TestPiSessionExplicitPathMismatchDoesNotFallback(t *testing.T) {
	t.Run("prepare_stored_path", func(t *testing.T) {
		stateRoot, sessionsDir, metadataDir, workspace := piExactHeaderFixture(t)
		t.Setenv("PI_CODING_AGENT_SESSION_DIR", "")
		t.Setenv("MUXLIO_PI_SESSION_DIR", stateRoot)

		// An exact sess-1 fallback candidate exists, but the explicit
		// stored path points at the sess-10 header and must not fall back.
		writePiSessionFileAt(t, filepath.Join(sessionsDir, "--workspace--", "2024_sess-1.jsonl"), "sess-1")
		mismatched := filepath.Join(sessionsDir, "--workspace--", "2024_sess-10.jsonl")
		writePiSessionFileAt(t, mismatched, "sess-10")
		writePiStoredMetadata(t, metadataDir, workspace, mismatched)

		req := piExactHeaderResumeRequest("sess-1")
		req.WorkDir = t.TempDir()
		ctx, err := preparePiSession(req, workspace, "1.0.0", "1")
		if ctx != nil || err == nil || !strings.Contains(err.Error(), "identity mismatch") {
			t.Fatalf("ctx=%+v err=%v, want identity mismatch without fallback", ctx, err)
		}
	})

	t.Run("finalize_observed_path", func(t *testing.T) {
		_, sessionsDir, metadataDir, workspace := piExactHeaderFixture(t)
		writePiSessionFileAt(t, filepath.Join(sessionsDir, "--workspace--", "2024_sess-1.jsonl"), "sess-1")
		mismatched := filepath.Join(sessionsDir, "--workspace--", "2024_sess-10.jsonl")
		writePiSessionFileAt(t, mismatched, "sess-10")

		ctx := piFinalizeExactHeaderContext(sessionsDir, metadataDir, workspace)
		ctx.allocSessionID = "sess-1"
		req := &adapter.Request{Session: &contract.SessionRequest{Mode: "create", TurnNumber: 1}}

		handle, errStr := finalizePiSession(ctx, req, "sess-1", mismatched, true, "")
		if handle != nil || !strings.Contains(errStr, "identity mismatch") {
			t.Fatalf("handle=%+v err=%q, want identity mismatch without fallback", handle, errStr)
		}
		if _, err := os.Stat(filepath.Join(metadataDir, "sess-1.json")); !os.IsNotExist(err) {
			t.Fatalf("metadata persisted for mismatched explicit path: %v", err)
		}
	})

	t.Run("finalize_stored_path", func(t *testing.T) {
		_, sessionsDir, metadataDir, workspace := piExactHeaderFixture(t)
		writePiSessionFileAt(t, filepath.Join(sessionsDir, "--workspace--", "2024_sess-1.jsonl"), "sess-1")
		mismatched := filepath.Join(sessionsDir, "--workspace--", "2024_sess-10.jsonl")
		writePiSessionFileAt(t, mismatched, "sess-10")

		ctx := piFinalizeExactHeaderContext(sessionsDir, metadataDir, workspace)
		ctx.priorMeta = &piSessionMetadata{SessionID: "sess-1", SessionFile: mismatched, CompletedTurns: 1}
		req := piExactHeaderResumeRequest("sess-1")

		handle, errStr := finalizePiSession(ctx, req, "sess-1", "", true, "")
		if handle != nil || !strings.Contains(errStr, "identity mismatch") {
			t.Fatalf("handle=%+v err=%q, want identity mismatch without fallback", handle, errStr)
		}
		if _, err := os.Stat(filepath.Join(metadataDir, "sess-1.json")); !os.IsNotExist(err) {
			t.Fatalf("metadata persisted for mismatched explicit path: %v", err)
		}
	})
}
