// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package ai

import (
	"errors"

	"github.com/ravindu-rev/ruralz/internal/ai/dialect"
	"github.com/ravindu-rev/ruralz/internal/gateway/stream"
	"github.com/ravindu-rev/ruralz/internal/problem"
)

// parser reads the frames of an answer, and says what the client gets for each: a
// dialect.Reader for a native surface, and a dialect.Translator for the façade. It
// lets go of a frame once that is read, for the memory of the frame goes back with
// the last event that refers to it, and a stream may wait for minutes for the next.
type parser interface {
	// read reads the next frame, and close ends the answer behind the last one.
	read(frame []byte, m dialect.Memory) ([]*dialect.Event, error)
	close(m dialect.Memory) ([]*dialect.Event, error)
	// again reads what a Policy has made of the event at hand.
	again(data []byte, maxFrame int, m dialect.Memory) ([]*dialect.Event, error)
	// outcome is what the provider has said so far, and complete whether an answer
	// that ends now is a whole one.
	outcome() *dialect.Outcome
	complete() bool
	// kept is what the parser holds between two frames.
	kept() int64
	// sent says that the client has got e, and problem is the frame that ends the
	// stream with an error behind it, nil where none can.
	sent(e *dialect.Event)
	problem(p problem.Problem) []byte
}

// native reads an answer that the client gets in the format of the provider.
type native struct{ r *dialect.Reader }

// newNative returns the parser of a native answer in the format f, whose body is
// framed as framing says.
func newNative(f dialect.Format, framing dialect.Framing, o dialect.AnswerOptions) native {
	return native{r: dialect.NewReader(f, framing, o)}
}

func (n native) read(frame []byte, m dialect.Memory) ([]*dialect.Event, error) {
	e, err := n.r.ReadWith(frame, m)
	if err != nil {
		return nil, err
	}
	return []*dialect.Event{e}, nil
}

func (native) close(dialect.Memory) ([]*dialect.Event, error) { return nil, nil }

func (n native) again(data []byte, maxFrame int, m dialect.Memory) ([]*dialect.Event, error) {
	return n.r.AgainWith(data, maxFrame, m)
}

func (n native) outcome() *dialect.Outcome        { return &n.r.Outcome }
func (n native) complete() bool                   { return n.r.Complete() }
func (n native) kept() int64                      { return n.r.Kept() }
func (n native) sent(e *dialect.Event)            { n.r.Sent(e) }
func (n native) problem(p problem.Problem) []byte { return n.r.Problem(p) }

// facade reads an answer that the client gets as OpenAI would give it.
type facade struct{ t *dialect.Translator }

func (f facade) read(frame []byte, m dialect.Memory) ([]*dialect.Event, error) {
	return f.t.ReadWith(frame, m)
}

func (f facade) close(m dialect.Memory) ([]*dialect.Event, error) { return f.t.CloseWith(m) }

func (f facade) again(data []byte, maxFrame int, m dialect.Memory) ([]*dialect.Event, error) {
	return f.t.AgainWith(data, maxFrame, m)
}

func (f facade) outcome() *dialect.Outcome        { return f.t.Outcome() }
func (f facade) complete() bool                   { return f.t.Outcome().Complete() }
func (f facade) kept() int64                      { return f.t.Kept() }
func (f facade) problem(p problem.Problem) []byte { return f.t.Problem(p) }

// The events of Chat Completions have no numbers.
func (facade) sent(*dialect.Event) {}

// given reads the events of a stream that the client gets as they are: every
// Policy has read them, and one may have made something of them that the API does
// not know, which is the client's to read then.
type given struct{ native }

func (g given) read(frame []byte, m dialect.Memory) ([]*dialect.Event, error) {
	events, err := g.native.read(frame, m)
	if errors.Is(err, dialect.ErrMalformed) {
		return []*dialect.Event{nil}, nil
	}
	return events, err
}

func (given) complete() bool { return true }

// splitter finds the frames of a stream, for a flow and for a stream.Half. A
// dialect.Splitter remembers how far it has looked for the end of a frame, and a
// Half starts with fewer bytes than the flow had: it gets no answer until it has
// all of them.
type splitter struct {
	s      *dialect.Splitter
	looked int
}

// Split implements stream.Splitter.
func (s *splitter) Split(data []byte, eof bool) (stream.Cut, error) {
	if len(data) < s.looked {
		return stream.Cut{Least: s.looked}, nil
	}
	n, least, err := s.s.Split(data, eof)
	if s.looked = len(data); n > 0 {
		s.looked = 0
	}
	return stream.Cut{N: n, Least: least}, err
}
