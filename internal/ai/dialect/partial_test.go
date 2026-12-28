// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package dialect

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/ravindu-rev/ruralz/internal/jsonval"
	"github.com/ravindu-rev/ruralz/pkg/config/v1alpha1"
)

// after returns the state behind text.
func after(text string) jsonState {
	var s jsonState
	for _, c := range []byte(text) {
		s = s.next(c)
	}
	return s
}

// begins reports whether encoding/json takes text for a JSON text or for the
// beginning of one.
func begins(text string) bool {
	var v json.RawMessage
	err := json.Unmarshal([]byte(text), &v)
	var syntax *json.SyntaxError
	return err == nil || errors.As(err, &syntax) && strings.Contains(syntax.Error(), "unexpected end")
}

// checkState checks the state behind text against encoding/json, which follows a
// text down to 10,000 levels.
func checkState(tb testing.TB, text string) {
	tb.Helper()
	s := after(text)
	if got, want := s.at != jsonPlain, begins(text); got != want {
		// Of a value that the state has forgotten it does not see that the wrong
		// bracket ends it.
		if got && strings.Count(text, "[")+strings.Count(text, "{") > maxKnown {
			return
		}
		tb.Fatalf("%q can go on as a JSON text: %v, want %v", text, got, want)
	}
	if got, want := s.depth == 0 && s.ends(), json.Valid([]byte(text)); s.at != jsonPlain && got != want {
		tb.Fatalf("%q is a whole JSON text: %v, want %v", text, got, want)
	}
}

// TestJSONState: the state of a text says for every beginning of it what
// encoding/json does: whether it can still be a JSON text, and whether it is
// one.
func TestJSONState(t *testing.T) {
	for _, text := range []string{
		`{"a": [1, -0.5e+7, 10E-2, 0], "b\u00e9\ud83d\"\\": {"": {}}, "c": [true,false , null, []]} `,
		` [ ] `, "\t\"a\"\r\n", `-0`, `0.10`, `12e3 `, `"é€😀"`,
		`secret text`, `{"a": secret}`, `{a: 1}`, `{"a" 1}`, `{"a": 1,}`, `{"a": 1 "b"}`, `{,}`, `{1: 2}`,
		`[1,]`, `[,1]`, `[1 2]`, `[}`, `{]`, `[1}`, `{"a":1]`, `]`, `}`, `,`, `:`, `[:`, `{"a",`, `{"a"}`,
		`true false`, `truest`, `tru e`, `nul1`, `fals]`, `[true,falsey]`, `True`,
		`01`, `-a`, `1.`, `1.e5`, `1.a`, `1e`, `1ex`, `1e+x`, `1e5.`, `1.5.6`, `--1`, `+1`, `.5`, `1-2`, `0x1f`, `1e5e5`,
		`"\x"`, `"\u12g4"`, `"\u123"`, "\"a\nb\"", "\"a\x00", `"a" "b"`, `"a"b`, `{"a":1}{`, `{"a":1} x`, "\u00a01", "\ufeff{}",
	} {
		for i := range len(text) + 1 {
			checkState(t, text[:i])
		}
	}
}

// levels returns the beginning and the end of a JSON text, between which a value
// is depth levels deep. The levels are objects and arrays in turns that differ
// from one place to the next, and on the way back each has more in it, in every
// way that one can go on: with a member, with a string and with other values.
func levels(depth uint64) (before, behind string) {
	var b strings.Builder
	ends := make([]string, 0, depth)
	for i := range depth {
		if object := i*i%7 < 3; object {
			b.WriteString(`{"N":`)
			ends = append(ends, []string{`}`, `,"E":"F"}`, ` , "E" : [ ] , "G" : 5 }`}[i%3])
		} else {
			b.WriteString(`[`)
			ends = append(ends, []string{`]`, `,"E","F"]`, ` , "E" , [ ] , { } , 5 ]`, `,null]`, `,{"E":"F"},"G"]`}[i%5])
		}
	}
	slices.Reverse(ends)
	return b.String(), strings.Join(ends, "")
}

// TestJSONStateDepth: the state follows a text that nests deeper than it
// remembers, on the way in and on the way back out, and never takes more room.
func TestJSONStateDepth(t *testing.T) {
	for _, depth := range []uint64{maxKnown - 1, maxKnown, maxKnown + 1, maxKnown + 2, 2 * maxKnown, 3*maxKnown + 1} {
		before, behind := levels(depth)
		text := before + `"V"` + behind
		if !json.Valid([]byte(text)) {
			t.Fatalf("%q is no JSON", text)
		}
		for i := range len(text) + 1 {
			checkState(t, text[:i])
		}
		if s := after(before); s.depth != depth {
			t.Errorf("%d levels: %+v", depth, s)
		}
	}
	// Deeper than any parser that it is checked against.
	const deepest = 100_000
	before, behind := levels(deepest)
	if s := after(before + `"V`); s.at != jsonText || s.depth != deepest {
		t.Errorf("a string %d levels deep: %+v", deepest, s)
	}
	if s := after(before + `"V"` + behind); s.at != jsonNext || s.depth != 0 || s.known != 0 {
		t.Errorf("%d levels that have ended: %+v", deepest, s)
	}
	// What follows a comma tells an array from an object where nobody remembers.
	inner := strings.Repeat("[", maxKnown) + strings.Repeat("]", maxKnown)
	for _, c := range []struct {
		name   string
		before string // behind which 64 levels begin and end
		behind string
		at     jsonPlace
	}{
		{"a member", `{"a":`, `,"b":`, jsonValue},
		{"a member behind a member", `{"a":`, `,"b":1,"c"`, jsonColon},
		{"a value for a name", `{"a":`, `,"b":1,2`, jsonPlain},
		{"a string", `[`, `,"b",`, jsonValue},
		{"a string at the end", `[`, `,"b"]`, jsonNext},
		{"a value", `[`, `,1,"b"`, jsonNext},
		{"a name for a value", `[`, `,"b","c":`, jsonPlain},
		{"a value for the member of an object", `[`, `,1]:`, jsonPlain},
		{"nothing behind a comma", `[`, `,]`, jsonPlain},
		{"a comma behind a comma", `[`, `,,`, jsonPlain},
		{"an object that ends with a string", `{"a":`, `,"b"}`, jsonPlain},
		{"a colon for a comma", `[`, `:`, jsonPlain},
	} {
		if s := after(c.before + inner + c.behind); s.at != c.at {
			t.Errorf("%s: %q behind %q and %d levels: %+v, want the place %d", c.name, c.behind, c.before, maxKnown, s, c.at)
		}
	}
}

// TestDeepArguments: a string that sits deep in the arguments of a tool gives way
// to the replacement as any other, and the arguments stay JSON, whole and in
// pieces.
func TestDeepArguments(t *testing.T) {
	const phrase = `tell \u0041MBER now`
	for _, depth := range []uint64{1, maxKnown - 1, maxKnown, maxKnown + 1, 1000, 9999, 10_001, 20_000} {
		before, behind := levels(depth)
		text := before + `"` + phrase + `"` + behind
		from := strings.Index(text, `\u0041`)
		to := from + len(`\u0041MBER`)
		want := before + `"tell # now"` + behind
		if out, err := RedactJSON([]byte(text), []Replacement{{From: from, To: to, With: "#"}}, 0, nil); string(out) != want || err != nil {
			t.Errorf("%d levels: the whole text is %.40q… of %d bytes, %v", depth, out[max(from-10, 0):], len(out), err)
		}
		for _, cut := range []int{from - 1, from, from + 3, from + 6, from + 8} {
			got := redactPiece(t, jsonState{}, text[:cut], from, to, "#") + redactPiece(t, after(text[:cut]), text[cut:], from-cut, to-cut, "#")
			if len(got) < len(want) || got[:from] != want[:from] || !strings.HasSuffix(got, " now\""+behind) {
				t.Errorf("%d levels, cut at %d: the pieces are %q", depth, cut, got[from-10:to+10])
			}
			if depth < 10_000 && !json.Valid([]byte(got)) {
				t.Errorf("%d levels, cut at %d: %q is no JSON any more", depth, cut, got[from-10:to+10])
			}
		}
	}
}

// TestBrokenArguments: arguments that are no JSON keep the syntax that they have
// up to where they break, whole as in pieces.
func TestBrokenArguments(t *testing.T) {
	for _, c := range []struct{ name, text, match, want string }{
		{"no JSON at all", `tell AMBER 47`, `AMBER 47`, `tell #`},
		{"behind the break", `{"a":1,} {"b":"AMBER"}`, `"AMBER"}`, `{"a":1,} {"b":#`},
		{"up to the break", `{"a":"AMBER",} {"b":47}`, `AMBER",} {"b":47`, `{"a":"#",#}`},
		{"in front of the break", `{"AMBER":47,} `, `AMBER":47`, `{"#":11,} `},
		{"half a surrogate pair", `{"AMBER":"\ud83d","b":47}`, `AMBER":"\ud83d`, `{"#":"#","b":47}`},
	} {
		from := strings.Index(c.text, c.match)
		out, err := RedactJSON([]byte(c.text), []Replacement{{From: from, To: from + len(c.match), With: "#"}}, 0, nil)
		if string(out) != c.want || err != nil {
			t.Errorf("%s: %s without %s is %s, %v, want %s", c.name, c.text, c.match, out, err, c.want)
		}
	}
}

// redactPiece takes the bytes from up to to out of a piece that stands behind a
// text with the state s, as far as they are in it, and returns what is left.
func redactPiece(tb testing.TB, s jsonState, piece string, from, to int, with string) string {
	tb.Helper()
	var matches []textRange
	if from < len(piece) && to > 0 {
		matches = []textRange{{max(from, 0), min(to, len(piece)), []byte(with)}}
	}
	ranges, _, err := keepPartial(new(budget), []byte(piece), s, false, matches)
	if err != nil {
		tb.Fatal(err)
	}
	return replaced(piece, ranges)
}

// replaced returns text with the ranges replaced.
func replaced(text string, ranges []textRange) string {
	out, at := "", 0
	for _, r := range ranges {
		out += text[at:r.from] + string(r.with)
		at = r.to
	}
	return out + text[at:]
}

// shapeOf returns the kinds of everything in a JSON text, in their order, and
// what is wrong with it for one that is none.
func shapeOf(text string) string {
	x, err := jsonval.NewIndex([]byte(text), jsonval.IndexOptions{MaxDepth: jsonval.MaxDepthLimit, AllowDuplicateNames: true})
	if err != nil && json.Valid([]byte(text)) {
		// Half a surrogate pair.
		x, err = jsonval.NewIndex(repair([]byte(text)), jsonval.IndexOptions{MaxDepth: jsonval.MaxDepthLimit, AllowDuplicateNames: true})
	}
	if err != nil {
		return err.Error()
	}
	var b strings.Builder
	for p := range x.All(0) {
		kind := x.Kind(p)
		if kind == jsonval.KindTrue || kind == jsonval.KindFalse {
			// A literal that two pieces share becomes null.
			kind = jsonval.KindNull
		}
		fmt.Fprintf(&b, "%d ", kind)
	}
	return b.String()
}

// torn reports whether two of the pieces share a literal, or the sign of an
// exponent, of which the bytes from up to to cover the first part and not the
// second one, or the second and not the first. That is all a redaction of
// arguments may break.
func torn(pieces []string, from, to int) bool {
	text := strings.Join(pieces, "")
	at := 0
	for _, piece := range pieces[:len(pieces)-1] {
		start := at
		if at += len(piece); at == 0 || at == len(text) || start == at {
			continue
		}
		s := after(text[:at])
		// begin is where the word that the cut is in starts, in this piece.
		begin := max(strings.LastIndexAny(text[:at], jsonDelimiters)+1, start)
		first := from < at && to > begin
		switch {
		case s.at >= jsonLiteral:
			if first != (from <= at && to > at) {
				return true
			}
		case s.at == jsonE && (text[at] == '+' || text[at] == '-'):
			if first && to <= at {
				return true
			}
		}
	}
	return false
}

// TestPartialArguments redacts every range of JSON texts that arrive in two
// and in three pieces, however they are cut. No letter of the range stays, and
// no digit but the 1 that every digit becomes, and the client still gets the
// JSON text of the same shape. The letters of the texts are capital ones, which
// JSON has nowhere of its own.
func TestPartialArguments(t *testing.T) {
	secrets := func(s string) (n int) {
		for _, c := range []byte(s) {
			if c >= 'A' && c <= 'Z' || c >= '3' && c <= '9' {
				n++
			}
		}
		return n
	}
	for _, text := range []string{
		`{"CITY": "AMBER", "N": [4735, -0.5e+7, true], "\u00E9\n": {"A": ""}}`,
		`{"É€😀":"\uD83D\uDE00\\\"","":[]}`,
		`[null,30,-4e-5,false]`,
		`"JUST \u0045 STRING"`,
		`-34.50`,
		`true`,
	} {
		want := shapeOf(text)
		// The ways to cut the text have most pieces in common, and most redactions
		// leave the same text, so what is left of a piece and what a text holds are
		// worked out once each.
		type part struct{ at, end, from, to int }
		left := map[part]string{}
		type content struct {
			secrets int
			shape   string
		}
		contents := map[string]content{}
		check := func(pieces ...string) {
			t.Helper()
			redacted := func(from, to int) string {
				var b strings.Builder
				at := 0
				for _, piece := range pieces {
					p := part{at, at + len(piece), max(from, at), min(to, at+len(piece))}
					if p.from >= p.to {
						p.from, p.to = at, at
					}
					out, ok := left[p]
					if !ok {
						out = redactPiece(t, after(text[:at]), piece, p.from-at, p.to-at, `"#\`)
						left[p] = out
					}
					b.WriteString(out)
					at = p.end
				}
				return b.String()
			}
			for from := range len(text) {
				for to := from + 1; to <= len(text); to++ {
					got := redacted(from, to)
					c, ok := contents[got]
					if !ok {
						c = content{secrets(got), shapeOf(got)}
						contents[got] = c
					}
					if most := secrets(text) - secrets(text[from:to]); c.secrets > most {
						t.Fatalf("%q without %d to %d is %s: %d letters and digits, of which at most %d may stay", pieces, from, to, got, c.secrets, most)
					}
					if c.shape != want && !torn(pieces, from, to) {
						t.Fatalf("%q without %d to %d is %s: %s, want %s", pieces, from, to, got, c.shape, want)
					}
				}
			}
		}
		// A piece is a JSON string of its own, so it has whole characters.
		cuts := []int{len(text)}
		for i := range text {
			cuts = append(cuts, i)
		}
		for _, i := range cuts {
			check(text[:i], text[i:])
			for _, j := range cuts {
				if j < i && (i-j <= 5 || (i-j)%7 == 1) {
					check(text[:j], text[j:i], text[i:])
				}
			}
		}
	}
}

// argumentStreams are the APIs whose streams give the arguments of a tool in
// pieces of a JSON text, and the payload of an event with one, the string
// piece.
func argumentStreams() []struct {
	name    string
	format  Format
	payload func(piece string) string
} {
	return []struct {
		name    string
		format  Format
		payload func(piece string) string
	}{
		{"Chat", streamOf(v1alpha1.AIDialectOpenAI, APIChat), func(piece string) string {
			return `{"choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"function":{"arguments":` + piece + `}}]}}]}`
		}},
		{"Responses", streamOf(v1alpha1.AIDialectOpenAI, APIResponses), func(piece string) string {
			return `{"type":"response.function_call_arguments.delta","output_index":0,"delta":` + piece + `}`
		}},
		{"Messages", streamOf(v1alpha1.AIDialectAnthropic, APIMessages), func(piece string) string {
			return `{"type":"content_block_delta","index":0,"delta":{"type":"input_json_delta","partial_json":` + piece + `}}`
		}},
		{"Converse", streamOf(v1alpha1.AIDialectBedrock, APIConverse), func(piece string) string {
			return `contentBlockDelta {"contentBlockIndex":0,"delta":{"toolUse":{"input":` + piece + `}}}`
		}},
	}
}

// quoteJSON returns the JSON string of s.
func quoteJSON(tb testing.TB, s string) string {
	tb.Helper()
	out, err := jsonval.AppendString(nil, s)
	if err != nil {
		tb.Fatal(err)
	}
	return string(out)
}

// redactStream sends the pieces of the arguments of a tool through a Reader of
// the API and takes the bytes from up to to out of the text they make. It
// returns the pieces that the client reads.
func redactStream(tb testing.TB, format Format, payload func(string) string, pieces []string, from, to int, with string) []string {
	tb.Helper()
	framing := format.Framing("")
	r, client := NewReader(format, framing, AnswerOptions{}), NewReader(format, framing, AnswerOptions{})
	var out []string
	at := 0
	for _, piece := range pieces {
		e, err := r.Read(frameOf(tb, framing, payload(quoteJSON(tb, piece))))
		if err != nil {
			tb.Fatal(err)
		}
		if len(e.Texts) != 1 || e.Texts[0].Form != FormPartial || string(e.TextBytes(nil, e.Texts[0])) != piece {
			tb.Fatalf("the texts of a piece %q are %+v", piece, e.Texts)
		}
		var rs []Replacement
		if from < at+len(piece) && to > at {
			rs = append(rs, Replacement{Text: 0, From: max(from-at, 0), To: min(to-at, len(piece)), With: with})
		}
		frame, _ := redactCounted(tb, func(b *budget) ([]byte, error) { return e.redact(rs, b) })
		if e, err = client.Read(frame); err != nil {
			tb.Fatalf("%q: %v", frame, err)
		}
		out = append(out, string(e.TextBytes(nil, e.Texts[0])))
		at += len(piece)
	}
	return out
}

// TestPartialRedaction: what a client gets of the arguments of a call that
// arrive in pieces, for every API that sends them so.
func TestPartialRedaction(t *testing.T) {
	for _, c := range []struct {
		name   string
		pieces string // with a | between them
		match  string
		want   string
	}{
		{"in a string", `{"a": "tell AMBER| now"}`, "AMBER", `{"a": "tell #| now"}`},
		{"in a string over two pieces", `{"a": "tell AM|BER now"}`, "AMBER", `{"a": "tell #|# now"}`},
		{"a name", `{"AMBER|": 1}`, "AMBER", `{"#|": 1}`},
		{"over the syntax between two strings", `{"a": "AM", |"b": "BER"}`, `AM", "b": "BER`, `{"a": "#", |"#": "#"}`},
		{"the digits of a number", `{"a": -47.35e+4, "b"|: 1}`, "47.35e+4", `{"a": -11.11e+1, "b"|: 1}`},
		{"some digits of a number", `{"a": 4735, "b"|: 1}`, "73", `{"a": 4115, "b"|: 1}`},
		{"a number in two pieces", `{"a": 47|35, "b": 1}`, "4735", `{"a": 1|1, "b": 1}`},
		{"the start of a number in two pieces", `{"a": 47|35.5}`, "47", `{"a": 1|35.5}`},
		{"the end of a number in two pieces", `{"a": 0|.35}`, ".35", `{"a": 0|.1}`},
		{"a number whose exponent is in the next piece", `{"a": 47e|+35}`, "47e+35", `{"a": 1|1}`},
		{"a number at the end of a piece", `[47|, 1]`, "47", `[1|, 1]`},
		{"literals", `{"a": true, "b": [false,|null], "c": 1}`, `true, "b": [false,null]`, `{"a": true, "#": [false,|null], "c": 1}`},
		{"a literal in two pieces", `{"a": tr|ue}`, "true", `{"a": null|}`},
		{"a literal in three pieces", `[f|al|se, 1]`, "false", `[null||, 1]`},
		{"the end of a literal in three pieces", `[f|al|se, 1]`, "lse", `[f|alse|, 1]`},     //nolint:misspell // the end of false.
		{"the end of a literal that a piece has", `[f|alse|, 1]`, "lse, 1", `[f|alse|, 1]`}, //nolint:misspell // the end of false.
		{"a literal at the end of a piece", `[true|, 1]`, "true", `[null|, 1]`},
		{"an escape in two pieces", `{"a": "x\|nAMBER"}`, `\nAMBER`, `{"a": "x#\|/#"}`},
		{"a \\u escape in two pieces", `{"a": "x\u00|e9AMBER"}`, `\u00e9AMBER`, `{"a": "x#\u00|20#"}`},
		{"a \\u escape in three pieces", `"\|u00|E9"`, `\u00E9`, `"#\|u00|20#"`},
		{"the end of an escape in two pieces", `{"a": "x\u00|E9AMBER"}`, `E9AMBER`, `{"a": "x\u00|20#"}`},
		{"the start of an escape in two pieces", `{"a": "AMBER\u00|e9x"}`, `AMBER\u00`, `{"a": "#\u00|e9x"}`},
		{"an escaped quote in two pieces", `"AMBER\|" x"`, `AMBER\`, `"#\|" x"`},
		{"a surrogate pair", `"x\ud83d\ude00|y"`, `d83d`, `"x#|y"`},
		{"a surrogate pair in two pieces", `"x\ud83d|\ude00y"`, `\ud83d\ude00`, `"x#|#y"`},

		{"no JSON at all", `tell AMBER now`, "AMBER", `tell # now`},
		{"no JSON over two pieces", `tell AM|BER now`, "AMBER", `tell #|# now`},
		{"words that start like a literal", `tr|ust AMBER`, "trust AMBER", `null|#`},
		{"words that start with a literal", `true|st AMBER`, "truest AMBER", `null|#`},
		{"the end of words that start like a literal", `t|ru|st AMBER`, "ust AMBER", `t|rue|#`},
		{"words that start like a number", `47e|ggs`, "47eggs", `1|#`},
		{"a date", `{"a": 2026-12-26}`, "2026-12-26", `{"a": #}`},
		{"plain text behind a JSON text", `{"a": 1} AMBER, |AMBER`, "AMBER, AMBER", `{"a": 1} #|#`},
		{"a name without quotes", `{amber: "AMBER|"}`, `amber: "AMBER"`, `{#|#}`},
		{"a line feed in a string", "\"a\nAMBER\", 47|35", "AMBER\", 4735", "\"a\n#|#"},
		{"an escape that is none", `"a\x AMBER", 4735`, `\x AMBER", 4735`, `"a#`},
		{"a literal that ends too soon", `{"a": tru, 4735}`, "tru, 4735", `{"a": #}`},
	} {
		pieces := strings.Split(c.pieces, "|")
		text := strings.Join(pieces, "")
		from := strings.Index(text, c.match)
		if from < 0 {
			t.Fatalf("%s: %q is not in %q", c.name, c.match, text)
		}
		for _, s := range argumentStreams() {
			got := redactStream(t, s.format, s.payload, pieces, from, from+len(c.match), "#")
			if joined := strings.Join(got, "|"); joined != c.want {
				t.Errorf("%s: %s: the client gets %s, want %s", s.name, c.name, joined, c.want)
			}
		}
	}
}

// TestPartialMatches: several matches in one piece, those in one token, and
// empty ones.
func TestPartialMatches(t *testing.T) {
	for _, c := range []struct {
		name    string
		piece   string
		matches []textRange
		want    string
	}{
		{"side by side", `"AMBER"`, []textRange{{1, 3, []byte("x")}, {3, 6, []byte("y")}}, `"xy"`},
		{"in one number", `[4735]`, []textRange{{1, 2, nil}, {3, 4, nil}}, `[1715]`},
		{"in one escape", `"\u0045B"`, []textRange{{1, 3, []byte("x")}, {4, 8, []byte("y")}}, `"xy"`},
		{"that are empty", `"AMBER"`, []textRange{{0, 0, []byte("x")}, {2, 2, []byte("y")}}, `"AMBER"`},
		{"with text that needs escapes", `"AMBER"`, []textRange{{1, 6, []byte("\"\\\n")}}, `"\"\\\n"`},
		{"in plain text", `AMBER lamp`, []textRange{{0, 0, []byte("x")}, {0, 2, []byte(`"`)}, {6, 10, nil}}, `"BER `},
	} {
		got, _, err := keepPartial(new(budget), []byte(c.piece), jsonState{}, false, c.matches)
		if err != nil {
			t.Fatal(err)
		}
		if out := replaced(c.piece, got); out != c.want {
			t.Errorf("matches %s: %s, want %s", c.name, out, c.want)
		}
	}
	if _, _, err := keepPartial(new(budget), []byte(`"a"`), jsonState{}, false, []textRange{{1, 2, []byte("\xff")}}); err == nil {
		t.Error("a replacement that is no UTF-8 passes")
	}
}

// FuzzArguments cuts any text into pieces, sends them as the arguments of a
// tool and takes a part of the text out. No byte of that part is in what the
// client gets, but for the punctuation of JSON, true, false and null, and the
// signs, the point and the letter of a number, which it has only where they
// are the ones of a JSON text; and arguments that are JSON stay JSON.
func FuzzArguments(f *testing.F) {
	for i, text := range []string{
		`{"CITY": "AMBER", "N": [4735, -0.5e+7, true, false, null], "\u00E9\n": {"A": ""}}`,
		`{"É€😀":"\uD83D\uDE00\\\"","":[]}`, `tell AMBER now`, `trust AMBER 4735`, `{"a": 2026-12-26}`,
		`{"a": 1} AMBER`, `[true, nullify, 1e5x]`, "\"a\nb\" 1", `"\uD83D\x"`,
		strings.Repeat(`{"N":[`, 40) + `"AMBER"` + strings.Repeat(`,"A"],"B":1}`, 40),
	} {
		for j, cuts := range [][]byte{{}, {uint8(5 * i)}, {7, 3, 12}, {1, 1, 1, 1, 1, 1, 1, 1}} {
			f.Add(uint8(i+j), text, cuts, uint16(3*j), uint16(9+4*i))
		}
	}
	f.Fuzz(func(t *testing.T, which uint8, text string, cuts []byte, from, size uint16) {
		if len(text) == 0 || len(text) > 1<<12 {
			return
		}
		text = strings.ToValidUTF8(text, "?")
		pieces := cutText(text, cuts)
		start := int(from) % len(text)
		end := min(start+int(size)%len(text)+1, len(text))
		all := argumentStreams()
		s := all[int(which)%len(all)]
		got := redactStream(t, s.format, s.payload, pieces, start, end, "#")
		whole := redactWhole(t, text, start, end)
		// A match that starts or ends inside a character takes in all of it.
		for !utf8.RuneStart(text[start]) {
			start--
		}
		for end < len(text) && !utf8.RuneStart(text[end]) {
			end++
		}
		checkRedactedPieces(t, pieces, got, start, end)
		checkWholeArguments(t, text, whole, start, end)
	})
}

// cutText cuts text at characters into pieces of the lengths that cuts says.
func cutText(text string, cuts []byte) []string {
	var pieces []string
	for _, n := range cuts {
		at := min(int(n), len(text))
		for at > 0 && at < len(text) && text[at]&0xC0 == 0x80 {
			at--
		}
		pieces, text = append(pieces, text[:at]), text[at:]
	}
	return append(pieces, text)
}

// checkRedactedPieces checks what the client got for the pieces of a text whose
// bytes from up to to were taken out.
func checkRedactedPieces(t *testing.T, pieces, got []string, from, to int) {
	t.Helper()
	text := strings.Join(pieces, "")
	at := 0
	var s jsonState
	for i, piece := range pieces {
		var matches []textRange
		if from < at+len(piece) && to > at {
			matches = []textRange{{max(from-at, 0), min(to-at, len(piece)), []byte("#")}}
		}
		ranges, _, err := keepPartial(new(budget), []byte(piece), s, false, matches)
		if err != nil {
			t.Fatal(err)
		}
		if out := replaced(piece, ranges); out != got[i] {
			t.Fatalf("the client gets %q for the piece %q, want %q", got[i], piece, out)
		}
		gone := make([]bool, len(piece))
		for _, r := range ranges {
			for j := r.from; j < r.to; j++ {
				gone[j] = true
			}
			checkMask(t, text[:at+r.from], piece[r.from:r.to], string(r.with))
		}
		for _, m := range matches {
			for j := m.from; j < m.to; j++ {
				if !gone[j] && !mayStay(text, at, at+len(piece), at+j) {
					t.Fatalf("%q without %d to %d is %q: the byte %d stays", pieces, from, to, got, at+j)
				}
			}
		}
		for _, c := range []byte(piece) {
			s = s.next(c)
		}
		at += len(piece)
		checkState(t, text[:at])
	}
	if json.Valid([]byte(text)) && after(text).at != jsonPlain && !torn(pieces, from, to) {
		if a, b := shapeOf(strings.Join(got, "")), shapeOf(text); a != b {
			t.Fatalf("%q without %d to %d is %q: %s, want %s", pieces, from, to, got, a, b)
		}
	}
}

// checkMask checks that with, which stands for the text old behind before, says
// nothing of it: beside the replacement # it is a number of ones, null, or a
// part of the escape sequences \u0020 and \/. A number that the piece has whole
// keeps what is not covered of it, and a literal of which the client has the
// first letters gets the other ones.
func checkMask(t *testing.T, before, old, with string) {
	t.Helper()
	if !slices.ContainsFunc(strings.Split(with, "#"), func(part string) bool {
		return !slices.Contains([]string{"1", ".1", "null", "/"}, part) && !strings.Contains(`\u0020`, part) //nolint:gocritic // the part is looked for in the escape sequence.
	}) {
		return
	}
	if len(old) == len(with) && json.Valid([]byte(old)) && json.Valid([]byte(with)) {
		return
	}
	if word := before[strings.LastIndexAny(before, jsonDelimiters)+1:]; word != "" && slices.Contains([]string{"true", "false", "null"}, word+with) {
		return
	}
	t.Fatalf("%q stands for %q behind %q", with, old, before)
}

// mayStay reports whether the byte at i of text, which a match covers, may be
// in what the client gets of the piece from start to end.
func mayStay(text string, start, end, i int) bool {
	if isDelimiter(text[i]) {
		return true
	}
	first := strings.LastIndexAny(text[:i], jsonDelimiters) + 1
	last := i + strings.IndexAny(text[i:]+" ", jsonDelimiters)
	if last >= end || !begins(text[:last]) {
		return false
	}
	switch word := text[first:last]; word {
	case "true", "false", "null":
		return true
	default:
		return first >= start && json.Valid([]byte(word)) && strings.IndexByte("+-.eE", text[i]) >= 0
	}
}

// redactWhole takes the bytes from up to to out of the arguments text of a tool
// in an answer that is no stream, and returns the answer.
func redactWhole(t *testing.T, text string, from, to int) []byte {
	t.Helper()
	payload := `{"choices":[{"message":{"tool_calls":[{"function":{"arguments":` + quoteJSON(t, text) + `}}]}}]}`
	e, err := NewReader(Format{Dialect: v1alpha1.AIDialectOpenAI, API: APIChat, Operation: OpGenerate}, FramingNone, AnswerOptions{}).Read([]byte(payload))
	if err != nil {
		t.Fatal(err)
	}
	body, err := e.Redact([]Replacement{{Text: 0, From: from, To: to, With: "#"}}, 0)
	if err != nil {
		t.Fatal(err)
	}
	return body
}

// checkWholeArguments checks what redactWhole made of text: of the match
// nothing stays but the punctuation of JSON, and JSON stays JSON. Of a text that
// is none stays what does of a piece.
func checkWholeArguments(t *testing.T, text string, body []byte, from, to int) {
	t.Helper()
	d := redaction{budget: new(budget)}
	ranges, err := d.keepJSON([]byte(text), []textRange{{from, to, []byte("#")}})
	if err != nil {
		t.Fatal(err)
	}
	gone := make([]bool, len(text))
	for _, r := range ranges {
		for j := r.from; j < r.to; j++ {
			gone[j] = true
		}
	}
	valid := func(s string) bool {
		return jsonval.Validate([]byte(s), jsonval.ScanOptions{MaxDepth: jsonval.MaxDepthLimit, AllowDuplicateNames: true}) == nil
	}
	for j := from; j < to; j++ {
		if !gone[j] && !isDelimiter(text[j]) && (valid(text) || !mayStay(text, 0, len(text), j)) {
			t.Fatalf("%q without %d to %d is %q: the byte %d stays", text, from, to, replaced(text, ranges), j)
		}
	}
	if out := replaced(text, ranges); valid(text) && !valid(out) {
		t.Fatalf("%q without %d to %d is %q", text, from, to, out)
	}
	if want := []byte(quoteJSON(t, replaced(text, ranges))); !bytes.Contains(body, want) {
		t.Fatalf("%q without %d to %d is %s, want the arguments %s", text, from, to, body, want)
	}
}
