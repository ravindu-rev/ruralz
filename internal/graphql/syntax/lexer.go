// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package syntax

import (
	"iter"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/ravindu-rev/ruralz/internal/jsonval"
)

// kind is the kind of a token.
type kind uint8

const (
	// kEOF is the end of the text.
	kEOF kind = iota
	kBang
	kDollar
	kAmp
	kParenL
	kParenR
	kSpread
	kColon
	kEquals
	kAt
	kBracketL
	kBracketR
	kBraceL
	kPipe
	kBraceR
	kName
	kInt
	kFloat
	kString
	kBlock
	// kCut is a token that the end of a partial text may have cut short.
	kCut
)

// String describes k in an error: a punctuator as it is written, any other
// kind in words, never the text of a token.
func (k kind) String() string {
	switch k {
	case kEOF:
		return "the end of the document"
	case kBang:
		return "!"
	case kDollar:
		return "$"
	case kAmp:
		return "&"
	case kParenL:
		return "("
	case kParenR:
		return ")"
	case kSpread:
		return "..."
	case kColon:
		return ":"
	case kEquals:
		return "="
	case kAt:
		return "@"
	case kBracketL:
		return "["
	case kBracketR:
		return "]"
	case kBraceL:
		return "{"
	case kPipe:
		return "|"
	case kBraceR:
		return "}"
	case kName:
		return "a name"
	case kInt, kFloat:
		return "a number"
	case kString, kBlock:
		return "a string"
	default:
		return "a cut token"
	}
}

// token is one token: its kind and its bytes, src[start:end].
type token struct {
	kind  kind
	plain bool // a string whose value is its text between the quotes
	start int
	end   int
}

// Error is a fault of a document at a byte offset. Msg is one line in fixed
// words that never quotes the document.
type Error struct {
	Offset int
	Msg    string
}

// Error returns "graphql: <message> at offset <n>".
func (e *Error) Error() string {
	return "graphql: " + e.Msg + " at offset " + strconv.Itoa(e.Offset)
}

// fault returns an Error at the byte offset off.
func fault(off int, msg string) error { return &Error{Offset: off, Msg: msg} }

// Position is a place in a document: a line and a column, both from 1, the
// column counting characters.
type Position struct {
	Line   int
	Column int
}

// String returns the line and the column with a colon between them.
func (p Position) String() string { return strconv.Itoa(p.Line) + ":" + strconv.Itoa(p.Column) }

// PositionOf returns the position of the byte offset off in src. A line ends
// at a line feed, a carriage return or the two together. An offset past the
// end is the end.
func PositionOf(src string, off int) Position {
	off = max(0, min(off, len(src)))
	p := Position{Line: 1, Column: 1}
	start := 0
	for i := 0; i < off; i++ {
		switch src[i] {
		case '\r':
			if i+1 < len(src) && src[i+1] == '\n' {
				if i+1 == off {
					// off is between the two characters of one line end.
					continue
				}
				i++
			}
			p.Line++
			start = i + 1
		case '\n':
			p.Line++
			start = i + 1
		default:
		}
	}
	p.Column += utf8.RuneCountInString(src[start:off])
	return p
}

// Offset returns the byte offset of p in src, for which PositionOf returns p
// unless it lies between the two characters of one line end. A place past the
// end of its line is that end.
func (p Position) Offset(src string) int {
	off := 0
	for line := 1; line < p.Line; line++ {
		i := strings.IndexAny(src[off:], "\r\n")
		if i < 0 {
			return len(src)
		}
		off += i + 1
		if src[off-1] == '\r' && strings.HasPrefix(src[off:], "\n") {
			off++
		}
	}
	for column := 1; column < p.Column && off < len(src) && src[off] != '\r' && src[off] != '\n'; column++ {
		_, size := utf8.DecodeRuneInString(src[off:])
		off += size
	}
	return off
}

// lexer splits a document into tokens.
type lexer struct {
	src string
	pos int
	// max is how many tokens the text may hold, 0 for any number, and seen
	// how many were read.
	max  int
	seen int
	// partial is set for the beginning of a text, whose last token may go on
	// beyond it: such a token is a cut one.
	partial bool
}

// tooManyTokens is the message for a text with more than max tokens.
func tooManyTokens(limit int) string {
	return "the document has more than " + strconv.Itoa(limit) + " tokens"
}

// next returns the next token, after any spaces, line ends, commas, byte
// order marks and comments.
func (l *lexer) next() (token, error) {
	i, err := l.skip(l.pos)
	if err != nil {
		return token{}, err
	}
	if i == len(l.src) {
		l.pos = i
		if l.partial {
			return token{kind: kCut, start: i, end: i}, nil
		}
		return token{kind: kEOF, start: i, end: i}, nil
	}
	if l.max > 0 && l.seen == l.max {
		return token{}, fault(i, tooManyTokens(l.max))
	}
	l.seen++
	t, err := l.token(i)
	if err != nil {
		return token{}, err
	}
	l.pos = t.end
	return t, nil
}

// skip returns the offset of the first byte of the next token from i on.
func (l *lexer) skip(i int) (int, error) {
	src := l.src
	for i < len(src) {
		switch src[i] {
		case ' ', '\t', '\n', '\r', ',':
			i++
		case '#':
			for i++; i < len(src) && src[i] != '\n' && src[i] != '\r'; i++ {
				if src[i] < ' ' && src[i] != '\t' {
					return 0, fault(i, "a comment holds a control character")
				}
			}
		case 0xEF:
			if !strings.HasPrefix(src[i:], "\uFEFF") {
				return i, nil
			}
			i += len("\uFEFF")
		default:
			return i, nil
		}
	}
	return i, nil
}

// token reads the token that starts at i, where src has a byte.
func (l *lexer) token(i int) (token, error) {
	src := l.src
	c := src[i]
	if isNameStart(c) {
		j := i + 1
		for j < len(src) && isNameContinue(src[j]) {
			j++
		}
		return l.open(token{kind: kName, start: i, end: j}), nil
	}
	var k kind
	switch c {
	case '!':
		k = kBang
	case '$':
		k = kDollar
	case '&':
		k = kAmp
	case '(':
		k = kParenL
	case ')':
		k = kParenR
	case ':':
		k = kColon
	case '=':
		k = kEquals
	case '@':
		k = kAt
	case '[':
		k = kBracketL
	case ']':
		k = kBracketR
	case '{':
		k = kBraceL
	case '|':
		k = kPipe
	case '}':
		k = kBraceR
	case '.':
		if strings.HasPrefix(src[i:], "...") {
			return token{kind: kSpread, start: i, end: i + 3}, nil
		}
		if l.partial && strings.Trim(src[i:], ".") == "" {
			return token{kind: kCut, start: i, end: len(src)}, nil
		}
		return token{}, fault(i, "a lone . has no meaning here: a spread is written ...")
	case '"':
		return l.str(i)
	case '-', '0', '1', '2', '3', '4', '5', '6', '7', '8', '9':
		return l.number(i)
	default:
		if c < ' ' {
			return token{}, fault(i, "the document holds a control character")
		}
		return token{}, fault(i, "the document holds a character that starts no token")
	}
	return token{kind: k, start: i, end: i + 1}, nil
}

// open returns t, a token that ends where its characters end: cut when a
// partial text ends with it, since it may go on.
func (l *lexer) open(t token) token {
	if l.partial && t.end == len(l.src) {
		t.kind = kCut
	}
	return t
}

// number reads the number that starts at i.
func (l *lexer) number(i int) (token, error) {
	src := l.src
	t := token{kind: kInt, start: i}
	digits := func(j int) (int, bool) {
		k := j
		for k < len(src) && isDigit(src[k]) {
			k++
		}
		return k, k > j
	}
	// short is a number the text ends within, which a partial text may
	// continue.
	short := func(j int, msg string) (token, error) {
		if l.partial && j == len(src) {
			return token{kind: kCut, start: i, end: j}, nil
		}
		return token{}, fault(j, msg)
	}
	j := i
	if src[j] == '-' {
		j++
	}
	if j < len(src) && src[j] == '0' {
		j++
		if j < len(src) && isDigit(src[j]) {
			return token{}, fault(j, "a number has a digit after its leading 0")
		}
	} else {
		var ok bool
		if j, ok = digits(j); !ok {
			return short(j, "a number has no digit after its sign")
		}
	}
	if j < len(src) && src[j] == '.' {
		t.kind = kFloat
		var ok bool
		if j, ok = digits(j + 1); !ok {
			return short(j, "a number has no digit after its point")
		}
	}
	if j < len(src) && (src[j] == 'e' || src[j] == 'E') {
		t.kind = kFloat
		j++
		if j < len(src) && (src[j] == '+' || src[j] == '-') {
			j++
		}
		var ok bool
		if j, ok = digits(j); !ok {
			return short(j, "a number has no digit in its exponent")
		}
	}
	if j < len(src) && (src[j] == '.' || isNameStart(src[j])) {
		return token{}, fault(j, "a number runs into the text after it")
	}
	t.end = j
	return l.open(t), nil
}

// str reads the string that starts with the quote at i.
func (l *lexer) str(i int) (token, error) {
	src := l.src
	if strings.HasPrefix(src[i:], `"""`) {
		return l.block(i)
	}
	if l.partial && src[i:] == `""` {
		// The empty string, or the beginning of a block string.
		return token{kind: kCut, start: i, end: len(src)}, nil
	}
	t := token{kind: kString, plain: true, start: i}
	for j := i + 1; j < len(src); {
		switch c := src[j]; {
		case c == '"':
			t.end = j + 1
			return t, nil
		case c == '\\':
			t.plain = false
			_, n, msg := escape(src[j:])
			if msg != "" {
				if l.partial && cutEscape(src[j:]) {
					return token{kind: kCut, start: i, end: len(src)}, nil
				}
				return token{}, fault(j, msg)
			}
			j += n
		case c == '\n' || c == '\r':
			return token{}, fault(j, "a string runs over the end of its line")
		case c < ' ' && c != '\t':
			return token{}, fault(j, "a string holds a control character")
		default:
			j++
		}
	}
	return l.unterminated(i)
}

// block reads the block string whose opening quotes start at i.
func (l *lexer) block(i int) (token, error) {
	src := l.src
	for j := i + 3; j < len(src); {
		switch c := src[j]; {
		case c == '"' && strings.HasPrefix(src[j:], `"""`):
			return token{kind: kBlock, start: i, end: j + 3}, nil
		case c == '\\' && strings.HasPrefix(src[j:], `\"""`):
			j += 4
		case c < ' ' && c != '\t' && c != '\n' && c != '\r':
			return token{}, fault(j, "a string holds a control character")
		default:
			j++
		}
	}
	return l.unterminated(i)
}

// unterminated is the string at i that the text ends within.
func (l *lexer) unterminated(i int) (token, error) {
	if l.partial {
		return token{kind: kCut, start: i, end: len(l.src)}, nil
	}
	return token{}, fault(i, "a string has no closing quote")
}

// escape reads the escape sequence that s starts with, a backslash first,
// and returns the character it writes and its length, or why it is none.
func escape(s string) (r rune, n int, msg string) {
	const unknown = `a string holds an escape other than \" \\ \/ \b \f \n \r \t and \u`
	if len(s) < 2 {
		return 0, 0, unknown
	}
	switch s[1] {
	case '"', '\\', '/':
		return rune(s[1]), 2, ""
	case 'b':
		return '\b', 2, ""
	case 'f':
		return '\f', 2, ""
	case 'n':
		return '\n', 2, ""
	case 'r':
		return '\r', 2, ""
	case 't':
		return '\t', 2, ""
	case 'u':
	default:
		return 0, 0, unknown
	}
	const (
		digits    = `a string holds a \u escape without its hexadecimal digits`
		character = `a string holds a \u escape of no Unicode character`
	)
	if strings.HasPrefix(s, `\u{`) {
		v, i := rune(0), 3
		for ; i < len(s) && s[i] != '}'; i++ {
			d, ok := hexDigit(s[i])
			if !ok {
				return 0, 0, digits
			}
			if v = v<<4 | d; v > utf8.MaxRune {
				return 0, 0, character
			}
		}
		switch {
		case i == 3 || i == len(s):
			return 0, 0, digits
		case !utf8.ValidRune(v):
			return 0, 0, character
		default:
			return v, i + 1, ""
		}
	}
	v, ok := hex4(s, 2)
	switch {
	case !ok:
		return 0, 0, digits
	case v < surrogateHigh || v > surrogateEnd:
		return v, 6, ""
	case v >= surrogateLow:
		return 0, 0, character
	default:
	}
	// The first half of a character beyond U+FFFF: the second one follows.
	if !strings.HasPrefix(s[6:], `\u`) {
		return 0, 0, character
	}
	low, ok := hex4(s, 8)
	if !ok || low < surrogateLow || low > surrogateEnd {
		return 0, 0, character
	}
	return 0x10000 + (v-surrogateHigh)<<10 + (low - surrogateLow), 12, ""
}

// The UTF-16 surrogates: the first halves from surrogateHigh, the second
// halves from surrogateLow, both up to surrogateEnd.
const (
	surrogateHigh = 0xD800
	surrogateLow  = 0xDC00
	surrogateEnd  = 0xDFFF
)

// cutEscape reports whether s, the rest of a partial text from a backslash
// on, may be the beginning of an escape sequence.
func cutEscape(s string) bool {
	if len(s) < 2 {
		return true
	}
	if s[1] != 'u' {
		return false
	}
	rest := s[2:]
	if strings.HasPrefix(rest, "{") {
		rest = rest[1:]
		for i := range len(rest) {
			if _, ok := hexDigit(rest[i]); !ok {
				return false
			}
		}
		// Longer than any character's digits: leading zeros may go on.
		return true
	}
	// Up to two halves of six characters each.
	const form = `\uXXXX\uXXXX`
	if len(s) >= len(form) {
		return false
	}
	for i := range len(s) {
		switch form[i] {
		case 'X':
			if _, ok := hexDigit(s[i]); !ok {
				return false
			}
		default:
			if s[i] != form[i] {
				return false
			}
		}
	}
	return true
}

// hex4 returns the value of the four hexadecimal digits at s[i:].
func hex4(s string, i int) (rune, bool) {
	if len(s) < i+4 {
		return 0, false
	}
	v := rune(0)
	for _, c := range []byte(s[i : i+4]) {
		d, ok := hexDigit(c)
		if !ok {
			return 0, false
		}
		v = v<<4 | d
	}
	return v, true
}

// hexDigit returns the value of the hexadecimal digit c.
func hexDigit(c byte) (rune, bool) {
	switch {
	case isDigit(c):
		return rune(c - '0'), true
	case c >= 'a' && c <= 'f':
		return rune(c-'a') + 10, true
	case c >= 'A' && c <= 'F':
		return rune(c-'A') + 10, true
	default:
		return 0, false
	}
}

func isDigit(c byte) bool { return c >= '0' && c <= '9' }

func isNameStart(c byte) bool {
	return c == '_' || c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z'
}

func isNameContinue(c byte) bool { return isNameStart(c) || isDigit(c) }

// IsName reports whether s is a GraphQL name.
func IsName(s string) bool {
	if s == "" || !isNameStart(s[0]) {
		return false
	}
	for i := 1; i < len(s); i++ {
		if !isNameContinue(s[i]) {
			return false
		}
	}
	return true
}

// stringText returns the value of the string token t of src: a part of src where
// that has it as it is, and else a text of its own, whose memory is reserved in m
// before it is made.
func stringText(m *jsonval.Meter, src string, t token) (string, error) {
	if t.kind == kBlock {
		return blockText(m, src[t.start+3:t.end-3])
	}
	raw := src[t.start+1 : t.end-1]
	if t.plain {
		return raw, nil
	}
	size := len(raw)
	for at := toEscape(raw, 0); at < len(raw); {
		r, n, _ := escape(raw[at:])
		size += utf8.RuneLen(r) - n
		at = toEscape(raw, at+n)
	}
	return written(m, size, func(b *strings.Builder) {
		for from := 0; ; {
			at := toEscape(raw, from)
			b.WriteString(raw[from:at])
			if at == len(raw) {
				return
			}
			r, n, _ := escape(raw[at:])
			b.WriteRune(r)
			from = at + n
		}
	})
}

// toEscape returns the offset of the first escape sequence of raw from the offset
// from on, or its end.
func toEscape(raw string, from int) int {
	if n := strings.IndexByte(raw[from:], '\\'); n >= 0 {
		return from + n
	}
	return len(raw)
}

// written returns the text of size bytes that write writes, whose memory is
// reserved in m first.
func written(m *jsonval.Meter, size int, write func(b *strings.Builder)) (string, error) {
	if err := m.Reserve(jsonval.AllocSize(int64(size), false)); err != nil {
		return "", err
	}
	var b strings.Builder
	b.Grow(size)
	write(&b)
	return b.String(), nil
}

// blockText returns the value of a block string from its text between the quotes,
// as stringText does.
func blockText(m *jsonval.Meter, raw string) (string, error) {
	parts := blockParts(raw)
	size, n, last := 0, 0, ""
	for part := range parts {
		size, n, last = size+len(part), n+1, part
	}
	if n <= 1 {
		return last, nil
	}
	return written(m, size, func(b *strings.Builder) {
		for part := range parts {
			b.WriteString(part)
		}
	})
}

// blockParts yields the value of a block string, whose text between the quotes is
// raw, in parts: its lines with a line feed between them, without the indentation
// that they share, the first one aside, and without the blank lines at its
// beginning and end. It keeps no list of the lines, since that would take many
// times what the text does where they are short.
func blockParts(raw string) iter.Seq[string] {
	const quotes = `\"""`
	// indent is what the lines share, and first and last are the ones between
	// which the value lies.
	indent, first, last := 0, -1, -1
	for i, l := range lines(raw) {
		n := indentation(l)
		if n == len(l) {
			continue
		}
		if i > 0 && (last <= 0 || n < indent) {
			indent = n
		}
		if last = i; first < 0 {
			first = i
		}
	}
	quoted := strings.Contains(raw, quotes)
	return func(yield func(string) bool) {
		for i, l := range lines(raw) {
			if i > last {
				return
			}
			if i < first {
				continue
			}
			if i > first && !yield("\n") {
				return
			}
			if i > 0 {
				l = l[min(indent, len(l)):]
			}
			for quoted {
				before, after, found := strings.Cut(l, quotes)
				if !found {
					break
				}
				if !yield(before) || !yield(quotes[1:]) {
					return
				}
				l = after
			}
			if !yield(l) {
				return
			}
		}
	}
}

// lines yields the lines of s, of which there is one at least, without their ends,
// and the number of each from 0 on.
func lines(s string) iter.Seq2[int, string] {
	return func(yield func(int, string) bool) {
		for i := 0; ; i++ {
			end := 0
			for end < len(s) && s[end] != '\n' && s[end] != '\r' {
				end++
			}
			if !yield(i, s[:end]) || end == len(s) {
				return
			}
			if strings.HasPrefix(s[end:], "\r\n") {
				end++
			}
			s = s[end+1:]
		}
	}
}

// indentation counts the spaces and tabs s starts with.
func indentation(s string) int {
	n := 0
	for n < len(s) && (s[n] == ' ' || s[n] == '\t') {
		n++
	}
	return n
}
