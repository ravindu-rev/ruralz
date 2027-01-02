// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package modelcall

import (
	"bytes"
	"cmp"
	"context"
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

	// budget is what the list of the changes is reserved from.
	budget  Budget
	changes []change
	// err is why a change is not in the list: it had no room in the budget.
	err error
	// buffer is storage for what a text with escape sequences reads as.
	buffer []byte
	// asked says that they are those of a request, of which a text may stand in several
	// parts of a message (Text.Parts), and signed that the API is one that signs its
	// reasoning (Text.Signed).
	asked, signed bool
}

// change gives the text with the number at other content. With alone that is a string of
// a text, and the other strings of the text stay as they are.
type change struct {
	at    int
	with  []byte
	alone bool
}

// The sizes of a change and of a dialect.Rewrite, in bytes.
const (
	changeSize  = 40
	rewriteSize = 32
)

// listed returns what a list of n changes takes, and rewriting that of n rewrites.
func listed(n int) int64    { return jsonval.AllocSize(int64(n)*changeSize, true) }
func rewriting(n int) int64 { return jsonval.AllocSize(int64(n)*rewriteSize, true) }

// add puts c at the end of the changes.
func (s *Texts) add(c change) {
	if n := len(s.changes); n == cap(s.changes) {
		room := max(2*n, 8)
		if err := s.budget.Reserve(listed(room)); err != nil {
			s.err = err
			return
		}
		s.changes = append(make([]change, 0, room), s.changes...)
		s.budget.Release(listed(n))
	}
	s.changes = append(s.changes, c)
}

// read returns what the text reads as, one with escape sequences in the buffer of s.
func (s *Texts) read(content *dialect.Content, t dialect.Text) []byte {
	if !t.Escaped {
		return content.TextBytes(nil, t)
	}
	buf := s.buffer
	// The next buffer takes the place of this one: they are never both there.
	s.buffer = nil
	b := content.TextBytes(buf, t)
	s.buffer = b[:0]
	return b
}

// join returns what the pieces read as that make one text with the text i of content,
// in the buffer of s.
func (s *Texts) join(content *dialect.Content, i int) []byte {
	buf := s.buffer
	s.buffer = nil
	b := joined(buf, content, i)
	s.buffer = b[:0]
	return b
}

// bufferSize returns what the buffer of Texts takes for a text with escape
// sequences, or in pieces, that n bytes write (longest).
func bufferSize(n int) int64 { return jsonval.AllocSize(int64(n), false) }

// All yields the texts in the order in which the body has them. The Text is the
// same value each time, with another content.
func (s *Texts) All() iter.Seq[*Text] {
	return func(yield func(*Text) bool) { s.source(&Text{texts: s}, yield) }
}

// Changed reports whether a text was given other content.
func (s *Texts) Changed() bool { return len(s.changes) > 0 || s.err != nil }

// Drop lets go of the changes that no Apply has made, and gives back what their list
// takes. Behind Apply there is nothing to drop, so whoever changes texts defers it for
// the ways on which it gives up before that.
func (s *Texts) Drop() {
	s.budget.Release(listed(cap(s.changes)))
	s.changes, s.err = nil, nil
}

// Apply puts the changes into the message, the event or the answer that the texts
// are of, and does nothing where there are none. It is the last thing that a
// Policy does with the Texts, and with the Request or the Answer that they are of,
// in the call that they were made for.
//
// It fails with filter.ErrBudget where the budget has no room for the changes or
// for the new body, and with an error that matches jsonval.ErrTooLarge or
// filter.ErrTooLarge where that would be too large, and nothing has changed then
// (docs/architecture/06-ai-llm-gateway.md "Memory of AI traffic").
func (s *Texts) Apply(ctx context.Context, x filter.Exchange) error {
	all, err := s.changes, s.err
	s.changes, s.err, s.buffer = nil, nil, nil
	defer x.Release(listed(cap(all)))
	if err != nil || len(all) == 0 {
		return err
	}
	// The last change of a text counts.
	slices.SortStableFunc(all, func(a, b change) int { return cmp.Compare(a.at, b.at) })
	changes := all[:0]
	for i, c := range all {
		if i+1 == len(all) || all[i+1].at != c.at {
			changes = append(changes, c)
		}
	}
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
	// reader sees may be an escape sequence. So it may in a jsonPath, which has the
	// same ones and is no JSON: one is marked where it may have a backslash.
	JSON bool
	// Repeat marks a text that the same stream, or the same body, has given before,
	// and Echo one that the answer gives back of its request, which no model wrote.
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
	_, again, path := content.Place(i)
	*t = Text{
		Kind: p.Kind, Role: p.Role, Type: p.Type,
		Name:   c.Form == dialect.FormName || c.Span == p.Name,
		JSON:   c.Form == dialect.FormJSON || c.Form == dialect.FormPartial || path && c.Escaped,
		Repeat: p.Repeat || again, Echo: p.Echo, Last: true,
		texts: t.texts, at: at, content: content, index: i,
	}
}

// is makes t a text that reads as b.
func (t *Text) is(b []byte) { t.bytes, t.read = b, true }

// whole yields the texts of content, a body that is no event of a stream. One that
// the body has in pieces comes once, at the place of the first (dialect.Content.Next),
// so a Policy reads it as one text.
func whole(content *dialect.Content, t *Text, yield func(*Text) bool) {
	for i := range content.Texts {
		next, first := content.Next(i)
		if !first {
			continue
		}
		if t.reset(content, i, i); next >= 0 {
			t.is(t.texts.join(content, i))
		}
		if !yield(t) {
			return
		}
	}
}

// joined returns, in buf where that has the room, what the pieces read as that make
// one text with the text i of content.
func joined(buf []byte, content *dialect.Content, i int) []byte {
	if n := length(content, i); n > cap(buf) {
		buf = make([]byte, 0, n)
	}
	buf = buf[:0]
	for ; i >= 0; i, _ = content.Next(i) {
		// A piece with escape sequences is written where it belongs at once.
		buf = append(buf, content.TextBytes(buf[len(buf):], content.Texts[i])...)
	}
	return buf
}

// length returns how long the text i of content is in the body, with the pieces that
// make one text with it.
func length(content *dialect.Content, i int) int {
	n := 0
	for ; i >= 0; i, _ = content.Next(i) {
		n += content.Texts[i].End - content.Texts[i].Start
	}
	return n
}

// longest returns the length of the longest text of content that takes a buffer to
// read: one with escape sequences, or in pieces.
func longest(content *dialect.Content) int {
	most := 0
	for i, t := range content.Texts {
		if next, first := content.Next(i); first && (t.Escaped || next >= 0) {
			most = max(most, length(content, i))
		}
	}
	return most
}

// Bytes returns what the text reads as, whatever t.Set has made of it. Nobody
// changes it, and it is valid as long as t.
func (t *Text) Bytes() []byte {
	if !t.read {
		t.is(t.texts.read(t.content, t.content.Texts[t.index]))
	}
	return t.bytes
}

// Set gives the text other content, in UTF-8, which Texts.Apply puts there as it
// is: see JSON. An empty one leaves an empty text. It is not copied, so the caller
// leaves it alone until the request, the event or the answer is over. What it makes
// for it the caller reserves until Apply has returned: from then on what is still
// in use is reserved here.
func (t *Text) Set(with []byte) {
	s := t.texts
	if n := len(s.changes); n > 0 && s.changes[n-1].at == t.at {
		s.changes = s.changes[:n-1]
	}
	if !bytes.Equal(with, t.Bytes()) {
		s.add(change{at: t.at, with: with})
	}
}

// Signed reports whether the text is reasoning that its provider has signed. It refuses
// one that comes back to it with another text, and takes an empty one, so whoever finds
// something there empties the text and each piece of it
// (docs/architecture/06-ai-llm-gateway.md "Guardrail hooks").
func (t *Text) Signed() bool { return t.texts.signed && t.Kind == dialect.KindReasoning }

// Part is the piece of a text that one part of a message has.
type Part struct {
	// From and To bound it in Text.Bytes.
	From, To int
	// at is the position of its string in the texts of the body.
	at int
}

// InParts reports whether the text is one that stands in several parts of a message of a
// request, side by side.
func (t *Text) InParts() bool {
	if !t.texts.asked || t.Kind == dialect.KindToolCall {
		// The strings of partialArgs are pieces of one string of an argument.
		return false
	}
	next, _ := t.content.Next(t.index)
	return next >= 0
}

// Parts yields the pieces of a text that is InParts, in their order. Whoever changes such
// a text does so with SetPart: a Set may move text from one part into another.
func (t *Text) Parts() iter.Seq[Part] {
	return func(yield func(Part) bool) {
		from := 0
		for i := t.index; i >= 0; i, _ = t.content.Next(i) {
			to := from + t.content.TextLen(t.content.Texts[i])
			if !yield(Part{From: from, To: to, at: i}) {
				return
			}
			from = to
		}
	}
}

// SetPart is Set for the piece p of the text alone.
func (t *Text) SetPart(p Part, with []byte) {
	t.texts.add(change{at: p.at, with: with, alone: true})
}

// Field returns the path of the string in the body that has the byte n of the text, such
// as messages[2].content[0].text: names of the API and positions only, never a value.
// It is "" for a text of a stream that the Node holds, and for one that no event
// has. It reads the body up to there, so a caller asks for the one text that it
// reports.
func (t *Text) Field(n int) string {
	if t.content == nil {
		return ""
	}
	i := t.index
	for next, _ := t.content.Next(i); next >= 0; next, _ = t.content.Next(i) {
		if n -= t.content.TextLen(t.content.Texts[i]); n < 0 {
			break
		}
		i = next
	}
	return t.content.Field(t.content.Texts[i].Span)
}

// Budget is what memory is reserved from: limits.maxBufferedBytes, through the
// account of a request, as filter.Exchange has it.
type Budget interface {
	Reserve(n int64) error
	Release(n int64)
}

// Reserving runs work, which has m reserve from b what it is about to take, piece by
// piece and copies that are gone at its end included. When it is done all of that goes
// back but what work says it keeps, and after an error nothing stays reserved
// (docs/architecture/06-ai-llm-gateway.md "Memory of AI traffic").
func Reserving(b Budget, work func(m dialect.Memory) (kept int64, err error)) error {
	p := purse{budget: b}
	kept, err := work(p.take)
	if err != nil {
		kept = 0
	}
	if none := p.settle(kept); err == nil {
		err = none
	}
	return err
}

// purse is what some work has reserved from a budget.
type purse struct {
	budget Budget
	held   int64
}

// take reserves n bytes more, as a dialect.Memory.
func (p *purse) take(n int64) error {
	if err := p.budget.Reserve(n); err != nil {
		return err
	}
	p.held += n
	return nil
}

// settle has the purse hold n bytes, and no more.
func (p *purse) settle(n int64) error {
	if n > p.held {
		return p.take(n - p.held)
	}
	p.budget.Release(p.held - n)
	p.held = n
	return nil
}

// changeBound is what it may take to change texts of a body of n bytes, the new
// body included.
func changeBound(n int) int64 { return 4*int64(n) + 64<<10 }

// rewritten returns body with the changes of texts of content, all that stands in it.
// No event of a stream has such a body. The new content of a text that the body has in
// pieces goes into those, within the same bound. The memory is reserved from b while it
// runs, and held is how much of it stays so, for the new body: none where that is body
// itself.
func rewritten(b Budget, body []byte, content *dialect.Content, changes []change) (out []byte, held int64, err error) {
	// n is how many texts of the body change, and longest the length of the longest of
	// those that it has in pieces.
	n, longest := 0, 0
	for _, c := range changes {
		if c.single(content) {
			n++
			continue
		}
		longest = max(longest, length(content, c.at))
		for i := c.at; i >= 0; i, _ = content.Next(i) {
			n++
		}
	}
	err = Reserving(b, func(m dialect.Memory) (int64, error) {
		if err := m(rewriting(n) + bufferSize(longest)); err != nil {
			return 0, err
		}
		rs, most, err := placed(content, changes, n, longest, changeBound(len(body)), m)
		if err != nil {
			return 0, err
		}
		if out, err = content.RewriteWith(rs, most, m); err == nil && !same(out, body) {
			held = jsonval.AllocSize(int64(cap(out)), false)
		}
		return held, err
	})
	if err != nil {
		return nil, 0, err
	}
	return out, held, nil
}

// single reports whether the change is that of one string of content.
func (c *change) single(content *dialect.Content) bool {
	next, _ := content.Next(c.at)
	return c.alone || next < 0
}

// placed returns the changes as those of the n texts of content that they are for, in
// the order of these. longest is the length of the longest one that the body has in
// pieces. What the pieces get counts against most, and left is what stays of that. m
// reserves it, but for the list and a buffer for the longest text.
func placed(content *dialect.Content, changes []change, n, longest int, most int64, m dialect.Memory) (rs []dialect.Rewrite, left int64, err error) {
	rs = make([]dialect.Rewrite, 0, n)
	buf := make([]byte, 0, longest)
	for _, c := range changes {
		if c.single(content) {
			rs = append(rs, dialect.Rewrite{Text: c.at, With: c.with})
			continue
		}
		before := joined(buf, content, c.at)
		s := newSpread(before, c.with)
		for i := c.at; i >= 0; i, _ = content.Next(i) {
			start, size := s.at, content.TextLen(content.Texts[i])
			part, ok := s.next(size)
			if !ok {
				continue
			}
			room := jsonval.AllocSize(int64(part.size(size)), false)
			if most -= room; most <= 0 {
				return nil, 0, errTooLarge()
			}
			if err := m(room); err != nil {
				return nil, 0, err
			}
			rs = append(rs, dialect.Rewrite{Text: i, With: part.apply(before[start : start+size])})
		}
	}
	slices.SortFunc(rs, func(a, b dialect.Rewrite) int { return cmp.Compare(a.Text, b.Text) })
	return rs, most, nil
}

// same reports whether a and b are the same bytes, not only equal ones. Those of
// two bodies that are both in use never are.
func same(a, b []byte) bool { return len(a) == len(b) && (len(a) == 0 || &a[0] == &b[0]) }

// replace makes body, for which held bytes are reserved, the body of the message.
func replace(ctx context.Context, x filter.Exchange, body []byte, held int64) error {
	err := x.Message().SetReservedBody(ctx, body, held)
	if err != nil {
		x.Release(held)
	}
	return err
}
