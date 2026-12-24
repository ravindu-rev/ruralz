// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

//go:build !linux

package proc

import (
	"errors"
	"fmt"
	"os"
)

// Terminal is a pseudo-terminal, which NewTerminal opens on Linux only.
type Terminal struct{ process *os.File }

// NewTerminal needs Linux.
func NewTerminal() (*Terminal, error) {
	return nil, fmt.Errorf("proc: terminal: %w", errors.ErrUnsupported)
}

// Name returns nothing: there is no Terminal here.
func (*Terminal) Name() string { return "" }

// Read reads from nowhere.
func (*Terminal) Read([]byte) (int, error) { return 0, errors.ErrUnsupported }

// Type types nowhere.
func (*Terminal) Type(string) error { return errors.ErrUnsupported }

// Close closes nothing.
func (*Terminal) Close() error { return nil }
