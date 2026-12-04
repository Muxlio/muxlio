package environments

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"path/filepath"
	"slices"
	"sort"
	"strings"

	"github.com/muxlio/muxlio-adapters/contract"
	"github.com/muxlio/muxlio-core/internal/state"
	"github.com/muxlio/muxlio-core/internal/workers"
)

const (
	RuntimeDockerSandbox = "docker-sandbox"

	AuthModeProxyAPIKey = "proxy-api-key"
	AuthModeOAuth       = "oauth"

	SourceModeEmpty    = "empty"
	SourceModeSnapshot = "snapshot"
	SourceModeClone    = "clone"

	RetentionDestroy   = "destroy"
	RetentionOnFailure = "on-failure"
)

var (
	ErrInvalidRuntimeProfile = errors.New("invalid managed environment runtime profile")
	ErrEnvironmentQuota      = errors.New("managed environment concurrency quota exceeded")
	ErrForeignSandbox        = errors.New("refusing to adopt or destroy unowned foreign sandbox resource")
)

// ProviderCredentialBinding binds an operator-managed Docker Sandbox secret
// identity to an agent executor without exposing raw secret material to plans
// or copying host login directories.
type ProviderCredentialBinding struct {
	// Provider names the sbx secret slot (e.g. "anthropic", "openai", "cursor").
	Provider string `json:"provider"`
	// Mode is "proxy-api-key" (supported for anthropic/openai/cursor/generic)
	// or "oauth" for backends that can verify headless authentication.
	Mode string `json:"mode"`
	// PlaceholderEnv maps adapter env var names to non-secret placeholders
	// (e.g. {"ANTHROPIC_API_KEY": "proxy-managed"}). Literal secrets are rejected.
	PlaceholderEnv map[string]string `json:"placeholderEnv,omitempty"`
}

// EnvironmentNetworkPolicy configures coordinator reachability and outbound proxy rules.
type EnvironmentNetworkPolicy struct {
	CoordinatorEndpoint string   `json:"coordinatorEndpoint"`
	AllowedHosts        []string `json:"allowedHosts,omitempty"`
	AllowAllEgress      bool     `json:"allowAllEgress,omitempty"`
}

// SourceMaterializationRule constrains how workspaces are materialized inside
// a managed environment without exposing arbitrary host mounts.
type SourceMaterializationRule struct {
	DefaultMode   string   `json:"defaultMode,omitempty"`   // "empty", "snapshot", or "clone"
	AllowedModes  []string `json:"allowedModes,omitempty"`  // defaults to [defaultMode]
	WorkspaceRoot string   `json:"workspaceRoot,omitempty"` // absolute sandbox path, default "/workspace"
	HostMounts    []string `json:"hostMounts,omitempty"`    // must remain empty; host home/opaque mounts forbidden
}

// EnvironmentLimits bounds concurrent environments, run lifetime, and failure retention.
type EnvironmentLimits struct {
	MaxConcurrent                int    `json:"maxConcurrent,omitempty"`
	MaxLifetimeSeconds           int    `json:"maxLifetimeSeconds,omitempty"`
	RetentionPolicy              string `json:"retentionPolicy,omitempty"` // "destroy" or "on-failure"
	OnFailureTTLSeconds          int    `json:"onFailureTtlSeconds,omitempty"`
	ArtifactTransferGraceSeconds int    `json:"artifactTransferGraceSeconds,omitempty"`
}

// RuntimeProfile is an operator-owned reusable sandbox configuration (F09/F10/F11).
type RuntimeProfile struct {
	Runtime               string                                   `json:"runtime"`
	BaseWorkload          string                                   `json:"baseWorkload"`
	Kits                  []string                                 `json:"kits,omitempty"`
	MuxlioKitPath         string                                   `json:"muxlioKitPath,omitempty"`
	AllowedCapabilities   []string                                 `json:"allowedCapabilities"`
	ExecutorAuthorization map[string]*contract.AuthorizationPolicy `json:"executorAuthorization,omitempty"`
	RunnerVersions        map[string]string                        `json:"runnerVersions,omitempty"`
	ProviderCredentials   map[string]ProviderCredentialBinding     `json:"providerCredentials,omitempty"`
	WorkerEnv             map[string]string                        `json:"workerEnv,omitempty"`
	Network               EnvironmentNetworkPolicy                 `json:"network"`
	IsolationBackends     []string                                 `json:"isolationBackends,omitempty"`
	SupervisorIsolation   string                                   `json:"supervisorIsolation,omitempty"`
	SourceMaterialization SourceMaterializationRule                `json:"sourceMaterialization,omitempty"`
	Limits                EnvironmentLimits                        `json:"limits,omitempty"`
}

func looksLikeForbiddenHostStatePath(p string) bool {
	clean := strings.TrimSpace(p)
	if clean == "" {
		return false
	}
	lower := strings.ToLower(clean)
	if strings.HasPrefix(lower, "~") ||
		strings.Contains(lower, "/.claude") ||
		strings.Contains(lower, "/.codex") ||
		strings.Contains(lower, "/.cursor") ||
		strings.Contains(lower, "/.config/claude") ||
		strings.Contains(lower, "/.ssh") ||
		strings.Contains(lower, "/.aws") {
		return true
	}
	return false
}

func looksLikeLiteralSecretValue(val string) bool {
	v := strings.TrimSpace(val)
	if v == "" || v == "proxy-managed" {
		return false
	}
	lower := strings.ToLower(v)
	for _, prefix := range []string{"sk-", "sk_live_", "ant-", "ghp_", "github_pat_", "xoxb-", "eyj"} {
		if strings.HasPrefix(lower, prefix) {
			return true
		}
	}
	return false
}

// Normalized returns a deterministic canonical copy of RuntimeProfile with defaults applied.
func (p RuntimeProfile) Normalized() RuntimeProfile {
	out := p
	out.Runtime = strings.TrimSpace(out.Runtime)
	if out.Runtime == "" {
		out.Runtime = RuntimeDockerSandbox
	}
	out.BaseWorkload = strings.TrimSpace(out.BaseWorkload)
	out.MuxlioKitPath = strings.TrimSpace(out.MuxlioKitPath)

	dedup := func(items []string) []string {
		seen := map[string]bool{}
		var res []string
		for _, item := range items {
			item = strings.TrimSpace(item)
			if item != "" && !seen[item] {
				seen[item] = true
				res = append(res, item)
			}
		}
		sort.Strings(res)
		return res
	}
	out.Kits = dedup(out.Kits)
	out.AllowedCapabilities = dedup(out.AllowedCapabilities)
	out.IsolationBackends = dedup(out.IsolationBackends)
	out.Network.CoordinatorEndpoint = strings.TrimSpace(out.Network.CoordinatorEndpoint)
	out.Network.AllowedHosts = dedup(out.Network.AllowedHosts)

	if out.SupervisorIsolation == "" {
		out.SupervisorIsolation = state.SupervisorIsolationTrustedSandboxOnly
	}
	if out.SourceMaterialization.DefaultMode == "" {
		out.SourceMaterialization.DefaultMode = SourceModeEmpty
	}
	if len(out.SourceMaterialization.AllowedModes) == 0 {
		out.SourceMaterialization.AllowedModes = []string{SourceModeEmpty, SourceModeSnapshot, SourceModeClone}
	} else {
		out.SourceMaterialization.AllowedModes = dedup(out.SourceMaterialization.AllowedModes)
	}
	if out.SourceMaterialization.WorkspaceRoot == "" {
		out.SourceMaterialization.WorkspaceRoot = "/workspace"
	}
	if out.Limits.MaxConcurrent == 0 {
		out.Limits.MaxConcurrent = 4
	}
	if out.Limits.MaxLifetimeSeconds == 0 {
		out.Limits.MaxLifetimeSeconds = 3600
	}
	if out.Limits.RetentionPolicy == "" {
		out.Limits.RetentionPolicy = RetentionDestroy
	}
	if out.Limits.RetentionPolicy == RetentionOnFailure && out.Limits.OnFailureTTLSeconds == 0 {
		out.Limits.OnFailureTTLSeconds = 1800
	}
	if out.Limits.ArtifactTransferGraceSeconds == 0 {
		out.Limits.ArtifactTransferGraceSeconds = 30
	}
	return out
}

// Validate enforces F09 runtime reuse, authentication matrix, isolation boundary,
// and host-credential-isolation invariants.
func (p RuntimeProfile) Validate(name string) error {
	if strings.TrimSpace(name) == "" {
		return fmt.Errorf("%w: profile name is required", ErrInvalidRuntimeProfile)
	}
	n := p.Normalized()
	if n.Runtime != RuntimeDockerSandbox {
		return fmt.Errorf("%w: profile %q uses unsupported runtime %q (only %q is supported)", ErrInvalidRuntimeProfile, name, n.Runtime, RuntimeDockerSandbox)
	}
	if n.BaseWorkload == "" {
		return fmt.Errorf("%w: profile %q requires baseWorkload (e.g. sbx/shell kit or pinned digest)", ErrInvalidRuntimeProfile, name)
	}
	if looksLikeForbiddenHostStatePath(n.MuxlioKitPath) {
		return fmt.Errorf("%w: profile %q muxlioKitPath %q must not reference host home or provider login state", ErrInvalidRuntimeProfile, name, n.MuxlioKitPath)
	}
	if len(n.AllowedCapabilities) == 0 {
		return fmt.Errorf("%w: profile %q must declare at least one allowedCapabilities entry", ErrInvalidRuntimeProfile, name)
	}
	for _, capName := range n.AllowedCapabilities {
		if workers.IsAnyAgent(capName) {
			return fmt.Errorf("%w: profile %q allowedCapabilities must name concrete executors, not %q", ErrInvalidRuntimeProfile, name, capName)
		}
		if strings.HasPrefix(capName, "protected/") {
			return fmt.Errorf("%w: profile %q cannot grant protected executor %q inside a sandbox worker", ErrInvalidRuntimeProfile, name, capName)
		}
	}
	for capability, policy := range n.ExecutorAuthorization {
		if !slices.Contains(n.AllowedCapabilities, capability) || policy == nil {
			return fmt.Errorf("%w: profile %q authorization must name an allowed executor", ErrInvalidRuntimeProfile, name)
		}
		if err := policy.Validate(); err != nil {
			return fmt.Errorf("%w: profile %q executor %q: %v", ErrInvalidRuntimeProfile, name, capability, err)
		}
	}

	if err := workers.ValidateWorkerEnv(n.WorkerEnv); err != nil {
		return fmt.Errorf("%w: profile %q workerEnv: %v", ErrInvalidRuntimeProfile, name, err)
	}
	for k, v := range n.WorkerEnv {
		if looksLikeLiteralSecretValue(v) {
			return fmt.Errorf("%w: profile %q workerEnv[%q] contains a literal secret; use sbx secret + proxy-managed placeholders", ErrInvalidRuntimeProfile, name, k)
		}
	}

	// Validate coordinator endpoint & network policy.
	if n.Network.CoordinatorEndpoint == "" {
		return fmt.Errorf("%w: profile %q requires network.coordinatorEndpoint", ErrInvalidRuntimeProfile, name)
	}
	u, err := url.Parse(n.Network.CoordinatorEndpoint)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" || u.User != nil {
		return fmt.Errorf("%w: profile %q has invalid network.coordinatorEndpoint %q", ErrInvalidRuntimeProfile, name, n.Network.CoordinatorEndpoint)
	}

	// Validate supervisor isolation mode (F07 + F09).
	switch n.SupervisorIsolation {
	case state.SupervisorIsolationEnforced, state.SupervisorIsolationTrustedSandboxOnly:
	default:
		return fmt.Errorf("%w: profile %q has unsupported supervisorIsolation %q", ErrInvalidRuntimeProfile, name, n.SupervisorIsolation)
	}

	// Validate source materialization rules: never mount host home or arbitrary host mounts!
	if len(n.SourceMaterialization.HostMounts) > 0 {
		return fmt.Errorf("%w: profile %q must not declare hostMounts; use authorized snapshot, clone, or empty source materialization", ErrInvalidRuntimeProfile, name)
	}
	if !filepath.IsAbs(n.SourceMaterialization.WorkspaceRoot) || looksLikeForbiddenHostStatePath(n.SourceMaterialization.WorkspaceRoot) {
		return fmt.Errorf("%w: profile %q has invalid workspaceRoot %q", ErrInvalidRuntimeProfile, name, n.SourceMaterialization.WorkspaceRoot)
	}
	validMode := func(m string) bool {
		return m == SourceModeEmpty || m == SourceModeSnapshot || m == SourceModeClone
	}
	if !validMode(n.SourceMaterialization.DefaultMode) {
		return fmt.Errorf("%w: profile %q has invalid default source mode %q", ErrInvalidRuntimeProfile, name, n.SourceMaterialization.DefaultMode)
	}
	defaultAllowed := false
	for _, m := range n.SourceMaterialization.AllowedModes {
		if !validMode(m) {
			return fmt.Errorf("%w: profile %q has invalid allowed source mode %q", ErrInvalidRuntimeProfile, name, m)
		}
		if m == n.SourceMaterialization.DefaultMode {
			defaultAllowed = true
		}
	}
	if !defaultAllowed {
		return fmt.Errorf("%w: profile %q defaultMode %q must be included in allowedModes", ErrInvalidRuntimeProfile, name, n.SourceMaterialization.DefaultMode)
	}

	// Validate provider authentication matrix (F09).
	for execCap, binding := range n.ProviderCredentials {
		prov := strings.ToLower(strings.TrimSpace(binding.Provider))
		mode := strings.TrimSpace(binding.Mode)
		if prov == "" {
			return fmt.Errorf("%w: profile %q credential binding for %q requires provider", ErrInvalidRuntimeProfile, name, execCap)
		}
		if looksLikeForbiddenHostStatePath(prov) || looksLikeForbiddenHostStatePath(mode) {
			return fmt.Errorf("%w: profile %q credential binding for %q must not copy host credential files", ErrInvalidRuntimeProfile, name, execCap)
		}
		switch mode {
		case AuthModeProxyAPIKey:
			// Supported across anthropic, openai, cursor, and generic proxy-managed slots.
		case AuthModeOAuth:
			// The production backend checks this mode separately before provisioning.
			if prov != "openai" {
				return fmt.Errorf("%w: profile %q configures oauth mode for provider %q (%s), which is unsupported for automated headless sandboxes; use proxy-api-key or a manually registered worker", ErrInvalidRuntimeProfile, name, prov, execCap)
			}
		default:
			return fmt.Errorf("%w: profile %q credential binding for %q uses unsupported mode %q (use %q or %q)", ErrInvalidRuntimeProfile, name, execCap, mode, AuthModeProxyAPIKey, AuthModeOAuth)
		}
		if err := workers.ValidateWorkerEnv(binding.PlaceholderEnv); err != nil {
			return fmt.Errorf("%w: profile %q credential placeholderEnv for %q: %v", ErrInvalidRuntimeProfile, name, execCap, err)
		}
		for k, v := range binding.PlaceholderEnv {
			if looksLikeLiteralSecretValue(v) {
				return fmt.Errorf("%w: profile %q placeholderEnv[%q] for %q contains a literal secret; use \"proxy-managed\"", ErrInvalidRuntimeProfile, name, k, execCap)
			}
			if strings.HasSuffix(k, "_API_KEY") && v != "proxy-managed" {
				return fmt.Errorf("%w: profile %q placeholderEnv[%q] must use \"proxy-managed\" placeholder, never raw key material", ErrInvalidRuntimeProfile, name, k)
			}
		}
	}

	// Every allowed agent/* capability must have an explicit verified ProviderCredentialBinding!
	for _, capName := range n.AllowedCapabilities {
		if workers.IsAgent(capName) {
			if _, ok := n.ProviderCredentials[capName]; !ok {
				return fmt.Errorf("%w: profile %q allows %q without a verified providerCredentials[%q] binding", ErrInvalidRuntimeProfile, name, capName, capName)
			}
		}
	}

	// Validate resource & retention limits.
	if n.Limits.MaxConcurrent < 1 || n.Limits.MaxConcurrent > 1024 {
		return fmt.Errorf("%w: profile %q limits.maxConcurrent must be between 1 and 1024", ErrInvalidRuntimeProfile, name)
	}
	if n.Limits.MaxLifetimeSeconds < 10 || n.Limits.MaxLifetimeSeconds > 7*24*3600 {
		return fmt.Errorf("%w: profile %q limits.maxLifetimeSeconds must be between 10 and 604800", ErrInvalidRuntimeProfile, name)
	}
	switch n.Limits.RetentionPolicy {
	case RetentionDestroy:
	case RetentionOnFailure:
		if n.Limits.OnFailureTTLSeconds < 1 || n.Limits.OnFailureTTLSeconds > 7*24*3600 {
			return fmt.Errorf("%w: profile %q limits.onFailureTtlSeconds must be between 1 and 604800", ErrInvalidRuntimeProfile, name)
		}
	default:
		return fmt.Errorf("%w: profile %q has invalid retentionPolicy %q", ErrInvalidRuntimeProfile, name, n.Limits.RetentionPolicy)
	}
	if n.Limits.ArtifactTransferGraceSeconds < 1 || n.Limits.ArtifactTransferGraceSeconds > 3600 {
		return fmt.Errorf("%w: profile %q limits.artifactTransferGraceSeconds must be between 1 and 3600", ErrInvalidRuntimeProfile, name)
	}
	return nil
}

// ValidateRuntimeProfiles validates a map of named RuntimeProfiles.
func ValidateRuntimeProfiles(profiles map[string]RuntimeProfile) error {
	for name, prof := range profiles {
		if err := prof.Validate(name); err != nil {
			return err
		}
	}
	return nil
}

// Revision returns a deterministic content digest of the normalized profile.
func (p RuntimeProfile) Revision() string {
	raw, _ := json.Marshal(p.Normalized())
	sum := sha256.Sum256(raw)
	return "envprof:sha256:" + hex.EncodeToString(sum[:16])
}

// PermitsSourceMode reports whether mode ("empty", "snapshot", "clone") is allowed.
func (p RuntimeProfile) PermitsSourceMode(mode string) bool {
	n := p.Normalized()
	if mode == "" {
		mode = n.SourceMaterialization.DefaultMode
	}
	for _, m := range n.SourceMaterialization.AllowedModes {
		if m == mode {
			return true
		}
	}
	return false
}

// SupportsExecutor reports whether the profile can provision an executor
// matching the task's selector, exclusions, and capability policy.
func (p RuntimeProfile) SupportsExecutor(req workers.ExecuteRequest) bool {
	n := p.Normalized()
	anyAgent := workers.IsAnyAgent(req.Executor)
	for _, c := range n.AllowedCapabilities {
		if (c == req.Executor || (anyAgent && workers.IsAgent(c))) &&
			!req.ExcludesExecutor(c) && req.Policy.AllowsCapability(c) {
			return true
		}
	}
	return false
}

// SupportsInnerIsolation reports whether the profile's sandbox worker advertises
// and enforces inner per-attempt isolation (outer sbx containment alone does NOT
// satisfy inner per-attempt isolation requirements).
func (p RuntimeProfile) SupportsInnerIsolation(runtimeName string) bool {
	n := p.Normalized()
	if len(n.IsolationBackends) == 0 {
		return false
	}
	if runtimeName == "" {
		return true
	}
	for _, b := range n.IsolationBackends {
		if b == runtimeName {
			return true
		}
	}
	return false
}
