//go:build !unix

package runtimefiles

// openNoFollow is 0 and openNoFollowSupported is false on this platform:
// callers must fail closed rather than silently dropping the NOFOLLOW
// symlink protection.
const openNoFollow = 0

const openNoFollowSupported = false
