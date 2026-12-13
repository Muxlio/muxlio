//go:build !unix

package main

import (
	"errors"
	"os"
	"os/exec"
)

type fileLockMode int

const (
	fileLockShared fileLockMode = iota
	fileLockExclusive
)

// The stdlib syscall package has no flock on this platform. Locking callers
// fail closed with errFileLockingUnsupported (declared in platform.go)
// instead of silently running unguarded.
const lockingSupported = false

func lockFile(file *os.File, mode fileLockMode, nonblocking bool) error {
	return errFileLockingUnsupported
}

func tryLockFile(file *os.File, mode fileLockMode) error {
	return errFileLockingUnsupported
}

func unlockFile(file *os.File) error {
	return nil
}

func lockWouldBlock(err error) bool {
	return false
}

// detachProcess is a no-op: this platform has no stdlib equivalent of setsid.
func detachProcess(cmd *exec.Cmd) {
}

// probeProcess cannot distinguish a dead process through the stdlib on this
// platform, so any located process is reported as signalable.
func probeProcess(proc *os.Process) error {
	if proc == nil {
		return errors.New("no process")
	}
	return nil
}

const openNonblockNoFollow = 0
