// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

//go:build !linux

package proc

import (
	"context"
	"errors"
	"io"
)

// Hold holds a port on Linux only.
func Hold(context.Context) (int, io.Closer, error) { return 0, nil, errors.ErrUnsupported }
