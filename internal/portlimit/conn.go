// Copyright 2027 Revington
// SPDX-License-Identifier: Apache-2.0

package portlimit

import (
	"context"
	"errors"
	"log/slog"
	"net"
	"sync"
	"time"

	"github.com/ravindu-rev/ruralz/internal/clock"
	"github.com/ravindu-rev/ruralz/internal/telemetry/catalog"
	"github.com/ravindu-rev/ruralz/internal/telemetry/emit"
)

// ErrCeiling is a connection without a certificate that was closed because
// the port has as many of them as it takes.
var ErrCeiling = errors.New("portlimit: the port has as many connections without a certificate as it takes")

// Reasons that a record of refused connections gives.
const (
	reasonConnections = "the port has as many connections as it takes"
	reasonUncertified = "the port has as many connections without a certificate as it takes"
)

// Options configure a Listener.
type Options struct {
	// Max is the most connections at a time; zero sets no ceiling.
	Max int
	// MaxUncertified is how many of them may be without a certificate that
	// the port trusts, which Certified tells; zero sets no ceiling of theirs.
	MaxUncertified int
	// NoStall leaves out the limit on a write, for a port whose protocol has
	// one of its own.
	NoStall bool
	// Clock times the writes and the records; nil selects clock.Real().
	Clock clock.Clock
	// Refused counts the connections closed at a ceiling; nil counts none.
	Refused emit.Counter
	// Logger receives a record of the connections refused at a ceiling, one
	// in LogInterval at most; nil discards it.
	Logger *slog.Logger
}

// Listener hands out the connections of a port, at most Max at a time: one
// that comes to a full port closes at once, before a byte is read from it. A
// connection counts until it is closed, whoever closes it, and closes once a
// piece of a write waited StallTime for a client that takes none of it.
type Listener struct {
	net.Listener
	o Options

	mu sync.Mutex
	// all counts every connection, uncertified those without a certificate.
	all, uncertified ceiling
}

// ceiling bounds connections, guarded by the mu of its Listener.
type ceiling struct {
	// limit is the most of them at a time, zero for any number.
	limit int
	// reason says in a record why a connection was refused.
	reason string
	open   int
	// refused is how many were refused since the last record, and next when
	// there may be another.
	refused int
	next    time.Time
}

// take counts one more connection, unless there are as many as there may be.
func (c *ceiling) take() bool {
	if c.limit > 0 && c.open >= c.limit {
		return false
	}
	c.open++
	return true
}

// Listen returns ln with the limits of o. TLS goes over the Listener, never
// below it: a handshake counts, and net/http has to find the *tls.Conn.
func Listen(ln net.Listener, o Options) *Listener {
	if o.Clock == nil {
		o.Clock = clock.Real()
	}
	if o.Logger == nil {
		o.Logger = slog.New(slog.DiscardHandler)
	}
	return &Listener{
		Listener: ln, o: o,
		all:         ceiling{limit: o.Max, reason: reasonConnections},
		uncertified: ceiling{limit: o.MaxUncertified, reason: reasonUncertified},
	}
}

// Accept returns the next connection that the port has room for.
func (l *Listener) Accept() (net.Conn, error) {
	for {
		conn, err := l.Listener.Accept()
		if err != nil {
			return nil, err
		}
		l.mu.Lock()
		room := l.all.take()
		l.mu.Unlock()
		if room {
			c := &Conn{Conn: conn, ln: l}
			c.write = watch{clk: l.o.Clock, limit: StallTime, late: func() { _ = conn.SetWriteDeadline(past()) }}
			return c, nil
		}
		_ = conn.Close()
		l.refuse(&l.all)
	}
}

// Open returns the connections that are open now.
func (l *Listener) Open() int64 {
	l.mu.Lock()
	defer l.mu.Unlock()
	return int64(l.all.open)
}

// refuse counts a connection that was closed at the ceiling c, and logs the
// first one at once and then, once in LogInterval at most, how many there were
// since the last record.
func (l *Listener) refuse(c *ceiling) {
	if l.o.Refused != nil {
		l.o.Refused.Add(0, 1)
	}
	now := l.o.Clock.Now()
	l.mu.Lock()
	c.refused++
	if now.Before(c.next) {
		l.mu.Unlock()
		return
	}
	count := c.refused
	c.refused, c.next = 0, now.Add(LogInterval)
	l.mu.Unlock()
	l.o.Logger.LogAttrs(context.Background(), slog.LevelWarn, "connections were refused",
		slog.String(catalog.KeyListener, l.Addr().String()), slog.Int(catalog.KeyCount, count),
		slog.String(catalog.KeyReason, c.reason), slog.Int(catalog.KeyBound, c.limit))
}

// Conn is a connection of a Listener.
type Conn struct {
	net.Conn
	ln *Listener
	// closed and uncertified are what the connection counts as, guarded by
	// ln.mu.
	closed, uncertified bool

	// writing keeps the writes apart, whose pieces write times.
	writing sync.Mutex
	write   watch
}

// Certified tells the Listener that accepted c, or the connection below a c
// that is one of TLS, whether the client showed a certificate that the port
// trusts, once the handshake knows. Until then a connection counts against
// the ceiling of all alone, so that clients who show none cannot use up the
// room of those who will. When the port has as many connections without a
// certificate as it takes, Certified closes the connection and returns
// ErrCeiling. It accepts every connection of another listener.
func Certified(c net.Conn, certified bool) error {
	if tc, ok := c.(interface{ NetConn() net.Conn }); ok {
		c = tc.NetConn()
	}
	pc, ok := c.(*Conn)
	if !ok || certified {
		return nil
	}
	l := pc.ln
	l.mu.Lock()
	room := pc.closed || pc.uncertified
	if !room {
		room = l.uncertified.take()
		pc.uncertified = room
	}
	l.mu.Unlock()
	if room {
		return nil
	}
	_ = pc.Close()
	l.refuse(&l.uncertified)
	return ErrCeiling
}

// Close closes the connection, which counts no longer.
func (c *Conn) Close() error {
	err := c.Conn.Close()
	l := c.ln
	l.mu.Lock()
	defer l.mu.Unlock()
	if !c.closed {
		c.closed = true
		l.all.open--
		if c.uncertified {
			l.uncertified.open--
		}
	}
	return err
}

// Write writes p in pieces, each of which has StallTime, and closes the
// connection with one that is not through by then.
func (c *Conn) Write(p []byte) (int, error) {
	if c.ln.o.NoStall {
		return c.Conn.Write(p)
	}
	c.writing.Lock()
	defer c.writing.Unlock()
	written := 0
	for {
		c.write.begin()
		n, err := c.Conn.Write(p[written:min(written+pieceBytes, len(p))])
		if late := c.write.done(); late && err != nil {
			_ = c.Close()
		} else if late {
			// The client took the piece just as its time was over, so the
			// connection goes on. Nothing else sets a write deadline here once
			// the handshake is over.
			_ = c.Conn.SetWriteDeadline(time.Time{})
		}
		written += n
		if err != nil || written == len(p) {
			return written, err
		}
	}
}

// CloseWrite closes the sending half where the connection can: net/http does
// so after an answer whose request it did not read to the end.
func (c *Conn) CloseWrite() error {
	if cw, ok := c.Conn.(interface{ CloseWrite() error }); ok {
		return cw.CloseWrite()
	}
	return nil
}
