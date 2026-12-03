package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/muxlio/muxlio-adapters/contract"
)

func TestInvocationArgsPinRPCMode(t *testing.T) {
	auth := fixtureAuthorization()
	args, err := invocationArgs(auth, nil, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	want := []string{"--mode", "rpc", "--offline", "--approve", "--no-session"}
	if !reflect.DeepEqual(args, want) {
		t.Fatalf("args = %v, want %v", args, want)
	}
	raw, _ := json.Marshal(map[string]string{"provider": "anthropic", "model": "claude-sonnet"})
	auth.AllowedModels = []string{"anthropic/claude-sonnet"}
	args, err = invocationArgs(auth, raw, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(args, append(want, "--provider", "anthropic", "--model", "claude-sonnet")) {
		t.Fatalf("provider/model: %v", args)
	}
}

func TestInvocationRejectsUnauthorizedModelSelection(t *testing.T) {
	auth := fixtureAuthorization()
	raw, _ := json.Marshal(map[string]string{"model": "claude-sonnet"})
	if _, err := invocationArgs(auth, raw, nil, nil); err == nil || !strings.Contains(err.Error(), "not authorized") {
		t.Fatalf("unauthorized model accepted: %v", err)
	}
	auth.AllowedModels = []string{"openai/gpt-4"}
	if _, err := invocationArgs(auth, raw, nil, nil); err == nil || !strings.Contains(err.Error(), "denied") {
		t.Fatalf("denied model accepted: %v", err)
	}
}

func TestInvocationRejectsRunnerOverrideAndIsolation(t *testing.T) {
	auth := fixtureAuthorization()
	cases := []json.RawMessage{
		json.RawMessage(`{"program":"other","args":["-h"]}`),
		json.RawMessage(`{"isolation":{"mode":"sandbox"}}`),
		json.RawMessage(`{"execution":{"isolation":"container"}}`),
		json.RawMessage(`{"provider":"anthropic"}`),
		json.RawMessage(`{"model":"-nope"}`),
		json.RawMessage(`{"model":"https://evil.example/m"}`),
		json.RawMessage(`{"model":"$(touch pwned)"}`),
		json.RawMessage(`{"model":"../secret"}`),
		json.RawMessage(`{"configDir":"/tmp"}`),
	}
	for _, params := range cases {
		if _, err := invocationArgs(auth, params, nil, nil); err == nil {
			t.Fatalf("accepted %+v", params)
		}
	}
}

func TestInvocationProjectTrustFollowsPolicy(t *testing.T) {
	restricted := &contract.AuthorizationPolicy{
		Mode: "trusted", AllowedTools: []string{"*"}, AllowedCommands: []string{"*"},
		WorkspaceWrite: false, Network: "allowed", Isolation: "native",
	}
	args, err := invocationArgs(restricted, nil, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(args, []string{"--mode", "rpc", "--offline", "--no-approve", "--no-session"}) {
		t.Fatalf("project trust: %v", args)
	}
}

func TestRunnerChecksRequirePinnedPiVersion(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("HOME", dir)
	t.Setenv("PI_CODING_AGENT_DIR", "")
	t.Setenv("PI_CODING_AGENT_SESSION_DIR", "")
	t.Setenv("MUXLIO_PI_SESSION_DIR", "")
	cli := filepath.Join(dir, "pi")
	if err := os.WriteFile(cli, []byte("#!/bin/sh\necho 1.0.0\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	checks := runnerChecks(cli)
	if len(checks) != 5 || !checks[0].Passed || !checks[1].Passed || checks[1].Version != supportedVersion || !checks[2].Passed {
		t.Fatalf("%+v", checks)
	}
	if err := os.WriteFile(cli, []byte("#!/bin/sh\necho 0.9.0\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	checks = runnerChecks(cli)
	for _, c := range checks {
		if c.Name == contract.ProbeVersion && c.Passed {
			t.Fatalf("wrong version accepted: %+v", checks)
		}
	}
	if strings.Contains(checks[1].Message, "0.9.0") {
		t.Fatal("version echoed into diagnostics")
	}
}
