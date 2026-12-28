// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package modelcall

import (
	"bytes"
	"cmp"
	"context"
	"errors"
	"iter"
	"slices"

	"github.com/ravindu-rev/ruralz/internal/ai/dialect"
	"github.com/ravindu-rev/ruralz/internal/filter"
	"github.com/ravindu-rev/ruralz/internal/jsonval"
)

// Texts are all inline text of a request, of an event or of an answer, for one
// Policy to go through and to change. The changes are its own until Apply makes
// them, all at once: then every later Policy, the decoder's values and the attempt
// see them, and before that, or when Apply fails, nobody does.
type Texts struct {
	// source yields the texts in t, one after the other, each with its number.
	source func(t *Text, yield func(*Text) bool)
	// change puts the changes, which are in the order of the texts, into the body.
	change func(ctx context.Context, x filter.Exchange, changes []change) error

	changes []change
	// buffer is storage for what a text with escape sequences reads as.
	buffer []byte
}

// change gives the text with the number at other content.
type change struct {
	at   int
	with []byte
}

// All yields the texts in the order in which the body has them. The Text is the
// same value each time, with another content.
func (s *Texts) All() iter.Seq[*Text] {
	return func(yield func(*Text) bool) { s.source(&Text{texts: s}, yield) }
}

// Changed reports whether a text was given other content.
func (s *Texts) Changed() bool { return len(s.changes) > 0 }

// Apply puts the changes into the message, the event or the answer that the texts
// are of, and does nothing where there are none. It is the last thing that a
// Policy does with the Texts, in the call that they were made for.
//
// It fails with filter.ErrBudget where the budget has no room for the new body,
// and with an error that matches jsonval.ErrTooLarge or filter.ErrTooLarge where
// that would be too large, and nothing has changed then
// (docs/architecture/06-ai-llm-gateway.md "Memory of AI traffic").
func (s *Texts) Apply(ctx context.Context, x filter.Exchange) error {
	if len(s.changes) == 0 {
		return nil
	}
	// The last change of a text counts.
	slices.SortStableFunc(s.changes, func(a, b change) int { return cmp.Compare(a.at, b.at) })
	changes := s.changes[:0]
	for i, c := range s.changes {
		if i+1 == len(s.changes) || s.changes[i+1].at != c.at {
			changes = append(changes, c)
		}
	}
	s.changes = nil
	return s.change(ctx, x, changes)
}

// Text is one text of a body: a string that the model reads or has written, or a
// piece of one. It is valid until Texts.All goes on to the next.
type Text struct {
	// Kind says what the text is part of, Role who speaks there, and Type what the
	// API calls that part.
	Kind dialect.Kind
	Role dialect.Role
	Type string
	// Name marks the name of something: of a tool, or of a member inside of its
	// arguments or its result.
	Name bool
	// JSON marks a text that is a JSON text of its own, such as the arguments of a
	// tool call that the API gives in a string. Outside of its strings only what
	// keeps it one may change: dialect.RedactJSON sees to that in a whole text, and
	// a dialect.Arguments for each run in the pieces of one. Inside of them, what a
	// reader sees may be an escape sequence.
	JSON bool
	// Repeat marks a text that the same stream has given before, and Echo one that
	// the answer gives back of its request, which no model wrote.
	Repeat, Echo bool

	// Run names a text that arrives over many events, and is zero for any other.
	// Piece marks a piece of one, as onChunk has it, and Last the last piece, behind
	// which nothing of the text follows: whoever holds back the end of a run gives
	// it out there, by a Set. A run whose last piece has gone by before that was
	// known has one more, which is empty. A text that is no piece is whole.
	Run         dialect.Run
	Piece, Last bool

	texts *Texts
	at    int
	// content and index are where the text stands. Where content is nil it is all
	// in bytes.
	content *dialect.Content
	index   int
	bytes   []byte
	read    bool
}

// reset makes t the text i of content with the number at.
func (t *Text) reset(content *dialect.Content, i, at int) {
	c := &content.Texts[i]
	p := &content.Parts[c.Part]
	*t = Text{
		Kind: p.Kind, Role: p.Role, Type: p.Type,
		Name: c.Form == dialect.FormName || c.Span == p.Name, JSON: c.Form == dialect.FormJSON || c.Form == dialect.FormPartial,
		Repeat: p.Repeat, Echo: p.Echo, Last: true,
		texts: t.texts, at: at, content: content, index: i,
	}
}

// is makes t a text that reads as b.
func (t *Text) is(b []byte) { t.bytes, t.read = b, true }

// Bytes returns what the text reads as, whatever t.Set has made of it. Nobody
// changes it, and it is valid as long as t.
func (t *Text) Bytes() []byte {
	if !t.read {
		c := t.content.Texts[t.index]
		b := t.content.TextBytes(t.texts.buffer, c)
		if c.Escaped {
			t.texts.buffer = b[:0]
		}
		t.is(b)
	}
	return t.bytes
}

// Set gives the text other content, in UTF-8, which Texts.Apply puts there as it
// is: see JSON. An empty one leaves an empty text. It is not copied, so the caller
// leaves it alone until the request, the event or the answer is over.
func (t *Text) Set(with []byte) {
	s := t.texts
	if n := len(s.changes); n > 0 && s.changes[n-1].at == t.at {
		s.changes = s.changes[:n-1]
	}
	if !bytes.Equal(with, t.Bytes()) {
		s.changes = append(s.changes, change{t.at, with})
	}
}

// Field returns the path of the text in its body, such as
// messages[2].content[0].text: names of the API and positions only, never a value.
// It is "" for a text of a stream that the Node holds, and for one that no event
// has. It reads the body up to there, so a caller asks for the one text that it
// reports.
func (t *Text) Field() string {
	if t.content == nil {
		return ""
	}
	return t.content.Field(t.content.Texts[t.index].Span)
}

// Budget is what memory is reserved from: limits.maxBufferedBytes, through the
// account of a request, as filter.Exchange has it.
type Budget interface {
	Reserve(n int64) error
	Release(n int64)
}

// Within runs work, which reads n bytes, with a bound of the memory that it may
// take beside them. The bound is reserved from b before it starts, and when it is
// done all of it is given back but what work says it keeps. The first bound is
// eight times n and 64 KiB, which nearly every body needs less than. Work that
// needs more, an error that matches jsonval.ErrTooLarge, runs again with most,
// what the Node allows for it (docs/architecture/06-ai-llm-gateway.md "Memory of
// AI traffic").
func Within(b Budget, n, most int64, work func(bound int64) (kept int64, err error)) error {
	for bound := min(8*n+64<<10, most); ; bound = most {
		if err := b.Reserve(bound); err != nil {
			return err
		}
		kept, err := work(bound)
		if err != nil {
			kept = 0
		}
		b.Release(bound - kept)
		if bound >= most || !errors.Is(err, jsonval.ErrTooLarge) {
			return err
		}
	}
}

// changeBound is what it may take to change texts of a body of n bytes, the new
// body included.
func changeBound(n int) int64 { return 4*int64(n) + 64<<10 }

// changing runs work, which changes texts of a body of n bytes, with the memory
// for it reserved from b while it runs.
func changing(b Budget, n int, work func(most int64) error) error {
	most := changeBound(n)
	if err := b.Reserve(most); err != nil {
		return err
	}
	defer b.Release(most)
	return work(most)
}
