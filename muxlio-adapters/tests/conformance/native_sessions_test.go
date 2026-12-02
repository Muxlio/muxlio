package conformance_test

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/muxlio/muxlio-adapters/contract"
)

func TestNativeCLISessionContinuity(t *testing.T) {
	for _, f := range []struct {
		name, runnerEnv, flag, version, stream string
	}{
		{
			"cursor", "CURSOR_AGENT", "--resume=", "2026.11.19-f005e9d",
			"\n" + `{"type":"system","subtype":"init","session_id":"ID"}` + "\n" + `{"type":"result","subtype":"success","result":"done"}`,
		},
		{
			"antigravity", "ANTIGRAVITY_CLI", "--conversation=", "1.5.8",
			"\n" + `{"event":"init","conversation_id":"ID"}` + "\n" + `{"event":"result","result":{"conversation_id":"ID","status":"SUCCESS","response":"done"}}`,
		},
		{
			"kiro", "KIRO_CLI", "--resume-id=", "3.5.0",
			"\n" + `{"type":"sessionUpdate","data":{"sessionId":"ID","update":{"sessionUpdate":"agent_message_chunk","content":{"type":"text","text":"done"}}}}` + "\n" +
				`{"type":"runFinished","data":{"sessionId":"ID","status":"success","stopReason":"end_turn","finalText":"done"}}`,
		},
	} {
		t.Run(f.name, func(t *testing.T) {
			root := t.TempDir()
			buildCtx, stopBuild := context.WithTimeout(context.Background(), time.Minute)
			defer stopBuild()
			binary := filepath.Join(root, "adapter")
			build := exec.CommandContext(buildCtx, "go", "build", "-o", binary, "./cmd/agent-"+f.name)
			build.Dir = "../.."
			if out, err := build.CombinedOutput(); err != nil {
				t.Fatalf("build: %v\n%s", err, out)
			}
			runner := filepath.Join(root, "runner")
			req := contract.Request{Executor: "agent/" + f.name, Workspace: root, WorkDir: root, Task: "next turn",
				Authorization: trustedFixturePolicy(), Session: &contract.SessionRequest{Mode: "create", Generation: 1, TurnNumber: 1}}
			invoke := func(id string, resume bool) contract.Result {
				t.Helper()
				runnerCheck := "[ -z \"$resume\" ]"
				if resume {
					runnerCheck = "[ \"$resume\" = " + shellQuote(f.flag+"fixture-session") + " ]"
				}
				stream := strings.ReplaceAll(strings.TrimSpace(f.stream), "\"ID\"", strconv.Quote(id))
				script := "#!/bin/sh\n[ \"$1\" != \"--version\" ] || { printf '%s\\n' " + shellQuote(f.version) + "; exit 0; }\n" +
					"resume=\nfor arg in \"$@\"; do case \"$arg\" in " + f.flag + "*) resume=$arg;; esac; done\n" +
					runnerCheck + " || exit 4\nprintf '%s\\n' " + shellQuote(stream) + "\n"
				if err := os.WriteFile(runner, []byte(script), 0o700); err != nil {
					t.Fatal(err)
				}
				raw, err := json.Marshal(req)
				if err != nil {
					t.Fatal(err)
				}
				ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
				defer cancel()
				cmd := exec.CommandContext(ctx, binary)
				cmd.Env = append(os.Environ(), f.runnerEnv+"="+runner)
				cmd.Stdin = bytes.NewReader(raw)
				raw, err = cmd.Output()
				if err != nil {
					t.Fatal(err)
				}
				result, err := contract.ParseResult(raw)
				if err != nil {
					t.Fatal(err)
				}
				return result
			}
			first := invoke("fixture-session", false)
			if first.Error != "" || !first.TurnCompleted || first.Session == nil || first.Session.ID != "fixture-session" {
				t.Fatalf("create did not return a confirmed native session: %+v", first)
			}
			first.Session.OwnerWorker, first.Session.OwnerEnvironment = "worker", "environment"
			req.Session = &contract.SessionRequest{Mode: "resume", Handle: first.Session, Generation: 1, TurnNumber: 2}
			next := invoke("fixture-session", true)
			if next.Error != "" || !next.TurnCompleted || next.Session == nil || !next.Session.Equal(*first.Session) {
				t.Fatalf("resume did not preserve the exact handle: %+v", next)
			}
			for _, badID := range []string{"different-session", ""} {
				failed := invoke(badID, true)
				if failed.Error == "" || failed.TurnCompleted || failed.Session != nil {
					t.Fatalf("unverified identity was accepted: %+v", failed)
				}
			}
			req.Session.Handle.RunnerVersion = "another-build"
			failed := invoke("fixture-session", true)
			if !strings.Contains(failed.Error, "runner identity changed") || failed.Session != nil {
				t.Fatalf("incompatible runner was accepted: %+v", failed)
			}
		})
	}
}
