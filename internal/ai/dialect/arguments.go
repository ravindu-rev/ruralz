// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package dialect

import (
	"bytes"
	"strings"
	"unicode/utf16"
	"unicode/utf8"
)

// Arguments follows a JSON text that arrives in pieces, such as the arguments of
// a tool call in a stream, so that a redaction leaves the pieces together one.
// The zero value is at the start of the text. It takes the pieces as they come
// off the stream or cut in any other way, as by a Policy that holds back the
// end of one, and every byte of the text once.
//
// Whoever parses the text does not see the escape sequences in its strings, so
// what looks for something in it goes through what Read returns, and through
// Locate back to the text. How deep the text nests makes no difference.
type Arguments struct {
	state jsonState
	// shown is set while the text up to here ends with a replacement.
	shown bool
}

// Reading is how a text that should be JSON reads from the first byte on that
// JSON does not have where it is. Up to there it reads one way.
type Reading uint8

const (
	// AsWritten takes every byte for itself, as somebody does who is shown the
	// text.
	AsWritten Reading = iota
	// AsRepaired takes what looks like an escape sequence for one, as a client does
	// that repairs what a model has written before it parses it. That of the single
	// quote is one too, which JavaScript, Python and JSONPath have and JSON has not.
	AsRepaired
)

// Redact returns piece, which follows all that a has got so far, with the
// replacements made as Event.Redact makes them in a text of FormPartial: they
// show inside of strings, and what is around these stays JSON. It does not read
// Replacement.Text. What it returns without a replacement is piece itself. more
// says that the first replacement goes on from the one that the piece before has
// ended with, so it shows only where that one has not.
//
// maxCost bounds the memory that this takes, the result included, and m, which may
// be nil, reserves that as it goes. After an error a is where it was.
func (a *Arguments) Redact(piece []byte, rs []Replacement, more bool, maxCost int64, m Memory) ([]byte, error) {
	if len(piece) == 0 {
		return piece, nil
	}
	d := redaction{budget: &budget{max: maxCost, memory: m}}
	out, shown := piece, false
	if len(rs) > 0 {
		ranges, err := d.placed(piece, rs)
		if err != nil {
			return nil, err
		}
		if ranges, shown, err = keepPartial(d.budget, piece, a.state, a.shown && more, ranges); err != nil {
			return nil, err
		}
		if out, err = d.spliced(piece, ranges); err != nil {
			return nil, err
		}
	}
	for _, c := range piece {
		a.state = a.state.next(c)
	}
	a.shown = shown
	return out, nil
}

// Read returns what text, which follows all that a has got so far, reads as to
// whoever parses it: in strings the characters that escape sequences stand for,
// and everything else as it is written. Half a surrogate pair reads as U+FFFD. The
// result is text itself without an escape sequence, and otherwise in buf, for which
// len(text) bytes are enough.
//
// n is how many bytes of text it has read: all but an escape sequence at the end
// that has not arrived as a whole, or whose other half may follow. With last
// nothing follows, and all is read. Both readings have the same n, and two says
// that text reads in two ways. a stays where it is.
func (a *Arguments) Read(buf, text []byte, as Reading, last bool) (reads []byte, n int, two bool) {
	e := escapes{text: text, as: as, state: a.state, last: last}
	reads, from := buf[:0], 0
	for e.next() {
		reads = utf8.AppendRune(append(reads, text[from:e.from]...), e.char)
		from = e.at
	}
	if from == 0 {
		return text[:e.at], e.at, e.two
	}
	return append(reads, text[from:e.at]...), e.at, e.two
}

// Cut returns the last place up to at, where a character of text starts, that is
// not inside of an escape sequence, and how many bytes what is before it reads as.
// a stays where it is.
func (a *Arguments) Cut(text []byte, as Reading, at int) (place, reads int) {
	e := escapes{text: text, as: as, state: a.state, last: true}
	ahead := 0
	for e.next() && e.from < at {
		if e.at > at {
			at = e.from
			break
		}
		ahead += e.at - e.from - utf8.RuneLen(e.char)
	}
	return at, at - ahead
}

// Locate moves the replacements rs, which have places in what text reads as
// (Read), to their places in text itself. One that starts or ends inside of a
// character that an escape sequence stands for takes in all of it. rs are in the
// order of their places, none over another, and a stays where it is.
func (a *Arguments) Locate(text []byte, as Reading, rs []Replacement) {
	e := escapes{text: text, as: as, state: a.state, last: true}
	more := e.next()
	// ahead is how much further a place in text is than in what it reads as, from
	// the last escape sequence on up to the one at hand.
	ahead := 0
	place := func(at int, end bool) int {
		for more && at+ahead >= e.from+utf8.RuneLen(e.char) {
			ahead += e.at - e.from - utf8.RuneLen(e.char)
			more = e.next()
		}
		switch {
		case !more || at+ahead <= e.from:
			return at + ahead
		case end:
			return e.at
		default:
			return e.from
		}
	}
	for i := range rs {
		rs[i].From = place(rs[i].From, false)
		rs[i].To = place(rs[i].To, true)
	}
}

// escapes goes through the escape sequences in the strings of a JSON text, or of
// a piece of one, and from the first byte on that JSON does not have through those
// that the reading has. Two that make a surrogate pair are one.
type escapes struct {
	text []byte
	as   Reading
	// at is up to where the text is read, which is the end of the escape sequence
	// at hand, and state is that of the text there.
	at    int
	state jsonState
	// last says that nothing follows the text.
	last bool
	// from is where the escape sequence at hand starts, and char what it stands
	// for.
	from int
	char rune
	// two is set behind an escape sequence that only one of the readings has.
	two bool
}

// next goes on to the next escape sequence. It returns false behind the last one,
// where all of the text is read but one that may go on behind it.
func (e *escapes) next() bool {
	for {
		n := bytes.IndexByte(e.text[e.at:], '\\')
		if n < 0 {
			break
		}
		if e.state.at != jsonPlain {
			for _, c := range e.text[e.at : e.at+n] {
				e.state = e.state.next(c)
			}
		}
		e.at += n
		after := e.state.next('\\')
		if e.state.at == jsonText || after.at == jsonPlain {
			char, n := escape(e.text[e.at:], e.last)
			if n < 0 {
				return false
			}
			single := bytes.HasPrefix(e.text[e.at:], []byte(`\'`))
			if single {
				char, n = '\'', 2
			}
			if n > 0 {
				e.from, e.at, e.char = e.at, e.at+n, char
				if e.state.at == jsonText && !single {
					return true
				}
				// JSON does not have it here.
				e.state, e.two = after.next(e.text[e.from+1]), true
				if e.as == AsRepaired {
					return true
				}
				continue
			}
		}
		e.state = after
		e.at++
	}
	e.at = len(e.text)
	return false
}

// escape returns the character that the escape sequence stands for which text
// starts with, and how long it is: 0 for one that JSON does not have, and -1 for
// one that may go on behind text, unless last says that nothing does.
func escape(text []byte, last bool) (char rune, n int) {
	if len(text) > 1 && text[1] != 'u' {
		const letters, chars = `"\/bfnrt`, "\"\\/\b\f\n\r\t"
		i := strings.IndexByte(letters, text[1])
		if i < 0 {
			return 0, 0
		}
		return rune(chars[i]), 2
	}
	unit, ok := hexUnit(text)
	switch {
	case !ok && !last && opensUnit(text):
		return 0, -1
	case !ok:
		return 0, 0
	case unit < 0xD800 || unit > 0xDFFF:
		return unit, 6
	case unit < 0xDC00:
		low, ok := hexUnit(text[6:])
		if ok && low >= 0xDC00 && low <= 0xDFFF {
			return utf16.DecodeRune(unit, low), 12
		}
		if !ok && !last && opensLow(text[6:]) {
			return 0, -1
		}
	}
	return utf8.RuneError, 6
}

// opensUnit reports whether text is the beginning of a \u escape and no more.
func opensUnit(text []byte) bool {
	for i, c := range text {
		if i == 0 && c != '\\' || i == 1 && c != 'u' || i > 1 && !isDigit(c) && (c|0x20 < 'a' || c|0x20 > 'f') {
			return false
		}
	}
	return len(text) < 6
}

// opensLow is opensUnit for the second half of a surrogate pair, DC00 to DFFF.
func opensLow(text []byte) bool {
	return opensUnit(text) && (len(text) < 3 || text[2]|0x20 == 'd') && (len(text) < 4 || text[3]|0x20 >= 'c')
}
