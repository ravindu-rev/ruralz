// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package genai

import (
	"errors"
	"io"
	"slices"
	"unicode/utf8"

	"github.com/ravindu-rev/ruralz/internal/ai/dialect"
	"github.com/ravindu-rev/ruralz/internal/jsonval"
)

// The bounds of a JSON value that a span shows as one. A value with more levels,
// or with more entries in one array or object, shows as its JSON text: the types
// that an exporter makes for arrays stay in memory for each length that it has
// seen (https://pkg.go.dev/reflect#ArrayOf), and a client chooses the length.
const (
	maxLevels  = 16
	maxEntries = 256
)

// form says how the value of a piece is written.
type form uint8

// The forms, each of which can take in what those before it are.
const (
	// formNone is that of a piece without a value, or without one so far.
	formNone form = iota
	// formText is the text between the quotes of a JSON string.
	formText
	// formJSON is such a text that is a JSON text of its own, or the start of
	// one, as the arguments of a call are.
	formJSON
	// formValue is a JSON text.
	formValue
)

// value is the value of a part.
type value struct {
	form form
	text []byte
	// owned is set for a value that comes as one array or object, in a buffer of
	// the purse. Any other text aliases the body, and may go on in later events.
	owned bool
	// list is set for one that is a list of pieces of the arguments of a call, which
	// the next part of the call may go on with.
	list bool
	// cut is set for a text that has lost its end.
	cut bool
}

// value returns the value of the part i of c: all of it for a string, and of an
// array or an object the names, the numbers and those strings that a detector
// reads as text (docs/architecture/06-ai-llm-gateway.md "Uninspected input").
// The others are data of media, signatures and what only a provider can read.
func (x *box) value(c *dialect.Content, i int) value {
	p := &c.Parts[i]
	raw, texts := c.Raw(p.Value), textsOf(c, i)
	switch {
	case len(raw) == 0, p.Kind == dialect.KindMedia, p.Kind == dialect.KindReference:
		return value{}
	case raw[0] != '"':
		v := x.structured(raw, func(at int) bool {
			for len(texts) > 0 && texts[0].Start < p.Value.Start+at {
				texts = texts[1:]
			}
			return len(texts) > 0 && texts[0].Start == p.Value.Start+at
		})
		if p.Partial() && raw[0] == '[' {
			return x.list(v)
		}
		return v
	case len(texts) == 0, p.Kind == dialect.KindToolCall && len(raw) == len(`""`):
		return value{}
	}
	v := value{form: formText, text: raw[1 : len(raw)-1]}
	if f := texts[0].Form; f == dialect.FormJSON || f == dialect.FormPartial {
		v.form = formJSON
	}
	return v
}

// textsOf returns the texts in the value of the part i of c, which are in the
// order of their places. The ID and the name of a tool call are not in it.
func textsOf(c *dialect.Content, i int) []dialect.Text {
	first, _ := slices.BinarySearchFunc(c.Texts, i, func(t dialect.Text, i int) int { return int(t.Part) - i })
	inside := func(t dialect.Text) bool {
		return t.Start >= c.Parts[i].Value.Start && t.End <= c.Parts[i].Value.End
	}
	n := first
	for ; n < len(c.Texts) && int(c.Texts[n].Part) == i; n++ {
		switch in := inside(c.Texts[n]); {
		case !in && first == n:
			first++
		case !in:
			return c.Texts[first:n]
		}
	}
	return c.Texts[first:n]
}

// structured returns the array or the object raw as a value, as much of it as an
// attribute can hold, with the strings that shown says of.
func (x *box) structured(raw []byte, shown func(at int) bool) value {
	limit := min(len(raw), x.limit)
	text := x.purse.buffer(limit)
	if x.purse.spent {
		return value{}
	}
	out, c, err := compact(text, raw, shown, limit)
	switch {
	case err != nil:
		// The body was read as JSON before, so it is none that is broken.
		x.purse.free(text)
		return value{}
	case c.cut, c.nested:
		return value{form: formText, text: x.escaped(out, len(out)), owned: true, cut: c.cut}
	default:
		return value{form: formValue, text: out, owned: true}
	}
}

// list returns v, a list of pieces of the arguments of a call, as the text of a JSON
// string, to which the other lists of the call add theirs. One without a piece has
// nothing to show.
func (x *box) list(v value) value {
	switch {
	case v.form == formNone:
		return v
	case len(v.text) <= len("[]"):
		x.purse.free(v.text)
		return value{}
	case v.form == formValue:
		text := v.text
		v.text = nil
		v.text = x.escaped(text, len(text))
	}
	v.form, v.list = formJSON, true
	return v
}

// escaped returns the first n bytes of text, a buffer of the purse that it gives
// back, as the text of a JSON string.
func (x *box) escaped(text []byte, n int) []byte {
	start := wholeCharacters(text[:n])
	out := x.purse.buffer(jsonval.EscapedLen(start))
	if x.purse.spent {
		return nil
	}
	// What a Scanner has read is UTF-8.
	out, _ = jsonval.AppendEscaped(out, start)
	x.purse.free(text)
	return out
}

// wholeCharacters returns b without the start of a character that its end cuts.
func wholeCharacters(b []byte) []byte {
	for n := len(b) - 1; n >= 0 && n >= len(b)-utf8.UTFMax; n-- {
		if utf8.RuneStart(b[n]) {
			if !utf8.FullRune(b[n:]) {
				return b[:n]
			}
			break
		}
	}
	return b
}

// compacted says what compact has made of a JSON text.
type compacted struct {
	// cut reports that it was longer than the limit, and nested that it has more
	// levels or entries than a span shows as one value.
	cut, nested bool
}

// compact appends the JSON text data to dst without the space between its
// tokens, at most limit bytes of it, which is never longer than data. A string
// that shown says no to, for its place in data, is left out with its name, but
// for one with the name type, which is a word of the API. A nil shown takes every
// string.
func compact(dst, data []byte, shown func(at int) bool, limit int) (out []byte, c compacted, err error) {
	var (
		s       = jsonval.NewScanner(data, jsonval.ScanOptions{MaxDepth: jsonval.MaxDepthLimit, AllowDuplicateNames: true})
		start   = len(dst)
		name    []byte
		entries [maxLevels + 1]int
	)
	put := func(text []byte) {
		n := min(len(text), start+limit-len(dst))
		dst, c.cut = append(dst, text[:n]...), c.cut || n < len(text)
	}
	for !c.cut {
		t, err := s.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return nil, compacted{}, err
		}
		level := s.Depth()
		switch t.Kind {
		case jsonval.KindName:
			name = s.Bytes(t)
			continue
		case jsonval.KindObjectEnd, jsonval.KindArrayEnd:
			put(s.Bytes(t))
			continue
		case jsonval.KindObjectStart, jsonval.KindArrayStart:
			if level > maxLevels {
				c.nested = true
			} else {
				entries[level] = 0
			}
			// The array or the object is an entry of the one around it.
			level--
		case jsonval.KindString:
			if shown != nil && !shown(t.Offset) && string(name) != `"type"` {
				name = nil
				continue
			}
		default:
		}
		if level > 0 && level <= maxLevels {
			entries[level]++
			c.nested = c.nested || entries[level] > maxEntries
		}
		if n := len(dst); n > start && dst[n-1] != '[' && dst[n-1] != '{' {
			put([]byte{','})
		}
		if name != nil {
			put(name)
			put([]byte{':'})
			name = nil
		}
		put(s.Bytes(t))
	}
	return dst, c, nil
}
