package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"

	"github.com/muxlio/muxlio-adapters/adapter"
	"github.com/muxlio/muxlio-adapters/contract"
)

func runnerChecks(binary string) []contract.ProbeCheck {
	path, err := exec.LookPath(binary)
	if err != nil {
		return []contract.ProbeCheck{{Name: contract.ProbeBinary, Message: "Pi runner executable is missing from the worker PATH"}}
	}
	version := adapter.CommandCheck(contract.ProbeVersion, path, "--version")
	switch {
	case !version.Passed:
		version.Message = "Pi runner version could not be verified"
	case !supportsRunnerVersion(version.Version):
		version.Passed = false
		version.Message = "Unsupported Pi runner version. Supported versions: " + supportedRunnerVersions
	default:
		version.Message = "Pi " + version.Version + " matches a supported RPC runner version"
	}
	checks := []contract.ProbeCheck{{Name: contract.ProbeBinary, Passed: true, Message: "Pi runner executable found"}, version}
	if !version.Passed {
		return checks
	}
	return append(checks, piConfigCheck(), piSessionStorageCheck(),
		contract.ProbeCheck{Name: contract.ProbeBackend, Passed: true, Message: "Runner version qualified for Pi JSONL RPC; RPC startup, provider/model availability, authentication, and quota unverified"})
}

func piConfigCheck() contract.ProbeCheck {
	check := contract.ProbeCheck{Name: "configuration", Passed: true}
	dir := os.Getenv("PI_CODING_AGENT_DIR")
	home, _ := os.UserHomeDir()
	switch {
	case dir == "" && filepath.IsAbs(home):
		dir = filepath.Join(home, ".pi", "agent")
	case strings.HasPrefix(dir, "~/") && filepath.IsAbs(home):
		dir = filepath.Join(home, dir[2:])
	}
	if !filepath.IsAbs(dir) {
		check.Message = "Pi configuration unverified; configuration directory depends on the execution environment"
		return check
	}
	if info, err := os.Stat(dir); err == nil {
		if !info.IsDir() || syscall.Access(dir, 1) != nil {
			return contract.ProbeCheck{Name: check.Name, Message: "Pi configuration directory is inaccessible or not a directory"}
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return contract.ProbeCheck{Name: check.Name, Message: "Pi configuration directory is inaccessible"}
	} else if _, err := os.Lstat(dir); !errors.Is(err, os.ErrNotExist) {
		return contract.ProbeCheck{Name: check.Name, Message: "Pi configuration directory is unavailable"}
	}
	verified, oversized := false, false
	for _, name := range []string{"settings.json", "models.json"} {
		present, err := inspectPiConfig(filepath.Join(dir, name))
		switch {
		case errors.Is(err, errPiConfigTooLarge):
			oversized = true
		case errors.Is(err, errPiConfigInvalid):
			check.Passed = false
			check.Message = "Pi " + name + " is invalid JSON configuration"
			return check
		case err != nil:
			check.Passed = false
			check.Message = "Pi " + name + " is unavailable as a readable regular file"
			return check
		}
		verified = verified || present
	}
	check.Message = "Pi local configuration unverified; no global settings.json or models.json found"
	if oversized {
		check.Message = "Pi configuration syntax unverified; a local configuration file exceeds the probe read limit"
	} else if verified {
		check.Message = "Pi global configuration file syntax verified; effective selection and project overrides unverified"
	}
	return check
}

const piConfigReadLimit = 1 << 20

var (
	errPiConfigTooLarge = errors.New("Pi configuration exceeds probe read limit")
	errPiConfigInvalid  = errors.New("invalid Pi JSON configuration")
)

func inspectPiConfig(path string) (bool, error) {
	info, err := os.Stat(path)
	if errors.Is(err, os.ErrNotExist) {
		// A dangling symlink is an unavailable configured file.
		if _, linkErr := os.Lstat(path); errors.Is(linkErr, os.ErrNotExist) {
			return false, nil
		}
	}
	if err != nil {
		return false, err
	}
	if !info.Mode().IsRegular() {
		return false, errors.New("not a regular file")
	}
	// Recheck after opening. A substituted FIFO must not stall the probe.
	file, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NONBLOCK, 0)
	if err != nil {
		return false, err
	}
	defer file.Close()
	info, err = file.Stat()
	if err != nil {
		return false, err
	}
	if !info.Mode().IsRegular() {
		return false, errors.New("not a regular file")
	}
	raw, err := io.ReadAll(io.LimitReader(file, piConfigReadLimit+1))
	if err != nil {
		return false, err
	}
	if len(raw) > piConfigReadLimit {
		return false, errPiConfigTooLarge
	}
	raw = bytes.TrimPrefix(raw, []byte("\xef\xbb\xbf"))
	// Pi treats an empty settings file as unset.
	if filepath.Base(path) == "settings.json" && len(raw) == 0 {
		return false, nil
	}
	raw = bytes.TrimSpace(raw)
	if len(raw) == 0 || raw[0] != '{' || !json.Valid(raw) {
		return false, errPiConfigInvalid
	}
	return true, nil
}

func piSessionStorageCheck() contract.ProbeCheck {
	const name = "session-storage"
	root, err := resolvePiStateRoot(&adapter.Request{})
	if err != nil {
		return contract.ProbeCheck{Name: name, Message: "Persistent Pi session storage unavailable; configure an absolute state directory or agent home"}
	}
	sessions, metadata := piSessionDirs(root)
	for _, dir := range []string{sessions, metadata} {
		if !piStatePathAccessible(dir) {
			return contract.ProbeCheck{Name: name, Message: "Persistent Pi session storage path is inaccessible or not a writable directory"}
		}
	}
	return contract.ProbeCheck{Name: name, Passed: true, Message: "Persistent Pi session path and parent directory permissions checked; creation and resume unverified"}
}

func piStatePathAccessible(path string) bool {
	for {
		info, err := os.Stat(path)
		if err == nil {
			const writeAndSearch = 2 | 1
			return info.IsDir() && syscall.Access(path, writeAndSearch) == nil
		}
		if !errors.Is(err, os.ErrNotExist) {
			return false
		}
		if _, linkErr := os.Lstat(path); !errors.Is(linkErr, os.ErrNotExist) {
			return false
		}
		parent := filepath.Dir(path)
		if parent == path {
			return false
		}
		path = parent
	}
}
