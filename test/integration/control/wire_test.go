// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

//go:build integration && linux

package control_test

import (
	"bytes"
	"compress/gzip"
	"encoding/binary"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"google.golang.org/protobuf/proto"

	"github.com/ravindu-rev/ruralz/internal/controlstream"
	controlv1 "github.com/ravindu-rev/ruralz/internal/gen/proto/ruralz/control/v1"
)

// message is one message of a Control Stream, as its sender sent it.
type message struct {
	// at is the clock's time, and stream the number of the stream among
	// those of the deployment.
	at     time.Time
	stream int
	// replica is the replica's name and node the node.id of the Node's
	// certificate.
	replica, node string
	// up is a message of the Node, down one of the replica; the other is
	// nil.
	up   *controlv1.StreamRequest
	down *controlv1.StreamResponse
}

// String says what the message is, for the text of a failure.
func (m message) String() string {
	what := ""
	switch {
	case isHello(m):
		h := m.up.GetHello()
		what = fmt.Sprintf("Hello(active %.14s, sequence %d)", h.GetActiveDigest(), h.GetAssignmentSeq())
	case isAck(m):
		a := m.up.GetAck()
		what = fmt.Sprintf("Ack(%.14s, sequence %d)", a.GetDigest(), a.GetAssignmentSeq())
	case isNack(m):
		n := m.up.GetNack()
		what = fmt.Sprintf("Nack(%.14s, %s, %s: %s)", n.GetDigest(), n.GetCode(), n.GetClass(), n.GetDetail())
	case isHeartbeat(m):
		h := m.up.GetHeartbeat()
		what = fmt.Sprintf("Heartbeat(active %.14s, ready %t, draining %t)", h.GetActiveDigest(), h.GetReady(), h.GetDraining())
	case m.up != nil:
		what = fmt.Sprintf("%T", m.up.GetMessage())
	case isSnapshot(m):
		what = fmt.Sprintf("Snapshot(%d of %d bytes)", len(m.down.GetSnapshot().GetChunk()), m.down.GetSnapshot().GetTotalBytes())
	case isDelta(m):
		what = fmt.Sprintf("Delta(from %.14s, %d ops)", m.down.GetDelta().GetBaseDigest(), len(m.down.GetDelta().GetOps()))
	default:
		what = fmt.Sprintf("%T", m.down.GetMessage())
	}
	return fmt.Sprintf("%s %s on stream %d of %s", m.at.Format("15:04:05.000"), what, m.stream, m.replica)
}

// stream is one Stream call the tap saw.
type stream struct {
	number        int
	replica, node string
	// serial is the serial number of the Node's certificate.
	serial string
	began  time.Time
	// ended is when the replica ended it, zero before, and status what it
	// answered the Node: the gRPC status, a space and the message, whose
	// first word is the RZ code of a refusal.
	ended  time.Time
	status string
}

// fault decides what goes on in the place of a message: the messages it
// returns, or the message as it is when changed is false.
type fault func(m message) (instead []proto.Message, changed bool)

// tap watches the Control Streams of a deployment's replicas below their
// TLS. Every byte goes on as it came unless a fault of the case changes a
// message, so both products talk to each other. What a replica says once it
// is cut off reaches nobody, and is not noted.
type tap struct {
	clk *driver

	mu      sync.Mutex
	streams []*stream
	seen    []message
	fault   fault
}

// wrap returns what Options.Stream of a replica is.
func (x *tap) wrap(replica *replica) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path != "/"+controlstream.MethodStream {
				next.ServeHTTP(w, r)
				return
			}
			s := x.open(replica.name, r)
			take := func(frame []byte, decode func([]byte) (message, bool)) []byte {
				if replica.link.severed() {
					return frame
				}
				return x.take(s, frame, decode)
			}
			up := func(b []byte) (message, bool) {
				m := message{up: new(controlv1.StreamRequest)}
				return m, proto.Unmarshal(b, m.up) == nil
			}
			down := func(b []byte) (message, bool) {
				m := message{down: new(controlv1.StreamResponse)}
				return m, proto.Unmarshal(b, m.down) == nil
			}
			r.Body = &tappedBody{ReadCloser: r.Body, take: func(frame []byte) []byte { return take(frame, up) }}
			tw := &tappedWriter{ResponseWriter: w, take: func(frame []byte) []byte { return take(frame, down) }}
			next.ServeHTTP(tw, r)
			x.end(s, w.Header())
		})
	}
}

// open records a stream that begins.
func (x *tap) open(replica string, r *http.Request) *stream {
	s := &stream{replica: replica, began: x.clk.Now()}
	if p, err := controlstream.PeerOf(r); err == nil {
		s.node, s.serial = p.NodeID, p.Certificate.SerialNumber.Text(16)
	}
	x.mu.Lock()
	defer x.mu.Unlock()
	s.number = len(x.streams)
	x.streams = append(x.streams, s)
	return s
}

// end records how a stream ended.
func (x *tap) end(s *stream, h http.Header) {
	x.mu.Lock()
	defer x.mu.Unlock()
	s.ended = x.clk.Now()
	for _, prefix := range []string{http.TrailerPrefix, ""} {
		if code := h.Get(prefix + "Grpc-Status"); code != "" {
			text, _ := url.PathUnescape(h.Get(prefix + "Grpc-Message"))
			s.status = strings.TrimSpace(code + " " + text)
			return
		}
	}
}

// take records the message of a frame and returns what goes on in its
// place.
func (x *tap) take(s *stream, frame []byte, decode func([]byte) (message, bool)) []byte {
	payload := frame[frameHeader:]
	if frame[0] == 1 {
		zr, err := gzip.NewReader(bytes.NewReader(payload))
		if err != nil {
			return frame
		}
		if payload, err = io.ReadAll(zr); err != nil {
			return frame
		}
	}
	m, ok := decode(payload)
	if !ok {
		return frame
	}
	x.mu.Lock()
	m.at, m.stream, m.replica, m.node = x.clk.Now(), s.number, s.replica, s.node
	x.seen = append(x.seen, m)
	f := x.fault
	x.mu.Unlock()
	if f == nil {
		return frame
	}
	instead, changed := f(m)
	if !changed {
		return frame
	}
	var out []byte
	for _, p := range instead {
		b, err := proto.Marshal(p)
		if err != nil {
			continue
		}
		out = append(out, 0)
		out = binary.BigEndian.AppendUint32(out, uint32(len(b))) //nolint:gosec // G115: a message is at most 2 MiB.
		out = append(out, b...)
	}
	return out
}

// inject has f see every message from now on; nil ends the fault before.
func (x *tap) inject(f fault) {
	x.mu.Lock()
	defer x.mu.Unlock()
	x.fault = f
}

// mark returns how many messages were seen: the start of what follows.
func (x *tap) mark() int {
	x.mu.Lock()
	defer x.mu.Unlock()
	return len(x.seen)
}

// since returns the messages from a mark on that match.
func (x *tap) since(mark int, match func(message) bool) []message {
	x.mu.Lock()
	defer x.mu.Unlock()
	var out []message
	for _, m := range x.seen[mark:] {
		if match(m) {
			out = append(out, m)
		}
	}
	return out
}

// streamsOf returns the streams of a node.id, oldest first.
func (x *tap) streamsOf(node string) []stream {
	x.mu.Lock()
	defer x.mu.Unlock()
	var out []stream
	for _, s := range x.streams {
		if s.node == node {
			out = append(out, *s)
		}
	}
	return out
}

// streamNo returns a stream by its number, however many the Node opened
// since.
func (x *tap) streamNo(number int) stream {
	x.mu.Lock()
	defer x.mu.Unlock()
	return *x.streams[slices.IndexFunc(x.streams, func(s *stream) bool { return s.number == number })]
}

// of matches the messages of a Node that pick picks.
func of(node string, pick func(message) bool) func(message) bool {
	return func(m message) bool { return m.node == node && pick(m) }
}

// The messages cases look for.
func isAck(m message) bool        { return m.up.GetAck() != nil }
func isNack(m message) bool       { return m.up.GetNack() != nil }
func isHello(m message) bool      { return m.up.GetHello() != nil }
func isHeartbeat(m message) bool  { return m.up.GetHeartbeat() != nil }
func isReply(m message) bool      { return m.down.GetHeartbeatReply() != nil }
func isSnapshot(m message) bool   { return m.down.GetSnapshot() != nil }
func isDelta(m message) bool      { return m.down.GetDelta() != nil }
func isTrust(m message) bool      { return m.down.GetTrustUpdate() != nil }
func isRevocation(m message) bool { return m.down.GetRevocationUpdate() != nil }
func isReconnect(m message) bool  { return m.down.GetReconnect() != nil }
func isRenewal(m message) bool    { return m.down.GetRenewResponse() != nil }

// isRevision picks the messages that carry an assignment of a Revision.
func isRevision(m message) bool { return isSnapshot(m) || isDelta(m) }

// isAnswer picks the answers of a Node to an assignment: an Ack of anything
// else names no digest.
func isAnswer(m message) bool { return isNack(m) || m.up.GetAck().GetDigest() != "" }

// answerTimeout is how long a replica waits for the answer to a message
// before it sends what the Node is owed again.
const answerTimeout = 60 * time.Second

// checkAnswers checks that no replica let a Node owe more answers than the
// protocol allows: one of a configuration message, whose Snapshot goes out
// in chunks of one nonce, and one of a RevocationUpdate, each until its
// answer is overdue.
func (x *tap) checkAnswers(t *testing.T) {
	t.Helper()
	x.mu.Lock()
	defer x.mu.Unlock()
	type window struct {
		nonce string
		since time.Time
	}
	type owed struct{ configuration, revocations window }
	full := func(w window, m message) bool { return w.nonce != "" && m.at.Sub(w.since) < answerTimeout }
	of := map[int]*owed{}
	for _, m := range x.seen {
		o := of[m.stream]
		if o == nil {
			o = &owed{}
			of[m.stream] = o
		}
		configuration := string(m.down.GetSnapshot().GetNonce()) + string(m.down.GetDelta().GetNonce()) + string(m.down.GetTrustUpdate().GetNonce())
		revocations := string(m.down.GetRevocationUpdate().GetNonce())
		answered := string(m.up.GetAck().GetNonce()) + string(m.up.GetNack().GetNonce())
		switch {
		case configuration != "" && configuration == o.configuration.nonce:
			o.configuration.since = m.at
		case configuration != "":
			if full(o.configuration, m) {
				t.Errorf("replica %s sent Node %s a second configuration message at %s before the answer to the first", m.replica, m.node, m.at)
			}
			o.configuration = window{configuration, m.at}
		case revocations != "":
			if full(o.revocations, m) {
				t.Errorf("replica %s sent Node %s a second RevocationUpdate at %s before the answer to the first", m.replica, m.node, m.at)
			}
			o.revocations = window{revocations, m.at}
		case answered != "" && answered == o.configuration.nonce:
			o.configuration = window{}
		case answered != "" && answered == o.revocations.nonce:
			o.revocations = window{}
		}
	}
}

// frameHeader is the length of what precedes a gRPC message: the flag that
// says whether it is compressed, and its length.
const frameHeader = 5

// tappedBody is a request body whose frames take sees.
type tappedBody struct {
	io.ReadCloser
	take func([]byte) []byte
	buf  []byte
	err  error
}

// Read returns the bytes of the frames that go on.
func (b *tappedBody) Read(p []byte) (int, error) {
	for len(b.buf) == 0 {
		if b.err != nil {
			return 0, b.err
		}
		frame := make([]byte, frameHeader)
		n, err := io.ReadFull(b.ReadCloser, frame)
		if err == nil {
			frame = append(frame, make([]byte, min(binary.BigEndian.Uint32(frame[1:]), controlstream.MaxMessageBytes))...)
			var body int
			body, err = io.ReadFull(b.ReadCloser, frame[frameHeader:])
			n += body
		}
		if err != nil {
			b.buf, b.err = frame[:n], err
			continue
		}
		b.buf = b.take(frame)
	}
	n := copy(p, b.buf)
	b.buf = b.buf[n:]
	return n, nil
}

// tappedWriter is a response whose frames take sees.
type tappedWriter struct {
	http.ResponseWriter
	take func([]byte) []byte
	buf  []byte
}

// Write passes on every whole frame it has.
func (w *tappedWriter) Write(p []byte) (int, error) {
	w.buf = append(w.buf, p...)
	for len(w.buf) >= frameHeader {
		size := frameHeader + int(binary.BigEndian.Uint32(w.buf[1:]))
		if len(w.buf) < size {
			break
		}
		frame := bytes.Clone(w.buf[:size])
		w.buf = w.buf[size:]
		if _, err := w.ResponseWriter.Write(w.take(frame)); err != nil {
			return 0, err
		}
	}
	return len(p), nil
}

// Flush sends what was written.
func (w *tappedWriter) Flush() { _ = w.FlushError() }

// FlushError sends what was written.
func (w *tappedWriter) FlushError() error {
	return http.NewResponseController(w.ResponseWriter).Flush()
}

// Unwrap returns the server's own writer, whose deadline ends a stream.
func (w *tappedWriter) Unwrap() http.ResponseWriter { return w.ResponseWriter }
