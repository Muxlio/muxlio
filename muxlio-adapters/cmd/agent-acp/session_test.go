package main

import (
	"os"
	"path/filepath"
	"testing"
)

// Each attempt runs in its own workspace snapshot, so a durable session resume
// must observe the same runner identity from a different working directory.
func TestACPRunnerIdentityIgnoresAttemptWorkspace(t *testing.T) {
	dir := t.TempDir()
	program := filepath.Join(dir, "agent")
	if err := os.WriteFile(program, []byte("#!/bin/sh\nexit 0\n"), 0700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir)

	firstDir, secondDir := filepath.Join(dir, "snapshot-one"), filepath.Join(dir, "snapshot-two")
	for _, d := range []string{firstDir, secondDir} {
		if err := os.Mkdir(d, 0700); err != nil {
			t.Fatal(err)
		}
	}
	pathOne, versionOne, err := acpRunnerIdentity(program, []string{"acp"}, firstDir)
	if err != nil {
		t.Fatal(err)
	}
	pathTwo, versionTwo, err := acpRunnerIdentity(program, []string{"acp"}, secondDir)
	if err != nil {
		t.Fatal(err)
	}
	if pathOne == "" || pathOne != pathTwo || versionOne == "" || versionOne != versionTwo {
		t.Fatalf("identity drifted across attempt workspaces: %q/%q vs %q/%q", pathOne, versionOne, pathTwo, versionTwo)
	}

	if _, changed, err := acpRunnerIdentity(program, []string{"acp", "--flag"}, firstDir); err != nil || changed == versionOne {
		t.Fatalf("argument vector must change identity: %v %q", err, changed)
	}

	mutated := filepath.Join(dir, "agent-updated")
	if err := os.WriteFile(mutated, []byte("#!/bin/sh\nexit 1\n"), 0700); err != nil {
		t.Fatal(err)
	}
	if _, changed, err := acpRunnerIdentity(mutated, []string{"acp"}, firstDir); err != nil || changed == versionOne {
		t.Fatalf("executable bytes must change identity: %v %q", err, changed)
	}
}
