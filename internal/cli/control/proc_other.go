// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

//go:build !unix

package control

import "syscall"

// processGroup returns no attributes: no ruralz-control is built for this
// platform, so serve refuses it before any launch.
func processGroup() *syscall.SysProcAttr { return nil }
