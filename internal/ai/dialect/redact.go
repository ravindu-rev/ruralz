// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package dialect

import (
	"errors"
	"slices"
	"unicode/utf8"

	"github.com/ravindu-rev/ruralz/internal/jsonval"
)

// Replacement asks for other bytes in place of a part of one text.
type Replacement struct {
	// Text is the position of the text in Texts.
	Text int
	// From and To bound the bytes to replace in what TextBytes returns.
	From, To int
	// With takes their place.
	With string
}

// Redact returns the body with every replacement made and every other byte
// as it was, so markers, positions and formatting survive. A match that
// starts or ends inside a character takes in all of it. Where a text is no
// string of its own, the JSON value around it stays valid: a number gives
// way to a string, and in a FormJSON text a match that would break its
// inner syntax takes in whole values of it instead. The log probabilities
// of the text, which would give it away token by token, go with the first
// replacement. The body is refused if a changed member name meets another
// of the same object.
//
// maxCost bounds the memory that this takes, the new body included, as that of
// Options bounds a decode, and 0 is no bound. The error of a redaction that
// needs more matches jsonval.ErrTooLarge. Beside the new body one needs less
// than 200 bytes for each replacement, and less than 250 for each value of a
// JSON text in a string that a match goes over; a copy of each text that has a
// match and escape sequences, and two of one that is a JSON text in a string;
// and where a match is in a member name, 16 bytes for each value and each name
// in the body.
func (c *Content) Redact(rs []Replacement, maxCost int64) ([]byte, error) {
	return c.redact(rs, &budget{max: maxCost})
}

// redact is Redact with what it takes on the budget b.
func (c *Content) redact(rs []Replacement, b *budget) ([]byte, error) {
	edits, names, err := c.redactions(rs, b)
	if err != nil {
		return nil, err
	}
	out, err := b.edited(c.Body, edits)
	if err != nil {
		return nil, refuseEdit(err)
	}
	if !names {
		return out, nil
	}
	x, err := jsonval.NewIndex(out, jsonval.IndexOptions{MaxDepth: jsonval.MaxDepthLimit, MaxCost: b.left()})
	switch {
	case err == nil:
		err = b.take(x.Cost())
	case !errors.Is(err, jsonval.ErrTooLarge):
		err = &Refusal{Reason: "has two members of one name after the redaction", Err: err}
	}
	if err != nil {
		return nil, err
	}
	return out, nil
}

// errReplacement reports a Replacement outside its text or over another.
var errReplacement = errors.New("dialect: a replacement does not fit its text")

// textRange replaces the bytes [from, to) of a decoded text.
type textRange struct {
	from, to int
	with     []byte
}

// redaction turns replacements into the edits of a body. All that it takes for
// them goes on the budget first.
type redaction struct {
	*budget
	c     *Content
	edits []edit
	// text and trial are storage for one text after the other: for what it
	// reads as, and for that with its replacements.
	text, trial []byte
	// last are the replacements with escape sequences that inside has last
	// written, since all that a match goes over has the same one.
	last [2]struct{ with, written []byte }
}

// redactions turns replacements into edits of the body, and reports whether
// one of them changes a member name. What it takes goes on the budget b.
func (c *Content) redactions(rs []Replacement, b *budget) (edits []edit, names bool, err error) {
	n := int64(len(rs))
	if err = b.take(taken(n*replacementSize) + taken(n*rangeSize)); err != nil {
		return nil, false, err
	}
	rs = slices.Clone(rs)
	slices.SortStableFunc(rs, func(a, b Replacement) int {
		if a.Text != b.Text {
			return a.Text - b.Text
		}
		return a.From - b.From
	})
	d := redaction{budget: b, c: c}
	if d.edits, err = grow(b, d.edits, len(rs), editSize); err != nil {
		return nil, false, err
	}
	storage := make([]textRange, 0, len(rs))
	var with []byte
	for i := 0; i < len(rs); {
		at := rs[i].Text
		if at < 0 || at >= len(c.Texts) {
			return nil, false, errReplacement
		}
		text, err := d.read(c.Texts[at])
		if err != nil {
			return nil, false, err
		}
		ranges := storage
		last, end := 0, 0
		for ; i < len(rs) && rs[i].Text == at; i++ {
			r := rs[i]
			if r.From < last || r.To < r.From || r.To > len(text) {
				return nil, false, errReplacement
			}
			last = r.To
			// Both ends move out to those of a character.
			for r.From > end && r.From < len(text) && !utf8.RuneStart(text[r.From]) {
				r.From--
			}
			for r.To < len(text) && !utf8.RuneStart(text[r.To]) {
				r.To++
			}
			r.From = max(r.From, end)
			end = max(r.From, r.To)
			if i == 0 || r.With != rs[i-1].With {
				if with, err = b.room(len(r.With)); err != nil {
					return nil, false, err
				}
				with = append(with, r.With...)
			}
			ranges = append(ranges, textRange{r.From, end, with})
		}
		if err = d.replace(at, text, ranges); err != nil {
			return nil, false, err
		}
		names = names || c.Texts[at].Form == FormName
	}
	if len(d.edits) > 0 {
		if d.edits, err = grow(b, d.edits, len(c.logprobs), editSize); err != nil {
			return nil, false, err
		}
		list, object := []byte("[]"), []byte("{}")
		for _, s := range c.logprobs {
			empty := object
			if c.Body[s.Start] == '[' {
				empty = list
			}
			d.edits = append(d.edits, edit{s.Start, s.End, empty})
		}
	}
	return d.edits, names, nil
}

// read returns what t reads as, until the next text is read.
func (d *redaction) read(t Text) ([]byte, error) {
	if !t.Escaped {
		return d.c.TextBytes(nil, t), nil
	}
	raw := d.c.inside(t.Span)
	if err := d.reuse(&d.text, jsonval.UnescapedLen(raw)); err != nil {
		return nil, err
	}
	d.text = jsonval.AppendUnescaped(d.text, raw)
	return d.text, nil
}

// reuse empties storage, and gives it room for n bytes.
func (d *redaction) reuse(storage *[]byte, n int) (err error) {
	if n > cap(*storage) {
		*storage, err = d.room(n)
		return err
	}
	*storage = (*storage)[:0]
	return nil
}

// replace makes the edits of the ranges of the text at the position i, which
// reads as text.
func (d *redaction) replace(i int, text []byte, ranges []textRange) (err error) {
	t := d.c.Texts[i]
	switch t.Form {
	case FormNumber:
		// The first match decides: a number holds nothing between matches
		// worth keeping.
		with, err := d.quoted(ranges[0].with)
		if err != nil {
			return err
		}
		if d.edits, err = grow(d.budget, d.edits, 1, editSize); err == nil {
			d.edits = append(d.edits, edit{t.Start, t.End, with})
		}
		return err
	case FormJSON:
		ranges, err = d.keepJSON(text, ranges)
	case FormPartial:
		at, _ := slices.BinarySearchFunc(d.c.starts, i, func(s partialStart, i int) int { return s.text - i })
		ranges, err = keepPartial(d.budget, text, d.c.starts[at].state, ranges)
	case FormString, FormName:
	}
	if err != nil {
		return err
	}
	if d.edits, err = grow(d.budget, d.edits, len(ranges), editSize); err != nil {
		return err
	}
	cur := rawCursor{raw: d.c.inside(t.Span)}
	for _, r := range ranges {
		from := cur.seek(r.from)
		to := cur.seek(r.to)
		with, err := d.inside(r.with)
		if err != nil {
			return err
		}
		d.edits = append(d.edits, edit{t.Start + 1 + from, t.Start + 1 + to, with})
	}
	return nil
}

// inside returns with as it reads inside of a JSON string.
func (d *redaction) inside(with []byte) ([]byte, error) {
	for _, l := range d.last {
		if len(with) > 0 && len(with) == len(l.with) && &with[0] == &l.with[0] {
			return l.written, nil
		}
	}
	out, err := d.escaped(with)
	if err != nil {
		return nil, err
	}
	if len(out) > len(with) {
		d.last[0], d.last[1] = d.last[1], struct{ with, written []byte }{with, out}
	}
	return out, nil
}

// keepJSON returns ranges that leave the JSON text a string holds valid.
// Ranges that do so as they are come back unchanged, as do those of a text
// that is no JSON in the first place.
func (d *redaction) keepJSON(text []byte, ranges []textRange) (out []textRange, err error) {
	opts := jsonval.ScanOptions{MaxDepth: jsonval.MaxDepthLimit, AllowDuplicateNames: true}
	if jsonval.Validate(text, opts) != nil {
		// It has no syntax to keep.
		return ranges, nil
	}
	if err = d.splice(text, ranges); err != nil || jsonval.Validate(d.trial, opts) == nil {
		return ranges, err
	}
	if out, err = grow(d.budget, out, len(ranges), rangeSize); err != nil {
		return nil, err
	}
	add := func(from, to int, with []byte) (err error) {
		if out, err = grow(d.budget, out, 1, rangeSize); err == nil {
			out = append(out, textRange{from, to, with})
		}
		return err
	}
	// What stands for a match in the place of a value, and inside of a string.
	// All that one match goes over has the same.
	type shown struct {
		match int
		with  []byte
	}
	value, inside := shown{match: -1}, shown{match: -1}
	scan := jsonval.NewScanner(text, opts)
	for i := 0; i < len(ranges); {
		tok, err := scan.Next()
		if err != nil {
			// The end of the text, which is valid.
			break
		}
		switch tok.Kind {
		case jsonval.KindObjectStart, jsonval.KindArrayStart, jsonval.KindObjectEnd, jsonval.KindArrayEnd:
			continue
		default:
		}
		for i < len(ranges) && ranges[i].to <= tok.Offset {
			i++
		}
		if tok.Kind != jsonval.KindString && tok.Kind != jsonval.KindName {
			if i == len(ranges) || ranges[i].from >= tok.End {
				continue
			}
			if value.match != i {
				if value.with, err = d.quoted(ranges[i].with); err != nil {
					return nil, err
				}
				value.match = i
			}
			if err = add(tok.Offset, tok.End, value.with); err != nil {
				return nil, err
			}
			continue
		}
		cur := rawCursor{raw: text[tok.Offset+1 : tok.End-1]}
		for j := i; j < len(ranges) && ranges[j].from < tok.End; j++ {
			from := cur.align(max(ranges[j].from-tok.Offset-1, 0), false)
			to := cur.align(min(ranges[j].to, tok.End-1)-tok.Offset-1, true)
			if to <= from {
				continue
			}
			if inside.match != j {
				if inside.with, err = d.escaped(ranges[j].with); err != nil {
					return nil, err
				}
				inside.match = j
			}
			if err = add(tok.Offset+1+from, tok.Offset+1+to, inside.with); err != nil {
				return nil, err
			}
		}
	}
	return out, nil
}

// splice puts text with the ranges replaced into d.trial.
func (d *redaction) splice(text []byte, ranges []textRange) error {
	size := len(text)
	for _, r := range ranges {
		size += len(r.with) - (r.to - r.from)
	}
	if err := d.reuse(&d.trial, size); err != nil {
		return err
	}
	at := 0
	for _, r := range ranges {
		d.trial = append(append(d.trial, text[at:r.from]...), r.with...)
		at = r.to
	}
	d.trial = append(d.trial, text[at:]...)
	return nil
}

// rawCursor walks the text between the quotes of a JSON string, forward
// only, translating offsets.
type rawCursor struct {
	raw      []byte
	pos, dec int
}

// step moves over one character or escape sequence.
func (c *rawCursor) step() {
	n := unitLen(c.raw[c.pos:])
	d := n
	if c.raw[c.pos] == '\\' {
		var buf [utf8.UTFMax]byte
		d = len(jsonval.AppendUnescaped(buf[:0], c.raw[c.pos:c.pos+n]))
	}
	c.pos, c.dec = c.pos+n, c.dec+d
}

// seek returns the raw offset of the decoded offset off, which starts a
// character.
func (c *rawCursor) seek(off int) int {
	for c.pos < len(c.raw) && c.dec < off {
		c.step()
	}
	return c.pos
}

// align returns the raw offset off, moved to the start of the character it
// lies in, or with up to its end.
func (c *rawCursor) align(off int, up bool) int {
	for c.pos < len(c.raw) && c.pos < off {
		before := *c
		c.step()
		if c.pos > off && !up {
			*c = before
			break
		}
	}
	return c.pos
}
