package main

import (
	"os"
	"path/filepath"
	"reflect"
	"sort"
	"strings"
	"testing"
)

func TestBundledAdapterBasenamesRoundTrip(t *testing.T) {
	for _, cap := range bundledAdapterCapabilities() {
		base := strings.ReplaceAll(cap, "/", "-")
		found := false
		for _, installed := range bundledAdapterBasenames() {
			if installed == base {
				found = true
				break
			}
		}
		if !found {
			t.Fatalf("capability %q missing installed basename %q", cap, base)
		}
		if cap == "decision-systemone" {
			continue // hyphenated executor names use the manifest executor field at discovery time.
		}
		if adapterNameToCapability(base) != cap {
			t.Fatalf("adapter basename %q maps to %q, want %q", base, adapterNameToCapability(base), cap)
		}
	}
	if len(bundledAdapterBasenames()) != len(bundledAdapterCapabilities()) {
		t.Fatalf("adapter basenames count %d != capabilities count %d",
			len(bundledAdapterBasenames()), len(bundledAdapterCapabilities()))
	}
}

func TestOptInExecutorCapabilitiesIncludeDecisionSystemOne(t *testing.T) {
	found := false
	for _, cap := range optInExecutorCapabilities {
		if cap == "decision-systemone" {
			found = true
			break
		}
	}
	if !found {
		t.Fatalf("optInExecutorCapabilities missing decision-systemone: %v", optInExecutorCapabilities)
	}
	for _, cap := range BundledExecutorCapabilities {
		if cap == "decision-systemone" {
			t.Fatal("decision-systemone must not be enabled by muxlio init")
		}
	}
}

func TestBundledExecutorCapabilitiesIncludeShippedAgents(t *testing.T) {
	required := []string{
		"agent/a2a",
		"agent/acp",
		"agent/antigravity",
		"agent/claude",
		"agent/codex",
		"agent/cursor",
		"agent/kiro",
		"command",
	}
	for _, want := range required {
		found := false
		for _, cap := range BundledExecutorCapabilities {
			if cap == want {
				found = true
				break
			}
		}
		if !found {
			t.Fatalf("BundledExecutorCapabilities missing %q: %v", want, BundledExecutorCapabilities)
		}
	}
}

func TestDiscoverCapabilitiesMatchesBundledSet(t *testing.T) {
	dir := t.TempDir()
	for _, base := range bundledAdapterBasenames() {
		if err := os.WriteFile(dir+"/"+base, []byte("#!/bin/sh\n"), 0o755); err != nil {
			t.Fatal(err)
		}
		if base == "decision-systemone" {
			manifest := `{"manifestVersion":"1","contractVersion":"1","executor":"decision-systemone"}`
			if err := os.WriteFile(dir+"/"+base+".json", []byte(manifest), 0o600); err != nil {
				t.Fatal(err)
			}
		}
	}
	caps, err := discoverCapabilities(dir)
	if err != nil {
		t.Fatal(err)
	}
	got := make([]string, len(caps))
	for i, c := range caps {
		got[i] = c.Name
	}
	sort.Strings(got)
	want := bundledAdapterCapabilities()
	sort.Strings(want)
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("discoverCapabilities = %v, want %v", got, want)
	}
}

func TestServiceDocDocumentsBundledExecutors(t *testing.T) {
	path := filepath.Join("..", "..", "..", "muxlio-docs", "architecture", "service-reference.md")
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read service.md: %v", err)
	}
	doc := string(raw)
	for _, exec := range BundledExecutorCapabilities {
		if !strings.Contains(doc, exec) {
			t.Fatalf("muxlio-docs/architecture/service-reference.md missing executor %q", exec)
		}
	}
	base := strings.ReplaceAll("agent/claude", "/", "-")
	if !strings.Contains(doc, base) {
		t.Fatalf("muxlio-docs/architecture/service-reference.md missing adapter binary name %q", base)
	}
}
