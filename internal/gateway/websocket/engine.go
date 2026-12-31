// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package websocket

import (
	"bufio"
	"io"
	"net/http"
	"runtime"
	"slices"
	"sync"
	"time"

	"github.com/ravindu-rev/ruralz/internal/clock"
	"github.com/ravindu-rev/ruralz/internal/gateway/websocket/handshake"
	"github.com/ravindu-rev/ruralz/pkg/config/v1alpha1"
)

// readBuffer is the size of the buffer that the frames of an Upstream are read
// through, that of net/http for those of a client.
const readBuffer = 4 << 10

// bufferSize is the size of a buffer: the room for a header, a piece of a
// message, and for what compression adds to one that does not get smaller. A
// deflater has as much.
const bufferSize = 40 << 10

// buffer is the memory a piece of a message is framed in.
type buffer struct{ b [bufferSize]byte }

// DefaultWriteTimeout is the writeTimeout of an Upstream that sets none
// (target; docs/architecture/02-configuration-model.md "Upstream").
const DefaultWriteTimeout = 30 * time.Second

// Settings are those a session takes from the websocket object of its
// Upstream (docs/architecture/07-multi-protocol.md "WebSocket").
type Settings struct {
	// WriteTimeout is how long one write to either peer may stay blocked.
	WriteTimeout time.Duration
	// Compression agrees with a client that offers it on permessage-deflate.
	Compression bool
	// Multiplex has the sessions share a connection to each Endpoint. Claims are the
	// claims of a client that the Upstream then learns, and Subprotocols those that
	// the Node then speaks in its place (selected).
	Multiplex            bool
	Claims, Subprotocols []string
}

// SettingsOf returns the settings of an Upstream's websocket object, nil for
// one without it. What the object leaves out takes the schema's default.
func SettingsOf(ws *v1alpha1.UpstreamWebSocket) Settings {
	s := Settings{WriteTimeout: DefaultWriteTimeout}
	if ws == nil {
		return s
	}
	if t := ws.WriteTimeout; t != nil && *t > 0 {
		s.WriteTimeout = time.Duration(*t)
	}
	s.Compression = ws.Compression != nil && *ws.Compression
	if ws.Mode != nil && *ws.Mode == v1alpha1.WebSocketModeMultiplex {
		s.Multiplex, s.Claims, s.Subprotocols = true, ws.Claims, ws.Subprotocols
	}
	return s
}

// selected returns the header section of the Node's own 101 for the handshake r: with
// the first subprotocol the client offers that is among those of the Upstream, byte for
// byte, or empty without one (docs/architecture/07-multi-protocol.md "Shared
// connections").
func (s Settings) selected(r *http.Request) http.Header {
	for p := range handshake.Tokens(r.Header, handshake.FieldProtocol) {
		if slices.Contains(s.Subprotocols, p) {
			return http.Header{handshake.FieldProtocol: {p}}
		}
	}
	return http.Header{}
}

// Engine makes the hops and sessions of a Node, and holds what they share:
// the clock of their bounds, and the memory messages take. An idle session
// has none of the latter: it is taken when a message begins. An Engine is safe
// for concurrent use.
type Engine struct {
	clk clock.Clock
	// entropy is what the ids of multiplexed sessions are made of, nil for that of
	// crypto/rand.
	entropy io.Reader
	// buffers are *buffer, readers *bufio.Reader of readBuffer bytes and
	// inflaters *inflater.
	buffers, readers, inflaters sync.Pool
	// deflaters has an element for each deflater there may be, one for each
	// processor since nobody waits with one in hand, nil until it is needed.
	deflaters chan *deflater
}

// NewEngine returns the Engine of a Node whose sessions are bound on clk.
func NewEngine(clk clock.Clock) *Engine {
	e := &Engine{clk: clk, deflaters: make(chan *deflater, runtime.GOMAXPROCS(0))}
	for range cap(e.deflaters) {
		e.deflaters <- nil
	}
	e.buffers.New = func() any { return new(buffer) }
	e.readers.New = func() any { return bufio.NewReaderSize(nil, readBuffer) }
	e.inflaters.New = func() any { return newInflater() }
	return e
}

// buffer returns a buffer for the pool buffers to take back.
func (e *Engine) buffer() *buffer {
	b, _ := e.buffers.Get().(*buffer)
	return b
}

// reader returns a reader of r for giveBack.
func (e *Engine) reader(r io.Reader) *bufio.Reader {
	b, _ := e.readers.Get().(*bufio.Reader)
	b.Reset(r)
	return b
}

// giveBack takes back what reader returned.
func (e *Engine) giveBack(b *bufio.Reader) {
	b.Reset(nil)
	e.readers.Put(b)
}

// inflater returns an inflater of the compressed message with the payload r,
// for the pool inflaters to take back. Its caller has reserved it (inflating).
func (e *Engine) inflater(r io.Reader) *inflater {
	f, _ := e.inflaters.Get().(*inflater)
	f.reset(r)
	return f
}

// deflate compresses, in a window of 1<<window bytes, the piece of a message, its
// last one or not, that follows the first headerSize bytes of b, a buffer, and
// returns b with what it comes to in its place. So a hop has one buffer for a piece,
// however long its peer takes to read it.
func (e *Engine) deflate(b []byte, window int, last bool) []byte {
	d := <-e.deflaters
	defer func() { e.deflaters <- d }()
	if d == nil {
		d = newDeflater()
	}
	return append(b[:headerSize], d.piece(b[headerSize:], window, last)...)
}
