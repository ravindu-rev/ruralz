// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package jsonval

import (
	"bytes"
	"encoding/binary"
	"errors"
	"io"
	"math/bits"
	"slices"
	"unicode/utf16"
	"unicode/utf8"
)

// Depth limits.
const (
	// DefaultMaxDepth is the nesting limit when options leave it zero: the
	// configuration loader's default and the
	// transform and validation limit.
	DefaultMaxDepth = 64
	// MaxDepthLimit caps any configured nesting limit; it equals the
	// jsontext default.
	MaxDepthLimit = 10000
)

// Kind is the kind of a token.
type Kind uint8

// Token kinds.
const (
	// KindInvalid is the zero Kind; no token has it.
	KindInvalid Kind = iota
	// KindNull is the literal null.
	KindNull
	// KindFalse is the literal false.
	KindFalse
	// KindTrue is the literal true.
	KindTrue
	// KindNumber is a number.
	KindNumber
	// KindString is a string value.
	KindString
	// KindName is an object member name.
	KindName
	// KindObjectStart is '{'.
	KindObjectStart
	// KindObjectEnd is '}'.
	KindObjectEnd
	// KindArrayStart is '['.
	KindArrayStart
	// KindArrayEnd is ']'.
	KindArrayEnd
)

// String returns the kind's name, such as "string" or "object start".
func (k Kind) String() string {
	switch k {
	case KindNull:
		return "null"
	case KindFalse:
		return "false"
	case KindTrue:
		return "true"
	case KindNumber:
		return "number"
	case KindString:
		return "string"
	case KindName:
		return "name"
	case KindObjectStart:
		return "object start"
	case KindObjectEnd:
		return "object end"
	case KindArrayStart:
		return "array start"
	case KindArrayEnd:
		return "array end"
	default:
		return "invalid"
	}
}

// Token is one token of the scanned input: data[Offset:End] is its text,
// quotes included for strings and names.
type Token struct {
	// Kind is the token kind.
	Kind Kind
	// Escaped reports a string or name holding at least one escape
	// sequence; without one, the text between the quotes is the value.
	Escaped bool
	// Offset is the byte offset of the token's first byte.
	Offset int
	// End is the byte offset just past the token.
	End int
}

// ScanOptions configures a Scanner. The zero value is the strict default.
type ScanOptions struct {
	// MaxDepth limits nesting: `[]` has depth 1. Zero means
	// DefaultMaxDepth; values above MaxDepthLimit mean MaxDepthLimit.
	MaxDepth int
	// AllowDuplicateNames turns off the duplicate member name check. The
	// strict default rejects a duplicate with ErrDuplicateName, naming both
	// offsets. It finds one among the first 16 names of an object at that
	// name, and any other at the end of the object.
	AllowDuplicateNames bool
	// Budget is what the memory of the duplicate name check is taken from: it
	// is reserved before the check uses it, that which the Scanner has from an
	// earlier text included. Next returns the error of a Budget that refuses, as
	// it is, and returns it again from then on. The Scanner gives everything back
	// at the next Reset, so a caller that sets a Budget calls that when it is
	// done. Nil reserves nothing.
	Budget Budget
}

// depth returns the effective nesting limit.
func (o ScanOptions) depth() int {
	switch {
	case o.MaxDepth <= 0:
		return DefaultMaxDepth
	case o.MaxDepth > MaxDepthLimit:
		return MaxDepthLimit
	default:
		return o.MaxDepth
	}
}

// Scanner states: what the next token may be.
const (
	stValue      uint8 = iota // a value (top level, after ':' or after ',' in an array)
	stValueOrEnd              // a value or ']' (after '[')
	stNameOrEnd               // a name or '}' (after '{')
	stColon                   // ':' then a value (after a name)
	stCommaOrEnd              // ',' or the container end (after a member or element)
	stEnd                     // only whitespace (after the top-level value)
)

// Scanner reads the tokens of one JSON text held in memory. It checks the
// full RFC 8259 grammar (one top-level value, whitespace around it only),
// UTF-8 validity, surrogate pairing, the nesting limit and, by default,
// duplicate member names. Create one with NewScanner, or call Reset on a
// zero Scanner, before Next. A Scanner is reusable through Reset; after
// warm-up it allocates nothing per token. Reset drops the input and the
// member names over about 64 KiB, so a Scanner kept for reuse, for example in
// a sync.Pool after Reset(nil, ScanOptions{}), never pins a large body.
//
// The duplicate check holds NameBytes for each member of the objects that are
// open, and up to 64 KiB beside that, which it takes from ScanOptions.Budget. A
// member takes about as much of the text at least, so the check of a large text
// holds no more than the text does.
type Scanner struct {
	data     []byte
	pos      int
	depth    int
	maxDepth int
	state    uint8
	checkDup bool
	err      error
	// stack holds one bit per open container: set for an object. The depth
	// limit bounds it to MaxDepthLimit bits, for which it grows to 2 KiB, so
	// Reset keeps it.
	stack []uint64
	names nameSet
}

// NewScanner returns a Scanner over data.
func NewScanner(data []byte, o ScanOptions) *Scanner {
	s := new(Scanner)
	s.Reset(data, o)
	return s
}

// Reset starts scanning data with options o, and gives the Budget of the last
// text back what the Scanner took of it. It keeps internal buffers up to the
// scratch bounds and drops larger ones.
func (s *Scanner) Reset(data []byte, o ScanOptions) {
	s.data = data
	s.pos = 0
	s.depth = 0
	s.maxDepth = o.depth()
	s.state = stValue
	s.checkDup = !o.AllowDuplicateNames
	s.err = nil
	s.stack = s.stack[:0]
	s.names.reset(len(data), o.Budget)
}

// Depth returns the number of open objects and arrays.
func (s *Scanner) Depth() int { return s.depth }

// Offset returns the byte offset just past the last token.
func (s *Scanner) Offset() int { return s.pos }

// Bytes returns the token's text, quotes included, aliasing the input.
func (s *Scanner) Bytes(t Token) []byte { return s.data[t.Offset:t.End] }

// AppendText appends the decoded value of a string or name token to dst.
// For other tokens it appends the token text.
func (s *Scanner) AppendText(dst []byte, t Token) []byte {
	if t.Kind != KindString && t.Kind != KindName {
		return append(dst, s.data[t.Offset:t.End]...)
	}
	raw := s.data[t.Offset+1 : t.End-1]
	if !t.Escaped {
		return append(dst, raw...)
	}
	return appendUnescaped(dst, raw)
}

// Text returns the decoded value of a string or name token, or the text of
// any other token.
func (s *Scanner) Text(t Token) string {
	if (t.Kind == KindString || t.Kind == KindName) && !t.Escaped {
		return string(s.data[t.Offset+1 : t.End-1])
	}
	var buf [64]byte
	return string(s.AppendText(buf[:0], t))
}

// Next returns the next token. After the top-level value and its trailing
// whitespace it returns io.EOF. A failure is an *Error and is returned by
// every later call.
func (s *Scanner) Next() (Token, error) {
	if s.err != nil {
		return Token{}, s.err
	}
	i := skipSpace(s.data, s.pos)
	switch s.state {
	case stValueOrEnd:
		if i < len(s.data) && s.data[i] == ']' {
			return s.close(i, false)
		}
		return s.value(i)
	case stNameOrEnd:
		if i < len(s.data) && s.data[i] == '}' {
			return s.close(i, true)
		}
		return s.name(i)
	case stColon:
		if i >= len(s.data) {
			return s.fail(ErrSyntax, msgEOF, i)
		}
		if s.data[i] != ':' {
			return s.fail(ErrSyntax, msgColon, i)
		}
		return s.value(skipSpace(s.data, i+1))
	case stCommaOrEnd:
		return s.commaOrEnd(i)
	case stEnd:
		if i < len(s.data) {
			return s.fail(ErrSyntax, msgAfterTop, i)
		}
		s.pos = i
		return Token{}, io.EOF
	default: // stValue
		return s.value(i)
	}
}

// commaOrEnd handles the separator or end after a member or element.
func (s *Scanner) commaOrEnd(i int) (Token, error) {
	obj := s.inObject()
	if i >= len(s.data) {
		return s.fail(ErrSyntax, msgEOF, i)
	}
	switch s.data[i] {
	case ',':
		i = skipSpace(s.data, i+1)
		if obj {
			return s.name(i)
		}
		return s.value(i)
	case '}':
		if obj {
			return s.close(i, true)
		}
	case ']':
		if !obj {
			return s.close(i, false)
		}
	}
	if obj {
		return s.fail(ErrSyntax, msgAfterMember, i)
	}
	return s.fail(ErrSyntax, msgAfterElement, i)
}

// value scans a value starting at i.
func (s *Scanner) value(i int) (Token, error) {
	data := s.data
	if i >= len(data) {
		return s.fail(ErrSyntax, msgEOF, i)
	}
	switch c := data[i]; {
	case c == '{':
		return s.open(i, true)
	case c == '[':
		return s.open(i, false)
	case c == '"':
		end, esc, err := s.scanString(i)
		if err != nil {
			return Token{}, err
		}
		return s.scalar(Token{Kind: KindString, Escaped: esc, Offset: i, End: end}), nil
	case c == 'n':
		return s.literal(i, "null", KindNull)
	case c == 't':
		return s.literal(i, "true", KindTrue)
	case c == 'f':
		return s.literal(i, "false", KindFalse)
	case c == '-' || isDigit(c):
		end, bad := scanNumber(data, i)
		if bad >= 0 {
			if bad >= len(data) {
				return s.fail(ErrSyntax, msgEOF, bad)
			}
			return s.fail(ErrSyntax, msgNumber, bad)
		}
		return s.scalar(Token{Kind: KindNumber, Offset: i, End: end}), nil
	default:
		return s.fail(ErrSyntax, msgValueStart, i)
	}
}

// literal scans null, true or false.
func (s *Scanner) literal(i int, lit string, k Kind) (Token, error) {
	data := s.data
	for j := 0; j < len(lit); j++ {
		if i+j >= len(data) {
			return s.fail(ErrSyntax, msgEOF, i+j)
		}
		if data[i+j] != lit[j] {
			return s.fail(ErrSyntax, msgLiteral, i+j)
		}
	}
	return s.scalar(Token{Kind: k, Offset: i, End: i + len(lit)}), nil
}

// scalar records a finished scalar value.
func (s *Scanner) scalar(t Token) Token {
	s.pos = t.End
	s.afterValue()
	return t
}

// afterValue sets the state after a complete value.
func (s *Scanner) afterValue() {
	if s.depth == 0 {
		s.state = stEnd
	} else {
		s.state = stCommaOrEnd
	}
}

// name scans an object member name starting at i.
func (s *Scanner) name(i int) (Token, error) {
	if i >= len(s.data) {
		return s.fail(ErrSyntax, msgEOF, i)
	}
	if s.data[i] != '"' {
		return s.fail(ErrSyntax, msgName, i)
	}
	end, esc, err := s.scanString(i)
	if err != nil {
		return Token{}, err
	}
	t := Token{Kind: KindName, Escaped: esc, Offset: i, End: end}
	s.pos = end
	s.state = stColon
	if s.checkDup {
		if s.names.full() {
			if s.err = s.growNames(); s.err != nil {
				return Token{}, s.err
			}
		}
		if first := s.names.add(s.data, t); first >= 0 {
			return s.duplicate(first, i)
		}
	}
	return t, nil
}

// duplicate records that the member name at the offset second repeats the one
// at first.
func (s *Scanner) duplicate(first, second int) (Token, error) {
	s.err = &Error{Kind: ErrDuplicateName, Msg: msgDuplicate, Offset: second, Other: first}
	return Token{}, s.err
}

// growNames makes room for the name at hand: for twice as many as there are, up to
// what the Scanner keeps for the next text, and from there on for all that come.
// So the names of a large text move once, and take no more than they need.
func (s *Scanner) growNames() error {
	n := len(s.names.keys)
	if n < maxScratchNames {
		return s.names.grow(max(4*linearNames, 2*n))
	}
	return s.names.grow(s.openNames())
}

// openNames returns how many member names are in open objects at one time at
// most, from the name at hand to the end of the text or to the failure that ends
// the scan.
func (s *Scanner) openNames() int {
	rest := Scanner{data: s.data, pos: s.pos, depth: s.depth, maxDepth: s.maxDepth, state: s.state, stack: slices.Clone(s.stack)}
	from := slices.Clone(s.names.from)
	n := len(s.names.keys) + 1
	most := n
	for {
		t, err := rest.Next()
		if err != nil {
			return most
		}
		switch t.Kind {
		case KindObjectStart:
			from = append(from, n)
		case KindName:
			n++
			most = max(most, n)
		case KindObjectEnd:
			n, from = from[len(from)-1], from[:len(from)-1]
		default:
		}
	}
}

// open starts an object or array at i.
func (s *Scanner) open(i int, obj bool) (Token, error) {
	if s.depth >= s.maxDepth {
		return s.fail(ErrDepth, msgDepth, i)
	}
	w, bit := s.depth>>6, uint64(1)<<(s.depth&63)
	if w == len(s.stack) {
		s.stack = append(s.stack, 0)
	}
	if obj {
		s.stack[w] |= bit
		if s.checkDup {
			s.names.open()
		}
		s.state = stNameOrEnd
	} else {
		s.stack[w] &^= bit
		s.state = stValueOrEnd
	}
	s.depth++
	s.pos = i + 1
	if obj {
		return Token{Kind: KindObjectStart, Offset: i, End: i + 1}, nil
	}
	return Token{Kind: KindArrayStart, Offset: i, End: i + 1}, nil
}

// close ends the innermost container at i.
func (s *Scanner) close(i int, obj bool) (Token, error) {
	if obj && s.checkDup {
		if first, second, ok := s.names.close(s.data); ok {
			return s.duplicate(first, second)
		}
	}
	s.depth--
	s.pos = i + 1
	s.afterValue()
	if obj {
		return Token{Kind: KindObjectEnd, Offset: i, End: i + 1}, nil
	}
	return Token{Kind: KindArrayEnd, Offset: i, End: i + 1}, nil
}

// inObject reports whether the innermost open container is an object.
func (s *Scanner) inObject() bool {
	d := s.depth - 1
	return s.stack[d>>6]&(uint64(1)<<(d&63)) != 0
}

// fail records a sticky error.
func (s *Scanner) fail(kind error, msg string, off int) (Token, error) {
	s.err = &Error{Kind: kind, Msg: msg, Offset: off, Other: -1}
	return Token{}, s.err
}

// scanString scans a string starting at the opening quote at i and returns
// the offset past the closing quote.
func (s *Scanner) scanString(i int) (end int, escaped bool, err error) {
	data := s.data
	n := len(data)
	j := i + 1
	for {
		j = skipPlain(data, j)
		if j >= n {
			_, err = s.fail(ErrSyntax, msgEOF, n)
			return 0, false, err
		}
		switch c := data[j]; {
		case c == '"':
			return j + 1, escaped, nil
		case c == '\\':
			escaped = true
			// Escapes come in runs, and so do longer characters.
			for j < n && data[j] == '\\' {
				var bad int
				j, bad = scanEscape(data, j)
				if bad >= 0 {
					switch {
					case j < 0:
						_, err = s.fail(ErrSurrogate, msgSurrogate, bad)
					case bad >= n:
						_, err = s.fail(ErrSyntax, msgEOF, n)
					default:
						_, err = s.fail(ErrSyntax, msgEscape, bad)
					}
					return 0, false, err
				}
			}
		case c < 0x20:
			_, err = s.fail(ErrSyntax, msgControl, j)
			return 0, false, err
		default:
			for j < n && data[j] >= utf8.RuneSelf {
				r, size := utf8.DecodeRune(data[j:])
				if r == utf8.RuneError && size == 1 {
					_, err = s.fail(ErrInvalidUTF8, msgUTF8, j)
					return 0, false, err
				}
				j += size
				// Between the words of such a text are few plain characters, which take
				// less one by one.
				for end := min(j+4, n); j < end && isPlain(data[j]); {
					j++
				}
			}
		}
	}
}

// isPlain reports whether c is an ASCII character that stands for itself in a
// string: no quote, backslash or control character, and no part of a longer
// character.
func isPlain(c byte) bool { return c >= 0x20 && c < utf8.RuneSelf && c != '"' && c != '\\' }

// skipPlain returns the offset of the first byte at or after j for which isPlain is
// false. It looks at eight bytes at a time.
func skipPlain(data []byte, j int) int {
	const ones, high = 0x0101010101010101, 0x8080808080808080
	for ; len(data)-j >= 8; j += 8 {
		w := binary.LittleEndian.Uint64(data[j:])
		// The high bit of a byte is set where that byte stops the search. A byte
		// past one that does may have it set too, so the first one counts.
		control, quote, slash := w-ones*0x20, (w^ones*'"')-ones, (w^ones*'\\')-ones
		if stop := (w | control | quote | slash) & high; stop != 0 {
			return j + bits.TrailingZeros64(stop)>>3
		}
	}
	for j < len(data) && isPlain(data[j]) {
		j++
	}
	return j
}

// scanEscape checks the escape sequence at data[j] == '\\'. It returns the
// offset past it and bad = -1, or bad >= 0 at the failure; next is -1 for an
// unpaired surrogate.
func scanEscape(data []byte, j int) (next, bad int) {
	if j+1 >= len(data) {
		return j, len(data)
	}
	switch data[j+1] {
	case '"', '\\', '/', 'b', 'f', 'n', 'r', 't':
		return j + 2, -1
	case 'u':
	default:
		return j, j
	}
	r, badHex := hex4(data, j+2)
	if badHex >= 0 {
		return j, badHex
	}
	if !utf16.IsSurrogate(r) {
		return j + 6, -1
	}
	if r >= 0xDC00 {
		return -1, j
	}
	// A high surrogate needs a low surrogate escape right after it. Input
	// that ends there, or a malformed escape there, is reported at its own
	// offset as the end of input or an invalid escape, not as an unpaired
	// surrogate.
	k := j + 6
	if k >= len(data) || data[k] == '\\' && k+1 >= len(data) {
		return j, len(data)
	}
	if data[k] == '\\' {
		switch data[k+1] {
		case 'u':
			r2, b := hex4(data, k+2)
			if b >= 0 {
				return j, b
			}
			if r2 >= 0xDC00 && r2 <= 0xDFFF {
				return j + 12, -1
			}
		case '"', '\\', '/', 'b', 'f', 'n', 'r', 't':
			// A valid escape that is not a low surrogate.
		default:
			return j, k
		}
	}
	return -1, j
}

// hex4 decodes four hex digits at data[i:]. bad is -1 on success, else the
// offset of the first non-hex byte (len(data) when input ends).
func hex4(data []byte, i int) (r rune, bad int) {
	for k := i; k < i+4; k++ {
		if k >= len(data) {
			return 0, len(data)
		}
		c := data[k]
		var v byte
		switch {
		case c >= '0' && c <= '9':
			v = c - '0'
		case c >= 'a' && c <= 'f':
			v = c - 'a' + 10
		case c >= 'A' && c <= 'F':
			v = c - 'A' + 10
		default:
			return 0, k
		}
		r = r<<4 | rune(v)
	}
	return r, -1
}

// scanNumber scans the RFC 8259 number at data[i]. bad is -1 on success,
// else the offset of the first byte that breaks the grammar.
func scanNumber[T ~string | ~[]byte](data T, i int) (end, bad int) {
	n := len(data)
	j := i
	if data[j] == '-' {
		j++
	}
	switch {
	case j >= n:
		return 0, j
	case data[j] == '0':
		j++
	case isDigit(data[j]):
		j++
		for j < n && isDigit(data[j]) {
			j++
		}
	default:
		return 0, j
	}
	if j < n && data[j] == '.' {
		j++
		if j >= n || !isDigit(data[j]) {
			return 0, j
		}
		for j < n && isDigit(data[j]) {
			j++
		}
	}
	if j < n && (data[j] == 'e' || data[j] == 'E') {
		j++
		if j < n && (data[j] == '+' || data[j] == '-') {
			j++
		}
		if j >= n || !isDigit(data[j]) {
			return 0, j
		}
		for j < n && isDigit(data[j]) {
			j++
		}
	}
	return j, -1
}

// isDigit reports an ASCII digit.
func isDigit(c byte) bool { return c >= '0' && c <= '9' }

// skipSpace returns the offset of the first non-whitespace byte at or after
// i; JSON whitespace is space, tab, line feed and carriage return.
func skipSpace(data []byte, i int) int {
	for i < len(data) {
		switch data[i] {
		case ' ', '\t', '\n', '\r':
			i++
		default:
			return i
		}
	}
	return i
}

// appendUnescaped appends the decoded form of a validated string body.
func appendUnescaped(dst, raw []byte) []byte {
	for len(raw) > 0 {
		k := bytes.IndexByte(raw, '\\')
		if k < 0 {
			return append(dst, raw...)
		}
		dst = append(dst, raw[:k]...)
		raw = raw[k:]
		switch raw[1] {
		case 'b':
			dst = append(dst, '\b')
		case 'f':
			dst = append(dst, '\f')
		case 'n':
			dst = append(dst, '\n')
		case 'r':
			dst = append(dst, '\r')
		case 't':
			dst = append(dst, '\t')
		case 'u':
			r, _ := hex4(raw, 2)
			if utf16.IsSurrogate(r) {
				r2, _ := hex4(raw, 8)
				dst = utf8.AppendRune(dst, utf16.DecodeRune(r, r2))
				raw = raw[12:]
				continue
			}
			dst = utf8.AppendRune(dst, r)
			raw = raw[6:]
			continue
		default: // '"', '\\', '/'
			dst = append(dst, raw[1])
		}
		raw = raw[2:]
	}
	return dst
}

// Validate reports whether data is one JSON text under o: nil, or the
// *Error of the first failure.
func Validate(data []byte, o ScanOptions) error {
	var s Scanner
	s.Reset(data, o)
	defer s.Reset(nil, ScanOptions{})
	for {
		if _, err := s.Next(); err != nil {
			if errors.Is(err, io.EOF) {
				return nil
			}
			return err
		}
	}
}
