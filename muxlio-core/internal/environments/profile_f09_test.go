package environments_test

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/muxlio/muxlio-adapters/contract"
	"github.com/muxlio/muxlio-core/internal/environments"
	"github.com/muxlio/muxlio-core/internal/state"
	"github.com/muxlio/muxlio-core/internal/workers"
)

func validBaseProfile() environments.RuntimeProfile {
	return environments.RuntimeProfile{
		Runtime:      environments.RuntimeDockerSandbox,
		BaseWorkload: "sbx/shell:v3",
		Kits: []string{
			"sbx/claude-mixin:v3",
			"sbx/codex-mixin:v3",
		},
		AllowedCapabilities: []string{"agent/claude", "agent/codex", "command"},
		ProviderCredentials: map[string]environments.ProviderCredentialBinding{
			"agent/claude": {
				Provider:       "anthropic",
				Mode:           environments.AuthModeProxyAPIKey,
				PlaceholderEnv: map[string]string{"ANTHROPIC_API_KEY": "proxy-managed"},
			},
			"agent/codex": {
				Provider: "openai",
				Mode:     environments.AuthModeOAuth,
			},
		},
		Network: environments.EnvironmentNetworkPolicy{
			CoordinatorEndpoint: "http://host.docker.internal:7600",
		},
		SupervisorIsolation: state.SupervisorIsolationEnforced,
		SourceMaterialization: environments.SourceMaterializationRule{
			DefaultMode:   environments.SourceModeSnapshot,
			AllowedModes:  []string{environments.SourceModeEmpty, environments.SourceModeSnapshot, environments.SourceModeClone},
			WorkspaceRoot: "/workspace",
		},
		Limits: environments.EnvironmentLimits{
			MaxConcurrent:       4,
			MaxLifetimeSeconds:  1800,
			RetentionPolicy:     environments.RetentionOnFailure,
			OnFailureTTLSeconds: 600,
		},
	}
}

func TestF09RuntimeProfileValidationAndAuthMatrix(t *testing.T) {
	base := validBaseProfile()
	if err := base.Validate("isolated-default"); err != nil {
		t.Fatalf("expected valid base profile, got: %v", err)
	}

	// Codex API-key proxy mode is also valid.
	codexAPIKey := validBaseProfile()
	codexAPIKey.ProviderCredentials["agent/codex"] = environments.ProviderCredentialBinding{
		Provider:       "openai",
		Mode:           environments.AuthModeProxyAPIKey,
		PlaceholderEnv: map[string]string{"OPENAI_API_KEY": "proxy-managed"},
	}
	if err := codexAPIKey.Validate("codex-proxy"); err != nil {
		t.Fatalf("expected valid codex proxy-api-key profile, got: %v", err)
	}

	// Unsupported Claude OAuth/subscription flow MUST be rejected (F09: do not promise subscription login if unsupported).
	claudeOAuth := validBaseProfile()
	claudeOAuth.ProviderCredentials["agent/claude"] = environments.ProviderCredentialBinding{
		Provider: "anthropic",
		Mode:     environments.AuthModeOAuth,
	}
	if err := claudeOAuth.Validate("bad-claude-oauth"); err == nil || !strings.Contains(err.Error(), "unsupported") {
		t.Fatalf("expected Claude oauth mode to be rejected, got: %v", err)
	}

	// Host home / opaque login directory copying MUST be rejected.
	hostCopy := validBaseProfile()
	hostCopy.MuxlioKitPath = "~/.claude/credentials.json"
	if err := hostCopy.Validate("host-copy"); err == nil {
		t.Fatal("expected host home credential path to be rejected")
	}
	hostMount := validBaseProfile()
	hostMount.SourceMaterialization.HostMounts = []string{"/Users/alice/.codex:/root/.codex"}
	if err := hostMount.Validate("host-mount"); err == nil {
		t.Fatal("expected hostMounts to be rejected")
	}

	// Literal API keys in placeholderEnv or workerEnv MUST be rejected.
	literalKey := validBaseProfile()
	literalKey.ProviderCredentials["agent/claude"] = environments.ProviderCredentialBinding{
		Provider:       "anthropic",
		Mode:           environments.AuthModeProxyAPIKey,
		PlaceholderEnv: map[string]string{"ANTHROPIC_API_KEY": "sk-ant-real-secret-value"},
	}
	if err := literalKey.Validate("literal-secret"); err == nil {
		t.Fatal("expected literal API key in placeholderEnv to be rejected")
	}

	// Missing credential binding for allowed agent executor MUST be rejected.
	missingAuth := validBaseProfile()
	delete(missingAuth.ProviderCredentials, "agent/claude")
	if err := missingAuth.Validate("missing-auth"); err == nil {
		t.Fatal("expected agent capability without providerCredentials to be rejected")
	}

	// Protected executors cannot be granted to sandbox workers.
	withProtected := validBaseProfile()
	withProtected.AllowedCapabilities = append(withProtected.AllowedCapabilities, "protected/github-release")
	if err := withProtected.Validate("protected-in-sbx"); err == nil {
		t.Fatal("expected protected/* executor inside sandbox profile to be rejected")
	}

	// Outer sbx containment does NOT satisfy inner per-attempt isolation unless configured.
	if base.SupportsInnerIsolation("bwrap") {
		t.Fatal("expected profile without isolationBackends not to claim inner bwrap isolation")
	}
	withInner := validBaseProfile()
	withInner.IsolationBackends = []string{"bwrap"}
	if !withInner.SupportsInnerIsolation("bwrap") || withInner.SupportsInnerIsolation("oci") {
		t.Fatal("expected exact inner isolation backend matching")
	}

	// Preparation plan is deterministic and contains zero secret values.
	prep1, err := environments.BuildPreparationPlan("isolated-default", base)
	if err != nil {
		t.Fatalf("BuildPreparationPlan: %v", err)
	}
	prep2, err := environments.BuildPreparationPlan("isolated-default", base)
	if err != nil {
		t.Fatalf("BuildPreparationPlan 2: %v", err)
	}
	if prep1.ProfileRevision == "" || prep1.ProfileRevision != prep2.ProfileRevision {
		t.Fatalf("expected deterministic profile revision, got %q vs %q", prep1.ProfileRevision, prep2.ProfileRevision)
	}
	if len(prep1.HostSecretCmds) != 2 || !strings.Contains(string(prep1.WorkerConfigJSON), "proxy-managed") {
		t.Fatalf("unexpected preparation plan: %+v", prep1)
	}
}

func TestF09ManagedPreparationCarriesExecutorAuthorization(t *testing.T) {
	profile := validBaseProfile()
	policy := &contract.AuthorizationPolicy{
		Mode: "restricted", AllowedTools: []string{"read-file"}, Network: "none", Isolation: "native",
	}
	profile.ExecutorAuthorization = map[string]*contract.AuthorizationPolicy{"agent/codex": policy, "agent/claude": policy}
	prepared, err := environments.BuildPreparationPlan("sandbox", profile)
	if err != nil {
		t.Fatal(err)
	}
	var worker struct {
		Executors map[string]workers.ExecutorConfig `json:"executors"`
	}
	if err := json.Unmarshal(prepared.WorkerConfigJSON, &worker); err != nil {
		t.Fatal(err)
	}
	for executor := range profile.ExecutorAuthorization {
		cfg := worker.Executors[executor]
		if cfg.Authorization == nil || cfg.Authorization.Summary() != policy.Summary() || cfg.SessionConfigRevision != prepared.ProfileRevision {
			t.Fatalf("generated config did not retain the policy and its revision for %s", executor)
		}
	}
	profile.ExecutorAuthorization["unlisted"] = policy
	if _, err := environments.BuildPreparationPlan("sandbox", profile); err == nil {
		t.Fatal("generated a policy for an executor outside the profile")
	}
}
