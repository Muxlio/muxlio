package integration_test

import (
	"context"
	"encoding/json"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"testing"
	"time"

	"github.com/muxlio/muxlio-core/internal/api"
	"github.com/muxlio/muxlio-core/internal/plan"
	"github.com/muxlio/muxlio-core/internal/storage/sqlite"
	"github.com/muxlio/muxlio-core/internal/workers"
)

type commandLogCapture map[string]string

func (c commandLogCapture) Append(stream string, data []byte) error {
	c[stream] += string(data)
	return nil
}

func (c commandLogCapture) Close() error { return nil }

func TestCommandChildEnvironmentWithLiveLogs(t *testing.T) {
	adapterDir := t.TempDir()
	build := exec.Command("go", "build", "-o", filepath.Join(adapterDir, "command"), "./cmd/command")
	build.Dir = "../../../muxlio-adapters"
	if out, err := build.CombinedOutput(); err != nil {
		t.Fatalf("build command adapter: %v\n%s", err, out)
	}
	executor := workers.NewScriptExecutor(adapterDir, t.TempDir())
	executor.Workspace = t.TempDir()
	allow := true
	executor.Executors = map[string]workers.ExecutorConfig{
		"command": {Allow: &allow, Env: map[string]string{"EXAMPLE_EXECUTOR_SETTING": "configured-value"}},
	}
	logs := commandLogCapture{}
	result, err := executor.Execute(workers.ExecuteRequest{
		Executor: "command", LogSink: logs,
		Params: json.RawMessage(`{"program":"/bin/sh","args":["-c","test \"${MUXLIO_LOG_FD+x}\" != x || exit 7; test \"$EXAMPLE_EXECUTOR_SETTING\" = configured-value || exit 8; printf 'child stdout'; printf 'child stderr' >&2"]}`),
	})
	if err != nil || result.Error != "" || result.Outputs["passed"] != true {
		t.Fatalf("command with live logs: result=%+v error=%v", result, err)
	}
	if logs["stdout"] != "child stdout" || logs["stderr"] != "child stderr" {
		t.Fatalf("live output lost: %#v", logs)
	}
	if result.Outputs["stdout"] != "child stdout" || result.Outputs["stderr"] != "child stderr" {
		t.Fatalf("captured output lost: %#v", result.Outputs)
	}
}

// Compile the SDK condition and exercise it with real subprocess results,
// including capture of passed=false into the fix branch and the final gate.
func TestCommandPassedRepeatUntilEndToEnd(t *testing.T) {
	t.Setenv("EXAMPLE_EXECUTOR_SETTING", "ambient-value")
	t.Setenv("EXAMPLE_UNCONFIGURED_SETTING", "must-not-leak")
	if _, err := exec.LookPath("node"); err != nil {
		t.Skip("node unavailable")
	}
	root, err := filepath.Abs("../../..")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(root, "node_modules/tsx")); err != nil {
		t.Skip("tsx unavailable; install workspace dependencies")
	}
	compile := exec.Command("node", "--import", "tsx", "--input-type=module", "-e", `
import { workflow, task } from './muxlio-sdk/src/workflow.ts';
import { z } from 'zod';
const command = (args, extra = {}) => task({
  executor: 'command',
  workspaceMode: 'shared-write',
  params: { program: process.execPath, args, cwd: '.', onNonZero: 'return', ...extra },
});
const verify = command(['-e', "if(process.env.EXAMPLE_EXECUTOR_SETTING!=='configured-value'||process.env.EXAMPLE_UNCONFIGURED_SETTING!==undefined)process.exit(2);console.log('verification');process.exit(require('fs').existsSync('ready') ? 0 : 1)"]);
const fix = command(['-e', "if(process.argv[2]!=='false')process.exit(2);if(process.argv[1]==='true')require('fs').writeFileSync('ready','')", '', ''],
  { onNonZero: 'fail', argTemplates: [null, null, '{{repair}}', '{{passed}}'] });
const finish = command(['-e', "require('fs').writeFileSync('finished','')"]);
const compiled = workflow('command-passed', {
  input: z.object({ repair: z.boolean() }),
  build: ({ input, step, repeatUntil }) => {
    const verified = repeatUntil('verification', {
      attempt: () => step('verify', verify, {}),
      until: result => result.passed,
      otherwise: result => step('fix', fix, {
        repair: input.repair, passed: result.passed,
        failures: { exitCode: result.exitCode, stdout: result.stdout, stderr: result.stderr },
      }),
      maxAttempts: 2,
      onExhausted: 'pause',
    });
    step('finish', finish, {}, { requiresPassed: verified });
    return { passed: verified.value.passed, attempts: verified.attempts, stdout: verified.value.stdout };
  },
});
console.log(JSON.stringify(compiled.plan));`)
	compile.Dir = root
	compile.Env = append(os.Environ(), "TSX_DISABLE_CACHE=1")
	raw, err := compile.CombinedOutput()
	if err != nil {
		t.Fatalf("compile workflow: %v\n%s", err, raw)
	}
	var p plan.Plan
	if err := json.Unmarshal(raw, &p); err != nil {
		t.Fatalf("decode plan: %v\n%s", err, raw)
	}
	adapterDir := t.TempDir()
	build := exec.Command("go", "build", "-o", filepath.Join(adapterDir, "command"), "./cmd/command")
	build.Dir = filepath.Join(root, "muxlio-adapters")
	if out, err := build.CombinedOutput(); err != nil {
		t.Fatalf("build command adapter: %v\n%s", err, out)
	}
	for _, tc := range []struct {
		name     string
		ready    bool
		repair   bool
		state    string
		verifies int
		fixes    int
	}{
		{"immediate success", true, false, plan.RunSucceeded, 1, 0},
		{"fix then success", false, true, plan.RunSucceeded, 2, 1},
		{"exhaustion pauses before finish", false, false, plan.RunPaused, 2, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			workspace := t.TempDir()
			if tc.ready {
				if err := os.WriteFile(filepath.Join(workspace, "ready"), nil, 0o600); err != nil {
					t.Fatal(err)
				}
			}
			executor := workers.NewScriptExecutor(adapterDir, filepath.Join(t.TempDir(), "work"))
			executor.Workspace = workspace
			allow := true
			executor.Executors = map[string]workers.ExecutorConfig{
				"command": {Allow: &allow, Env: map[string]string{"EXAMPLE_EXECUTOR_SETTING": "configured-value"}},
			}
			store, err := sqlite.Open(filepath.Join(t.TempDir(), "state.db"))
			if err != nil {
				t.Fatal(err)
			}
			defer store.Close()
			coordinator := api.NewCoordinator(store)
			coordinator.SetWorkspaces(workers.WorkspaceRegistry{
				"default": {WorkerID: "command-worker", Path: workspace},
			})
			p.WorkspaceID = "default"
			if _, err := p.ComputeDigest(); err != nil {
				t.Fatal(err)
			}
			server := httptest.NewServer(api.NewWorkerProtocolHandler(coordinator))
			defer server.Close()
			ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
			defer cancel()
			stopped := make(chan error, 1)
			go func() {
				stopped <- workers.RunRemoteWorker(ctx, workers.RemoteWorkerConfig{
					CoordinatorURL: server.URL, WorkerID: "command-worker", Capacity: 1,
					Capabilities: []workers.RemoteCapability{{Name: "command"}},
					Workspace:    workspace, PollInterval: time.Millisecond,
				}, executor)
			}()
			defer func() {
				cancel()
				if err := <-stopped; err != nil {
					t.Errorf("worker stopped: %v", err)
				}
			}()
			// Workspace authorization requires the owning worker to be available.
			for {
				registered, err := store.ListWorkers(time.Now().Add(-time.Minute))
				if err != nil {
					t.Fatal(err)
				}
				if len(registered) > 0 {
					break
				}
				select {
				case <-ctx.Done():
					t.Fatal("owning worker did not register")
				case <-time.After(time.Millisecond):
				}
			}
			engine := plan.NewEngineWithStore(&p, coordinator, store)
			engine.Context = ctx
			input, _ := json.Marshal(map[string]bool{"repair": tc.repair})
			id, err := engine.CreateRun(input)
			if err != nil {
				t.Fatal(err)
			}
			if err := engine.Run(id); err != nil {
				t.Fatal(err)
			}
			run, err := engine.Store().GetRun(id)
			if err != nil || run.State != tc.state {
				t.Fatalf("run = %#v, error = %v; want %s", run, err, tc.state)
			}
			acts, err := engine.Store().ListActivations(id)
			if err != nil {
				t.Fatal(err)
			}
			counts := map[string]int{}
			for _, a := range acts {
				counts[a.NodeID]++
				if a.NodeID == "verify" {
					if _, wrapped := a.Outputs["_result"]; wrapped {
						t.Fatalf("unexpected wrapper output: %#v", a.Outputs)
					}
					if a.Outputs["passed"] != (a.Outputs["exitCode"] == json.Number("0")) || a.Outputs["signal"] != nil {
						t.Fatalf("flat command details: %#v", a.Outputs)
					}
				}
			}
			if counts["verify"] != tc.verifies || counts["fix"] != tc.fixes {
				t.Fatalf("activation counts: %v", counts)
			}
			_, finishErr := os.Stat(filepath.Join(workspace, "finished"))
			if tc.state == plan.RunSucceeded {
				output, ok := run.Output.(map[string]any)
				if finishErr != nil || !ok || output["passed"] != true || output["attempts"] != json.Number(strconv.Itoa(tc.verifies)) || output["stdout"] != "verification\n" {
					t.Fatalf("successful output = %#v, finish error = %v", run.Output, finishErr)
				}
			} else if !os.IsNotExist(finishErr) || counts["finish"] != 0 {
				t.Fatalf("finish ran before verification passed: %v, %v", counts, finishErr)
			}
		})
	}
}
