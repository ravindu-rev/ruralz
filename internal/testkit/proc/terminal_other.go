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
type Terminal struct{}

// NewTerminal needs Linux.
func NewTerminal() (*Terminal, error) {
	return nil, fmt.Errorf("proc: terminal: %w", errors.ErrUnsupported)
}

// File returns nothing: there is no Terminal here.
func (*Terminal) File() *os.File { return nil }

// Type types nowhere.
func (*Terminal) Type(string) error { return errors.ErrUnsupported }

// Close closes nothing.
func (*Terminal) Close() error { return nil }
