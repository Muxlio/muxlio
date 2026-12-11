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
	pinned.Workspace = realWorkspace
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

func TestForegroundSupervisorRequiresKeepAliveOwner(t *testing.T) {
	plistPath := filepath.Join(t.TempDir(), "io.muxlio.service.plist")
	if owner, detail := foregroundSupervisor(plistPath, true); owner != "" || !strings.Contains(detail, "supervisor configuration") {
		t.Fatalf("missing plist owner=%q detail=%q", owner, detail)
	}
	exeBase := filepath.Base(mustExecutable(t))
	owned := fmt.Sprintf(`<?xml version="1.0"?><plist><dict><key>KeepAlive</key><true/><key>ProgramArguments</key><array><string>/opt/muxlio/bin/%s</string></array></dict></plist>`, exeBase)
	if err := os.WriteFile(plistPath, []byte(owned), 0600); err != nil {
		t.Fatal(err)
	}
	if owner, detail := foregroundSupervisor(plistPath, false); owner != "" || !strings.Contains(detail, "not supervised") {
		t.Fatalf("unsupervised owner=%q detail=%q", owner, detail)
	}
	if owner, detail := foregroundSupervisor(plistPath, true); owner != "launchd" || detail != "" {
		t.Fatalf("supervised owner=%q detail=%q", owner, detail)
	}
	keepAliveDisabled := strings.Replace(owned, "<key>KeepAlive</key><true/>", "<key>KeepAlive</key><false/>", 1)
	if err := os.WriteFile(plistPath, []byte(keepAliveDisabled), 0600); err != nil {
		t.Fatal(err)
	}
	if owner, detail := foregroundSupervisor(plistPath, true); owner != "" || !strings.Contains(detail, "not configured to restart") {
		t.Fatalf("keepalive-disabled owner=%q detail=%q", owner, detail)
	}
	foreignBinary := strings.Replace(owned, "/opt/muxlio/bin/"+exeBase, "/opt/muxlio/bin/some-other-binary", 1)
	if err := os.WriteFile(plistPath, []byte(foreignBinary), 0600); err != nil {
		t.Fatal(err)
	}
	if owner, detail := foregroundSupervisor(plistPath, true); owner != "" || !strings.Contains(detail, "does not own this service binary") {
		t.Fatalf("foreign binary owner=%q detail=%q", owner, detail)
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
