package main

import (
	"database/sql"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/muxlio/muxlio-core/internal/workers"
)

func TestReleaseUpgradeRemovesObsoleteAdapter(t *testing.T) {
	repoRoot, err := filepath.Abs("../../..")
	if err != nil {
		t.Fatal(err)
	}
	prefix := filepath.Join(t.TempDir(), "runtime with spaces")
	adapters := filepath.Join(prefix, "libexec", "muxlio", "adapters")
	if err := os.MkdirAll(adapters, 0o755); err != nil {
		t.Fatal(err)
	}
	obsolete := filepath.Join(adapters, "command-go-test")
	custom := filepath.Join(adapters, "custom-tool")
	config := filepath.Join(prefix, "config.json")
	for _, path := range []string{obsolete, custom} {
		if err := os.WriteFile(path, []byte("preserve existing content\n"), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(config, []byte(`{"capabilities":["agent/antigravity","custom/tool"],"executors":{"agent/antigravity":{"allow":false}},"token":"preserve-existing-token","custom":{"keep":true}}`), 0600); err != nil {
		t.Fatal(err)
	}
	// Exercise the real installer with a stub compiler: this test concerns
	// upgrades and discovery, without rebuilding every Go binary in the suite.
	stubDir := t.TempDir()
	goBinary, err := exec.LookPath("go")
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("MUXLIO_TEST_GO", goBinary)
	stub := `#!/bin/sh
if [ "$1" = run ]; then exec "$MUXLIO_TEST_GO" "$@"; fi
while [ "$#" -gt 0 ]; do
  case "$1" in
    -ldflags) shift; version="${1#*=}" ;;
    -o) shift; output="$1" ;;
  esac
  shift
done
case "$output" in
  */"${MUXLIO_FAIL_ADAPTER:-unused}") exit 31 ;;
  */bin/muxlio) message="muxlio $version (Plan IR v1.0)" ;;
  */bin/muxlio-mcp) message="$version" ;;
  *) message="$version" ;;
esac
case "$output" in
  */agent-codex) [ "${MUXLIO_FAIL_VERSION:-}" = 1 ] && message=wrong-version ;;
esac
printf '#!/bin/sh\nprintf "%%s\\n" "%s"\n' "$message" > "$output"
chmod +x "$output"
exit 0
`
	if err := os.WriteFile(filepath.Join(stubDir, "go"), []byte(stub), 0o755); err != nil {
		t.Fatal(err)
	}
	npm, err := exec.LookPath("npm")
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("MUXLIO_TEST_NPM", npm)
	npmStub := `#!/bin/sh
if [ -n "${MUXLIO_UI_BUILD_DIR:-}" ]; then
  [ "${MUXLIO_FAIL_UI:-}" = 1 ] && exit 32
  if [ "${MUXLIO_FAIL_METADATA:-}" = 1 ]; then
    mkdir "${MUXLIO_UI_BUILD_DIR%/share/muxlio/ui/dist}/version"
  fi
fi
exec "$MUXLIO_TEST_NPM" "$@"
`
	if err := os.WriteFile(filepath.Join(stubDir, "npm"), []byte(npmStub), 0755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", stubDir+string(os.PathListSeparator)+os.Getenv("PATH"))
	install := func() ([]byte, error) {
		t.Helper()
		return exec.Command("bash", filepath.Join(repoRoot, "scripts", "build-release.sh"), prefix).CombinedOutput()
	}
	for i := 0; i < 2; i++ {
		if output, err := install(); err != nil {
			t.Fatalf("install %d: %v\n%s", i, err, output)
		}
		for _, name := range []string{"echo", "task"} {
			installed, err := os.ReadFile(filepath.Join(prefix, "share", "muxlio", "templates", name+".json"))
			if err != nil {
				t.Fatal(err)
			}
			source, err := os.ReadFile(filepath.Join(repoRoot, "muxlio-core", "internal", "authoring", "templates", name+".json"))
			if err != nil || string(installed) != string(source) {
				t.Fatalf("installed template %s differs: %v", name, err)
			}
		}
		if _, err := os.Lstat(obsolete); !os.IsNotExist(err) {
			t.Fatalf("obsolete adapter still installed: %v", err)
		}
		executor := workers.NewScriptExecutor(adapters, t.TempDir())
		if allowed, err := executor.CanExecute("command"); err != nil || allowed {
			t.Fatalf("release did not install the host-authorization descriptor: allowed=%v error=%v", allowed, err)
		}
		pi, err := executor.Descriptor("agent/pi")
		if err != nil || pi.Executor != "agent/pi" || !pi.RequiresHostExecution {
			t.Fatalf("release did not install Pi descriptor: %+v, %v", pi, err)
		}
		if allowed, err := executor.CanExecute("agent/pi"); err != nil || allowed {
			t.Fatalf("release enabled Pi: allowed=%v error=%v", allowed, err)
		}
		if _, exists := executor.Executors["agent/pi"]; exists {
			t.Fatal("Pi should require explicit executor configuration")
		}
		decision, err := executor.Descriptor("decision-systemone")
		if err != nil || decision.Executor != "decision-systemone" || !decision.RequiresHostExecution {
			t.Fatalf("release did not install decision-systemone descriptor: %+v, %v", decision, err)
		}
		if allowed, err := executor.CanExecute("decision-systemone"); err != nil || allowed {
			t.Fatalf("release enabled decision-systemone: allowed=%v error=%v", allowed, err)
		}
		if _, exists := executor.Executors["decision-systemone"]; exists {
			t.Fatal("decision-systemone should require explicit executor configuration")
		}
		for _, path := range []string{custom} {
			content, err := os.ReadFile(path)
			if err != nil || string(content) != "preserve existing content\n" {
				t.Fatalf("installer changed %s: %q, %v", path, content, err)
			}
		}
		raw, err := os.ReadFile(config)
		if err != nil {
			t.Fatal(err)
		}
		var migrated struct {
			Capabilities []string `json:"capabilities"`
			Executors    map[string]struct {
				Allow bool `json:"allow"`
			} `json:"executors"`
			Token  string          `json:"token"`
			Custom map[string]bool `json:"custom"`
		}
		if err := json.Unmarshal(raw, &migrated); err != nil {
			t.Fatal(err)
		}
		if len(migrated.Capabilities) != 2 || migrated.Capabilities[0] != "agent/antigravity" || migrated.Capabilities[1] != "custom/tool" || migrated.Token != "preserve-existing-token" || !migrated.Custom["keep"] {
			t.Fatalf("upgrade lost configuration: %+v", migrated)
		}
		for _, cap := range optInExecutorCapabilities {
			if _, exists := migrated.Executors[cap]; exists {
				t.Fatalf("upgrade added opt-in executor policy %q", cap)
			}
		}
		if permission, ok := migrated.Executors["agent/antigravity"]; !ok || permission.Allow {
			t.Fatal("upgrade lost executor deny permission")
		}
		capabilities, err := discoverCapabilities(adapters)
		if err != nil {
			t.Fatal(err)
		}
		found := map[string]bool{}
		for _, capability := range capabilities {
			found[capability.Name] = true
		}
		for _, name := range append(bundledAdapterCapabilities(), "custom/tool") {
			if !found[name] {
				t.Errorf("installed adapter not discoverable: %s", name)
			}
		}
		if found["command/go-test"] {
			t.Fatal("worker still advertises the obsolete adapter")
		}
	}
	previous, err := currentRelease(prefix)
	if err != nil {
		t.Fatal(err)
	}
	for _, failure := range []struct{ name, variable, value, diagnostic string }{
		{"adapter", "MUXLIO_FAIL_ADAPTER", "agent-codex", "Failed to build adapter agent-codex"},
		{"UI", "MUXLIO_FAIL_UI", "1", "Failed to build the bundled UI"},
		{"metadata", "MUXLIO_FAIL_METADATA", "1", "write release version"},
		{"version", "MUXLIO_FAIL_VERSION", "1", "verify version of libexec/muxlio/adapters/agent-codex"},
	} {
		t.Run(failure.name, func(t *testing.T) {
			t.Setenv(failure.variable, failure.value)
			if out, err := install(); err == nil || !strings.Contains(string(out), failure.diagnostic) {
				t.Fatalf("expected %q: %s (%v)", failure.diagnostic, out, err)
			}
			if active, err := currentRelease(prefix); err != nil || active != previous {
				t.Fatalf("active release changed: %q, %v", active, err)
			}
			if out, err := exec.Command(filepath.Join(prefix, "bin/muxlio"), "version").Output(); err != nil || len(out) == 0 {
				t.Fatalf("previous binary is unusable: %q, %v", out, err)
			}
		})
	}

	data := filepath.Join(prefix, "data")
	if err := os.MkdirAll(data, 0700); err != nil {
		t.Fatal(err)
	}
	db, err := sql.Open("sqlite", filepath.Join(data, "coordinator.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Exec("PRAGMA user_version=999"); err != nil {
		t.Fatal(err)
	}
	if out, err := install(); err == nil || !strings.Contains(string(out), "schema version 999") {
		t.Fatalf("upgrade accepted incompatible database: %s (%v)", out, err)
	}
	if active, err := currentRelease(prefix); err != nil || active != previous {
		t.Fatalf("active release changed with incompatible storage: %q, %v", active, err)
	}

}

func TestReleaseUpgradeRecoversBeforePointerSwitch(t *testing.T) {
	prefix := t.TempDir()
	stage, err := os.MkdirTemp(prefix, ".muxlio-stage.")
	if err != nil {
		t.Fatal(err)
	}
	paths := []string{"version", "bin/muxlio", "share/muxlio/ui/index.html"}
	write := func(root, path, value string) {
		t.Helper()
		path = filepath.Join(root, path)
		if err := os.MkdirAll(filepath.Dir(path), 0755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(value), 0755); err != nil {
			t.Fatal(err)
		}
	}
	for _, path := range paths {
		write(prefix, path, "before")
		write(stage, path, "after")
	}
	assertRelease := func(want string) {
		t.Helper()
		for _, path := range paths {
			got, err := os.ReadFile(filepath.Join(prefix, path))
			if err != nil || string(got) != want {
				t.Fatalf("%s: expected %q, got %q (%v)", path, want, got, err)
			}
		}
	}
	// Model interruption after linking some paths, before publishing the new
	// pointer. A retry sees a mix of old files and old-release links.
	if err := prepareReleaseLinks(prefix, "", paths); err != nil {
		t.Fatal(err)
	}
	active, err := currentRelease(prefix)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(filepath.Join(prefix, "bin/muxlio")); err != nil {
		t.Fatal(err)
	}
	if err := os.Link(filepath.Join(active, "bin/muxlio"), filepath.Join(prefix, "bin/muxlio")); err != nil {
		t.Fatal(err)
	}
	assertRelease("before")
	for _, path := range paths {
		if err := checkReleasePath(prefix, active, path); err != nil {
			t.Fatal(err)
		}
	}
	if err := activateRelease(prefix, stage, active, paths, nil); err != nil {
		t.Fatal(err)
	}
	assertRelease("after")
	if old, err := os.ReadFile(filepath.Join(active, "version")); err != nil || string(old) != "before" {
		t.Fatalf("previous release was lost: %q (%v)", old, err)
	}
}

func TestReleaseUpgradeDiscoversCheckoutAndReportsTarget(t *testing.T) {
	repo := t.TempDir()
	for _, path := range []string{"scripts", "muxlio-core/cmd/muxlio"} {
		if err := os.MkdirAll(filepath.Join(repo, path), 0755); err != nil {
			t.Fatal(err)
		}
	}
	for path, content := range map[string]string{
		"VERSION":                  "12.34.56\n",
		"muxlio-core/go.mod":       "module github.com/muxlio/muxlio-core\n",
		"scripts/build-release.sh": "cat VERSION\n",
	} {
		if err := os.WriteFile(filepath.Join(repo, path), []byte(content), 0644); err != nil {
			t.Fatal(err)
		}
	}
	cmd := exec.Command(os.Args[0], "-test.run=TestCLIProcess", "--", "upgrade", "--prefix", t.TempDir(), "--json")
	cmd.Env = append(os.Environ(), "MUXLIO_TEST_CLI=1")
	cmd.Dir = filepath.Join(repo, "muxlio-core/cmd/muxlio")
	output, err := cmd.CombinedOutput()
	var result struct{ Version string }
	if err != nil || json.Unmarshal(output, &result) != nil || result.Version != "12.34.56" {
		t.Fatalf("upgrade reported wrong target version: %s (%v)", output, err)
	}
}

func TestReleaseUpgradeRejectsManagedPrefix(t *testing.T) {
	root := t.TempDir()
	keg := filepath.Join(root, "Cellar", "muxlio", "1.0")
	if err := os.MkdirAll(keg, 0755); err != nil {
		t.Fatal(err)
	}
	alias := filepath.Join(root, "muxlio")
	if err := os.Symlink(keg, alias); err != nil {
		t.Fatal(err)
	}
	if err := checkRuntimeOwnership(filepath.Join(alias, "new")); err == nil {
		t.Fatal("package-managed destination accepted")
	}
}
