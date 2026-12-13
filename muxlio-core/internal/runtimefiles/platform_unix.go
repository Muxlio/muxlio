//go:build unix

package runtimefiles

import "syscall"

const openNoFollow = syscall.O_NOFOLLOW

const openNoFollowSupported = true
