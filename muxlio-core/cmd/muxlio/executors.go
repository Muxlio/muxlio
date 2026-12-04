package main

import (
	"slices"
	"strings"
)

// BundledExecutorCapabilities lists the executors enabled by init by default.
// Each must ship under libexec/muxlio/adapters.
var BundledExecutorCapabilities = []string{
	"agent/a2a",
	"agent/acp",
	"agent/antigravity",
	"agent/claude",
	"agent/codex",
	"agent/cursor",
	"agent/kiro",
	"command",
}

// These adapters ship with the product and require explicit operator opt-in.
var optInExecutorCapabilities = []string{"agent/pi", "decision-systemone"}

func bundledAdapterCapabilities() []string {
	return slices.Concat(BundledExecutorCapabilities, optInExecutorCapabilities)
}

func bundledAdapterBasenames() []string {
	capabilities := bundledAdapterCapabilities()
	out := make([]string, len(capabilities))
	for i, cap := range capabilities {
		out[i] = strings.ReplaceAll(cap, "/", "-")
	}
	return out
}
