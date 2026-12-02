package main

import (
	"fmt"

	"github.com/muxlio/muxlio-adapters/adapter"
	"github.com/muxlio/muxlio-adapters/contract"
)

// An omitted model preserves the operator's CLI configuration and native selection.
func invocationArgs(p *contract.AuthorizationPolicy, version, model, scratch, prompt string) ([]string, error) {
	return sessionInvocationArgs(p, version, model, scratch, prompt, nil)
}

func sessionInvocationArgs(p *contract.AuthorizationPolicy, version, model, scratch, prompt string, session *contract.SessionRequest) ([]string, error) {
	policyArgs, err := permissionArgs(p, version)
	if err != nil {
		return nil, err
	}
	args := []string{"--add-dir", scratch, "--print"}
	if session == nil {
		args = append(args, "--no-session-persistence")
	} else if session.Mode == "resume" {
		if session.Handle == nil || session.Handle.ID == "" {
			return nil, fmt.Errorf("resume requires an explicit Claude session ID")
		}
		args = append(args, "--resume", session.Handle.ID)
	}
	args = append(args, "--verbose", "--output-format", "stream-json")
	if model != "" {
		args = append(args, "--model", model)
	}
	args = append(policyArgs, args...)
	args = append(args, "--", prompt)
	return args, nil
}

func runnerChecks(binary string, authArgs ...string) []contract.ProbeCheck {
	return adapter.RunnerLoginGuidance(adapter.RunnerChecks(binary, authArgs...), "claude auth login")
}
