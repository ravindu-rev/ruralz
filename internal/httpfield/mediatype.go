// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package httpfield

import "strings"

// MediaType returns the type "/" subtype of v, a Content-Type value, when all
// of v but the whitespace around it is one well-formed media type (RFC 9110
// section 8.3.1): two tokens and a slash, then parameters, each OWS ";" OWS
// and optionally a token name, "=" and a token or a closed quoted-string. ok is
// false for anything else, a list of media types among it.
func MediaType(v string) (essence string, ok bool) { return mediaType(v, nil) }

// MediaTypeParams calls f for each parameter of v, a Content-Type value that is
// one well-formed media type (MediaType), in their order: its name as it was
// written and its value without quotes and escapes. It calls f for no value
// that is none, and reports whether v is one.
func MediaTypeParams(v string, f func(name, value string)) bool {
	if _, ok := mediaType(v, nil); !ok {
		return false
	}
	_, _ = mediaType(v, f)
	return true
}

// NamesOtherCharset reports whether v, a Content-Type value, names a charset
// other than UTF-8 for its body, whichever of its readers is asked. JSON is
// UTF-8 (RFC 8259 section 8.1), and a reader that goes by a charset finds
// another text than the one that was checked: UTF-7 writes a quote as "+ACI-",
// which is five characters of a string in UTF-8.
//
// Every charset parameter counts, since a reader may take any of them. One in
// the extended or the continued form of RFC 2231, "charset*", "charset*0" or
// "charset*0*", counts as another charset whatever its value: only readers that
// know these forms see it, so no client writes them for JSON. A v that is no
// well-formed media type (MediaType) names none.
func NamesOtherCharset(v string) bool {
	other := false
	MediaTypeParams(v, func(name, value string) {
		name, _, extended := strings.Cut(name, "*")
		if strings.EqualFold(name, "charset") && (extended || !strings.EqualFold(value, "utf-8") && !strings.EqualFold(value, "utf8")) {
			other = true
		}
	})
	return other
}

// mediaType is MediaType, and calls f, unless it is nil, for each parameter up
// to the place where v stops being a media type.
func mediaType(v string, f func(name, value string)) (essence string, ok bool) {
	v = TrimOWS(v)
	n := essenceLen(v)
	if n == 0 {
		return "", false
	}
	essence, rest := v[:n], v[n:]
	for {
		rest = strings.TrimLeft(rest, " \t")
		if rest == "" {
			return essence, true
		}
		if rest[0] != ';' {
			return "", false
		}
		rest = strings.TrimLeft(rest[1:], " \t")
		if rest == "" || rest[0] == ';' {
			// RFC 9110 allows an empty parameter.
			continue
		}
		if n = tokenLen(rest); n == 0 || n == len(rest) || rest[n] != '=' {
			return "", false
		}
		name := rest[:n]
		rest = rest[n+1:]
		quoted := rest != "" && rest[0] == '"'
		if quoted {
			n = quotedLen(rest)
		} else {
			n = tokenLen(rest)
		}
		if n == 0 {
			return "", false
		}
		if f != nil {
			value := rest[:n]
			if quoted {
				value = unquote(value)
			}
			f(name, value)
		}
		rest = rest[n:]
	}
}

// unquote returns what the RFC 9110 quoted-string s stands for.
func unquote(s string) string {
	s = s[1 : len(s)-1]
	if strings.IndexByte(s, '\\') < 0 {
		return s
	}
	out := make([]byte, 0, len(s))
	for i := 0; i < len(s); i++ {
		if s[i] == '\\' {
			i++
		}
		out = append(out, s[i])
	}
	return string(out)
}

// NamesMediaType reports whether lines, the Content-Type field lines of a
// message, name a media type that is accepts, given its type "/" subtype as it
// was written. A single line that is one well-formed media type (MediaType)
// names that one. Anything else, several lines, a list on one line or a
// malformed value, names what each part between two commas begins with, commas
// in quoted strings included: a message has one media type (RFC 9110 section
// 8.3), so of a field that holds more, one recipient takes the first, the next
// one the last, and a proxy between them may have joined the lines into one
// (section 5.3).
func NamesMediaType(lines []string, is func(essence string) bool) bool {
	if len(lines) == 1 {
		if essence, ok := MediaType(lines[0]); ok {
			return is(essence)
		}
	}
	for _, line := range lines {
		for part := range strings.SplitSeq(line, ",") {
			part = TrimOWS(part)
			if n := essenceLen(part); n > 0 && is(part[:n]) {
				return true
			}
		}
	}
	return false
}

// essenceLen returns the length of the type "/" subtype that s starts with, 0
// when it does not start with one.
func essenceLen(s string) int {
	n := tokenLen(s)
	if n == 0 || n == len(s) || s[n] != '/' {
		return 0
	}
	m := tokenLen(s[n+1:])
	if m == 0 {
		return 0
	}
	return n + 1 + m
}

// tokenLen returns the length of the RFC 9110 token s starts with.
func tokenLen(s string) int {
	n := 0
	for n < len(s) && IsTokenChar(s[n]) {
		n++
	}
	return n
}

// quotedLen returns the length of the RFC 9110 quoted-string s starts with, 0
// when it is not one: DQUOTE, then qdtext (HTAB, SP, %x21, %x23-5B, %x5D-7E,
// obs-text) or quoted-pair ("\" and HTAB, SP, VCHAR or obs-text), then DQUOTE.
func quotedLen(s string) int {
	for i := 1; i < len(s); i++ {
		switch c := s[i]; {
		case c == '"':
			return i + 1
		case c == '\\':
			i++
			if i == len(s) || !isValueByte(s[i]) {
				return 0
			}
		case !isValueByte(c):
			return 0
		}
	}
	return 0
}
