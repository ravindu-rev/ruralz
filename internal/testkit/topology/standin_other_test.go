// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

//go:build !unix

package topology

import "syscall"

// standinGroup sets nothing: only Unix has process groups.
func standinGroup() *syscall.SysProcAttr { return nil }
