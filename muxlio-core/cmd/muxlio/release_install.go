package main

import (
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/muxlio/muxlio-core/internal/authoring"
	"github.com/muxlio/muxlio-core/internal/storage/sqlite"
	"github.com/muxlio/muxlio-core/internal/workers"
)

const (
	releaseRoot       = ".muxlio-releases"
	activeRelease     = ".muxlio-active"
	releaseAdapterDir = "libexec/muxlio/adapters"
	bundleLock        = ".muxlio-bundle.lock"
)

func installationPrefix(exe string) string {
	prefix := filepath.Dir(filepath.Dir(exe))
	if filepath.Base(filepath.Dir(prefix)) == releaseRoot {
		return filepath.Dir(filepath.Dir(prefix))
	}
	return prefix
}

// Check after taking the service lock. A process launched just before a
// release switch may already have loaded the previous coordinator binary.
func checkActiveServiceBinary() error {
	exe, err := os.Executable()
	if err != nil {
		return err
	}
	exe, err = filepath.EvalSymlinks(exe)
	if err != nil {
		return err
	}
	prefix := installationPrefix(exe)
	if prefix == filepath.Dir(filepath.Dir(exe)) {
		return nil
	}
	active, err := filepath.EvalSymlinks(filepath.Join(prefix, activeRelease, "bin", "muxlio"))
	if err != nil {
		return fmt.Errorf("resolve active coordinator: %w", err)
	}
	if active != exe {
		return fmt.Errorf("start the service using the active binary at %s", filepath.Join(prefix, "bin", "muxlio"))
	}
	return nil
}

func checkRuntimeOwnership(prefix string) error {
	// Check ancestors, including a symlinked Homebrew opt prefix and a
	// destination that does not exist yet.
	for path := filepath.Clean(prefix); ; path = filepath.Dir(path) {
		resolved, err := filepath.EvalSymlinks(path)
		if err == nil {
			for dir := resolved; dir != filepath.Dir(dir); dir = filepath.Dir(dir) {
				if filepath.Base(dir) == "Cellar" || dir == "/opt/homebrew" || dir == "/nix/store" ||
					(dir == "/usr" && !strings.HasPrefix(resolved, "/usr/local/")) ||
					fileExists(filepath.Join(dir, "INSTALL_RECEIPT.json")) {
					return fmt.Errorf("installation path %s is package-manager managed; use its package manager", prefix)
				}
			}
			switch resolved {
			case "/", "/usr/local", "/opt":
				return fmt.Errorf("select a dedicated Muxlio installation prefix instead of %s", prefix)
			}
			return nil
		}
		if !os.IsNotExist(err) || path == filepath.Dir(path) {
			return err
		}
	}
}

func cmdReleaseInstall(args []string) int {
	if len(args) == 2 && args[0] == "check" {
		if err := checkRuntimeOwnership(args[1]); err != nil {
			fmt.Fprintln(os.Stderr, err)
			return 1
		}
		return 0
	}
	if len(args) == 1 && args[0] == "schema" {
		fmt.Println(sqlite.CurrentSchemaVersion())
		return 0
	}
	if len(args) >= 1 && args[0] == "archive" {
		// release-install archive PREFIX ARCHIVE MANIFEST [BACKUP]
		if len(args) < 4 || len(args) > 5 {
			fmt.Fprintln(os.Stderr, "usage: release-install archive PREFIX ARCHIVE MANIFEST [BACKUP]")
			return 2
		}
		backup := ""
		if len(args) == 5 {
			backup = args[4]
		}
		version, err := installReleaseArchive(args[1], args[2], args[3], backup)
		if err != nil {
			fmt.Fprintln(os.Stderr, "release installation:", err)
			return 1
		}
		fmt.Printf("Installed Muxlio %s at %s\n", version, args[1])
		return 0
	}
	if len(args) >= 1 && args[0] == "rollback" {
		// release-install rollback PREFIX [VERSION]
		if len(args) < 2 || len(args) > 3 {
			fmt.Fprintln(os.Stderr, "usage: release-install rollback PREFIX [VERSION]")
			return 2
		}
		toVersion := ""
		if len(args) == 3 {
			toVersion = args[2]
		}
		from, to, err := rollbackRelease(args[1], toVersion)
		if err != nil {
			fmt.Fprintln(os.Stderr, "release rollback:", err)
			return 1
		}
		fmt.Printf("Rolled back Muxlio from %s to %s at %s\n", from, to, args[1])
		return 0
	}
	if len(args) != 4 || (args[0] != "runtime" && args[0] != "package") {
		fmt.Fprintln(os.Stderr, "usage: release-install runtime|package PREFIX STAGE VERSION")
		return 2
	}
	if err := installRelease(args[0], args[1], args[2], args[3], sqlite.CheckCompatibility); err != nil {
		fmt.Fprintln(os.Stderr, "release installation:", err)
		return 1
	}
	fmt.Printf("Installed Muxlio %s at %s\n", args[3], args[1])
	return 0
}

func installRelease(mode, prefix, stage, version string, checkDatabase func(string) error) error {
	if err := validateRelease(stage, version); err != nil {
		return err
	}
	if err := os.WriteFile(filepath.Join(stage, "env"), []byte(posixEnvScript(prefix)), 0600); err != nil {
		return fmt.Errorf("write release environment: %w", err)
	}
	metadata := fmt.Sprintf("%s\nupdated=%s\n", version, time.Now().UTC().Format(time.RFC3339))
	if err := os.WriteFile(filepath.Join(stage, "version"), []byte(metadata), 0644); err != nil {
		return fmt.Errorf("write release version: %w", err)
	}
	if mode == "package" {
		return publishPackage(prefix, stage)
	}
	if err := checkRuntimeOwnership(prefix); err != nil {
		return err
	}
	upgradeLock, err := takeReleaseLock(prefix, ".muxlio-upgrade.lock")
	if err != nil {
		return fmt.Errorf("lock upgrade: %w", err)
	}
	defer upgradeLock.Close()

	active, err := currentRelease(prefix)
	if err != nil {
		return err
	}
	paths, err := releaseFiles(stage)
	if err != nil {
		return err
	}
	var retired []string
	// The initial flat installer did not record its inventory. In a linked
	// install, only retry retirement if an installer-owned link remains.
	for _, path := range []string{releaseAdapterDir + "/command-go-test", releaseAdapterDir + "/command-go-test.json"} {
		live := filepath.Join(prefix, path)
		if active == "" {
			if _, err := os.Lstat(live); err == nil {
				retired = append(retired, path)
			} else if !os.IsNotExist(err) {
				return err
			}
		} else if target, err := os.Readlink(live); err == nil && target == forwardingTarget(path) {
			retired = append(retired, path)
		}
	}
	if active != "" {
		previous, err := releaseFiles(active)
		if err != nil {
			return err
		}
		for _, path := range previous {
			if _, err := os.Stat(filepath.Join(stage, path)); os.IsNotExist(err) {
				retired = append(retired, path)
			} else if err != nil {
				return err
			}
		}
	}
	forward := append(paths, retired...)
	sort.Strings(forward)
	forward = slices.Compact(forward)
	for _, path := range forward {
		if err := checkReleasePath(prefix, active, path); err != nil {
			return err
		}
	}

	lock, err := lockServiceForRelease(prefix)
	if err != nil {
		return err
	}
	defer lock.Close()
	bundle, err := takeReleaseLock(prefix, bundleLock)
	if err != nil {
		return fmt.Errorf("lock installed bundle (stop other processes using the release): %w", err)
	}
	defer bundle.Close()
	if err := checkDatabase(filepath.Join(prefix, "data", "coordinator.db")); err != nil {
		return err
	}
	return activateRelease(prefix, stage, active, forward, retired)
}

func validateRelease(stage, version string) error {
	required := []string{
		"bin/muxlio", "bin/muxlio-mcp", "share/muxlio/LICENSE",
		"share/muxlio/skills/SKILL.md", "skills/SKILL.md",
		"share/muxlio/templates/echo.json", "share/muxlio/templates/task.json",
		authoring.ReleaseCompiler, "share/muxlio/compiler/node_modules/@muxlio/sdk/dist/index.js",
		"share/muxlio/compiler/node_modules/tsx/dist/loader.mjs",
		"share/muxlio/ui/index.html", "share/muxlio/ui/logo.png", "share/muxlio/ui/favicon.ico",
		"share/muxlio/ui/dist/server.mjs", "share/muxlio/ui/dist/app.js", "share/muxlio/ui/dist/app.js.map",
		"share/muxlio/ui/dist/app.css", "share/muxlio/ui/dist/canvas.html", "share/muxlio/ui/dist/canvas.js",
		"share/muxlio/ui/dist/canvas.js.map", "share/muxlio/ui/dist/canvas-pdf.js",
	}
	type versionCheck struct{ path, arg, want string }
	versions := []versionCheck{
		{"bin/muxlio", "version", "muxlio " + version + " (Plan IR v1.0)"},
		{"bin/muxlio-mcp", "--version", version},
	}
	executor := workers.NewScriptExecutor(filepath.Join(stage, releaseAdapterDir), "")
	for _, capability := range bundledAdapterCapabilities() {
		name := strings.ReplaceAll(capability, "/", "-")
		path := releaseAdapterDir + "/" + name
		required = append(required, path, path+".json")
		versions = append(versions, versionCheck{path, "--muxlio-release-version", version})
		descriptor, err := executor.Descriptor(capability)
		if err != nil || descriptor.Executor != capability {
			return fmt.Errorf("invalid bundled adapter descriptor for %s: %v", capability, err)
		}
	}
	for _, path := range required {
		info, err := os.Lstat(filepath.Join(stage, path))
		if err != nil {
			return fmt.Errorf("incomplete release: %w", err)
		}
		executable := strings.HasPrefix(path, "bin/") ||
			(strings.HasPrefix(path, releaseAdapterDir+"/") && !strings.HasSuffix(path, ".json"))
		if !info.Mode().IsRegular() || info.Size() == 0 || (executable && info.Mode()&0111 == 0) {
			return fmt.Errorf("invalid bundled file %s", path)
		}
	}
	for _, check := range versions {
		out, err := exec.Command(filepath.Join(stage, check.path), check.arg).Output()
		if err != nil || strings.TrimSpace(string(out)) != check.want {
			return fmt.Errorf("verify version of %s: expected %q, got %q (%v)", check.path, check.want, out, err)
		}
	}
	uiVersion, err := os.ReadFile(filepath.Join(stage, "share/muxlio/ui/dist/version"))
	if err != nil || strings.TrimSpace(string(uiVersion)) != version {
		return fmt.Errorf("verify UI version: expected %q, got %q (%v)", version, uiVersion, err)
	}
	return nil
}

// Keep workers and services with a separate runtime directory from reading
// the installation's mutable forwarding paths during a switch.
func holdReleaseResource(dir, resourcePath string) (func(), error) {
	noRelease := func() {}
	dir, err := filepath.EvalSymlinks(dir)
	if err != nil {
		return noRelease, nil // callers validate their configured resource path
	}
	dir, err = filepath.Abs(dir)
	if err != nil {
		return nil, err
	}
	suffix := string(filepath.Separator) + resourcePath
	prefix, ok := strings.CutSuffix(dir, suffix)
	if !ok || prefix == "" || !fileExists(filepath.Join(prefix, "version")) || checkRuntimeOwnership(prefix) != nil {
		return noRelease, nil
	}
	file, err := openReleaseLock(prefix, bundleLock, fileLockShared)
	if err != nil {
		return nil, fmt.Errorf("lock installed bundle at %s: %w", prefix, err)
	}
	return func() { file.Close() }, nil
}

func takeReleaseLock(prefix, name string) (*os.File, error) {
	return openReleaseLock(prefix, name, fileLockExclusive)
}

func openReleaseLock(prefix, name string, mode fileLockMode) (*os.File, error) {
	file, err := os.OpenFile(filepath.Join(prefix, name), os.O_CREATE|os.O_RDWR, 0600)
	if err != nil {
		return nil, err
	}
	if err := tryLockFile(file, mode); err != nil {
		file.Close()
		return nil, err
	}
	return file, nil
}

func lockServiceForRelease(prefix string) (*os.File, error) {
	lock, err := takeReleaseLock(prefix, "service.lock")
	if lockWouldBlock(err) {
		if stopService(serviceConfig{RuntimeDir: prefix}, true, true) != 0 {
			return nil, fmt.Errorf("could not drain the running service for %s", prefix)
		}
		lock, err = takeReleaseLock(prefix, "service.lock")
	}
	if err != nil {
		return nil, fmt.Errorf("lock service for activation: %w", err)
	}
	return lock, nil
}

func currentRelease(prefix string) (string, error) {
	pointer := filepath.Join(prefix, activeRelease)
	target, err := os.Readlink(pointer)
	if os.IsNotExist(err) {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	if filepath.Dir(target) != releaseRoot || !fs.ValidPath(filepath.ToSlash(target)) {
		return "", fmt.Errorf("invalid active release pointer at %s", pointer)
	}
	path := filepath.Join(prefix, target)
	if err := checkReleaseDirectory(prefix, target); err != nil {
		return "", err
	}
	if info, err := os.Stat(path); err != nil || !info.IsDir() {
		return "", fmt.Errorf("active release is unavailable at %s", path)
	}
	return path, nil
}

func releaseFiles(dir string) ([]string, error) {
	var paths []string
	err := filepath.WalkDir(dir, func(path string, entry fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if entry.IsDir() {
			return nil
		}
		relative, err := filepath.Rel(dir, path)
		if err != nil {
			return err
		}
		if strings.HasPrefix(filepath.Base(dir), "legacy-") &&
			filepath.Dir(relative) == releaseAdapterDir && entry.Type() == os.ModeSymlink {
			return nil // user-installed adapter forwarded into the legacy snapshot
		}
		if !entry.Type().IsRegular() {
			return fmt.Errorf("unexpected release file type: %s", path)
		}
		switch {
		case relative == "env", relative == "version", relative == releaseManifestName, relative == "bin/muxlio", relative == "bin/muxlio-mcp",
			strings.HasPrefix(relative, releaseAdapterDir+"/"), strings.HasPrefix(relative, "share/muxlio/"),
			strings.HasPrefix(relative, "skills/"):
			paths = append(paths, relative)
			return nil
		default:
			return fmt.Errorf("unexpected release path: %s", relative)
		}
	})
	return paths, err
}

func checkReleaseDirectory(prefix, relative string) error {
	for relative != "." {
		path := filepath.Join(prefix, relative)
		if info, err := os.Lstat(path); err == nil && !info.IsDir() {
			return fmt.Errorf("release directory %s is not a real directory", path)
		} else if err != nil && !os.IsNotExist(err) {
			return err
		}
		relative = filepath.Dir(relative)
	}
	return nil
}

func forwardingTarget(path string) string {
	target, _ := filepath.Rel(filepath.Dir(path), filepath.Join(activeRelease, path))
	return target
}

func checkReleasePath(prefix, active, path string) error {
	if err := checkReleaseDirectory(prefix, filepath.Dir(path)); err != nil {
		return err
	}
	live := filepath.Join(prefix, path)
	info, err := os.Lstat(live)
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		return err
	}
	if target, err := os.Readlink(live); err == nil && target == forwardingTarget(path) && active != "" {
		return nil
	}
	if info.Mode().IsRegular() {
		if active == "" {
			return nil
		}
		previous, err := os.Stat(filepath.Join(active, path))
		if err == nil && os.SameFile(info, previous) {
			return nil // an interrupted conversion from the flat layout
		}
	}
	return fmt.Errorf("release path conflicts with existing file: %s", live)
}

func activateRelease(prefix, stage, active string, paths, retired []string) error {
	if err := prepareReleaseLinks(prefix, active, paths); err != nil {
		return err
	}
	releases := filepath.Join(prefix, releaseRoot)

	// Until this rename, every existing forwarding link still resolves to
	// the previous release. Newly introduced paths resolve only after commit.
	next := filepath.Join(releases, strings.TrimPrefix(filepath.Base(stage), ".muxlio-stage."))
	if err := os.Rename(stage, next); err != nil {
		return err
	}
	if err := replaceReleaseLink(filepath.Join(prefix, activeRelease), filepath.Join(releaseRoot, filepath.Base(next))); err != nil {
		return err
	}
	for _, path := range retired {
		live := filepath.Join(prefix, path)
		if target, err := os.Readlink(live); err != nil || target != forwardingTarget(path) {
			continue
		}
		if err := os.Remove(live); err != nil && !os.IsNotExist(err) {
			fmt.Fprintf(os.Stderr, "release activated; clean up retired link %s: %v\n", live, err)
		}
	}
	return nil
}

// These links keep resolving to the old release until the pointer commits.
func prepareReleaseLinks(prefix, active string, paths []string) error {
	if err := checkReleaseDirectory(prefix, releaseRoot); err != nil {
		return err
	}
	releases := filepath.Join(prefix, releaseRoot)
	if err := os.MkdirAll(releases, 0755); err != nil {
		return err
	}
	if active == "" {
		if err := snapshotLegacyRelease(prefix, releases, paths); err != nil {
			return err
		}
	}
	for _, path := range paths {
		live := filepath.Join(prefix, path)
		target := forwardingTarget(path)
		if existing, err := os.Readlink(live); err == nil && existing == target {
			continue
		}
		if err := os.MkdirAll(filepath.Dir(live), 0755); err != nil {
			return err
		}
		if err := replaceReleaseLink(live, target); err != nil {
			return err
		}
	}
	return nil
}

func snapshotLegacyRelease(prefix, releases string, paths []string) error {
	legacy, err := os.MkdirTemp(releases, "legacy-")
	if err != nil {
		return err
	}
	for _, path := range paths {
		live := filepath.Join(prefix, path)
		if _, err := os.Lstat(live); os.IsNotExist(err) {
			continue
		} else if err != nil {
			return err
		}
		saved := filepath.Join(legacy, path)
		if err := os.MkdirAll(filepath.Dir(saved), 0755); err != nil {
			return err
		}
		if err := os.Link(live, saved); err != nil {
			return err
		}
	}
	adapterDir := filepath.Join(prefix, releaseAdapterDir)
	entries, err := os.ReadDir(adapterDir)
	if err != nil && !os.IsNotExist(err) {
		return err
	}
	savedAdapters := filepath.Join(legacy, releaseAdapterDir)
	if err := os.MkdirAll(savedAdapters, 0755); err != nil {
		return err
	}
	for _, entry := range entries {
		if entry.IsDir() {
			continue
		}
		saved := filepath.Join(savedAdapters, entry.Name())
		if err := os.Symlink(filepath.Join(adapterDir, entry.Name()), saved); err != nil && !os.IsExist(err) {
			return err
		}
	}
	return replaceReleaseLink(filepath.Join(prefix, activeRelease), filepath.Join(releaseRoot, filepath.Base(legacy)))
}

func replaceReleaseLink(path, target string) error {
	temp, err := os.MkdirTemp(filepath.Dir(path), ".muxlio-link-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(temp)
	link := filepath.Join(temp, "link")
	if err := os.Symlink(target, link); err != nil {
		return err
	}
	return os.Rename(link, path)
}

// A package manager publishes the staged keg itself. Keep that layout flat.
func publishPackage(prefix, stage string) error {
	entries, err := os.ReadDir(stage)
	if err != nil {
		return err
	}
	for _, entry := range entries {
		path := filepath.Join(prefix, entry.Name())
		if _, err := os.Lstat(path); !os.IsNotExist(err) {
			return fmt.Errorf("package destination already contains %s", path)
		}
	}
	for _, entry := range entries {
		if err := os.Rename(filepath.Join(stage, entry.Name()), filepath.Join(prefix, entry.Name())); err != nil {
			return err
		}
	}
	return nil
}
