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
	args, err := invocationArgs(nil)
	if err != nil {
		t.Fatal(err)
	}
	want := []string{"--mode", "rpc", "--no-session", "--offline", "--no-approve"}
	if !reflect.DeepEqual(args, want) {
		t.Fatalf("args = %v, want %v", args, want)
	}
	raw, _ := json.Marshal(map[string]string{"provider": "anthropic", "model": "claude-sonnet"})
	args, err = invocationArgs(raw)
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(args, append(want, "--provider", "anthropic", "--model", "claude-sonnet")) {
		t.Fatalf("provider/model: %v", args)
	}
}

func TestInvocationRejectsRunnerOverrideAndIsolation(t *testing.T) {
	cases := []json.RawMessage{
		json.RawMessage(`{"program":"other","args":["-h"]}`),
		json.RawMessage(`{"isolation":{"mode":"sandbox"}}`),
		json.RawMessage(`{"execution":{"isolation":"container"}}`),
		json.RawMessage(`{"provider":"anthropic"}`),
		json.RawMessage(`{"model":"-nope"}`),
	}
	for _, params := range cases {
		if _, err := invocationArgs(params); err == nil {
			t.Fatalf("accepted %+v", params)
		}
	}
}

func TestRunnerChecksRequirePinnedPiVersion(t *testing.T) {
	dir := t.TempDir()
	cli := filepath.Join(dir, "pi")
	if err := os.WriteFile(cli, []byte("#!/bin/sh\necho 1.0.0\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	checks := runnerChecks(cli)
	if len(checks) != 3 || !checks[0].Passed || !checks[1].Passed || checks[1].Version != supportedVersion || !checks[2].Passed {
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