package main

import (
	"testing"

	"github.com/muxlio/muxlio-adapters/contract"
)

func fixtureAuthorization() *contract.AuthorizationPolicy {
	return &contract.AuthorizationPolicy{
		Mode: "trusted", AllowedTools: []string{"*"}, AllowedCommands: []string{"*"},
		WorkspaceWrite: true, Network: "allowed", Isolation: "native",
	}
}

func TestCheckPolicyRequiresTrustedNative(t *testing.T) {
	if err := checkPolicy(fixtureAuthorization()); err != nil {
		t.Fatal(err)
	}
	for _, p := range []*contract.AuthorizationPolicy{
		nil,
		{Mode: "restricted", Isolation: "native"},
		{Mode: "trusted", Isolation: "required"},
		{Mode: "compatibility", Isolation: "native"},
	} {
		if err := checkPolicy(p); err == nil {
			t.Fatalf("policy %+v accepted", p)
		}
	}
}