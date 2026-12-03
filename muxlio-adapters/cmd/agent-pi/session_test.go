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
	argsLog := filepath.Join(fakeDir, "args.log")

	sessionLifecycleBody := `
printf '%s\n' "$@" >> ` + fmt.Sprintf("%q", argsLog) + `
SESSION_DIR=""
SESSION_ID=""
for i in "$@"; do
  case "$PREV" in
    --session-dir) SESSION_DIR="$i" ;;
    --session-id) SESSION_ID="$i" ;;
  esac
  PREV="$i"
done
if [ -z "$SESSION_DIR" ] || [ -z "$SESSION_ID" ]; then
  echo "missing session flags" >&2
  exit 2
fi
if echo "$@" | grep -q -- --no-session; then
  echo "unexpected --no-session" >&2
  exit 2
fi
mkdir -p "$SESSION_DIR/--$SESSION_ID--"
SESSION_FILE="$SESSION_DIR/--$SESSION_ID--/2024_01_01_$SESSION_ID.jsonl"
if [ ! -f "$SESSION_FILE" ]; then
  echo '{"type":"session","version":3,"id":"'"$SESSION_ID"'","timestamp":"2024-12-03T14:00:00.000Z","cwd":"'"$PWD"'"}' > "$SESSION_FILE"
fi
read -r STATE_LINE
printf '{"type":"response","id":"muxlio-state","command":"get_state","success":true,"data":{"model":{"provider":"fixture","id":"fixture-model"},"sessionId":"%s","sessionFile":"%s"}}\n' "$SESSION_ID" "$SESSION_FILE"
read -r BASELINE_LINE
TURNS="$(($(wc -l < "$SESSION_FILE") - 1))"
case "$TURNS" in
  0) TEXT="created turn 1"; BASE_INPUT=0; BASE_OUTPUT=0; BASE_READ=0; BASE_WRITE=0 ;;
  1) TEXT="resumed turn"; BASE_INPUT=100; BASE_OUTPUT=20; BASE_READ=10; BASE_WRITE=5 ;;
  *) TEXT="resumed turn"; BASE_INPUT=120; BASE_OUTPUT=30; BASE_READ=13; BASE_WRITE=7 ;;
esac
BASE_TOTAL="$((BASE_INPUT + BASE_OUTPUT + BASE_READ + BASE_WRITE))"
printf '{"type":"response","id":"muxlio-baseline-stats","command":"get_session_stats","success":true,"data":{"sessionId":"%s","sessionFile":"%s","tokens":{"input":%s,"output":%s,"cacheRead":%s,"cacheWrite":%s,"total":%s}}}\n' "$SESSION_ID" "$SESSION_FILE" "$BASE_INPUT" "$BASE_OUTPUT" "$BASE_READ" "$BASE_WRITE" "$BASE_TOTAL"
read -r PROMPT_LINE
echo '{"type":"message","id":"m1","parentId":null,"message":{"role":"user","content":"seed"}}' >> "$SESSION_FILE"
printf '{"type":"response","id":"muxlio-prompt","command":"prompt","success":true,"data":{"disposition":"started"}}\n'
printf '{"type":"agent_start"}\n'
printf '{"type":"agent_end","messages":[{"role":"assistant","stopReason":"stop","content":[{"type":"text","text":"%s"}]}],"willRetry":false}\n' "$TEXT"
printf '{"type":"agent_settled"}\n'
read -r FINAL_LINE
printf '{"type":"response","id":"muxlio-final-state","command":"get_state","success":true,"data":{"sessionId":"%s","sessionFile":"%s"}}\n' "$SESSION_ID" "$SESSION_FILE"
read -r FINAL_STATS_LINE
if [ "$TURNS" = 0 ]; then
  FINAL_INPUT=100; FINAL_OUTPUT=20; FINAL_READ=10; FINAL_WRITE=5
else
  FINAL_INPUT="$((BASE_INPUT + 20))"; FINAL_OUTPUT="$((BASE_OUTPUT + 10))"
  FINAL_READ="$((BASE_READ + 3))"; FINAL_WRITE="$((BASE_WRITE + 2))"
fi
FINAL_TOTAL="$((FINAL_INPUT + FINAL_OUTPUT + FINAL_READ + FINAL_WRITE))"
printf '{"type":"response","id":"muxlio-final-stats","command":"get_session_stats","success":true,"data":{"sessionId":"%s","sessionFile":"%s","tokens":{"input":%s,"output":%s,"cacheRead":%s,"cacheWrite":%s,"total":%s}}}\n' "$SESSION_ID" "$SESSION_FILE" "$FINAL_INPUT" "$FINAL_OUTPUT" "$FINAL_READ" "$FINAL_WRITE" "$FINAL_TOTAL"
`
	writeFakeSessionPi(t, fakeDir, "1.0.0", sessionLifecycleBody)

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
