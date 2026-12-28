// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package dialect

import (
	"crypto/sha256"
	"encoding/base64"
	"strings"
	"unicode/utf8"

	"github.com/ravindu-rev/ruralz/internal/jsonval"
)

// maxPlace is the length of the longest name of a place that is a path, in bytes. A
// place with a longer path has a digest of it for its name, so that it costs little to
// look a string up by its place, whatever a provider or a client writes there.
const maxPlace = 64

// placeAt returns the name of the place in the arguments of a call that the string at
// p says with a JSONPath, as an entry of partialArgs does. It is the same for every way
// to write the path, and another one for every other place: whoever compared the paths
// as they are written would take what $.a and $['a'] say for two strings, and see half
// of a phrase in each. The name is "" where p says no place, or none that the path
// alone tells (docs/architecture/06-ai-llm-gateway.md "Arguments of tool calls").
func (w *walker) placeAt(p jsonval.Pos) string {
	if w.x.Kind(p) != jsonval.KindString {
		return ""
	}
	path := w.inside(p)
	n := jsonval.UnescapedLen(path)
	// The path as it reads, and what appendPlace makes of it.
	var small [4*maxPlace + 1]byte
	buf := small[:]
	if size := 4*n + 1; size > len(buf) {
		most := taken(int64(size))
		if w.charge(most); w.err != nil {
			return ""
		}
		w.scratch += most
		buf = make([]byte, size)
	}
	if n < len(path) {
		path = jsonval.AppendUnescaped(buf[:0:n], path)
	}
	name, ok := appendPlace(buf[n:n], path)
	if !ok {
		return ""
	}
	if len(name) > maxPlace {
		sum := sha256.Sum256(name)
		name = base64.RawStdEncoding.AppendEncode(append(buf[:0], '#'), sum[:])
	}
	if w.charge(taken(int64(len(name)))); w.err != nil {
		return ""
	}
	return string(name)
}

// appendPlace appends the Normalized Path of the place that the JSONPath path says to
// out, at most three bytes for each byte of path and one more. It reports false for a
// path that may say more than one place, with a wildcard, a descendant, a slice, a
// filter or several selectors, for one that counts from the end of an array, which says
// another place with every value that the array gets, and for a text that is no
// JSONPath (https://www.rfc-editor.org/rfc/rfc9535.html).
func appendPlace(out, path []byte) ([]byte, bool) {
	r := pathReader{path: path}
	out, ok := append(out, '$'), r.next('$')
	for ok && r.at < len(r.path) {
		r.space()
		switch {
		case r.next('.'):
			out, ok = r.shorthand(out)
		case r.next('['):
			out, ok = r.selection(out)
		default:
			ok = false
		}
	}
	return out, ok
}

// pathReader reads path, of which at bytes are behind it. Its methods append the
// Normalized Path of what they read to out, which they return and do not keep, so that
// it can be on the stack.
type pathReader struct {
	path []byte
	at   int
}

// next takes c where the path goes on with it.
func (r *pathReader) next(c byte) bool {
	if r.at == len(r.path) || r.path[r.at] != c {
		return false
	}
	r.at++
	return true
}

// space takes white space.
func (r *pathReader) space() {
	for r.at < len(r.path) && isSpace(r.path[r.at]) {
		r.at++
	}
}

// shorthand reads the name of a member behind a dot.
func (r *pathReader) shorthand(out []byte) ([]byte, bool) {
	from := r.at
	for r.at < len(r.path) {
		c := r.path[r.at]
		if letter := c|0x20 >= 'a' && c|0x20 <= 'z'; c < utf8.RuneSelf && !letter && c != '_' && (r.at == from || !isDigit(c)) {
			break
		}
		r.at++
	}
	return append(append(append(out, "['"...), r.path[from:r.at]...), "']"...), r.at > from
}

// selection reads what is behind an opening bracket: the name of a member in either
// quotes, or the index of an element.
func (r *pathReader) selection(out []byte) ([]byte, bool) {
	ok := false
	r.space()
	switch {
	case r.next('\''):
		out, ok = r.name(out, '\'')
	case r.next('"'):
		out, ok = r.name(out, '"')
	default:
		out, ok = r.index(out)
	}
	r.space()
	return out, ok && r.next(']')
}

// maxIndexDigits is the largest index that a path may have.
const maxIndexDigits = "9007199254740991"

// index reads the index of an element.
func (r *pathReader) index(out []byte) ([]byte, bool) {
	from := r.at
	for r.at < len(r.path) && isDigit(r.path[r.at]) {
		r.at++
	}
	digits := r.path[from:r.at]
	out = append(append(append(out, '['), digits...), ']')
	switch n := len(digits); {
	case n == 0, n > 1 && digits[0] == '0', n > len(maxIndexDigits):
		return out, false
	default:
		return out, n < len(maxIndexDigits) || string(digits) <= maxIndexDigits
	}
}

// name reads the name of a member behind an opening quote.
func (r *pathReader) name(out []byte, quote byte) ([]byte, bool) {
	out = append(out, "['"...)
	for r.at < len(r.path) {
		rest := r.path[r.at:]
		switch c := rest[0]; {
		case c == quote:
			r.at++
			return append(out, "']"...), true
		case c < ' ':
			return out, false
		case c != '\\':
			r.at++
			out = appendNameByte(out, c)
		case len(rest) > 1 && rest[1] == quote:
			r.at += 2
			out = appendNameByte(out, quote)
		default:
			// The other quote needs no escape sequence and has none, and half of a
			// surrogate pair is no character.
			char, n := escape(rest, true)
			if unit, _ := hexUnit(rest); n == 0 || n == 2 && char == '"' || n == 6 && unit >= 0xD800 && unit <= 0xDFFF {
				return out, false
			}
			if r.at += n; char < utf8.RuneSelf {
				out = appendNameByte(out, byte(char)) //nolint:gosec // G115: below utf8.RuneSelf.
			} else {
				out = utf8.AppendRune(out, char)
			}
		}
	}
	return out, false
}

// appendNameByte appends the byte c of a name as it is between single quotes.
func appendNameByte(out []byte, c byte) []byte {
	const letters, chars, digits = "btnfr", "\b\t\n\f\r", "0123456789abcdef"
	switch i := strings.IndexByte(chars, c); {
	case c == '\'', c == '\\':
		return append(out, '\\', c)
	case c >= ' ':
		return append(out, c)
	case i >= 0:
		return append(out, '\\', letters[i])
	default:
		return append(out, '\\', 'u', '0', '0', digits[c>>4], digits[c&15])
	}
}
