// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

//go:build linux

package sockbuf

import "syscall"

// notSentLowat is TCP_NOTSENT_LOWAT, which package syscall does not name.
const notSentLowat = 0x19

// limitUnsent sets TCP_NOTSENT_LOWAT.
func limitUnsent(fd int) {
	_ = syscall.SetsockoptInt(fd, syscall.IPPROTO_TCP, notSentLowat, Unsent)
}

// limitUnread sets SO_RCVBUF, and TCP_WINDOW_CLAMP after it. SO_RCVBUF ends the
// kernel's own growth of the buffer. On a connection that is open already, Linux
// 6.1 and others then keep the window that it began with, 64 KiB, until the
// second option lifts it; Linux 6.12 and later need only the first.
func limitUnread(fd, n int) {
	_ = syscall.SetsockoptInt(fd, syscall.SOL_SOCKET, syscall.SO_RCVBUF, n)
	_ = syscall.SetsockoptInt(fd, syscall.IPPROTO_TCP, syscall.TCP_WINDOW_CLAMP, n)
}
