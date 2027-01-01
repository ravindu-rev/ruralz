// Copyright 2027 Revington
// SPDX-License-Identifier: Apache-2.0

package portlimit

import (
	"errors"
	"io"
	"log/slog"
	"net"
	"net/http"
	"testing"
	"time"

	"github.com/ravindu-rev/ruralz/internal/clock/clocktest"
	"github.com/ravindu-rev/ruralz/internal/portlimit/portlimittest"
)

// accept returns the server's end of the next connection.
func accept(t *testing.T, ln net.Listener) net.Conn {
	t.Helper()
	c, err := ln.Accept()
	if err != nil {
		t.Fatal(err)
	}
	return c
}

// refusedAtOnce expects that the other end closed c without a byte.
func refusedAtOnce(t *testing.T, c net.Conn) {
	t.Helper()
	_ = c.SetDeadline(time.Now().Add(portlimittest.Waiting))
	if n, err := c.Read(make([]byte, 1)); n != 0 || !errors.Is(err, io.EOF) {
		t.Errorf("a connection over the ceiling reads %d bytes and %v, want its end", n, err)
	}
}

// TestCeiling closes a connection that comes to a full port at once and goes
// on to the next one, for which there is room again once another has closed,
// however often that is closed.
func TestCeiling(t *testing.T) {
	inner, count := portlimittest.NewListener(t), &counter{}
	ln := Listen(inner, Options{Max: 2, Clock: clocktest.New(epoch()), Refused: count})
	inner.Dial(t)
	inner.Dial(t)
	first, second := accept(t, ln), accept(t, ln)
	next := make(chan net.Conn, 1)
	go func() {
		if c, err := ln.Accept(); err == nil {
			next <- c
		}
	}()
	refusedAtOnce(t, inner.Dial(t))
	refusedAtOnce(t, inner.Dial(t))
	if n, refused := ln.Open(), count.n.Load(); n != 2 || refused != 2 {
		t.Errorf("%d connections are open and %d were refused, want 2 and 2", n, refused)
	}
	for range 2 {
		_ = first.Close()
	}
	if n := ln.Open(); n != 1 {
		t.Errorf("after one of two connections closed twice, %d count, want 1", n)
	}
	inner.Dial(t)
	third := portlimittest.Receive(t, "a connection there is room for", next)
	_, _ = second.Close(), third.Close()
	if n := ln.Open(); n != 0 {
		t.Errorf("%d connections count after all have closed", n)
	}
}

// TestCeilingCountsUntilTheClose keeps the place of a connection whose client
// is gone until the server closes it, and gives it back when a client that
// takes nothing ends it.
func TestCeilingCountsUntilTheClose(t *testing.T) {
	inner, clk := portlimittest.NewListener(t), clocktest.New(epoch())
	ln := Listen(inner, Options{Max: 2, Clock: clk})
	client := inner.Dial(t)
	c := accept(t, ln)
	_ = client.Close()
	if _, err := c.Read(make([]byte, 1)); !errors.Is(err, io.EOF) {
		t.Fatalf("a read of a client that is gone: %v", err)
	}
	if n := ln.Open(); n != 1 {
		t.Errorf("%d connections count while the server has one open", n)
	}
	inner.Dial(t)
	stuck := accept(t, ln)
	failed := make(chan error, 1)
	go func() {
		_, err := stuck.Write([]byte("x"))
		failed <- err
	}()
	portlimittest.Due(t, clk, epoch().Add(StallTime))
	clk.Advance(StallTime)
	if err := portlimittest.Receive(t, "a write to a client that takes nothing", failed); err == nil {
		t.Error("a write that nobody took succeeded")
	}
	if n := ln.Open(); n != 1 {
		t.Errorf("%d connections count after a stalled one, want the other alone", n)
	}
	_ = c.Close()
}

// TestCeilingWithoutACertificate holds the connections without a certificate
// to their own ceiling, from when the handshake tells: until then, and with a
// certificate, a connection counts among all alone.
func TestCeilingWithoutACertificate(t *testing.T) {
	inner, count := portlimittest.NewListener(t), &counter{}
	ln := Listen(inner, Options{Max: 4, MaxUncertified: 1, Clock: clocktest.New(epoch()), Refused: count})
	clients, conns := make([]net.Conn, 4), make([]net.Conn, 4)
	for i := range conns {
		clients[i] = inner.Dial(t)
		conns[i] = accept(t, ln)
	}
	if err := Uncertified(conns[0]); err != nil {
		t.Fatalf("the first connection without a certificate: %v", err)
	}
	if err := Uncertified(conns[0]); err != nil {
		t.Errorf("a connection counts twice: %v", err)
	}
	if err := Uncertified(conns[1]); !errors.Is(err, ErrCeiling) {
		t.Errorf("a second connection without a certificate: %v, want ErrCeiling", err)
	}
	refusedAtOnce(t, clients[1])
	if err := Certified(conns[2], "a"); err != nil {
		t.Errorf("a connection with a certificate: %v", err)
	}
	if n, refused := ln.Open(), count.n.Load(); n != 3 || refused != 1 {
		t.Errorf("%d connections are open and %d were refused, want 3 and 1", n, refused)
	}
	_ = conns[0].Close()
	if err := Uncertified(conns[3]); err != nil {
		t.Errorf("a connection without a certificate after the other closed: %v", err)
	}
	plain, other := net.Pipe()
	defer func() { _, _ = plain.Close(), other.Close() }()
	if err := Uncertified(plain); err != nil {
		t.Errorf("a connection of another listener: %v", err)
	}
}

// TestCeilingOfAClient holds the connections of each client with a certificate
// to a ceiling of their own, and leaves those of every other client alone.
func TestCeilingOfAClient(t *testing.T) {
	inner, count, log := portlimittest.NewListener(t), &counter{}, newJournal()
	ln := Listen(inner, Options{Max: 10, MaxUncertified: 1, MaxClient: 2, Clock: clocktest.New(epoch()), Refused: count, Logger: slog.New(log)})
	connect := func() (client, server net.Conn) {
		t.Helper()
		client = inner.Dial(t)
		return client, accept(t, ln)
	}
	certify := func(name string) net.Conn {
		t.Helper()
		_, c := connect()
		for range 2 {
			if err := Certified(c, name); err != nil {
				t.Fatalf("a connection of %s: %v", name, err)
			}
		}
		return c
	}
	first := certify("shop/a")
	certify("shop/a")
	certify("shop/b")
	client, over := connect()
	if err := Certified(over, "shop/a"); !errors.Is(err, ErrCeiling) {
		t.Errorf("a third connection of shop/a: %v, want ErrCeiling", err)
	}
	refusedAtOnce(t, client)
	certify("shop/b")
	if _, c := connect(); Uncertified(c) != nil {
		t.Error("the clients with a certificate use up the room of those without one")
	}
	if n, refused := ln.Open(), count.n.Load(); n != 5 || refused != 1 {
		t.Errorf("%d connections are open and %d were refused, want 5 and 1", n, refused)
	}
	got := log.take()
	if len(got) != 1 || got[0]["client"] != "shop/a" || got[0]["reason"] != reasonClient || got[0]["bound"] != int64(2) || got[0]["count"] != int64(1) {
		t.Errorf("the log says %v, want one record that names shop/a", got)
	}
	_ = first.Close()
	certify("shop/a")
}

// TestRefusalRecords logs the first connection refused at a ceiling at once,
// and then one record a minute at most, with how many there were since the
// last one. Each ceiling has its own.
func TestRefusalRecords(t *testing.T) {
	inner, log, clk := portlimittest.NewListener(t), newJournal(), clocktest.New(epoch())
	ln := Listen(inner, Options{Max: 2, MaxUncertified: 1, Clock: clk, Logger: slog.New(log)})
	inner.Dial(t)
	inner.Dial(t)
	first, second := accept(t, ln), accept(t, ln)
	if err := Uncertified(first); err != nil {
		t.Fatal(err)
	}
	next := make(chan struct{})
	go func() {
		defer close(next)
		_, _ = ln.Accept()
	}()
	refuse := func(connections, left int) {
		t.Helper()
		for range connections {
			refusedAtOnce(t, inner.Dial(t))
		}
		portlimittest.Eventually(t, "the refusals to be counted", func() bool {
			ln.mu.Lock()
			defer ln.mu.Unlock()
			return ln.all.refused == left
		})
	}
	want := func(when string, count int64, reason string, bound int64) {
		t.Helper()
		var got []map[string]any
		portlimittest.Eventually(t, "a record", func() bool {
			got = append(got, log.take()...)
			return len(got) != 0
		})
		if len(got) != 1 || got[0]["listener"] != portlimittest.Addr || got[0]["count"] != count || got[0]["reason"] != reason || got[0]["bound"] != bound || got[0]["client"] != nil {
			t.Errorf("%s: %v, want one record of %d for %q of %d", when, got, count, reason, bound)
		}
	}
	refuse(3, 2)
	want("three connections in a minute", 1, reasonConnections, 2)
	clk.Advance(LogInterval - time.Nanosecond)
	refuse(1, 3)
	if got := log.take(); len(got) != 0 {
		t.Errorf("within the minute: %v, want no record", got)
	}
	if err := Uncertified(second); !errors.Is(err, ErrCeiling) {
		t.Fatal(err)
	}
	want("the first one at the other ceiling", 1, reasonUncertified, 1)
	inner.Dial(t)
	portlimittest.Receive(t, "a connection there is room for", next)
	next = make(chan struct{})
	go func() {
		defer close(next)
		_, _ = ln.Accept()
	}()
	clk.Advance(time.Nanosecond)
	refuse(1, 0)
	want("a minute after the first record", 4, reasonConnections, 2)
	_ = ln.Close()
	portlimittest.Receive(t, "the end of the listener", next)
}

// TestStalledWrite gives every piece of a write its time, however long all of
// it takes, and closes the connection once a piece got none of it.
func TestStalledWrite(t *testing.T) {
	inner, clk := portlimittest.NewListener(t), clocktest.New(epoch())
	ln := Listen(inner, Options{Clock: clk})
	client := inner.Dial(t)
	conn := accept(t, ln)
	type result struct {
		n   int
		err error
	}
	done := make(chan result, 1)
	go func() {
		n, err := conn.Write(make([]byte, 3*pieceBytes+1))
		done <- result{n, err}
	}()
	for range 3 {
		portlimittest.Due(t, clk, clk.Now().Add(StallTime))
		clk.Advance(StallTime - time.Second)
		if _, err := io.ReadFull(client, make([]byte, pieceBytes)); err != nil {
			t.Fatalf("a client that takes a piece in its time: %v", err)
		}
	}
	portlimittest.Due(t, clk, clk.Now().Add(StallTime))
	clk.Advance(StallTime)
	if got := portlimittest.Receive(t, "the write", done); got.n != 3*pieceBytes || got.err == nil {
		t.Errorf("the write ends after %d bytes with %v, want an error after %d", got.n, got.err, 3*pieceBytes)
	}
	if n, pending := ln.Open(), clk.Pending(); n != 0 || pending != 0 {
		t.Errorf("%d connections and %d limits are left", n, pending)
	}
}

// late is a connection on which a write is through only once a test says so,
// whatever deadline it has by then. It notes the deadlines.
type late struct {
	net.Conn
	through   chan struct{}
	deadlines []time.Time
}

func (c *late) Write(p []byte) (int, error) {
	<-c.through
	return len(p), nil
}

func (c *late) SetWriteDeadline(t time.Time) error {
	c.deadlines = append(c.deadlines, t)
	return nil
}

func (c *late) Close() error { return nil }

// always is a listener whose every connection is c.
type always struct {
	net.Listener
	c net.Conn
}

func (l always) Accept() (net.Conn, error) { return l.c, nil }

// TestWriteThatIsThroughAfterAll goes on with a connection whose client took
// a piece just as its time was over, without the deadline that would have
// ended it.
func TestWriteThatIsThroughAfterAll(t *testing.T) {
	clk, c := clocktest.New(epoch()), &late{through: make(chan struct{})}
	ln := Listen(always{c: c}, Options{Clock: clk})
	conn := accept(t, ln)
	done := make(chan error, 1)
	go func() {
		_, err := conn.Write([]byte("x"))
		done <- err
	}()
	portlimittest.Due(t, clk, epoch().Add(StallTime))
	clk.Advance(StallTime)
	close(c.through)
	if err := portlimittest.Receive(t, "the write", done); err != nil || ln.Open() != 1 {
		t.Errorf("the write returns %v and %d connections are open, want one that goes on", err, ln.Open())
	}
	if len(c.deadlines) != 2 || c.deadlines[0].After(epoch()) || !c.deadlines[1].IsZero() {
		t.Errorf("the write deadlines are %v, want one that is over and then none", c.deadlines)
	}
	if _, err := conn.Write([]byte("x")); err != nil || len(c.deadlines) != 2 || clk.Pending() != 0 {
		t.Errorf("the next write returns %v, with the deadlines %v and %d limits left", err, c.deadlines, clk.Pending())
	}
}

// TestWriteWithoutALimit leaves the writes of a port alone whose protocol
// limits them itself.
func TestWriteWithoutALimit(t *testing.T) {
	inner, clk := portlimittest.NewListener(t), clocktest.New(epoch())
	client := inner.Dial(t)
	conn := accept(t, Listen(inner, Options{Clock: clk, NoStall: true}))
	done := make(chan error, 1)
	go func() {
		_, err := conn.Write(make([]byte, 2*pieceBytes))
		done <- err
	}()
	if _, err := client.Read(make([]byte, 1)); err != nil || clk.Pending() != 0 {
		t.Fatalf("the client reads %v while %d limits are armed, want none", err, clk.Pending())
	}
	clk.Advance(time.Hour)
	if _, err := io.ReadFull(client, make([]byte, 2*pieceBytes-1)); err != nil {
		t.Errorf("the rest of the write: %v", err)
	}
	if err := portlimittest.Receive(t, "the write", done); err != nil {
		t.Errorf("the write: %v", err)
	}
}

// TestAnswerNobodyTakesHTTP1 closes an HTTP/1.1 connection whose client takes
// nothing of an answer, also of one that net/http sends only after the
// handler returned.
func TestAnswerNobodyTakesHTTP1(t *testing.T) {
	for name, size := range map[string]int{"a short answer": 1, "a long answer": 1 << 20} {
		t.Run(name, func(t *testing.T) {
			r := serve(t, func(clk *clocktest.Fake) http.Handler {
				return Unread(clk, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write(make([]byte, size)) }))
			})
			c := r.dial(t)
			c.Send("GET / HTTP/1.1\r\nHost: a\r\n\r\n")
			portlimittest.Due(t, r.clk, epoch().Add(StallTime))
			r.clk.Advance(StallTime)
			portlimittest.Eventually(t, "the end of the connection", func() bool { return r.ln.Open() == 0 })
		})
	}
}
