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
	args := []string{"chat", "--no-interactive", "--output-format", "stream-json"}
	if model != "" {
		args = append(args, "--model", model)
	}
	args = append(args[:1], append(policyArgs, args[1:]...)...)
	args = append(args, "--", prompt)
	return args, nil
}

func sessionInvocationArgs(args []string, resumeID string) []string {
	if resumeID == "" {
		return args
	}
	pos := len(args) - 2 // Insert before the prompt separator.
	return append(args[:pos:pos], append([]string{"--resume-id=" + resumeID}, args[pos:]...)...)
}

func runnerChecks(binary string, authArgs ...string) []contract.ProbeCheck {
	return adapter.RunnerLoginGuidance(adapter.RunnerChecks(binary, authArgs...), "kiro-cli login")
}
