// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package ai

import (
	"bytes"
	"context"
	"errors"
	"io"
	"time"

	"github.com/ravindu-rev/ruralz/internal/ai/dialect"
	"github.com/ravindu-rev/ruralz/internal/ai/estimate"
	"github.com/ravindu-rev/ruralz/internal/clock"
	"github.com/ravindu-rev/ruralz/internal/errcode"
	"github.com/ravindu-rev/ruralz/internal/gateway/body"
	"github.com/ravindu-rev/ruralz/internal/gateway/stream"
	"github.com/ravindu-rev/ruralz/internal/jsonval"
)

const (
	// minBuffer is the size of the first buffer that a flow reads into, and more
	// than the head of nearly every stream needs.
	minBuffer = 4 << 10
	// maxHeld is how much of a stream the Node holds back while it waits for the
	// first content event (docs/architecture/06-ai-llm-gateway.md "Streaming").
	maxHeld = 64 << 10
	// fewEvents is the longest list of events that a flow keeps for the next ones.
	fewEvents = 16
)

// event is what the client gets for a frame or a part of one.
type event struct {
	// e is nil for a frame that nothing has to be read from any more (given).
	e    *dialect.Event
	data []byte
	// cost is the memory that both take, and the frame of the provider where they
	// are a part of it.
	cost int64
}

// message reports whether the event is one for a Policy: a comment that keeps the
// connection open, or the end of a JSON array, is a frame of the provider and none.
func (ev *event) message() bool { return ev.e == nil || len(ev.e.Body) > 0 || ev.e.Name() != "" }

// flow reads the answer of a provider event by event. Until the response goes to
// the client it reads on its own, into memory of the account of the call, with
// fill. Its Source then goes on with next, through the client's side of the stream,
// which reserves what the rest takes.
type flow struct {
	clock  clock.Clock
	memory *body.Account
	// raw is the body of the answer, frames finds its frames, and read reads them.
	raw    io.Reader
	frames splitter
	read   parser
	// guard counts the output, and is nil where nothing caps it.
	guard *estimate.Guard
	// longest is limits.maxChunkBytes.
	longest int64

	// buffer holds what fill has read, from at on the bytes of no frame yet, and
	// failed is what ended its reads.
	buffer []byte
	at     int
	failed error

	// pending are the events that the client gets next, behind the first gone ones,
	// which it has got, and waits is how many bytes they have for it. over is what
	// follows them: nil as long as the provider goes on, io.EOF behind a whole answer,
	// and else why there is no more of it.
	pending []event
	gone    int
	waits   int64
	over    error
	// failure is what the provider says has failed, when over says that it did.
	failure *dialect.Failure
	// first is when the first content event came, and pace takes the time of each
	// frame with one, unless nobody measures them. began takes the time of the first
	// one, if the answer was committed without any.
	first       time.Time
	pace, began func(now time.Time)

	// cost is the memory of the events that the client has not got, names that of what
	// the parser has of the request: the IDs that it compares with those of the answer
	// (run.names), and the echo. charged is what the account holds of both, of the list of
	// the events, of the buffer and of the parser.
	cost, names, charged int64
}

// errProvider reports an answer that says that the provider has failed.
var errProvider = errors.New("ai: the provider reports an error in its answer")

// errCut reports an answer that ends before the provider has said how.
var errCut = errors.New("ai: the answer of the provider breaks off")

// held is the memory that the flow takes between two frames.
func (f *flow) held() int64 {
	n := jsonval.AllocSize(int64(cap(f.buffer)), false) + jsonval.ListSize[event](cap(f.pending)) + f.read.kept() + f.cost + f.names
	if f.guard != nil {
		n += f.guard.Kept()
	}
	return n
}

// reserve has the account hold n bytes more, as a dialect.Memory.
func (f *flow) reserve(n int64) error {
	if err := f.memory.Reserve(n); err != nil {
		return err
	}
	f.charged += n
	return nil
}

// give gives back what the account holds beyond n bytes.
func (f *flow) give(n int64) {
	if n < f.charged {
		f.memory.Release(f.charged - n)
		f.charged = n
	}
}

// settle has the account hold what the flow takes, and no more.
func (f *flow) settle() error {
	n := f.held()
	if f.give(n); n > f.charged {
		return f.reserve(n - f.charged)
	}
	return nil
}

// end ends the flow with err, unless something has.
func (f *flow) end(err error) {
	if f.over == nil {
		f.over = err
	}
}

// fill reads the next frame into memory of its own, or the end of the answer.
func (f *flow) fill() {
	if err := f.frame(); err != nil {
		f.end(err)
	}
	if err := f.settle(); err != nil {
		f.end(err)
	}
}

// frame is fill without the reckoning.
func (f *flow) frame() error {
	for f.over == nil {
		if data := f.buffer[f.at:]; len(data) > 0 {
			cut, err := f.frames.Split(data, errors.Is(f.failed, io.EOF))
			if err != nil {
				return err
			}
			if cut.N > 0 {
				f.at += cut.N
				if err := f.reserve(jsonval.AllocSize(int64(cut.N), false)); err != nil {
					return err
				}
				f.take(bytes.Clone(data[:cut.N]), f.reserve, true)
				return nil
			}
		}
		switch {
		case f.failed == nil:
			if err := f.more(); err != nil {
				return err
			}
		case errors.Is(f.failed, io.EOF) && f.at == len(f.buffer):
			f.close(f.reserve)
		case errors.Is(f.failed, io.EOF):
			return errCut
		default:
			return f.failed
		}
	}
	return nil
}

// more reads on behind the bytes of the buffer, and makes room where it is full.
func (f *flow) more() error {
	rest := copy(f.buffer, f.buffer[f.at:])
	f.buffer, f.at = f.buffer[:rest], 0
	if rest == cap(f.buffer) {
		room := min(max(2*int64(rest), minBuffer), f.longest)
		if room == int64(rest) {
			return dialect.ErrFrameTooLarge
		}
		if err := f.reserve(jsonval.AllocSize(room, false)); err != nil {
			return err
		}
		f.buffer = append(make([]byte, 0, room), f.buffer...)
		f.give(f.charged - jsonval.AllocSize(int64(rest), false))
	}
	n, err := f.raw.Read(f.buffer[rest:cap(f.buffer)])
	f.buffer, f.failed = f.buffer[:rest+n], err
	return nil
}

// Read implements io.Reader for a stream.Half: it gives out what fill has read too
// much, and then the rest of the body.
func (f *flow) Read(b []byte) (int, error) {
	if f.at < len(f.buffer) {
		n := copy(b, f.buffer[f.at:])
		f.at += n
		return n, nil
	}
	if f.buffer != nil {
		f.buffer, f.at = nil, 0
		f.give(f.held())
	}
	if f.failed != nil {
		return 0, f.failed
	}
	return f.raw.Read(b)
}

// next is fill through h.
func (f *flow) next(ctx context.Context, h *stream.Half) {
	var work int64
	memory := func(n int64) error {
		work += n
		return h.Work(ctx, work)
	}
	switch p, err := h.Scan(ctx, f, &f.frames); {
	case err == nil:
		f.take(p.Data, memory, false)
	case errors.Is(err, io.EOF):
		f.close(memory)
	case errors.Is(err, io.ErrUnexpectedEOF):
		f.end(errCut)
	default:
		f.end(err)
	}
	if err := f.keep(ctx, h); err != nil {
		f.end(err)
	}
}

// keep has h reserve what the flow holds, but for what the account still does.
func (f *flow) keep(ctx context.Context, h *stream.Half) error {
	n := f.held()
	f.give(n)
	return h.Keep(ctx, n-f.charged)
}

// take reads a frame, whose memory is the event's when own is set.
func (f *flow) take(frame []byte, m dialect.Memory, own bool) {
	events, err := f.read.read(frame, m)
	f.add(events, frame, own, m)
	if err != nil {
		f.end(err)
	}
}

// close ends the answer behind its last frame.
func (f *flow) close(m dialect.Memory) {
	events, err := f.read.close(m)
	f.add(events, nil, false, m)
	switch {
	case err != nil:
		f.end(err)
	case f.read.complete():
		f.end(io.EOF)
	default:
		f.end(errCut)
	}
}

// add puts what the client gets for a frame behind the pending events, in a list that
// m reserves. Nothing of one that takes the output over its cap goes out, nor of what
// the provider says of a failure, for the client gets that from the Node.
func (f *flow) add(events []*dialect.Event, frame []byte, own bool, m dialect.Memory) {
	for _, e := range events {
		if err := f.count(e, m); err != nil {
			f.end(err)
			return
		}
	}
	if err := f.room(len(events), m); err != nil {
		f.end(err)
		return
	}
	content := false
	for _, e := range events {
		ev := event{e: e, data: frame}
		if e != nil {
			switch {
			case e.Failure != nil:
				f.failure = e.Failure
				f.end(errProvider)
				return
			case e.Commits && !content:
				content = true
				f.content()
			}
			if e.Hidden {
				continue
			}
			var err error
			if ev.data, err = e.Bytes(); err != nil {
				f.end(err)
				return
			}
			ev.cost = e.Cost()
		}
		if !same(ev.data, frame) {
			ev.cost += jsonval.AllocSize(int64(cap(ev.data)), false)
		}
		if own {
			// The first event of a frame refers to it, and no other does.
			ev.cost, own = ev.cost+jsonval.AllocSize(int64(len(frame)), false), false
		}
		f.pending = append(f.pending, ev)
		f.cost += ev.cost
		f.waits += int64(len(ev.data))
	}
}

// room makes room for n events more in the list of the pending ones, which m reserves.
// The old list is there until the new one has what is in it.
func (f *flow) room(n int, m dialect.Memory) error {
	if len(f.pending)+n <= cap(f.pending) {
		return nil
	}
	room := max(2*cap(f.pending), len(f.pending)+n)
	if err := m(jsonval.ListSize[event](room)); err != nil {
		return err
	}
	f.pending, f.gone = append(make([]event, 0, room), f.pending[f.gone:]...), 0
	return nil
}

// content notes a frame of the provider with a content event, however many events the
// client gets for it.
func (f *flow) content() {
	if f.pace == nil && !f.first.IsZero() {
		return
	}
	now := f.clock.Now()
	if f.first.IsZero() {
		if f.first = now; f.began != nil {
			f.began(now)
		}
	}
	if f.pace != nil {
		f.pace(now)
	}
}

// same reports whether a are bytes of b from its start on.
func same(a, b []byte) bool { return len(a) == 0 || len(b) > 0 && &a[0] == &b[0] }

// count has the guard count what the model wrote in e, with memory that m reserves
// (docs/architecture/06-ai-llm-gateway.md "Streaming guard").
func (f *flow) count(e *dialect.Event, m dialect.Memory) error {
	if f.guard == nil || e == nil {
		return nil
	}
	for text, end := range e.Output() {
		if n := f.guard.Room(len(text)); n > 0 {
			if err := m(n); err != nil {
				return err
			}
		}
		err := f.guard.Text(text)
		if err == nil && end {
			err = f.guard.Break()
		}
		if err != nil {
			return errcode.Wrap(codeOutput, err)
		}
	}
	return nil
}

// wait reports whether there are events that the client has not got.
func (f *flow) wait() bool { return f.gone < len(f.pending) }

// pop takes the first pending event off. Its memory counts until let gives it back.
func (f *flow) pop() event {
	ev := f.pending[f.gone]
	f.pending[f.gone] = event{}
	f.waits -= int64(len(ev.data))
	if f.gone++; !f.wait() {
		if f.pending, f.gone = f.pending[:0], 0; cap(f.pending) > fewEvents {
			f.pending = nil
		}
	}
	return ev
}

// let lets go of ev, an event that the client has got.
func (f *flow) let(ev *event) {
	f.cost -= ev.cost
	*ev = event{}
}

// clear lets go of all that the flow holds.
func (f *flow) clear() {
	f.read, f.pending, f.buffer, f.guard = nil, nil, nil, nil
	f.gone, f.waits, f.cost, f.names = 0, 0, 0, 0
}
