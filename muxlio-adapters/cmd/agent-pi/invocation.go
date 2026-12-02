package main

import (
	"encoding/json"
	"fmt"
	"strings"
	"unicode"

	"github.com/muxlio/muxlio-adapters/adapter"
	"github.com/muxlio/muxlio-adapters/contract"
)

// The RPC protocol is qualified against the released Pi v1.0.0.
const supportedVersion = "1.0.0"
const runner = "pi"

type piParams struct {
	Model     string   `json:"model"`
	Provider  string   `json:"provider"`
	Program   string   `json:"program"`
	Args      []string `json:"args"`
	Isolation *struct {
		Mode string `json:"mode"`
	} `json:"isolation"`
	Execution *struct {
		Isolation string `json:"isolation"`
	} `json:"execution"`
}

func invocationArgs(raw json.RawMessage) ([]string, error) {
	var p piParams
	if len(raw) != 0 && json.Unmarshal(raw, &p) != nil {
		return nil, fmt.Errorf("invalid Pi parameters")
	}
	if p.Program != "" || len(p.Args) != 0 {
		return nil, fmt.Errorf("Pi parameters cannot select a runner executable or raw arguments")
	}
	if (p.Isolation != nil && p.Isolation.Mode != "trusted-native") ||
		(p.Execution != nil && p.Execution.Isolation != "" && p.Execution.Isolation != "host") {
		return nil, fmt.Errorf("execution authorization denied: Pi supports trusted native execution only")
	}
	if p.Provider != "" && p.Model == "" {
		return nil, fmt.Errorf("Pi provider requires an explicit model")
	}
	// Offline disables automatic catalog refreshes. The operator's configured
	// models and credentials still determine where generation runs.
	args := []string{"--mode", "rpc", "--no-session", "--offline", "--no-approve"}
	for _, option := range []struct{ flag, value string }{
		{"--provider", p.Provider},
		{"--model", p.Model},
	} {
		if option.value == "" {
			continue
		}
		if strings.HasPrefix(option.value, "-") || strings.ContainsFunc(option.value, unicode.IsControl) {
			return nil, fmt.Errorf("invalid Pi %s value", option.flag)
		}
		args = append(args, option.flag, option.value)
	}
	return args, nil
}

func runnerChecks(binary string) []contract.ProbeCheck {
	check := adapter.BinaryCheck(binary)
	if !check.Passed {
		check.Message = "Pi runner executable is missing from the worker PATH"
		return []contract.ProbeCheck{check}
	}
	version := adapter.CommandCheck(contract.ProbeVersion, binary, "--version")
	if version.Version != supportedVersion {
		version.Passed = false
		version.Message = "Pi RPC requires Pi " + supportedVersion
	}
	return []contract.ProbeCheck{
		check, version,
		{Name: contract.ProbeBackend, Passed: true, Message: "Pi RPC over JSONL"},
	}
}
