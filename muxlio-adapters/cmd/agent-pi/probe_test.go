package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/muxlio/muxlio-adapters/contract"
)

func TestPiReadinessEvidence(t *testing.T) {
	home := t.TempDir()
	config := t.TempDir()
	binary := filepath.Join(t.TempDir(), "pi")
	state := filepath.Join(home, "pi-state")
	t.Setenv("HOME", home)
	t.Setenv("PI_CODING_AGENT_DIR", config)
	t.Setenv("PI_CODING_AGENT_SESSION_DIR", "")
	t.Setenv("MUXLIO_PI_SESSION_DIR", state)

	report := func() contract.ProbeResult {
		t.Helper()
		result := contract.ProbeResult{Ready: true}
		for _, check := range runnerChecks(binary) {
			result.Add(check)
		}
		return result
	}
	write := func(path, contents string) {
		t.Helper()
		if err := os.WriteFile(path, []byte(contents), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	if got := report(); got.Ready || got.Checks[0].Name != contract.ProbeBinary {
		t.Fatalf("missing runner: %+v", got)
	}
	write(binary, "#!/bin/sh\n[ \"$#:$1\" = 1:--version ] || { touch \"$HOME/unexpected-start\"; exit 99; }\necho 1.7.0\n")
	if got := report(); !got.Ready || !strings.Contains(got.Checks[2].Message, "no global") {
		t.Fatalf("unset configuration: %+v", got)
	}
	write(filepath.Join(config, "settings.json"), `{"packages":["untrusted-hook"],"defaultProvider":"private-fixture"}`)
	if got := report(); !got.Ready || !strings.Contains(got.Checks[2].Message, "syntax verified") ||
		strings.Contains(got.Checks[2].Message, "private-fixture") || !strings.Contains(got.Checks[4].Message, "unverified") {
		t.Fatalf("local configuration evidence: %+v", got)
	}
	for _, path := range []string{state, filepath.Join(home, "unexpected-start")} {
		if _, err := os.Stat(path); !os.IsNotExist(err) {
			t.Fatalf("probe wrote to %s: %v", path, err)
		}
	}
	models := filepath.Join(config, "models.json")
	write(models, "{malformed")
	if got := report(); got.Ready || got.Checks[2].Passed || !strings.Contains(got.Checks[2].Message, "invalid") {
		t.Fatalf("malformed configuration: %+v", got)
	}
	if err := os.Remove(models); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(config, "missing"), models); err != nil {
		t.Fatal(err)
	}
	write(state, "not a directory")
	if got := report(); got.Ready || got.Checks[2].Passed || got.Checks[3].Passed {
		t.Fatalf("unavailable configuration and storage: %+v", got)
	}
}
