package workers

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/muxlio/muxlio-adapters/contract"
	"github.com/muxlio/muxlio-core/internal/diagnostic"
	"github.com/muxlio/muxlio-core/internal/identity"
	"github.com/muxlio/muxlio-core/internal/runtimefiles"
	"github.com/muxlio/muxlio-core/internal/sandbox"
	"github.com/muxlio/muxlio-core/internal/telemetry"
)

// ScriptExecutor dispatches execute requests to per-executor shell scripts.
//
// Executor names map to executable filenames by replacing "/" with "-".
//
// The script receives a JSON object on stdin:
//
//	{ ...ExecuteRequest fields..., "workDir": "/path/to/scratch" }
//
// The script must write an ExecuteResult JSON object to stdout:
//
//	{ "outputs": { "portName": <any> }, "error": "" }
//
// If a declared output port has a "path" in its OutputDecl and the script
// wrote that file to workDir, ScriptExecutor reads it automatically and
// populates the port with { "mime", "path", "data" } if the script didn't
// already set it.
//
// Non-zero exit or invalid stdout JSON is treated as an executor error
// (returned in ExecuteResult.Error, not as a Go error).
type ScriptExecutor struct {
	WorkerID        string
	sessionInstance string
	adapterDir      string
	workBase        string
	// Workspaces is owned by this executor: assign a Clone() of any
	// shared registry, never a map another component may mutate or
	// re-sync. It is read on every execution (authorization + trusted
	// executable checks), concurrently with other attempts.
	Workspaces WorkspaceRegistry
	Workspace  string
	// AgentHome sets HOME for native executor processes. Isolated processes
	// always keep their scratch HOME.
	AgentHome string
	Timeout   time.Duration
	Context   context.Context
	// Executors contains local operator permissions and environment settings.
	Executors map[string]ExecutorConfig
	// WorkerEnv supplies shared native execution settings, below executor overrides.
	WorkerEnv map[string]string
	// ProtectedStatePaths lists supervisor credential/state files or directories
	// that must never overlap adapterDir, scratch workDir, or mounted workspaces.
	ProtectedStatePaths []string
	// SupervisorIsolation records whether an OS/user/mount/container boundary
	// isolates supervisor credentials ("enforced" or "trusted-sandbox-only").
	SupervisorIsolation string
}

// isolationPolicy uses the shared sandbox contract.
type isolationPolicy = sandbox.Policy

// NewScriptExecutor creates a ScriptExecutor.
//   - adapterDir: directory containing adapter scripts (e.g. ~/.muxlio/adapters)
//   - workBase:   base directory for per-invocation scratch dirs (e.g. ~/.muxlio/work)
func NewScriptExecutor(adapterDir, workBase string) *ScriptExecutor {
	// Resolve to absolute path so exec.Command works regardless of process cwd.
	if abs, err := filepath.Abs(adapterDir); err == nil {
		adapterDir = abs
	}
	if abs, err := filepath.Abs(workBase); err == nil {
		workBase = abs
	}
	return &ScriptExecutor{adapterDir: adapterDir, workBase: workBase, sessionInstance: identity.New()}
}

// NewAttempt returns a runner with independent lifecycle settings. Operator
// configuration is immutable for the lifetime of a worker, but the attempt
// still owns its workspace registry: the shallow struct copy would otherwise
// share the template's map, so a later writer on either side could retarget
// (or race with) the other's execution-time authorization reads.
func (s *ScriptExecutor) NewAttempt() Executor {
	clone := *s
	clone.Workspaces = s.Workspaces.Clone()
	return &clone
}

func (s *ScriptExecutor) attemptContext(req ExecuteRequest) (context.Context, context.CancelFunc) {
	timeout := s.Timeout
	if timeout <= 0 {
		timeout = 10 * time.Minute
	}
	if seconds := s.Executors[req.Executor].TimeoutSeconds; seconds > 0 {
		timeout = time.Duration(seconds) * time.Second
	}
	parent := req.Context
	if parent == nil {
		parent = s.Context
	}
	if parent == nil {
		parent = context.Background()
	}
	return context.WithTimeout(parent, timeout)
}

// scriptPath converts an executor name to an absolute script path.
func (s *ScriptExecutor) scriptPath(executor string) string {
	if cfg, ok := s.Executors[executor]; ok && strings.TrimSpace(cfg.ExecutablePath) != "" {
		return strings.TrimSpace(cfg.ExecutablePath)
	}
	name := strings.ReplaceAll(executor, "/", "-")
	return filepath.Join(s.adapterDir, name)
}

// Execute implements Executor.
func (s *ScriptExecutor) Execute(req ExecuteRequest) (result ExecuteResult, executionErr error) {
	if req.ApprovalExpiresAt != nil && !time.Now().Before(*req.ApprovalExpiresAt) && req.Action == "" {
		return ExecuteResult{Error: "exact-input approval expired before execution"}, nil
	}
	if req.Context == nil {
		req.Context = s.Context
	}
	ctx, end := telemetry.Start(req.Context, "execute_tool", telemetry.AttemptAttributes(req.RunID, req.ActivationID, req.AttemptID, req.Executor)...)
	req.Context = ctx
	defer func() {
		end(executionErr != nil || result.Error != "")
	}()
	started := time.Now()
	req, resolveErr := s.resolveSecrets(req)
	if resolveErr != nil {
		return ExecuteResult{Error: resolveErr.Error()}, nil
	}
	result, err := s.executeSession(req)
	telemetry.Duration(ctx, "muxlio.adapter.duration", time.Since(started), req.Executor)
	result, err = sanitizeExecution(result, err, executionSecrets(req))
	// Duration is only meaningful after a successful launch. Pre-launch
	// rejection must not fabricate executionDurationMs.
	if result.WorkerStartedAt != nil {
		elapsed := time.Since(*result.WorkerStartedAt).Milliseconds()
		if elapsed < 0 {
			elapsed = 0
		}
		result.ExecutionDurationMS = &elapsed
	}
	return result, err
}

func (s *ScriptExecutor) execute(req ExecuteRequest, preparedWorkspace *string) (ExecuteResult, error) {
	if err := ValidateWorkspaceContract(req.WorkspaceMode, req.ConcurrencyKeys); err != nil {
		return ExecuteResult{Error: err.Error()}, nil
	}
	if (len(req.ConcurrencyKeys) > 0 || req.WorkspaceMode == "shared-write") && !req.resourcesAdmitted {
		return ExecuteResult{Error: "exclusive concurrency keys require coordinator worker admission; submit this task to a coordinator"}, nil
	}
	var workspaceErr error
	req, workspaceErr = ApplyAuthorizedWorkspace(req, s.WorkerID, s.Workspaces, s.Workspace)
	if workspaceErr != nil {
		return ExecuteResult{Error: workspaceErr.Error()}, nil
	}
	var guardErr error
	req, guardErr = GuardRequest(req)
	if guardErr != nil {
		return ExecuteResult{Error: guardErr.Error()}, nil
	}
	allowed, policyErr := s.CanExecute(req.Executor)
	if policyErr != nil {
		return ExecuteResult{}, policyErr
	}
	if !allowed {
		return ExecuteResult{Error: "executor host execution denied by worker policy"}, nil
	}
	script := s.scriptPath(req.Executor)
	cfg := s.Executors[req.Executor]
	if req.ProtectedExecutablePath != "" && filepath.Clean(script) != req.ProtectedExecutablePath {
		return ExecuteResult{Error: "worker executable path does not match the protected profile"}, nil
	}
	expectedDigest := cfg.ExecutableSHA256
	if req.ProtectedExecutableSHA256 != "" {
		if configured := strings.TrimPrefix(strings.ToLower(strings.TrimSpace(expectedDigest)), "sha256:"); configured != "" && configured != req.ProtectedExecutableSHA256 {
			return ExecuteResult{Error: "worker executable digest does not match the protected profile"}, nil
		}
		expectedDigest = req.ProtectedExecutableSHA256
	}
	if cfg.ExecutablePath != "" || expectedDigest != "" || req.ProtectedExecutablePath != "" {
		wsPaths := []string{s.Workspace, req.Workspace}
		for _, wb := range s.Workspaces {
			wsPaths = append(wsPaths, wb.Path)
		}
		verified, err := VerifyTrustedExecutable(script, expectedDigest, wsPaths)
		if err != nil {
			return ExecuteResult{Error: err.Error()}, nil
		}
		script = verified
	}
	if _, err := os.Stat(script); err != nil {
		d := diagnostic.New("MUXLIO_ADAPTER_NOT_FOUND", "runtime", fmt.Sprintf("no adapter for executor %q (expected script at %s)", req.Executor, script), "Install the executor adapter in the configured adapters directory or correct the executor name.")
		d.Expected = script
		d.Actual = "adapter unavailable"
		return ExecuteResult{}, &d
	}

	// Verify adapter capabilities before dispatch. Unsupported capabilities are
	// reported as explicit executor errors, never silently emulated.
	manifest, manifestErr := loadAdapterManifest(script)
	if manifestErr != nil {
		return ExecuteResult{Error: manifestErr.Error()}, nil
	}

	if capErr := CheckAdapterCapabilities(req, manifest); capErr != nil {
		return ExecuteResult{}, incompatibleRequirements(req, manifest, capErr)
	}

	// Keep each attempt's workspace under the run so incidental agent files
	// (notes, scratch output, CLI diagnostics) cannot land in the source repo.
	// Older/direct callers without execution IDs retain an isolated temp dir.
	workDir := req.attemptScratch
	if workDir == "" {
		var err error
		workDir, err = newAttemptScratch(req, s.workBase)
		if err != nil {
			return ExecuteResult{}, err
		}
	}

	if err := ValidateSupervisorCredentialBoundary(s.ProtectedStatePaths, s.adapterDir, s.workBase, workDir, req.Workspace); err != nil {
		return ExecuteResult{Error: err.Error()}, nil
	}

	if req.preparedWorkspace != "" {
		var prepareErr error
		req, prepareErr = applyPreparedWorkspace(req, req.preparedWorkspace)
		if prepareErr != nil {
			return ExecuteResult{Error: prepareErr.Error()}, nil
		}
	} else {
		var prepareErr error
		req, prepareErr = prepareAttemptWorkspace(req, workDir)
		if prepareErr != nil {
			return ExecuteResult{Error: prepareErr.Error()}, nil
		}
	}
	if preparedWorkspace != nil && req.WorkspaceMode == "snapshot" {
		*preparedWorkspace = req.Workspace
	}

	if req.Environment != nil {
		probeContext := req.Context
		if probeContext == nil {
			probeContext = s.Context
		}
		if probeContext == nil {
			probeContext = context.Background()
		}
		report := s.probe(probeContext, req.Executor, func() (sandbox.Launch, error) {
			return s.launch(req, script, workDir, "--muxlio-probe")
		})
		if !report.Ready {
			return ExecuteResult{Error: "pinned environment readiness failed"}, nil
		}
		if err := req.Environment.CheckRunners(report.RunnerVersions()); err != nil {
			return ExecuteResult{Error: err.Error()}, nil
		}
	}

	// Use the shared wire envelope; worker scheduling and policy stay local.
	stdin, err := json.Marshal(contract.Request{
		Authorization: s.Executors[req.Executor].Authorization,
		TraceContext:  telemetry.Inject(req.Context),
		Executor:      req.Executor, ExecutorVersion: req.ExecutorVersion, Environment: req.Environment,
		ContractVersion: req.ContractVersion, RequiredCapabilities: req.RequiredCapabilities,
		Action: req.Action, OperationAttemptID: req.OperationAttemptID, Effect: req.Effect, IdempotencyKey: req.IdempotencyKey,
		SessionInputs: req.SessionInputs, Session: req.Session, RemoteTask: req.RemoteTask,
		Workspace: req.Workspace, WorkDir: workDir,
		HostExecutionAllowed: s.Executors[req.Executor].ExplicitlyAllowed(),
		RunID:                req.RunID, ActivationID: req.ActivationID, AttemptID: req.AttemptID,
		Task: req.Task, Params: req.Params, Inputs: req.Inputs, Outputs: req.Outputs,
		Secrets: req.Secrets, ScopePath: req.ScopePath, NodeID: req.NodeID,
	})
	if err != nil {
		return ExecuteResult{}, fmt.Errorf("muxlio: marshalling script input: %w", err)
	}

	launch, err := s.launch(req, script, workDir)
	if err != nil {
		var envErr *executorEnvironmentError
		if errors.As(err, &envErr) {
			return ExecuteResult{}, envErr.Err
		}
		return ExecuteResult{Error: err.Error()}, nil
	}
	if launch.Cleanup != nil {
		defer launch.Cleanup()
	}
	cmd := launch.Command
	ctx, cancel := s.attemptContext(req)
	defer cancel()
	configureProcess(cmd)
	cmd.Stdin = bytes.NewReader(stdin)
	cmd.Dir = workDir

	logCleanup, err := startAdapterLogPump(cmd, req)
	if err != nil {
		return ExecuteResult{}, fmt.Errorf("muxlio: adapter log stream: %w", err)
	}
	defer logCleanup()

	stdout := boundedBuffer{limit: 4 << 20}
	stderr := boundedBuffer{limit: 64 << 10}
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr

	workerStarted, runErr := runProcess(ctx, cmd)
	withLaunch := func(r ExecuteResult) ExecuteResult {
		if !workerStarted.IsZero() {
			started := workerStarted
			r.WorkerStartedAt = &started
		}
		return r
	}
	secrets := executionSecrets(req)
	if ctx.Err() != nil {
		return withLaunch(ExecuteResult{Error: "adapter execution timed out or cancelled", Logs: stderr.redacted(secrets)}), nil
	}
	if runErr != nil && stdout.Len() == 0 {
		// Script failed with no stdout — surface stderr as executor error.
		return withLaunch(ExecuteResult{
			Error: fmt.Sprintf("adapter %q failed: %v", req.Executor, runErr), Logs: stderr.redacted(secrets),
		}), nil
	}

	// Parse stdout as ExecuteResult.
	result, err := contract.ParseResult(stdout.Bytes())
	if err != nil {
		return withLaunch(ExecuteResult{
			Error: fmt.Sprintf("adapter %q returned invalid JSON: %v\nstdout: %s\nstderr: %s",
				req.Executor, err, boundedLog(stdout.redacted(secrets)), stderr.redacted(secrets)), Logs: stderr.redacted(secrets),
		}), nil
	}
	result = withLaunch(result)
	result.Error = RedactSecrets(result.Error, secrets)
	if result.Reconciliation != nil {
		result.Reconciliation.Reason = diagnostic.Redact(RedactSecrets(result.Reconciliation.Reason, secrets))
	}
	if runErr != nil {
		result.Error = fmt.Sprintf("adapter %q failed: %v", req.Executor, runErr)
	}
	result.Logs = boundedLog(RedactSecrets(result.Logs, secrets) + stderr.redacted(secrets))
	if req.WorkspaceMode == "shared-write" {
		result.Logs = "[muxlio shared writable workspace: exclusive workspace reservation admitted]\n" + result.Logs
	}
	boundaries, _ := json.Marshal(launch.Capabilities)
	result.Logs = "[muxlio sandbox boundaries: " + string(boundaries) + "]\n" + result.Logs
	result.Logs = boundedLog(result.Logs)
	if result.RemoteTask != nil && result.RemoteTask.Pending {
		// cmd.Run has returned: the local process is fully supervised through
		// exit. Remote output files do not exist until a later completed poll.
		return result, nil
	}

	// Auto-populate any declared output port whose file the script wrote to workDir.
	if result.Outputs == nil {
		result.Outputs = make(map[string]any)
	}
	for port, decl := range req.Outputs {
		if _, ok := result.Outputs[port]; ok {
			// Returned JSON values are authoritative, including objects with data fields.
			continue
		}
		name := decl.Path
		if name == "" {
			name = port
		}
		fullPath := filepath.Join(workDir, name)
		resolved, resolveErr := filepath.EvalSymlinks(fullPath)
		if resolveErr != nil {
			continue
		}
		rel, relErr := filepath.Rel(workDir, resolved)
		if relErr != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
			return ExecuteResult{Error: "adapter output escapes scratch directory"}, nil
		}
		file, err := openRegular(func(flag int) (*os.File, error) { return os.OpenFile(resolved, flag, 0) })
		if errors.Is(err, errNotRegularFile) {
			return ExecuteResult{Error: fmt.Sprintf("adapter output %q is not a regular file", port)}, nil
		}
		if err != nil {
			continue // file not present — script may not have produced it
		}
		data, err := io.ReadAll(io.LimitReader(file, (4<<20)+1))
		_ = file.Close()
		if err != nil {
			return ExecuteResult{Error: "cannot read adapter output"}, nil
		}
		if len(data) > 4<<20 {
			return ExecuteResult{Error: "adapter output exceeds 4 MiB limit"}, nil
		}
		// Only pathless ports are JSON results; file artifacts retain their bytes.
		if decl.Path == "" {
			var parsed any
			if err := contract.DecodeJSON(data, &parsed); err == nil {
				result.Outputs[port] = parsed
			} else {
				result.Outputs[port] = string(data)
				if result.OutputErrors == nil {
					result.OutputErrors = make(map[string]string)
				}
				result.OutputErrors[port] = fmt.Sprintf("result port must contain JSON: %v", err)
			}
			continue
		}
		result.Outputs[port] = map[string]any{
			"mime": decl.Mime,
			"path": fullPath,
			"data": string(data),
		}
	}

	return result, nil
}

func safePathPart(value string) string { return runtimefiles.PathPart(value) }

// launch delegates all runtime protocols and boundary descriptions to sandbox.
func (s *ScriptExecutor) launch(req ExecuteRequest, script, workDir string, arguments ...string) (sandbox.Launch, error) {
	if err := ValidatePermissions(req); err != nil {
		return sandbox.Launch{}, err
	}
	var params struct {
		Isolation *isolationPolicy `json:"isolation"`
	}
	if len(req.Params) > 0 {
		if err := json.Unmarshal(req.Params, &params); err != nil {
			return sandbox.Launch{}, fmt.Errorf("invalid execute params: %w", err)
		}
	}
	policy := isolationPolicy{Mode: "trusted-native"}
	if params.Isolation != nil {
		policy = *params.Isolation
	}
	authorization := s.Executors[req.Executor].Authorization
	if err := authorization.Validate(); err != nil {
		return sandbox.Launch{}, err
	}
	if authorization != nil && authorization.Isolation == "required" && policy.Mode != "required" {
		return sandbox.Launch{}, fmt.Errorf("operator authorization requires enforced isolation")
	}
	if s.SupervisorIsolation == "trusted-sandbox-only" && RequestRequiresSupervisorIsolation(req) {
		return sandbox.Launch{}, fmt.Errorf("supervisor isolation is trusted-sandbox-only; execution requiring enforced isolation fails closed")
	}
	if err := ValidateSupervisorCredentialBoundary(s.ProtectedStatePaths, s.adapterDir, workDir, req.Workspace); err != nil {
		return sandbox.Launch{}, err
	}
	env, err := s.environment(workDir, policy.Mode == "required", req.Executor)
	if err != nil {
		return sandbox.Launch{}, &executorEnvironmentError{Err: err}
	}
	env = req.Environment.FilterEnvironment(env)
	launch, err := sandbox.Start(sandbox.Config{Script: script, AdapterDir: s.adapterDir, Scratch: workDir,
		Workspace: req.Workspace, WorkspaceMode: req.WorkspaceMode, Environment: env, Arguments: arguments}, policy)
	if err == nil {
		launch.Command.Dir = workDir
	}
	return launch, err
}

// Invalid operator configuration remains a runner error, distinct from a
// request that cannot be satisfied by an isolation backend.
type executorEnvironmentError struct{ Err error }

func (e *executorEnvironmentError) Error() string { return e.Err.Error() }
func (e *executorEnvironmentError) Unwrap() error { return e.Err }

func (s *ScriptExecutor) command(req ExecuteRequest, script, workDir string) (*exec.Cmd, bool, error) {
	launch, err := s.launch(req, script, workDir)
	return launch.Command, launch.Capabilities.Isolated(), err
}

// RedactSecrets replaces every complete occurrence of a secret value.
func RedactSecrets(value string, secrets map[string]string) string {
	return redactSecrets(value, secrets, false)
}

// redactTruncatedSecrets also redacts a trailing secret prefix. Use it only
// for values cut at a byte limit, which may end halfway through a secret.
func redactTruncatedSecrets(value string, secrets map[string]string) string {
	return redactSecrets(value, secrets, true)
}

func redactSecrets(value string, secrets map[string]string, truncated bool) string {
	values := make([]string, 0, len(secrets))
	for _, secret := range secrets {
		values = append(values, secret)
	}
	sort.Slice(values, func(i, j int) bool { return len(values[i]) > len(values[j]) })
	for _, secret := range values {
		if secret != "" {
			value = strings.ReplaceAll(value, secret, "[REDACTED]")
		}
	}
	if !truncated {
		return value
	}
	for _, secret := range values {
		for n := len(secret) - 1; n > 0; n-- {
			if strings.HasSuffix(value, secret[:n]) {
				return strings.TrimSuffix(value, secret[:n]) + "[REDACTED]"
			}
		}
	}
	return value
}

const MaxLogBytes = 64 << 10

func boundedLog(s string) string {
	if len(s) > MaxLogBytes {
		return s[:utf8Cut(s, MaxLogBytes)] + "\n[truncated]"
	}
	return s
}

// utf8Cut returns the largest length <= n that does not split a UTF-8
// sequence of s. Invalid bytes are cut like single bytes.
func utf8Cut[T string | []byte](s T, n int) int {
	if n >= len(s) {
		return len(s)
	}
	for cut := n; cut >= 0 && cut > n-utf8.UTFMax; cut-- {
		if cut == 0 || utf8.RuneStart(s[cut]) {
			return cut
		}
	}
	return n
}

type boundedBuffer struct {
	bytes.Buffer
	limit     int
	truncated bool
}

func (b *boundedBuffer) Write(p []byte) (int, error) {
	n := len(p)
	if b.truncated {
		return n, nil
	}
	if remaining := max(b.limit-b.Len(), 0); len(p) > remaining {
		b.truncated = true
		p = p[:utf8Cut(p, remaining)]
	}
	_, _ = b.Buffer.Write(p)
	return n, nil
}

func (b *boundedBuffer) redacted(secrets map[string]string) string {
	if b.truncated {
		return redactTruncatedSecrets(b.String(), secrets)
	}
	return RedactSecrets(b.String(), secrets)
}

func (s *ScriptExecutor) environment(workDir string, isolated bool, executor string) ([]string, error) {
	home := workDir
	if s.AgentHome != "" {
		if !filepath.IsAbs(s.AgentHome) {
			return nil, fmt.Errorf("agent home must be an absolute existing directory")
		}
		info, homeErr := os.Stat(s.AgentHome)
		if homeErr != nil || !info.IsDir() {
			return nil, fmt.Errorf("agent home must be an absolute existing directory")
		}
		if !isolated {
			home = s.AgentHome
		}
	} else if !isolated {
		// Native processes use the operator's home unless explicitly configured.
		// Isolated processes retain the scratch HOME.
		if h, err := os.UserHomeDir(); err == nil && h != "" {
			home = h
		}
	}
	env := []string{"PATH=" + os.Getenv("PATH"), "HOME=" + home, "TMPDIR=" + workDir, "LANG=C.UTF-8"}
	if !isolated {
		if err := ValidateWorkerEnv(s.WorkerEnv); err != nil {
			return nil, fmt.Errorf("workerEnv: %w", err)
		}
		config := s.Executors[executor]
		if err := ValidateExecutorConfigs(map[string]ExecutorConfig{executor: config}); err != nil {
			return nil, err
		}
		merged := make(map[string]string, len(s.WorkerEnv)+len(config.Env))
		for key, value := range s.WorkerEnv {
			merged[key] = value
		}
		for key, value := range config.Env {
			merged[key] = value
		}
		for key, value := range merged {
			if strings.HasPrefix(key, "MUXLIO_WORKER_") || key == "MUXLIO_TOKEN" || key == "MUXLIO_BOOTSTRAP_TOKEN" {
				return nil, fmt.Errorf("supervisor credential environment variable %q cannot be passed to child processes", key)
			}
			prefix := key + "="
			for i := 0; i < len(env); i++ {
				if strings.HasPrefix(env[i], prefix) {
					env = append(env[:i], env[i+1:]...)
					break
				}
			}
			env = append(env, prefix+value)
		}
	}
	return env, nil
}
