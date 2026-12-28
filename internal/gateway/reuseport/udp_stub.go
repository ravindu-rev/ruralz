// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

//go:build !linux

package reuseport

import (
	"errors"
	"fmt"
	"syscall"
)

// ReceiveBuffer returns errors.ErrUnsupported: only Linux, where ruralzd
// runs, reports it.
func ReceiveBuffer(syscall.Conn) (int, error) {
	return 0, fmt.Errorf("reuseport: receive buffer: %w", errors.ErrUnsupported)
}
