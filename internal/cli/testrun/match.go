// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package testrun

import (
	"bytes"
	"cmp"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math/big"
	"net/http"
	"slices"
	"strconv"
	"strings"
)

// checkHead returns the failures of a response's status, exact, and headers.
func (p *prepared) checkHead(resp *http.Response) []string {
	var fails []string
	if p.exp.status != 0 && resp.StatusCode != p.exp.status {
		fails = append(fails, fmt.Sprintf("status %d, want %d", resp.StatusCode, p.exp.status))
	}
	return append(fails, p.checkFields("header", p.exp.headers, resp.Header)...)
}

// checkFields returns the failures of got, the headers or trailers of a
// response as kind says, against want: each is the field's values joined by
// ", ", its name compared without regard to case.
func (p *prepared) checkFields(kind string, want []header, got http.Header) []string {
	var fails []string
	for _, w := range want {
		vals := got.Values(canonical(w))
		if len(vals) == 0 {
			fails = append(fails, fmt.Sprintf("%s %s missing, want %q", kind, w.name, w.value))
			continue
		}
		if v := strings.Join(vals, ", "); v != w.value {
			fails = append(fails, fmt.Sprintf("%s %s is %q, want %q", kind, w.name, p.secrets.hide(v), w.value))
		}
	}
	return fails
}

// checkBody returns the failures of a response body: json is a subset of the
// decoded body, bodyContains a substring.
func (p *prepared) checkBody(body []byte) []string {
	var fails []string
	if p.exp.hasJSON {
		if got, ok := oneJSON(body); ok {
			fails = append(fails, p.secrets.subset("json", p.exp.json, got)...)
		} else {
			fails = append(fails, "body is not one JSON value")
		}
	}
	if p.exp.bodyContains != nil && !bytes.Contains(body, []byte(*p.exp.bodyContains)) {
		fails = append(fails, fmt.Sprintf("body does not contain %q", *p.exp.bodyContains))
	}
	return fails
}

// oneJSON decodes b, one JSON value with nothing but white space after it.
func oneJSON(b []byte) (any, bool) {
	dec := json.NewDecoder(bytes.NewReader(b))
	dec.UseNumber()
	var v any
	if err := dec.Decode(&v); err != nil {
		return nil, false
	}
	if _, err := dec.Token(); !errors.Is(err, io.EOF) {
		return nil, false
	}
	return v, true
}

// secrets are the values that a case reads from files, so that neither the
// case file nor an output holds them, and the password of a device.
type secrets []secret

// secret is one value and what messages show in its place.
type secret struct{ value, shown string }

// with returns s and the value of the header name, read from f. A header field
// loses the white space around its value on the way, so the secret is what is
// left without it, and a value of white space alone is none. A target that
// repeats an Authorization header may leave its scheme out, so the credential
// after the scheme is a secret by itself. One that holds another is replaced as
// a whole.
func (s secrets) with(name, value string, f *localFile) secrets {
	value = strings.TrimSpace(value)
	add := []string{value}
	if n := strings.ToLower(name); n == "authorization" || n == "proxy-authorization" {
		if _, credential, ok := strings.Cut(value, " "); ok {
			add = append(add, strings.TrimSpace(credential))
		}
	}
	for _, v := range add {
		s = s.hiding(v, "{file: "+f.text+"}")
	}
	return s
}

// hiding returns s and value, which shows as shown; an empty value is none. The longest
// value comes first.
func (s secrets) hiding(value, shown string) secrets {
	if value == "" {
		return s
	}
	s = append(s, secret{value: value, shown: shown})
	slices.SortStableFunc(s, func(a, b secret) int { return cmp.Compare(len(b.value), len(a.value)) })
	return s
}

// hide returns text, which the target or a transport wrote, with every secret
// value replaced by the {file: PATH} it comes from. A text that is JSON may
// spell a value with escapes, so there the decoded strings are searched too.
func (s secrets) hide(text string) string {
	if len(s) > 0 && strings.Contains(text, `\`) {
		if v, ok := oneJSON([]byte(text)); ok {
			if hidden := s.text(v); hidden != secrets(nil).text(v) {
				text = hidden
			}
		}
	}
	for _, v := range s {
		text = strings.ReplaceAll(text, v.value, v.shown)
	}
	return text
}

// octets are bytes as a JSON value, which shows them in base64. Nothing would
// find a secret in that, so secrets are hidden in the bytes themselves.
type octets string

// MarshalText returns o in base64.
func (o octets) MarshalText() ([]byte, error) {
	return base64.StdEncoding.AppendEncode(nil, []byte(o)), nil
}

// hideJSON returns the JSON value v with the secrets hidden in its strings,
// member names and numbers; a number that holds one becomes a string.
func (s secrets) hideJSON(v any) any {
	if len(s) == 0 {
		return v
	}
	switch v := v.(type) {
	case string:
		return s.hide(v)
	case octets:
		return octets(s.hide(string(v)))
	case []any:
		out := make([]any, len(v))
		for i := range v {
			out[i] = s.hideJSON(v[i])
		}
		return out
	case map[string]any:
		out := make(map[string]any, len(v))
		for k := range v {
			out[s.hide(k)] = s.hideJSON(v[k])
		}
		return out
	case json.Number:
		if hidden := s.hide(string(v)); hidden != string(v) {
			return hidden
		}
		return v
	default:
		return v
	}
}

// text returns the JSON value v in JSON, with the secrets hidden.
func (s secrets) text(v any) string {
	b, err := encodeJSON(s.hideJSON(v))
	if err != nil {
		return kindOf(v)
	}
	return string(b)
}

// encodeJSON returns v in JSON, on one line and without the escapes that only
// a script in HTML needs.
func encodeJSON(v any) ([]byte, error) {
	var b bytes.Buffer
	enc := json.NewEncoder(&b)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(v); err != nil {
		return nil, err
	}
	return bytes.TrimSuffix(b.Bytes(), []byte("\n")), nil
}

// subset returns where got differs from want at path: an object holds
// each member of want, matching; an array has want's length, each element
// matching; numbers compare by value; any other value is equal.
func (s secrets) subset(path string, want, got any) []string {
	switch w := want.(type) {
	case map[string]any:
		g, ok := got.(map[string]any)
		if !ok {
			return []string{fmt.Sprintf("%s is %s, want an object", path, kindOf(got))}
		}
		var fails []string
		keys := make([]string, 0, len(w))
		for k := range w {
			keys = append(keys, k)
		}
		slices.Sort(keys)
		for _, k := range keys {
			gv, ok := g[k]
			if !ok {
				fails = append(fails, fmt.Sprintf("%s.%s missing", path, k))
				continue
			}
			fails = append(fails, s.subset(path+"."+k, w[k], gv)...)
		}
		return fails
	case []any:
		g, ok := got.([]any)
		if !ok {
			return []string{fmt.Sprintf("%s is %s, want an array", path, kindOf(got))}
		}
		if len(g) != len(w) {
			return []string{fmt.Sprintf("%s has %d elements, want %d", path, len(g), len(w))}
		}
		var fails []string
		for i := range w {
			fails = append(fails, s.subset(path+"["+strconv.Itoa(i)+"]", w[i], g[i])...)
		}
		return fails
	case json.Number:
		g, ok := got.(json.Number)
		if !ok || !sameNumber(w, g) {
			return []string{fmt.Sprintf("%s is %s, want %s", path, s.text(got), w)}
		}
		return nil
	default:
		if want != got {
			return []string{fmt.Sprintf("%s is %s, want %s", path, s.text(got), secrets(nil).text(want))}
		}
		return nil
	}
}

// sameNumber compares two JSON numbers by value.
func sameNumber(a, b json.Number) bool {
	x, okA := new(big.Rat).SetString(string(a))
	y, okB := new(big.Rat).SetString(string(b))
	return okA && okB && x.Cmp(y) == 0
}

// kindOf names the JSON type of v.
func kindOf(v any) string {
	switch v := v.(type) {
	case map[string]any:
		return "an object"
	case []any:
		return "an array"
	case string, octets:
		return "a string"
	case json.Number:
		return "a number"
	case noForm:
		return strconv.Quote(string(v))
	case bool:
		return "a boolean"
	default:
		return "null"
	}
}
