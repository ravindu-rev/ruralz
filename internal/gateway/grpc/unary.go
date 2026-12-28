// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package grpc

import (
	"bytes"
	"context"
	"errors"
	"io"

	"github.com/ravindu-rev/ruralz/internal/gateway/body"
	"github.com/ravindu-rev/ruralz/internal/gateway/grpc/protocol"
	"github.com/ravindu-rev/ruralz/internal/gateway/snapshot"
	"github.com/ravindu-rev/ruralz/internal/phase"
)

// unary serves a call with one message each way: both are bodies, so every Phase
// of a request runs on it, and an attempt may follow a failed one as long as the
// client has no answer.
func (v *served) unary(ctx context.Context) {
	v.c.Unary(v.forms())
	if !v.begin(ctx) || !v.gate(ctx) || !v.phase(ctx, phase.OnRequestBody) || !v.sends(ctx) || !v.phase(ctx, phase.OnRoute) {
		return
	}
	u, err := v.s.forward.Forward(ctx, v.c.Outbound())
	if err != nil {
		v.fail(ctx, err)
		return
	}
	v.respond(ctx, u)
}

// forms returns the forms of the messages of a unary call.
func (v *served) forms() snapshot.Forms {
	f := snapshot.Forms{Text: v.json()}
	if v.m != nil {
		f.Request, f.Reply = v.m.request, v.m.reply
	}
	return f
}

// gate makes the message of the call the body of the request and reports whether
// the call goes on.
func (v *served) gate(ctx context.Context) bool {
	done := v.reading(ctx)
	m, release := v.message()
	refused, ok := v.c.GateMessage(ctx, m)
	done()
	release()
	if refused != nil {
		v.end(ctx, refused)
	}
	return ok && refused == nil
}

// message returns the request message of a unary call. release gives back what it
// is decompressed with, once it was read.
func (v *served) message() (m *snapshot.Message, release func()) {
	m, release = &snapshot.Message{Forms: v.forms()}, func() {}
	if v.s.rules != nil {
		m.Transcoded = &reversed{s: v.s, get: v.t.call.Get, form: v.m.reply}
	}
	switch c := v.t.call; {
	case c.Protocol != protocol.ConnectUnary:
		e := v.incoming()
		if enveloped(m, &e); e.zipped {
			release = v.inflates(m, e.release)
		}
		return m, release
	case c.Get:
		m.Body, m.Length = bytes.NewReader(v.t.message), int64(len(v.t.message))
	default:
		m.Body, m.Length = v.r.Body, v.r.ContentLength
	}
	if v.t.gzip {
		z := &inflated{body: source{r: m.Body}, lib: v.s.lib}
		m.Body, m.Length = z, -1
		release = v.inflates(m, z.release)
	}
	return m, release
}

// inflates charges what the message m is decompressed with to the buffer budget, for as
// long as it is read. A message that the budget has no room for cannot be read. It
// returns what gives that back, after release.
func (v *served) inflates(m *snapshot.Message, release func()) func() {
	held := new(body.Account)
	held.Bind(v.s.lib.budget, body.Gate, 0)
	if err := held.Reserve(inflating); err != nil {
		m.Body = failed{err}
	}
	return func() {
		release()
		held.ReleaseAll()
	}
}

// incoming returns the messages that the client of an enveloped call sends.
func (v *served) incoming() envelopes {
	var r io.Reader = v.r.Body
	if v.t.call.Text {
		r = newTextReader(r)
	}
	return envelopes{body: source{r: r}, lib: v.s.lib, gzip: v.t.gzip}
}

// enveloped sets the content of m to the one message that e holds. What keeps it
// from being read is for the gate to find, which knows why the time of a request
// was over.
func enveloped(m *snapshot.Message, e *envelopes) {
	size, err := e.next()
	switch {
	case errors.Is(err, io.EOF):
		err = errNoMessage()
	case err == nil && size == 0:
		// Its end has to be read too.
		size = -1
	}
	m.Body, m.Length = only{e}, size
	if err != nil {
		m.Body, m.Length = failed{err}, -1
	}
}

// errNoMessage is the fault of a call without the message that its method takes.
func errNoMessage() error { return unserved("the method takes one message, and the call has none") }
