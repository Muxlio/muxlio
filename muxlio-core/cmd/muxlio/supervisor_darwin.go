//go:build darwin

package main

import (
	"os"
	"path/filepath"
	"regexp"
)

// foregroundSupervisor reports whether a supervised foreground process is
// owned by launchd with KeepAlive enabled for this binary.
func foregroundSupervisor(supervised bool) (string, string) {
	return launchdForegroundSupervisor(launchdPlistPath(), supervised)
}

func launchdForegroundSupervisor(plistPath string, supervised bool) (string, string) {
	if !supervised {
		return "", "this foreground process is not supervised; stop and start it with the operator procedure"
	}
	exe, err := os.Executable()
	if err != nil {
		return "", "this foreground deployment's supervisor could not be verified"
	}
	raw, err := os.ReadFile(plistPath)
	if err != nil {
		return "", "this foreground deployment has no installed supervisor configuration"
	}
	body := string(raw)
	keepAlive := regexp.MustCompile(`(?s)<key>KeepAlive</key>\s*<(true|false)\s*/>`).FindStringSubmatch(body)
	if keepAlive == nil || keepAlive[1] != "true" {
		return "", "the installed supervisor is not configured to restart this service"
	}
	ownsBinary := regexp.MustCompile(`(?s)<string>[^<]*` + regexp.QuoteMeta(filepath.Base(exe)) + `[^<]*</string>`).MatchString(body)
	if !ownsBinary {
		return "", "the installed supervisor configuration does not own this service binary"
	}
	return "launchd", ""
}

func launchdPlistPath() string {
	home := os.Getenv("HOME")
	if home == "" {
		home, _ = os.UserHomeDir()
	}
	return filepath.Join(home, "Library", "LaunchAgents", "io.muxlio.service.plist")
}
