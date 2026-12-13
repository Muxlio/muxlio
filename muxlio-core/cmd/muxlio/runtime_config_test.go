package main

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/muxlio/muxlio-core/internal/api"
	"github.com/muxlio/muxlio-core/internal/environments"
	"github.com/muxlio/muxlio-core/internal/state"
	"github.com/muxlio/muxlio-core/internal/workers"
)

func TestRuntimeConfigRedactionProvenanceValidationAndUnappliedChanges(t *testing.T) {
	root := t.TempDir()
	runtimeDir := filepath.Join(root, "runtime")
	adaptersDir := filepath.Join(root, "adapters")
	uiDir := filepath.Join(root, "ui")
	workspaceDir := filepath.Join(root, "workspace")
	for _, d := range []string{runtimeDir, adaptersDir, uiDir, workspaceDir} {
		if err := os.MkdirAll(d, 0700); err != nil {
			t.Fatal(err)
		}
	}
	mcpTokenFile := filepath.Join(root, "mcp-token")
	if err := os.WriteFile(mcpTokenFile, []byte("super-secret-mcp-token"), 0600); err != nil {
		t.Fatal(err)
	}

	allowTrue := true
	grace := 15.0
	cfg := serviceConfig{
		RuntimeDir:                 runtimeDir,
		Addr:                       "127.0.0.1:7600",
		Adapters:                   adaptersDir,
		UI:                         uiDir,
		Workspaces:                 workers.WorkspaceRegistry{"default": {WorkerID: "local", Path: workspaceDir}},
		Capabilities:               []string{"codex"},
		WorkerCapacity:             2,
		AttemptTimeoutSeconds:      45,
		ShutdownGracePeriodSeconds: &grace,
		IsolationBackends:          []string{"docker-sandbox"},
		Token:                      "super-secret-admin-token",
		WorkerEnv: map[string]string{
			"API_KEY": "sk-secret-worker-env",
			"PATH":    "/usr/bin:/bin",
		},
		Admission: state.AdmissionConfig{
			GlobalCap: 8,
			PerRunCap: 3,
		},
		Executors: map[string]workers.ExecutorConfig{
			"codex": {
				Allow:          &allowTrue,
				TimeoutSeconds: 30,
				Env:            map[string]string{"OPENAI_API_KEY": "sk-executor-secret"},
				SecretEnv:      map[string]string{"HANDLE_A": "HOST_SECRET_ENV_VAR"},
			},
		},
		EnvironmentProfiles: map[string]environments.RuntimeProfile{
			"sandbox": {
				Runtime:             "docker-sandbox",
				BaseWorkload:        "sbx/shell",
				Network:             environments.EnvironmentNetworkPolicy{CoordinatorEndpoint: "http://host.docker.internal:7600"},
				AllowedCapabilities: []string{"codex"},
				WorkerEnv:           map[string]string{"PROF_SECRET": "prof-secret-val"},
				ProviderCredentials: map[string]environments.ProviderCredentialBinding{
					"anthropic": {Provider: "anthropic", Mode: "proxy-api-key", PlaceholderEnv: map[string]string{"ANTHROPIC_API_KEY": "proxy-managed"}},
				},
			},
		},
		ProtectedProfiles: map[string]workers.ProtectedProfile{
			"deploy": {
				Executor:    "bash",
				FixedParams: json.RawMessage(`{"token":"protected-secret-param"}`),
				SecretRefs:  map[string]string{"ref1": "HOST_PROTECTED_VAR"},
				InputSchema: json.RawMessage(`{"type":"object"}`),
			},
		},
		MCP: &serviceMCPConfig{
			Listen:       "127.0.0.1:9090",
			TokenFile:    mcpTokenFile,
			AllowOrigins: []string{"https://example.invalid"},
		},
	}

	configPath := filepath.Join(root, "config.json")
	rawCfg, err := json.MarshalIndent(cfg, "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(configPath, rawCfg, 0600); err != nil {
		t.Fatal(err)
	}

	t.Setenv("MUXLIO_ADDR", "127.0.0.1:7654")
	t.Setenv("MUXLIO_TOKEN", "env-super-secret-token")

	loaded, _, err := loadServiceConfigWithMeta(configPath)
	if err != nil {
		t.Fatalf("loadServiceConfigWithMeta: %v", err)
	}
	rawCopy := cloneServiceConfig(loaded)

	inspector := newRuntimeConfigInspector(runtimeConfigInit{
		StartedAt:       time.Now().UTC().Add(-time.Minute),
		ServiceVersion:  "0.2.0-test",
		DeploymentMode:  "service",
		DataDir:         runtimeDir,
		Addr:            loaded.Addr,
		RawConfig:       &rawCopy,
		EffectiveConfig: &loaded,
		AuthToken:       "env-super-secret-token",
		TokenSource:     "env:MUXLIO_TOKEN",
		WorkerToken:     "worker-secret-token",
		GrantsCount:     2,
	})

	snap := inspector.inspect(context.Background())
	encoded, err := json.Marshal(snap)
	if err != nil {
		t.Fatal(err)
	}
	payload := string(encoded)

	// Ensure no secrets or raw sensitive values appear anywhere in the JSON projection.
	for _, forbidden := range []string{
		"super-secret-admin-token",
		"env-super-secret-token",
		"worker-secret-token",
		"super-secret-mcp-token",
		"sk-secret-worker-env",
		"sk-executor-secret",
		"HOST_SECRET_ENV_VAR",
		"prof-secret-val",
		"ANTHROPIC_API_KEY",
		"protected-secret-param",
		"HOST_PROTECTED_VAR",
	} {
		if strings.Contains(payload, forbidden) {
			t.Fatalf("runtime config projection leaked sensitive string %q: %s", forbidden, payload)
		}
	}

	if snap.Effective.Addr != "127.0.0.1:7654" {
		t.Fatalf("effective addr = %q, want 127.0.0.1:7654", snap.Effective.Addr)
	}
	if snap.Source.FieldProvenance["addr"] != "env:MUXLIO_ADDR" {
		t.Fatalf("addr provenance = %q, want env:MUXLIO_ADDR", snap.Source.FieldProvenance["addr"])
	}
	if snap.Source.FieldProvenance["token"] != "env:MUXLIO_TOKEN" {
		t.Fatalf("token provenance = %q, want env:MUXLIO_TOKEN", snap.Source.FieldProvenance["token"])
	}
	if !snap.Effective.ProtectedProfiles.Configured || snap.Effective.ProtectedProfiles.Count != 1 || !snap.Effective.ProtectedProfiles.Redacted {
		t.Fatalf("unexpected protectedProfiles summary: %+v", snap.Effective.ProtectedProfiles)
	}
	if !snap.Effective.Auth.TokenConfigured || snap.Effective.Auth.ScopedGrantsCount != 2 {
		t.Fatalf("unexpected auth summary: %+v", snap.Effective.Auth)
	}
	if !snap.Effective.MCP.Configured || !snap.Effective.MCP.TokenFileConfigured {
		t.Fatalf("unexpected mcp summary: %+v", snap.Effective.MCP)
	}
	if snap.Comparison.Status != "in_sync" || snap.Comparison.UnappliedChanges {
		t.Fatalf("expected in_sync comparison, got %+v", snap.Comparison)
	}
	if snap.Validation.Static.Status != "valid" {
		t.Fatalf("expected static validation valid, got %+v", snap.Validation.Static)
	}

	// Modify config.json on disk -> unapplied changes detected while effective remains 2.
	cfg.WorkerCapacity = 4
	updatedRaw, _ := json.MarshalIndent(cfg, "", "  ")
	if err := os.WriteFile(configPath, updatedRaw, 0600); err != nil {
		t.Fatal(err)
	}
	snap = inspector.inspect(context.Background())
	if !snap.Comparison.UnappliedChanges || snap.Comparison.Status != "unapplied_changes" {
		t.Fatalf("expected unapplied_changes, got %+v", snap.Comparison)
	}
	if len(snap.Comparison.ChangedSections) != 1 || snap.Comparison.ChangedSections[0] != "workerCapacity" {
		t.Fatalf("changedSections = %v, want [workerCapacity]", snap.Comparison.ChangedSections)
	}
	effectiveCapacity := 0
	if snap.Effective.WorkerCapacity != nil {
		effectiveCapacity = *snap.Effective.WorkerCapacity
	}
	if effectiveCapacity != 2 {
		t.Fatalf("effective workerCapacity = %d, want 2", effectiveCapacity)
	}

	// Invalid JSON on disk -> static validation invalid, source_invalid.
	if err := os.WriteFile(configPath, []byte("{bad-json"), 0600); err != nil {
		t.Fatal(err)
	}
	snap = inspector.inspect(context.Background())
	if snap.Validation.Static.Status != "invalid" || snap.Source.FileStatus != "invalid_json" || snap.Comparison.Status != "source_invalid" {
		t.Fatalf("unexpected invalid json state: source=%+v comp=%+v val=%+v", snap.Source, snap.Comparison, snap.Validation.Static)
	}

	// Missing explicit config file -> source_unavailable.
	if err := os.Remove(configPath); err != nil {
		t.Fatal(err)
	}
	snap = inspector.inspect(context.Background())
	if snap.Source.FileStatus != "missing" || snap.Comparison.Status != "source_unavailable" || snap.Validation.Static.Status != "invalid" {
		t.Fatalf("unexpected missing file state: source=%+v comp=%+v val=%+v", snap.Source, snap.Comparison, snap.Validation.Static)
	}
}

func TestRuntimeConfigStandaloneMode(t *testing.T) {
	root := t.TempDir()
	inspector := newRuntimeConfigInspector(runtimeConfigInit{
		StartedAt:      time.Now().UTC(),
		ServiceVersion: "0.2.0-test",
		DeploymentMode: "standalone",
		DataDir:        root,
		Addr:           "127.0.0.1:7600",
	})
	snap := inspector.inspect(context.Background())
	if snap.DeploymentMode != "standalone" || snap.Source.FileStatus != "unsupported_mode" || snap.Comparison.Status != "unsupported" || snap.Validation.Static.Status != "unavailable" {
		t.Fatalf("unexpected standalone snapshot: %+v", snap)
	}
}

// TestLoadServiceConfigWithMetaWorkspaceEnvOverride pins that
// MUXLIO_WORKSPACE is applied to the reserved default workspace at load
// (taking precedence over a file-configured default), recorded in the
// env-override metadata, and seen identically by the inspector's
// candidate reload so no false unapplied-change diff is reported.
func TestLoadServiceConfigWithMetaWorkspaceEnvOverride(t *testing.T) {
	root := t.TempDir()
	runtimeDir := filepath.Join(root, "runtime")
	adaptersDir := filepath.Join(root, "adapters")
	uiDir := filepath.Join(root, "ui")
	fileWS := filepath.Join(root, "file-ws")
	envWS := filepath.Join(root, "env-ws")
	otherWS := filepath.Join(root, "other-ws")
	for _, d := range []string{runtimeDir, adaptersDir, uiDir, fileWS, envWS, otherWS} {
		if err := os.MkdirAll(d, 0700); err != nil {
			t.Fatal(err)
		}
	}
	for _, envVar := range []string{"MUXLIO_HOME", "MUXLIO_ADDR", "MUXLIO_ADAPTERS", "MUXLIO_UI", "MUXLIO_TLS_CERT", "MUXLIO_TLS_KEY", "MUXLIO_CAPABILITIES", "MUXLIO_TOKEN", "MUXLIO_WORKER_TOKEN", "MUXLIO_CONFIG"} {
		t.Setenv(envVar, "")
	}
	t.Setenv("MUXLIO_WORKSPACE", envWS)

	cfg := serviceConfig{
		RuntimeDir:     runtimeDir,
		Addr:           "127.0.0.1:7600",
		Adapters:       adaptersDir,
		UI:             uiDir,
		Workspaces:     workers.WorkspaceRegistry{workers.DefaultWorkspaceID: {WorkerID: "local", Path: fileWS}, "other": {WorkerID: "local", Path: otherWS}},
		Capabilities:   []string{"codex"},
		WorkerCapacity: 1,
	}
	configPath := filepath.Join(root, "config.json")
	rawCfg, err := json.MarshalIndent(cfg, "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(configPath, rawCfg, 0600); err != nil {
		t.Fatal(err)
	}

	loaded, meta, err := loadServiceConfigWithMeta(configPath)
	if err != nil {
		t.Fatalf("loadServiceConfigWithMeta: %v", err)
	}
	if got := loaded.Workspaces[workers.DefaultWorkspaceID]; got.Path != envWS || got.WorkerID != "local" {
		t.Fatalf("MUXLIO_WORKSPACE must override the file default, got %+v", got)
	}
	if got := loaded.Workspaces["other"]; got.Path != otherWS {
		t.Fatalf("non-default file workspaces must be preserved, got %+v", got)
	}
	if meta.FieldProvenance["workspaces"] != "env:MUXLIO_WORKSPACE" {
		t.Fatalf("workspaces provenance = %q, want env:MUXLIO_WORKSPACE (%v)", meta.FieldProvenance["workspaces"], meta.FieldProvenance)
	}
	foundOverride := false
	for _, override := range meta.EnvOverrides {
		if override.EnvVar == "MUXLIO_WORKSPACE" && override.Field == "workspaces" && override.Applied {
			foundOverride = true
		}
	}
	if !foundOverride {
		t.Fatalf("MUXLIO_WORKSPACE missing from env overrides: %+v", meta.EnvOverrides)
	}

	rawCopy := cloneServiceConfig(loaded)
	inspector := newRuntimeConfigInspector(runtimeConfigInit{
		StartedAt:       time.Now().UTC(),
		ServiceVersion:  "0.2.0-test",
		DeploymentMode:  "service",
		DataDir:         runtimeDir,
		Addr:            loaded.Addr,
		RawConfig:       &rawCopy,
		EffectiveConfig: &loaded,
	})
	snap := inspector.inspect(context.Background())
	if snap.Comparison.Status != "in_sync" || snap.Comparison.UnappliedChanges {
		t.Fatalf("workspace env override must not report a false diff, got %+v", snap.Comparison)
	}
	if snap.Source.FieldProvenance["workspaces"] != "env:MUXLIO_WORKSPACE" {
		t.Fatalf("snapshot workspaces provenance = %q, want env:MUXLIO_WORKSPACE", snap.Source.FieldProvenance["workspaces"])
	}

	// With no file workspaces at all, the env var alone supplies the
	// reserved default (so service-start validation sees a workspace).
	cfg.Workspaces = nil
	rawCfg, err = json.MarshalIndent(cfg, "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(configPath, rawCfg, 0600); err != nil {
		t.Fatal(err)
	}
	loaded, _, err = loadServiceConfigWithMeta(configPath)
	if err != nil {
		t.Fatalf("loadServiceConfigWithMeta (env only): %v", err)
	}
	if len(loaded.Workspaces) != 1 || loaded.Workspaces[workers.DefaultWorkspaceID].Path != envWS {
		t.Fatalf("env-only workspaces = %+v, want single default at %s", loaded.Workspaces, envWS)
	}
}

func TestStandaloneEnvOverridesIncludeWorkspaceAdaptersUI(t *testing.T) {
	t.Setenv("MUXLIO_WORKSPACE", "/tmp/muxlio-ws")
	t.Setenv("MUXLIO_ADAPTERS", "/tmp/muxlio-adapters")
	t.Setenv("MUXLIO_UI", "/tmp/muxlio-ui")

	want := map[string]string{
		"MUXLIO_WORKSPACE": "workspaces",
		"MUXLIO_ADAPTERS":  "adaptersDir",
		"MUXLIO_UI":        "uiDir",
	}
	overrides := detectStandaloneEnvOverrides()
	for envVar, field := range want {
		found := false
		for _, override := range overrides {
			if override.EnvVar == envVar && override.Field == field && override.Applied {
				found = true
			}
		}
		if !found {
			t.Fatalf("%s (%s) missing from standalone env overrides: %+v", envVar, field, overrides)
		}
	}
	prov := standaloneFieldProvenance(api.RuntimeConfigEffective{})
	if prov["workspaces"] != "env:MUXLIO_WORKSPACE" || prov["adaptersDir"] != "env:MUXLIO_ADAPTERS" || prov["uiDir"] != "env:MUXLIO_UI" {
		t.Fatalf("standalone provenance missing workspace/adapters/ui env sources: %v", prov)
	}
}

// TestSyncWorkspacesPreservesInjectedDefault pins that re-syncing the
// inspector baselines from the rewritten config file does not drop the
// reserved default when the file has no default entry (it exists only in
// the effective config, injected at startup), while entries the file no
// longer contains are removed.
func TestSyncWorkspacesPreservesInjectedDefault(t *testing.T) {
	ins := &runtimeConfigInspector{
		hasConfig: true,
		effective: api.RuntimeConfigEffective{Workspaces: []api.RuntimeConfigWorkspaceSummary{
			{WorkspaceID: "default", WorkerID: "local", Path: "/tmp/injected-default"},
			{WorkspaceID: "removed", WorkerID: "local", Path: "/tmp/removed"},
		}},
	}
	synced := workers.WorkspaceRegistry{
		"added": {WorkerID: "local", Path: "/tmp/added"},
	}
	ins.syncWorkspaces(synced)
	// The inspector owns its baseline: mutating the caller's registry
	// after sync must not retarget it.
	synced["added"] = workers.WorkspaceBinding{WorkerID: "local", Path: "/tmp/elsewhere"}
	synced["injected"] = workers.WorkspaceBinding{WorkerID: "local", Path: "/tmp/injected"}
	if got := ins.rawConfig.Workspaces["added"]; got.Path != "/tmp/added" {
		t.Fatalf("caller mutation leaked into inspector baseline: %+v", got)
	}
	if _, ok := ins.rawConfig.Workspaces["injected"]; ok {
		t.Fatalf("caller-injected workspace leaked into inspector baseline: %v", ins.rawConfig.Workspaces)
	}
	got := map[string]string{}
	for _, ws := range ins.effective.Workspaces {
		got[ws.WorkspaceID] = ws.Path
	}
	if got["default"] != "/tmp/injected-default" {
		t.Fatalf("injected default lost or altered after sync: %v", got)
	}
	if got["added"] != "/tmp/added" {
		t.Fatalf("added workspace missing after sync: %v", got)
	}
	if _, ok := got["removed"]; ok {
		t.Fatalf("removed workspace retained after sync: %v", got)
	}
	// Once the file carries its own default entry, the file wins.
	ins.syncWorkspaces(workers.WorkspaceRegistry{
		"default": {WorkerID: "local", Path: "/tmp/file-default"},
	})
	if len(ins.effective.Workspaces) != 1 || ins.effective.Workspaces[0].Path != "/tmp/file-default" {
		t.Fatalf("file default did not replace injected entry: %+v", ins.effective.Workspaces)
	}
}
