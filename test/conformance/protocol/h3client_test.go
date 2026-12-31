// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

//go:build integration

package protocol

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"sync"
	"testing"
	"time"

	"github.com/quic-go/quic-go"
	"github.com/quic-go/quic-go/http3"
	"github.com/quic-go/quic-go/qlog"
	"github.com/quic-go/quic-go/qlogwriter"
	"github.com/quic-go/quic-go/quicvarint"
)

// Unidirectional stream and frame types of HTTP/3 (RFC 9114 sections 6.2 and
// 7.2), and the one setting the suite reads (RFC 9114 section 7.2.4.1).
const (
	h3StreamControl = 0x0
	h3StreamEncoder = 0x2
	h3StreamDecoder = 0x3

	h3FrameData     = 0x0
	h3FrameHeaders  = 0x1
	h3FrameSettings = 0x4
	h3FrameGoAway   = 0x7

	h3SettingMaxFieldSectionSize = 0x6
)

const (
	// h3ClientWindow is the receive window of the client, per stream and per
	// connection, so responses never wait for it.
	h3ClientWindow = 1 << 30
	// h3ClientIdle is the idle timeout the client announces, beyond the
	// Node's, so the Node's own decides.
	h3ClientIdle = 10 * time.Minute
	// h3MaxFrame bounds the frames the client reads.
	h3MaxFrame = 1 << 30
)

// h3Options configure an HTTP/3 connection.
type h3Options struct {
	// Addr is the UDP address; default the listener secure's.
	Addr string
	// ServerName is the SNI name; default that of the gateway's client TLS
	// configuration, or the address.
	ServerName string
	// Window replaces h3ClientWindow.
	Window uint64
	// KeepAlive makes the client ping the Node that often, so QUIC's own idle
	// timeout never ends the connection.
	KeepAlive time.Duration
}

// h3Conn is one HTTP/3 client connection on QUIC alone, so a case can send
// frames and field sections no HTTP/3 client would. The client opens its
// control stream with an empty SETTINGS frame; a goroutine per unidirectional
// stream of the Node reads what arrives there.
type h3Conn struct {
	t    testing.TB
	sock net.PacketConn
	tr   *quic.Transport
	qc   *quic.Conn
	log  *quicLog
	once sync.Once
	wg   sync.WaitGroup

	mu      sync.Mutex
	changed chan struct{}
	// settings are the Node's, nil until its SETTINGS frame arrived; goAways
	// are the stream IDs of its GOAWAY frames, and uniStreams the types of the
	// unidirectional streams it opened.
	settings   map[uint64]uint64
	goAways    []uint64
	uniStreams []uint64
}

// dialH3 opens an HTTP/3 connection to the Node and waits for its SETTINGS.
// It skips t when the Node under test serves no HTTP/3.
func (g *gateway) dialH3(t testing.TB, opts ...h3Options) *h3Conn {
	t.Helper()
	h3.need(t)
	ctx, cancel := context.WithTimeout(t.Context(), dialTimeout)
	defer cancel()
	c, err := g.tryH3(ctx, t, opts...)
	if err != nil {
		t.Fatalf("dial h3: %v", err)
	}
	if err := c.wait(ctx, func() bool { return c.settings != nil }); err != nil {
		t.Fatalf("no SETTINGS from the Node: %v", err)
	}
	return c
}

// tryH3 opens an HTTP/3 connection to the Node, or returns why there is
// none. The connection ends with the test at the latest.
func (g *gateway) tryH3(ctx context.Context, t testing.TB, opts ...h3Options) (*h3Conn, error) {
	t.Helper()
	var o h3Options
	if len(opts) > 0 {
		o = opts[0]
	}
	if o.Addr == "" {
		o.Addr = g.addr(h3)
	}
	if o.Window == 0 {
		o.Window = h3ClientWindow
	}
	addr, err := net.ResolveUDPAddr("udp", o.Addr)
	if err != nil {
		t.Fatal(err)
	}
	cfg := g.tls.Clone()
	cfg.NextProtos = []string{http3.NextProtoH3}
	if o.ServerName != "" {
		cfg.ServerName = o.ServerName
	}
	c := &h3Conn{t: t, sock: clientSocket(ctx, t), log: newQUICLog(), changed: make(chan struct{})}
	c.tr = &quic.Transport{Conn: c.sock}
	c.qc, err = c.tr.Dial(ctx, addr, cfg, &quic.Config{
		HandshakeIdleTimeout:           dialTimeout,
		MaxIdleTimeout:                 h3ClientIdle,
		KeepAlivePeriod:                o.KeepAlive,
		InitialStreamReceiveWindow:     o.Window,
		MaxStreamReceiveWindow:         o.Window,
		InitialConnectionReceiveWindow: o.Window,
		MaxConnectionReceiveWindow:     o.Window,
		MaxIncomingStreams:             -1,
		Tracer: func(context.Context, bool, quic.ConnectionID) qlogwriter.Trace {
			return c.log
		},
	})
	if err != nil {
		_ = c.tr.Close()
		_ = c.sock.Close()
		return nil, err
	}
	t.Cleanup(c.close)
	c.wg.Go(c.readUni)
	control, err := c.qc.OpenUniStream()
	if err != nil {
		return nil, fmt.Errorf("open the control stream: %w", err)
	}
	if _, err := control.Write([]byte{h3StreamControl, h3FrameSettings, 0}); err != nil {
		return nil, fmt.Errorf("write SETTINGS: %w", err)
	}
	return c, nil
}

// clientSocket returns a UDP socket on every local address: its port is then
// free on 127.0.0.2 too, where the harness holds the ports of the Nodes'
// listeners.
func clientSocket(ctx context.Context, t testing.TB) net.PacketConn {
	t.Helper()
	sock, err := (&net.ListenConfig{}).ListenPacket(ctx, "udp", ":0")
	if err != nil {
		t.Fatal(err)
	}
	return sock
}

// close ends the connection and waits for its goroutines.
func (c *h3Conn) close() {
	c.once.Do(func() {
		_ = c.qc.CloseWithError(quic.ApplicationErrorCode(http3.ErrCodeNoError), "")
		c.wg.Wait()
		_ = c.tr.Close()
		_ = c.sock.Close()
	})
}

// readUni reads every unidirectional stream the Node opens until the
// connection ends.
func (c *h3Conn) readUni() {
	for {
		str, err := c.qc.AcceptUniStream(context.Background())
		if err != nil {
			return
		}
		c.wg.Go(func() {
			br := bufio.NewReader(str)
			typ, err := quicvarint.Read(br)
			if err != nil {
				return
			}
			c.update(func() { c.uniStreams = append(c.uniStreams, typ) })
			if typ != h3StreamControl {
				_, _ = io.Copy(io.Discard, br)
				return
			}
			for {
				typ, payload, err := readFrame(br)
				if err != nil {
					return
				}
				c.control(typ, payload)
			}
		})
	}
}

// control takes in one frame of the Node's control stream.
func (c *h3Conn) control(typ uint64, payload []byte) {
	switch typ {
	case h3FrameSettings:
		settings := map[uint64]uint64{}
		for len(payload) > 0 {
			id, n, err := quicvarint.Parse(payload)
			if err != nil {
				return
			}
			v, m, err := quicvarint.Parse(payload[n:])
			if err != nil {
				return
			}
			settings[id], payload = v, payload[n+m:]
		}
		c.update(func() { c.settings = settings })
	case h3FrameGoAway:
		if id, _, err := quicvarint.Parse(payload); err == nil {
			c.update(func() { c.goAways = append(c.goAways, id) })
		}
	default:
	}
}

// update changes the state the Node's control stream gives and wakes its
// waiters.
func (c *h3Conn) update(change func()) {
	c.mu.Lock()
	defer c.mu.Unlock()
	change()
	close(c.changed)
	c.changed = make(chan struct{})
}

// wait waits until ok, called with the state locked, holds; the error is the
// connection's or ctx's.
func (c *h3Conn) wait(ctx context.Context, ok func() bool) error {
	for {
		c.mu.Lock()
		done, ch := ok(), c.changed
		c.mu.Unlock()
		if done {
			return nil
		}
		select {
		case <-ch:
		case <-c.qc.Context().Done():
			return context.Cause(c.qc.Context()) //nolint:contextcheck // the connection's own end.
		case <-ctx.Done():
			return ctx.Err()
		}
	}
}

// waitGoAway waits for a GOAWAY frame of the Node and returns the stream IDs
// of every one so far.
func (c *h3Conn) waitGoAway(ctx context.Context) ([]uint64, error) {
	err := c.wait(ctx, func() bool { return len(c.goAways) > 0 })
	c.mu.Lock()
	defer c.mu.Unlock()
	return append([]uint64(nil), c.goAways...), err
}

// waitEnd waits until the Node ends the connection and returns the HTTP/3
// code it gave; the error is what ended the connection when the Node did not
// close it with a code, or ctx's.
func (c *h3Conn) waitEnd(ctx context.Context) (http3.ErrCode, error) {
	select {
	case <-c.qc.Context().Done():
		return endCode(context.Cause(c.qc.Context())) //nolint:contextcheck // the connection's own end.
	case <-ctx.Done():
		return 0, fmt.Errorf("the connection is open: %w", ctx.Err())
	}
}

// endCode returns the HTTP/3 code of err, the end of a connection its peer
// closed.
func endCode(err error) (http3.ErrCode, error) {
	if ae, ok := errors.AsType[*quic.ApplicationError](err); ok && ae.Remote {
		return http3.ErrCode(ae.ErrorCode), nil
	}
	return 0, err
}

// open opens a request stream, waiting for the Node's credit.
func (c *h3Conn) open(ctx context.Context) (*h3Stream, error) {
	str, err := c.qc.OpenStreamSync(ctx)
	if err != nil {
		return nil, err
	}
	return newH3Stream(c, str), nil
}

// mustOpen is open for a stream the case needs.
func (c *h3Conn) mustOpen(ctx context.Context) *h3Stream {
	c.t.Helper()
	s, err := c.open(ctx)
	if err != nil {
		c.t.Fatalf("open a request stream: %v", err)
	}
	return s
}

// roundTrip sends req on a new stream and collects its response.
func (c *h3Conn) roundTrip(ctx context.Context, req request) *response {
	s, err := c.open(ctx)
	if err != nil {
		return &response{Proto: "HTTP/3.0", Broken: err}
	}
	s.send(req)
	return s.collect(ctx)
}

// h3Stream is one request stream.
type h3Stream struct {
	c   *h3Conn
	str *quic.Stream
	br  *bufio.Reader
}

// newH3Stream returns the request stream of c on str.
func newH3Stream(c *h3Conn, str *quic.Stream) *h3Stream {
	return &h3Stream{c: c, str: str, br: bufio.NewReader(str)}
}

// id returns the stream ID.
func (s *h3Stream) id() uint64 { return uint64(s.str.StreamID()) } //nolint:gosec // a QUIC stream ID is never negative

// send writes req on a goroutine: its header section, content, trailer
// section and the end of the stream. A Node that answers or resets early
// ends the write.
func (s *h3Stream) send(req request) {
	s.c.wg.Go(func() {
		if s.writeHead(req) != nil {
			return
		}
		if len(req.Body) > 0 && s.writeFrame(h3FrameData, req.Body) != nil {
			return
		}
		if len(req.Trailer) > 0 && s.writeFrame(h3FrameHeaders, encodeSection(lowerFields(req.Trailer))) != nil {
			return
		}
		_ = s.str.Close()
	})
}

// writeHead writes the header section of req.
func (s *h3Stream) writeHead(req request) error {
	return s.writeFrame(h3FrameHeaders, encodeSection(req.fieldList(h3, s.c.qc.RemoteAddr().String())))
}

// writeFrame writes one frame.
func (s *h3Stream) writeFrame(typ uint64, payload []byte) error {
	b := quicvarint.Append(quicvarint.Append(nil, typ), uint64(len(payload)))
	_, err := s.str.Write(append(b, payload...))
	return err
}

// writeAlone writes one frame and returns once it left, so the next one goes
// out in another packet.
func (s *h3Stream) writeAlone(ctx context.Context, typ uint64, payload []byte) error {
	end := s.c.log.left(s.str.StreamID()) + int64(len(payload))
	if err := s.writeFrame(typ, payload); err != nil {
		return err
	}
	for {
		s.c.log.mu.Lock()
		ch := s.c.log.changed
		s.c.log.mu.Unlock()
		if s.c.log.left(s.str.StreamID()) >= end {
			return nil
		}
		select {
		case <-ch:
		case <-s.c.qc.Context().Done():
			return context.Cause(s.c.qc.Context()) //nolint:contextcheck // the connection's own end.
		case <-ctx.Done():
			return ctx.Err()
		}
	}
}

// must fails the test on a write that failed.
func (s *h3Stream) must(err error) {
	s.c.t.Helper()
	if err != nil {
		s.c.t.Fatalf("write on stream %d: %v", s.id(), err)
	}
}

// cancel gives the request up: it resets the client's half of the stream and asks
// the Node to stop sending on its own.
func (s *h3Stream) cancel() {
	s.str.CancelWrite(quic.StreamErrorCode(http3.ErrCodeRequestCanceled))
	s.str.CancelRead(quic.StreamErrorCode(http3.ErrCodeRequestCanceled))
}

// next reads the next frame until ctx ends. The error is io.EOF at the end of
// the stream; a DATA frame cut short comes with what arrived of it.
func (s *h3Stream) next(ctx context.Context) (uint64, []byte, error) {
	if d, ok := ctx.Deadline(); ok {
		_ = s.str.SetReadDeadline(d)
	}
	return readFrame(s.br)
}

// readFrame reads one frame.
func readFrame(br *bufio.Reader) (uint64, []byte, error) {
	typ, err := quicvarint.Read(br)
	if err != nil {
		return 0, nil, err
	}
	n, err := quicvarint.Read(br)
	switch {
	case errors.Is(err, io.EOF):
		return typ, nil, io.ErrUnexpectedEOF
	case err != nil:
		return typ, nil, err
	case n > h3MaxFrame:
		return typ, nil, fmt.Errorf("a frame of type %#x and %d bytes", typ, n)
	}
	var payload []byte
	for uint64(len(payload)) < n {
		chunk := make([]byte, min(n-uint64(len(payload)), 64<<10))
		k, err := br.Read(chunk)
		payload = append(payload, chunk[:k]...)
		switch {
		case errors.Is(err, io.EOF) && uint64(len(payload)) < n:
			return typ, payload, io.ErrUnexpectedEOF
		case err != nil && !errors.Is(err, io.EOF):
			return typ, payload, err
		}
	}
	return typ, payload, nil
}

// collect reads the stream until its response ends: the interim responses,
// the final response, its content and trailer section, or a reset, or the
// connection's end.
func (s *h3Stream) collect(ctx context.Context) *response {
	out := &response{Proto: "HTTP/3.0"}
	for {
		typ, payload, err := s.next(ctx)
		if typ == h3FrameData {
			out.Body = append(out.Body, payload...)
		}
		if err != nil {
			if errors.Is(err, io.EOF) && out.Status == 0 {
				err = io.ErrUnexpectedEOF
			}
			if !errors.Is(err, io.EOF) {
				out.fail(err)
			}
			return out
		}
		if typ != h3FrameHeaders {
			continue
		}
		fields, err := decodeSection(payload)
		if err != nil {
			out.Broken = err
			return out
		}
		status, header := splitStatus(fields)
		switch {
		case out.Status == 0 && status >= 100 && status < 200:
			out.Interim = append(out.Interim, interim{Status: status, Header: header})
		case out.Status == 0:
			out.Status, out.Header = status, header
		default:
			out.Trailer = header
		}
	}
}

// fail records what ended the exchange before a whole response.
func (r *response) fail(err error) {
	if se, ok := errors.AsType[*quic.StreamError](err); ok && se.Remote {
		r.WasReset, r.H3Reset = true, http3.ErrCode(se.ErrorCode)
		return
	}
	r.Broken = err
}

// quicFrame is one frame of a connection's qlog trace.
type quicFrame struct {
	// Sent marks a frame of the client's own.
	Sent bool
	// Frame is a copy of the frame, of one of the types copyFrame returns.
	Frame any
	At    time.Time
}

// quicLog is the qlog trace of one client connection, in memory: the Node's
// transport parameters, and the frames that show a limit or a reset, so a
// case waits for the frame that proves its rule.
type quicLog struct {
	mu      sync.Mutex
	changed chan struct{}
	params  qlog.ParametersSet
	frames  []quicFrame
	// sent is how much of each stream the client sent.
	sent map[quic.StreamID]int64
}

func newQUICLog() *quicLog {
	return &quicLog{changed: make(chan struct{}), sent: map[quic.StreamID]int64{}}
}

// AddProducer implements qlogwriter.Trace.
func (l *quicLog) AddProducer() qlogwriter.Recorder { return l }

// Close implements qlogwriter.Recorder.
func (l *quicLog) Close() error { return nil }

// RecordEvent implements qlogwriter.Recorder.
func (l *quicLog) RecordEvent(ev qlogwriter.Event) {
	now := time.Now()
	l.mu.Lock()
	defer l.mu.Unlock()
	switch e := ev.(type) {
	case qlog.ParametersSet:
		if e.Initiator == qlog.InitiatorRemote {
			l.params = e
		}
	case qlog.PacketSent:
		l.add(true, e.Frames, now)
	case qlog.PacketReceived:
		l.add(false, e.Frames, now)
	default:
	}
}

// add records the frames of one packet; the caller holds mu.
func (l *quicLog) add(sent bool, frames []qlog.Frame, at time.Time) {
	news := false
	for _, f := range frames {
		if c := copyFrame(f.Frame); c != nil {
			l.frames = append(l.frames, quicFrame{Sent: sent, Frame: c, At: at})
			news = true
		}
		if s, ok := f.Frame.(*qlog.StreamFrame); ok && sent {
			l.sent[s.StreamID] = max(l.sent[s.StreamID], s.Offset+s.Length)
			news = true
		}
	}
	if news {
		close(l.changed)
		l.changed = make(chan struct{})
	}
}

// left returns how much of a stream the client sent.
func (l *quicLog) left(id quic.StreamID) int64 {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.sent[id]
}

// copyFrame returns a copy of a frame the suite looks at, nil for any other.
func copyFrame(f any) any {
	switch f := f.(type) {
	case *qlog.ResetStreamFrame:
		return *f
	case *qlog.StopSendingFrame:
		return *f
	case *qlog.DataBlockedFrame:
		return *f
	case *qlog.StreamDataBlockedFrame:
		return *f
	case *qlog.StreamsBlockedFrame:
		return *f
	default:
		return nil
	}
}

// parameters returns the Node's transport parameters.
func (l *quicLog) parameters() qlog.ParametersSet {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.params
}

// all returns every frame recorded so far that match accepts.
func (l *quicLog) all(match func(quicFrame) bool) []quicFrame {
	l.mu.Lock()
	defer l.mu.Unlock()
	var out []quicFrame
	for _, f := range l.frames {
		if match(f) {
			out = append(out, f)
		}
	}
	return out
}

// waitFrame waits for a frame match accepts and returns the first one.
func (l *quicLog) waitFrame(ctx context.Context, match func(quicFrame) bool) (quicFrame, error) {
	for {
		l.mu.Lock()
		ch := l.changed
		l.mu.Unlock()
		if fs := l.all(match); len(fs) > 0 {
			return fs[0], nil
		}
		select {
		case <-ch:
		case <-ctx.Done():
			return quicFrame{}, ctx.Err()
		}
	}
}

// resetOf matches the Node's RESET_STREAM of stream s.
func resetOf(s *h3Stream) func(quicFrame) bool {
	return func(f quicFrame) bool {
		r, ok := f.Frame.(qlog.ResetStreamFrame)
		return ok && !f.Sent && r.StreamID == s.str.StreamID()
	}
}

// blockedOn matches the frame with which the Node says that the client's
// credit for stream s, or for its connection, is used up.
func blockedOn(s *h3Stream) func(quicFrame) bool {
	return func(f quicFrame) bool {
		switch b := f.Frame.(type) {
		case qlog.StreamDataBlockedFrame:
			return !f.Sent && b.StreamID == s.str.StreamID()
		case qlog.DataBlockedFrame:
			return !f.Sent
		default:
			return false
		}
	}
}
