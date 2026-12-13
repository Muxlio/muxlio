//go:build linux

package main

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestForegroundSupervisorRequiresRestartingSystemdUnit(t *testing.T) {
	unitPath := filepath.Join(t.TempDir(), "muxlio.service")
	if owner, detail := systemdForegroundSupervisor(unitPath, true); owner != "" || !strings.Contains(detail, "supervisor configuration") {
		t.Fatalf("missing unit owner=%q detail=%q", owner, detail)
	}
	exeBase := filepath.Base(mustExecutable(t))
	owned := fmt.Sprintf("[Service]\nExecStart=/opt/muxlio/bin/%s service start\nRestart=always\n", exeBase)
	if err := os.WriteFile(unitPath, []byte(owned), 0600); err != nil {
		t.Fatal(err)
	}
	if owner, detail := systemdForegroundSupervisor(unitPath, false); owner != "" || !strings.Contains(detail, "not supervised") {
		t.Fatalf("unsupervised owner=%q detail=%q", owner, detail)
	}
	if owner, detail := systemdForegroundSupervisor(unitPath, true); owner != "systemd" || detail != "" {
		t.Fatalf("supervised owner=%q detail=%q", owner, detail)
	}
	restartDisabled := strings.Replace(owned, "Restart=always", "Restart=no", 1)
	if err := os.WriteFile(unitPath, []byte(restartDisabled), 0600); err != nil {
		t.Fatal(err)
	}
	if owner, detail := systemdForegroundSupervisor(unitPath, true); owner != "" || !strings.Contains(detail, "not configured to restart") {
		t.Fatalf("restart-disabled owner=%q detail=%q", owner, detail)
	}
	// Only Restart=always recovers both graceful (exit 0) and forced
	// (exit 1) restart shutdowns; on-failure ignores clean exits and
	// on-success ignores forced ones.
	for _, mode := range []string{"on-failure", "on-success"} {
		body := strings.Replace(owned, "Restart=always", "Restart="+mode, 1)
		if err := os.WriteFile(unitPath, []byte(body), 0600); err != nil {
			t.Fatal(err)
		}
		if owner, detail := systemdForegroundSupervisor(unitPath, true); owner != "" || !strings.Contains(detail, "not configured to restart") {
			t.Fatalf("restart=%s owner=%q detail=%q, want not configured to restart", mode, owner, detail)
		}
	}
	// An ExecStart binary that merely contains this binary's name as a
	// substring does not own it.
	substringBinary := strings.Replace(owned, "/opt/muxlio/bin/"+exeBase, "/opt/muxlio/bin/"+exeBase+"-backup", 1)
	if err := os.WriteFile(unitPath, []byte(substringBinary), 0600); err != nil {
		t.Fatal(err)
	}
	if owner, detail := systemdForegroundSupervisor(unitPath, true); owner != "" || !strings.Contains(detail, "does not own this service binary") {
		t.Fatalf("substring-binary owner=%q detail=%q", owner, detail)
	}
	foreignBinary := strings.Replace(owned, "/opt/muxlio/bin/"+exeBase, "/opt/muxlio/bin/some-other-binary", 1)
	if err := os.WriteFile(unitPath, []byte(foreignBinary), 0600); err != nil {
		t.Fatal(err)
	}
	if owner, detail := systemdForegroundSupervisor(unitPath, true); owner != "" || !strings.Contains(detail, "does not own this service binary") {
		t.Fatalf("foreign binary owner=%q detail=%q", owner, detail)
	}
}

// TestSystemdUnitPathsIncludeUserAndSystem pins the candidate search: the
// user unit (XDG_CONFIG_HOME) plus the system unit locations, so both
// deployment layouts can be recognized.
func TestSystemdUnitPathsIncludeUserAndSystem(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", "/tmp/xdg-test")
	paths := systemdUnitPaths()
	if len(paths) == 0 || paths[0] != "/tmp/xdg-test/systemd/user/muxlio.service" {
		t.Fatalf("paths=%v, want user unit first", paths)
	}
	foundEtc := false
	for _, p := range paths {
		if p == "/etc/systemd/system/muxlio.service" {
			foundEtc = true
		}
	}
	if !foundEtc {
		t.Fatalf("paths=%v, want /etc/systemd/system/muxlio.service included", paths)
	}
}

// TestSystemdUnitLastAssignmentWinsAndDropIns pins systemd semantics: a
// later Restart=/ExecStart= assignment (including an empty reset) replaces
// earlier ones, and <unit>.d/*.conf drop-ins override the main unit in
// filename order.
func TestSystemdUnitLastAssignmentWinsAndDropIns(t *testing.T) {
	dir := t.TempDir()
	unitPath := filepath.Join(dir, "muxlio.service")
	exeBase := filepath.Base(mustExecutable(t))
	write := func(body string) {
		t.Helper()
		if err := os.WriteFile(unitPath, []byte(body), 0600); err != nil {
			t.Fatal(err)
		}
	}
	owned := fmt.Sprintf("ExecStart=/opt/muxlio/bin/%s service start\n", exeBase)
	cases := []struct {
		name string
		body string
		want string // "" when rejected
	}{
		{"restart disabled last", "[Service]\nRestart=always\n" + owned + "Restart=no\n", ""},
		{"restart enabled last", "[Service]\nRestart=no\n" + owned + "Restart=always\n", ""},
		{"restart reset", "[Service]\nRestart=always\n" + owned + "Restart=\n", ""},
		{"execstart reset", "[Service]\nRestart=always\n" + owned + "ExecStart=\n", ""},
		{"restart always only", "[Service]\nRestart=always\n" + owned, "systemd"},
	}
	// Fix up the enabled-last case: it must be accepted.
	cases[1].want = "systemd"
	for _, tc := range cases {
		write(tc.body)
		if owner, detail := systemdForegroundSupervisor(unitPath, true); owner != tc.want {
			t.Fatalf("%s: owner=%q detail=%q, want %q", tc.name, owner, detail, tc.want)
		}
	}
	// Drop-in overrides main unit in both directions.
	dropInDir := unitPath + ".d"
	if err := os.MkdirAll(dropInDir, 0700); err != nil {
		t.Fatal(err)
	}
	write("[Service]\nRestart=no\n" + owned)
	if err := os.WriteFile(filepath.Join(dropInDir, "10-enable.conf"), []byte("[Service]\nRestart=always\n"), 0600); err != nil {
		t.Fatal(err)
	}
	if owner, detail := systemdForegroundSupervisor(unitPath, true); owner != "systemd" {
		t.Fatalf("drop-in enable: owner=%q detail=%q, want systemd", owner, detail)
	}
	write("[Service]\nRestart=always\n" + owned)
	if err := os.WriteFile(filepath.Join(dropInDir, "10-enable.conf"), []byte("[Service]\nRestart=no\n"), 0600); err != nil {
		t.Fatal(err)
	}
	if owner, detail := systemdForegroundSupervisor(unitPath, true); owner != "" || !strings.Contains(detail, "not configured to restart") {
		t.Fatalf("drop-in disable: owner=%q detail=%q, want rejection", owner, detail)
	}
	// Orphans adopted by PID 1 live in init.scope, not the unit cgroup.
	if cgroupInUnit("0::/init.scope\n", "muxlio.service") {
		t.Fatal("init.scope orphan cgroup recognized as unit membership")
	}
	// Candidate ordering follows the slice the process actually runs in.
	paths := []string{"/home/u/.config/systemd/user/muxlio.service", "/etc/systemd/system/muxlio.service"}
	if got := orderUnitPathsByCgroup(paths, "0::/system.slice/muxlio.service\n"); got[0] != paths[1] {
		t.Fatalf("system slice ordering = %v, want system unit first", got)
	}
	if got := orderUnitPathsByCgroup(paths, "0::/user.slice/user-1000.slice/user@1000.service/muxlio.service\n"); got[0] != paths[0] {
		t.Fatalf("user slice ordering = %v, want user unit first", got)
	}
}

// TestLinuxSupervisionEvidence pins the cgroup/parent-cmdline supervision
// evidence that replaces the PPID==1-only check (valid only for system
// units; a --user manager has its own PID).
func TestLinuxSupervisionEvidence(t *testing.T) {
	if !cgroupInUnit("0::/user.slice/user-1000.slice/user@1000.service/app.slice/muxlio.service\n", "muxlio.service") {
		t.Fatal("user-slice cgroup not recognized")
	}
	if !cgroupInUnit("0::/system.slice/muxlio.service\n", "muxlio.service") {
		t.Fatal("system-slice cgroup not recognized")
	}
	if cgroupInUnit("0::/system.slice/sshd.service\n", "muxlio.service") {
		t.Fatal("unrelated cgroup recognized")
	}
	if cgroupInUnit("0::/system.slice/muxlio.service2\n", "muxlio.service") {
		t.Fatal("cgroup segment merely prefixed by the unit name recognized")
	}
	if !parentCmdlineIsSystemd("/usr/lib/systemd/systemd\x00--user\x00") {
		t.Fatal("systemd --user parent not recognized")
	}
	if !parentCmdlineIsSystemd("/sbin/init\x00") {
		t.Fatal("init parent not recognized")
	}
	if parentCmdlineIsSystemd("/bin/bash\x00") {
		t.Fatal("shell parent recognized as systemd")
	}
	if parentCmdlineIsSystemd("/usr/lib/systemd/systemd-resolved\x00") {
		t.Fatal("systemd-resolved parent recognized as the service manager")
	}
	if parentCmdlineIsSystemd("") {
		t.Fatal("empty cmdline recognized as systemd")
	}
}
