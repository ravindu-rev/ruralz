// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package dialect

import (
	"github.com/ravindu-rev/ruralz/internal/jsonval"
)

// Rewrite gives one text of a body other content, all of it at once.
type Rewrite struct {
	// Text is the position of the text in Texts.
	Text int
	// With is what it reads as from then on, in UTF-8.
	With []byte
}

// Rewrite returns the body with every text of rs rewritten, and every other byte
// as it was. Unlike Redact, it puts the new content there as it is, also in a
// text that is a JSON text of its own: whoever has made the content answers for
// that, with RedactJSON or an Arguments. In the place of a number it writes a
// number where the content is one, and a string where it is not. The log
// probabilities go as they do in Redact, and the body is refused under the same
// condition.
//
// maxCost bounds the memory that this takes, the new body included, as that of
// Redact does. Beside the new body one needs less than 100 bytes for each text,
// the length of its content as a JSON string, and for a member name what Redact
// needs for one.
func (c *Content) Rewrite(rs []Rewrite, maxCost int64) ([]byte, error) {
	b := &budget{max: maxCost}
	edits, names, err := c.rewrites(rs, b)
	if err != nil {
		return nil, err
	}
	return b.redacted(c.Body, edits, names)
}

// Rewrite is Bytes with every text of rs rewritten, as Content.Rewrite does it.
// A piece of a run becomes another piece, so what a client puts together of all
// of them is what their contents make together.
//
// maxCost bounds the memory that this takes, the new frame included: beside what
// is said of Content.Rewrite, one needs the size of the frame a second time.
func (e *Event) Rewrite(rs []Rewrite, maxCost int64) ([]byte, error) {
	b := &budget{max: maxCost}
	edits, _, err := e.rewrites(rs, b)
	if err != nil {
		return nil, err
	}
	return e.edited(edits, b)
}

// rewrites returns the edits of rs, and reports whether one of them changes a
// member name.
func (c *Content) rewrites(rs []Rewrite, b *budget) (edits []edit, names bool, err error) {
	d := redaction{budget: b, c: c}
	if d.edits, err = grow(b, d.edits, len(rs), editSize); err != nil {
		return nil, false, err
	}
	for _, r := range rs {
		if r.Text < 0 || r.Text >= len(c.Texts) {
			return nil, false, errReplacement
		}
		t := c.Texts[r.Text]
		with, number := r.With, false
		if t.Form == FormNumber {
			if err = b.take(taken(int64(len(with)))); err != nil {
				return nil, false, err
			}
			number = jsonval.ValidNumber(string(with))
		}
		if !number {
			if with, err = b.quoted(with); err != nil {
				return nil, false, err
			}
		}
		d.edits = append(d.edits, edit{t.Start, t.End, with})
		names = names || t.Form == FormName
	}
	if err = d.emptyLogprobs(); err != nil {
		return nil, false, err
	}
	return d.edits, names, nil
}

// RedactJSON returns the JSON text with the replacements made, as Content.Redact
// makes them in a text of FormJSON: the result is JSON if the text was. It does
// not read Replacement.Text. maxCost bounds the memory that this takes, the
// result included.
func RedactJSON(text []byte, rs []Replacement, maxCost int64) ([]byte, error) {
	d := redaction{budget: &budget{max: maxCost}}
	ranges, err := d.placed(text, rs)
	if err != nil {
		return nil, err
	}
	if ranges, err = d.keepJSON(text, ranges); err != nil {
		return nil, err
	}
	return d.spliced(text, ranges)
}

// placed returns the replacements rs, which are all of text, as its ranges.
func (d *redaction) placed(text []byte, rs []Replacement) ([]textRange, error) {
	rs, err := d.sorted(rs, func(a, b Replacement) int { return a.From - b.From })
	if err != nil {
		return nil, err
	}
	return d.ranges(make([]textRange, 0, len(rs)), text, rs)
}

// spliced returns text with the ranges replaced: text itself without one.
func (d *redaction) spliced(text []byte, ranges []textRange) ([]byte, error) {
	if len(ranges) == 0 {
		return text, nil
	}
	out, err := d.room(splicedLen(text, ranges))
	if err != nil {
		return nil, err
	}
	return appendSpliced(out, text, ranges), nil
}

// Arguments follows a JSON text that arrives in pieces, such as the arguments of
// a tool call in a stream, so that a redaction leaves the pieces together one.
// The zero value is at the start of the text. It takes the pieces as they come
// off the stream or cut in any other way, as by a Policy that holds back the
// end of one, and every byte of the text once.
type Arguments struct{ state jsonState }

// Redact returns piece, which follows all that a has got so far, with the
// replacements made as Event.Redact makes them in a text of FormPartial: they
// show inside of strings, and what is around these stays JSON. It does not read
// Replacement.Text. What it returns without a replacement is piece itself.
//
// maxCost bounds the memory that this takes, the result included. After an error
// a is where it was.
func (a *Arguments) Redact(piece []byte, rs []Replacement, maxCost int64) ([]byte, error) {
	d := redaction{budget: &budget{max: maxCost}}
	out := piece
	if len(rs) > 0 {
		ranges, err := d.placed(piece, rs)
		if err != nil {
			return nil, err
		}
		if ranges, err = keepPartial(d.budget, piece, a.state, ranges); err != nil {
			return nil, err
		}
		if out, err = d.spliced(piece, ranges); err != nil {
			return nil, err
		}
	}
	for _, c := range piece {
		a.state = a.state.next(c)
	}
	return out, nil
}

// Quoted reports whether the next byte is inside of a string of the text, where
// a character may stand as an escape sequence.
func (a *Arguments) Quoted() bool { return a.state.quoted() }
