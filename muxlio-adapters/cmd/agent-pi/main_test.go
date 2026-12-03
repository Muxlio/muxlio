package main

import (
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/muxlio/muxlio-adapters/adapter"
	"github.com/muxlio/muxlio-adapters/contract"
)

// Task text that would be dangerous if interpolated through a shell.
const shellPrompt = "`$(touch pwned)`"

func buildAgentPi(t *testing.T) string {
	t.Helper()
	bin := filepath.Join(t.TempDir(), "agent-pi")
	wd, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command("go", "build", "-o", bin, ".")
	cmd.Dir = wd
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("go build agent-pi: %v\n%s", err, out)
	}
	return bin
}

func piFakeCLI(t *testing.T, mode string) (cli, fixture string) {
	t.Helper()
	fixture, err := filepath.Abs("testdata/pi-1.0.0-recovery.jsonl")
	if err != nil {
		t.Fatal(err)
	}
	testBin, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	cli = filepath.Join(dir, "pi")
	script := fmt.Sprintf(`#!/bin/sh
if [ "$1" = --version ]; then echo 1.0.0; exit 0; fi
exec %q -test.run=^TestPiFixtureProcess$ -- %q %q
`, testBin, mode, fixture)
	if err := os.WriteFile(cli, []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	return cli, fixture
}

func runPiAdapter(t *testing.T, mutate func(*adapter.Request), cliDir string) adapter.Response {
	t.Helper()
	bin := buildAgentPi(t)
	workDir := filepath.Join(t.TempDir(), "authorized-workspace")
	if err := os.MkdirAll(workDir, 0o700); err != nil {
		t.Fatal(err)
	}
	artifact := filepath.Join(workDir, "artifact.txt")
	req := &adapter.Request{
		Authorization:        fixtureAuthorization(),
		ContractVersion:      contract.Version,
		Workspace:            workDir,
		WorkDir:              workDir,
		Executor:             "agent/pi",
		HostExecutionAllowed: true,
		Task:                 "fixture task with " + shellPrompt,
		NodeID:               "n1",
		Inputs:               map[string]any{"feature": "fixture input"},
		Outputs: map[string]adapter.OutputDecl{
			"artifact": {Path: "artifact.txt", Mime: "text/plain"},
		},
	}
	if mutate != nil {
		mutate(req)
	}
	t.Setenv("PI_FIXTURE_ARTIFACT", artifact)
	stdin, err := json.Marshal(req)
	if err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command(bin)
	cmd.Env = []string{
		"PATH=" + cliDir + ":/usr/bin:/bin", "HOME=" + workDir,
		"PI_FIXTURE_ARTIFACT=" + artifact,
	}
	cmd.Stdin = strings.NewReader(string(stdin))
	out, err := cmd.Output()
	if err != nil {
		t.Fatalf("adapter failed: %v\n%s", err, out)
	}
	var resp adapter.Response
	if err := json.Unmarshal(out, &resp); err != nil {
		t.Fatalf("invalid response: %v\n%s", err, out)
	}
	return resp
}

func TestAgentPiAdapterFixtureRun(t *testing.T) {
	cli, _ := piFakeCLI(t, "adapter")
	resp := runPiAdapter(t, nil, filepath.Dir(cli))
	if resp.Error != "" {
		t.Fatalf("unexpected error: %q", resp.Error)
	}
	summary := checkPiTotal(t, resp.Accounting, "135")
	if input := summary.TokenDimensions.Input.KnownSubtotal; input == nil || *input != "115" {
		t.Fatalf("inclusive input = %v", input)
	}
	text, ok := resp.Outputs["_text"].(map[string]any)
	if !ok || !strings.Contains(text["data"].(string), "Recovered") {
		t.Fatalf("_text = %+v", resp.Outputs["_text"])
	}
	artifact, ok := resp.Outputs["artifact"].(map[string]any)
	if !ok || artifact["data"] != "declared artifact" {
		t.Fatalf("artifact = %+v", resp.Outputs["artifact"])
	}
	if _, err := os.Stat(filepath.Join(filepath.Dir(cli), "pwned")); err == nil {
		t.Fatal("prompt was executed through a shell")
	}
}

func TestAgentPiAdapterMissingArtifact(t *testing.T) {
	cli, _ := piFakeCLI(t, "adapter")
	resp := runPiAdapter(t, func(r *adapter.Request) {
		r.Outputs = map[string]adapter.OutputDecl{"missing": {Path: "absent.txt", Mime: "text/plain"}}
	}, filepath.Dir(cli))
	if resp.Error == "" || !strings.Contains(resp.Error, "missing") {
		t.Fatalf("missing artifact not reported: %+v", resp)
	}
}

func TestAgentPiAdapterRejectsMissingPolicy(t *testing.T) {
	cli, _ := piFakeCLI(t, "adapter")
	resp := runPiAdapter(t, func(r *adapter.Request) {
		r.Authorization = nil
	}, filepath.Dir(cli))
	if !strings.Contains(resp.Error, "operator policy is required") {
		t.Fatalf("missing policy accepted: %+v", resp)
	}
}

func TestAgentPiAdapterRejectsHostExecutionDenied(t *testing.T) {
	cli, _ := piFakeCLI(t, "adapter")
	resp := runPiAdapter(t, func(r *adapter.Request) {
		r.HostExecutionAllowed = false
	}, filepath.Dir(cli))
	if !strings.Contains(resp.Error, "host execution denied") {
		t.Fatalf("host denial ignored: %+v", resp)
	}
}

func TestAgentPiAdapterRejectsMissingRunner(t *testing.T) {
	resp := runPiAdapter(t, nil, t.TempDir())
	if !strings.Contains(resp.Error, "missing from the worker PATH") {
		t.Fatalf("missing runner not reported: %+v", resp)
	}
}

func TestAgentPiAdapterRejectsIncompatibleRunnerVersion(t *testing.T) {
	dir := t.TempDir()
	cli := filepath.Join(dir, "pi")
	if err := os.WriteFile(cli, []byte("#!/bin/sh\necho 0.0.1\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	resp := runPiAdapter(t, nil, dir)
	if !strings.Contains(resp.Error, supportedVersion) {
		t.Fatalf("incompatible runner accepted: %+v", resp)
	}
}

func TestAgentPiManifestCapabilities(t *testing.T) {
	m, err := contract.ParseManifest(manifest)
	if err != nil {
		t.Fatal(err)
	}
	if !m.RequiresHostExecution {
		t.Fatal("Pi requires host execution")
	}
	if !m.Supports(contract.CapabilitySession) || m.CapabilityVersions[contract.CapabilitySession] != contract.SessionVersion {
		t.Fatalf("session capability: %+v", m)
	}
	if !m.Supports(contract.CapabilityUsage) {
		t.Fatal("accounting usage capability missing")
	}
	for _, capability := range []string{
		contract.CapabilityRemoteTask, contract.CapabilityTypedResult,
		contract.CapabilityCancel,
	} {
		if m.Supports(capability) {
			t.Fatalf("unsupported capability advertised: %s", capability)
		}
	}
}

func TestAgentPiProbeReportsRPCBackend(t *testing.T) {
	cli, _ := piFakeCLI(t, "recovery")
	bin := buildAgentPi(t)
	cmd := exec.Command(bin, adapter.ProbeFlag)
	cmd.Env = []string{"PATH=" + filepath.Dir(cli), "HOME=" + t.TempDir()}
	raw, err := cmd.Output()
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(raw), contract.ProbeBackend) || !strings.Contains(string(raw), `"ready":true`) {
		t.Fatalf("probe report: %s", raw)
	}
}
