package environments

import (
	"encoding/json"
	"fmt"
	"net/url"
	"strings"

	"github.com/muxlio/muxlio-core/internal/state"
	"github.com/muxlio/muxlio-core/internal/workers"
)

// AuthMatrixEntry documents verified support for a provider authentication flow
// inside Docker Sandbox (`sbx`) managed environments (F09).
type AuthMatrixEntry struct {
	Executor   string `json:"executor"`
	Provider   string `json:"provider"`
	Mode       string `json:"mode"`
	Supported  bool   `json:"supported"`
	SetupCmd   string `json:"setupCommand,omitempty"`
	Limitation string `json:"limitation,omitempty"`
	Fallback   string `json:"fallback,omitempty"`
}

// SupportedAuthMatrix lists authentication modes for local provisioning.
func SupportedAuthMatrix() []AuthMatrixEntry {
	return []AuthMatrixEntry{
		{
			Executor:   "agent/codex",
			Provider:   "openai",
			Mode:       AuthModeProxyAPIKey,
			Supported:  true,
			SetupCmd:   "sbx secret set openai",
			Limitation: "Real key stays in host Docker proxy; worker receives OPENAI_API_KEY=proxy-managed placeholder.",
		},
		{
			Executor:   "agent/codex",
			Provider:   "openai",
			Mode:       AuthModeOAuth,
			Supported:  false,
			Limitation: "Headless OAuth across newly created sandboxes has not been verified.",
			Fallback:   "Use proxy-api-key or a manually registered worker.",
		},
		{
			Executor:   "agent/claude",
			Provider:   "anthropic",
			Mode:       AuthModeProxyAPIKey,
			Supported:  true,
			SetupCmd:   "sbx secret set anthropic",
			Limitation: "Real key stays in host Docker proxy; worker receives ANTHROPIC_API_KEY=proxy-managed placeholder.",
		},
		{
			Executor:   "agent/claude",
			Provider:   "anthropic",
			Mode:       AuthModeOAuth,
			Supported:  false,
			Limitation: "Interactive Claude subscription login cannot be non-interactively provisioned across fresh sandboxes without insecure host credential-file copying.",
			Fallback:   "Use proxy-api-key (sbx secret set anthropic) or run agent/claude on a manually registered worker.",
		},
		{
			Executor:   "agent/cursor",
			Provider:   "cursor",
			Mode:       AuthModeProxyAPIKey,
			Supported:  true,
			SetupCmd:   "sbx secret set cursor",
			Limitation: "Requires sbx/cursor-mixin and CURSOR_API_KEY=proxy-managed.",
		},
	}
}

// PreparationPlan contains reproducible operator commands and non-secret worker
// configuration generated from a validated RuntimeProfile (F09).
type PreparationPlan struct {
	ProfileName       string            `json:"profileName"`
	ProfileRevision   string            `json:"profileRevision"`
	HostSecretCmds    []string          `json:"hostSecretCommands"`
	CreatePreviewCmd  string            `json:"createPreviewCommand"`
	NetworkPolicyCmds []string          `json:"networkPolicyCommands"`
	WorkerConfigJSON  json.RawMessage   `json:"workerConfig"`
	Limitations       []string          `json:"limitations"`
	AuthMatrix        []AuthMatrixEntry `json:"authMatrix"`
}

// BuildPreparationPlan validates p and produces reproducible, secret-free setup
// commands and worker executor configuration for Docker Sandbox (`sbx`).
func BuildPreparationPlan(name string, p RuntimeProfile) (PreparationPlan, error) {
	if err := p.Validate(name); err != nil {
		return PreparationPlan{}, err
	}
	n := p.Normalized()
	revision := n.Revision()

	var secretCmds []string
	seenSecretCmd := map[string]bool{}

	executorCfgs := make(map[string]workers.ExecutorConfig)
	for _, capName := range n.AllowedCapabilities {
		allow := true
		cfg := workers.ExecutorConfig{Allow: &allow, Authorization: n.ExecutorAuthorization[capName], SessionConfigRevision: revision}
		if binding, ok := n.ProviderCredentials[capName]; ok {
			prov := strings.ToLower(strings.TrimSpace(binding.Provider))
			var cmd string
			if binding.Mode == AuthModeOAuth {
				cmd = fmt.Sprintf("sbx secret set %s --oauth", prov)
			} else {
				cmd = fmt.Sprintf("sbx secret set %s", prov)
			}
			if !seenSecretCmd[cmd] {
				seenSecretCmd[cmd] = true
				secretCmds = append(secretCmds, cmd)
			}
			if len(binding.PlaceholderEnv) > 0 {
				cfg.Env = make(map[string]string, len(binding.PlaceholderEnv))
				for ek, ev := range binding.PlaceholderEnv {
					cfg.Env[ek] = ev
				}
			} else if binding.Mode == AuthModeProxyAPIKey {
				switch prov {
				case "anthropic":
					cfg.Env = map[string]string{"ANTHROPIC_API_KEY": "proxy-managed"}
				case "openai":
					cfg.Env = map[string]string{"OPENAI_API_KEY": "proxy-managed"}
				case "cursor":
					cfg.Env = map[string]string{"CURSOR_API_KEY": "proxy-managed", "CURSOR_AGENT": "/usr/local/bin/cursor-agent"}
				}
			}
		}
		executorCfgs[capName] = cfg
	}

	createParts := []string{"sbx", "create", "--name", "muxlio-verify-" + name, n.BaseWorkload}
	for _, kit := range n.kitReferences() {
		createParts = append(createParts, "--kit", kit)
	}

	var netCmds []string
	if u, err := url.Parse(n.Network.CoordinatorEndpoint); err == nil && u.Host != "" {
		hostPort := u.Host
		if strings.HasPrefix(hostPort, "host.docker.internal:") {
			hostPort = "localhost:" + strings.TrimPrefix(hostPort, "host.docker.internal:")
		}
		netCmds = append(netCmds, fmt.Sprintf("sbx policy allow network --sandbox muxlio-verify-%s %s", name, hostPort))
	}
	for _, h := range n.Network.AllowedHosts {
		netCmds = append(netCmds, fmt.Sprintf("sbx policy allow network --sandbox muxlio-verify-%s %s", name, h))
	}

	workerDoc := map[string]any{
		"capabilities": n.AllowedCapabilities,
		"executors":    executorCfgs,
	}
	if len(n.IsolationBackends) > 0 {
		workerDoc["isolationBackends"] = n.IsolationBackends
	}
	if len(n.WorkerEnv) > 0 {
		workerDoc["workerEnv"] = n.WorkerEnv
	}
	rawWorkerCfg, _ := json.MarshalIndent(workerDoc, "", "  ")

	limitations := []string{
		"Outer Docker Sandbox (sbx) containment does not satisfy inner per-attempt isolation.mode=required unless isolationBackends is configured and advertised inside the sandbox.",
		"Managed sandboxes enroll via single-use F07 worker bootstrap credentials; cluster workerToken and admin token are never injected.",
		"Host home directories (~/.claude, ~/.codex, ~/.cursor) are never mounted or copied into sandboxes.",
	}
	if n.SupervisorIsolation == state.SupervisorIsolationTrustedSandboxOnly {
		limitations = append(limitations, "supervisorIsolation=trusted-sandbox-only shares UID inside the sandbox VM; steps requiring separate-UID supervisor isolation will be rejected at preflight/dispatch.")
	}

	return PreparationPlan{
		ProfileName:       name,
		ProfileRevision:   revision,
		HostSecretCmds:    secretCmds,
		CreatePreviewCmd:  strings.Join(createParts, " "),
		NetworkPolicyCmds: netCmds,
		WorkerConfigJSON:  rawWorkerCfg,
		Limitations:       limitations,
		AuthMatrix:        SupportedAuthMatrix(),
	}, nil
}
