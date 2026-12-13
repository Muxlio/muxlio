//go:build linux

package main

import (
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
)

// foregroundSupervisor reports whether this process is owned by a systemd
// unit that restarts this binary. Both user and system units are
// considered. The evidence is cgroup membership in muxlio.service: PPID==1
// alone is not sufficient, because an orphaned foreground process is
// reparented to PID 1 and adopted into init.scope, where no supervisor
// will restart it. The supervised hint (PPID==1) is therefore ignored on
// Linux; cgroup membership covers both system units (PID 1 parent) and
// user units (a systemd --user manager parent, whose PID is not 1).
func foregroundSupervisor(supervised bool) (string, string) {
	effective := linuxProcessSupervised()
	paths := systemdUnitPaths()
	if cgroup, err := os.ReadFile("/proc/self/cgroup"); err == nil {
		paths = orderUnitPathsByCgroup(paths, string(cgroup))
	}
	var detail string
	for _, unitPath := range paths {
		owner, d := systemdForegroundSupervisor(unitPath, effective)
		if owner != "" {
			return owner, ""
		}
		if detail == "" || (strings.Contains(detail, "no installed supervisor configuration") && !strings.Contains(d, "no installed supervisor configuration")) {
			detail = d
		}
	}
	if detail == "" {
		detail = "this foreground deployment has no installed supervisor configuration"
	}
	return "", detail
}

// orderUnitPathsByCgroup prefers the user unit when this process runs in a
// user slice and the system units when it runs in the system slice, so a
// stale unit of the other kind cannot certify supervision for this
// process. Other layouts keep the default user-first order.
func orderUnitPathsByCgroup(paths []string, cgroup string) []string {
	inUserSlice := strings.Contains(cgroup, "user.slice") || strings.Contains(cgroup, "user-")
	inSystemSlice := strings.Contains(cgroup, "/system.slice/")
	if inUserSlice == inSystemSlice {
		return paths
	}
	var userPaths, systemPaths []string
	for _, p := range paths {
		if strings.Contains(p, "/systemd/user/") {
			userPaths = append(userPaths, p)
		} else {
			systemPaths = append(systemPaths, p)
		}
	}
	if inSystemSlice {
		return append(systemPaths, userPaths...)
	}
	return append(userPaths, systemPaths...)
}

// systemdUnitPaths lists candidate muxlio.service locations: the user unit
// first, then the system unit locations. An empty or relative HOME/XDG
// simply omits the user candidate instead of producing a cwd-relative path
// (systemd itself ignores relative XDG_CONFIG_HOME values).
func systemdUnitPaths() []string {
	paths := []string{}
	if xdg := os.Getenv("XDG_CONFIG_HOME"); xdg != "" && filepath.IsAbs(xdg) {
		paths = append(paths, filepath.Join(xdg, "systemd", "user", "muxlio.service"))
	} else if home := os.Getenv("HOME"); home != "" && filepath.IsAbs(home) {
		paths = append(paths, filepath.Join(home, ".config", "systemd", "user", "muxlio.service"))
	} else if home, err := os.UserHomeDir(); err == nil && home != "" && filepath.IsAbs(home) {
		paths = append(paths, filepath.Join(home, ".config", "systemd", "user", "muxlio.service"))
	}
	return append(paths,
		"/etc/systemd/system/muxlio.service",
		"/run/systemd/system/muxlio.service",
		"/usr/local/lib/systemd/system/muxlio.service",
		"/usr/lib/systemd/system/muxlio.service")
}

// linuxProcessSupervised reports whether this process runs under the
// muxlio.service unit. Cgroup membership is the evidence: it holds for
// both system units (parent PID 1) and user units (parent systemd --user),
// and it excludes orphans adopted into init.scope. The parent-cmdline
// check is only a fallback for environments where the cgroup file is
// unreadable.
func linuxProcessSupervised() bool {
	data, err := os.ReadFile("/proc/self/cgroup")
	if err == nil {
		return cgroupInUnit(string(data), "muxlio.service")
	}
	ppid := os.Getppid()
	if ppid == 1 {
		return true
	}
	parent, err := os.ReadFile(fmt.Sprintf("/proc/%d/cmdline", ppid))
	return err == nil && parentCmdlineIsSystemd(string(parent))
}

func cgroupInUnit(contents, unit string) bool {
	for _, line := range strings.Split(contents, "\n") {
		for _, segment := range strings.Split(line, "/") {
			if segment == unit {
				return true
			}
		}
	}
	return false
}

// parentCmdlineIsSystemd parses a NUL-separated /proc/<pid>/cmdline and
// reports whether argv[0]'s base name is init/systemd (system and user
// managers both execute as "systemd", the latter with --user).
func parentCmdlineIsSystemd(cmdline string) bool {
	for _, field := range strings.Split(cmdline, "\x00") {
		field = strings.TrimSpace(field)
		if field == "" {
			continue
		}
		base := filepath.Base(field)
		return base == "systemd" || base == "init"
	}
	return false
}

// unitServiceSettings accumulates the effective [Service] settings with
// systemd's last-assignment-wins semantics (an empty assignment resets).
type unitServiceSettings struct {
	restarts   bool
	ownsBinary bool
}

func applyUnitText(raw, exeBase string, settings *unitServiceSettings) {
	section := ""
	for _, line := range strings.Split(raw, "\n") {
		line = strings.TrimSpace(line)
		if strings.HasPrefix(line, "[") && strings.HasSuffix(line, "]") {
			section = strings.Trim(line, "[]")
			continue
		}
		if section != "Service" {
			continue
		}
		key, value, ok := strings.Cut(line, "=")
		if !ok {
			continue
		}
		key, value = strings.TrimSpace(key), strings.TrimSpace(value)
		// Only Restart=always qualifies: a graceful UI restart exits 0,
		// which on-failure does not restart, and a forced exit (1) is not
		// covered by on-success either. Later assignments win, and an
		// empty Restart= resets to the default (no).
		if key == "Restart" {
			settings.restarts = value == "always"
		}
		if key == "ExecStart" {
			// The executable is the first token (after any systemd prefix
			// characters); a substring match would also accept binaries
			// that merely contain this name, e.g. muxlio-backup. An empty
			// ExecStart= resets the command list.
			settings.ownsBinary = false
			if fields := strings.Fields(value); len(fields) > 0 {
				first := strings.TrimLeft(strings.Trim(fields[0], `"'`), "-+!@")
				settings.ownsBinary = filepath.Base(first) == exeBase
			}
		}
	}
}

func systemdForegroundSupervisor(unitPath string, supervised bool) (string, string) {
	if !supervised {
		return "", "this foreground process is not supervised; stop and start it with the operator procedure"
	}
	exe, err := os.Executable()
	if err != nil {
		return "", "this foreground deployment's supervisor could not be verified"
	}
	raw, err := os.ReadFile(unitPath)
	if err != nil {
		return "", "this foreground deployment has no installed supervisor configuration"
	}
	settings := unitServiceSettings{}
	applyUnitText(string(raw), filepath.Base(exe), &settings)
	// Drop-ins override the main unit in filename order; ignore unreadable
	// ones rather than failing the whole probe.
	dropIns, _ := filepath.Glob(unitPath + ".d/*.conf")
	sort.Strings(dropIns)
	for _, dropIn := range dropIns {
		if content, err := os.ReadFile(dropIn); err == nil {
			applyUnitText(string(content), filepath.Base(exe), &settings)
		}
	}
	if !settings.restarts {
		return "", "the installed supervisor is not configured to restart this service"
	}
	if !settings.ownsBinary {
		return "", "the installed supervisor configuration does not own this service binary"
	}
	return "systemd", ""
}
