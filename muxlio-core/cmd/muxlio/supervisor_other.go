//go:build !darwin && !linux

package main

// foregroundSupervisor: no supervisor-verification mechanism is implemented
// for this platform, so a foreground process is never treated as owned by a
// restarting supervisor.
func foregroundSupervisor(supervised bool) (string, string) {
	if !supervised {
		return "", "this foreground process is not supervised; stop and start it with the operator procedure"
	}
	return "", "this foreground deployment has no supported supervisor on this platform"
}
