// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

//go:build !linux

package proc

import (
	"errors"
	"fmt"
	"os"
	"syscall"
)

func sysProcAttr() *syscall.SysProcAttr { return nil }

func killTree(int) {}

func checkChild(int) error { return errors.ErrUnsupported }

// Children is supported on Linux only.
func (p *Process) Children() ([]int, error) {
	return nil, fmt.Errorf("proc: children of %s: %w", p.name, errors.ErrUnsupported)
}

// Signaled is supported on Linux only.
func (p *Process) Signaled() (os.Signal, bool) { return nil, false }
