// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

//go:build unix

package fdlimit

import "syscall"

// Limit returns the process's soft RLIMIT_NOFILE. Go raised it to the hard
// limit at start.
func Limit() (uint64, bool) {
	var r syscall.Rlimit
	if err := syscall.Getrlimit(syscall.RLIMIT_NOFILE, &r); err != nil {
		return 0, false
	}
	return uint64(r.Cur), true //nolint:unconvert // Rlimit.Cur is int64 on some platforms.
}
