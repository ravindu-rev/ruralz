// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package body

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net/http"
	"reflect"
	"slices"
	"sync"
	"sync/atomic"

	"github.com/ravindu-rev/ruralz/internal/gateway/snapshot"
	"github.com/ravindu-rev/ruralz/internal/telemetry/emit"
)

// errStale is returned by a reader opened before the body was superseded,
// reopened or reset: it never touches the client stream or recycled bytes.
var errStale = errors.New("body: request body reader is stale")

// errLonger is the failed read of a client stream that goes on past its
// declared length.
var errLonger = errors.New("body: the request body is longer than its declared length")

// Request modes.
const (
	modeEmpty uint8 = iota
	modeGated
	modeStream
)

// Request is the client request body as the Upstream layer sees it; it
// implements snapshot.RequestBody over the gate or the client stream:
//
//   - empty (declared 0, nil or http.NoBody): replayable; Open returns
//     http.NoBody;
//   - gated (read whole within limits.maxRequestBodyBytes, possibly
//     rewritten by a transform): replayable; every Open is an independent
//     reader from the first byte, so parallel composition steps each get
//     the body; Buffered returns the bytes for GetBody;
//   - a message (PrepareMessage), which is gated too: the readers of Open hand
//     it over whole (Message), and its bytes stay as they are for good;
//   - lent (Lend), which is gated too: the bytes and their reservation are the
//     lender's, and nobody ever writes into them;
//   - streamed: replayable only while no byte has been read and no read is
//     in progress; a second Open after that is
//     snapshot.ErrNotReplayable; the stream is cut at its limit with
//     ErrTooLarge (Exceeded), and a failed read of the client stream is
//     recorded (Broken); the last of a declared length is read only once the
//     client stream ended there, so a body that proves longer never looks
//     complete.
//
// Closing an opened reader never closes the client stream. A Request lives
// in the handler's pooled per-request state: Prepare (or SetGated,
// SetStream) at the start, Reset at the end. Readers still held by a
// transport after Reset, or after a later Open replaced them, fail with an
// error and never read another request's bytes. Prepare, the setters,
// Replace and Reset are called by the request's owner, one at a time; the
// accessors and Open are safe from any goroutine at any time (composition
// steps opening the body while the ending protocol ends the request): they
// read under the lock those methods write under.
type Request struct {
	mu   sync.RWMutex // guards the fields below against stale readers
	gen  uint64       // bumped by Reset, Replace and Set*; never reset
	mode uint8
	// message is set for a gated body that is one message of a call, and lent for
	// one that is the lender's.
	message, lent bool

	// Gated: cur is the body (the gate's bytes, the lender's, or a rewritten body
	// whose reservation acct holds); gate owns the gate reservation until the
	// body is replaced.
	cur  []byte
	gate *Buffer
	acct Account
	// hold has those who read the body for longer than q has it (Hold), nil while
	// nobody asked to.
	hold *hold
	// sent is how much the client sent of a gated body, whatever became of it.
	sent int64

	// Streamed: st is allocated per request so a read blocked in a
	// transport goroutine never races with the next request using this
	// Request.
	st       *stream
	declared int64

	bud    *Budget
	stripe emit.Stripe

	// own is the gate Prepare reads into, so a gated request body costs no
	// allocation; it is never handed out.
	own Buffer
}

var _ snapshot.RequestBody = (*Request)(nil)

// stream is one client stream shared by the readers Open returns.
type stream struct {
	mu  sync.Mutex
	lim Limited
	// left is what is to come of the declared length, negative without one,
	// and probe takes what comes past it. Like lim, they belong to the Read
	// in progress.
	left    int64
	probe   [1]byte
	cur     uint64 // id of the current reader
	reading bool   // a Read is in progress
	read    int64  // bytes returned
	eof     bool
	over    bool // the body passed its limit
	broken  bool // reading the client stream failed (Broken)
	dead    bool // the request ended (Reset)
}

// Prepare sets q up for one client request body: declared is the
// request's Content-Length (-1 when unknown). A declared length over limit
// is ErrTooLarge before body is read (no 100 Continue is sent); a declared
// length of 0 or a nil or http.NoBody body is empty; with gate the whole
// body is read now (ReadGate: ErrTooLarge, ErrBudget, a read error or
// ctx's error, with q left empty); otherwise the body streams, cut at
// limit. Code maps the errors with SideRequest. bud also backs Replace;
// the buffered-bytes gauge records on the request's stripe s.
func (q *Request) Prepare(ctx context.Context, body io.Reader, declared int64, gate bool, limit int64, bud *Budget, s emit.Stripe) error {
	q.mu.Lock()
	q.clearLocked()
	q.bud, q.stripe = bud, s
	q.mu.Unlock()
	if err := CheckDeclared(declared, limit); err != nil {
		return err
	}
	if declared == 0 || body == nil || body == http.NoBody {
		return nil
	}
	if !gate {
		q.SetStream(body, declared, limit)
		return nil
	}
	// q.own is released (empty) after clearLocked, and no reader reaches
	// it, so it is filled outside the lock.
	if err := q.own.fill(ctx, body, declared, limit, bud, s); err != nil {
		return err
	}
	q.SetGated(&q.own)
	return nil
}

// PrepareMessage is Prepare for a body that is one message of a call. All of it
// is read now, an empty one included, and an error leaves q empty. What a reader
// of Open hands over (Message) is never used for another body, since a library
// that sends it may still read it when the request is long over.
func (q *Request) PrepareMessage(ctx context.Context, body io.Reader, declared, limit int64, bud *Budget, s emit.Stripe) error {
	q.mu.Lock()
	q.clearLocked()
	q.bud, q.stripe = bud, s
	q.mu.Unlock()
	q.own.kept = true
	if err := q.own.fill(ctx, body, declared, limit, bud, s); err != nil {
		q.own.kept = false
		return err
	}
	q.SetGated(&q.own)
	q.mu.Lock()
	q.message = true
	q.mu.Unlock()
	return nil
}

// Lend sets q up, in the place of Prepare, for a body that is in memory and that
// somebody else has reserved, such as the value of a message of a broker
// (docs/architecture/07-multi-protocol.md "A message as a request"). Whoever lends b
// never changes it, and has it reserved until Reset. q reads it in place, without a
// copy and without a reservation, and reserves from bud only what takes its place
// (Replace) and what somebody reads for longer (Hold). b over limit is ErrTooLarge,
// with q left empty.
func (q *Request) Lend(b []byte, limit int64, bud *Budget, s emit.Stripe) error {
	q.mu.Lock()
	defer q.mu.Unlock()
	q.clearLocked()
	q.bud, q.stripe = bud, s
	if err := CheckDeclared(int64(len(b)), limit); err != nil {
		return err
	}
	if len(b) > 0 {
		q.mode, q.lent, q.cur, q.sent = modeGated, true, slices.Clip(b), int64(len(b))
	}
	return nil
}

// SetGated makes g the body; q owns g and releases it on Reset or when the
// body is replaced. Without a budget from Prepare, q takes g's budget and
// stripe for Replace.
func (q *Request) SetGated(g *Buffer) {
	q.mu.Lock()
	defer q.mu.Unlock()
	if q.gate != g {
		q.clearLocked()
	} else {
		q.gen++ // re-setting the current gate keeps it, readers turn stale
	}
	q.mode, q.gate, q.cur, q.sent = modeGated, g, g.Bytes(), int64(g.Len())
	if q.bud == nil {
		q.bud, q.stripe = g.bud, g.stripe
	}
}

// SetStream makes body the streamed body, cut at limit bytes; declared is
// its Content-Length (-1 when unknown).
func (q *Request) SetStream(body io.Reader, declared, limit int64) {
	st := &stream{left: declared}
	st.lim.Reset(body, limit)
	q.mu.Lock()
	defer q.mu.Unlock()
	q.clearLocked()
	q.mode, q.st, q.declared = modeStream, st, declared
}

// Replace replaces a gated body with b: what b takes, its spare capacity
// included, is reserved from the budget (ErrBudget, 503 RZ-RT-004, leaves the
// body unchanged), then the superseded body's reservation is returned. Readers
// opened before are stale afterwards. q takes b; the caller must not modify it.
// Replacing a streamed or empty body makes it gated, and a message stays one.
// Whoever builds b for this reserves its memory first and calls ReplaceReserved.
//
// b may be, or share memory with, the current gated body (a Filter passing
// back the slice it got from Message.Body, unchanged, truncated, emptied or
// edited in place): the released gate's array goes back to the budget's
// pool, where the next gate on the Node overwrites it, so such a b is
// copied first and q keeps only the copy. Of a lent body, whose reservation
// ends with the request, it is a copy as well. An empty b (nil, or a zero-length
// slice wherever it points, whose capacity may reach into the gate) is
// replaced by a fresh empty slice with no capacity.
func (q *Request) Replace(b []byte) error {
	q.mu.Lock()
	defer q.mu.Unlock()
	return q.replaceLocked(b, 0, new(Account))
}

// ReplaceReserved is Replace with a body whose memory is reserved already: held of
// the bytes that from has charged, which pass to q and go back with the body. After
// an error they are still from's, which is bound to the budget that q got from
// Prepare. A body that takes less than held leaves the rest to the budget.
func (q *Request) ReplaceReserved(b []byte, held int64, from *Account) error {
	q.mu.Lock()
	defer q.mu.Unlock()
	return q.replaceLocked(b, min(max(held, 0), from.Charged()), from)
}

// replaceLocked makes b the body, of which held bytes are charged to from.
func (q *Request) replaceLocked(b []byte, held int64, from *Account) error {
	size, shared := int64(cap(b)), q.gate != nil && overlaps(b, q.gate.b) || q.lent && overlaps(b, q.cur)
	switch {
	case len(b) == 0:
		b, size = []byte{}, 0
	case shared:
		size = int64(len(b))
	}
	var next Account
	next.Bind(q.bud, Gate, q.stripe)
	if err := next.Reserve(size - held); err != nil {
		return err
	}
	if err := from.Move(held, &next); err != nil {
		next.ReleaseAll()
		return err
	}
	next.Release(next.Charged() - size)
	if shared {
		b = bytes.Clone(b)
	}
	sent, message := q.readLocked(), q.message
	q.clearLocked()
	q.mode, q.message, q.cur, q.acct, q.sent = modeGated, message, b, next, sent
	return nil
}

// overlaps reports whether b shares memory with the backing array of a,
// from its first element to its capacity. reflect.Value.Pointer gives the
// element addresses without package unsafe; both slices are live for the
// comparison and the heap does not move.
func overlaps(b, a []byte) bool {
	if len(b) == 0 || cap(a) == 0 {
		return false
	}
	pb := reflect.ValueOf(b).Pointer()
	pa := reflect.ValueOf(a).Pointer()
	return pb < pa+uintptr(cap(a)) && pa < pb+uintptr(len(b))
}

// Reset returns every reservation, but for that of a body which somebody holds
// (Hold), detaches the client stream and makes every reader opened so far stale; q
// is then empty and ready for reuse.
func (q *Request) Reset() {
	q.mu.Lock()
	defer q.mu.Unlock()
	q.clearLocked()
	q.bud, q.stripe = nil, 0
}

// clearLocked empties q and invalidates its readers.
func (q *Request) clearLocked() {
	q.gen++
	if q.hold != nil {
		if !q.lent {
			q.hold.take(q.gate, &q.acct)
		}
		q.hold = nil
	}
	q.mode, q.message, q.lent, q.cur, q.sent, q.declared = modeEmpty, false, false, nil, 0, 0
	if q.gate != nil {
		q.gate.Release()
		q.gate = nil
	}
	q.acct.ReleaseAll()
	q.acct = Account{}
	if q.st != nil {
		q.st.mu.Lock()
		q.st.dead = true
		q.st.mu.Unlock()
		q.st = nil
	}
}

// Gated returns the gated (or rewritten) body and true, or nil and false
// when the body is empty or streamed. The bytes are valid until Reset or
// Replace. The slice's capacity is its length, so appending to it never
// writes into the gate's spare capacity.
func (q *Request) Gated() ([]byte, bool) {
	q.mu.RLock()
	defer q.mu.RUnlock()
	if q.mode != modeGated {
		return nil, false
	}
	return slices.Clip(q.cur), true
}

// Streamed reports whether the body is streamed.
func (q *Request) Streamed() bool {
	q.mu.RLock()
	defer q.mu.RUnlock()
	return q.mode == modeStream
}

// BytesRead returns the body bytes read from the client
// (ruralz_http_request_body_bytes): the length of a gated body as it came,
// whatever a transform made of it, or the bytes a streamed body returned so
// far.
func (q *Request) BytesRead() int64 {
	q.mu.RLock()
	defer q.mu.RUnlock()
	return q.readLocked()
}

// readLocked is BytesRead under q's lock.
func (q *Request) readLocked() int64 {
	switch q.mode {
	case modeGated:
		return q.sent
	case modeStream:
		q.st.mu.Lock()
		defer q.st.mu.Unlock()
		return q.st.read
	default:
		return 0
	}
}

// Exceeded reports whether a streamed body passed its limit: before commit
// the client gets 413 RZ-RT-003; after commit the leg is aborted.
func (q *Request) Exceeded() bool {
	q.mu.RLock()
	defer q.mu.RUnlock()
	if q.mode != modeStream {
		return false
	}
	q.st.mu.Lock()
	defer q.st.mu.Unlock()
	return q.st.over
}

// Broken reports whether reading a streamed body from the client failed
// with an error other than its end or its limit: its framing broke, it
// ended short of its declared length or went on past it, its read deadline
// passed or the client went away. The fault is the client's, never an
// Upstream's: the attempt that sent the body is no Upstream failure, and the
// request, whose body can no longer be read, aborts.
func (q *Request) Broken() bool {
	q.mu.RLock()
	defer q.mu.RUnlock()
	if q.mode != modeStream {
		return false
	}
	q.st.mu.Lock()
	defer q.st.mu.Unlock()
	return q.st.broken
}

// ContentLength implements snapshot.RequestBody: the gated length, the
// declared length of a streamed body (-1 when unknown) or 0.
func (q *Request) ContentLength() int64 {
	q.mu.RLock()
	defer q.mu.RUnlock()
	switch q.mode {
	case modeGated:
		return int64(len(q.cur))
	case modeStream:
		return q.declared
	default:
		return 0
	}
}

// Replayable implements snapshot.RequestBody: empty and gated bodies always
// are; a streamed body is while no byte has been read from it and no read
// is in progress.
func (q *Request) Replayable() bool {
	q.mu.RLock()
	defer q.mu.RUnlock()
	if q.mode != modeStream {
		return true
	}
	st := q.st
	st.mu.Lock()
	defer st.mu.Unlock()
	return !st.dead && !st.reading && st.read == 0
}

// Open implements snapshot.RequestBody: a reader from the first byte for
// one attempt or step. An empty body (a streamed one found empty included)
// is http.NoBody; a gated body gets an independent reader per call, that of a
// message with the method Message; a
// streamed body gets a reader over the client stream while it is
// replayable, which makes every earlier reader stale, and
// snapshot.ErrNotReplayable afterwards. Closing a reader never closes the
// client stream.
func (q *Request) Open() (io.ReadCloser, error) {
	q.mu.RLock()
	defer q.mu.RUnlock()
	switch q.mode {
	case modeGated:
		switch {
		case len(q.cur) == 0:
			return http.NoBody, nil
		case q.message:
			return &messageReader{gateReader: gateReader{q: q, gen: q.gen}, msg: slices.Clip(q.cur)}, nil
		}
		return &gateReader{q: q, gen: q.gen}, nil
	case modeStream:
		st := q.st
		st.mu.Lock()
		defer st.mu.Unlock()
		switch {
		case st.dead:
			return nil, errStale
		case st.eof && st.read == 0:
			return http.NoBody, nil
		case st.reading || st.read > 0:
			return nil, snapshot.ErrNotReplayable
		}
		st.cur++
		return &streamReader{st: st, id: st.cur}, nil
	default:
		return http.NoBody, nil
	}
}

// Buffered implements snapshot.RequestBody: the gated bytes (non-nil, empty
// for an empty gated body), or nil for an empty or streamed body. The
// Upstream layer sets http.Request.GetBody only when it is non-nil and
// should build it on Open, whose readers turn stale when the request ends;
// the bytes are valid until Reset or Replace. As with Gated, the slice's
// capacity is its length.
func (q *Request) Buffered() []byte {
	q.mu.RLock()
	defer q.mu.RUnlock()
	if q.mode != modeGated {
		return nil
	}
	if q.cur == nil {
		return []byte{}
	}
	return slices.Clip(q.cur)
}

// gateReader reads a gated body from the first byte.
type gateReader struct {
	q      *Request
	gen    uint64
	off    int
	closed atomic.Bool
}

// Read copies the next bytes; errStale once the body was replaced or reset.
func (r *gateReader) Read(p []byte) (int, error) {
	if r.closed.Load() {
		return 0, errStale
	}
	q := r.q
	q.mu.RLock()
	defer q.mu.RUnlock()
	if r.gen != q.gen {
		return 0, errStale
	}
	if r.off >= len(q.cur) {
		return 0, io.EOF
	}
	n := copy(p, q.cur[r.off:])
	r.off += n
	return n, nil
}

// Close ends this reader only.
func (r *gateReader) Close() error {
	r.closed.Store(true)
	return nil
}

// streamReader reads the client stream while it is the current reader.
type streamReader struct {
	st     *stream
	id     uint64
	closed atomic.Bool
}

// Read reads from the client stream, cut at the limit; errStale once a
// later Open replaced this reader or the request ended.
func (r *streamReader) Read(p []byte) (int, error) {
	st := r.st
	st.mu.Lock()
	if r.closed.Load() || st.dead || r.id != st.cur || st.reading {
		st.mu.Unlock()
		return 0, errStale
	}
	if st.eof {
		st.mu.Unlock()
		return 0, io.EOF
	}
	st.reading = true
	st.mu.Unlock()

	n, err := st.take(p)

	st.mu.Lock()
	st.reading = false
	st.read += int64(n)
	switch {
	case err == nil:
	case errors.Is(err, io.EOF):
		st.eof = true
	case errors.Is(err, ErrTooLarge):
		st.over = true
	default:
		st.broken = true
	}
	st.mu.Unlock()
	return n, err
}

// take reads from the client stream. The read that takes in the last of a
// declared length returns once the stream proved to end there, and returns
// nothing when it does not: over HTTP/2 and HTTP/3, content past its
// Content-Length makes a request malformed, which an intermediary must not
// forward (RFC 9113 section 8.1.1, RFC 9114 section 4.1.2), and an Upstream
// that got every declared byte would take the request for whole
// (docs/architecture/07-multi-protocol.md "HTTP intermediary behavior"). The
// body of an HTTP/1.1 request ends with its last byte, which net/http says
// along with it.
func (st *stream) take(p []byte) (int, error) {
	n, err := st.lim.Read(p)
	if st.left < 0 || n == 0 {
		return n, err
	}
	if st.left -= int64(n); st.left > 0 {
		return n, err
	}
	for past := 0; err == nil; {
		if past, err = st.lim.Read(st.probe[:]); past > 0 {
			err = errLonger
		}
	}
	if !errors.Is(err, io.EOF) {
		n = 0
	}
	return n, err
}

// Close ends this reader only; the client stream stays open.
func (r *streamReader) Close() error {
	r.closed.Store(true)
	return nil
}
