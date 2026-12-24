// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

//go:build unix

package topology

import "syscall"

// standinGroup puts the fake ruralz-control in a process group of its own.
func standinGroup() *syscall.SysProcAttr { return &syscall.SysProcAttr{Setpgid: true} }
