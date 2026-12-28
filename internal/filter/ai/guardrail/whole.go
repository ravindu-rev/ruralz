// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package guardrail

import (
	"bytes"
	"cmp"
	"context"
	"errors"
	"iter"
	"math"
	"slices"
	"strings"

	"github.com/ravindu-rev/ruralz/internal/ai/dialect"
	"github.com/ravindu-rev/ruralz/internal/ai/modelcall"
	"github.com/ravindu-rev/ruralz/internal/filter"
	"github.com/ravindu-rev/ruralz/internal/filter/ai/guardrail/detect"
	"github.com/ravindu-rev/ruralz/internal/jsonval"
	"github.com/ravindu-rev/ruralz/internal/phase"
	"github.com/ravindu-rev/ruralz/pkg/config/v1alpha1"
)

// inspect has all detectors look at the texts of a request or an answer: the
// pattern and denyList ones first, and the moderation ones unless those have
// settled it. Under redact the markers are in the message when it returns. field
// is the path of the first text that a pattern or denyList detector has found
// something in. An error says why the message cannot go on, beside what has been
// found until then.
func (flt *Filter) inspect(ctx context.Context, p phase.Phase, x filter.Exchange, texts *modelcall.Texts, v *verdict) (field string, err error) {
	if flt.local > 0 {
		if field, err = flt.search(ctx, p, x, texts, v); err != nil {
			return field, err
		}
	}
	if len(flt.moderators) == 0 || flt.blocks(v) {
		return field, nil
	}
	return field, flt.moderate(ctx, p, x, texts, v)
}

// search looks through all texts with the pattern and denyList detectors, and
// under redact puts the markers in.
func (flt *Filter) search(ctx context.Context, p phase.Phase, x filter.Exchange, texts *modelcall.Texts, v *verdict) (field string, err error) {
	var m memory
	defer func() {
		// The texts with their markers go before their memory does.
		texts.Drop()
		m.close(x)
	}()
	s := finder{flt: flt, memory: &m, phase: p}
	for t := range texts.All() {
		if s.done(v) {
			break
		}
		first := v.n == 0
		err := s.text(ctx, x, t, v)
		if first && v.n > 0 {
			field = place(t, s.start)
		}
		if err != nil {
			return field, err
		}
	}
	err = texts.Apply(ctx, x)
	if refusal := (*dialect.Refusal)(nil); err == nil || errors.As(err, &refusal) {
		// With the markers in it, the message is none that the API has.
		return field, err
	}
	if err = flt.lapse(ctx, p, v, redaction(err)); err == nil {
		// Nothing has changed.
		v.marked, v.left = false, v.left || v.marked
	}
	return field, err
}

// place returns the path of the string that has the byte n of t in its body. Where t is
// itself the name that the path ends with, which a detector has found something in, that
// reads as *.
func place(t *modelcall.Text, n int) string {
	field := t.Field(n)
	if from := strings.LastIndexByte(field, '.') + 1; t.Name && field[from:] == string(t.Bytes()) {
		return field[:from] + "*"
	}
	return field
}

// finder looks through texts that are there as a whole, one after the other: those
// of a request or an answer, and in a stream those that do not come in pieces.
type finder struct {
	flt *Filter
	*memory
	phase phase.Phase
	// whole looks through each text, and single through each part by itself of a text
	// that stands in several.
	whole, single scan
	view          view
	// start is where the first match starts in the last text, of those that have added
	// a detector to the verdict.
	start int
}

// scan is a detect.Scan of texts.
type scan struct {
	*detect.Scan
	// cost is what is reserved for it, and noted how many of its detectors are in the
	// verdict.
	cost  int64
	noted int
}

// done reports whether no text that is still to come can add anything to v.
func (s *finder) done(v *verdict) bool {
	return s.flt.action != v1alpha1.GuardrailActionRedact && v.n == s.flt.local
}

// text looks through t, and gives it a marker in the place of each match. Where
// that cannot be done for all of t, it stays as it is and the message goes on, or
// the error says why that does not (Filter.lapse). What the answer gives back of its
// request has been looked at there.
func (s *finder) text(ctx context.Context, x filter.Exchange, t *modelcall.Text, v *verdict) error {
	text := t.Bytes()
	if t.Echo || len(text) == 0 || s.done(v) {
		return nil
	}
	s.start = math.MaxInt
	var with []byte
	var err error
	switch {
	case t.JSON:
		with, err = s.json(ctx, x, text, v)
	case t.InParts():
		err = s.parts(ctx, x, t, text, v)
	default:
		with, err = s.plain(ctx, x, t, text, v)
	}
	if err != nil {
		return s.flt.lapse(ctx, s.phase, v, err)
	}
	if with != nil {
		v.marked = true
		t.Set(with)
	}
	return nil
}

// plain looks through text, which is t, and returns it with a marker in the place of each
// match, or empty where its provider has signed it, and nil without a match.
func (s *finder) plain(ctx context.Context, x filter.Exchange, t *modelcall.Text, text []byte, v *verdict) (with []byte, err error) {
	if err := s.look(ctx, x, &s.whole, text, 0, v); err != nil {
		return nil, err
	}
	if t.Signed() {
		if none(s.whole.Ranges()) {
			return nil, nil
		}
		return []byte{}, nil
	}
	if with, _, err = s.masked(x, text, s.whole.Ranges(), false); err != nil {
		v.left = true
	}
	return with, err
}

// parts looks through text, which is t and stands in several parts of a message, and puts
// the markers into these. That of a match which goes over several parts is in the one
// where it starts, and what the match leaves of each part stays there. Of parts that the
// provider has signed each is emptied that has something of a match.
//
// The text beside a part may hide what the part alone shows: \b, ^ and $ find other edges
// there, and one match takes the start of another. So the detectors look at all of the
// text and at each part by itself, and what they find in either counts.
func (s *finder) parts(ctx context.Context, x filter.Exchange, t *modelcall.Text, text []byte, v *verdict) error {
	if err := s.look(ctx, x, &s.whole, text, 0, v); err != nil {
		return err
	}
	for p := range t.Parts() {
		if p.From == p.To {
			continue
		}
		if err := s.look(ctx, x, &s.single, text[p.From:p.To], p.From, v); err != nil {
			return err
		}
		s.whole.Add(p.From, s.single.Ranges())
	}
	if none(s.whole.Ranges()) {
		return nil
	}
	if t.Signed() {
		v.marked = true
		for p := range t.Parts() {
			if ranges, _ := s.whole.Within(p.From, p.To); !none(ranges) {
				t.SetPart(p, nil)
			}
		}
		return nil
	}
	size := 0
	for p := range t.Parts() {
		ranges, more := s.within(text, p)
		n, _, _ := maskedLen(text[p.From:p.To], ranges, more)
		size += n
	}
	if err := s.lend(x, allocated(size)); err != nil {
		v.left = true
		return err
	}
	out := make([]byte, 0, size)
	for p := range t.Parts() {
		from := len(out)
		ranges, more := s.within(text, p)
		if out = appendMasked(out, text[p.From:p.To], ranges, more); len(out) > from {
			t.SetPart(p, out[from:len(out):len(out)])
			v.marked = true
		}
	}
	return nil
}

// none reports whether there is no range.
func none(ranges iter.Seq[detect.Range]) bool {
	for range ranges {
		return false
	}
	return true
}

// within returns the ranges in the part p of text. more says that the first one has its
// marker in a part before. A provider refuses a part without a text, so one of which that
// would leave nothing but white space gets a marker of its own.
func (s *finder) within(text []byte, p modelcall.Part) (ranges iter.Seq[detect.Range], more bool) {
	if ranges, more = s.whole.Within(p.From, p.To); more {
		for r := range ranges {
			return ranges, len(bytes.TrimSpace(text[p.From+r.To:p.To])) > 0
		}
	}
	return ranges, more
}

// look has the detectors of c look through text, which starts at the byte at of the last
// text.
func (s *finder) look(ctx context.Context, x filter.Exchange, c *scan, text []byte, at int, v *verdict) error {
	cost := s.flt.set.Cost(len(text))
	if err := s.take(x, cost-c.cost); err != nil {
		return err
	}
	if c.cost = max(c.cost, cost); c.Scan == nil {
		c.Scan = s.flt.set.Scan()
	}
	err := c.Text(ctx, text)
	if n := c.Found(); n > c.noted {
		c.noted = n
		s.flt.findings(v, c.Findings())
		s.start = min(s.start, at+c.Start())
	}
	return err
}

// json looks through text, a JSON text, as whoever parses it reads it, and in both
// ways where it has two, which it has behind the first byte that JSON does not
// have. It returns nil where nothing changes.
func (s *finder) json(ctx context.Context, x filter.Exchange, text []byte, v *verdict) (with []byte, err error) {
	var args dialect.Arguments
	p := places{memory: s.memory, text: text}
	defer p.close(x)
	for as := dialect.AsWritten; as <= dialect.AsRepaired; as++ {
		reads, _, two, err := s.view.read(s.memory, x, &args, text, as, true)
		if err != nil {
			return nil, err
		}
		if err := s.look(ctx, x, &s.whole, reads, 0, v); err != nil {
			return nil, err
		}
		if err := p.add(x, &args, as, s.whole.Ranges()); err != nil {
			v.left = true
			return nil, err
		}
		if !two || s.done(v) {
			break
		}
	}
	with, err = p.replace(x, func(rs []dialect.Replacement, bound int64, m dialect.Memory) ([]byte, error) {
		if s.phase == phase.OnChunk {
			// They have the markers that the pieces of the same arguments have.
			return args.Redact(text, rs, false, bound, m)
		}
		return dialect.RedactJSON(text, rs, bound, m)
	})
	if err != nil {
		v.left = true
	}
	return with, err
}

// view is storage for what one JSON text after the other reads as.
type view struct{ buffer []byte }

// read is dialect.Arguments.Read in the storage. What it returns is valid until the
// next read.
func (w *view) read(m *memory, x filter.Exchange, args *dialect.Arguments, text []byte, as dialect.Reading, last bool) (reads []byte, n int, two bool, err error) {
	if len(text) > cap(w.buffer) && bytes.IndexByte(text, '\\') >= 0 {
		size := room(cap(w.buffer), len(text), spareRoom)
		if err := m.take(x, allocated(size)-allocated(cap(w.buffer))); err != nil {
			return nil, 0, false, err
		}
		// Nobody needs what the last text reads as, so the two are never both there.
		w.buffer = nil
		w.buffer = make([]byte, 0, size)
	}
	reads, n, two = args.Read(w.buffer, text, as, last)
	return reads, n, two, nil
}

// spareRoom is up to where a buffer has room to spare.
const spareRoom = 64 << 10

// room returns the size of a buffer for n bytes that grows from the size had: with room
// to spare as long as that makes it no larger than spare, so that it grows a few times at
// most.
func room(had, n, spare int) int {
	const least = 256
	return max(n, min(2*max(had, n), spare), least)
}

// masked returns text with a marker in the place of each range, and nil without
// one. With more, a range at the start goes on from the one that the text before
// has ended with, and gets none of its own. ends says that this text ends with a
// range.
func (m *memory) masked(x filter.Exchange, text []byte, ranges iter.Seq[detect.Range], more bool) (with []byte, ends bool, err error) {
	size, some, ends := maskedLen(text, ranges, more)
	if !some {
		return nil, false, nil
	}
	if err := m.lend(x, allocated(size)); err != nil {
		return nil, false, err
	}
	return appendMasked(make([]byte, 0, size), text, ranges, more), ends, nil
}

// maskedLen returns the length of what appendMasked appends. some says that there is a
// range, and ends that the text ends with one.
func maskedLen(text []byte, ranges iter.Seq[detect.Range], more bool) (n int, some, ends bool) {
	n = len(text)
	for r := range ranges {
		if n -= r.To - r.From; !more || r.From > 0 {
			n += len(detect.Marker)
		}
		some, ends = true, r.To == len(text)
	}
	if !some {
		n = 0
	}
	return n, some, ends
}

// appendMasked appends text to out with a marker in the place of each range, but for one
// at the start with more. It appends nothing without a range.
func appendMasked(out, text []byte, ranges iter.Seq[detect.Range], more bool) []byte {
	at, some := 0, false
	for r := range ranges {
		if out = append(out, text[at:r.From]...); !more || r.From > 0 {
			out = append(out, detect.Marker...)
		}
		at, some = r.To, true
	}
	if !some {
		return out
	}
	return append(out, text[at:]...)
}

// replacementSize is what a dialect.Replacement takes, in bytes.
const replacementSize = 40

// places are where a JSON text has a match in one of its readings, for a marker in
// the text itself.
type places struct {
	*memory
	text []byte
	list []dialect.Replacement
	// used is what the lists have taken of the bound.
	used int64
}

// bound returns how much memory the places of the text and the markers in it may take
// (docs/architecture/06-ai-llm-gateway.md "Memory of AI traffic").
func (p *places) bound() int64 { return 4*int64(len(p.text)) + 64<<10 }

// listed returns what a list of n places takes.
func listed(n int) int64 { return jsonval.ListSize[dialect.Replacement](n) }

// add adds the ranges, which are in what the text reads as behind args.
func (p *places) add(x filter.Exchange, args *dialect.Arguments, as dialect.Reading, ranges iter.Seq[detect.Range]) error {
	n := 0
	for range ranges {
		n++
	}
	if n == 0 {
		return nil
	}
	before := len(p.list)
	if p.used += int64(before+n) * replacementSize; p.used > p.bound() {
		return errRedaction
	}
	if err := p.take(x, listed(before+n)); err != nil {
		return err
	}
	p.list = append(make([]dialect.Replacement, 0, before+n), p.list...)
	p.give(x, listed(before))
	for r := range ranges {
		p.list = append(p.list, dialect.Replacement{From: r.From, To: r.To, With: detect.Marker})
	}
	args.Locate(p.text, as, p.list[before:])
	return nil
}

// joined returns the places in their order, and one for all that overlap or touch.
func (p *places) joined() []dialect.Replacement {
	slices.SortFunc(p.list, func(a, b dialect.Replacement) int { return cmp.Compare(a.From, b.From) })
	out := p.list[:0]
	for _, r := range p.list {
		if n := len(out); n > 0 && r.From <= out[n-1].To {
			out[n-1].To = max(out[n-1].To, r.To)
			continue
		}
		out = append(out, r)
	}
	return out
}

// replace returns what do makes of the text with its places, within what is left of
// the bound, and nil where that changes nothing, as in a match of nothing but the
// syntax of JSON. do reserves what it takes as it goes, and of that what replace
// returns stays reserved as what memory.lend has.
func (p *places) replace(x filter.Exchange, do func(rs []dialect.Replacement, bound int64, m dialect.Memory) ([]byte, error)) ([]byte, error) {
	if len(p.list) == 0 {
		return nil, nil
	}
	took, kept := int64(0), int64(0)
	with, err := do(p.joined(), p.bound()-p.used, func(n int64) error {
		if err := p.take(x, n); err != nil {
			return err
		}
		took += n
		return nil
	})
	switch {
	case err != nil:
		with, err = nil, redaction(err)
	case len(with) > 0 && len(p.text) > 0 && &with[0] == &p.text[0]:
		with = nil
	default:
		kept = allocated(cap(with))
		p.event += kept
	}
	p.give(x, took-kept)
	return with, err
}

// close gives back what the places took.
func (p *places) close(x filter.Exchange) {
	n := cap(p.list)
	p.list = nil
	p.give(x, listed(n))
}
