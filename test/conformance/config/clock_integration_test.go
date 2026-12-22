// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

//go:build integration

package config

import (
	"bufio"
	"context"
	"fmt"
	"io"
	"net"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ravindu-rev/ruralz/internal/clock"
	"github.com/ravindu-rev/ruralz/internal/testkit/proc"
)

// startable reports whether the built servers can be started here: a release
// build, or the controllable-clock build where a process inherits its clock
// socket (clockSockets).
func startable() bool { return !builtBinaries.TestClock || clockSockets }

// skipUnstartable skips a test of a built server that cannot be started
// here.
func skipUnstartable(t testing.TB) {
	t.Helper()
	if !startable() {
		t.Skip("a controllable-clock build starts only where a process inherits its clock socket")
	}
}

// startServer starts a built server with start. A controllable-clock build
// starts its clock at at; the clock is nil for a release build, which keeps
// real time. Beside an error the process is not nil when it did start.
func startServer(ctx context.Context, start func(proc.Spec) (*proc.Process, error), spec proc.Spec, at time.Time) (*proc.Process, *commandClock, error) {
	if !builtBinaries.TestClock {
		p, err := start(spec)
		return p, nil, err
	}
	conn, child, err := commandSocket()
	if err != nil {
		return nil, nil, err
	}
	spec.ExtraFiles = []*os.File{child}
	p, err := start(spec)
	// The process has its own copy now; closing this one at once ends the
	// socket when the process exits, so one that dies fails its clock's start
	// rather than hanging it.
	_ = child.Close()
	if err != nil {
		_ = conn.Close()
		return nil, nil, err
	}
	clk, err := startClock(ctx, conn, at)
	if err != nil {
		_ = conn.Close()
		return p, nil, err
	}
	return p, clk, nil
}

// commandClock is the clock of a controllable-clock build under test, which
// moves only when the suite advances it (internal/clock.Commanded). Its
// methods are safe for concurrent use.
type commandClock struct {
	conn net.Conn
	r    *bufio.Reader

	mu  sync.Mutex
	now time.Time
	// broken is the first failure, after which an answer may be that of an
	// earlier command.
	broken error
}

// startClock starts the clock of the process at the other end of conn at at,
// the first command on its socket.
func startClock(ctx context.Context, conn net.Conn, at time.Time) (*commandClock, error) {
	c := &commandClock{conn: conn, r: bufio.NewReaderSize(conn, clock.MaxCommandBytes)}
	if err := c.commandLocked(ctx, clock.CommandStart+" "+at.UTC().Format(clock.CommandTimeLayout), at); err != nil {
		return nil, fmt.Errorf("start the clock: %w", err)
	}
	return c, nil
}

// close ends the clock, which stays at its last time.
func (c *commandClock) close() { _ = c.conn.Close() }

// Now returns the time the process reads.
func (c *commandClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now
}

// advance moves the clock forward by d and returns once every timer due by
// then has fired.
func (c *commandClock) advance(ctx context.Context, d time.Duration) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.broken == nil {
		c.broken = c.commandLocked(ctx, clock.CommandAdvance+" "+d.String(), c.now.Add(d))
	}
	if c.broken != nil {
		return fmt.Errorf("advance the clock: %w", c.broken)
	}
	return nil
}

// commandLocked sends a command, after which the clock reads want.
func (c *commandClock) commandLocked(ctx context.Context, line string, want time.Time) error {
	deadline, _ := ctx.Deadline()
	if err := c.conn.SetDeadline(deadline); err != nil {
		return err
	}
	if _, err := io.WriteString(c.conn, line+"\n"); err != nil {
		return err
	}
	answer, err := c.r.ReadString('\n')
	if err != nil {
		return err
	}
	if got, err := time.Parse(time.RFC3339Nano, strings.TrimSuffix(answer, "\n")); err != nil || !got.Equal(want) {
		return fmt.Errorf("the process answers %q to %q, want %v", answer, line, want)
	}
	c.now = want
	return nil
}
