//go:build unix

package main

import (
	"os"
	"os/exec"
	"syscall"
)

const lockingSupported = true

type fileLockMode int

const (
	fileLockShared fileLockMode = iota
	fileLockExclusive
)

// lockFile applies an flock to file. When nonblocking is false the call
// blocks until the lock can be acquired.
func lockFile(file *os.File, mode fileLockMode, nonblocking bool) error {
	op := syscall.LOCK_EX
	if mode == fileLockShared {
		op = syscall.LOCK_SH
	}
	if nonblocking {
		op |= syscall.LOCK_NB
	}
	return syscall.Flock(int(file.Fd()), op)
}

func tryLockFile(file *os.File, mode fileLockMode) error {
	return lockFile(file, mode, true)
}

func unlockFile(file *os.File) error {
	return syscall.Flock(int(file.Fd()), syscall.LOCK_UN)
}

// lockWouldBlock reports whether err means a nonblocking lock attempt could
// not be granted because another process holds the lock.
func lockWouldBlock(err error) bool {
	return err == syscall.EWOULDBLOCK || err == syscall.EAGAIN
}

// detachProcess puts cmd in its own session so it survives the parent's exit
// without terminal signals.
func detachProcess(cmd *exec.Cmd) {
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
}

// probeProcess reports whether proc can be signaled, using signal 0 so no
// signal is actually delivered.
func probeProcess(proc *os.Process) error {
	return proc.Signal(syscall.Signal(0))
}

// openNonblockNoFollow refuses to follow a final symlink and never blocks on
// a FIFO when probing a lock file.
const openNonblockNoFollow = syscall.O_NONBLOCK | syscall.O_NOFOLLOW
