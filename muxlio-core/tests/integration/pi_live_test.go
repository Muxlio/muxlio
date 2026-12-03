//go:build unix

package integration_test

import (
	"context"
	"crypto/sha256"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/muxlio/muxlio-adapters/contract"
	"github.com/muxlio/muxlio-core/internal/workers"
)

func TestPiRealConformance(t *testing.T) {
	if os.Getenv("MUXLIO_PI_REAL") != "1" {
		t.Skip("set MUXLIO_PI_REAL=1 to probe the operator-installed Pi runner")
	}
	if _, err := exec.LookPath("pi"); err != nil {
		t.Skip("Pi runner is missing from PATH")
	}
	root, err := filepath.Abs("../../../muxlio-adapters")
	if err != nil {
		t.Fatal(err)
	}
	adapterDir := t.TempDir()
	buildPiIntegrationAdapter(t, root, adapterDir, "agent-pi")
	executor := workers.NewScriptExecutor(adapterDir, t.TempDir())
	executor.Workspace = t.TempDir()
	env := map[string]string{"PI_CODING_AGENT_SESSION_DIR": t.TempDir()}
	envNames := append([]string{"PI_CODING_AGENT_DIR"}, strings.Fields(os.Getenv("MUXLIO_PI_REAL_ENV"))...)
	for _, name := range envNames {
		if name == "PI_CODING_AGENT_SESSION_DIR" || name == "MUXLIO_PI_SESSION_DIR" {
			t.Fatal("live smoke requires disposable session state")
		}
		if value, ok := os.LookupEnv(name); ok {
			env[name] = value
		}
	}
	allow := true
	executor.Executors = map[string]workers.ExecutorConfig{
		"agent/pi": {Allow: &allow, Env: env, Authorization: &contract.AuthorizationPolicy{
			Mode: "trusted", AllowedTools: []string{"*"}, AllowedCommands: []string{"*"},
			WorkspaceWrite: true, Network: "allowed", Isolation: "native",
		}},
	}
	if !t.Run("probe", func(t *testing.T) {
		result := executor.Probe(t.Context(), "agent/pi")
		t.Logf("capability=probe runnerVersion=%s checks=%+v", result.RunnerVersions()["runner"], result.Checks)
		if !result.Ready {
			t.Fatal("Pi worker probe failed")
		}
	}) {
		return
	}
	t.Run("generation", func(t *testing.T) {
		if os.Getenv("MUXLIO_PI_REAL_GENERATE") != "1" {
			t.Skip("set MUXLIO_PI_REAL_GENERATE=1 to execute an operator-authorized generation")
		}
		ctx, cancel := context.WithTimeout(t.Context(), 2*time.Minute)
		defer cancel()
		result, err := executor.Execute(workers.ExecuteRequest{
			Context: ctx, Executor: "agent/pi", Task: "Write exactly conformance-ok to the declared result file, then reply with exactly conformance-ok.",
			Outputs: map[string]workers.OutputDecl{"result": {Path: "result.txt", Mime: "text/plain"}},
		})
		if result.Accounting != nil {
			for _, model := range result.Accounting.Models {
				if model.Role == "selected" {
					t.Logf("selectedModelFingerprint=%x", sha256.Sum256([]byte(model.ID)))
					break
				}
			}
		}
		if err != nil || result.Error != "" {
			t.Fatalf("Pi invocation failed: workerError=%t adapterError=%t timeout=%t", err != nil, result.Error != "", ctx.Err() != nil)
		}
		artifact, _ := result.Outputs["result"].(map[string]any)
		reply, _ := result.Outputs["_text"].(map[string]any)
		artifactText, _ := artifact["data"].(string)
		replyText, _ := reply["data"].(string)
		if strings.TrimSpace(artifactText) != "conformance-ok" || strings.TrimSpace(replyText) != "conformance-ok" {
			t.Fatal("Pi did not produce the requested artifact bytes and terminal response")
		}
		t.Log("capabilities passed: worker invocation, terminal text, declared artifact collection")
	})
}
