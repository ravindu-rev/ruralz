// Copyright 2027 Revington
// SPDX-License-Identifier: Apache-2.0

package portlimit

import (
	"errors"
	"log/slog"
	"net"
	"sync"
	"time"

	"github.com/ravindu-rev/ruralz/internal/clock"
	"github.com/ravindu-rev/ruralz/internal/telemetry/catalog"
	"github.com/ravindu-rev/ruralz/internal/telemetry/emit"
)

// ErrCeiling is a connection that was closed once its handshake told who its
// client is, because the port has as many as it takes of such clients.
var ErrCeiling = errors.New("portlimit: the port has as many connections as it takes of this client")

// Reasons that a record of refused connections gives.
const (
	reasonConnections = "the port has as many connections as it takes"
	reasonUncertified = "the port has as many connections without a certificate as it takes"
	reasonClient      = "the port has as many connections of one client as it takes"
)

// Options configure a Listener.
type Options struct {
	// Max is the most connections at a time; zero sets no ceiling.
	Max int
	// MaxUncertified is how many of them may be without a certificate that
	// the port trusts, which Uncertified tells; zero sets no ceiling of theirs.
	MaxUncertified int
	// MaxClient is how many of them may be of one client with a certificate,
	// whom Certified names; zero sets no ceiling of theirs.
	MaxClient int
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
	// all counts every connection, uncertified those without a certificate,
	// and client those of each client with one.
	all, uncertified, client ceiling
}

// ceiling bounds connections, guarded by the mu of its Listener.
type ceiling struct {
	// limit is the most of them at a time, zero for any number.
	limit int
	// reason says in a record why a connection was refused.
	reason string
	// open counts them by client, and by "" where clients are not told apart.
	open map[string]int
	// refused is how many were refused since the last record, and next when
	// there may be another.
	refused int
	next    time.Time
}

// take counts one more connection of client, unless there are as many as
// there may be.
func (c *ceiling) take(client string) bool {
	if c.limit > 0 && c.open[client] >= c.limit {
		return false
	}
	c.open[client]++
	return true
}

// give counts one connection of client less.
func (c *ceiling) give(client string) {
	if c.open[client]--; c.open[client] == 0 {
		delete(c.open, client)
	}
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
		all:         ceiling{limit: o.Max, reason: reasonConnections, open: map[string]int{}},
		uncertified: ceiling{limit: o.MaxUncertified, reason: reasonUncertified, open: map[string]int{}},
		client:      ceiling{limit: o.MaxClient, reason: reasonClient, open: map[string]int{}},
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
		room := l.all.take("")
		l.mu.Unlock()
		if room {
			c := &Conn{Conn: conn, ln: l}
			c.write = watch{clk: l.o.Clock, limit: StallTime, late: func() { _ = conn.SetWriteDeadline(past()) }}
			return c, nil
		}
		_ = conn.Close()
		l.refuse(&l.all, "")
	}
}

// Open returns the connections that are open now.
func (l *Listener) Open() int64 {
	l.mu.Lock()
	defer l.mu.Unlock()
	return int64(l.all.open[""])
}

// refuse counts a connection that was closed at the ceiling c, and logs the
// first one at once and then, once in LogInterval at most, how many there were
// since the last record, and the client of the newest where it has a name.
func (l *Listener) refuse(c *ceiling, client string) {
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
	attrs := []any{
		slog.String(catalog.KeyListener, l.Addr().String()), slog.Int(catalog.KeyCount, count),
		slog.String(catalog.KeyReason, c.reason), slog.Int(catalog.KeyBound, c.limit),
	}
	if client != "" {
		attrs = append(attrs, slog.String("client", client))
	}
	l.o.Logger.Warn("connections were refused", attrs...)
}

// Conn is a connection of a Listener.
type Conn struct {
	net.Conn
	ln *Listener
	// closed says that the connection counts no longer. as is the ceiling
	// that it counts against beside that of all, nil until its handshake
	// tells, and client whose connection it counts as there. ln.mu guards
	// them.
	closed bool
	as     *ceiling
	client string

	// writing keeps the writes apart, whose pieces write times.
	writing sync.Mutex
	write   watch
}

// Certified tells the Listener that accepted c, or the connection below a c
// that is one of TLS, that the client showed a certificate that the port
// trusts, which names it client. Until the handshake knows, a connection
// counts against the ceiling of all alone, so that nobody uses up the room of
// another client. When the port has as many connections of client as it takes,
// Certified closes this one and returns ErrCeiling. It accepts every
// connection of another listener.
func Certified(c net.Conn, client string) error {
	return count(c, client, func(l *Listener) *ceiling { return &l.client })
}

// Uncertified is Certified for a client without a certificate that the port
// trusts, all of whom share one ceiling.
func Uncertified(c net.Conn) error {
	return count(c, "", func(l *Listener) *ceiling { return &l.uncertified })
}

// count counts c as a connection of client against the ceiling that of
// returns, or closes it there.
func count(c net.Conn, client string, of func(*Listener) *ceiling) error {
	if tc, ok := c.(interface{ NetConn() net.Conn }); ok {
		c = tc.NetConn()
	}
	pc, ok := c.(*Conn)
	if !ok {
		return nil
	}
	l := pc.ln
	as, room := of(l), true
	l.mu.Lock()
	if !pc.closed && pc.as == nil {
		if room = as.take(client); room {
			pc.as, pc.client = as, client
		}
	}
	l.mu.Unlock()
	if room {
		return nil
	}
	_ = pc.Close()
	l.refuse(as, client)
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
		l.all.give("")
		if c.as != nil {
			c.as.give(c.client)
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
			_ = c.SetWriteDeadline(time.Time{})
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
