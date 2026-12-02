package main

import (
	"github.com/muxlio/muxlio-adapters/adapter"
	"github.com/muxlio/muxlio-adapters/contract"
)

// An omitted model preserves the operator's CLI configuration and native selection.
func invocationArgs(p *contract.AuthorizationPolicy, version, model, scratch, prompt string) ([]string, error) {
	policyArgs, err := permissionArgs(p, version)
	if err != nil {
		return nil, err
	}
	args := []string{"--prompt", prompt, "--output-format", "stream-json", "--add-dir", scratch}
	if model != "" {
		args = append(args, "--model", model)
	}
	args = append(args, policyArgs...)
	return args, nil
}

func sessionInvocationArgs(args []string, resumeID string) []string {
	if resumeID == "" {
		return args
	}
	return append([]string{"--conversation=" + resumeID}, args...)
}

func runnerChecks(binary string, authArgs ...string) []contract.ProbeCheck {
	return adapter.RunnerLoginGuidance(adapter.RunnerChecks(binary, authArgs...), "agy (sign in interactively or configure ANTIGRAVITY_API_KEY)")
}
