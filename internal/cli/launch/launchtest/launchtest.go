// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

//go:build unix

// Package launchtest drives the clock of a controllable-clock ruralzd that
// the CLI launches (docs/engineering/03-testing-and-quality-strategy.md
// "Hermetic rule scope"): the test holds one end of a stream socket, the
// child inherits the other as file descriptor 3 (launch.Options.ExtraFiles)
// and its clock moves only when the test advances it. Only tests import
// this package.
package launchtest

import (
	"bufio"
	"io"
	"net"
	"os"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/ravindu-rev/ruralz/internal/clock"
)

// NodeClock drives the child's clock over its command socket; the
// launcher closes the test's copy of the child's end once the child holds
// it, so the socket ends when the child exits.
type NodeClock struct {
	conn net.Conn
	r    *bufio.Reader
	gone bool
	// started is set once the start's answer was read, before the first
	// advance's.
	started bool
}

// CommandSocket returns a connected stream socket pair: the test's end,
// and the child's, which the launcher passes as file descriptor 3. The
// test's end carries the start command first, at the real time of the
// call, which the child reads before its first reading.
func CommandSocket(t testing.TB) (*NodeClock, *os.File) {
	t.Helper()
	syscall.ForkLock.RLock()
	fds, err := syscall.Socketpair(syscall.AF_UNIX, syscall.SOCK_STREAM, 0)
	if err == nil {
		syscall.CloseOnExec(fds[0])
		syscall.CloseOnExec(fds[1])
	}
	syscall.ForkLock.RUnlock()
	if err != nil {
		t.Fatal(err)
	}
	f := os.NewFile(uintptr(fds[0]), "clock-test")
	conn, err := net.FileConn(f)
	_ = f.Close()
	if err != nil {
		t.Fatal(err)
	}
	child := os.NewFile(uintptr(fds[1]), "clock-child")
	t.Cleanup(func() { _ = conn.Close(); _ = child.Close() })
	if _, err := io.WriteString(conn, clock.CommandStart+" "+time.Now().UTC().Format(clock.CommandTimeLayout)+"\n"); err != nil {
		t.Fatal(err)
	}
	return &NodeClock{conn: conn, r: bufio.NewReaderSize(conn, clock.MaxCommandBytes)}, child
}

// Advance moves the child's clock by d and waits for its answer, under a
// real-time deadline, and reports whether the child answered, the proof
// that its clock moved; a child that has exited answers nothing, which ends
// the clock for good.
func (c *NodeClock) Advance(t testing.TB, d time.Duration) bool {
	t.Helper()
	if c.gone {
		return false
	}
	_ = c.conn.SetDeadline(time.Now().Add(30 * time.Second))
	if _, err := io.WriteString(c.conn, clock.CommandAdvance+" "+d.String()+"\n"); err != nil {
		c.gone = true
		return false
	}
	if !c.started {
		line, err := c.r.ReadString('\n')
		if err != nil {
			c.gone = true
			return false
		}
		if strings.HasPrefix(line, clock.AnswerError) {
			t.Fatalf("the child's clock refused its start: %s", line)
		}
		c.started = true
	}
	line, err := c.r.ReadString('\n')
	if err != nil {
		c.gone = true
		return false
	}
	if strings.HasPrefix(line, clock.AnswerError) {
		t.Fatalf("the child's clock refused advance %v: %s", d, line)
	}
	return true
}
