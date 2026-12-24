// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

//go:build !linux

package proc

import (
	"errors"
	"fmt"
)

func setupPIDNS() error {
	return fmt.Errorf("proc: PID namespaces: %w", errors.ErrUnsupported)
}

// SetupNetNS needs Linux network namespaces.
func SetupNetNS() error {
	return fmt.Errorf("proc: network namespaces: %w", errors.ErrUnsupported)
}
