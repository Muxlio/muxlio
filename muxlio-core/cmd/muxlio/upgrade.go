package main

import (
	"encoding/json"
	"flag"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"
)

// CurrentVersion is the active CLI version string. It can be overridden at build time via -ldflags "-X main.CurrentVersion=...".
var CurrentVersion = "0.2.0"

func cmdUpgrade(args []string, globalDataDir string, globalJSON bool) int {
	fs := flag.NewFlagSet("upgrade", flag.ContinueOnError)
	prefix := fs.String("prefix", globalDataDir, "installation prefix directory (default: ~/.muxlio)")
	jsonOut := fs.Bool("json", globalJSON, "emit machine-readable JSON output")
	archive := fs.String("archive", "", "install/activate a verified prebuilt release archive (.tar.gz) into --prefix")
	manifest := fs.String("manifest", "", "release manifest JSON (default: <archive base>.manifest.json)")
	backup := fs.String("backup", "", "explicit consistent runtime backup (muxlio runtime backup) required when the upgrade migrates the database schema")
	rollback := fs.Bool("rollback", false, "roll the active-release pointer back to a previously activated release (code only; never touches the database)")
	confirmRollback := fs.Bool("confirm-rollback", false, "required with --rollback: confirm that schema compatibility was established before flipping the active release")
	toVersion := fs.String("to-version", "", "with --rollback: exact previously activated version to roll back to (default: most recent other release)")

	if err := fs.Parse(reorderArgs(args)); err != nil {
		return 2
	}
	explicitPrefix := false
	fs.Visit(func(f *flag.Flag) {
		if f.Name == "prefix" {
			explicitPrefix = true
		}
	})

	dest := *prefix
	if dest == "" {
		dest = defaultRuntime()
	}
	absDest, err := filepath.Abs(dest)
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	dest = absDest

	if *archive != "" && *rollback {
		fmt.Fprintln(os.Stderr, "error: --archive and --rollback are mutually exclusive")
		return 2
	}
	if *archive != "" {
		if !explicitPrefix {
			fmt.Fprintln(os.Stderr, "error: --archive requires an explicit --prefix <dir> (self-contained installations are never upgraded in place by default)")
			return 2
		}
		version, err := installReleaseArchive(dest, *archive, *manifest, *backup)
		if err != nil {
			fmt.Fprintln(os.Stderr, "error: archive upgrade failed:", err)
			return 1
		}
		if *jsonOut {
			if err := json.NewEncoder(os.Stdout).Encode(map[string]any{
				"upgraded": true, "mode": "archive", "version": version, "prefix": dest, "time": time.Now().UTC().Format(time.RFC3339),
			}); err != nil {
				fmt.Fprintln(os.Stderr, err)
				return 1
			}
			return 0
		}
		fmt.Printf("Installed Muxlio %s in %s. Start the service with 'muxlio service start'.\n", version, dest)
		return 0
	}
	if *rollback {
		if !explicitPrefix {
			fmt.Fprintln(os.Stderr, "error: --rollback requires an explicit --prefix <dir>")
			return 2
		}
		if !*confirmRollback {
			fmt.Fprintln(os.Stderr, "error: --rollback requires --confirm-rollback (review schema compatibility and potential state loss first; see the release upgrade docs)")
			return 2
		}
		from, to, err := rollbackRelease(dest, *toVersion)
		if err != nil {
			fmt.Fprintln(os.Stderr, "error: rollback failed:", err)
			return 1
		}
		if *jsonOut {
			if err := json.NewEncoder(os.Stdout).Encode(map[string]any{
				"rolledBack": true, "fromVersion": from, "version": to, "prefix": dest, "time": time.Now().UTC().Format(time.RFC3339),
			}); err != nil {
				fmt.Fprintln(os.Stderr, err)
				return 1
			}
			return 0
		}
		fmt.Printf("Rolled back Muxlio from %s to %s in %s. Start the service with 'muxlio service start'.\n", from, to, dest)
		return 0
	}

	if err := checkRuntimeOwnership(dest); err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}

	// Find build script
	repoDir := findRepoDir()
	if repoDir == "" {
		fmt.Fprintf(os.Stderr, "error: 'muxlio upgrade' builds release components from source and requires a repository checkout.\n\n")
		fmt.Fprintf(os.Stderr, "To upgrade:\n")
		fmt.Fprintf(os.Stderr, "  1. Navigate to your cloned muxlio repository directory: cd /path/to/muxlio\n")
		fmt.Fprintf(os.Stderr, "  2. Pull latest changes: git pull\n")
		fmt.Fprintf(os.Stderr, "  3. Run 'muxlio upgrade' (or 'bash scripts/upgrade.sh')\n")
		return 1
	}

	buildScript := filepath.Join(repoDir, "scripts", "build-release.sh")
	if !fileExists(buildScript) {
		fmt.Fprintf(os.Stderr, "error: build-release script not found at %s\n", buildScript)
		return 1
	}

	cmd := exec.Command("bash", buildScript, dest)
	cmd.Dir = repoDir
	cmd.Env = append(os.Environ(), "MUXLIO_REPORT_RELEASE_VERSION=1")
	cmd.Stderr = os.Stderr
	out, err := cmd.Output()
	if err != nil {
		fmt.Fprintf(os.Stderr, "error: upgrade failed: %v\n", err)
		return 1
	}
	version := strings.TrimSpace(string(out))
	if *jsonOut {
		if err := json.NewEncoder(os.Stdout).Encode(map[string]any{
			"upgraded": true, "version": version, "prefix": dest, "time": time.Now().UTC().Format(time.RFC3339),
		}); err != nil {
			fmt.Fprintln(os.Stderr, err)
			return 1
		}
		return 0
	}
	fmt.Printf("Installed Muxlio %s in %s. Start the service with 'muxlio service start'.\n", version, dest)
	return 0
}

func findRepoDir() string {
	for _, start := range []func() (string, error){os.Getwd, func() (string, error) {
		exe, err := os.Executable()
		return filepath.Dir(exe), err
	}} {
		dir, err := start()
		if err != nil {
			continue
		}
		for {
			module, _ := os.ReadFile(filepath.Join(dir, "muxlio-core", "go.mod"))
			if strings.HasPrefix(string(module), "module github.com/muxlio/muxlio-core\n") &&
				fileExists(filepath.Join(dir, "scripts", "build-release.sh")) &&
				fileExists(filepath.Join(dir, "VERSION")) {
				return dir
			}
			parent := filepath.Dir(dir)
			if parent == dir {
				break
			}
			dir = parent
		}
	}
	return ""
}
