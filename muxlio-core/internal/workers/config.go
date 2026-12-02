package workers

import (
	"fmt"
	"path/filepath"
	"strings"

	"github.com/muxlio/muxlio-adapters/contract"
)

// ExecutorConfig is trusted, operator-owned configuration, never workflow input.
type ExecutorConfig struct {
	Authorization *contract.AuthorizationPolicy `json:"authorization,omitempty"`
	Allow         *bool                         `json:"allow,omitempty"`
	Env           map[string]string             `json:"env,omitempty"`
	// TimeoutSeconds overrides the worker's default adapter timeout for this
	// executor capability. Workflow attempt timeouts can still be shorter.
	TimeoutSeconds int `json:"timeoutSeconds,omitempty"`
	// SecretEnv maps opaque handles to operator environment variable names.
	SecretEnv map[string]string `json:"secretEnv,omitempty"`
	// ExecutablePath optionally pins a trusted operator executable outside adapterDir/workspaces (F12).
	ExecutablePath string `json:"executablePath,omitempty"`
	// ExecutableSHA256 optionally verifies the exact SHA-256 digest of ExecutablePath before launch (F12).
	ExecutableSHA256 string `json:"executableSha256,omitempty"`
	// SessionConfigRevision is an opaque operator revision for model and credential configuration.
	SessionConfigRevision string `json:"sessionConfigRevision,omitempty"`
}

func (c ExecutorConfig) ExplicitlyAllowed() bool { return c.Allow != nil && *c.Allow }

// ValidateExecutorConfigs validates the shared runtime configuration contract.
func ValidateExecutorConfigs(configs map[string]ExecutorConfig) error {
	for name, config := range configs {
		if err := config.Authorization.Validate(); err != nil {
			return fmt.Errorf("executor %q: %w", name, err)
		}
		if config.TimeoutSeconds < 0 || config.TimeoutSeconds > 86400 {
			return fmt.Errorf("executor %q timeoutSeconds must be between 0 and 86400", name)
		}
		for handle, key := range config.SecretEnv {
			if handle == "" || key == "" || strings.ContainsAny(key, "=\x00") {
				return fmt.Errorf("invalid secret handle configuration")
			}
		}
		if err := ValidateWorkerEnv(config.Env); err != nil {
			return fmt.Errorf("executor %q: %w", name, err)
		}
	}
	return nil
}

// ValidateWorkerEnv validates operator-owned environment settings shared by
// native executors. Execution identity and scratch paths stay worker-managed.
func ValidateWorkerEnv(env map[string]string) error {
	for key, value := range env {
		if key == "" || strings.ContainsAny(key, "=\x00") || strings.IndexByte(value, 0) >= 0 || strings.HasPrefix(key, "MUXLIO_") || key == "HOME" || key == "TMPDIR" {
			return fmt.Errorf("invalid or reserved environment key %q", key)
		}
		if key == "PATH" {
			if value == "" {
				return fmt.Errorf("PATH must contain absolute directories")
			}
			for _, dir := range filepath.SplitList(value) {
				if !filepath.IsAbs(dir) {
					return fmt.Errorf("PATH must contain only absolute directories (no empty entries or shell variables)")
				}
			}
		}
	}
	return nil
}

// CanExecute consults an optional operator-installed descriptor beside the
// executable. Runtime permissions remain local, independent of workflow params.
func (s *ScriptExecutor) CanExecute(executor string) (bool, error) {
	if executor == "" || strings.Contains(executor, "..") || strings.ContainsAny(executor, "\\") {
		return false, fmt.Errorf("invalid executor name")
	}
	config := s.Executors[executor]
	if config.Allow != nil && !*config.Allow {
		return false, nil
	}
	m, err := s.Descriptor(executor)
	if err != nil {
		return false, err
	}
	return !m.RequiresHostExecution || config.ExplicitlyAllowed(), nil
}
