// Copyright 2027 Revington
// SPDX-License-Identifier: Apache-2.0

//go:build !windows

package client

import (
	"errors"
	"syscall"
)

// reset reports the error of a connection that the other side has ended without reading all that
// was sent to it.
func reset(err error) bool {
	return errors.Is(err, syscall.ECONNRESET) || errors.Is(err, syscall.EPIPE)
}
