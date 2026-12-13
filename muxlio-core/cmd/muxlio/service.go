package main

import (
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/muxlio/muxlio-core/internal/api"
	"github.com/muxlio/muxlio-core/internal/diagnostic"
	"github.com/muxlio/muxlio-core/internal/environments"
	"github.com/muxlio/muxlio-core/internal/state"
	"github.com/muxlio/muxlio-core/internal/workers"
)

// originalArgs preserves the process command line at startup so that daemon
// re-exec can replay the same invocation (including test-harness flags).
var originalArgs = append([]string(nil), os.Args...)

// serviceConfig declares operator-authorized workspace identities and worker bindings.
type serviceConfig struct {
	IsolationBackends []string              `json:"isolationBackends,omitempty"`
	Admission         state.AdmissionConfig `json:"admission,omitempty"`
	// configPath identifies the selected credential file independently of RuntimeDir.
	configPath string
	meta       serviceConfigMeta

	AgentHome                  string                                 `json:"agentHome"`
	RuntimeDir                 string                                 `json:"runtimeDir"`
	Addr                       string                                 `json:"addr"`
	Adapters                   string                                 `json:"adapters"`
	UI                         string                                 `json:"ui"`
	Workspaces                 workers.WorkspaceRegistry              `json:"workspaces,omitempty"`
	EnvironmentProfiles        map[string]environments.RuntimeProfile `json:"environmentProfiles,omitempty"`
	ProtectedProfiles          map[string]workers.ProtectedProfile    `json:"protectedProfiles,omitempty"`
	Capabilities               []string                               `json:"capabilities"`
	Executors                  map[string]workers.ExecutorConfig      `json:"executors,omitempty"`
	WorkerEnv                  map[string]string                      `json:"workerEnv,omitempty"`
	WorkerCapacity             int                                    `json:"workerCapacity"`
	AttemptTimeoutSeconds      int                                    `json:"attemptTimeoutSeconds"`
	ShutdownGracePeriodSeconds *float64                               `json:"shutdownGracePeriodSeconds,omitempty"`
	// Token is an optional bearer token that the coordinator will require on all
	// API requests (except /healthz). Can also be set via MUXLIO_TOKEN env.
	Token     string            `json:"token,omitempty"`
	TokenFile string            `json:"tokenFile,omitempty"`
	TLSCert   string            `json:"tlsCert,omitempty"`
	TLSKey    string            `json:"tlsKey,omitempty"`
	MCP       *serviceMCPConfig `json:"mcp,omitempty"`
}

// A configured MCP listener is owned by the service, alongside the coordinator.
type serviceMCPConfig struct {
	Listen       string   `json:"listen"`
	TokenFile    string   `json:"tokenFile,omitempty"`
	TLSCert      string   `json:"tlsCert,omitempty"`
	TLSKey       string   `json:"tlsKey,omitempty"`
	AllowOrigins []string `json:"allowOrigins,omitempty"`
}

func defaultRuntime() string {
	if value := os.Getenv("MUXLIO_HOME"); value != "" {
		return value
	}
	home, _ := os.UserHomeDir()
	return filepath.Join(home, ".muxlio")
}

type serviceConfigMeta struct {
	ConfigPathSource string
	FileExists       bool
	FileStatus       string
	FileError        string
	EnvOverrides     []api.RuntimeConfigEnvOverride
	FieldProvenance  map[string]string
}

func loadServiceConfig(path string) (serviceConfig, error) {
	c, _, err := loadServiceConfigWithMeta(path)
	return c, err
}

func loadServiceConfigWithMeta(path string) (serviceConfig, serviceConfigMeta, error) {
	meta := serviceConfigMeta{
		EnvOverrides: []api.RuntimeConfigEnvOverride{},
		FieldProvenance: map[string]string{
			"addr":                       "default",
			"runtimeDir":                 "default",
			"adaptersDir":                "default",
			"uiDir":                      "default",
			"workerCapacity":             "default",
			"attemptTimeoutSeconds":      "default",
			"shutdownGracePeriodSeconds": "default",
		},
	}
	root := defaultRuntime()
	exe, err := os.Executable()
	if err != nil {
		return serviceConfig{}, meta, err
	}
	if resolved, e := filepath.EvalSymlinks(exe); e == nil {
		exe = resolved
	}
	prefix := installationPrefix(exe)
	c := serviceConfig{WorkerCapacity: 1, RuntimeDir: root, Addr: "127.0.0.1:7600", Adapters: filepath.Join(prefix, "libexec", "muxlio", "adapters"), UI: filepath.Join(prefix, "share", "muxlio", "ui")}
	if path != "" {
		meta.ConfigPathSource = "flag:--config"
	} else if envPath := os.Getenv("MUXLIO_CONFIG"); envPath != "" {
		path = envPath
		meta.ConfigPathSource = "env:MUXLIO_CONFIG"
		meta.EnvOverrides = append(meta.EnvOverrides, api.RuntimeConfigEnvOverride{
			EnvVar:  "MUXLIO_CONFIG",
			Field:   "configPath",
			Applied: true,
		})
	} else {
		meta.ConfigPathSource = "default"
	}
	explicit := path != ""
	if path == "" {
		path = filepath.Join(root, "config.json")
	}
	c.configPath = path
	raw, err := os.ReadFile(path)
	configDir := filepath.Dir(path)
	if err == nil {
		meta.FileExists = true
		var topKeys map[string]json.RawMessage
		if json.Unmarshal(raw, &topKeys) == nil {
			for k := range topKeys {
				switch k {
				case "adapters":
					meta.FieldProvenance["adaptersDir"] = "config_file"
				case "ui":
					meta.FieldProvenance["uiDir"] = "config_file"
				case "tlsCert", "tlsKey":
					meta.FieldProvenance["tls"] = "config_file"
				case "token", "tokenFile":
					meta.FieldProvenance["token"] = "config_file"
				default:
					meta.FieldProvenance[k] = "config_file"
				}
			}
		}
		if err := decodeServiceConfig(raw, configDir, &c); err != nil {
			// JSON syntax errors are invalid_json; well-formed JSON with
			// wrong types/values is invalid_config (later validation may
			// refine further). Classify by error type, not message text.
			var synErr *json.SyntaxError
			if errors.As(err, &synErr) {
				meta.FileStatus = "invalid_json"
			} else {
				meta.FileStatus = "invalid_config"
			}
			meta.FileError = diagnostic.Redact(err.Error())
			c.meta = meta
			return c, meta, err
		}
		meta.FileStatus = "loaded"
	} else if os.IsNotExist(err) {
		meta.FileExists = false
		if explicit {
			meta.FileStatus = "missing"
			meta.FileError = diagnostic.Redact(err.Error())
			c.meta = meta
			return c, meta, err
		}
		meta.FileStatus = "missing_optional"
	} else {
		meta.FileStatus = "unreadable"
		meta.FileError = diagnostic.Redact(err.Error())
		c.meta = meta
		return c, meta, err
	}
	envTargets := []struct {
		envVar string
		field  string
		dest   *string
	}{
		{"MUXLIO_HOME", "runtimeDir", &c.RuntimeDir},
		{"MUXLIO_ADDR", "addr", &c.Addr},
		{"MUXLIO_ADAPTERS", "adaptersDir", &c.Adapters},
		{"MUXLIO_UI", "uiDir", &c.UI},
		{"MUXLIO_TLS_CERT", "tls", &c.TLSCert},
		{"MUXLIO_TLS_KEY", "tls", &c.TLSKey},
	}
	for _, target := range envTargets {
		if v := os.Getenv(target.envVar); v != "" {
			*target.dest = v
			meta.FieldProvenance[target.field] = "env:" + target.envVar
			meta.EnvOverrides = append(meta.EnvOverrides, api.RuntimeConfigEnvOverride{
				EnvVar:  target.envVar,
				Field:   target.field,
				Applied: true,
			})
		}
	}
	// MUXLIO_WORKSPACE binds the reserved default workspace to a local
	// directory. Explicit environment values take precedence over the
	// config file (including a file-configured default or the migrated
	// legacy "workspace" key), matching the other env overrides above.
	// Recording it here — in the loaded config and in the provenance
	// metadata — keeps the runtime-config inspector's candidate in sync
	// with the running service instead of reporting a false unapplied
	// diff for workspaces on every poll. Standalone server mode (no
	// service config) reads the same variable in serve().
	if v := os.Getenv("MUXLIO_WORKSPACE"); v != "" {
		if c.Workspaces == nil {
			c.Workspaces = workers.WorkspaceRegistry{}
		}
		c.Workspaces[workers.DefaultWorkspaceID] = workers.WorkspaceBinding{WorkerID: "local", Path: v}
		meta.FieldProvenance["workspaces"] = "env:MUXLIO_WORKSPACE"
		meta.EnvOverrides = append(meta.EnvOverrides, api.RuntimeConfigEnvOverride{
			EnvVar:  "MUXLIO_WORKSPACE",
			Field:   "workspaces",
			Applied: true,
		})
	}
	if v := os.Getenv("MUXLIO_CAPABILITIES"); v != "" {
		c.Capabilities = strings.Split(v, ",")
		meta.FieldProvenance["capabilities"] = "env:MUXLIO_CAPABILITIES"
		meta.EnvOverrides = append(meta.EnvOverrides, api.RuntimeConfigEnvOverride{
			EnvVar:  "MUXLIO_CAPABILITIES",
			Field:   "capabilities",
			Applied: true,
		})
	}
	if os.Getenv("MUXLIO_TOKEN") != "" {
		meta.FieldProvenance["token"] = "env:MUXLIO_TOKEN"
		meta.EnvOverrides = append(meta.EnvOverrides, api.RuntimeConfigEnvOverride{
			EnvVar:  "MUXLIO_TOKEN",
			Field:   "auth.token",
			Applied: true,
		})
	}
	if os.Getenv("MUXLIO_WORKER_TOKEN") != "" {
		meta.EnvOverrides = append(meta.EnvOverrides, api.RuntimeConfigEnvOverride{
			EnvVar:  "MUXLIO_WORKER_TOKEN",
			Field:   "auth.workerToken",
			Applied: true,
		})
	}
	if err := validateServiceConfig(c); err != nil {
		meta.FileStatus = "invalid_config"
		meta.FileError = diagnostic.Redact(err.Error())
		c.meta = meta
		return c, meta, err
	}
	c.meta = meta
	return c, meta, nil
}

func decodeServiceConfig(raw []byte, configDir string, c *serviceConfig) error {
	// RawMessage distinguishes omission (default one) from null, which must
	// not silently turn an intended drain into an accepting worker.
	var capacity struct {
		Value json.RawMessage `json:"workerCapacity"`
	}
	if err := json.Unmarshal(raw, &capacity); err != nil {
		return fmt.Errorf("config: %w", err)
	}
	if len(capacity.Value) != 0 {
		if string(capacity.Value) == "null" || json.Unmarshal(capacity.Value, &c.WorkerCapacity) != nil || c.WorkerCapacity < 0 || c.WorkerCapacity > api.MaxWorkerCapacity {
			return fmt.Errorf("workerCapacity must be a nonnegative integer no greater than %d (0 drains, default 1)", api.MaxWorkerCapacity)
		}
	}
	if err := json.Unmarshal(raw, c); err != nil {
		return fmt.Errorf("config: %w", err)
	}
	// Migrate the legacy singular "workspace" key when no registry is
	// configured; when both are present the registry wins and the legacy
	// key is ignored.
	var legacy struct {
		Workspace string `json:"workspace"`
	}
	if err := json.Unmarshal(raw, &legacy); err == nil && legacy.Workspace != "" && len(c.Workspaces) == 0 {
		c.Workspaces = workers.WorkspaceRegistry{
			workers.DefaultWorkspaceID: {WorkerID: "local", Path: legacy.Workspace},
		}
	}
	if c.TLSCert != "" && !filepath.IsAbs(c.TLSCert) {
		c.TLSCert = filepath.Join(configDir, c.TLSCert)
	}
	if c.TLSKey != "" && !filepath.IsAbs(c.TLSKey) {
		c.TLSKey = filepath.Join(configDir, c.TLSKey)
	}
	if c.MCP != nil {
		if strings.TrimSpace(c.MCP.Listen) == "" {
			return fmt.Errorf("mcp.listen is required when mcp is configured")
		}
		for _, field := range []*string{&c.MCP.TokenFile, &c.MCP.TLSCert, &c.MCP.TLSKey} {
			if *field != "" && !filepath.IsAbs(*field) {
				*field = filepath.Join(configDir, *field)
			}
		}
	}
	return nil
}

func validateServiceConfig(c serviceConfig) error {
	if err := workers.ValidateWorkerEnv(c.WorkerEnv); err != nil {
		return fmt.Errorf("workerEnv: %w", err)
	}
	if err := workers.ValidateExecutorConfigs(c.Executors); err != nil {
		return err
	}
	if err := c.Workspaces.Validate(); err != nil {
		return fmt.Errorf("workspaces: %w", err)
	}
	if err := environments.ValidateRuntimeProfiles(c.EnvironmentProfiles); err != nil {
		return fmt.Errorf("environmentProfiles: %w", err)
	}
	if err := workers.ValidateProtectedProfiles(c.ProtectedProfiles); err != nil {
		return fmt.Errorf("protectedProfiles: %w", err)
	}
	if c.ShutdownGracePeriodSeconds != nil && (*c.ShutdownGracePeriodSeconds < 0 || *c.ShutdownGracePeriodSeconds > 86400) {
		return fmt.Errorf("shutdownGracePeriodSeconds must be between 0 and 86400")
	}
	return nil
}

const (
	defaultShutdownGracePeriod = 10 * time.Second
	shutdownTeardownTimeout    = 5 * time.Second
	// The reserved workspace ID (workers.DefaultWorkspaceID, "default") is
	// always present and cannot be removed; it is defined once in the
	// workers package and shared by the coordinator and this CLI.
)

// defaultWorkspacePath returns the Muxlio-owned temporary workspace path.
// It is derived from os.TempDir() so it resolves to the canonical location on
// each platform: /private/tmp/muxlio on macOS, /tmp/muxlio on Linux.
func defaultWorkspacePath() string {
	return filepath.Join(os.TempDir(), "muxlio")
}

func (c serviceConfig) drainDeadline() time.Duration {
	if c.ShutdownGracePeriodSeconds == nil {
		return defaultShutdownGracePeriod
	}
	return time.Duration(*c.ShutdownGracePeriodSeconds * float64(time.Second))
}

func cmdService(args []string) int {
	if len(args) == 0 {
		fmt.Fprintln(os.Stderr, "usage: muxlio service <start|stop|restart> [--config path]")
		return 2
	}
	switch args[0] {
	case "start":
		return cmdServiceStart(args[1:])
	case "stop":
		return cmdServiceStop(args[1:])
	case "restart":
		return cmdServiceRestart(args[1:])
	default:
		fmt.Fprintln(os.Stderr, "usage: muxlio service <start|stop|restart> [--config path]")
		return 2
	}
}

func cmdServiceStart(args []string) int {
	// Re-launched as the daemon child (MUXLIO_DAEMON=1) or explicitly in the
	// foreground under a supervisor like launchd (MUXLIO_DAEMON=0): run directly.
	if os.Getenv("MUXLIO_DAEMON") != "" {
		return cmdServiceStartRun(args)
	}
	// Interactive terminal: fork into the background.
	fs := flag.NewFlagSet("service start", flag.ContinueOnError)
	path := fs.String("config", "", "JSON configuration path")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	c, err := loadServiceConfig(*path)
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	if err := checkServiceRuntimeActivation(c); err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	if err := validateListenConfig(c.Addr, c.TLSCert, c.TLSKey); err != nil {
		fmt.Fprintf(os.Stderr, "error: %v\n", err)
		return 1
	}
	held, err := serviceLockHeld(c.RuntimeDir)
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	if held {
		fmt.Fprintln(os.Stderr, "service already running for runtime directory")
		return 1
	}
	if err := os.MkdirAll(filepath.Join(c.RuntimeDir, "logs"), 0700); err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	logPath := filepath.Join(c.RuntimeDir, "logs", "service.log")
	var logOffset int64
	if st, statErr := os.Stat(logPath); statErr == nil {
		logOffset = st.Size()
	}
	logFile, err := os.OpenFile(logPath, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0600)
	if err != nil {
		fmt.Fprintln(os.Stderr, "error opening log file:", err)
		return 1
	}
	defer logFile.Close()
	exe, err := os.Executable()
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	cmd := exec.Command(exe, originalArgs[1:]...)
	cmd.Env = append(os.Environ(), "MUXLIO_DAEMON=1")
	cmd.Stdin = nil
	cmd.Stdout = logFile
	cmd.Stderr = logFile
	detachProcess(cmd)
	if err := cmd.Start(); err != nil {
		fmt.Fprintln(os.Stderr, "error starting daemon:", err)
		return 1
	}
	// Wait briefly to detect immediate startup failures (e.g. lock already held,
	// invalid config). If the child is still alive after this window, the
	// service started successfully and the parent can exit.
	done := make(chan error, 1)
	go func() { done <- cmd.Wait() }()
	select {
	case <-done:
		snippet := tailLogSince(logPath, logOffset)
		if snippet == "" {
			snippet = "(no new log output)"
		}
		fmt.Fprintf(os.Stderr, "service failed to start:\n%s\n", snippet)
		return 1
	case <-time.After(2 * time.Second):
		fmt.Printf("muxlio service started (pid %d, logs: %s)\n", cmd.Process.Pid, logPath)
		return 0
	}
}

func tailLog(path string) string {
	data, err := os.ReadFile(path)
	if err != nil {
		return ""
	}
	const maxLines = 20
	lines := strings.Split(strings.TrimSpace(string(data)), "\n")
	if len(lines) > maxLines {
		lines = lines[len(lines)-maxLines:]
	}
	return strings.Join(lines, "\n")
}

func tailLogSince(path string, offset int64) string {
	f, err := os.Open(path)
	if err != nil {
		return ""
	}
	defer f.Close()
	if offset > 0 {
		if _, err := f.Seek(offset, io.SeekStart); err != nil {
			return ""
		}
	}
	data, err := io.ReadAll(f)
	if err != nil || len(data) == 0 {
		return ""
	}
	const maxLines = 20
	lines := strings.Split(strings.TrimRight(string(data), "\n"), "\n")
	if len(lines) > maxLines {
		lines = lines[len(lines)-maxLines:]
	}
	return strings.Join(lines, "\n")
}

func serviceLockHeld(runtimeDir string) (bool, error) {
	if _, err := os.Stat(runtimeDir); err != nil {
		if os.IsNotExist(err) {
			return false, nil
		}
		return false, err
	}
	lock, err := os.OpenFile(filepath.Join(runtimeDir, "service.lock"), os.O_CREATE|os.O_RDWR, 0600)
	if err != nil {
		return false, err
	}
	defer lock.Close()
	err = tryLockFile(lock, fileLockExclusive)
	if err == nil {
		_ = unlockFile(lock)
		return false, nil
	}
	if lockWouldBlock(err) {
		return true, nil
	}
	return false, err
}

func cmdServiceStartRun(args []string) int {
	fs := flag.NewFlagSet("service start", flag.ContinueOnError)
	path := fs.String("config", "", "JSON configuration path")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	c, err := loadServiceConfig(*path)
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	if err := checkServiceRuntimeActivation(c); err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	if c.Token == "" {
		if c.TokenFile != "" {
			if raw, readErr := os.ReadFile(c.TokenFile); readErr == nil {
				c.Token = strings.TrimSpace(string(raw))
			}
		}
	}
	if c.Token == "" {
		c.Token, err = ensureAuthToken(c.configPath)
		if err != nil {
			fmt.Fprintln(os.Stderr, "error configuring coordinator token:", err)
			return 1
		}
	}
	if !filepath.IsAbs(c.RuntimeDir) || len(c.Workspaces) == 0 {
		fmt.Fprintln(os.Stderr, "runtimeDir must be an absolute path and workspaces must configure at least one authorized workspace")
		return 2
	}
	_, workspaceErr := c.Workspaces.LocalBindings("local")
	if workspaceErr != nil {
		fmt.Fprintln(os.Stderr, "workspaces must contain valid authorized directory bindings")
		return 2
	}
	if len(c.Capabilities) == 0 {
		fmt.Fprintln(os.Stderr, "configure explicit local worker capabilities")
		return 2
	}
	if c.AttemptTimeoutSeconds < 0 || c.AttemptTimeoutSeconds > 86400 {
		fmt.Fprintln(os.Stderr, "attemptTimeoutSeconds must be between 0 (default) and 86400")
		return 2
	}
	if c.AgentHome != "" {
		info, err := os.Stat(c.AgentHome)
		if !filepath.IsAbs(c.AgentHome) || err != nil || !info.IsDir() {
			fmt.Fprintln(os.Stderr, "agentHome must be an existing absolute directory")
			return 2
		}
	}
	for _, dir := range []string{c.RuntimeDir, filepath.Join(c.RuntimeDir, "data"), filepath.Join(c.RuntimeDir, "logs"), filepath.Join(c.RuntimeDir, "work"), filepath.Join(c.RuntimeDir, "artifacts")} {
		if err = os.MkdirAll(dir, 0700); err != nil {
			fmt.Fprintln(os.Stderr, err)
			return 1
		}
	}
	if err = os.Chmod(c.RuntimeDir, 0700); err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	lock, err := os.OpenFile(filepath.Join(c.RuntimeDir, "service.lock"), os.O_CREATE|os.O_RDWR, 0600)
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	defer lock.Close()
	if err = tryLockFile(lock, fileLockExclusive); err != nil {
		fmt.Fprintln(os.Stderr, lockHeldMessage(err, "service already running for runtime directory"))
		return 1
	}
	if err := os.WriteFile(filepath.Join(c.RuntimeDir, "service.shutdown"), []byte(fmt.Sprintf("%d running %s", os.Getpid(), c.drainDeadline())), 0600); err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	pidPath := filepath.Join(c.RuntimeDir, "service.pid")
	if err = os.WriteFile(pidPath, []byte(fmt.Sprintf("%d\n", os.Getpid())), 0600); err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	defer os.Remove(pidPath)
	return serve(c.RuntimeDir, c.Addr, false, &c)
}

func cmdServiceStop(args []string) int {
	fs := flag.NewFlagSet("service stop", flag.ContinueOnError)
	path := fs.String("config", "", "JSON configuration path")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	c, err := loadServiceConfig(*path)
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	return stopRunningService(c, true)
}

// restartControllerRuntimeDir best-effort resolves the runtime directory of
// the deployment a restart controller was pointed at, without trusting a
// partially-loaded config. It returns "" when the directory cannot be known
// positively (unreadable or undecodable config at an explicit path).
func restartControllerRuntimeDir(path string) string {
	resolved := path
	if resolved == "" {
		resolved = os.Getenv("MUXLIO_CONFIG")
	}
	explicit := resolved != ""
	if resolved == "" {
		resolved = filepath.Join(defaultRuntime(), "config.json")
	}
	raw, err := os.ReadFile(resolved)
	if err != nil {
		if explicit {
			return ""
		}
		return defaultRuntime()
	}
	var probe struct {
		RuntimeDir string `json:"runtimeDir"`
	}
	if json.Unmarshal(raw, &probe) != nil {
		return ""
	}
	if probe.RuntimeDir != "" {
		return probe.RuntimeDir
	}
	return defaultRuntime()
}

func cmdServiceRestart(args []string) int {
	fs := flag.NewFlagSet("service restart", flag.ContinueOnError)
	path := fs.String("config", "", "JSON configuration path")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	c, err := loadServiceConfig(*path)
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		// Only mark the receipt when the runtime directory is positively
		// known: a failed load returns the loader's default runtime dir,
		// which may belong to a different deployment than the receipt's.
		if dir := restartControllerRuntimeDir(*path); dir != "" {
			markRestartOutcome(serviceConfig{RuntimeDir: dir}, "failed", "restart controller could not load configuration: "+diagnostic.Redact(err.Error()))
		}
		return 1
	}
	// Digest enforcement applies however the config path was resolved
	// (flag, env, or default), not only for an explicit --config flag.
	digestPath := c.configPath
	if digestPath == "" {
		digestPath = *path
	}
	if receipt, ok := loadRestartReceipt(c.RuntimeDir); ok && receipt.ConfigDigest != "" && digestPath != "" {
		current, derr := configFileDigest(digestPath)
		if derr != nil || current != receipt.ConfigDigest {
			markRestartOutcome(c, "failed", "configuration changed after restart was accepted; aborting restart")
			fmt.Fprintln(os.Stderr, "restart aborted: configuration changed after acceptance")
			return 1
		}
	}
	if err := checkServiceRuntimeActivation(c); err != nil {
		fmt.Fprintln(os.Stderr, err)
		markRestartOutcome(c, "failed", "restart rejected before shutdown: "+diagnostic.Redact(err.Error()))
		return 1
	}
	if code := stopRunningService(c, false); code != 0 {
		markRestartOutcome(c, "failed", "restart stopped before shutdown completed; the previous instance may still hold the runtime lock")
		return code
	}
	startArgs := []string(nil)
	if *path != "" {
		startArgs = []string{"--config", *path}
	}
	if code := cmdServiceStart(startArgs); code != 0 {
		markRestartOutcome(c, "failed", "service failed to start after restart; inspect the service log and reconcile uncertain attempts")
		return code
	}
	markRestartOutcome(c, "restarted", "external restart controller started a new service instance")
	return 0
}

// The PID identifies the shutdown receipt even when restart is invoked concurrently.
func writeServiceShutdownStatus(runtimeDir string, graceful bool) {
	status := "forced"
	if graceful {
		status = "graceful"
	}
	if err := os.WriteFile(filepath.Join(runtimeDir, "service.shutdown"), []byte(fmt.Sprintf("%d %s", os.Getpid(), status)), 0600); err != nil {
		fmt.Fprintln(os.Stderr, "recording shutdown outcome:", err)
	}
}

// stopRunningService stops the coordinator for c.RuntimeDir. When requireRunning
// is false, a missing or stale PID is treated as success (for restart).
func stopRunningService(c serviceConfig, requireRunning bool) int {
	return stopService(c, requireRunning, false)
}

func stopService(c serviceConfig, requireRunning, requireGraceful bool) int {
	pidPath := filepath.Join(c.RuntimeDir, "service.pid")
	raw, err := os.ReadFile(pidPath)
	if err != nil {
		if os.IsNotExist(err) {
			if requireRunning {
				fmt.Fprintln(os.Stderr, "no service running for runtime directory")
				return 1
			}
			return 0
		}
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	pid, err := strconv.Atoi(strings.TrimSpace(string(raw)))
	if err != nil {
		fmt.Fprintf(os.Stderr, "invalid PID in %s: %s\n", pidPath, strings.TrimSpace(string(raw)))
		return 1
	}
	proc, err := os.FindProcess(pid)
	if err != nil {
		fmt.Fprintln(os.Stderr, "error locating process:", err)
		return 1
	}
	// A PID file is informational and may be stale or reused. Probe the runtime
	// lock first; only signal a PID while another process holds the lock, and
	// only consider stop complete after that lock becomes available.
	lock, err := os.OpenFile(filepath.Join(c.RuntimeDir, "service.lock"), os.O_CREATE|os.O_RDWR, 0600)
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	defer lock.Close()
	if err := tryLockFile(lock, fileLockExclusive); err == nil {
		_ = unlockFile(lock)
		_ = os.Remove(pidPath)
		if requireRunning {
			fmt.Fprintln(os.Stderr, "service process not found (cleaned up stale PID file)")
			return 1
		}
		return 0
	} else if !lockWouldBlock(err) {
		fmt.Fprintln(os.Stderr, "error checking service lock:", err)
		return 1
	}
	if err := probeProcess(proc); err != nil {
		// The lock is held but the recorded PID is not signalable — the process
		// likely crashed without releasing the lock. Remove the stale PID file
		// and wait for the OS to reclaim the lock (typically immediate after a
		// crash), then report success so the caller can start a new service.
		_ = os.Remove(pidPath)
		deadline := time.Now().Add(3 * time.Second)
		for time.Now().Before(deadline) {
			if lockErr := tryLockFile(lock, fileLockExclusive); lockErr == nil {
				_ = unlockFile(lock)
				return 0
			}
			time.Sleep(50 * time.Millisecond)
		}
		fmt.Fprintln(os.Stderr, "service lock is held but recorded process is not found; lock may still be held by an unrelated process")
		return 1
	}
	grace := c.drainDeadline()
	if raw, err := os.ReadFile(filepath.Join(c.RuntimeDir, "service.shutdown")); err == nil {
		var runningPID int
		var duration string
		if _, err := fmt.Sscanf(string(raw), "%d running %s", &runningPID, &duration); err == nil && runningPID == pid {
			if configured, err := time.ParseDuration(duration); err == nil {
				grace = configured
			}
		}
	}
	if err := proc.Signal(syscall.SIGTERM); err != nil {
		fmt.Fprintln(os.Stderr, "error sending SIGTERM:", err)
		return 1
	}
	// Wait for the service to release its lock. A terminated daemon can remain
	// as a zombie, for which signal 0 continues to succeed after shutdown.
	waitTimeout := grace + shutdownTeardownTimeout + 250*time.Millisecond
	deadline := time.Now().Add(waitTimeout)
	for time.Now().Before(deadline) {
		if err := tryLockFile(lock, fileLockExclusive); err == nil {
			receipt, _ := os.ReadFile(filepath.Join(c.RuntimeDir, "service.shutdown"))
			_ = os.Remove(pidPath)
			_ = unlockFile(lock)
			status := "outcome unavailable"
			switch string(receipt) {
			case fmt.Sprintf("%d graceful", pid):
				status = "graceful"
			case fmt.Sprintf("%d forced", pid):
				status = "forced"
			}
			if requireGraceful && status != "graceful" {
				fmt.Fprintf(os.Stderr, "service stopped (%s); upgrade requires a graceful drain\n", status)
				return 1
			}
			fmt.Printf("service stopped (%s)\n", status)
			return 0
		} else if !lockWouldBlock(err) {
			fmt.Fprintln(os.Stderr, "error checking service lock:", err)
			return 1
		}
		time.Sleep(100 * time.Millisecond)
	}
	fmt.Fprintf(os.Stderr, "service did not exit within %s\n", waitTimeout)
	return 1
}
