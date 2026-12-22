// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package gitops

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net"
	"testing"
)

// echo serves one connection at a time on the loopback interface with f and
// returns its address.
func echo(t *testing.T, f func(net.Conn)) string {
	t.Helper()
	var lc net.ListenConfig
	ln, err := lc.Listen(t.Context(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	done := make(chan struct{})
	go func() {
		defer close(done)
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			f(c)
			_ = c.Close()
		}
	}()
	t.Cleanup(func() {
		_ = ln.Close()
		<-done
	})
	return ln.Addr().String()
}

// connect dials r, sends the SOCKS5 greeting with the given user and
// password and a CONNECT to a host the relay does not reach, and returns
// the connection with what the relay answered.
func connect(t *testing.T, r *relay, user, password string) (net.Conn, []byte) {
	t.Helper()
	var d net.Dialer
	c, err := d.DialContext(t.Context(), "tcp", r.ln.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = c.Close() })
	msg := []byte{5, 1, 2, 1, byte(len(user))}                                   //nolint:gosec // G115: a short name.
	msg = append(append(append(msg, user...), byte(len(password))), password...) //nolint:gosec // G115: a short password.
	msg = append(append(msg, 5, 1, 0, 3, 11), "example.com"...)
	if _, err := c.Write(append(msg, 0, 22)); err != nil {
		t.Fatal(err)
	}
	answer := make([]byte, 14)
	n, _ := io.ReadFull(c, answer)
	return c, answer[:n]
}

// TestRelay relays one connection to its one server, whatever address the
// client names, once the client proved the password.
func TestRelay(t *testing.T) {
	target := echo(t, func(c net.Conn) { _, _ = io.Copy(c, c) })
	r, err := startRelay(t.Context(), target, 100)
	if err != nil {
		t.Fatal(err)
	}
	defer r.close()
	granted := []byte{5, 2, 1, 0, 5, 0, 0, 1, 0, 0, 0, 0, 0, 0}
	for name, password := range map[string]string{"a wrong password": r.user, "no password": ""} {
		if _, answer := connect(t, r, r.user, password); !bytes.Equal(answer, []byte{5, 2, 1, 1}) {
			t.Errorf("%s: the relay answers % x", name, answer)
		}
	}
	c, answer := connect(t, r, r.user, r.password)
	if !bytes.Equal(answer, granted) {
		t.Fatalf("the relay answers % x, want % x", answer, granted)
	}
	if _, err := c.Write([]byte("ping")); err != nil {
		t.Fatal(err)
	}
	pong := make([]byte, 4)
	if _, err := io.ReadFull(c, pong); err != nil || string(pong) != "ping" {
		t.Errorf("through the relay: %q, %v", pong, err)
	}
	if err := r.err(); err != nil {
		t.Errorf("err = %v", err)
	}
}

// TestRelayBudget ends the connection of a server that sends more than the
// budget, and says why.
func TestRelayBudget(t *testing.T) {
	target := echo(t, func(c net.Conn) { _, _ = c.Write(make([]byte, 64)) })
	for _, tt := range []struct {
		budget int64
		want   error
	}{{64, nil}, {63, errBudget}} {
		r, err := startRelay(t.Context(), target, tt.budget)
		if err != nil {
			t.Fatal(err)
		}
		c, _ := connect(t, r, r.user, r.password)
		n, err := io.Copy(io.Discard, c)
		if err != nil || n > tt.budget+1 {
			t.Errorf("budget %d: read %d bytes, %v", tt.budget, n, err)
		}
		r.close()
		if err := r.err(); !errors.Is(err, tt.want) {
			t.Errorf("budget %d: err = %v, want %v", tt.budget, err, tt.want)
		}
	}
}

// TestRelayEnds ends a connection whose server says nothing with the
// context, and reports a server nothing listens on.
func TestRelayEnds(t *testing.T) {
	target := echo(t, func(c net.Conn) { _, _ = io.Copy(io.Discard, c) })
	ctx, cancel := context.WithCancel(t.Context())
	r, err := startRelay(ctx, target, 100)
	if err != nil {
		t.Fatal(err)
	}
	c, _ := connect(t, r, r.user, r.password)
	cancel()
	if _, err := io.Copy(io.Discard, c); err != nil && !errors.Is(err, net.ErrClosed) {
		t.Logf("the connection ends with %v", err)
	}
	r.close()

	var lc net.ListenConfig
	ln, err := lc.Listen(t.Context(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	gone := ln.Addr().String()
	_ = ln.Close()
	if r, err = startRelay(t.Context(), gone, 100); err != nil {
		t.Fatal(err)
	}
	_, answer := connect(t, r, r.user, r.password)
	r.close()
	if !bytes.Equal(answer, []byte{5, 2, 1, 0, 5, 5, 0, 1, 0, 0, 0, 0, 0, 0}) || r.err() == nil {
		t.Errorf("the relay answers % x with err %v, want connection refused", answer, r.err())
	}
}
