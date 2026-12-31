// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package httprule

import (
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/ravindu-rev/ruralz/internal/errcode"
	"github.com/ravindu-rev/ruralz/internal/grpc/descriptor"
	"github.com/ravindu-rev/ruralz/internal/routematch"
)

// SegmentKind says what a segment of a template matches.
type SegmentKind uint8

// The kinds of a [Segment].
const (
	// Literal matches its own text.
	Literal SegmentKind = iota
	// One is "*": one segment that is not empty.
	One
	// Rest is "**": every segment that is left, none and empty ones included.
	Rest
)

// Segment is a segment of a [Template].
type Segment struct {
	// Text is the literal in its normalized form, or "".
	Text string
	// Kind says what the segment matches.
	Kind SegmentKind
}

// Variable binds the part of the path that some segments of a [Template]
// match to a field of the request message.
type Variable struct {
	path        []string
	first, last int
	multi       bool
}

// Path returns the field path as the template writes it, such as ["book",
// "name"]. The caller does not change it.
func (v *Variable) Path() []string { return v.path }

// Span returns the segments of the template that the variable binds, from the one
// with the number first up to end, which is not one of them.
func (v *Variable) Span() (first, end int) { return v.first, v.last }

// Multi reports whether the variable can match more than one segment: its
// template has several, or is "**". The slash of such a value stands
// unescaped in the path, and an escaped one stays escaped in the value.
func (v *Variable) Multi() bool { return v.multi }

// Decode returns the value of the variable from what it matched in a
// normalized path. Every escape is decoded but, for a variable that can
// match more than one segment, that of a slash: "%2F" stays as it is
// (https://github.com/googleapis/googleapis/blob/master/google/api/http.proto,
// "Path template syntax").
func (v *Variable) Decode(raw string) string {
	if !v.multi || !strings.Contains(raw, "%2F") {
		return routematch.DecodeParam(raw)
	}
	var b strings.Builder
	b.Grow(len(raw))
	for {
		part, rest, more := strings.Cut(raw, "%2F")
		b.WriteString(routematch.DecodeParam(part))
		if !more {
			return b.String()
		}
		b.WriteString("%2F")
		raw = rest
	}
}

// Template is the path template of an HTTP rule, such as
// "/v1/{name=shelves/*}/books:list".
type Template struct {
	text      string
	segments  []Segment
	variables []Variable
	verb      string
}

// String returns the template as it was written.
func (t *Template) String() string { return t.text }

// Segments returns the segments, those of the variables included. The caller
// does not change them. A template without one is that of the root path.
func (t *Template) Segments() []Segment { return t.segments }

// Variables returns the variables from left to right. The caller does not
// change them.
func (t *Template) Variables() []Variable { return t.variables }

// Verb returns the custom verb after the last ":", in its normalized form, or
// "".
func (t *Template) Verb() string { return t.verb }

// ParseTemplate parses a path template by the grammar of the specification
// (https://github.com/googleapis/googleapis/blob/master/google/api/http.proto,
// "Path template syntax"):
//
//	Template = "/" Segments [ Verb ] ;
//	Segments = Segment { "/" Segment } ;
//	Segment  = "*" | "**" | LITERAL | Variable ;
//	Variable = "{" FieldPath [ "=" Segments ] "}" ;
//	FieldPath = IDENT { "." IDENT } ;
//	Verb     = ":" LITERAL ;
//
// Where the grammar leaves LITERAL open: a literal is one path segment
// without braces and asterisks, which is normalized as the Router normalizes
// a path. The last ":" outside a variable in the last segment starts the
// verb, and a ":" before it is text. "/" alone, which the grammar does not
// have, is the root path. A template has at most 1,024 bytes. An error is an
// [*Error] under [descriptor.CodeUnusable].
func ParseTemplate(text string) (*Template, error) {
	t := &Template{text: text}
	if msg := t.parse(); msg != "" {
		return nil, errcode.Wrap(descriptor.CodeUnusable, &Error{
			Msg: fmt.Sprintf("the path template %s %s", descriptor.Quote(text), msg),
		})
	}
	return t, nil
}

// maxTemplate is the longest path template in bytes.
const maxTemplate = 1024

// parse reads t.text. It returns what is wrong as the end of a sentence about
// the template, or "".
func (t *Template) parse() string {
	rest, ok := strings.CutPrefix(t.text, "/")
	switch {
	case len(t.text) > maxTemplate:
		return fmt.Sprintf("is longer than %d bytes", maxTemplate)
	case !ok:
		return "does not begin with /"
	case rest == "":
		return ""
	}
	for {
		var msg string
		more := false
		if strings.HasPrefix(rest, "{") {
			rest, more, msg = t.variable(rest)
		} else {
			var part string
			part, rest, more = strings.Cut(rest, "/")
			if strings.ContainsAny(part, "{}") {
				return "has a brace beside other text in a segment, where a variable takes whole segments"
			}
			if i := strings.LastIndexByte(part, ':'); i >= 0 && !more {
				if msg = t.setVerb(part[i+1:]); msg != "" {
					return msg
				}
				part = part[:i]
			}
			msg = t.add(part)
		}
		if msg != "" {
			return msg
		}
		if !more {
			return ""
		}
	}
}

// variable reads the variable that rest starts with, and the verb after it.
// It returns what follows the next slash and whether there is one.
func (t *Template) variable(rest string) (after string, more bool, msg string) {
	end := strings.IndexByte(rest, '}')
	if end < 0 {
		return "", false, "has a variable without its closing brace"
	}
	inner, after := rest[1:end], rest[end+1:]
	if strings.Contains(inner, "{") {
		return "", false, "has a variable inside a variable"
	}
	name, pattern, given := strings.Cut(inner, "=")
	if !given {
		pattern = "*"
	}
	v := Variable{path: strings.Split(name, "."), first: len(t.segments)}
	for _, part := range v.path {
		if !identifier(part) {
			return "", false, "has a variable whose name " + descriptor.Quote(name) + " is no field path"
		}
	}
	for part := range strings.SplitSeq(pattern, "/") {
		if msg := t.add(part); msg != "" {
			return "", false, msg
		}
	}
	v.last = len(t.segments)
	v.multi = v.last-v.first > 1 || t.segments[v.first].Kind == Rest
	t.variables = append(t.variables, v)
	switch {
	case after == "":
		return "", false, ""
	case after[0] == '/':
		return after[1:], true, ""
	case after[0] == ':' && !strings.Contains(after, "/"):
		return "", false, t.setVerb(after[1:])
	default:
		return "", false, "has text beside a variable in a segment, where a variable takes whole segments"
	}
}

// add appends the segment part.
func (t *Template) add(part string) string {
	if n := len(t.segments); n > 0 && t.segments[n-1].Kind == Rest {
		return "goes on after **, which matches the whole rest of a path"
	}
	switch part {
	case "":
		return "has an empty segment"
	case "*":
		t.segments = append(t.segments, Segment{Kind: One})
	case "**":
		t.segments = append(t.segments, Segment{Kind: Rest})
	default:
		text, msg := literal(part)
		if msg != "" {
			return "has the segment " + descriptor.Quote(part) + ", which " + msg
		}
		t.segments = append(t.segments, Segment{Text: text})
	}
	return ""
}

// setVerb sets the custom verb.
func (t *Template) setVerb(verb string) string {
	if verb == "" {
		return "ends with a colon and no verb after it"
	}
	text, msg := literal(verb)
	if strings.Contains(verb, ":") {
		msg = "holds a colon"
	}
	if msg != "" {
		return "has the verb " + descriptor.Quote(verb) + ", which " + msg
	}
	t.verb = text
	return ""
}

// literal returns the normalized form of a literal, or says what keeps it
// from being one.
func literal(s string) (text, msg string) {
	if strings.ContainsAny(s, "*{}") {
		return "", "mixes a wildcard or a brace with text"
	}
	norm, err := routematch.NormalizePath("/" + s)
	if err != nil {
		var pe *routematch.PathError
		if errors.As(err, &pe) {
			return "", "no path can hold (" + pe.Reason.String() + ")"
		}
		return "", "no path can hold"
	}
	if norm == "/" {
		return "", "is a dot segment, which a normalized path never holds"
	}
	return norm[1:], ""
}

// identifier reports whether s is an identifier of the protobuf language.
func identifier(s string) bool {
	if s == "" {
		return false
	}
	for i := range len(s) {
		c := s[i]
		letter := 'a' <= c && c <= 'z' || 'A' <= c && c <= 'Z' || c == '_'
		if !letter && (i == 0 || c < '0' || c > '9') {
			return false
		}
	}
	return true
}

// Match reports whether t matches path, a normalized path, and appends to raw
// what each variable holds of it, still escaped, in the order of
// [Template.Variables]: [Variable.Decode] gives the value. On a mismatch raw
// comes back with its original length.
func (t *Template) Match(path string, raw []string) ([]string, bool) {
	start := len(raw)
	if t.verb != "" {
		colon := len(path) - len(t.verb) - 1
		if colon < 1 || path[colon] != ':' || path[colon+1:] != t.verb {
			return raw, false
		}
		path = path[:colon]
	}
	if path == "" || path[0] != '/' {
		return raw, false
	}
	// at is the offset of the next segment of the path, and one past the end of
	// the path when there is none. from is where the variable v begins.
	at, from, v := 1, 0, 0
	if path == "/" {
		at = 2
	}
	for n, s := range t.segments {
		inside := v < len(t.variables) && t.variables[v].first <= n
		if inside && t.variables[v].first == n {
			from = at
		}
		end := len(path)
		switch {
		case s.Kind == Rest:
			at = len(path) + 1
		case at > len(path):
			return raw[:start], false
		default:
			segment, next := routematch.NextSegment(path, at)
			if segment == "" || (s.Kind == Literal && segment != s.Text) {
				return raw[:start], false
			}
			at, end = next, at+len(segment)
		}
		if inside && t.variables[v].last == n+1 {
			raw = append(raw, path[min(from, end):end])
			v++
		}
	}
	if at <= len(path) {
		return raw[:start], false
	}
	return raw, true
}

// Expandable reports whether [Template.Expand] can build a path: every
// wildcard belongs to a variable, so the request message holds what stands
// for it.
func (t *Template) Expandable() bool {
	next := 0
	for i := range t.variables {
		if !literals(t.segments[next:t.variables[i].first]) {
			return false
		}
		next = t.variables[i].last
	}
	return literals(t.segments[next:])
}

// literals reports whether segments has no wildcard.
func literals(segments []Segment) bool {
	for _, s := range segments {
		if s.Kind != Literal {
			return false
		}
	}
	return true
}

// MaxPath is how many bytes the path of a request has at the most that
// [Template.Expand] builds, as every path that a Node sends in place of the
// client's (docs/architecture/03-data-plane.md "Transform Policies").
const MaxPath = 8 << 10

// ExpandedLen returns how many bytes [Template.Expand] appends for values at the
// most, those of a path that turns out to be over [MaxPath] included.
func (t *Template) ExpandedLen(values []string) int {
	n := len("/") + len(":") + len(t.verb)
	for _, s := range t.segments {
		n += len("/") + len(s.Text)
	}
	// Each byte of a value may need an escape, and each variable has a slash before it.
	for _, v := range values {
		n += len("/") + len("%00")*min(len(v), MaxPath)
	}
	return n
}

// Expand appends to dst the normalized path that the template matches with
// the value of each variable in values, in the order of
// [Template.Variables]. bad is -1 then. When there is no such path, it is the
// variable whose value is at fault: one that does not have the form the
// template gives it, holds a segment that is empty or a dot segment where the
// template takes one segment, holds a character that no path may hold even
// escaped, or takes the path over [MaxPath]. The template is
// [Template.Expandable].
func (t *Template) Expand(dst []byte, values []string) (path []byte, bad int) {
	start := len(dst)
	// ends are where the values end in dst.
	ends := make([]int, 0, 8)
	next := 0
	for i := range t.variables {
		v := &t.variables[i]
		dst = appendLiterals(dst, t.segments[next:v.first])
		next = v.last
		ok := len(values[i]) <= MaxPath
		if ok {
			dst, ok = v.expand(dst, t.segments[v.first:v.last], values[i])
		}
		if !ok || len(dst)-start > MaxPath {
			return dst[:start], i
		}
		ends = append(ends, len(dst))
	}
	dst = appendLiterals(dst, t.segments[next:])
	if len(dst) == start {
		dst = append(dst, '/')
	}
	if t.verb != "" {
		dst = append(append(dst, ':'), t.verb...)
	}
	if len(dst)-start > MaxPath {
		return dst[:start], len(t.variables) - 1
	}
	var e *routematch.PathError
	if errors.As(routematch.CheckForwardPath(string(dst[start:])), &e) {
		// The literals are normal, so what no path may hold is part of a value.
		return dst[:start], max(0, slices.IndexFunc(ends, func(end int) bool { return e.Offset < end-start }))
	}
	return dst, -1
}

// appendLiterals appends the segments, which are literals.
func appendLiterals(dst []byte, segments []Segment) []byte {
	for _, s := range segments {
		dst = append(append(dst, '/'), s.Text...)
	}
	return dst
}

// expand appends the segments that value fills.
func (v *Variable) expand(dst []byte, segments []Segment, value string) ([]byte, bool) {
	if !v.multi {
		switch s := segments[0]; {
		case value == "", s.Kind == Literal && value != v.Decode(s.Text):
			return dst, false
		case s.Kind == Literal:
			return append(append(dst, '/'), s.Text...), true
		default:
			return appendEscaped(append(dst, '/'), value), true
		}
	}
	// A value of no segments, which only "**" matches, is empty.
	var part string
	rest, more := value, value != ""
	for _, s := range segments {
		if s.Kind == Rest {
			for more {
				part, rest, more = strings.Cut(rest, "/")
				dst = appendEscaped(append(dst, '/'), part)
			}
			return dst, true
		}
		if !more {
			return dst, false
		}
		part, rest, more = strings.Cut(rest, "/")
		switch {
		case part == "", s.Kind == Literal && part != v.Decode(s.Text):
			return dst, false
		case s.Kind == Literal:
			dst = append(append(dst, '/'), s.Text...)
		default:
			dst = appendEscaped(append(dst, '/'), part)
		}
	}
	return dst, !more
}

// appendEscaped appends s with every byte escaped but [-_.~0-9a-zA-Z], as the
// specification has a client expand a variable.
func appendEscaped(dst []byte, s string) []byte {
	const upperHex = "0123456789ABCDEF"
	for i := range len(s) {
		c := s[i]
		switch {
		case 'a' <= c && c <= 'z', 'A' <= c && c <= 'Z', '0' <= c && c <= '9', c == '-', c == '_', c == '.', c == '~':
			dst = append(dst, c)
		default:
			dst = append(dst, '%', upperHex[c>>4], upperHex[c&0x0F])
		}
	}
	return dst
}
