// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package dialect

import (
	"bytes"
	"strings"
	"unicode/utf8"

	"github.com/ravindu-rev/ruralz/internal/jsonval"
)

// The words of an API, such as the names of its fields, stand in lists that
// are separated by spaces. A word of a body is looked up in them where it
// stands, and what comes back is the word of the list, so nothing that a client
// or a provider writes is copied to find out what it means.

// maxWord is the length of the longest text that can be a word of an API.
const maxWord = 128

// wordAt returns what the string or the member name at p reads as, to compare
// it with the words of an API: nothing for any other value, and * for a text
// that is longer than all of them. The result is a part of the body, or of buf.
func wordAt(x *jsonval.Index, p jsonval.Pos, buf *[maxWord]byte) []byte {
	t := x.Token(p)
	if t.Kind != jsonval.KindString && t.Kind != jsonval.KindName {
		return nil
	}
	raw := x.Raw(p)
	return readWord(raw[1:len(raw)-1], t.Escaped, buf)
}

// readWord is wordAt for raw, the text between the quotes of a string, with escape
// sequences if escaped is set.
func readWord(raw []byte, escaped bool, buf *[maxWord]byte) []byte {
	if !escaped && len(raw) <= maxWord {
		return raw
	}
	// An escape sequence takes six bytes for one at the most.
	if !escaped || len(raw) > 6*maxWord || jsonval.UnescapedLen(raw) > maxWord {
		return append(buf[:0], '*')
	}
	return jsonval.AppendUnescaped(buf[:0], raw)
}

// pick returns the one of names, separated by spaces, that is word, and "" where
// none of them is.
func pick[T ~string | ~[]byte](names string, word T) string {
	for len(names) > 0 {
		n, rest, _ := strings.Cut(names, " ")
		if n == string(word) {
			return n
		}
		names = rest
	}
	return ""
}

// has reports whether word is one of names, separated by spaces.
func has[T ~string | ~[]byte](names string, word T) bool { return pick(names, word) != "" }

// pickFold is pick for a word in any case and names in lower case.
func pickFold(names string, word []byte) string {
	if len(word) > maxWord {
		return ""
	}
	var buf [maxWord]byte
	small := append(buf[:0], word...)
	lower(small)
	return pick(names, small)
}

// folds reports whether some parser takes word for one of names, the fields of
// an API, since it does not look at the case.
func folds(names string, word []byte) bool {
	for len(names) > 0 {
		n, rest, _ := strings.Cut(names, " ")
		if spells(word, n, false, true) {
			return true
		}
		names = rest
	}
	return false
}

// spells reports whether word is n, the camelCase name of a field, or with
// snake its snake_case name, and with fold whether it is that in any case.
func spells(word []byte, n string, snake, fold bool) bool {
	for i := range len(n) {
		c := n[i]
		if c >= 'A' && c <= 'Z' {
			if snake {
				if len(word) == 0 || word[0] != '_' {
					return false
				}
				word = word[1:]
			}
			if snake || fold {
				c += 'a' - 'A'
			}
		}
		if len(word) == 0 {
			return false
		}
		got, size := word[0], 1
		if fold {
			got, size = folded(word)
		}
		if got != c {
			return false
		}
		word = word[size:]
	}
	return len(word) == 0
}

// folded returns the lower-case letter of ASCII that some parsers take the
// first character of word for, with the length of that character. Two outside
// of ASCII fold to such a letter, the long s and the Kelvin sign, and any other
// one is 0.
func folded(word []byte) (c byte, size int) {
	if c = word[0]; c < utf8.RuneSelf {
		if c >= 'A' && c <= 'Z' {
			c += 'a' - 'A'
		}
		return c, 1
	}
	r, size := utf8.DecodeRune(word)
	switch r {
	case '\u017f':
		return 's', size
	case '\u212a':
		return 'k', size
	default:
		return 0, size
	}
}

// lower writes the letters of ASCII in b in lower case.
func lower(b []byte) {
	for i, c := range b {
		if c >= 'A' && c <= 'Z' {
			b[i] = c + 'a' - 'A'
		}
	}
}

// cutStart returns what is behind prefix in raw, the text of a JSON string, and
// false where that reads as a string with another start. It looks no further.
func cutStart(raw []byte, prefix string) (rest []byte, ok bool) {
	var buf [utf8.UTFMax]byte
	for prefix != "" {
		if len(raw) == 0 {
			return nil, false
		}
		n := unitLen(raw)
		char := jsonval.AppendUnescaped(buf[:0], raw[:n])
		if !strings.HasPrefix(prefix, string(char)) {
			return nil, false
		}
		raw, prefix = raw[n:], prefix[len(char):]
	}
	return raw, true
}

// alphanumeric are the letters and digits of ASCII.
const alphanumeric = "ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz0123456789"

// wordBytes are the characters of the words, media types, versions and IDs
// that an API defines, of the tag the Node puts after an ID, and of base64.
const wordBytes = "abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789._-/:+~"

// plainWord reports whether word can be such a word.
func plainWord(word []byte) bool {
	return len(word) <= maxWord && len(bytes.Trim(word, wordBytes)) == 0
}

// madeOf reports whether raw, the text of a JSON string, reads as at least and
// at most so many characters of chars, which are of ASCII, and no others.
func madeOf(raw []byte, chars string, least, most int) bool {
	n := 0
	u := jsonval.Unescaper{Raw: raw}
	for piece := u.Next(); piece != nil && n <= most; piece = u.Next() {
		if len(bytes.Trim(piece, chars)) > 0 {
			return false
		}
		n += len(piece)
	}
	return n >= least && n <= most
}

// base64Loose are the characters that a string of base64 may have beside those
// of the standard alphabet: those of the one for URLs, and line breaks.
const base64Loose = "-_ \t\r\n"

// base64Text reports whether the text raw of a JSON string reads as base64: it
// has the characters of the standard alphabet and those in more, and no other.
// A URL is none, since it has a colon.
func base64Text(raw []byte, more string) bool {
	u := jsonval.Unescaper{Raw: raw}
	for piece := u.Next(); piece != nil; piece = u.Next() {
		for _, c := range piece {
			switch {
			case c >= 'a' && c <= 'z', c >= 'A' && c <= 'Z', c >= '0' && c <= '9', c == '+', c == '/', c == '=':
			case strings.IndexByte(more, c) < 0:
				return false
			}
		}
	}
	return true
}
