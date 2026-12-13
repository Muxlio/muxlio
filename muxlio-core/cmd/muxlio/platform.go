package main

import "errors"

// errFileLockingUnsupported is returned by the !unix lock helpers in
// platform_other.go; there is no stdlib flock there, so locking callers fail
// closed with this explicit error instead of running unguarded.
var errFileLockingUnsupported = errors.New("file locking is not supported on this platform")

func lockErrorUnsupported(err error) bool {
	return errors.Is(err, errFileLockingUnsupported)
}

// lockHeldMessage renders a lock-acquisition failure. On platforms without
// file locking the explicit unsupported error is reported; heldMessage is
// used only when another process genuinely holds the lock.
func lockHeldMessage(err error, held string) string {
	if lockErrorUnsupported(err) {
		return err.Error()
	}
	return held
}
