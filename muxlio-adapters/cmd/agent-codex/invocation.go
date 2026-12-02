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
	args := []string{"exec", "--json"}
	if session == nil {
		args = append(args, "--ephemeral")
	}
	args = append(args, "--skip-git-repo-check", "--add-dir", scratch, "-c", "shell_environment_policy.inherit=none")
	if model != "" {
		args = append(args, "--model", model)
	}
	args = append(args, policyArgs...)
	if session != nil && session.Mode == "resume" {
		if session.Handle == nil || session.Handle.ID == "" {
			return nil, fmt.Errorf("resume requires an explicit Codex thread ID")
		}
		args = append(args, "resume", "--", session.Handle.ID, prompt)
		return args, nil
	}
	args = append(args, "--", prompt)
	return args, nil
}

func runnerChecks(binary string, authArgs ...string) []contract.ProbeCheck {
	return adapter.RunnerLoginGuidance(adapter.RunnerChecks(binary, authArgs...), "codex login")
}
