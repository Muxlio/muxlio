package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"os"
	"reflect"
	"sort"
	"strings"
	"time"

	"github.com/muxlio/muxlio-core/internal/api"
	"github.com/muxlio/muxlio-core/internal/diagnostic"
	"github.com/muxlio/muxlio-core/internal/environments"
	"github.com/muxlio/muxlio-core/internal/state"
	"github.com/muxlio/muxlio-core/internal/storage/sqlite"
	"github.com/muxlio/muxlio-core/internal/workers"
)

type runtimeConfigInit struct {
	StartedAt       time.Time
	ServiceVersion  string
	DeploymentMode  string
	DataDir         string
	Addr            string
	RawConfig       *serviceConfig
	EffectiveConfig *serviceConfig
	AuthToken       string
	TokenSource     string
	WorkerToken     string
	GrantsCount     int
	TLSCert         string
	TLSKey          string
	Workspaces      workers.WorkspaceRegistry
	Store           *sqlite.Store
}

type runtimeConfigInspector struct {
	startedAt               time.Time
	serviceVersion          string
	deploymentMode          string
	dataDir                 string
	addr                    string
	rawConfig               serviceConfig
	hasConfig               bool
	effective               api.RuntimeConfigEffective
	activeTokenDigest       [32]byte
	hasActiveToken          bool
	activeWorkerTokenDigest [32]byte
	hasActiveWorkerToken    bool
	store                   *sqlite.Store
}

// syncWorkspaces adopts a newly persisted workspace registry as the
// comparison baseline after a live catalog add/remove rewrote the config
// file, so server-applied changes do not forever report as unapplied.
func (ins *runtimeConfigInspector) syncWorkspaces(reg workers.WorkspaceRegistry) {
	if !ins.hasConfig {
		return
	}
	// Clone at the ownership boundary: callers (e.g. the restart-baseline
	// re-sync) may retain or share the passed registry.
	ins.rawConfig.Workspaces = reg.Clone()
	// Keep the effective projection in step so the inspector's workspace
	// list does not go stale after live adds/removes. The file registry may
	// lack the reserved default (injected/pinned only in the effective
	// config at startup), so preserve that entry instead of dropping it.
	projected := projectWorkspaces(reg)
	if _, hasDefault := reg[workers.DefaultWorkspaceID]; !hasDefault {
		for _, ws := range ins.effective.Workspaces {
			if ws.WorkspaceID == workers.DefaultWorkspaceID {
				projected = append(projected, ws)
				break
			}
		}
	}
	sort.Slice(projected, func(i, j int) bool { return projected[i].WorkspaceID < projected[j].WorkspaceID })
	ins.effective.Workspaces = projected
}

func newRuntimeConfigInspector(init runtimeConfigInit) *runtimeConfigInspector {
	ins := &runtimeConfigInspector{
		startedAt:      init.StartedAt.UTC(),
		serviceVersion: init.ServiceVersion,
		deploymentMode: init.DeploymentMode,
		dataDir:        init.DataDir,
		addr:           init.Addr,
		store:          init.Store,
	}
	if init.AuthToken != "" {
		ins.activeTokenDigest = sha256.Sum256([]byte(init.AuthToken))
		ins.hasActiveToken = true
	}
	if init.WorkerToken != "" {
		ins.activeWorkerTokenDigest = sha256.Sum256([]byte(init.WorkerToken))
		ins.hasActiveWorkerToken = true
	}
	if init.RawConfig != nil {
		ins.rawConfig = cloneServiceConfig(*init.RawConfig)
		ins.hasConfig = true
	}
	if init.EffectiveConfig != nil {
		ins.effective = projectEffectiveConfig(*init.EffectiveConfig, init)
	} else {
		ins.effective = projectStandaloneEffectiveConfig(init)
	}
	return ins
}

func (r *serverRunner) InspectRuntimeConfig(ctx context.Context) (api.RuntimeConfigSnapshot, error) {
	if r == nil || r.runtimeConfig == nil {
		return api.RuntimeConfigSnapshot{}, fmt.Errorf("runtime configuration inspector is unavailable")
	}
	return r.runtimeConfig.inspect(ctx), nil
}

func (i *runtimeConfigInspector) inspect(_ context.Context) api.RuntimeConfigSnapshot {
	now := time.Now().UTC()
	snap := api.RuntimeConfigSnapshot{
		ServiceVersion: i.serviceVersion,
		StartedAt:      i.startedAt,
		DeploymentMode: i.deploymentMode,
		ObservedAt:     now,
		Effective:      i.effective,
	}
	if !i.hasConfig || i.deploymentMode == "standalone" {
		snap.Source = api.RuntimeConfigSource{
			Mode:             "standalone",
			ConfigPathSource: "none",
			FileExists:       false,
			FileStatus:       "unsupported_mode",
			EnvOverrides:     detectStandaloneEnvOverrides(),
			FieldProvenance:  standaloneFieldProvenance(i.effective),
		}
		snap.Comparison = api.RuntimeConfigComparison{
			Status:           "unsupported",
			UnappliedChanges: false,
			ChangedSections:  []string{},
			Summary:          "Standalone server mode does not load a service configuration file.",
		}
		snap.Validation = api.RuntimeConfigValidation{
			Static: api.RuntimeConfigValidationGroup{
				Status:  "unavailable",
				Summary: "Static service configuration validation is only available in service mode.",
				Checks:  []api.RuntimeConfigValidationCheck{},
			},
			Runtime: i.buildRuntimeChecks(nil),
		}
		return snap
	}

	inspectPath := i.rawConfig.configPath
	if i.rawConfig.meta.ConfigPathSource == "default" {
		inspectPath = ""
	}
	candidate, meta, loadErr := loadServiceConfigWithMeta(inspectPath)

	snap.Source = api.RuntimeConfigSource{
		Mode:             "service",
		ConfigPath:       candidate.configPath,
		ConfigPathSource: meta.ConfigPathSource,
		FileExists:       meta.FileExists,
		FileStatus:       meta.FileStatus,
		FileError:        meta.FileError,
		EnvOverrides:     meta.EnvOverrides,
		FieldProvenance:  meta.FieldProvenance,
	}
	if snap.Source.ConfigPath == "" {
		snap.Source.ConfigPath = i.rawConfig.configPath
	}

	staticGroup := i.buildStaticChecks(candidate, meta, loadErr)
	runtimeGroup := i.buildRuntimeChecks(&i.effective)
	snap.Validation = api.RuntimeConfigValidation{
		Static:  staticGroup,
		Runtime: runtimeGroup,
	}

	if loadErr != nil {
		status := "source_invalid"
		if meta.FileStatus == "missing" || meta.FileStatus == "unreadable" {
			status = "source_unavailable"
		}
		msg := meta.FileError
		if msg == "" {
			msg = diagnostic.Redact(loadErr.Error())
		}
		snap.Comparison = api.RuntimeConfigComparison{
			Status:           status,
			UnappliedChanges: false,
			ChangedSections:  []string{},
			Summary:          "Cannot compare against configuration source: " + msg,
		}
		return snap
	}

	changed := compareServiceConfigs(i.rawConfig, candidate, i.activeTokenDigest, i.hasActiveToken, i.activeWorkerTokenDigest, i.hasActiveWorkerToken)
	if len(changed) > 0 {
		snap.Comparison = api.RuntimeConfigComparison{
			Status:           "unapplied_changes",
			UnappliedChanges: true,
			ChangedSections:  changed,
			Summary:          fmt.Sprintf("%d configuration section(s) differ from the active running service; restart the service to apply changes.", len(changed)),
		}
	} else {
		snap.Comparison = api.RuntimeConfigComparison{
			Status:           "in_sync",
			UnappliedChanges: false,
			ChangedSections:  []string{},
			Summary:          "Active runtime configuration matches the current configuration source.",
		}
	}
	return snap
}

func (i *runtimeConfigInspector) buildStaticChecks(candidate serviceConfig, meta serviceConfigMeta, loadErr error) api.RuntimeConfigValidationGroup {
	checks := make([]api.RuntimeConfigValidationCheck, 0, 4)
	if loadErr != nil {
		checks = append(checks, api.RuntimeConfigValidationCheck{
			Name:    "config_source",
			Scope:   "static",
			Status:  "fail",
			Message: meta.FileError,
		})
	} else {
		msg := "Configuration source loaded."
		if meta.FileStatus == "missing_optional" {
			msg = "Optional default configuration file not present; using defaults and environment overrides."
		}
		checks = append(checks, api.RuntimeConfigValidationCheck{
			Name:    "config_source",
			Scope:   "static",
			Status:  "pass",
			Message: msg,
		})
	}

	if loadErr == nil {
		checks = append(checks, api.RuntimeConfigValidationCheck{
			Name:    "service_schema_and_policies",
			Scope:   "static",
			Status:  "pass",
			Message: "Service configuration schema, workspaces, executors, and profiles validated.",
		})
	}

	if loadErr == nil {
		if err := validateListenConfig(candidate.Addr, candidate.TLSCert, candidate.TLSKey); err != nil {
			checks = append(checks, api.RuntimeConfigValidationCheck{
				Name:    "listen_and_tls_pairing",
				Scope:   "static",
				Status:  "fail",
				Message: diagnostic.Redact(err.Error()),
			})
		} else {
			checks = append(checks, api.RuntimeConfigValidationCheck{
				Name:    "listen_and_tls_pairing",
				Scope:   "static",
				Status:  "pass",
				Message: "Coordinator listen address and TLS pairing are valid.",
			})
		}

		if candidate.MCP != nil {
			mcpErr := ""
			if strings.TrimSpace(candidate.MCP.Listen) == "" {
				mcpErr = "mcp.listen is required when mcp is configured"
			} else if (candidate.MCP.TLSCert == "") != (candidate.MCP.TLSKey == "") {
				mcpErr = "mcp.tlsCert and mcp.tlsKey must both be set when configuring MCP TLS"
			}
			if mcpErr != "" {
				checks = append(checks, api.RuntimeConfigValidationCheck{
					Name:    "mcp_listener_config",
					Scope:   "static",
					Status:  "fail",
					Message: mcpErr,
				})
			} else {
				checks = append(checks, api.RuntimeConfigValidationCheck{
					Name:    "mcp_listener_config",
					Scope:   "static",
					Status:  "pass",
					Message: "MCP listener configuration is valid.",
				})
			}
		}
	}

	allPass := true
	for _, c := range checks {
		if c.Status == "fail" {
			allPass = false
			break
		}
	}
	if allPass {
		return api.RuntimeConfigValidationGroup{
			Status:  "valid",
			Summary: "All static configuration checks passed.",
			Checks:  checks,
		}
	}
	return api.RuntimeConfigValidationGroup{
		Status:  "invalid",
		Summary: "One or more static configuration checks failed.",
		Checks:  checks,
	}
}

func (i *runtimeConfigInspector) buildRuntimeChecks(eff *api.RuntimeConfigEffective) api.RuntimeConfigValidationGroup {
	checks := make([]api.RuntimeConfigValidationCheck, 0, 5)
	if i.dataDir != "" {
		if info, err := os.Stat(i.dataDir); err == nil && info.IsDir() {
			checks = append(checks, api.RuntimeConfigValidationCheck{
				Name:    "runtime_dir",
				Scope:   "filesystem",
				Status:  "pass",
				Message: "Runtime directory is present.",
			})
		} else {
			checks = append(checks, api.RuntimeConfigValidationCheck{
				Name:    "runtime_dir",
				Scope:   "filesystem",
				Status:  "fail",
				Message: "Runtime directory is missing or inaccessible.",
			})
		}
	}
	if eff != nil {
		for _, dirCheck := range []struct {
			name string
			path string
		}{
			{"adapters_dir", eff.AdaptersDir},
			{"ui_dir", eff.UIDir},
		} {
			if dirCheck.path == "" {
				continue
			}
			if info, err := os.Stat(dirCheck.path); err == nil && info.IsDir() {
				checks = append(checks, api.RuntimeConfigValidationCheck{
					Name:    dirCheck.name,
					Scope:   "filesystem",
					Status:  "pass",
					Message: fmt.Sprintf("%s is accessible.", dirCheck.name),
				})
			} else {
				checks = append(checks, api.RuntimeConfigValidationCheck{
					Name:    dirCheck.name,
					Scope:   "filesystem",
					Status:  "fail",
					Message: fmt.Sprintf("%s is missing or inaccessible.", dirCheck.name),
				})
			}
		}
		if eff.Auth.TokenConfigured {
			checks = append(checks, api.RuntimeConfigValidationCheck{
				Name:    "operator_credentials",
				Scope:   "credentials",
				Status:  "pass",
				Message: "Operator control-plane credential is configured.",
			})
		} else {
			checks = append(checks, api.RuntimeConfigValidationCheck{
				Name:    "operator_credentials",
				Scope:   "credentials",
				Status:  "warn",
				Message: "No explicit operator bearer token configured; relying on local loopback access.",
			})
		}
	}

	if i.store != nil {
		workersList, err := i.store.ListWorkers(time.Time{})
		if err != nil {
			checks = append(checks, api.RuntimeConfigValidationCheck{
				Name:    "live_workers",
				Scope:   "workers",
				Status:  "unavailable",
				Message: "Unable to query registered workers.",
			})
		} else {
			connected := 0
			now := time.Now().UTC()
			for _, w := range workersList {
				if !w.LastSeen.IsZero() && now.Sub(w.LastSeen) <= 2*time.Minute {
					connected++
				}
			}
			if connected > 0 {
				checks = append(checks, api.RuntimeConfigValidationCheck{
					Name:    "live_workers",
					Scope:   "workers",
					Status:  "pass",
					Message: fmt.Sprintf("%d connected worker(s) observed.", connected),
				})
			} else if eff != nil && eff.WorkerCapacity != nil && *eff.WorkerCapacity == 0 {
				checks = append(checks, api.RuntimeConfigValidationCheck{
					Name:    "live_workers",
					Scope:   "workers",
					Status:  "warn",
					Message: "Worker capacity is 0 (draining); no connected workers observed.",
				})
			} else {
				checks = append(checks, api.RuntimeConfigValidationCheck{
					Name:    "live_workers",
					Scope:   "workers",
					Status:  "warn",
					Message: "No recently connected workers observed.",
				})
			}
		}
	}

	status := "ready"
	summary := "All runtime environment and worker checks passed."
	for _, c := range checks {
		if c.Status == "fail" || c.Status == "warn" || c.Status == "unavailable" {
			status = "degraded"
			summary = "One or more runtime environment or worker checks need attention."
			break
		}
	}
	return api.RuntimeConfigValidationGroup{
		Status:  status,
		Summary: summary,
		Checks:  checks,
	}
}

func projectEffectiveConfig(c serviceConfig, init runtimeConfigInit) api.RuntimeConfigEffective {
	attemptTimeout := "default"
	if c.AttemptTimeoutSeconds > 0 {
		attemptTimeout = fmt.Sprintf("%ds", c.AttemptTimeoutSeconds)
	}
	eff := api.RuntimeConfigEffective{
		Addr:                       init.Addr,
		RuntimeDir:                 c.RuntimeDir,
		AgentHome:                  c.AgentHome,
		AdaptersDir:                c.Adapters,
		UIDir:                      c.UI,
		Workspaces:                 projectWorkspaces(c.Workspaces),
		Capabilities:               nonNilStrings(c.Capabilities),
		WorkerCapacity:             &c.WorkerCapacity,
		AttemptTimeoutSeconds:      c.AttemptTimeoutSeconds,
		EffectiveAttemptTimeout:    attemptTimeout,
		ShutdownGracePeriodSeconds: copyFloatPtr(c.ShutdownGracePeriodSeconds),
		EffectiveShutdownGrace:     c.drainDeadline().String(),
		IsolationBackends:          nonNilStrings(c.IsolationBackends),
		Admission:                  projectAdmission(c.Admission),
		Executors:                  projectExecutors(c.Executors),
		EnvironmentProfiles:        projectEnvironmentProfiles(c.EnvironmentProfiles),
		ProtectedProfiles: api.RuntimeConfigProtectedProfilesSummary{
			Configured: len(c.ProtectedProfiles) > 0,
			Count:      len(c.ProtectedProfiles),
			Redacted:   true,
		},
		WorkerEnv: api.RuntimeConfigWorkerEnvSummary{
			Configured: len(c.WorkerEnv) > 0,
			Keys:       sortedMapKeys(c.WorkerEnv),
		},
		Auth: api.RuntimeConfigAuthSummary{
			TokenConfigured:       init.AuthToken != "",
			TokenSource:           init.TokenSource,
			TokenFileConfigured:   c.TokenFile != "",
			WorkerTokenConfigured: init.WorkerToken != "",
			ScopedGrantsCount:     init.GrantsCount,
			TLSEnabled:            init.TLSCert != "" && init.TLSKey != "",
			TLSCertConfigured:     init.TLSCert != "",
			TLSKeyConfigured:      init.TLSKey != "",
		},
		MCP: projectMCP(c.MCP),
	}
	return eff
}

func projectStandaloneEffectiveConfig(init runtimeConfigInit) api.RuntimeConfigEffective {
	return api.RuntimeConfigEffective{
		Addr:                    init.Addr,
		RuntimeDir:              init.DataDir,
		Workspaces:              projectWorkspaces(init.Workspaces),
		Capabilities:            []string{},
		EffectiveAttemptTimeout: "default",
		EffectiveShutdownGrace:  defaultShutdownGracePeriod.String(),
		IsolationBackends:       []string{},
		Admission:               api.RuntimeConfigAdmissionSummary{},
		Executors:               []api.RuntimeConfigExecutorSummary{},
		EnvironmentProfiles:     []api.RuntimeConfigEnvironmentProfileSummary{},
		ProtectedProfiles:       api.RuntimeConfigProtectedProfilesSummary{Redacted: true},
		WorkerEnv:               api.RuntimeConfigWorkerEnvSummary{Keys: []string{}},
		Auth: api.RuntimeConfigAuthSummary{
			TokenConfigured:       init.AuthToken != "",
			TokenSource:           init.TokenSource,
			WorkerTokenConfigured: init.WorkerToken != "",
			ScopedGrantsCount:     init.GrantsCount,
			TLSEnabled:            init.TLSCert != "" && init.TLSKey != "",
			TLSCertConfigured:     init.TLSCert != "",
			TLSKeyConfigured:      init.TLSKey != "",
		},
		MCP: api.RuntimeConfigMCPSummary{},
	}
}

func projectWorkspaces(reg workers.WorkspaceRegistry) []api.RuntimeConfigWorkspaceSummary {
	if len(reg) == 0 {
		return []api.RuntimeConfigWorkspaceSummary{}
	}
	ids := make([]string, 0, len(reg))
	for id := range reg {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	out := make([]api.RuntimeConfigWorkspaceSummary, 0, len(ids))
	for _, id := range ids {
		b := reg[id]
		out = append(out, api.RuntimeConfigWorkspaceSummary{
			WorkspaceID:      id,
			WorkerID:         b.WorkerID,
			Path:             b.Path,
			Aliases:          append([]string(nil), b.Aliases...),
			DigestConfigured: b.Digest != "",
			Digest:           b.Digest,
		})
	}
	return out
}

func projectAdmission(a state.AdmissionConfig) api.RuntimeConfigAdmissionSummary {
	configured := a.GlobalCap > 0 || a.PerRunCap > 0 || len(a.ExecutorCaps) > 0 || len(a.KeyCaps) > 0 || len(a.ProviderCaps) > 0 || len(a.ProviderRates) > 0 || len(a.Executors) > 0
	return api.RuntimeConfigAdmissionSummary{
		Configured:    configured,
		GlobalCap:     a.GlobalCap,
		PerRunCap:     a.PerRunCap,
		ExecutorCaps:  a.ExecutorCaps,
		KeyCaps:       a.KeyCaps,
		ProviderCaps:  a.ProviderCaps,
		ProviderRates: a.ProviderRates,
		Executors:     a.Executors,
	}
}

func projectExecutors(execs map[string]workers.ExecutorConfig) []api.RuntimeConfigExecutorSummary {
	if len(execs) == 0 {
		return []api.RuntimeConfigExecutorSummary{}
	}
	names := make([]string, 0, len(execs))
	for name := range execs {
		names = append(names, name)
	}
	sort.Strings(names)
	out := make([]api.RuntimeConfigExecutorSummary, 0, len(names))
	for _, name := range names {
		ex := execs[name]
		item := api.RuntimeConfigExecutorSummary{
			Name:                  name,
			TimeoutSeconds:        ex.TimeoutSeconds,
			ExecutablePath:        ex.ExecutablePath,
			ExecutableSHA256:      ex.ExecutableSHA256,
			SessionConfigRevision: ex.SessionConfigRevision,
			EnvKeys:               sortedMapKeys(ex.Env),
			SecretHandles:         sortedMapKeys(ex.SecretEnv),
		}
		if ex.Allow != nil {
			v := *ex.Allow
			item.Allow = &v
		}
		if ex.Authorization != nil {
			item.AuthorizationMode = ex.Authorization.Mode
			ww := ex.Authorization.WorkspaceWrite
			item.WorkspaceWrite = &ww
			item.Network = ex.Authorization.Network
			item.Isolation = ex.Authorization.Isolation
		}
		out = append(out, item)
	}
	return out
}

func projectEnvironmentProfiles(profiles map[string]environments.RuntimeProfile) []api.RuntimeConfigEnvironmentProfileSummary {
	if len(profiles) == 0 {
		return []api.RuntimeConfigEnvironmentProfileSummary{}
	}
	names := make([]string, 0, len(profiles))
	for name := range profiles {
		names = append(names, name)
	}
	sort.Strings(names)
	out := make([]api.RuntimeConfigEnvironmentProfileSummary, 0, len(names))
	for _, name := range names {
		p := profiles[name].Normalized()
		networkMode := "coordinator_only"
		if p.Network.AllowAllEgress {
			networkMode = "allow_all_egress"
		} else if len(p.Network.AllowedHosts) > 0 {
			networkMode = "restricted_hosts"
		}
		out = append(out, api.RuntimeConfigEnvironmentProfileSummary{
			Name:                   name,
			Runtime:                p.Runtime,
			BaseWorkload:           p.BaseWorkload,
			Kits:                   append([]string(nil), p.Kits...),
			AllowedCapabilities:    append([]string(nil), p.AllowedCapabilities...),
			IsolationBackends:      append([]string(nil), p.IsolationBackends...),
			SupervisorIsolation:    p.SupervisorIsolation,
			NetworkMode:            networkMode,
			ProviderCredentialKeys: sortedMapKeys(p.ProviderCredentials),
			WorkerEnvKeys:          sortedMapKeys(p.WorkerEnv),
		})
	}
	return out
}

func projectMCP(mcp *serviceMCPConfig) api.RuntimeConfigMCPSummary {
	if mcp == nil {
		return api.RuntimeConfigMCPSummary{Configured: false}
	}
	return api.RuntimeConfigMCPSummary{
		Configured:          true,
		Listen:              mcp.Listen,
		TLSEnabled:          mcp.TLSCert != "" && mcp.TLSKey != "",
		TokenFileConfigured: mcp.TokenFile != "",
		AllowOrigins:        append([]string(nil), mcp.AllowOrigins...),
	}
}

func compareServiceConfigs(active, candidate serviceConfig, activeTokenDigest [32]byte, hasActiveToken bool, activeWorkerTokenDigest [32]byte, hasActiveWorkerToken bool) []string {
	changed := make([]string, 0)
	if active.Addr != candidate.Addr {
		changed = append(changed, "addr")
	}
	if active.RuntimeDir != candidate.RuntimeDir {
		changed = append(changed, "runtimeDir")
	}
	if active.AgentHome != candidate.AgentHome {
		changed = append(changed, "agentHome")
	}
	if active.Adapters != candidate.Adapters {
		changed = append(changed, "adaptersDir")
	}
	if active.UI != candidate.UI {
		changed = append(changed, "uiDir")
	}
	if !jsonEqual(active.Workspaces, candidate.Workspaces) {
		changed = append(changed, "workspaces")
	}
	if !reflect.DeepEqual(nonNilStrings(active.Capabilities), nonNilStrings(candidate.Capabilities)) {
		changed = append(changed, "capabilities")
	}
	if active.WorkerCapacity != candidate.WorkerCapacity {
		changed = append(changed, "workerCapacity")
	}
	if active.AttemptTimeoutSeconds != candidate.AttemptTimeoutSeconds {
		changed = append(changed, "attemptTimeoutSeconds")
	}
	if !equalFloatPtr(active.ShutdownGracePeriodSeconds, candidate.ShutdownGracePeriodSeconds) {
		changed = append(changed, "shutdownGracePeriodSeconds")
	}
	if !reflect.DeepEqual(nonNilStrings(active.IsolationBackends), nonNilStrings(candidate.IsolationBackends)) {
		changed = append(changed, "isolationBackends")
	}
	if !jsonEqual(active.Admission, candidate.Admission) {
		changed = append(changed, "admission")
	}
	if !jsonEqual(active.Executors, candidate.Executors) {
		changed = append(changed, "executors")
	}
	if !jsonEqual(active.EnvironmentProfiles, candidate.EnvironmentProfiles) {
		changed = append(changed, "environmentProfiles")
	}
	if !jsonEqual(active.ProtectedProfiles, candidate.ProtectedProfiles) {
		changed = append(changed, "protectedProfiles")
	}
	if !jsonEqual(active.WorkerEnv, candidate.WorkerEnv) {
		changed = append(changed, "workerEnv")
	}
	if !jsonEqual(active.MCP, candidate.MCP) {
		changed = append(changed, "mcp")
	}
	if active.TLSCert != candidate.TLSCert || active.TLSKey != candidate.TLSKey {
		changed = append(changed, "tls")
	}
	if authChanged(active, candidate, activeTokenDigest, hasActiveToken, activeWorkerTokenDigest, hasActiveWorkerToken) {
		changed = append(changed, "auth")
	}
	sort.Strings(changed)
	return changed
}

func authChanged(active, candidate serviceConfig, activeTokenDigest [32]byte, hasActiveToken bool, activeWorkerTokenDigest [32]byte, hasActiveWorkerToken bool) bool {
	// Compare resolved credentials (env, then literal, then token-file
	// contents) exactly as startup resolves them, so token-file rotation is
	// detected and tokenFile setups do not false-positive on source shape.
	if envTok := loadToken("", ""); envTok != "" {
		if !hasActiveToken || sha256.Sum256([]byte(envTok)) != activeTokenDigest {
			return true
		}
	} else if resolved := readConfiguredAuthToken(candidate.configPath); resolved != "" {
		if !hasActiveToken || sha256.Sum256([]byte(resolved)) != activeTokenDigest {
			return true
		}
	} else if active.TokenFile != candidate.TokenFile || active.Token != candidate.Token {
		return true
	} else if candidate.TokenFile != "" && hasActiveToken {
		// A configured token file that no longer resolves (deleted or
		// emptied) changes the credential a restart would load.
		return true
	}
	if envWorkerTok := strings.TrimSpace(os.Getenv("MUXLIO_WORKER_TOKEN")); envWorkerTok != "" {
		if !hasActiveWorkerToken || sha256.Sum256([]byte(envWorkerTok)) != activeWorkerTokenDigest {
			return true
		}
	} else if resolved := readConfiguredWorkerToken(candidate.configPath); resolved != "" {
		if !hasActiveWorkerToken || sha256.Sum256([]byte(resolved)) != activeWorkerTokenDigest {
			return true
		}
	} else {
		// The worker credential is not a serviceConfig field; compare the
		// configured sources in the raw files. A source that was resolvable
		// at startup (hasActiveWorkerToken) but no longer resolves, or a
		// source that appears/disappears/changes, is a change. The same
		// source unresolved at both ends means the active token was
		// generated at startup and the file is unchanged: not evidence.
		candSrc, candOK := configuredWorkerTokenSource(candidate.configPath)
		actSrc, actOK := configuredWorkerTokenSource(active.configPath)
		switch {
		case candOK && actOK && candSrc == actSrc && !hasActiveWorkerToken:
			// unchanged, never persisted
		case candOK != actOK || candSrc != actSrc:
			return true
		case candOK && hasActiveWorkerToken:
			return true
		}
	}
	return false
}

// configuredWorkerTokenSource reports the worker credential source named in
// the raw config file ("workerToken:<value>" or "workerTokenFile:<path>").
func configuredWorkerTokenSource(configPath string) (string, bool) {
	if configPath == "" {
		return "", false
	}
	raw, err := os.ReadFile(configPath)
	if err != nil {
		return "", false
	}
	var top map[string]json.RawMessage
	if json.Unmarshal(raw, &top) != nil {
		return "", false
	}
	for _, key := range []string{"workerToken", "workerTokenFile"} {
		v, ok := top[key]
		if !ok {
			continue
		}
		var s string
		if json.Unmarshal(v, &s) == nil && strings.TrimSpace(s) != "" {
			return key + ":" + s, true
		}
	}
	return "", false
}

func detectStandaloneEnvOverrides() []api.RuntimeConfigEnvOverride {
	out := []api.RuntimeConfigEnvOverride{}
	for _, item := range []struct {
		envVar string
		field  string
	}{
		{"MUXLIO_HOME", "runtimeDir"},
		{"MUXLIO_WORKSPACE", "workspaces"},
		{"MUXLIO_ADAPTERS", "adaptersDir"},
		{"MUXLIO_UI", "uiDir"},
		{"MUXLIO_TLS_CERT", "tls"},
		{"MUXLIO_TLS_KEY", "tls"},
		{"MUXLIO_TOKEN", "auth.token"},
		{"MUXLIO_WORKER_TOKEN", "auth.workerToken"},
	} {
		if os.Getenv(item.envVar) != "" {
			out = append(out, api.RuntimeConfigEnvOverride{
				EnvVar:  item.envVar,
				Field:   item.field,
				Applied: true,
			})
		}
	}
	return out
}

func standaloneFieldProvenance(eff api.RuntimeConfigEffective) map[string]string {
	prov := map[string]string{
		"addr":       "flag_or_default",
		"runtimeDir": "flag_or_default",
	}
	if os.Getenv("MUXLIO_HOME") != "" {
		prov["runtimeDir"] = "env:MUXLIO_HOME"
	}
	if os.Getenv("MUXLIO_WORKSPACE") != "" {
		prov["workspaces"] = "env:MUXLIO_WORKSPACE"
	}
	if os.Getenv("MUXLIO_ADAPTERS") != "" {
		prov["adaptersDir"] = "env:MUXLIO_ADAPTERS"
	}
	if os.Getenv("MUXLIO_UI") != "" {
		prov["uiDir"] = "env:MUXLIO_UI"
	}
	if os.Getenv("MUXLIO_TLS_CERT") != "" || os.Getenv("MUXLIO_TLS_KEY") != "" {
		prov["tls"] = "env:MUXLIO_TLS"
	}
	if os.Getenv("MUXLIO_TOKEN") != "" {
		prov["token"] = "env:MUXLIO_TOKEN"
	}
	return prov
}

func jsonEqual(a, b any) bool {
	ab, errA := json.Marshal(a)
	bb, errB := json.Marshal(b)
	if errA != nil || errB != nil {
		return reflect.DeepEqual(a, b)
	}
	return bytes.Equal(ab, bb)
}

func cloneServiceConfig(c serviceConfig) serviceConfig {
	raw, err := json.Marshal(c)
	if err != nil {
		return c
	}
	var copyCfg serviceConfig
	if json.Unmarshal(raw, &copyCfg) != nil {
		return c
	}
	copyCfg.configPath = c.configPath
	copyCfg.meta = c.meta
	return copyCfg
}

func nonNilStrings(in []string) []string {
	if in == nil {
		return []string{}
	}
	return append([]string(nil), in...)
}

func copyFloatPtr(v *float64) *float64 {
	if v == nil {
		return nil
	}
	cp := *v
	return &cp
}

func equalFloatPtr(a, b *float64) bool {
	if a == nil && b == nil {
		return true
	}
	if a == nil || b == nil {
		return false
	}
	return *a == *b
}

func sortedMapKeys[V any](m map[string]V) []string {
	if len(m) == 0 {
		return []string{}
	}
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}
