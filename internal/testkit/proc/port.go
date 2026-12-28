// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package proc

import (
	"context"
	"errors"
	"fmt"
	"net"
	"testing"
)

// FreePort returns a port on 127.0.0.1 that no other socket takes before
// the test ends, as HoldPort does, and fails the test when there is none.
func FreePort(t testing.TB) int {
	t.Helper()
	port, err := HoldPort(t.Context(), t)
	if err != nil {
		t.Fatal(err)
	}
	return port
}

// HoldPort returns a port on 127.0.0.1 that no other socket takes before
// the test ends: on Linux Hold holds it until then. Elsewhere the port is
// free when HoldPort returns.
func HoldPort(ctx context.Context, t testing.TB) (int, error) {
	port, holder, err := Hold(ctx)
	if errors.Is(err, errors.ErrUnsupported) {
		ln, err := (&net.ListenConfig{}).Listen(ctx, "tcp", "127.0.0.1:0")
		if err != nil {
			return 0, fmt.Errorf("proc: free port: %w", err)
		}
		defer func() { _ = ln.Close() }()
		return ln.Addr().(*net.TCPAddr).Port, nil
	}
	if err != nil {
		return 0, err
	}
	t.Cleanup(func() { _ = holder.Close() })
	return port, nil
}
