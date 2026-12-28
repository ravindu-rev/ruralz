// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package mcp

import (
	"encoding/base64"
	"encoding/json"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/ravindu-rev/ruralz/internal/jsonval"
)

// The protocol versions the server speaks. The stateless one has neither the
// handshake nor the sessions of the others.
const (
	versionStateless = "2026-07-28"
	versionLatest    = "2025-11-25"
	versionJune      = "2025-06-18"
)

// versions returns the versions the server speaks, newest first.
func versions() []string { return []string{versionStateless, versionLatest, versionJune} }

// The header fields of MCP, as MCP writes them.
const (
	headerVersion     = "MCP-Protocol-Version"
	headerMethod      = "Mcp-Method"
	headerName        = "Mcp-Name"
	headerParamPrefix = "Mcp-Param-"
)

// mirror checks a header field that repeats a value of the body: that it is sent
// on one line and that says of it what same tests. required is set for a field
// that the client has to send. It returns what is wrong, "" for nothing.
func mirror(h http.Header, field string, required bool, same func(v string) bool) string {
	switch lines := h[http.CanonicalHeaderKey(field)]; {
	case len(lines) == 0 && required:
		return field + " is missing"
	case len(lines) == 0:
		return ""
	case len(lines) > 1:
		return field + " is sent more than once"
	case !same(lines[0]):
		return field + " does not match the body"
	default:
		return ""
	}
}

// versionOf returns the protocol version that the message m is in, "" for the
// handshake of a client that has none yet. fault is what is wrong with the
// field that says it, and served is false for a version the server does not
// speak.
func versionOf(h http.Header, m *message) (v, fault string, served bool) {
	required := !m.method.is(methodInitialize)
	fault = mirror(h, headerVersion, required, func(s string) bool {
		v = s
		return true
	})
	return v, fault, v == "" && !required || slices.Contains(versions(), v)
}

// mirrored checks the header fields in which a client of the stateless version
// repeats parts of the message m, for the proxies that do not read the body; the
// server acts on the body, so they must not say something else. t is the tool
// that m calls and args its arguments; t is nil for any other message and for a
// tool the server does not have. A notification needs none of the fields: MCP
// defines them for requests alone.
func mirrored(h http.Header, m *message, t *tool, args map[string]any) string {
	request := !m.notification()
	if m.params.metaVersion.kind == jsonval.KindString && !m.params.metaVersion.is(versionStateless) {
		return headerVersion + " does not match the body"
	}
	if fault := mirror(h, headerMethod, request, m.method.is); fault != "" {
		return fault
	}
	if !request || !m.method.is(methodCall) {
		return ""
	}
	if fault := mirror(h, headerName, true, func(v string) bool {
		text, ok := headerText(v)
		return ok && m.params.name.is(text)
	}); fault != "" {
		return fault
	}
	if t == nil {
		return ""
	}
	for i := range t.params {
		p := &t.params[i]
		v := argumentAt(args, p.path)
		if fault := mirror(h, p.field, v != nil, func(s string) bool { return sameValue(s, v) }); fault != "" {
			return fault
		}
	}
	return ""
}

// argumentAt returns the argument that path leads to from args, nil for one that
// is absent or null, which the client leaves out of the header fields.
func argumentAt(args map[string]any, path []string) any {
	var v any = args
	for _, name := range path {
		m, ok := v.(map[string]any)
		if !ok {
			return nil
		}
		v = m[name]
	}
	return v
}

// sameValue reports whether the header value s stands for the argument v: a
// string by its characters, a number by its value and a boolean by its name. An
// object or an array has no header form, so nothing stands for one.
func sameValue(s string, v any) bool {
	text, ok := headerText(s)
	if !ok {
		return false
	}
	switch v := v.(type) {
	case string:
		return text == v
	case bool:
		return text == strconv.FormatBool(v)
	case json.Number:
		return jsonval.ValidNumber(text) && sameNumber(text, v.String())
	default:
		return false
	}
}

// headerText returns the text that the value v of Mcp-Name or of an Mcp-Param-*
// field stands for: what =?base64?...?= encodes, or v itself. ok is false for a
// value that MCP lets no client send: an encoding that is no base64 of UTF-8,
// or a byte that is neither visible ASCII nor a space or a tab.
func headerText(v string) (text string, ok bool) {
	if s, marked := strings.CutPrefix(v, "=?base64?"); marked {
		if s, marked = strings.CutSuffix(s, "?="); marked {
			b, err := base64.StdEncoding.Strict().DecodeString(s)
			return string(b), err == nil && utf8.Valid(b)
		}
	}
	for i := range len(v) {
		if c := v[i]; (c < ' ' && c != '\t') || c > '~' {
			return "", false
		}
	}
	return v, true
}

// maxNumberText is the longest number literal that is compared by its value.
// Longer ones, which no client repeats in a header field, are equal byte for
// byte alone.
const maxNumberText = 1 << 10

// sameNumber reports whether the JSON number literals a and b have one value, as
// 42, 42.0 and 4.2e1 do.
func sameNumber(a, b string) bool {
	if a == b {
		return true
	}
	if len(a) > maxNumberText || len(b) > maxNumberText {
		return false
	}
	da, ok := decimalOf(a)
	db, same := decimalOf(b)
	return ok && same && da == db
}

// decimal is a number in one form: 0.digits times ten to the exponent, the
// digits without a zero at either end. Zero has neither digits nor a sign.
type decimal struct {
	negative bool
	digits   string
	exponent int64
}

// decimalOf returns the decimal of a JSON number literal of at most
// maxNumberText bytes; ok is false when its exponent does not fit.
func decimalOf(lit string) (d decimal, ok bool) {
	lit, d.negative = strings.CutPrefix(lit, "-")
	if i := strings.IndexAny(lit, "eE"); i >= 0 {
		e, err := strconv.ParseInt(lit[i+1:], 10, 32)
		if err != nil {
			return decimal{}, false
		}
		lit, d.exponent = lit[:i], e
	}
	whole, fraction, _ := strings.Cut(lit, ".")
	d.exponent += int64(len(whole))
	d.digits = strings.TrimLeft(whole+fraction, "0")
	d.exponent -= int64(len(whole) + len(fraction) - len(d.digits))
	if d.digits = strings.TrimRight(d.digits, "0"); d.digits == "" {
		return decimal{}, true
	}
	return d, true
}
