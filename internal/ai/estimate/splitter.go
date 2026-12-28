// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package estimate

import "unicode/utf8"

// maxPiece is how many bytes the longest piece has that is encoded: 1 KiB
// (target). A longer one counts by its length
// (docs/architecture/06-ai-llm-gateway.md "Authoritative usage and
// estimates").
const maxPiece = 1 << 10

// keep is how many bytes a splitter holds of each portion of the open
// piece: those of the longest piece that is encoded and one character more,
// which may turn out to belong to the piece after it.
const keep = maxPiece + utf8.UTFMax

// state says what the open piece of a splitter is.
type state uint8

const (
	// closed is no open piece.
	closed state = iota
	// blank is a run of whitespace. Its head ends with its last line break.
	blank
	// prefix is one symbol without a space before it. A letter after it
	// makes it the first character of a word.
	prefix
	// symbols is a run of symbols, or a space and symbols.
	symbols
	// lines is a run of symbols and the line breaks and slashes after it.
	lines
	// digits is one to three digits.
	digits
	// capital is a word without a lower-case letter. Its head ends with its
	// last character that counts as either case.
	capital
	// word is a word with a lower-case letter, all of it head.
	word
	// quoted is a word, all of it head, and an apostrophe, which may start
	// one of the endings that belong to a word, such as 's and 're.
	quoted
)

// splitter cuts text into the pieces that o200k_base encodes one by one.
// The text arrives in slices that may end anywhere, even inside a
// character, and how it is sliced never changes the pieces: one stays open
// until the text after it settles where it ends. Of the open piece the
// splitter holds about 2 KiB at most.
//
// Pieces are the matches of the encoding's split pattern, whose first
// alternative that matches wins and takes as much as it can:
//
//	[^\r\n\p{L}\p{N}]?[\p{Lu}\p{Lt}\p{Lm}\p{Lo}\p{M}]*[\p{Ll}\p{Lm}\p{Lo}\p{M}]+(?i:'s|'t|'re|'ve|'m|'ll|'d)?
//	[^\r\n\p{L}\p{N}]?[\p{Lu}\p{Lt}\p{Lm}\p{Lo}\p{M}]+[\p{Ll}\p{Lm}\p{Lo}\p{M}]*(?i:'s|'t|'re|'ve|'m|'ll|'d)?
//	\p{N}{1,3}
//	 ?[^\s\p{L}\p{N}]+[\r\n/]*
//	\s*[\r\n]+
//	\s+(?!\S)
//	\s+
type splitter struct {
	classes *classes
	// piece gets each piece once it is closed: its size in bytes, and its
	// content when that is at most maxPiece bytes.
	piece func(size int, content []byte)

	state state
	// head and tail are the lengths of the two portions of the open piece.
	// What follows settles whether they are one piece, or two, or whether
	// the end of the tail belongs to the piece after it.
	head, tail int
	// held is the content of the head and then that of the tail, each only
	// while it has at most keep bytes.
	held []byte
	// last is the last character of the tail of a blank.
	last []byte
	// digits is how many digits the open piece has.
	digits int
	// ending is the letter after the apostrophe of a quoted word, 0 before
	// it arrives.
	ending byte
	// partial is a character whose last bytes have not arrived.
	partial []byte
}

// write takes the next slice of the text.
func (s *splitter) write(text []byte) {
	for len(s.partial) > 0 && len(text) > 0 {
		s.partial = append(s.partial, text[0])
		text = text[1:]
		if utf8.FullRune(s.partial) {
			s.takePartial()
		}
	}
	for i := 0; i < len(text); {
		if c := text[i]; c < utf8.RuneSelf {
			end := i + 1
			if s.state == word && isLower(c) {
				// Most of a text is this, so it goes a run at a time.
				for end < len(text) && isLower(text[end]) {
					end++
				}
			}
			s.next(s.classes.bmp[c], text[i:end])
			i = end
			continue
		}
		char, size := utf8.DecodeRune(text[i:])
		class := symbol
		if char != utf8.RuneError || size > 1 {
			class = s.classes.of(char)
		} else if !utf8.FullRune(text[i:]) {
			s.partial = append(s.partial, text[i:]...)
			return
		}
		s.next(class, text[i:i+size])
		i += size
	}
}

// isLower reports whether c is a lower-case ASCII letter.
func isLower(c byte) bool { return 'a' <= c && c <= 'z' }

// takePartial takes the character in partial or, when it is not valid
// UTF-8, its first byte as a symbol and the bytes after that anew.
func (s *splitter) takePartial() {
	var b [utf8.UTFMax]byte
	n := copy(b[:], s.partial)
	s.partial = s.partial[:0]
	if char, size := utf8.DecodeRune(b[:n]); char != utf8.RuneError || size > 1 {
		s.next(s.classes.of(char), b[:n])
		return
	}
	s.next(symbol, b[:1])
	s.write(b[1:n])
}

// flush ends the text. What is written next is a text of its own.
func (s *splitter) flush() {
	for len(s.partial) > 0 {
		s.takePartial()
	}
	for s.state != closed {
		s.close()
	}
}

// long returns how many bytes of the open piece are sure to belong to a
// piece longer than maxPiece, whatever follows them.
func (s *splitter) long() int {
	n := 0
	if s.head > maxPiece {
		n = s.head
	}
	tail := s.tail
	if s.state == blank {
		tail -= len(s.last)
	}
	if tail > maxPiece {
		n += tail
	}
	return n
}

// next takes the next character of the text, of the class c, or, inside a
// word, a run of lower-case letters.
func (s *splitter) next(c class, char []byte) {
	for s.state != closed {
		if s.join(c, char) {
			return
		}
		s.close()
	}
	switch {
	case c.inWord():
		s.letter(c, char)
	case c == number:
		s.state, s.digits = digits, 0
		s.join(c, char)
	case c == symbol:
		s.state = prefix
		s.add(char)
	default:
		s.state = blank
		s.join(c, char)
	}
}

// join takes a character into the open piece, or reports that the piece
// ends before it.
func (s *splitter) join(c class, char []byte) bool {
	switch s.state {
	case blank:
		return s.joinBlank(c, char)
	case prefix, symbols:
		switch {
		case s.state == prefix && c.inWord():
			s.letter(c, char)
		case c == symbol || c == combining:
			s.state = symbols
			s.add(char)
		case c == newline:
			s.state = lines
			s.add(char)
		default:
			return false
		}
		return true
	case lines:
		if c != newline && char[0] != '/' {
			return false
		}
		s.add(char)
		return true
	case digits:
		if c != number || s.digits == 3 {
			return false
		}
		s.digits++
		s.add(char)
		return true
	case capital:
		if c.inWord() {
			s.letter(c, char)
			return true
		}
		if s.tail > 0 {
			// The upper-case letters after the last caseless one are a word
			// of their own.
			s.closeHead()
			s.settle()
		}
		return s.quote(char)
	case word:
		if c.inWord() && c != upper {
			s.add(char)
			s.settle()
			return true
		}
		return s.quote(char)
	case quoted:
		return s.joinEnding(char)
	default:
		return false
	}
}

// letter takes a character of a word without a lower-case letter so far,
// which it may start.
func (s *splitter) letter(c class, char []byte) {
	s.state = capital
	s.add(char)
	if c == upper {
		return
	}
	s.settle()
	if c == lower {
		s.state = word
	}
}

// joinBlank takes a character after whitespace. One that is no whitespace
// takes the last character before it into its own piece when it is a
// letter, or a symbol after a space.
func (s *splitter) joinBlank(c class, char []byte) bool {
	if c == newline {
		s.add(char)
		s.settle()
		return true
	}
	if c == space {
		s.add(char)
		s.last = append(s.last[:0], char...)
		return true
	}
	s.closeHead()
	if s.tail == 0 {
		return false
	}
	s.tail -= len(s.last)
	s.closeTail()
	s.add(s.last)
	switch {
	case c.inWord():
		s.letter(c, char)
	case c == symbol && s.last[0] == ' ':
		s.state = symbols
		s.add(char)
	default:
		return false
	}
	return true
}

// quote takes the apostrophe after a word, and reports whether char is one.
func (s *splitter) quote(char []byte) bool {
	if char[0] != '\'' {
		return false
	}
	s.state, s.ending = quoted, 0
	return true
}

// joinEnding takes a character after the apostrophe of a quoted word, or
// reports that they are no ending of it. Case does not matter, and the long
// s is an s.
func (s *splitter) joinEnding(char []byte) bool {
	c := char[0] | 0x20
	switch {
	case s.ending != 0:
		if second := s.ending | 0x20; second == 'l' && c != 'l' || second != 'l' && c != 'e' {
			return false
		}
		s.add([]byte{'\'', s.ending})
	case c == 'r' || c == 'v' || c == 'l':
		s.ending = char[0]
		return true
	case c == 's' || c == 't' || c == 'm' || c == 'd' || string(char) == "ſ":
		s.add([]byte{'\''})
	default:
		return false
	}
	s.add(char)
	s.settle()
	s.state = word
	s.close()
	return true
}

// add puts text at the end of the tail.
func (s *splitter) add(text []byte) {
	s.tail += len(text)
	if s.tail <= keep {
		s.held = append(s.held, text...)
	}
}

// settle makes the tail part of the head.
func (s *splitter) settle() {
	s.head += s.tail
	s.tail = 0
	if s.head > keep {
		s.held = s.held[:0]
	}
}

// close ends the open piece. After a word the apostrophe that started no
// ending opens a piece of its own.
func (s *splitter) close() {
	apostrophe := s.state == quoted
	s.closeHead()
	s.closeTail()
	s.state = closed
	if apostrophe {
		s.next(symbol, []byte{'\''})
		if s.ending != 0 {
			s.next(s.classes.bmp[s.ending], []byte{s.ending})
		}
	}
}

// closeHead makes the head a piece.
func (s *splitter) closeHead() {
	n := 0
	if s.head <= keep {
		n = s.head
	}
	s.yield(s.head, s.held[:n])
	s.held = append(s.held[:0], s.held[n:]...)
	s.head = 0
}

// closeTail makes the tail a piece, after which nothing is held.
func (s *splitter) closeTail() {
	s.yield(s.tail, s.held)
	s.held = s.held[:0]
	s.tail = 0
}

// yield hands out a piece of size bytes, if it has any, which start held
// unless it is longer than maxPiece.
func (s *splitter) yield(size int, held []byte) {
	switch {
	case size > maxPiece:
		s.piece(size, nil)
	case size > 0:
		s.piece(size, held[:size])
	}
}
