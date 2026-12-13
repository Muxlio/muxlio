package main

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/signal"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/muxlio/muxlio-adapters/contract"
	"github.com/muxlio/muxlio-core/internal/api"
	"github.com/muxlio/muxlio-core/internal/workers"
)

// adapterNameToCapability converts an adapter filename to its capability name.
// The mapping is the inverse of scriptPath: the first "-" becomes "/".
// Names without a dash are unchanged.
func adapterNameToCapability(name string) string {
	idx := strings.Index(name, "-")
	if idx < 0 {
		return name
	}
	return name[:idx] + "/" + name[idx+1:]
}

// discoverCapabilities scans dir for executable files and returns their
// capability names. Non-executable files and hidden files are skipped.
func discoverCapabilities(dir string) ([]workers.RemoteCapability, error) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil, fmt.Errorf("reading adapters directory %q: %w", dir, err)
	}
	var caps []workers.RemoteCapability
	for _, e := range entries {
		if e.IsDir() || strings.HasPrefix(e.Name(), ".") || strings.HasSuffix(e.Name(), ".json") {
			continue
		}
		info, err := os.Stat(filepath.Join(dir, e.Name()))
		if err != nil {
			continue
		}
		if info.Mode()&0o111 == 0 {
			continue
		}
		caps = append(caps, workers.RemoteCapability{Name: capabilityNameForAdapter(dir, e.Name())})
	}
	return caps, nil
}

// capabilityNameForAdapter resolves the worker capability from an installed
// binary. When a manifest is present, its executor field is authoritative so
// hyphenated names such as decision-systemone are not split into namespaces.
func capabilityNameForAdapter(adaptersDir, binaryName string) string {
	defaultName := adapterNameToCapability(binaryName)
	raw, err := os.ReadFile(filepath.Join(adaptersDir, binaryName+".json"))
	if err != nil {
		return defaultName
	}
	manifest, err := contract.ParseManifest(raw)
	if err != nil || strings.TrimSpace(manifest.Executor) == "" {
		return defaultName
	}
	return manifest.Executor
}

func loadBootstrapToken(flagVal, fileFlagVal string) string {
	if t := strings.TrimSpace(flagVal); t != "" {
		return t
	}
	if fileFlagVal != "" {
		if raw, err := os.ReadFile(fileFlagVal); err == nil {
			return strings.TrimSpace(string(raw))
		}
	}
	return strings.TrimSpace(os.Getenv("MUXLIO_WORKER_BOOTSTRAP_TOKEN"))
}

func cmdWorkerStart(coordinator, workerID, capabilities, capacityArg, adaptersDir, dataDir, workspace, _ string, workerTokenFlagVal, workerTokenFileFlagVal string, bootstrapArgs ...string) int {
	shutdownTelemetry, telemetryErr := setupTelemetry()
	if telemetryErr != nil {
		fmt.Fprintln(os.Stderr, telemetryErr)
		return 1
	}
	defer shutdownTelemetry()

	if coordinator == "" || workerID == "" {
		fmt.Fprintln(os.Stderr, "error: worker start requires --coordinator and --worker-id")
		fmt.Fprintln(os.Stderr, "usage: muxlio worker start --coordinator URL --worker-id ID --workspace DIR [--capabilities name1,name2] [--capacity N] [--worker-token TOKEN | --worker-token-file FILE]")
		return 2
	}
	if adaptersDir == "" {
		adaptersDir = filepath.Join(os.Getenv("HOME"), ".muxlio", "adapters")
	}
	if dataDir == "" {
		dataDir = filepath.Join(os.Getenv("HOME"), ".muxlio")
	}
	if err := checkRuntimeActivation(dataDir); err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	release, lockErr := holdReleaseResource(adaptersDir, releaseAdapterDir)
	if lockErr != nil {
		fmt.Fprintln(os.Stderr, lockErr)
		return 1
	}
	defer release()
	workerConfig, configErr := localWorkerSettings(dataDir)
	if configErr != nil {
		fmt.Fprintln(os.Stderr, configErr)
		return 2
	}
	bindings := workerConfig.Workspaces
	if workspace == "" && len(bindings) == 0 {
		fmt.Fprintln(os.Stderr, "error: worker start requires --workspace or MUXLIO_WORKSPACE")
		return 2
	}
	if workspace != "" && !filepath.IsAbs(workspace) {
		fmt.Fprintln(os.Stderr, "error: workspace must be an absolute path")
		return 2
	}
	if info, err := os.Stat(workspace); workspace != "" && (err != nil || !info.IsDir()) {
		fmt.Fprintln(os.Stderr, "error: workspace must be an existing directory")
		return 2
	}
	var err error
	if workspace != "" {
		workspace, err = workers.CanonicalWorkspace(workspace)
	}
	if err != nil {
		fmt.Fprintf(os.Stderr, "error: resolving workspace: %v\n", err)
		return 2
	}

	// Resolve worker token or bootstrap token / persisted redeemed credential.
	token := loadWorkerToken(workerTokenFlagVal, workerTokenFileFlagVal, dataDir)
	var bootFlag, bootFileFlag string
	if len(bootstrapArgs) > 0 {
		bootFlag = bootstrapArgs[0]
	}
	if len(bootstrapArgs) > 1 {
		bootFileFlag = bootstrapArgs[1]
	}
	bootstrapToken := loadBootstrapToken(bootFlag, bootFileFlag)
	credStateFile := filepath.Join(dataDir, "credentials", workerID+".json")
	hasSavedCred := false
	if _, statErr := os.Stat(credStateFile); statErr == nil {
		hasSavedCred = true
	}
	if token == "" && bootstrapToken == "" && !hasSavedCred {
		fmt.Fprintln(os.Stderr, "error: worker start requires a worker token or bootstrap token (--worker-token, --worker-token-file, --bootstrap-token, --bootstrap-token-file, MUXLIO_WORKER_TOKEN, MUXLIO_WORKER_BOOTSTRAP_TOKEN, or workerToken in config.json)")
		return 2
	}
	var caps []workers.RemoteCapability
	if capabilities == "" {
		// Auto-discover all executable adapters in the adapters directory.
		discovered, err := discoverCapabilities(adaptersDir)
		if err != nil {
			fmt.Fprintf(os.Stderr, "error: %v\n", err)
			return 1
		}
		if len(discovered) == 0 {
			fmt.Fprintf(os.Stderr, "error: no adapters found in %s; use --capabilities to specify them explicitly\n", adaptersDir)
			return 2
		}
		caps = discovered
		names := make([]string, len(caps))
		for i, c := range caps {
			names[i] = c.Name
		}
		fmt.Fprintf(os.Stderr, "auto-detected capabilities: %s\n", strings.Join(names, ", "))
	} else {
		for _, name := range strings.Split(capabilities, ",") {
			name = strings.TrimSpace(name)
			if name != "" {
				caps = append(caps, workers.RemoteCapability{Name: name})
			}
		}
		if len(caps) == 0 {
			fmt.Fprintln(os.Stderr, "error: at least one capability is required")
			return 2
		}
	}
	executor := workers.NewScriptExecutor(adaptersDir, filepath.Join(dataDir, "work"))
	settings, err := localWorkerSettings(dataDir)
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 2
	}
	executor.Executors = settings.Executors
	executor.WorkerEnv = settings.WorkerEnv
	executor.AgentHome = settings.AgentHome
	isolationLabels, err := workers.IsolationLabels(settings.IsolationBackends)
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 2
	}

	// Retain blocked reports for status, while matching excludes them before lease.
	for i := range caps {
		report := executor.Probe(context.Background(), caps[i].Name)
		caps[i].Readiness = &report
		descriptor, err := executor.Descriptor(caps[i].Name)
		if err == nil {
			caps[i].Version, caps[i].Contract = descriptor.ExecutorVersion, descriptor
		}
		for _, c := range report.Failed() {
			fmt.Fprintf(os.Stderr, "executor %s: %s: %s\n", caps[i].Name, c.Name, c.Message)
		}
	}

	// Parse capacity from the CLI, then the environment, or use the default.
	capacity := 1
	capStr := capacityArg
	if capStr == "" {
		capStr = os.Getenv("MUXLIO_WORKER_CAPACITY")
	}
	if capStr != "" {
		if cap, err := strconv.Atoi(capStr); err == nil && cap > 0 && cap <= api.MaxWorkerCapacity {
			capacity = cap
		} else {
			fmt.Fprintf(os.Stderr, "error: capacity must be an integer between 1 and %d\n", api.MaxWorkerCapacity)
			return 2
		}
	}

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()
	fmt.Fprintf(os.Stderr, "muxlio worker %s connecting to %s (%s/%s, capacity=%d)\n", workerID, coordinator, runtime.GOOS, runtime.GOARCH, capacity)
	executor.Context = context.Background()
	executor.Workspace = workspace
	// Clone: the executor and the remote-worker config below must not
	// alias each other's (or the settings') registry.
	executor.Workspaces = bindings.Clone()
	protectedPaths := []string{credStateFile, filepath.Join(dataDir, "config.json")}
	if workerTokenFileFlagVal != "" {
		protectedPaths = append(protectedPaths, workerTokenFileFlagVal)
	}
	if bootFileFlag != "" {
		protectedPaths = append(protectedPaths, bootFileFlag)
	}
	executor.ProtectedStatePaths = protectedPaths
	if isolationLabels["muxlio.dev/isolation-available"] == "true" {
		executor.SupervisorIsolation = "enforced"
	} else {
		executor.SupervisorIsolation = "trusted-sandbox-only"
	}
	err = workers.RunRemoteWorker(ctx, workers.RemoteWorkerConfig{CoordinatorURL: coordinator, WorkerID: workerID, Labels: isolationLabels, Capacity: capacity, Capabilities: caps, Token: token, BootstrapToken: bootstrapToken, CredentialStateFile: credStateFile, RequireDurableReceipts: true, WorkBase: filepath.Join(dataDir, "work"), Workspace: workspace, Workspaces: bindings.Clone(), ShutdownGracePeriod: 30 * time.Second}, executor)
	if err != nil {
		fmt.Fprintln(os.Stderr, "worker stopped:", err)
		return 1
	}
	return 0
}

// workerReadiness is shared by local status and doctor diagnostics.
func workerReadiness(dataDir, adaptersDir string) ([]workers.RemoteCapability, error) {
	if dataDir == "" {
		dataDir = defaultRuntime()
	}
	settings, err := localWorkerSettings(dataDir)
	if err != nil {
		return nil, err
	}
	if adaptersDir == "" {
		adaptersDir = settings.Adapters
	}
	if adaptersDir == "" {
		adaptersDir = filepath.Join(dataDir, "libexec", "muxlio", "adapters")
	}
	caps, err := discoverCapabilities(adaptersDir)
	if err != nil {
		return nil, err
	}
	executor := workers.NewScriptExecutor(adaptersDir, filepath.Join(dataDir, "work"))
	executor.Executors = settings.Executors
	executor.WorkerEnv = settings.WorkerEnv
	executor.AgentHome = settings.AgentHome
	for i := range caps {
		report := executor.Probe(context.Background(), caps[i].Name)
		caps[i].Readiness = &report
	}
	return caps, nil
}

func cmdWorkerStatus(dataDir, adaptersDir string, jsonOut bool) int {
	caps, err := workerReadiness(dataDir, adaptersDir)
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	ok := len(caps) > 0
	for _, cap := range caps {
		if !cap.Readiness.Ready {
			ok = false
		}
	}
	if jsonOut {
		_ = json.NewEncoder(os.Stdout).Encode(caps)
	} else {
		for _, cap := range caps {
			fmt.Printf("%s ready=%t\n", cap.Name, cap.Readiness.Ready)
			for _, c := range cap.Readiness.Failed() {
				fmt.Printf("  %s: %s\n", c.Name, c.Message)
			}
		}
	}
	if !ok {
		return 1
	}
	return 0
}
