//go:build darwin

package main

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestForegroundSupervisorRequiresKeepAliveOwner(t *testing.T) {
	plistPath := filepath.Join(t.TempDir(), "io.muxlio.service.plist")
	if owner, detail := launchdForegroundSupervisor(plistPath, true); owner != "" || !strings.Contains(detail, "supervisor configuration") {
		t.Fatalf("missing plist owner=%q detail=%q", owner, detail)
	}
	exeBase := filepath.Base(mustExecutable(t))
	owned := fmt.Sprintf(`<?xml version="1.0"?><plist><dict><key>KeepAlive</key><true/><key>ProgramArguments</key><array><string>/opt/muxlio/bin/%s</string></array></dict></plist>`, exeBase)
	if err := os.WriteFile(plistPath, []byte(owned), 0600); err != nil {
		t.Fatal(err)
	}
	if owner, detail := launchdForegroundSupervisor(plistPath, false); owner != "" || !strings.Contains(detail, "not supervised") {
		t.Fatalf("unsupervised owner=%q detail=%q", owner, detail)
	}
	if owner, detail := launchdForegroundSupervisor(plistPath, true); owner != "launchd" || detail != "" {
		t.Fatalf("supervised owner=%q detail=%q", owner, detail)
	}
	keepAliveDisabled := strings.Replace(owned, "<key>KeepAlive</key><true/>", "<key>KeepAlive</key><false/>", 1)
	if err := os.WriteFile(plistPath, []byte(keepAliveDisabled), 0600); err != nil {
		t.Fatal(err)
	}
	if owner, detail := launchdForegroundSupervisor(plistPath, true); owner != "" || !strings.Contains(detail, "not configured to restart") {
		t.Fatalf("keepalive-disabled owner=%q detail=%q", owner, detail)
	}
	foreignBinary := strings.Replace(owned, "/opt/muxlio/bin/"+exeBase, "/opt/muxlio/bin/some-other-binary", 1)
	if err := os.WriteFile(plistPath, []byte(foreignBinary), 0600); err != nil {
		t.Fatal(err)
	}
	if owner, detail := launchdForegroundSupervisor(plistPath, true); owner != "" || !strings.Contains(detail, "does not own this service binary") {
		t.Fatalf("foreign binary owner=%q detail=%q", owner, detail)
	}
}
