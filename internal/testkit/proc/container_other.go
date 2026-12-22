// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

//go:build !linux

package proc

import (
	"errors"
	"fmt"
	"syscall"
)

func onSpareThread(f func()) { go f() }

func (c *Container) attr(*syscall.SysProcAttr) {}

// Close has nothing to let go of: only Linux has a NetNS.
func (*NetNS) Close() error { return nil }

// enter needs Linux mount and network namespaces.
func (c *Container) enter() error {
	return fmt.Errorf("container: %w", errors.ErrUnsupported)
}
