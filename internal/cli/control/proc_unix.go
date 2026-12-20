// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

//go:build unix

package control

import "syscall"

// processGroup puts the replica in a process group of its own, so the
// terminal's signals reach only ruralz.
func processGroup() *syscall.SysProcAttr { return &syscall.SysProcAttr{Setpgid: true} }
