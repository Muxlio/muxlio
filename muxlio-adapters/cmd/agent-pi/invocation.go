package main

import (
	"bytes"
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

func decodePiParams(raw json.RawMessage) (piParams, error) {
	var p piParams
	if len(raw) == 0 {
		return p, nil
	}
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&p); err != nil {
		return piParams{}, fmt.Errorf("invalid Pi parameters")
	}
	return p, nil
}

func invocationArgs(auth *contract.AuthorizationPolicy, raw json.RawMessage, session *contract.SessionRequest, sessionCtx *piSessionContext) ([]string, error) {
	p, err := decodePiParams(raw)
	if err != nil {
		return nil, err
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
	if err := authorizeModelSelection(auth, p.Provider, p.Model); err != nil {
		return nil, err
	}
	// Offline disables automatic catalog refreshes. The operator's configured
	// models and credentials still determine where generation runs.
	projectApproval := "--no-approve"
	if auth != nil && auth.Mode == "trusted" && auth.WorkspaceWrite {
		projectApproval = "--approve"
	}
	args := []string{"--mode", "rpc", "--offline", projectApproval}
	if session == nil {
		args = append(args, "--no-session")
	} else {
		if sessionCtx == nil || sessionCtx.sessionsDir == "" {
			return nil, fmt.Errorf("persistent Pi session unavailable")
		}
		args = append(args, "--session-dir", sessionCtx.sessionsDir)
		switch session.Mode {
		case "create":
			if sessionCtx.allocSessionID == "" {
				return nil, fmt.Errorf("persistent Pi session create missing session identity")
			}
			args = append(args, "--session-id", sessionCtx.allocSessionID)
		case "resume":
			if sessionCtx.priorMeta == nil || sessionCtx.priorMeta.SessionID == "" {
				return nil, fmt.Errorf("resume requires persisted Pi session metadata")
			}
			args = append(args, "--session-id", sessionCtx.priorMeta.SessionID)
		default:
			return nil, fmt.Errorf("unsupported Pi session mode %q", session.Mode)
		}
	}
	for _, option := range []struct{ flag, value string }{
		{"--provider", p.Provider},
		{"--model", p.Model},
	} {
		if option.value == "" {
			continue
		}
		if err := validatePiSelectionValue(option.value); err != nil {
			return nil, fmt.Errorf("invalid Pi %s value", option.flag)
		}
		args = append(args, option.flag, option.value)
	}
	return args, nil
}

func authorizeModelSelection(auth *contract.AuthorizationPolicy, provider, model string) error {
	if provider == "" && model == "" {
		return nil
	}
	if auth == nil || len(auth.AllowedModels) == 0 {
		return fmt.Errorf("Pi model selection is not authorized by operator policy")
	}
	if modelAuthorized(auth.AllowedModels, provider, model) {
		return nil
	}
	return fmt.Errorf("Pi model selection denied by operator policy")
}

func modelAuthorized(allowed []string, provider, model string) bool {
	for _, entry := range allowed {
		if parts := strings.SplitN(entry, "/", 2); len(parts) == 2 {
			if parts[0] == provider && parts[1] == model {
				return true
			}
			continue
		}
		if provider == "" && entry == model {
			return true
		}
	}
	return false
}

func validatePiSelectionValue(value string) error {
	if value == "" || strings.HasPrefix(value, "-") || strings.ContainsFunc(value, unicode.IsControl) {
		return fmt.Errorf("invalid")
	}
	if strings.ContainsAny(value, "`$") || strings.Contains(value, "://") || strings.Contains(value, "..") {
		return fmt.Errorf("invalid")
	}
	if strings.Contains(value, "/") {
		return fmt.Errorf("invalid")
	}
	if strings.HasPrefix(value, ".") {
		return fmt.Errorf("invalid")
	}
	for _, r := range value {
		if !unicode.IsLetter(r) && !unicode.IsDigit(r) && r != '.' && r != '_' && r != '-' && r != ':' && r != '+' {
			return fmt.Errorf("invalid")
		}
	}
	return nil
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