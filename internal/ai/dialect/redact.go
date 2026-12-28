// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package dialect

import (
	"bytes"
	"cmp"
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
// inner syntax takes in whole values of it instead. One that is no JSON keeps
// what it has of its syntax, up to the first byte that JSON does not have where
// it is, as it would in the pieces of a stream. The log probabilities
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
	return b.redacted(c.Body, edits, names)
}

// redacted returns the body with edits. With names, one of them has changed a
// member name, which must not meet another of the same object.
func (b *budget) redacted(body []byte, edits []edit, names bool) ([]byte, error) {
	out, err := b.edited(body, edits)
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
	// with is the last replacement as bytes, and shown says that there is one:
	// all that one Policy puts in has the same.
	with  []byte
	shown bool
	// last are the replacements with escape sequences that inside has last
	// written, since all that a match goes over has the same one.
	last [2]struct{ with, written []byte }
	// names says that an edit has changed a member name.
	names bool
}

// redactions turns replacements into edits of the body, and reports whether
// one of them changes a member name. What it takes goes on the budget b.
func (c *Content) redactions(rs []Replacement, b *budget) (edits []edit, names bool, err error) {
	d := redaction{budget: b, c: c}
	rs, err = d.sorted(rs, func(a, b Replacement) int { return cmp.Or(a.Text-b.Text, a.From-b.From) })
	if err != nil {
		return nil, false, err
	}
	if d.edits, err = grow(b, d.edits, len(rs), editSize); err != nil {
		return nil, false, err
	}
	storage := make([]textRange, 0, len(rs))
	for len(rs) > 0 {
		at, n := rs[0].Text, 1
		if at < 0 || at >= len(c.Texts) {
			return nil, false, errReplacement
		}
		for n < len(rs) && rs[n].Text == at {
			n++
		}
		text, err := d.read(c.Texts[at])
		if err != nil {
			return nil, false, err
		}
		ranges, err := d.ranges(storage, text, rs[:n])
		if err != nil {
			return nil, false, err
		}
		if err = d.replace(at, text, ranges); err != nil {
			return nil, false, err
		}
		d.names = d.names || c.Texts[at].Form == FormName
		rs = rs[n:]
	}
	if err = d.emptyLogprobs(); err != nil {
		return nil, false, err
	}
	return d.edits, d.names, nil
}

// sorted returns the replacements in an order of their places. It accounts for
// their ranges too.
func (d *redaction) sorted(rs []Replacement, order func(a, b Replacement) int) ([]Replacement, error) {
	n := int64(len(rs))
	if err := d.take(taken(n*replacementSize) + taken(n*rangeSize)); err != nil {
		return nil, err
	}
	rs = slices.Clone(rs)
	slices.SortStableFunc(rs, order)
	return rs, nil
}

// ranges appends the replacements rs of one text, in their order, to out as
// ranges of it. Both ends of each move out to those of a character.
func (d *redaction) ranges(out []textRange, text []byte, rs []Replacement) ([]textRange, error) {
	last, end := 0, 0
	for _, r := range rs {
		if r.From < last || r.To < r.From || r.To > len(text) {
			return nil, errReplacement
		}
		last = r.To
		for r.From > end && r.From < len(text) && !utf8.RuneStart(text[r.From]) {
			r.From--
		}
		for r.To < len(text) && !utf8.RuneStart(text[r.To]) {
			r.To++
		}
		r.From = max(r.From, end)
		end = max(r.From, r.To)
		if !d.shown || r.With != string(d.with) {
			with, err := d.room(len(r.With))
			if err != nil {
				return nil, err
			}
			with = append(with, r.With...)
			d.with, d.shown = with, true
		}
		out = append(out, textRange{r.From, end, d.with})
	}
	return out, nil
}

// emptyLogprobs empties the lists of log probabilities in the body, which would
// give away token by token what an edit has changed.
func (d *redaction) emptyLogprobs() (err error) {
	if len(d.edits) == 0 {
		return nil
	}
	if d.edits, err = grow(d.budget, d.edits, len(d.c.logprobs), editSize); err != nil {
		return err
	}
	list, object := []byte("[]"), []byte("{}")
	for _, s := range d.c.logprobs {
		empty := object
		if d.c.Body[s.Start] == '[' {
			empty = list
		}
		d.edits = append(d.edits, edit{s.Start, s.End, empty})
	}
	return nil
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
		return d.renumber(t, with, true)
	case FormJSON:
		ranges, err = d.keepJSON(text, ranges)
	case FormPartial:
		at, _ := slices.BinarySearchFunc(d.c.starts, i, func(s partialStart, i int) int { return s.text - i })
		ranges, _, err = keepPartial(d.budget, text, d.c.starts[at].state, false, ranges)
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

// renumber puts with in the place of the number t. A string cannot be the
// numberValue of partialArgs, whose entry has a stringValue in its place.
func (d *redaction) renumber(t Text, with []byte, isString bool) (err error) {
	if d.edits, err = grow(d.budget, d.edits, 2, editSize); err != nil {
		return err
	}
	if name, ok := d.c.numberField(t); ok && isString {
		d.edits, d.names = append(d.edits, edit{name.Start, name.End, []byte(`"stringValue"`)}), true
	}
	d.edits = append(d.edits, edit{t.Start, t.End, with})
	return nil
}

// numberField returns the place of the name of the numberValue that t is in
// partialArgs, and false for any other number.
func (c *Content) numberField(t Text) (Span, bool) {
	if !c.Parts[t.Part].partial {
		return Span{}, false
	}
	before, ok := bytes.CutSuffix(bytes.TrimRight(c.Body[:t.Start], " \t\r\n"), []byte(":"))
	if !ok {
		return Span{}, false
	}
	before = bytes.TrimRight(before, " \t\r\n")
	for _, name := range [...]string{`"numberValue"`, `"number_value"`} {
		if rest, ok := bytes.CutSuffix(before, []byte(name)); ok && !bytes.HasSuffix(rest, []byte(`\`)) {
			return Span{len(rest), len(before)}, true
		}
	}
	return Span{}, false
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
// Ranges that do so as they are come back unchanged.
func (d *redaction) keepJSON(text []byte, ranges []textRange) (out []textRange, err error) {
	opts := jsonval.ScanOptions{MaxDepth: jsonval.MaxDepthLimit, AllowDuplicateNames: true}
	if jsonval.Validate(text, opts) != nil {
		// It is no JSON, or nests deeper than the scanner follows it, or has half a
		// surrogate pair, which other parsers take.
		out, _, err = keepPartial(d.budget, text, jsonState{}, false, ranges)
		return out, err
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
	return out, nil //nolint:nilerr // the scan of a valid text ends with io.EOF.
}

// splice puts text with the ranges replaced into d.trial.
func (d *redaction) splice(text []byte, ranges []textRange) error {
	if err := d.reuse(&d.trial, splicedLen(text, ranges)); err != nil {
		return err
	}
	d.trial = appendSpliced(d.trial, text, ranges)
	return nil
}

// splicedLen returns the length of text with the ranges replaced.
func splicedLen(text []byte, ranges []textRange) int {
	size := len(text)
	for _, r := range ranges {
		size += len(r.with) - (r.to - r.from)
	}
	return size
}

// appendSpliced appends text to dst with the ranges replaced.
func appendSpliced(dst, text []byte, ranges []textRange) []byte {
	at := 0
	for _, r := range ranges {
		dst = append(append(dst, text[at:r.from]...), r.with...)
		at = r.to
	}
	return append(dst, text[at:]...)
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
