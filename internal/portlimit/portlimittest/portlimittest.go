// Copyright 2027 Revington
// SPDX-License-Identifier: Apache-2.0

// Package portlimittest is the test support for the limits of
// internal/portlimit: connections that are pipes, on which a write waits until
// the other end read it, a client that sends a request byte by byte, and waits
// for the limits that a server armed on a clocktest.Fake.
package portlimittest

import (
	"bufio"
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"os"
	"sync"
	"testing"
	"time"

	"github.com/ravindu-rev/ruralz/internal/clock/clocktest"
)

// Waiting bounds how long a test waits for the goroutines under test, on real
// time. It is no limit of theirs.
const Waiting = 30 * time.Second

// Addresses of a Listener and of its clients, which are on the loopback, where
// a port takes a token without TLS.
const (
	Addr       = "127.0.0.1:8090"
	ClientAddr = "127.0.0.1:50000"
)

// Listener is a listener whose connections are pipes. A write to one waits
// until the other end read all of it, as it does on a socket whose buffers are
// full.
type Listener struct {
	conns chan net.Conn
	done  chan struct{}
	once  sync.Once
}

// NewListener returns a Listener that closes as the test ends.
func NewListener(t testing.TB) *Listener {
	l := &Listener{conns: make(chan net.Conn, 16), done: make(chan struct{})}
	t.Cleanup(func() { _ = l.Close() })
	return l
}

// Dial returns the client's end of a new connection, on which nothing waits
// longer than Waiting.
func (l *Listener) Dial(t testing.TB) net.Conn {
	t.Helper()
	client, server := net.Pipe()
	t.Cleanup(func() { _ = client.Close() })
	_ = client.SetDeadline(time.Now().Add(Waiting))
	l.conns <- end{server}
	return client
}

// end is the server's end of a connection.
type end struct{ net.Conn }

// LocalAddr implements net.Conn.
func (end) LocalAddr() net.Addr { return addr(Addr) }

// RemoteAddr implements net.Conn.
func (end) RemoteAddr() net.Addr { return addr(ClientAddr) }

// Accept implements net.Listener.
func (l *Listener) Accept() (net.Conn, error) {
	select {
	case c := <-l.conns:
		return c, nil
	case <-l.done:
		return nil, net.ErrClosed
	}
}

// Close implements net.Listener.
func (l *Listener) Close() error {
	l.once.Do(func() { close(l.done) })
	return nil
}

// Addr implements net.Listener.
func (l *Listener) Addr() net.Addr { return addr(Addr) }

type addr string

func (addr) Network() string  { return "pipe" }
func (a addr) String() string { return string(a) }

// Due waits until a limit is armed on clk that ends at at.
func Due(t testing.TB, clk *clocktest.Fake, at time.Time) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), Waiting)
	defer cancel()
	if err := clk.BlockUntilDue(ctx, at); err != nil {
		t.Fatalf("no limit ends at %s: %v", at.Format(time.TimeOnly), err)
	}
}

// Idle waits until no limit is armed on clk. A client may have an answer
// before the server is done with the write of it, whose limit a move of the
// clock would end.
func Idle(t testing.TB, clk *clocktest.Fake) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), Waiting)
	defer cancel()
	if err := clk.BlockUntil(ctx, 0); err != nil {
		t.Fatalf("%d limits outlive what they are for", clk.Pending())
	}
}

// Eventually waits for what the goroutines under test bring about.
func Eventually(t testing.TB, what string, cond func() bool) {
	t.Helper()
	for deadline := time.Now().Add(Waiting); !cond(); time.Sleep(time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
	}
}

// Receive returns the next value of c.
func Receive[T any](t testing.TB, what string, c <-chan T) T {
	t.Helper()
	select {
	case v := <-c:
		return v
	case <-time.After(Waiting):
		t.Fatalf("timed out waiting for %s", what)
	}
	panic("unreachable")
}

// Client is the client's end of an HTTP/1.1 connection.
type Client struct {
	net.Conn
	// Answers reads what the server sends.
	Answers *bufio.Reader

	t testing.TB
}

// NewClient returns the Client of a connection, on which TLS may run.
func NewClient(t testing.TB, c net.Conn) *Client {
	return &Client{Conn: c, Answers: bufio.NewReader(c), t: t}
}

// Send writes text, all of which the server takes.
func (c *Client) Send(text string) {
	c.t.Helper()
	if _, err := io.WriteString(c, text); err != nil {
		c.t.Fatalf("send %.40q: %v", text, err)
	}
}

// Answer is an answer whose header is there. Its body is closed as the test
// ends.
type Answer struct{ *http.Response }

// Answer reads the header of the next answer.
func (c *Client) Answer() Answer {
	c.t.Helper()
	resp, err := http.ReadResponse(c.Answers, nil)
	if err != nil {
		c.t.Fatalf("no answer: %v", err)
	}
	// Close reads an answer that is not over to its end.
	c.t.Cleanup(func() { _, _ = c.Close(), resp.Body.Close() })
	return Answer{resp}
}

// Text reads an answer to its end.
func (c *Client) Text(a Answer) string {
	c.t.Helper()
	b, err := io.ReadAll(a.Body)
	if err != nil {
		c.t.Fatalf("the answer broke off after %q: %v", b, err)
	}
	return string(b)
}

// Closed expects the end of the connection, and not a byte before it.
func (c *Client) Closed() {
	c.t.Helper()
	if b, err := io.ReadAll(c.Answers); len(b) != 0 || errors.Is(err, os.ErrDeadlineExceeded) {
		c.t.Fatalf("the connection goes on: %q, %v", b, err)
	}
}
