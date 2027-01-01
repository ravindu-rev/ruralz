// Copyright 2027 Revington
// SPDX-License-Identifier: Apache-2.0

package kafka

import (
	"bytes"
	"crypto/tls"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"maps"
	"net"
	"os"
	"slices"
	"sync"
	"sync/atomic"
	"time"

	"github.com/ravindu-rev/ruralz/internal/clock"
	"github.com/ravindu-rev/ruralz/internal/gateway/messaging"
	"github.com/ravindu-rev/ruralz/internal/goroutine"
)

const (
	// signInTimeout is how long a broker has from the open connection to the end of
	// the sign-in (target).
	signInTimeout = 10 * time.Second
	// aheadBytes is how much the client reads from a connection before the library
	// asks for it.
	aheadBytes = 4 << 10
)

var (
	// errSignInTimeout is the cause of a connection that ran past signInTimeout.
	errSignInTimeout = errors.New("the broker did not finish the sign-in in time")
	// errFrame is the cause of a connection on which something else came than the
	// answer to a fetch.
	errFrame = errors.New("the broker did not send the answer to the fetch")
)

// lines are the open connections, and what else runs for them on goroutines that
// the library does not wait for when it closes, so the client counts it. Its
// methods are safe for concurrent use.
type lines struct {
	// set is that of the client, which is told of a panic.
	set *messaging.Connection
	// watch is told that a connection has ended, and reads the answers to fetches.
	watch watch

	mu     sync.Mutex
	open   map[*line]struct{}
	calls  int
	closed bool
	// cuts counts the connections that each broker has ended.
	cuts map[int32]int
	// none is closed once nothing is left of closed lines.
	none chan struct{}
}

func newLines(set *messaging.Connection, w watch) *lines {
	return &lines{set: set, watch: w, open: map[*line]struct{}{}, cuts: map[int32]int{}, none: make(chan struct{})}
}

// cut says that node has ended a connection.
func (ls *lines) cut(node int32) {
	ls.mu.Lock()
	ls.cuts[node]++
	ls.mu.Unlock()
	ls.watch.lost(node)
}

// cutBy returns how many connections node has ended until now.
func (ls *lines) cutBy(node int32) int {
	ls.mu.Lock()
	defer ls.mu.Unlock()
	return ls.cuts[node]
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
	l.bound = ls.set.Clock.AfterFunc(signInTimeout, func() {
		l.late.Store(true)
		l.shut()
	})
	ls.mu.Lock()
	ls.open[l] = struct{}{}
	closed := ls.closed
	ls.mu.Unlock()
	if closed {
		l.shut()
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
		l.shut()
	}
	<-ls.none
}

// line is one connection of the library. The library reads from it only while it
// waits for an answer. The line itself always does, so that it knows at once when
// the broker has ended it. Then it takes nothing more to send: the system still
// would, and nobody could tell whether the broker got it.
//
// The answer to a fetch never reaches the library, which would make room for all of
// it at once, by the size that the broker tells. The client reads it from the
// connection as far as it has room, and the library gets an answer without content.
//
// The library calls a line on goroutines of its own, and has nobody there who would
// notice a panic. One of the connection ends that connection, as an error does.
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
	// due is the fetch whose answer comes next; nil where another answer does.
	due atomic.Pointer[asked]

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
		l.ls.cut(node)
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
	defer goroutine.Catch(func(f goroutine.Fault) { l.heard(0, l.ls.set.Panicked(f)) })
	l.heard(l.Conn.Read(l.buf[:]))
}

// heard takes the next n bytes, or why nothing more arrives.
func (l *line) heard(n int, err error) {
	l.ahead, l.err = l.buf[:n], err
	l.broke(err)
}

// broke ends l where nothing more arrives because of err.
func (l *line) broke(err error) {
	switch {
	case err == nil:
	case errors.Is(err, os.ErrDeadlineExceeded):
		// It is the library that waits no longer. What goes out at the moment
		// still may, and the next request needs another connection.
		l.over.CompareAndSwap(nil, &err)
	default:
		l.end(err)
	}
}

// shut ends the connection at once, without the last words of TLS.
func (l *line) shut() { _ = l.ls.set.Try(l.under.Close) }

// end ends l, over which nothing can go out any more because of why.
func (l *line) end(why error) {
	l.shut()
	if !l.over.CompareAndSwap(nil, &why) {
		return
	}
	if node := l.node.Load(); node != nil {
		l.ls.cut(*node)
	}
}

// Read implements net.Conn. The library reads on one goroutine at a time.
func (l *line) Read(p []byte) (int, error) {
	<-l.there
	if a := l.due.Load(); a != nil && len(l.ahead) > 0 {
		l.due.Store(nil)
		l.divert(a)
	}
	if len(l.ahead) == 0 && l.err != nil {
		return 0, l.why(l.err)
	}
	n := copy(p, l.ahead)
	if l.ahead = l.ahead[n:]; len(l.ahead) == 0 && l.err == nil {
		l.listen()
	}
	return n, nil
}

// Write implements net.Conn.
func (l *line) Write(p []byte) (n int, err error) {
	if over := l.over.Load(); over != nil {
		return 0, l.why(*over)
	}
	if l.ls.watch.answers != nil && l.node.Load() != nil {
		l.due.Store(fetchIn(p))
	}
	err = l.ls.set.Try(func() (err error) {
		n, err = l.Conn.Write(p)
		return err
	})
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

// Close implements net.Conn.
func (l *line) Close() error {
	l.bound.Stop()
	closed := net.ErrClosed
	l.over.CompareAndSwap(nil, &closed)
	defer l.ls.drop(l)
	return l.ls.set.Try(l.Conn.Close)
}

// asked is a fetch that went out over a line.
type asked struct {
	version int16
	// id is the number that its answer has.
	id uint32
}

// fetchIn returns the fetch request that p is, or nil for anything else. The
// library writes each request in one piece.
func fetchIn(p []byte) *asked {
	const head = 4 + 2 + 2 + 4
	if len(p) < head || uint64(binary.BigEndian.Uint32(p))+4 != uint64(len(p)) || binary.BigEndian.Uint16(p[4:]) != fetchKey {
		return nil
	}
	// The name follows that a request has for the client, and that no part of a
	// sign-in begins with.
	name := append([]byte{0, byte(len(clientID))}, clientID...)
	if !bytes.HasPrefix(p[head:], name) {
		return nil
	}
	return &asked{version: int16(binary.BigEndian.Uint16(p[6:])), id: binary.BigEndian.Uint32(p[8:])} //nolint:gosec // G115: these are the bits of the version.
}

// divert has the client read the answer to a, of which l.ahead is the beginning,
// and leaves one without content for the library.
func (l *line) divert(a *asked) {
	if !l.ls.begin() {
		l.ahead, l.err = nil, net.ErrClosed
		return
	}
	defer l.ls.end()
	if err := l.hand(a); err != nil {
		l.ahead, l.err = nil, err
		l.broke(err)
		return
	}
	b := binary.BigEndian.AppendUint32(l.buf[:0], 4)
	b = binary.BigEndian.AppendUint32(b, a.id)
	if a.version >= flexibleFetch {
		b[3]++
		b = append(b, 0)
	}
	l.ahead = b
}

// hand gives the answer to a to the client.
func (l *line) hand(a *asked) (err error) {
	defer goroutine.Catch(func(f goroutine.Fault) { err = l.ls.set.Panicked(f) })
	from := behind{l}
	var head [8]byte
	if _, err := io.ReadFull(from, head[:]); err != nil {
		return err
	}
	size := int32(binary.BigEndian.Uint32(head[:])) //nolint:gosec // G115: these are the bits of the size.
	if size < 4 || binary.BigEndian.Uint32(head[4:]) != a.id {
		return errFrame
	}
	body := io.LimitedReader{R: from, N: int64(size) - 4}
	if err := l.ls.watch.answers(*l.node.Load(), a.version, &body); err != nil {
		return err
	}
	if n := body.N + int64(len(l.ahead)); n > 0 {
		return fmt.Errorf("%w: %d bytes are left of it", errFrame, n)
	}
	return nil
}

// behind reads what arrives over a line past the library.
type behind struct{ l *line }

func (b behind) Read(p []byte) (int, error) {
	l := b.l
	if len(l.ahead) > 0 {
		n := copy(p, l.ahead)
		l.ahead = l.ahead[n:]
		return n, nil
	}
	if l.err != nil {
		return 0, l.err
	}
	return l.Conn.Read(p)
}
