// Copyright 2027 Revington
// SPDX-License-Identifier: Apache-2.0

package kafka

import (
	"crypto/tls"
	"errors"
	"maps"
	"net"
	"os"
	"slices"
	"sync"
	"sync/atomic"
	"time"

	"github.com/ravindu-rev/ruralz/internal/clock"
)

const (
	// signInTimeout is how long a broker has from the open connection to the end of
	// the sign-in (target).
	signInTimeout = 10 * time.Second
	// aheadBytes is how much the client reads from a connection before the library
	// asks for it.
	aheadBytes = 4 << 10
)

// errSignInTimeout is the cause of a connection that ran past signInTimeout.
var errSignInTimeout = errors.New("the broker did not finish the sign-in in time")

// lines are the open connections, and what else runs for them on goroutines that
// the library does not wait for when it closes, so the client counts it. Its
// methods are safe for concurrent use.
type lines struct {
	clk clock.Clock
	// lost is told that a connection to node has ended, other than by the client.
	lost func(node int32)

	mu     sync.Mutex
	open   map[*line]struct{}
	calls  int
	closed bool
	// none is closed once nothing is left of closed lines.
	none chan struct{}
}

func newLines(clk clock.Clock, lost func(node int32)) *lines {
	return &lines{clk: clk, lost: lost, open: map[*line]struct{}{}, none: make(chan struct{})}
}

// begin counts a dial, a sign-in or a read that lasts until end. It returns false
// when the lines are closed.
func (ls *lines) begin() bool {
	ls.mu.Lock()
	defer ls.mu.Unlock()
	if ls.closed {
		return false
	}
	ls.calls++
	return true
}

func (ls *lines) end() {
	ls.mu.Lock()
	defer ls.mu.Unlock()
	ls.calls--
	ls.settle()
}

// settle says that nothing is left, when that is so. The caller holds ls.mu.
func (ls *lines) settle() {
	if ls.closed && ls.calls == 0 && len(ls.open) == 0 {
		select {
		case <-ls.none:
		default:
			close(ls.none)
		}
	}
}

// add returns conn as one of the lines. The broker has signInTimeout from now
// until ready.
func (ls *lines) add(conn net.Conn) *line {
	l := &line{Conn: conn, ls: ls, under: conn}
	if t, ok := conn.(*tls.Conn); ok {
		l.under = t.NetConn()
	}
	l.bound = ls.clk.AfterFunc(signInTimeout, func() {
		l.late.Store(true)
		_ = l.under.Close()
	})
	ls.mu.Lock()
	ls.open[l] = struct{}{}
	closed := ls.closed
	ls.mu.Unlock()
	if closed {
		_ = l.under.Close()
	}
	l.listen()
	return l
}

func (ls *lines) drop(l *line) {
	ls.mu.Lock()
	defer ls.mu.Unlock()
	delete(ls.open, l)
	ls.settle()
}

// close ends every connection and returns once the library holds none any more
// and no dial, no sign-in and no read is under way.
func (ls *lines) close() {
	ls.mu.Lock()
	ls.closed = true
	open := slices.Collect(maps.Keys(ls.open))
	ls.settle()
	ls.mu.Unlock()
	for _, l := range open {
		_ = l.under.Close()
	}
	<-ls.none
}

// line is one connection of the library. The library reads from it only while it
// waits for an answer. The line itself always does, so that it knows at once when
// the broker has ended it. Then it takes nothing more to send: the system still
// would, and nobody could tell whether the broker got it.
type line struct {
	net.Conn
	ls *lines
	// under is the connection that carries TLS, or Conn itself. Where nothing
	// goes out any more, the end of TLS would wait for its last words.
	under net.Conn
	bound clock.Timer
	late  atomic.Bool
	// node is the broker, once the client has signed in to it, and over why
	// nothing more goes out.
	node atomic.Pointer[int32]
	over atomic.Pointer[error]

	// there is closed once ahead has what arrived last, as far as the library has
	// not read it yet, and err why nothing follows.
	there chan struct{}
	ahead []byte
	err   error
	buf   [aheadBytes]byte
}

// ready says that the client has signed in to node over l.
func (l *line) ready(node int32) {
	l.bound.Stop()
	l.node.Store(&node)
	if l.over.Load() != nil {
		l.ls.lost(node)
	}
}

// listen waits for what arrives next, on a goroutine of its own.
func (l *line) listen() {
	l.there = make(chan struct{})
	if !l.ls.begin() {
		l.err = net.ErrClosed
		close(l.there)
		return
	}
	go l.hear(l.there)
}

func (l *line) hear(there chan struct{}) {
	defer l.ls.end()
	defer close(there)
	var (
		n   int
		err error
	)
	defer func() {
		if v := recover(); v != nil {
			n, err = 0, fault(v)
		}
		l.ahead, l.err = l.buf[:n], err
		switch {
		case err == nil:
		case errors.Is(err, os.ErrDeadlineExceeded):
			// It is the library that waits no longer. What goes out at the moment
			// still may, and the next request needs another connection.
			l.over.CompareAndSwap(nil, &err)
		default:
			l.end(err)
		}
	}()
	n, err = l.Conn.Read(l.buf[:])
}

// end ends l, over which nothing can go out any more because of why.
func (l *line) end(why error) {
	_ = l.under.Close()
	if !l.over.CompareAndSwap(nil, &why) {
		return
	}
	if node := l.node.Load(); node != nil {
		l.ls.lost(*node)
	}
}

// Read implements net.Conn. The library reads on one goroutine at a time.
func (l *line) Read(p []byte) (int, error) {
	<-l.there
	if len(l.ahead) == 0 && l.err != nil {
		return 0, l.why(l.err)
	}
	n := copy(p, l.ahead)
	if l.ahead = l.ahead[n:]; len(l.ahead) == 0 && l.err == nil {
		l.listen()
	}
	return n, nil
}

func (l *line) Write(p []byte) (int, error) {
	if over := l.over.Load(); over != nil {
		return 0, l.why(*over)
	}
	n, err := l.Conn.Write(p)
	if err != nil {
		l.end(err)
	}
	return n, l.why(err)
}

// why returns what made Read or Write fail with err.
func (l *line) why(err error) error {
	if err != nil && l.late.Load() {
		return errSignInTimeout
	}
	return err
}

func (l *line) Close() error {
	l.bound.Stop()
	closed := net.ErrClosed
	l.over.CompareAndSwap(nil, &closed)
	defer l.ls.drop(l)
	return l.Conn.Close()
}
