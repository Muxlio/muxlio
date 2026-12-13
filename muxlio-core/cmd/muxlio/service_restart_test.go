package main

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/muxlio/muxlio-core/internal/workers"
)

type restartTestEnv struct {
	runtimeDir string
	configPath string
	config     serviceConfig
	baseline   serviceConfig
}

func writeRestartTestConfig(t *testing.T, path, body string) {
	t.Helper()
	if err := os.WriteFile(path, []byte(body), 0600); err != nil {
		t.Fatal(err)
	}
}

func loadRestartTestConfig(t *testing.T, path string) serviceConfig {
	t.Helper()
	cfg, err := loadServiceConfig(path)
	if err != nil {
		t.Fatal(err)
	}
	cfg.configPath = path
	return cfg
}

// newRestartTestEnv writes a config whose runtimeDir is the environment's own
// temporary directory, so receipts and runtime identity resolve inside the test.
func newRestartTestEnv(t *testing.T, extra string) restartTestEnv {
	t.Helper()
	runtimeDir := t.TempDir()
	configPath := filepath.Join(runtimeDir, "config.json")
	writeRestartTestConfig(t, configPath, fmt.Sprintf(`{"runtimeDir":%q,"token":"secret"%s}`, runtimeDir, extra))
	cfg := loadRestartTestConfig(t, configPath)
	return restartTestEnv{runtimeDir: cfg.RuntimeDir, configPath: configPath, config: cfg, baseline: cfg}
}

// withDaemonEnv pins the deployment owner probe for the duration of a test.
// owner "" stands for an unset or externally managed deployment.
func withDaemonEnv(t *testing.T, owner string) {
	t.Helper()
	old := os.Getenv("MUXLIO_DAEMON")
	oldProbe := probeRestartSupervisor
	t.Cleanup(func() {
		_ = os.Setenv("MUXLIO_DAEMON", old)
		probeRestartSupervisor = oldProbe
	})
	_ = os.Unsetenv("MUXLIO_DAEMON")
	if owner != "" {
		_ = os.Setenv("MUXLIO_DAEMON", owner)
	}
	probeRestartSupervisor = func() (string, string) {
		if owner == "" {
			return "", "this foreground or externally managed deployment does not expose a restart owner"
		}
		return owner, ""
	}
}

// TestReadConfiguredAuthTokenPrefersEnv pins the startup precedence
// (MUXLIO_TOKEN over the config file) for the shared token resolver, so
// env-sourced deployments resolve identically in restart validation, doctor,
// and profile paths.
func TestReadConfiguredAuthTokenPrefersEnv(t *testing.T) {
	configPath := filepath.Join(t.TempDir(), "config.json")
	if err := os.WriteFile(configPath, []byte(`{"token":"file-secret"}`), 0600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("MUXLIO_TOKEN", "")
	if got := readConfiguredAuthToken(configPath); got != "file-secret" {
		t.Fatalf("file token = %q, want file-secret", got)
	}
	t.Setenv("MUXLIO_TOKEN", "env-secret")
	if got := readConfiguredAuthToken(configPath); got != "env-secret" {
		t.Fatalf("env token = %q, want env-secret", got)
	}
	// A config carrying no token field still resolves from the environment.
	if err := os.WriteFile(configPath, []byte(`{}`), 0600); err != nil {
		t.Fatal(err)
	}
	if got := readConfiguredAuthToken(configPath); got != "env-secret" {
		t.Fatalf("env-only token = %q, want env-secret", got)
	}
}

// TestServiceRestartUIAcceptsEnvSourcedToken is the regression test for
// deployments whose running token comes from MUXLIO_TOKEN while the config
// file carries a different (or no) token: restart validation must compare
// against the env-resolved credential, exactly as startup resolved it.
func TestServiceRestartUIAcceptsEnvSourcedToken(t *testing.T) {
	env := newRestartTestEnv(t, "")
	t.Setenv("MUXLIO_TOKEN", "env-secret")
	withDaemonEnv(t, "daemon")
	var once bool
	requested := make(chan struct{}, 1)
	h := serviceRestartUI(http.NotFoundHandler(), &env.config, &env.baseline, "env-secret", "", func() int { return 0 }, func() {
		if !once {
			once = true
			requested <- struct{}{}
		}
	})
	w := httptest.NewRecorder()
	h.ServeHTTP(w, restartRequest("env-secret"))
	if w.Code != http.StatusAccepted {
		t.Fatalf("env-token restart status=%d body=%s", w.Code, w.Body.String())
	}
	select {
	case <-requested:
	case <-time.After(2 * time.Second):
		t.Fatal("shutdown was not requested")
	}
}

func restartRequest(token string) *http.Request {
	r := httptest.NewRequest(http.MethodPost, "/v1/system/restart", nil)
	if token != "" {
		r.Header.Set("Authorization", "Bearer "+token)
	}
	return r
}

func restartHandler(env restartTestEnv, token string, shutdown func()) http.Handler {
	return serviceRestartUI(http.NotFoundHandler(), &env.config, &env.baseline, token, "", func() int { return 0 }, shutdown)
}

func TestServiceRestartUIRejectsUnauthenticatedAndUnsupportedOwner(t *testing.T) {
	env := newRestartTestEnv(t, "")
	withDaemonEnv(t, "")
	called := false
	h := serviceRestartUI(http.NotFoundHandler(), &env.config, &env.baseline, "secret", "worker", func() int { return 2 }, func() { called = true })
	request := func(token string) *httptest.ResponseRecorder {
		w := httptest.NewRecorder()
		h.ServeHTTP(w, restartRequest(token))
		return w
	}
	if got := request(""); got.Code != http.StatusUnauthorized {
		t.Fatalf("unauthenticated status=%d", got.Code)
	}
	if got := request("wrong"); got.Code != http.StatusUnauthorized {
		t.Fatalf("wrong credential status=%d", got.Code)
	}
	if got := request("secret"); got.Code != http.StatusConflict || !strings.Contains(got.Body.String(), "unavailable") {
		t.Fatalf("unsupported owner status=%d body=%s", got.Code, got.Body.String())
	}
	if called {
		t.Fatal("restart callback ran for rejected requests")
	}
}

func TestServiceRestartUIReportsUnavailableForStandaloneDeployments(t *testing.T) {
	withDaemonEnv(t, "daemon")
	called := false
	h := serviceRestartUI(http.NotFoundHandler(), nil, nil, "secret", "worker", func() int { return 0 }, func() { called = true })
	w := httptest.NewRecorder()
	h.ServeHTTP(w, restartRequest("secret"))
	if w.Code != http.StatusConflict || !strings.Contains(w.Body.String(), "unavailable") {
		t.Fatalf("standalone status=%d body=%s", w.Code, w.Body.String())
	}
	if called {
		t.Fatal("restart callback ran for an unsupported deployment")
	}
}

func TestServiceRestartUIAcceptsOnceAndPersistsReceipt(t *testing.T) {
	env := newRestartTestEnv(t, "")
	withDaemonEnv(t, "launchd")
	var once bool
	requested := make(chan struct{}, 1)
	h := serviceRestartUI(http.NotFoundHandler(), &env.config, &env.baseline, "secret", "", func() int { return 3 }, func() {
		if !once {
			once = true
			requested <- struct{}{}
		}
	})
	call := func() *httptest.ResponseRecorder {
		w := httptest.NewRecorder()
		h.ServeHTTP(w, restartRequest("secret"))
		return w
	}
	first := call()
	if first.Code != http.StatusAccepted {
		t.Fatalf("first status=%d body=%s", first.Code, first.Body.String())
	}
	select {
	case <-requested:
	case <-time.After(time.Second):
		t.Fatal("restart callback was not requested")
	}
	second := call()
	if second.Code != http.StatusConflict || !strings.Contains(second.Body.String(), "already in progress") {
		t.Fatalf("concurrent status=%d body=%s", second.Code, second.Body.String())
	}
	var payload struct {
		Status    string         `json:"status"`
		Active    int            `json:"activeExecutions"`
		Operation restartReceipt `json:"operation"`
	}
	if err := json.Unmarshal(first.Body.Bytes(), &payload); err != nil {
		t.Fatal(err)
	}
	if payload.Status != "accepted" || payload.Active != 3 {
		t.Fatalf("unexpected response payload: %+v", payload)
	}
	if payload.Operation.Status != "accepted" || payload.Operation.DrainDeadline == "" || payload.Operation.InstancePID != os.Getpid() {
		t.Fatalf("unexpected receipt: %+v", payload.Operation)
	}
	receipt, ok := loadRestartReceipt(env.runtimeDir)
	if !ok || receipt.ID != payload.Operation.ID || receipt.Status != "accepted" {
		t.Fatalf("receipt not persisted: %+v ok=%v", receipt, ok)
	}
	// Any persisted in-progress receipt keeps blocking later restart requests.
	if err := writeRestartReceipt(env.runtimeDir, restartReceipt{ID: "prior", Status: "draining", InstancePID: os.Getpid() + 1, AcceptedAt: time.Now().UTC(), DrainDeadline: "10s"}); err != nil {
		t.Fatal(err)
	}
	if third := call(); third.Code != http.StatusConflict {
		t.Fatalf("receipt-blocked status=%d body=%s", third.Code, third.Body.String())
	}
}

func TestServiceRestartUIRejectsInvalidSelectedConfiguration(t *testing.T) {
	env := newRestartTestEnv(t, "")
	writeRestartTestConfig(t, env.configPath, fmt.Sprintf(`{"runtimeDir":%q,"token":"secret","shutdownGracePeriodSeconds":-1}`, env.runtimeDir))
	withDaemonEnv(t, "launchd")
	called := false
	h := serviceRestartUI(http.NotFoundHandler(), &env.config, &env.baseline, "secret", "", func() int { return 0 }, func() { called = true })
	w := httptest.NewRecorder()
	h.ServeHTTP(w, restartRequest("secret"))
	if w.Code != http.StatusConflict || !strings.Contains(w.Body.String(), "configuration is invalid") {
		t.Fatalf("status=%d body=%s", w.Code, w.Body.String())
	}
	if called {
		t.Fatal("restart callback ran for invalid configuration")
	}
}

func TestServiceRestartUIRejectsInvalidListenerConfiguration(t *testing.T) {
	env := newRestartTestEnv(t, "")
	writeRestartTestConfig(t, env.configPath, fmt.Sprintf(`{"runtimeDir":%q,"token":"secret","addr":"not-a-listener"}`, env.runtimeDir))
	withDaemonEnv(t, "launchd")
	called := false
	h := serviceRestartUI(http.NotFoundHandler(), &env.config, &env.baseline, "secret", "", func() int { return 0 }, func() { called = true })
	w := httptest.NewRecorder()
	h.ServeHTTP(w, restartRequest("secret"))
	if w.Code != http.StatusConflict || !strings.Contains(w.Body.String(), "listener configuration is invalid") {
		t.Fatalf("status=%d body=%s", w.Code, w.Body.String())
	}
	if called {
		t.Fatal("restart callback ran for invalid listener configuration")
	}
}

// TestServiceRestartUIRejectsConfigChangedDuringValidation pins the
// digest-before/digest-after guard: a concurrent edit landing between the
// handler's two config digests must fail closed, even when the edit leaves
// the parsed configuration identical (a trailing newline changes the bytes,
// hence the digest, but not the decoded config).
func TestServiceRestartUIRejectsConfigChangedDuringValidation(t *testing.T) {
	env := newRestartTestEnv(t, "")
	t.Setenv("MUXLIO_TOKEN", "")
	withDaemonEnv(t, "launchd")
	oldLoad := restartLoadConfig
	t.Cleanup(func() { restartLoadConfig = oldLoad })
	restartLoadConfig = func(path string) (serviceConfig, error) {
		cfg, err := loadServiceConfig(path)
		if err != nil {
			return cfg, err
		}
		raw, readErr := os.ReadFile(path)
		if readErr != nil {
			return cfg, readErr
		}
		if writeErr := os.WriteFile(path, append(raw, '\n'), 0600); writeErr != nil {
			return cfg, writeErr
		}
		return cfg, nil
	}
	called := false
	h := serviceRestartUI(http.NotFoundHandler(), &env.config, &env.baseline, "secret", "", func() int { return 0 }, func() { called = true })
	w := httptest.NewRecorder()
	h.ServeHTTP(w, restartRequest("secret"))
	if w.Code != http.StatusConflict || !strings.Contains(w.Body.String(), "configuration changed while the restart request was being validated") {
		t.Fatalf("status=%d body=%s", w.Code, w.Body.String())
	}
	if called {
		t.Fatal("restart callback ran for a configuration changed mid-validation")
	}
}

func TestServiceRestartUIRejectsRuntimeIdentityAndCredentialChanges(t *testing.T) {
	for _, tc := range []struct {
		name string
		body func(runtimeDir string) string
		want string
	}{
		{
			name: "addr change",
			body: func(runtimeDir string) string {
				return fmt.Sprintf(`{"runtimeDir":%q,"token":"secret","addr":"127.0.0.1:7699"}`, runtimeDir)
			},
			want: "addr",
		},
		{
			name: "runtime identity change",
			body: func(_ string) string {
				return fmt.Sprintf(`{"runtimeDir":%q,"token":"secret"}`, t.TempDir())
			},
			want: "runtimeDir",
		}, {
			name: "token change",
			body: func(runtimeDir string) string {
				return fmt.Sprintf(`{"runtimeDir":%q,"token":"rotated"}`, runtimeDir)
			},
			want: "authentication configuration changed",
		},
		{
			name: "token file change",
			body: func(runtimeDir string) string {
				return fmt.Sprintf(`{"runtimeDir":%q,"tokenFile":"other-token"}`, runtimeDir)
			},
			want: "authentication configuration changed",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			env := newRestartTestEnv(t, "")
			baseline := loadRestartTestConfig(t, env.configPath)
			writeRestartTestConfig(t, env.configPath, tc.body(env.runtimeDir))
			withDaemonEnv(t, "launchd")
			called := false
			h := serviceRestartUI(http.NotFoundHandler(), &env.config, &baseline, "secret", "", func() int { return 1 }, func() { called = true })
			w := httptest.NewRecorder()
			h.ServeHTTP(w, restartRequest("secret"))
			if w.Code != http.StatusConflict || !strings.Contains(w.Body.String(), tc.want) {
				t.Fatalf("status=%d body=%s want=%s", w.Code, w.Body.String(), tc.want)
			}
			if called {
				t.Fatal("restart callback ran for a rejected configuration change")
			}
		})
	}
}

func TestServiceRestartUIIgnoresServerPinnedWorkspaceIdentities(t *testing.T) {
	env := newRestartTestEnv(t, "")
	realWorkspace := filepath.Join(env.runtimeDir, "real-workspace")
	if err := os.MkdirAll(realWorkspace, 0700); err != nil {
		t.Fatal(err)
	}
	linkedWorkspace := filepath.Join(env.runtimeDir, "linked-workspace")
	if err := os.Symlink(realWorkspace, linkedWorkspace); err != nil {
		t.Fatal(err)
	}
	writeRestartTestConfig(t, env.configPath, fmt.Sprintf(`{"runtimeDir":%q,"token":"secret","workspaces":{"default":{"workerId":"local","path":%q}}}`, env.runtimeDir, linkedWorkspace))
	baseline := loadRestartTestConfig(t, env.configPath)
	pinned := loadRestartTestConfig(t, env.configPath)
	// The server pins local bindings to canonical paths at startup; those
	// pinned values must not look like operator edits.
	pinned.Workspaces = workers.WorkspaceRegistry{"default": {WorkerID: "local", Path: realWorkspace}}
	withDaemonEnv(t, "launchd")
	requested := make(chan struct{}, 1)
	h := serviceRestartUI(http.NotFoundHandler(), &pinned, &baseline, "secret", "", func() int { return 0 }, func() { requested <- struct{}{} })
	w := httptest.NewRecorder()
	h.ServeHTTP(w, restartRequest("secret"))
	if w.Code != http.StatusAccepted {
		t.Fatalf("pinned config rejected status=%d body=%s", w.Code, w.Body.String())
	}
	select {
	case <-requested:
	case <-time.After(time.Second):
		t.Fatal("restart callback was not requested")
	}
}

func TestServiceRestartUIGetReceiptEndpoint(t *testing.T) {
	env := newRestartTestEnv(t, "")
	withDaemonEnv(t, "launchd")
	h := restartHandler(env, "secret", func() {})
	get := func(token string) *httptest.ResponseRecorder {
		r := httptest.NewRequest(http.MethodGet, "/v1/system/restart", nil)
		if token != "" {
			r.Header.Set("Authorization", "Bearer "+token)
		}
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		return w
	}
	if got := get(""); got.Code != http.StatusUnauthorized {
		t.Fatalf("unauthenticated receipt read status=%d", got.Code)
	}
	if got := get("secret"); got.Code != http.StatusNotFound {
		t.Fatalf("missing receipt status=%d body=%s", got.Code, got.Body.String())
	}
	if err := writeRestartReceipt(env.runtimeDir, restartReceipt{ID: "op", Status: "ready", InstancePID: 1, NewInstancePID: 2, AcceptedAt: time.Now().UTC(), DrainDeadline: "10s", Message: "done"}); err != nil {
		t.Fatal(err)
	}
	got := get("secret")
	if got.Code != http.StatusOK {
		t.Fatalf("receipt read status=%d body=%s", got.Code, got.Body.String())
	}
	var receipt restartReceipt
	if err := json.Unmarshal(got.Body.Bytes(), &receipt); err != nil {
		t.Fatal(err)
	}
	if receipt.ID != "op" || receipt.Status != "ready" || receipt.NewInstancePID != 2 {
		t.Fatalf("unexpected receipt payload: %+v", receipt)
	}
	r := httptest.NewRequest(http.MethodPut, "/v1/system/restart", nil)
	r.Header.Set("Authorization", "Bearer secret")
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)
	if w.Code != http.StatusMethodNotAllowed {
		t.Fatalf("unsupported method status=%d", w.Code)
	}
}

func mustExecutable(t *testing.T) string {
	t.Helper()
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	return exe
}

func TestRestartReceiptTransitionsAndTerminalGuard(t *testing.T) {
	runtimeDir := t.TempDir()
	if _, ok := loadRestartReceipt(runtimeDir); ok {
		t.Fatal("missing receipt reported present")
	}
	if err := writeRestartReceipt(runtimeDir, restartReceipt{ID: "op", Status: "accepted", InstancePID: os.Getpid(), AcceptedAt: time.Now().UTC(), DrainDeadline: "10s"}); err != nil {
		t.Fatal(err)
	}
	updateRestartReceipt(runtimeDir, "draining", strings.Repeat("x", 400))
	receipt, ok := loadRestartReceipt(runtimeDir)
	if !ok || receipt.Status != "draining" {
		t.Fatalf("receipt not updated: %+v", receipt)
	}
	if len(receipt.Message) > 256 {
		t.Fatalf("receipt message not bounded: %d", len(receipt.Message))
	}
	// The instance that accepted the restart never advances its own receipt.
	advanceRestartReceipt(runtimeDir, []string{"draining"}, "recovering", "same instance")
	if receipt, _ = loadRestartReceipt(runtimeDir); receipt.Status != "draining" {
		t.Fatalf("same instance advanced receipt: %+v", receipt)
	}
	// A different instance records the restart and then its recovery.
	if err := writeRestartReceipt(runtimeDir, restartReceipt{ID: "op", Status: "draining", InstancePID: os.Getpid() + 1, AcceptedAt: time.Now().UTC(), DrainDeadline: "10s"}); err != nil {
		t.Fatal(err)
	}
	advanceRestartReceipt(runtimeDir, []string{"accepted", "draining", "restarted"}, "recovering", "restoring durable execution state")
	if receipt, _ = loadRestartReceipt(runtimeDir); receipt.Status != "recovering" || receipt.NewInstancePID != os.Getpid() {
		t.Fatalf("recovering transition failed: %+v", receipt)
	}
	advanceRestartReceipt(runtimeDir, []string{"recovering", "restarted"}, "ready", "recovery complete")
	if receipt, _ = loadRestartReceipt(runtimeDir); receipt.Status != "ready" {
		t.Fatalf("ready transition failed: %+v", receipt)
	}
	// Terminal outcomes survive later writers.
	updateRestartReceipt(runtimeDir, "draining", "stale writer")
	advanceRestartReceipt(runtimeDir, []string{"draining"}, "recovering", "stale writer")
	if receipt, _ = loadRestartReceipt(runtimeDir); receipt.Status != "ready" {
		t.Fatalf("terminal receipt downgraded: %+v", receipt)
	}
	markRestartOutcome(serviceConfig{RuntimeDir: runtimeDir}, "failed", "late failure")
	if receipt, _ = loadRestartReceipt(runtimeDir); receipt.Status != "ready" {
		t.Fatalf("terminal receipt downgraded by controller marker: %+v", receipt)
	}
	// An unrelated runtime directory is never marked.
	absent := t.TempDir()
	markRestartOutcome(serviceConfig{RuntimeDir: absent}, "failed", "no receipt")
	if _, ok := loadRestartReceipt(absent); ok {
		t.Fatal("receipt created for a runtime without one")
	}
}

func TestServiceRestartMarksReceiptFailedWhenActivationIsFenced(t *testing.T) {
	env := newRestartTestEnv(t, "")
	if err := os.WriteFile(filepath.Join(env.runtimeDir, recoveryPending), nil, 0600); err != nil {
		t.Fatal(err)
	}
	if err := writeRestartReceipt(env.runtimeDir, restartReceipt{ID: "op", Status: "draining", InstancePID: os.Getpid() + 1, AcceptedAt: time.Now().UTC(), DrainDeadline: "10s"}); err != nil {
		t.Fatal(err)
	}
	if code := cmdServiceRestart([]string{"--config", env.configPath}); code != 1 {
		t.Fatalf("restart exit=%d", code)
	}
	receipt, ok := loadRestartReceipt(env.runtimeDir)
	if !ok || receipt.Status != "failed" || !strings.Contains(receipt.Message, "restart rejected") {
		t.Fatalf("fenced restart receipt: %+v ok=%v", receipt, ok)
	}
}

// TestFailOwnedRestartReceipt pins the startup-failure path: only a
// receipt this process owns (its PID recorded as the accepting or the new
// instance) moves to failed, and only while in progress or ready — a
// stale "ready" from a dead listener must not survive, but terminal and
// foreign receipts are untouched.
func TestFailOwnedRestartReceipt(t *testing.T) {
	self := os.Getpid()
	cases := []struct {
		name    string
		receipt restartReceipt
		want    string
	}{
		{"owned ready becomes failed", restartReceipt{ID: "op", Status: "ready", InstancePID: 1, NewInstancePID: self, AcceptedAt: time.Now().UTC()}, "failed"},
		{"owned in-progress becomes failed", restartReceipt{ID: "op", Status: "recovering", InstancePID: self, AcceptedAt: time.Now().UTC()}, "failed"},
		{"foreign ready untouched", restartReceipt{ID: "op", Status: "ready", InstancePID: 1, NewInstancePID: 2, AcceptedAt: time.Now().UTC()}, "ready"},
		{"owned terminal untouched", restartReceipt{ID: "op", Status: "failed", Message: "original", InstancePID: self, AcceptedAt: time.Now().UTC()}, "failed"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			runtimeDir := t.TempDir()
			if err := writeRestartReceipt(runtimeDir, tc.receipt); err != nil {
				t.Fatal(err)
			}
			failOwnedRestartReceipt(runtimeDir, "listener died after restart")
			got, ok := loadRestartReceipt(runtimeDir)
			if !ok || got.Status != tc.want {
				t.Fatalf("status=%q ok=%v, want %q (receipt %+v)", got.Status, ok, tc.want, got)
			}
			if tc.want == "failed" && tc.receipt.Message == "" && !strings.Contains(got.Message, "listener died") {
				t.Fatalf("failure message not recorded: %q", got.Message)
			}
			if tc.receipt.Message != "" && got.Message != tc.receipt.Message {
				t.Fatalf("terminal receipt message overwritten: %q", got.Message)
			}
		})
	}
}

func TestRestartInProgressStatuses(t *testing.T) {
	for _, status := range []string{"accepted", "draining", "recovering", "restarted"} {
		if !restartInProgress(status) {
			t.Fatalf("%q must block a new restart", status)
		}
	}
	for _, status := range []string{"ready", "failed", "", "unknown"} {
		if restartInProgress(status) {
			t.Fatalf("%q must not block a new restart", status)
		}
	}
}
