// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

//go:build unix

package enrollcred

import (
	"os"
	"syscall"
)

// openFile opens a file read-only with O_NONBLOCK, so a FIFO or a device
// whose open waits for a peer cannot block an Enrollment, and O_NOCTTY. The
// caller refuses anything but a regular file before reading.
// Symbolic links are followed, as a mounted secret is one.
func openFile(path string) (*os.File, error) {
	return os.OpenFile(path, os.O_RDONLY|syscall.O_NONBLOCK|syscall.O_NOCTTY, 0) //nolint:gosec // G304: the token file the process settings name, or a file beside it
}
