// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package cedar

import (
	"encoding/json"
	"fmt"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/cedar-policy/cedar-go/types"

	"github.com/ravindu-rev/ruralz/internal/jsonval"
)

// contextRecord maps the base variables in into the context record
// (package documentation, "Request"), within the work w: errCompared where that is too
// little.
func contextRecord(in map[string]any, w *work) (types.Record, error) {
	var rec types.Value
	if err := within(func() { rec, _ = w.toValue(in) }); err != nil {
		return types.Record{}, err
	}
	return withAddress(rec, in), nil
}

// withAddress returns the context record rec of the base variables in with source.ip as
// an address, and without it where it is none.
func withAddress(rec types.Value, in map[string]any) types.Record {
	r, ok := rec.(types.Record)
	if !ok {
		return types.NewRecord(nil)
	}
	src, ok := in["source"].(map[string]any)
	if !ok {
		return r
	}
	ip, _ := src["ip"].(string)
	m := r.Map()
	s, ok := m["source"].(types.Record)
	if !ok {
		return r
	}
	sm := s.Map()
	if addr, err := types.ParseIPAddr(ip); err == nil && ip != "" {
		sm["ip"] = addr
	} else {
		delete(sm, "ip")
	}
	m["source"] = types.NewRecord(sm)
	return types.NewRecord(m)
}

// toValue maps one JSON value to a Cedar value; false for null, an absent attribute.
// What it makes room for is what size.add counts. It panics where it takes more than the
// work w (within).
func (w *work) toValue(v any) (types.Value, bool) {
	switch x := v.(type) {
	case nil:
		return nil, false
	case string:
		return types.String(x), true
	case bool:
		return types.Boolean(x), true
	case json.Number:
		return number(string(x)), true
	case []any:
		vals, nested := make([]types.Value, 0, elements(x)), false
		for _, e := range x {
			if cv, ok := w.toValue(e); ok {
				vals = append(vals, cv)
			}
			switch e.(type) {
			case []any, map[string]any:
				nested = true
			}
		}
		if w != nil && (nested && len(vals) > 1 || len(vals) > fewElements) {
			w.makeSet(vals)
		}
		return types.NewSet(vals...), true
	case map[string]any:
		m := make(types.RecordMap, attributes(x))
		for k, e := range x {
			if cv, ok := w.toValue(e); ok {
				m[types.String(k)] = cv
			}
		}
		return types.NewRecord(m), true
	default:
		return nil, false
	}
}

// elements returns how many elements of an array are elements of the set.
func elements(x []any) int {
	n := 0
	for _, e := range x {
		if e != nil {
			n++
		}
	}
	return n
}

// attributes returns how many members of an object are attributes of the record.
func attributes(x map[string]any) int {
	n := 0
	for _, e := range x {
		if e != nil {
			n++
		}
	}
	return n
}

// maxLongText is the longest text of an integer within int64.
const maxLongText = len("-9223372036854775808")

// number maps a JSON number: an integer within int64 is a Long, another
// number a decimal when it has at most four fraction digits within
// decimal's range, and else a String of its text.
func number(text string) types.Value {
	// ParseInt copies a text that it refuses, so it sees none that is too long.
	if len(text) <= maxLongText {
		if i, err := strconv.ParseInt(text, 10, 64); err == nil {
			return types.Long(i)
		}
	}
	whole, frac, ok := strings.Cut(strings.TrimPrefix(text, "-"), ".")
	if ok && len(whole) <= maxLongText && len(frac) <= 4 && digits(whole) && digits(frac) {
		if d, err := types.ParseDecimal(text); err == nil {
			return d
		}
	}
	return types.String(text)
}

// digits reports whether s is ASCII decimal digits.
func digits(s string) bool {
	for i := 0; i < len(s); i++ {
		if s[i] < '0' || s[i] > '9' {
			return false
		}
	}
	return s != ""
}

// The memory of a body as Cedar reads it. toValue makes a second tree of the decoded
// one, which shares the text of its names and strings. A value takes there, in
// allocations of the sizes that Go 1.27 has on a 64-bit machine:
//
//   - null, true, false, the empty string and an integer from 0 to 255: nothing;
//   - any other string or number: valueBytes;
//   - an array: valueBytes, and a map with an entry for each element;
//   - an object: valueBytes, and a map with an entry for each member.
//
// While Cedar makes a set, the list of its elements is there beside it, a probe for each
// where they are counted (work.go), and the table of the map that is being replaced (the
// set of the probes is gone before the one that stays); while it makes a record, the map
// that toValue filled is, of which the record holds a copy. (The list of names that it
// sorts first is gone before the copy, and shorter.) A set or record that holds others is
// made after them, and until then its list or map stands in for what it will hold. So what
// is beside counts once, for the widest of them.
const (
	// valueBytes is what a value takes to stand in an interface, in all but a few
	// integers and decimals, which take half of it.
	valueBytes = 16
	// elementBytes is an entry of a set, a hash and a value, and attributeBytes one of
	// a record, a name and a value.
	elementBytes, attributeBytes = 24, 32
)

// bodyOf returns the decoded request body of the base variables in as JSON
// (expr.BaseJSON), and nil where they have none.
func bodyOf(in map[string]any) any {
	request, _ := in["request"].(map[string]any)
	return request["body"]
}

// sizeOf returns what toValue takes to convert v, which is a decoded JSON value.
func sizeOf(v any) size {
	var s size
	s.add(v)
	return s
}

// size adds up what values take that toValue converts.
type size struct {
	// values is what the Cedar values hold, and beside the most that is there for a
	// moment beside them.
	values, beside int64
	// count is how many values there are, a long text counting for more than one
	// (work.equal).
	count int64
}

// bytes returns what the conversion takes at most.
func (s size) bytes() int64 { return s.values + s.beside }

// add counts v and all that is in it. It panics for a type that no decoded JSON value
// has, of which it cannot say what it takes.
func (s *size) add(v any) {
	s.count++
	switch x := v.(type) {
	case nil, bool:
	case string:
		s.count += int64(len(x) >> 8)
		if x != "" {
			s.values += valueBytes
		}
	case json.Number:
		text := string(x)
		s.count += int64(len(text) >> 8)
		if len(text) > 3 || !digits(text) || len(text) == 3 && text > "255" {
			s.values += valueBytes
		}
	case []any:
		n := elements(x)
		s.values += valueBytes + jsonval.MapSizeOf(int64(n), elementBytes)
		s.beside = max(s.beside, jsonval.ListSize[types.Value](n)+jsonval.ListSize[probe](n)+jsonval.MapSpare(int64(n), elementBytes))
		for _, e := range x {
			s.add(e)
		}
	case map[string]any:
		held := jsonval.MapSizeOf(int64(attributes(x)), attributeBytes)
		s.values += valueBytes + held
		s.beside = max(s.beside, held)
		for _, e := range x {
			s.add(e)
		}
	default:
		panic(unknownType(v))
	}
}

// unknownType returns the panic of a function that would say what a body takes, for a
// value of a type that no decoded JSON value has.
func unknownType(v any) error {
	return fmt.Errorf("authz.cedar: a %T in a decoded body", v)
}

// quoteSize returns what the error takes at most that Cedar makes of a text of the
// body, for the longest of those that a policy parses as an address or a decimal: the
// members at paths, and all the texts below them. While cedar-go makes the error it
// holds a copy of the text, and the quoted text up to two and a half times: in the
// array that it is written to, and as the string made of that.
func quoteSize(body any, paths [][]string) int64 {
	most := int64(0)
	for _, path := range paths {
		v := body
		for _, name := range path {
			m, _ := v.(map[string]any)
			v = m[name]
		}
		most = max(most, quotedText(v))
	}
	return most
}

// messageBytes is more than what an error of cedar-go says beside the text.
const messageBytes = 128

// quotedText returns quoteSize for v and all the texts below its members. A number that
// Cedar has as a String is such a text too. The elements of an array are not among them,
// since no policy can name one. It panics like size.add.
func quotedText(v any) int64 {
	switch x := v.(type) {
	case nil, bool, []any:
		return 0
	case json.Number:
		if text, ok := number(string(x)).(types.String); ok {
			return quotedText(string(text))
		}
		return 0
	case string:
		quoted := int64(messageBytes)
		for _, r := range x {
			quoted += quotedRune(r)
		}
		return jsonval.AllocSize(int64(len(x)), false) + jsonval.AllocSize(quoted, false) + jsonval.AllocSize(quoted*3/2, false)
	case map[string]any:
		most := int64(0)
		for _, e := range x {
			most = max(most, quotedText(e))
		}
		return most
	default:
		panic(unknownType(v))
	}
}

// quotedRune returns how many bytes strconv.Quote makes of a character of a valid UTF-8
// text at most: an escape of one that does not print, or else the character itself.
func quotedRune(r rune) int64 {
	switch {
	case r == '"' || r == '\\':
		return int64(len(`\\`))
	case r < ' ' || r == 0x7f:
		return int64(len(`\x00`))
	case r < utf8.RuneSelf || strconv.IsPrint(r):
		return int64(utf8.RuneLen(r))
	case r <= 0xffff:
		return int64(len(`\u0000`))
	default:
		return int64(len(`\U00000000`))
	}
}
