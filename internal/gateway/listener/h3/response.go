// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package h3

import (
	"errors"
	"fmt"
	"maps"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/quic-go/quic-go"
)

// errOver answers a use of the ResponseWriter after the handler returned.
var errOver = errors.New("h3: the request is over")

// reservedFrame is an empty frame of a reserved type, which means nothing
// anywhere on a request stream (RFC 9114 sections 4.1 and 7.2.8).
const reservedFrame = "\x21\x00"

// headerWriter is what the writer uses of quic-go's response writer: the
// encoding of the final header section.
type headerWriter interface {
	http.ResponseWriter
	FlushError() error
}

// writer is the http.ResponseWriter of one request, with the methods
// http.ResponseController looks for. It buffers no content: every Write goes
// to the stream, so a Flush only sends a header section still held back and
// waits for the client to take what was written.
type writer struct {
	x *exchange
	// hw is quic-go's response writer; it holds the final header section
	// from WriteHeader until send.
	hw     headerWriter
	header http.Header // the handler's
	head   bool        // the request is a HEAD

	// owesContinue is set while the client waits for 100 Continue.
	owesContinue atomic.Bool
	// gate orders finish with SetWriteDeadline; over is set under it, once
	// the handler returned.
	gate sync.Mutex
	over atomic.Bool

	// mu orders the handler's writes with a 100 Continue, which goes out on
	// the goroutine that reads the body.
	mu sync.Mutex
	// status is the final status, 0 until WriteHeader or Write set it, and
	// sent is set once its header section went out.
	status int
	sent   bool
	// declared is the Content-Length of the header section, -1 without one,
	// and written the content so far.
	declared, written int64
	// untaken is set while the client may still owe credit for a part of
	// what was written.
	untaken bool
	// trailers are the names the Trailer field announced.
	trailers []string
	// err is the first write that failed, which every later one returns.
	err error
}

var _ http.ResponseWriter = (*writer)(nil)

func newWriter(x *exchange, w http.ResponseWriter, head bool) *writer {
	return &writer{x: x, hw: w.(headerWriter), header: make(http.Header), head: head, declared: -1}
}

// Header implements http.ResponseWriter.
func (w *writer) Header() http.Header { return w.header }

// WriteHeader implements http.ResponseWriter. A 1xx status sends the current
// fields at once and leaves the final status to come. 101 has no meaning in
// HTTP/3 (RFC 9114 section 4.5) and sends nothing.
func (w *writer) WriteHeader(status int) {
	if status < 100 || status > 999 {
		panic(fmt.Sprintf("invalid WriteHeader code %v", status))
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	switch {
	case w.over.Load(), w.status != 0, status == http.StatusSwitchingProtocols:
	case status < 200:
		w.inform(status, w.header)
	default:
		w.final(status)
	}
}

// inform sends an informational response with the fields of h but those that
// frame content; the caller holds w.mu. It does not pass through quic-go's
// response writer, which tells nobody that such a write failed.
func (w *writer) inform(status int, h http.Header) {
	if w.err != nil {
		return
	}
	s := newSection()
	s.add(":status", strconv.Itoa(status))
	for _, k := range slices.Sorted(maps.Keys(h)) {
		if k != "Content-Length" && k != "Trailer" && !strings.HasPrefix(k, http.TrailerPrefix) {
			s.addField(k, h[k])
		}
	}
	w.writeSection(s)
}

// writeSection writes s as a HEADERS frame; the caller holds w.mu. A write
// that failed before its first byte changes nothing for the response; one
// cut off within the frame ends it, since the client could not tell what
// follows.
func (w *writer) writeSection(s *section) bool {
	n, err := w.x.qs.Write(s.frame())
	if err != nil && n > 0 {
		w.err = err
	}
	w.untaken = true
	return err == nil
}

// awaitClient waits until the client gave flow control credit for all that
// was written, or until the write deadline passed; the caller holds w.mu.
//
// quic-go returns from a Write with up to a packet of it still to be sent,
// and applies no deadline to that rest: a response shorter than a packet
// would neither wait for a client that gives no credit nor end with the
// deadline, which docs/architecture/03-data-plane.md "Bounded resources"
// asks of every write. Credit can only be waited for with something to
// write, so awaitClient writes a frame that means nothing. Where the credit
// is there, the frame joins what is still to be sent, and the end of the
// stream after it, so it costs its two bytes and no packet.
func (w *writer) awaitClient() error {
	if !w.untaken {
		return nil
	}
	frame := []byte(reservedFrame)
	err := w.x.qs.TryWriteAll(frame)
	if errors.Is(err, quic.ErrWouldBlock) {
		// Under a limiter, even one that limits nothing, quic-go returns
		// only once the last byte went out.
		_, err = w.x.qs.WriteWithLimit(frame, func(n int) int { return n })
	}
	if err != nil {
		w.err = err
		return err
	}
	w.untaken = false
	return nil
}

// sendContinue sends the 100 Continue the client waits for, unless the
// final status came first.
func (w *writer) sendContinue() {
	if !w.owesContinue.Load() {
		return
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.owesContinue.Swap(false) && !w.over.Load() {
		w.inform(http.StatusContinue, nil)
	}
}

// final fixes the header section of the response as the handler's map holds
// it now; the caller holds w.mu. It goes out with the first content, a Flush
// or the end of the response, whichever is first.
func (w *writer) final(status int) {
	w.owesContinue.Store(false)
	w.status = status
	hdr := w.hw.Header()
	maps.Copy(hdr, w.header)
	for _, v := range hdr["Trailer"] {
		for name := range strings.SplitSeq(v, ",") {
			if name = http.CanonicalHeaderKey(strings.TrimSpace(name)); !slices.Contains(w.trailers, name) {
				w.trailers = append(w.trailers, name)
			}
		}
	}
	if vs := hdr["Content-Length"]; len(vs) > 0 {
		if n, err := strconv.ParseUint(vs[0], 10, 63); err == nil {
			w.declared = int64(n)
		} else {
			delete(hdr, "Content-Length")
		}
	}
	w.hw.WriteHeader(status)
}

// send sends the final header section unless it went out; the caller holds
// w.mu and called final.
func (w *writer) send() error {
	if w.sent {
		return nil
	}
	if err := w.hw.FlushError(); err != nil {
		w.err = err
		return err
	}
	w.sent, w.untaken = true, true
	return nil
}

// Write implements http.ResponseWriter: without a status it is 200, and
// without a Content-Type or a Content-Encoding the first content decides the
// type, as in net/http.
func (w *writer) Write(p []byte) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	switch {
	case w.over.Load():
		return 0, errOver
	case w.err != nil:
		return 0, w.err
	case w.status == 0:
		w.final(http.StatusOK)
	case !contentAllowed(w.status):
		return 0, http.ErrBodyNotAllowed
	}
	if w.declared >= 0 && int64(len(p)) > w.declared-w.written {
		return 0, http.ErrContentLength
	}
	if len(p) == 0 {
		return 0, nil
	}
	if !w.sent {
		w.sniff(p)
	}
	if w.head {
		w.written += int64(len(p))
		return len(p), nil
	}
	if err := w.send(); err != nil {
		return 0, err
	}
	n, err := w.x.str.Write(p)
	w.written += int64(n)
	w.untaken = true
	if err != nil {
		w.err = err
	}
	return n, err
}

// sniff sets the Content-Type of a header section not sent yet from the
// first content; the caller holds w.mu and called final.
func (w *writer) sniff(p []byte) {
	hdr := w.hw.Header()
	if _, ok := hdr["Content-Type"]; !ok && hdr.Get("Content-Encoding") == "" {
		hdr.Set("Content-Type", http.DetectContentType(p))
	}
}

// FlushError sends the header section if it is held back, and returns once
// the client took everything written so far, as net/http's does on HTTP/2;
// http.Flusher and http.ResponseController reach it.
func (w *writer) FlushError() error {
	w.mu.Lock()
	defer w.mu.Unlock()
	switch {
	case w.over.Load():
		return errOver
	case w.err != nil:
		return w.err
	case w.status == 0:
		w.final(http.StatusOK)
	}
	if err := w.send(); err != nil {
		return err
	}
	return w.awaitClient()
}

// Flush implements http.Flusher.
func (w *writer) Flush() { _ = w.FlushError() }

// EnableFullDuplex implements the method http.ResponseController looks for:
// an HTTP/3 request can be read while its response is written anyway.
func (w *writer) EnableFullDuplex() error { return nil }

// SetReadDeadline implements the method http.ResponseController looks for.
// Once a Read of the body missed its deadline, every later one fails.
func (w *writer) SetReadDeadline(t time.Time) error {
	if w.over.Load() {
		return errOver
	}
	return w.x.body.setDeadline(t)
}

// SetWriteDeadline implements the method http.ResponseController looks for.
// It never waits for a Write under way, which it may be about to end. Once
// a Write missed its deadline, every later one fails and the end of the
// handler resets the stream.
func (w *writer) SetWriteDeadline(t time.Time) error {
	w.gate.Lock()
	defer w.gate.Unlock()
	if w.over.Load() {
		return errOver
	}
	return w.x.str.SetWriteDeadline(t)
}

// finish ends the use of the writer and completes the response of a handler
// that completed: it sends what is held back, then the trailer section, and
// waits for the client to take it all. It returns false when the client must
// not take the response as complete: the handler did not complete, a write
// failed or missed its deadline, or less content was written than
// Content-Length says.
func (w *writer) finish(completed bool) bool {
	w.gate.Lock()
	w.over.Store(true)
	w.gate.Unlock()
	w.mu.Lock()
	defer w.mu.Unlock()
	if !completed || w.err != nil {
		return false
	}
	if w.status == 0 {
		w.final(http.StatusOK)
	}
	if w.head || !contentAllowed(w.status) {
		return w.send() == nil && w.awaitClient() == nil
	}
	if w.written < w.declared {
		return false
	}
	if hdr := w.hw.Header(); !w.sent && w.written == 0 {
		if _, ok := hdr["Content-Length"]; !ok {
			hdr["Content-Length"] = []string{"0"}
		}
	}
	return w.send() == nil && w.sendTrailers() && w.awaitClient() == nil
}

// sendTrailers sends the trailer section when the handler's map holds a
// field of it: one the Trailer field announced, or one under
// http.TrailerPrefix. The caller holds w.mu.
func (w *writer) sendTrailers() bool {
	fields := make(http.Header)
	for _, k := range w.trailers {
		fields[k] = w.header[k]
	}
	for k, vs := range w.header {
		if name, ok := strings.CutPrefix(k, http.TrailerPrefix); ok {
			fields[http.CanonicalHeaderKey(name)] = vs
		}
	}
	s := newSection()
	for _, k := range slices.Sorted(maps.Keys(fields)) {
		if trailerAllowed(k) {
			s.addField(k, fields[k])
		}
	}
	return s.empty() || w.writeSection(s)
}

// contentAllowed reports whether a response with status may have content
// (RFC 9110 section 6.4.1).
func contentAllowed(status int) bool {
	return status >= 200 && status != http.StatusNoContent && status != http.StatusNotModified
}
