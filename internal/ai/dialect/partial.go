// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package dialect

import (
	"bytes"
	"strings"
	"unicode/utf8"
)

// jsonState is where the next byte sits of a JSON text that arrives in
// pieces. The zero value is the start of a text.
//
// It follows the text however deep that nests, and always takes the same few
// bytes, since a model may write as many brackets as it likes. So it remembers
// of the innermost open values alone whether they are objects or arrays. When a
// text comes back to one that it has forgotten, it learns that again from what
// follows: a text that is JSON has the state that it would have with a longer
// memory, and of one that is not, only a bracket that closes the wrong kind of a
// forgotten value goes unnoticed.
type jsonState struct {
	at jsonPlace
	// then is the place behind the string at hand: jsonNext for a value, jsonColon
	// for the name of a member, and jsonEnd for one that may be either.
	then jsonPlace
	// known is of how many of the innermost open values objects says what they
	// are, each inside of the next one: bit 0 is set where the innermost one is an
	// object.
	known   uint8
	objects uint64
	// depth is the number of objects and arrays that are open.
	depth uint64
}

// maxKnown is the most that jsonState.known can be.
const maxKnown = 64

// jsonPlace is a place in the grammar of JSON.
type jsonPlace uint8

const (
	// jsonValue expects a value, and jsonFirst one or the end of the array
	// that has just begun.
	jsonValue jsonPlace = iota
	jsonFirst
	// jsonName expects the name of a member, and jsonFirstName one or the end
	// of the object that has just begun.
	jsonName
	jsonFirstName
	jsonColon
	// jsonNext follows a value. Nothing but space follows the outermost one.
	jsonNext
	// jsonEither follows a comma inside of a value of which nobody remembers
	// whether it is an object or an array, so it expects a name or a value, and
	// jsonEnd a string there, which was one or the other.
	jsonEither
	jsonEnd
	// jsonText is inside of a string, and jsonEscape after a backslash there.
	// The four behind it expect one of the digits of a \u escape.
	jsonText
	jsonEscape
	jsonHex1
	jsonHex2
	jsonHex3
	jsonHex4
	// The places inside of a number are named for what came last.
	jsonMinus
	jsonZero
	jsonInteger
	jsonPoint
	jsonFraction
	jsonE
	jsonSign
	jsonExponent
	// jsonPlain follows a byte that JSON does not have where it was. From
	// there on the text is no JSON but plain text, for good.
	jsonPlain
	// jsonLiteral and all after it are inside of true, false and null: the
	// place jsonLiteral+i expects the byte i of literals.
	jsonLiteral
)

// literals are the words of JSON.
const literals = "true false null "

// next returns the state after c.
func (s jsonState) next(c byte) jsonState {
	switch {
	case s.at == jsonPlain:
	case s.at == jsonText:
		switch {
		case c == '"':
			s.at, s.then = s.then, jsonValue
		case c == '\\':
			s.at = jsonEscape
		case c < ' ':
			s.at = jsonPlain
		}
	case s.at == jsonEscape:
		switch {
		case c == 'u':
			s.at = jsonHex1
		case strings.IndexByte(`"\/bfnrt`, c) >= 0:
			s.at = jsonText
		default:
			s.at = jsonPlain
		}
	case s.at >= jsonHex1 && s.at <= jsonHex4:
		switch {
		case !isDigit(c) && (c|0x20 < 'a' || c|0x20 > 'f'):
			s.at = jsonPlain
		case s.at == jsonHex4:
			s.at = jsonText
		default:
			s.at++
		}
	case s.at >= jsonLiteral:
		rest := literals[s.at-jsonLiteral:]
		switch {
		case rest[0] != c:
			s.at = jsonPlain
		case rest[1] == ' ':
			s.at = jsonNext
		default:
			s.at++
		}
	case s.at >= jsonMinus:
		if s.at = s.at.digits(c); s.at == jsonNext {
			return s.outside(c)
		}
	default:
		return s.outside(c)
	}
	return s
}

// digits returns the place after c inside of a number: jsonNext for one that
// ends before c, and jsonPlain for one that c breaks.
func (p jsonPlace) digits(c byte) jsonPlace {
	switch p {
	case jsonMinus:
		if c == '0' {
			return jsonZero
		}
		if isDigit(c) {
			return jsonInteger
		}
		return jsonPlain
	case jsonPoint:
		if isDigit(c) {
			return jsonFraction
		}
		return jsonPlain
	case jsonE:
		if c == '+' || c == '-' {
			return jsonSign
		}
		fallthrough
	case jsonSign:
		if isDigit(c) {
			return jsonExponent
		}
		return jsonPlain
	case jsonExponent:
		if isDigit(c) {
			return p
		}
		return jsonNext
	default:
		// The digits before the exponent.
		switch {
		case isDigit(c) && p != jsonZero:
			return p
		case c|0x20 == 'e':
			return jsonE
		case c == '.' && p != jsonFraction:
			return jsonPoint
		}
		return jsonNext
	}
}

// outside returns the state after c where c is in no string, number or
// literal.
func (s jsonState) outside(c byte) jsonState {
	if isSpace(c) {
		return s
	}
	switch {
	case s.at == jsonEither && c != '"':
		// Only an array has something else than a string behind a comma.
		s.at, s.known = jsonValue, 1
	case s.at == jsonEnd && c == ':':
		s.at, s.known, s.objects = jsonColon, 1, 1
	case s.at == jsonEnd:
		s.at, s.known = jsonNext, 1
	}
	value := s.at == jsonValue || s.at == jsonFirst
	name := s.at == jsonName || s.at == jsonFirstName
	switch {
	case c == '"' && value:
		s.at, s.then = jsonText, jsonNext
	case c == '"' && name:
		s.at, s.then = jsonText, jsonColon
	case c == '"' && s.at == jsonEither:
		s.at, s.then = jsonText, jsonEnd
	case (c == '{' || c == '[') && value:
		s.depth++
		s.known = min(s.known+1, maxKnown)
		s.objects <<= 1
		if s.at = jsonFirst; c == '{' {
			s.at = jsonFirstName
			s.objects |= 1
		}
	case c == '}' && s.object() && (s.at == jsonFirstName || s.at == jsonNext),
		c == ']' && s.array() && (s.at == jsonFirst || s.at == jsonNext):
		s.at = jsonNext
		s.depth--
		s.known = max(s.known, 1) - 1
		s.objects >>= 1
	case c == ',' && s.at == jsonNext && s.object() && s.array():
		s.at = jsonEither
	case c == ',' && s.at == jsonNext && s.object():
		s.at = jsonName
	case c == ',' && s.at == jsonNext && s.array():
		s.at = jsonValue
	case c == ':' && s.at == jsonColon:
		s.at = jsonValue
	case c == '-' && value:
		s.at = jsonMinus
	case c == '0' && value:
		s.at = jsonZero
	case isDigit(c) && value:
		s.at = jsonInteger
	case (c == 't' || c == 'f' || c == 'n') && value:
		s.at = jsonLiteral + jsonPlace(strings.IndexByte(literals, c)) + 1 //nolint:gosec // an offset into literals
	default:
		s.at = jsonPlain
	}
	return s
}

// object reports whether the innermost open value is an object, and array
// whether it is an array. A forgotten one may be both.
func (s jsonState) object() bool { return s.depth > 0 && (s.known == 0 || s.objects&1 == 1) }
func (s jsonState) array() bool  { return s.depth > 0 && s.objects&1 == 0 }

// quoted reports whether the next byte is inside of a string.
func (s jsonState) quoted() bool { return s.at >= jsonText && s.at <= jsonHex4 }

// inside reports whether the next byte is inside of a number or a literal, or
// at the end of a number.
func (s jsonState) inside() bool { return s.at >= jsonMinus && s.at != jsonPlain }

// ends reports whether a number or a literal can end here.
func (s jsonState) ends() bool {
	switch s.at {
	case jsonNext, jsonZero, jsonInteger, jsonFraction, jsonExponent:
		return true
	default:
		return false
	}
}

func isDigit(c byte) bool { return c >= '0' && c <= '9' }

// jsonDelimiters are the bytes that end a number or a literal.
const jsonDelimiters = "{}[]:,\" \t\r\n"

// token returns the length of what text starts with: a delimiter, a number, a
// literal or whatever else reaches up to the next delimiter, or in a string
// one character, one escape sequence or one surrogate pair. A piece may have
// the end or the beginning of a token only.
func (s jsonState) token(text []byte) int {
	left := 0
	switch {
	case s.at == jsonEscape && text[0] == 'u':
		left = 5
	case s.at == jsonEscape:
		left = 1
	case s.at > jsonEscape && s.at <= jsonHex4:
		left = int(jsonHex4-s.at) + 1
	case s.at == jsonText && text[0] == '\\':
		if left = 2; len(text) > 1 && text[1] == 'u' {
			left = 6
		}
		if high, ok := hexUnit(text); ok && high >= 0xD800 && high < 0xDC00 {
			if low, ok := hexUnit(text[left:]); ok && low >= 0xDC00 && low <= 0xDFFF {
				left *= 2
			}
		}
	case s.at == jsonText:
		_, left = utf8.DecodeRune(text)
	default:
		if left = bytes.IndexAny(text, jsonDelimiters); left < 0 {
			left = len(text)
		}
		left = max(left, 1)
	}
	return min(left, len(text))
}

// keepPartial returns what a redaction replaces in a piece of a JSON text that
// starts in state s, given the matches in it. The piece still leads from the
// state it starts in to the one that the next piece starts in, so the text
// stays the JSON that it was, and nothing that a match covers stays but what
// says nothing:
//
//   - The punctuation, the quotes and the space around it stay.
//   - What is covered of a string gives way to the replacement, by whole
//     characters and escape sequences. Of an escape sequence that goes on in
//     the next piece, or comes from the one before, the place is kept by one
//     for a space or a slash.
//   - A number and a literal that the piece has whole are known for what they
//     are: true, false and null stay, and the digits of a number become ones.
//   - One that goes over the border of the piece may still turn out to be some
//     other word. Its part becomes a 1 or null, whatever it was, and the rest
//     of true, false or null where the client has its first letters.
//   - From the first byte on that JSON does not have there, the text is plain,
//     and matches give way as they are.
//
// The one thing that can break is a literal, or a number with a signed
// exponent, that two pieces share and of which a match covers the first part
// only: the client gets a text that does not parse, and no byte of the match.
//
// shown says that a match which starts with the piece goes on from the one
// before, where the client has its replacement in the text that goes on here: it
// gets no other there. What it returns as after says that of the next piece.
//
// What it takes goes on the budget b, and it overwrites matches.
func keepPartial(b *budget, text []byte, s jsonState, shown bool, matches []textRange) (out []textRange, after bool, err error) {
	k := partialKeeper{budget: b, matches: matches[:0], shown: -1}
	if k.inside, k.err = grow(b, k.inside, len(matches), sliceSize); k.err == nil {
		k.out, k.err = grow(b, k.out, len(matches)+1, rangeSize)
	}
	if k.err != nil {
		return nil, false, k.err
	}
	for _, m := range matches {
		if m.from == m.to {
			continue
		}
		with, err := b.escaped(m.with)
		if err != nil {
			return nil, false, err
		}
		k.matches, k.inside = append(k.matches, m), append(k.inside, with)
	}
	if shown && len(k.matches) > 0 && k.matches[0].from == 0 {
		k.shown, k.out = 0, append(k.out, textRange{})
	}
	at := 0
	for at < len(text) && k.next < len(k.matches) && k.err == nil {
		end := at + s.token(text[at:])
		then := s
		for _, c := range text[at:end] {
			then = then.next(c)
		}
		word := !s.quoted() && !isDelimiter(text[at])
		if word && end < len(text) && !then.ends() {
			then.at = jsonPlain
		}
		if then.at == jsonPlain {
			break
		}
		if k.matches[k.next].from < end {
			switch {
			case word:
				k.word(text, at, end, s)
			case s.quoted() && (s.at != jsonText || text[at] != '"'):
				k.character(text, at, end, s, then)
			}
		}
		at, s = end, then
		for k.next < len(k.matches) && k.matches[k.next].to <= at {
			k.next++
		}
	}
	for ; k.next < len(k.matches) && k.err == nil; k.next++ {
		m := k.matches[k.next]
		if from := max(m.from, at); k.shows(from) {
			k.out[len(k.out)-1].to = m.to
		} else {
			k.add(from, m.to, m.with)
			k.shown = k.next
		}
	}
	if k.err != nil {
		return nil, false, k.err
	}
	last := len(k.out) - 1
	return k.out, k.shown >= 0 && k.out[last].to == len(text), nil
}

func isDelimiter(c byte) bool { return strings.IndexByte(jsonDelimiters, c) >= 0 }

// partialKeeper collects the ranges of keepPartial.
type partialKeeper struct {
	*budget
	err error
	// matches are those that are not empty, inside has their replacements as
	// they read inside of a string, and next is the first one that ends after
	// the token at hand starts.
	matches []textRange
	inside  [][]byte
	next    int

	out []textRange
	// shown is the match whose replacement the last of out ends with, or -1.
	shown int
}

// add puts with in the place of the bytes [from, to) of the piece.
func (k *partialKeeper) add(from, to int, with []byte) {
	if k.err != nil {
		return
	}
	if k.out, k.err = grow(k.budget, k.out, 1, rangeSize); k.err == nil {
		k.out = append(k.out, textRange{from, to, with})
	}
}

// shows reports whether the client has the replacement of the match at hand right
// before the byte at, behind which it gets no other.
func (k *partialKeeper) shows(at int) bool {
	return k.shown == k.next && k.out[len(k.out)-1].to == at
}

// join returns a and b as one text.
func (k *partialKeeper) join(a, b []byte) []byte {
	out, err := k.room(len(a) + len(b))
	if err != nil {
		k.err = err
		return nil
	}
	return append(append(out, a...), b...)
}

// character replaces the character or the escape sequence text[at:end], or the
// part of one, that the piece has inside of a string from state s to after.
func (k *partialKeeper) character(text []byte, at, end int, s, after jsonState) {
	last := len(k.out) - 1
	more := s.at == jsonText && k.shows(at)
	with := k.inside[k.next]
	if more {
		with = k.out[last].with
	}
	switch {
	case s.at == jsonText && after.at == jsonText:
	case s.at == jsonText:
		with = k.join(with, k.maskEscape(text[at:end], s))
	case after.at == jsonText:
		with = k.join(k.maskEscape(text[at:end], s), with)
	default:
		with = k.maskEscape(text[at:end], s)
	}
	if k.shown = -1; after.at == jsonText {
		k.shown = k.next
	}
	if more {
		k.out[last].to, k.out[last].with = end, with
		return
	}
	k.add(at, end, with)
}

// maskEscape returns what stands for raw, an escape sequence or a part of one
// that starts in state s: the same part of \u0020, or of \/ where raw is no \u
// escape.
func (k *partialKeeper) maskEscape(raw []byte, s jsonState) []byte {
	out := k.join(raw, nil)
	for i, c := range out {
		switch {
		case s.at == jsonText, s.at == jsonEscape && c == 'u':
		case s.at == jsonEscape:
			out[i] = '/'
		default:
			out[i] = "0020"[s.at-jsonHex1]
		}
		s = s.next(c)
	}
	return out
}

// word replaces the number or the literal text[at:end], or the part of one that
// the piece has, which starts in state s.
func (k *partialKeeper) word(text []byte, at, end int, s jsonState) {
	begins, stops := !s.inside(), end < len(text)
	literal := s.at >= jsonLiteral || begins && strings.IndexByte("tfn", text[at]) >= 0
	from, word := at, "1"
	switch {
	case begins && stops && literal:
		return
	case begins && stops:
		digits := k.join(text[at:end], nil)
		for _, m := range k.matches[k.next:] {
			if m.from >= end || k.err != nil {
				break
			}
			for i := max(m.from, at); i < min(m.to, end); i++ {
				if isDigit(text[i]) {
					digits[i-at] = '1'
				}
			}
		}
		k.add(at, end, digits)
		k.shown = -1
		return
	case literal && begins:
		word = "null"
	case literal:
		word = ""
		// A match from the start of the piece on comes from the one before,
		// where the first part of the word has become null. Any other finds
		// that part with the client, which gets the rest of the word too.
		if from = k.matches[k.next].from; from > at {
			if stops {
				return
			}
			rest := literals[int(s.at-jsonLiteral)+from-at:]
			word = rest[:strings.IndexByte(rest, ' ')]
		}
		from = max(from, at)
	case s.at == jsonZero:
		// No digit may follow the zero.
		word = ".1"
	}
	k.add(from, end, k.join([]byte(word), nil))
	k.shown = -1
}
