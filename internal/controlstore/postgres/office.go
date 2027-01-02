// Copyright 2027 Revington
// SPDX-License-Identifier: Apache-2.0

package postgres

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"sync"
	"time"

	"github.com/ravindu-rev/ruralz/internal/controlstore"
	"github.com/ravindu-rev/ruralz/internal/controlstore/frame"
	"github.com/ravindu-rev/ruralz/internal/goroutine"
	"github.com/ravindu-rev/ruralz/internal/goroutine/faultlog"
	"github.com/ravindu-rev/ruralz/internal/telemetry/catalog"
)

// Bounds on the letters of one process (targets).
const (
	// outboxLetters bounds the letters that wait for a transaction, and
	// postLetters and postBytes what one transaction writes, so the many
	// small messages of a busy Rollout share transactions.
	outboxLetters = 1024
	postLetters   = 256
	postBytes     = 1 << 20
	// servedAsks bounds the status requests that a leader serves at once.
	servedAsks = 64
)

// Types of letters.
const (
	// letterAsk is a status request, and letterAnswer its answer.
	letterAsk    = "ask"
	letterAnswer = "answer"
	// letterOpen opens a stream, and letterAccept lets it in.
	letterOpen   = "open"
	letterAccept = "accept"
	// letterData carries bytes of a stream, letterCredit says how many were
	// read, and letterPing that the process lives.
	letterData   = "data"
	letterCredit = "credit"
	letterPing   = "ping"
	// letterClose ends a stream after its last byte, and letterReset breaks
	// it.
	letterClose = "close"
	letterReset = "reset"
)

// envelope is what a letter says beside its payload.
type envelope struct {
	Type string
	// ID names the request or the stream.
	ID string
	// Seq counts the letters of a stream in one direction from one on, so a
	// lost one shows.
	Seq uint64
	// Credit is how many bytes more the other side may send.
	Credit int
	// Detail says why a stream was reset.
	Detail string
}

// outgoing is a letter on its way into the outbox.
type outgoing struct {
	to string
	// key is the place of the key-encryption key that seals it.
	key int
	envelope
	payload []byte
	// stream is the stream the letter belongs to, nil for a request and its
	// answer. The writer counts the letters of each.
	stream *stream
}

// office carries what the replicas tell each other through the database: the
// status requests and their answers, and the streams on which followers
// forward writes to the leader. What it carries is in flight only, so a letter
// that is lost costs its sender the wait for an answer, and no more.
type office struct {
	s *Store
	// sealer seals what the writer posts, and opener opens what the reader
	// takes.
	sealer *sealer
	opener *opener
	// dropped counts the letters that were dropped since droppedAt, when the
	// log last said so, and lastDrop is the last of them. Only the reader uses
	// them.
	dropped   int
	droppedAt time.Time
	lastDrop  drop
	// out is the outbox, and announceCh has the writer tell the others that
	// the log or the lease changed.
	out        chan outgoing
	announceCh chan struct{}
	// flush has the writer send what is left, and end, and written is closed
	// once it ended.
	flush, written chan struct{}
	// asks holds a place for each status request being served.
	asks chan struct{}
	// work are the goroutines of requests and streams, which spawn starts. A
	// panic of one ends that request or that stream alone.
	work goroutine.Group

	mu sync.Mutex
	// asked holds the requests that wait for an answer, by their ID.
	asked   map[string]chan controlstore.StatusResponse
	streams map[string]*stream
	closed  bool
}

// drop is a letter that was dropped, without its body, and why.
type drop struct {
	letter
	cause error
}

// dropInterval is how often the log may say that letters were dropped
// (target).
const dropInterval = time.Minute

// errFollowed ends the wait for a process that another one follows as the
// leader.
var errFollowed = errors.New("another replica leads by now")

// newOffice returns the office of s, which run opens.
func newOffice(s *Store, seals *sealer) *office {
	return &office{
		s: s, sealer: seals, out: make(chan outgoing, outboxLetters), announceCh: make(chan struct{}, 1),
		flush: make(chan struct{}), written: make(chan struct{}),
		asks: make(chan struct{}, servedAsks), asked: map[string]chan controlstore.StatusResponse{}, streams: map[string]*stream{},
	}
}

// run carries letters once the Control Store loaded, until the store stops. Its
// reader and its writer are goroutines of the store, whose panic Store.Run has at
// once, and not only when the store stops.
func (o *office) run() {
	reading := make(chan struct{})
	o.s.wg.Go(func() {
		defer close(o.written)
		o.write()
	})
	o.s.wg.Go(func() {
		defer close(reading)
		select {
		case <-o.s.read:
			o.opener = &opener{keys: o.s.keys, store: o.s.store, process: o.s.process, members: o.members, heard: map[controlstore.ServerID]*writer{}}
			o.read(o.s.ctx)
		case <-o.s.ctx.Done():
		}
	})
	<-o.s.ctx.Done()
	<-reading
	// Deferred, each of the steps runs also after a panic of the one before it.
	defer o.dropMail()
	defer func() {
		close(o.flush)
		<-o.written
	}()
	defer o.work.Wait()
	// What is under way ends first, so the others hear of it at once.
	o.shut()
}

// dropMail removes the letters to this process, which nobody reads any more.
func (o *office) dropMail() {
	if !isClosed(o.s.read) {
		return
	}
	ctx, cancel := o.s.bounded(o.s.releasing, callTimeout)
	defer cancel()
	_ = o.s.db.dropMail(ctx, o.s.process)
}

// shut breaks every stream, and lets in no more.
func (o *office) shut() {
	o.mu.Lock()
	o.closed = true
	streams := make([]*stream, 0, len(o.streams))
	for _, c := range o.streams {
		streams = append(streams, c)
	}
	o.mu.Unlock()
	for _, c := range streams {
		c.guarded(func() { c.reset(controlstore.ErrClosed) })
	}
}

// spawn runs fn in a goroutine that run waits for; false once the office
// shut.
func (o *office) spawn(fn func()) bool {
	o.mu.Lock()
	defer o.mu.Unlock()
	if o.closed {
		return false
	}
	o.work.Go(fn)
	return true
}

// send puts a letter into the outbox, waiting for room until ctx ends.
func (o *office) send(ctx context.Context, l outgoing) error {
	select {
	case o.out <- l:
		return nil
	case <-ctx.Done():
		return context.Cause(ctx)
	case <-o.flush:
		return controlstore.ErrClosed
	case <-o.written:
		// A panic ended the writer, and the replica stops.
		return controlstore.ErrClosed
	}
}

// trySend is send for a letter that is not worth a wait, and reports whether
// there was room for it.
func (o *office) trySend(l outgoing) bool {
	select {
	case o.out <- l:
		return true
	default:
		return false
	}
}

// write is the writer: it posts what the outbox holds, as much at once as one
// transaction takes, and the announcements, until flush.
func (o *office) write() {
	for {
		select {
		case l := <-o.out:
			o.post(o.collect(l))
		case <-o.announceCh:
			o.announce()
		case <-o.flush:
			for {
				select {
				case l := <-o.out:
					o.post(o.collect(l))
				default:
					return
				}
			}
		}
	}
}

// announce wakes the other replicas. One that does not hear it looks at the
// database at its next poll.
func (o *office) announce() {
	ctx, cancel := o.s.bounded(o.s.releasing, callTimeout)
	defer cancel()
	if err := o.s.db.notify(ctx); err != nil {
		o.s.log.Debug("notify the other replicas", slog.String(catalog.KeyError, err.Error()))
	}
}

// collect returns first and the letters that wait behind it, as far as one
// transaction takes them. Bytes of one stream that wait one after another
// share a letter.
func (o *office) collect(first outgoing) []outgoing {
	batch := []outgoing{first}
	size := len(first.payload)
	for len(batch) < postLetters && size < postBytes {
		select {
		case l := <-o.out:
			size += len(l.payload)
			last := &batch[len(batch)-1]
			if l.Type == letterData && last.Type == letterData && l.stream == last.stream && len(last.payload)+len(l.payload) <= streamChunk {
				last.payload = append(last.payload, l.payload...)
				continue
			}
			batch = append(batch, l)
		default:
			return batch
		}
	}
	return batch
}

// post writes letters to the database. What changed nothing is tried again
// until whoever waits has given up; letters whose transaction broke under way
// may have arrived, and are not sent twice.
func (o *office) post(batch []outgoing) {
	letters := make([]letter, 0, len(batch))
	for _, l := range batch {
		if l.stream != nil {
			l.stream.sent++
			l.Seq = l.stream.sent
		}
		sealed, err := o.sealer.seal(o.s.store, l.key, l.to, l.envelope, l.payload)
		if err != nil {
			o.s.log.Error("write a letter", slog.String(catalog.KeyError, err.Error()))
			continue
		}
		letters = append(letters, sealed)
	}
	began := o.s.rclk.Now()
	for failures := 0; ; failures++ {
		ctx, cancel := o.s.bounded(o.s.releasing, callTimeout)
		err := o.s.db.post(ctx, letters)
		cancel()
		if err == nil {
			return
		}
		o.s.log.Debug("post letters", slog.String(catalog.KeyError, err.Error()))
		if errors.Is(err, errOutcomeUnknown) || o.s.rclk.Since(began) >= controlstore.SilenceLimit ||
			o.s.rclk.Sleep(o.s.ctx, o.s.backoff(failures)) != nil {
			return
		}
	}
}

// read is the reader: it takes the letters to this process, and has the loop
// look at the database when the log or the lease changed. It opens the mailbox
// again when its connection broke.
func (o *office) read(ctx context.Context) {
	for failures := 0; ; failures++ {
		took, err := o.readMailbox(ctx)
		if ctx.Err() != nil {
			return
		}
		o.s.log.DebugContext(ctx, "read the mailbox", slog.String(catalog.KeyError, err.Error()))
		if took {
			failures = 0
		}
		if o.s.rclk.Sleep(ctx, o.s.backoff(failures)) != nil {
			return
		}
	}
}

// readMailbox reads the mailbox until it breaks, and reports whether it could
// read it at all.
func (o *office) readMailbox(ctx context.Context) (took bool, err error) {
	box, err := o.openMailbox(ctx)
	if err != nil {
		return false, err
	}
	defer box.close()
	// What changed before the mailbox listened made no sound.
	signal(o.s.wakeCh)
	for {
		letters, err := o.take(ctx, box)
		if err != nil {
			return took, err
		}
		took = true
		for _, l := range letters {
			o.deliver(l) //nolint:contextcheck // What a letter starts lives as long as the replica.
		}
		if len(letters) > 0 {
			continue
		}
		for mail := false; !mail; {
			n, err := box.wait(ctx, pollInterval)
			o.tellDropped()
			switch {
			case err != nil:
				return true, err
			case n == noticeLog:
				signal(o.s.wakeCh)
			case n != noticeOther:
				mail = true
			}
		}
	}
}

// openMailbox opens the mailbox of this process.
func (o *office) openMailbox(ctx context.Context) (mailbox, error) {
	ctx, cancel := o.s.bounded(ctx, callTimeout)
	defer cancel()
	return o.s.db.mailbox(ctx, o.s.process)
}

// take takes the letters that wait in box.
func (o *office) take(ctx context.Context, box mailbox) ([]letter, error) {
	ctx, cancel := o.s.bounded(ctx, callTimeout)
	defer cancel()
	return box.take(ctx)
}

// deliver opens a letter and hands it to whom it is for. It waits for nobody,
// so one stream never holds up another. One that does not open is dropped, and so
// is one that panics: its sender waits for an answer, as for any that is lost.
func (o *office) deliver(sealed letter) {
	defer goroutine.Catch(func(f goroutine.Fault) {
		o.s.log.Error("letter panic recovered", append(sealed.names(), faultlog.Attrs(f)...)...)
	})
	l, err := o.opener.open(sealed)
	if err != nil {
		o.dropped++
		o.lastDrop = drop{letter: sealed, cause: err}
		o.lastDrop.Body = nil
		o.tellDropped()
		return
	}
	switch l.Type {
	case letterAsk:
		o.serveAsk(l)
	case letterAnswer:
		var resp controlstore.StatusResponse
		if err := json.Unmarshal(l.payload, &resp); err != nil {
			resp = controlstore.StatusResponse{Detail: fmt.Sprintf("malformed answer: %v", err)}
		}
		o.mu.Lock()
		ch := o.asked[l.ID]
		delete(o.asked, l.ID)
		o.mu.Unlock()
		if ch != nil {
			ch <- resp
		}
	case letterOpen:
		o.serveStream(l)
	default:
		o.mu.Lock()
		c := o.streams[l.ID]
		o.mu.Unlock()
		if c != nil && c.peer == l.from {
			c.guarded(func() { c.receive(l.envelope, l.payload) })
		}
	}
}

// tellDropped has the log say how many letters were dropped since it last did,
// once every dropInterval at most.
func (o *office) tellDropped() {
	now := o.s.rclk.Now()
	if o.dropped == 0 || !o.droppedAt.IsZero() && now.Sub(o.droppedAt) < dropInterval {
		return
	}
	attrs := []any{catalog.KeyCount, o.dropped, catalog.KeyError, "the last one: " + o.lastDrop.cause.Error()}
	o.s.log.Warn("dropped letters to this replica", append(attrs, o.lastDrop.names()...)...)
	o.dropped, o.droppedAt = 0, now
}

// names returns what a log record says of a letter: which replica wrote it, under
// which key. Whoever wrote it chose both, so what is no such name is left out.
func (l letter) names() []any {
	var attrs []any
	if l.Sender.Validate() == nil {
		attrs = append(attrs, catalog.KeyServerID, string(l.Sender))
	}
	if _, err := controlstore.ParseDigest(l.Key); err == nil {
		attrs = append(attrs, catalog.KeyKEKID, l.Key)
	}
	return attrs
}

// members returns the replicas of the deployment.
func (o *office) members() (ms []controlstore.Member) {
	o.s.machine.View(func(v controlstore.View) { ms = v.Members() })
	return ms
}

// keyFor returns the place of the key-encryption key that seals what this
// replica writes to the leader: the one that the lease names, when it holds
// that, else its own. While the key is replaced, a replica that holds both
// keys follows the leader, and a leader that holds both reads what a replica
// writes that holds the old one alone.
func (o *office) keyFor(leader leaseRow) int { return max(o.s.keys.index(leader.Key), 0) }

// ask sends a status request to the leader and waits for its answer, for
// controlstore.SilenceLimit at most, and no longer than until another process
// leads: a leader that stopped reads no more letters.
func (o *office) ask(ctx context.Context, leader leaseRow, req controlstore.StatusRequest) (controlstore.StatusResponse, error) {
	payload, err := json.Marshal(req)
	if err != nil {
		return controlstore.StatusResponse{}, fmt.Errorf("controlstore: encode a status request: %w", err)
	}
	if len(payload) > frame.MaxHeader {
		return controlstore.StatusResponse{}, fmt.Errorf("%w: a status request of %d bytes", controlstore.ErrInvalid, len(payload))
	}
	ctx, cancel := o.patient(ctx)
	defer cancel()
	id, ch := newID(), make(chan controlstore.StatusResponse, 1)
	o.mu.Lock()
	o.asked[id] = ch
	o.mu.Unlock()
	defer func() {
		o.mu.Lock()
		delete(o.asked, id)
		o.mu.Unlock()
	}()
	if err := o.send(ctx, outgoing{to: leader.Process, key: o.keyFor(leader), envelope: envelope{Type: letterAsk, ID: id}, payload: payload}); err != nil {
		return controlstore.StatusResponse{}, err
	}
	for {
		// The channels come first: a change after them is not missed.
		leadChanged, seenChanged := o.s.changes()
		followed := o.s.followed(leader)
		select {
		case resp := <-ch:
			return resp, nil
		default:
		}
		if followed {
			return controlstore.StatusResponse{}, errFollowed
		}
		select {
		case resp := <-ch:
			return resp, nil
		case <-ctx.Done():
			return controlstore.StatusResponse{}, context.Cause(ctx)
		case <-o.s.ctx.Done():
			return controlstore.StatusResponse{}, controlstore.ErrClosed
		case <-leadChanged:
		case <-seenChanged:
		}
	}
}

// patient returns ctx with an end controlstore.SilenceLimit from now, whose
// cause is controlstore.ErrSilent.
func (o *office) patient(ctx context.Context) (context.Context, context.CancelFunc) {
	ctx, cancel := context.WithCancelCause(ctx)
	timer := o.s.rclk.AfterFunc(controlstore.SilenceLimit, func() { cancel(controlstore.ErrSilent) })
	return ctx, func() {
		timer.Stop()
		cancel(nil)
	}
}

// serveAsk answers a status request in its own goroutine. A leader that
// serves as many as it may refuses it, and its sender tries again later.
func (o *office) serveAsk(l opened) {
	select {
	case o.asks <- struct{}{}:
	default:
		o.trySend(o.answer(l, controlstore.StatusResponse{Detail: fmt.Sprintf("the leader serves %d status requests already", servedAsks)}))
		return
	}
	o.spawn(func() {
		defer func() { <-o.asks }()
		defer goroutine.Catch(func(f goroutine.Fault) {
			// Its sender asks no longer, whatever becomes of the record.
			defer o.trySend(o.answer(l, controlstore.StatusResponse{Detail: errPanicked.Error()}))
			o.s.log.Error("status request panic recovered", append([]any{catalog.KeyServerID, string(l.sender)}, faultlog.Attrs(f)...)...)
		})
		o.s.awaitElection(o.s.ctx)
		var req controlstore.StatusRequest
		var resp controlstore.StatusResponse
		if err := frame.Unmarshal(l.payload, &req); err != nil {
			resp.Detail = err.Error()
		} else if err := o.refuses(l.sender, req.Kind); err != nil {
			resp.Detail = err.Error()
		} else {
			resp = o.s.Answer(o.s.ctx, controlstore.PeerIdentity{Role: controlstore.RoleReplica, ServerID: l.sender}, req)
		}
		ctx, cancel := o.patient(o.s.releasing)
		defer cancel()
		_ = o.send(ctx, o.answer(l, resp))
	})
}

// refuses returns why this replica serves no status request of kind from the
// replica id. A replica that is no member yet becomes one by its own report,
// unless it was removed.
func (o *office) refuses(id controlstore.ServerID, kind string) error {
	if err := id.Validate(); err != nil {
		return err
	}
	var err error
	o.s.machine.View(func(v controlstore.View) {
		if kind != controlstore.StatusReplica || v.Revoked(id) {
			err = v.RefusesPeer(controlstore.PeerIdentity{Role: controlstore.RoleReplica, ServerID: id})
		}
	})
	return err
}

// answer returns the letter that answers the status request l, under the key
// of the request.
func (o *office) answer(l opened, resp controlstore.StatusResponse) outgoing {
	payload, err := json.Marshal(resp)
	if err != nil {
		// A payload of the status handler that is no JSON.
		o.s.log.Error("encode the answer to a status request", slog.String(catalog.KeyError, err.Error()))
		payload = []byte(`{"accepted":false,"detail":"the answer does not encode"}`)
	}
	return outgoing{to: l.from, key: l.key, envelope: envelope{Type: letterAnswer, ID: l.ID}, payload: payload}
}
