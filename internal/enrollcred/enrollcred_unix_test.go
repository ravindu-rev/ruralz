// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

//go:build unix

package enrollcred

import (
	"errors"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
)

// TestReadNeverWaitsForAPeer: a token file that is a named pipe, whose open
// waits for a writer, is refused at once.
func TestReadNeverWaitsForAPeer(t *testing.T) {
	path := filepath.Join(t.TempDir(), "token")
	if err := syscall.Mkfifo(path, 0o600); err != nil {
		t.Skipf("no named pipes here: %v", err)
	}
	if _, err := Read(path); !errors.Is(err, ErrCredential) || !strings.Contains(err.Error(), "not a regular file") {
		t.Errorf("Read of a named pipe = %v, want ErrCredential", err)
	}
}
