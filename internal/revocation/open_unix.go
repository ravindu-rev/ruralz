// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

//go:build unix

package revocation

import (
	"os"
	"syscall"
)

// openNoBlock opens path for reading with O_NONBLOCK, so that a FIFO or a
// device whose open waits for a peer cannot block the poll. The caller
// checks that the opened file is a regular one, whose reads O_NONBLOCK
// does not change.
func openNoBlock(path string) (*os.File, error) {
	return os.OpenFile(path, os.O_RDONLY|syscall.O_NONBLOCK|syscall.O_NOCTTY, 0) //nolint:gosec // G304: the path is the operator's RURALZ_REVOCATION_FILE, never request input.
}
