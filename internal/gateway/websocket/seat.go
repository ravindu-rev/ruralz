// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package websocket

import (
	"container/list"
	"context"
	"fmt"
	"io"
	"sync"

	"github.com/ravindu-rev/ruralz/internal/errcode"
	"github.com/ravindu-rev/ruralz/internal/filter"
	"github.com/ravindu-rev/ruralz/internal/gateway/stream"
)

// seat is the place of one session on a shared connection. It is taken before the
// session begins, as the Body of the 101 of its leg, and Close gives it back.
//
// The session's reader of the client writes to it as to a hop: one message at a
// time, whose envelope waits for its turn on the connection, so a slow Upstream
// pushes back on every client. What comes for the client waits in the inbox, which
// deliver empties.
type seat struct {
	c *shared
	// rise has the place given back once.
	rise sync.Once
	// id names the session in its envelopes. It and what follows up to count is
	// set before the session begins.
	id      string
	session *Session
	chunks  *stream.Stream
	in      *inbox
	// count is how many messages came for the client and were not dropped.
	count int64

	// What goes to the Upstream is guarded by the mutex of the connection.

	// queued is the place in the queue for a turn, nil without one.
	queued *list.Element
	// open is the open envelope until its turn, all of its memory reserved, and
	// known is set from then on.
	open  []byte
	known bool
	// data is a message, of text or not, that waits for its turn.
	data        []byte
	text, waits bool
	// bye is what the close envelope says, the last one of the session.
	bye Close
	// over is set once the session has nothing more to send but that, and gone is
	// closed then.
	over bool
	gone chan struct{}
	// sent has an element once the message went out that Write waits for.
	sent chan struct{}
}

// errEnvelopeLimit is a message whose envelope is longer than any may be.
var errEnvelopeLimit = fmt.Errorf("websocket: a message whose envelope is over the limit: %w", filter.ErrTooLarge)

// Read implements io.Reader: a place has no bytes of its own.
func (*seat) Read([]byte) (int, error) { return 0, io.EOF }

// Close implements io.Closer: it gives the place back.
func (p *seat) Close() error {
	p.rise.Do(p.c.rise)
	return nil
}

// begin has the session s go over the place. Its open envelope, of which every byte
// of memory is reserved in chunks, waits for its turn from here on, before everything
// else of the session. On a connection that is lost the session ends with that.
func (p *seat) begin(s *Session, chunks *stream.Stream, open []byte) {
	c := p.c
	p.session, p.chunks, p.in = s, chunks, newInbox(c.max, chunks, s.gate)
	s.slow, s.decided = codeSlow, p.leave
	if failed := p.enter(open); failed.Status != 0 {
		p.in.finish(failed)
	}
}

// enter has the Upstream learn of the session with the envelope open. It returns how
// the session ends on a connection that is lost.
func (p *seat) enter(open []byte) (failed End) {
	c := p.c
	c.mu.Lock()
	defer c.mu.Unlock()
	p.open = open
	if c.failed.Status == 0 {
		c.seats[p.id] = p
		if c.line(p) {
			return End{}
		}
	}
	c.mute(p)
	if c.failed.Status != 0 {
		return c.failed
	}
	return Both(CodeInternal, codeUpstream)
}

// Write implements sink: it has b wait for its turn as an envelope of the session,
// and returns once that went out, or never does.
func (p *seat) Write(ctx context.Context, text bool, b []byte) error {
	if p.c.overLimit(text, b) {
		return errcode.Wrap(stream.CodeTooLarge, errEnvelopeLimit)
	}
	if !p.post(text, b) {
		return errClosing
	}
	select {
	case <-p.sent:
		return nil
	case <-p.gone:
		return errClosing
	case <-ctx.Done():
		return context.Cause(ctx)
	}
}

// post has b wait for its turn, and reports false once nothing of the session goes
// out any more.
func (p *seat) post(text bool, b []byte) bool {
	c := p.c
	c.mu.Lock()
	defer c.mu.Unlock()
	if p.over {
		return false
	}
	p.data, p.text, p.waits = b, text, true
	if !c.line(p) {
		c.mute(p)
		return false
	}
	return true
}

// endOf implements sink. How the connection ends reaches the session through its
// inbox.
func (*seat) endOf(err error) End { return streamEnd(err) }

// sentOff ends the use of n bytes of memory that an envelope of kind k took, which
// went out or never does.
func (p *seat) sentOff(k kind, n int) {
	switch k {
	case kindOpen:
		p.chunks.Release(n)
		p.chunks.Return(n)
	case kindMessage:
		p.chunks.Return(n)
		p.sent <- struct{}{}
	case kindClose:
	}
}

// deliver is the Task that writes to the client what comes for it.
func (p *seat) deliver(ctx context.Context) End {
	out := p.chunks.Half(stream.ToClient)
	for {
		m, end := p.in.next(ctx)
		if m == nil {
			return end
		}
		p.count++
		end, more := pass(ctx, out, m.text, m.data, p.session.client)
		out.Done()
		p.in.done()
		if !more {
			return end
		}
	}
}

// leave ends the session's use of the place once its loop decided on e. What waits for
// the client goes first, so that none of it follows once the Upstream heard of the end.
// An Upstream that knows of the session gets a close envelope, unless it ended the
// session itself or the connection is lost.
func (p *seat) leave(e End) {
	p.in.clear()
	p.quit(e.envelope())
}

// quit has bye be the last that the Upstream hears of the session, if it heard of it
// and not that it is over.
func (p *seat) quit(bye Close) {
	c := p.c
	c.mu.Lock()
	defer c.mu.Unlock()
	owed := p.known && !p.over
	c.mute(p)
	if owed {
		p.bye = bye
		c.line(p)
	}
}

// envelope returns what the close envelope says of a session that ended with e: what
// is recorded, with the RZ code for a reason where the Node ended it, or else the
// reason that the client gave (docs/architecture/07-multi-protocol.md "Envelope
// format").
func (e End) envelope() Close {
	c := Close{Code: e.Status, Reason: e.Code}
	switch {
	case c.Reason != "":
	case e.cause != "":
		c.Reason = e.cause
	case e.Upstream.Code == e.Status:
		c.Reason = e.Upstream.Reason
	}
	return c
}

// leaveOut ends what goes to the Upstream of the session p.
func (c *shared) leaveOut(p *seat) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.mute(p)
}

// mute ends what goes to the Upstream of the session p, and the Upstream cannot name
// it any more. An envelope on its way out still goes there whole, and what waits lets
// go of its memory before the bytes go back. The caller holds mu.
func (c *shared) mute(p *seat) {
	if p.over {
		return
	}
	p.over = true
	delete(c.seats, p.id)
	c.unline(p)
	n := sizeOf(p.open)
	p.open, p.data, p.waits = nil, nil, false
	if n > 0 {
		p.chunks.Release(n)
	}
	close(p.gone)
}
