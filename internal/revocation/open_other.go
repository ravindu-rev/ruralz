// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

//go:build !unix

package revocation

import "os"

// openNoBlock opens path for reading. Outside unix there is no O_NONBLOCK
// open; the caller checks that the opened file is a regular one.
func openNoBlock(path string) (*os.File, error) {
	return os.Open(path) //nolint:gosec // G304: the path is the operator's RURALZ_REVOCATION_FILE, never request input.
}
