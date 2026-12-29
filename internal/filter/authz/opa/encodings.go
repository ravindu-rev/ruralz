// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package opa

import (
	"encoding/json"
	"net/url"
	"strings"
	"unicode/utf16"

	"github.com/open-policy-agent/opa/v1/ast"
	"github.com/open-policy-agent/opa/v1/util"
)

// encodings returns the costs of the built-ins that read or write a text of some form.
func encodings() map[string]cost {
	out := map[string]cost{
		"json.marshal":              marshal,
		"json.marshal_with_options": marshalLines,
		"urlquery.encode_object":    marshal,
		"yaml.marshal":              marshalYAML,
		"yaml.is_valid":             readYAML,
		"yaml.unmarshal":            readYAML,
		"rego.parse_module":         readModule,
		"time.parse_duration_ns":    readDuration,
	}
	// How many bytes of the texts of a call a step goes through.
	for bytes, names := range map[int][]string{
		16: {"crypto.hmac.equal"},
		8: {
			"base64.decode", "base64.encode", "base64.is_valid", "base64url.decode", "base64url.encode", "base64url.encode_no_pad",
			"crypto.hmac.md5", "crypto.hmac.sha1", "crypto.hmac.sha256", "crypto.hmac.sha512", "crypto.md5", "crypto.sha1",
			"crypto.sha256", "glob.quote_meta", "hex.decode", "hex.encode", "json.pointer_escape",
		},
		4: {"json.is_valid", "uri.is_valid", "uri.parse", "urlquery.decode", "urlquery.encode"},
		2: {"time.parse_ns", "time.parse_rfc3339_ns"},
		1: {"semver.compare", "semver.is_valid"},
	} {
		for _, name := range names {
			out[name] = func(b *budget, ops []*ast.Term) {
				n := 0
				for _, op := range ops {
					n += len(text(op))
				}
				b.spend(1 + n/bytes)
			}
		}
	}
	for _, name := range []string{"time.add_date", "time.clock", "time.date", "time.diff", "time.format", "time.weekday"} {
		out[name] = readTimes
	}
	return out
}

// decoders returns the functions of the built-ins that make an object of a text. They put
// the members into it as the builders do.
func decoders() map[string]own {
	return map[string]own{
		"json.unmarshal":         unmarshal,
		"urlquery.decode_object": decodeQuery,
	}
}

// marshal counts the values that become JSON, and the text of them.
func marshal(b *budget, ops []*ast.Term) {
	values, bytes := b.deep(ops[0].Value)
	b.spend(12*values + bytes/4)
}

// layout is how a value looks that has a line for each value in it: how many lines these
// are, and how far all of them together are indented. pairs is how many pairs of names
// its objects have.
type layout struct{ lines, indents, pairs int }

// add counts v, which stands so deep.
func (l *layout) add(b *budget, v ast.Value, depth int) {
	n := max(0, length(v))
	if o, ok := v.(ast.Object); ok {
		l.pairs += times(o.Len(), o.Len()) / 2
	}
	l.lines += n + 1
	l.indents += times(n, depth+1) + depth
	b.each(v, func(t *ast.Term) bool {
		l.add(b, t.Value, depth+1)
		return true
	})
}

// marshalLines is marshal with the lines that the options ask for.
func marshalLines(b *budget, ops []*ast.Term) {
	marshal(b, ops)
	options, ok := ops[1].Value.(ast.Object)
	if !ok || options.Len() == 0 || b.err() != nil {
		return
	}
	before, indent := 0, 1
	if t := options.Get(ast.StringTerm("prefix")); t != nil {
		before = len(text(t))
	}
	if t := options.Get(ast.StringTerm("indent")); t != nil {
		indent = len(text(t))
	}
	var l layout
	l.add(b, ops[0].Value, 0)
	b.spend((times(l.lines, before) + times(l.indents, indent)) / 8)
}

// The steps for YAML. OPA reads it to a tree, makes JSON of that, and reads this again.
const (
	// tokenSteps is what a value takes, and each character that begins one, and lineSteps
	// what a line takes beside that.
	tokenSteps, lineSteps = 100, 30
	// pairsPerStep is how many pairs of names of an object the reader compares in a step.
	pairsPerStep = 4
)

// marshalYAML counts like marshal. OPA makes YAML of the JSON, which it reads as YAML.
func marshalYAML(b *budget, ops []*ast.Term) {
	values, bytes := b.deep(ops[0].Value)
	if !b.spend(times(values, tokenSteps) + 2*bytes) {
		return
	}
	var l layout
	l.add(b, ops[0].Value, 0)
	b.spend(l.pairs/pairsPerStep + l.indents/4)
}

// readYAML counts the characters of a YAML text that begin a value. An alias counts as
// much as all that stands between its anchor and the first alias of it, since the value
// that it stands for ends before that.
func readYAML(b *budget, ops []*ast.Term) {
	s := text(ops[0])
	if strings.HasPrefix(s, "\xff\xfe") || strings.HasPrefix(s, "\xfe\xff") {
		s = fromUTF16(s)
	}
	type anchor struct{ steps, colons, value int }
	anchors := map[string]*anchor{}
	steps, colons := 0, 0
	for i := range len(s) {
		if steps > b.left {
			break
		}
		steps++
		switch s[i] {
		case ':':
			colons++
			steps += tokenSteps
		case ',', '[', '{':
			steps += tokenSteps
		case '\n', '\r':
			steps += lineSteps
		case '-', '?':
			if i+1 < len(s) && strings.IndexByte(" \t\r\n", s[i+1]) >= 0 {
				steps += tokenSteps
			}
		case '&':
			anchors[word(s[i+1:])] = &anchor{steps: steps, colons: colons}
		case '*':
			a := anchors[word(s[i+1:])]
			if a == nil {
				continue
			}
			if a.value == 0 {
				a.value = steps - a.steps + pairSteps(colons-a.colons)
			}
			steps += tokenSteps + a.value
		}
	}
	b.spend(steps + pairSteps(colons))
}

// pairSteps returns the steps to compare n names in pairs.
func pairSteps(n int) int { return times(n, n) / 2 / pairsPerStep }

// word returns the name of an anchor of YAML that s begins with.
func word(s string) string {
	for i := range len(s) {
		if c := s[i] | ' '; (c < 'a' || c > 'z') && (s[i] < '0' || s[i] > '9') && s[i] != '_' && s[i] != '-' {
			return s[:i]
		}
	}
	return s
}

// fromUTF16 returns the UTF-8 of a text in UTF-16 with a byte order mark.
func fromUTF16(s string) string {
	first := 0 // The place of the higher byte.
	if s[0] == 0xff {
		first = 1
	}
	units := make([]uint16, 0, len(s)/2)
	for i := 2; i+1 < len(s); i += 2 {
		units = append(units, uint16(s[i+first])<<8|uint16(s[i+1-first]))
	}
	return string(utf16.Decode(units))
}

// The steps for a Rego module. OPA makes JSON of its syntax tree and reads that as a value.
const (
	// moduleSteps is what a module takes, and wordSteps a word, a number or a sign in it.
	moduleSteps, wordSteps = 5000, 600
	// operatorSteps is what an operator takes, which stands for a call.
	operatorSteps = 2000
)

// readModule counts the words, the numbers and the signs of a Rego module.
func readModule(b *budget, ops []*ast.Term) {
	s := text(ops[1])
	steps := moduleSteps + 2*len(s)
	for i := 0; i < len(s) && steps <= b.left; {
		c, n := s[i], 1
		switch {
		case c == ' ':
			steps++
		case strings.IndexByte("+-*/%&|<>=!", c) >= 0:
			steps += operatorSteps
		case gqlLetter(c) || gqlDigit(c):
			n = gqlEnd(s[i:], func(c byte) bool { return gqlLetter(c) || gqlDigit(c) })
			steps += wordSteps
			if gqlDigit(c) {
				steps += numberSteps(n)
			}
			if s[i:i+n] == "in" {
				steps += operatorSteps
			}
		default:
			steps += wordSteps
		}
		i += n
	}
	b.spend(steps)
}

// readDuration counts a duration. One with days, weeks or years goes through another
// reader, which takes longer.
func readDuration(b *budget, ops []*ast.Term) {
	s := text(ops[0])
	if strings.ContainsAny(s, "dwy") {
		b.spend(40 * len(s))
		return
	}
	b.spend(1 + len(s))
}

// readTimes counts the times of a call, each of which is a number or an array of a number,
// a time zone and a layout.
func readTimes(b *budget, ops []*ast.Term) {
	for _, op := range ops {
		if n, ok := op.Value.(ast.Number); ok {
			b.spend(number(n))
			continue
		}
		b.each(op.Value, func(t *ast.Term) bool {
			if n, ok := t.Value.(ast.Number); ok {
				b.spend(number(n))
			}
			return b.spend(1 + len(text(t))/2)
		})
	}
}

// jsonSteps returns the steps to read a JSON text and to make its values.
func jsonSteps(s string) int {
	n := 1
	for _, c := range []string{",", ":", "[", "{"} {
		n += strings.Count(s, c)
	}
	return len(s)/4 + 25*n
}

// unmarshal is json.unmarshal. Where the text is no JSON or has a number that OPA does not
// take, OPA's function says so.
func unmarshal(b *budget, ops []*ast.Term) *ast.Term {
	s, ok := ops[0].Value.(ast.String)
	if !ok || !b.spend(jsonSteps(string(s))) {
		return nil
	}
	var x any
	if err := util.UnmarshalJSON([]byte(s), &x); err != nil {
		b.spend(jsonSteps(string(s)))
		return nil
	}
	t := b.term(x)
	if t == nil {
		b.spend(jsonSteps(string(s)))
	}
	return t
}

// term returns the value of what a JSON text holds, as ast.InterfaceToValue does, or nil
// for one with a number that OPA does not take.
func (b *budget) term(x any) *ast.Term {
	switch x := x.(type) {
	case json.Number:
		b.digits(ast.Number(x))
	case []any:
		all := make([]*ast.Term, len(x))
		for i, e := range x {
			if all[i] = b.term(e); all[i] == nil {
				return nil
			}
		}
		return ast.ArrayTerm(all...)
	case map[string]any:
		o := ast.NewObjectWithCapacity(len(x))
		for name, e := range x {
			value := b.term(e)
			if value == nil || b.err() != nil {
				return nil
			}
			o.Insert(ast.InternedTerm(name), value)
		}
		return ast.NewTerm(o)
	}
	v, err := ast.InterfaceToValue(x)
	if err != nil {
		return nil
	}
	return ast.NewTerm(v)
}

// decodeQuery is urlquery.decode_object.
func decodeQuery(b *budget, ops []*ast.Term) *ast.Term {
	s, ok := ops[0].Value.(ast.String)
	if !ok || !b.spend(len(s)/4+40*(1+strings.Count(string(s), "&"))) {
		return nil
	}
	params, err := url.ParseQuery(string(s))
	if err != nil {
		return nil
	}
	out := ast.NewObjectWithCapacity(len(params))
	for name, values := range params {
		all := make([]*ast.Term, len(values))
		for i, v := range values {
			all[i] = ast.StringTerm(v)
		}
		if b.err() != nil {
			return nil
		}
		out.Insert(ast.StringTerm(name), ast.ArrayTerm(all...))
	}
	return ast.NewTerm(out)
}
