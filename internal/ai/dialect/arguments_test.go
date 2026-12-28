// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package dialect

import (
	"encoding/json"
	"errors"
	"regexp"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/ravindu-rev/ruralz/internal/jsonval"
)

// behind returns an Arguments that has got text.
func behind(tb testing.TB, text string) *Arguments {
	tb.Helper()
	a := new(Arguments)
	if out, err := a.Redact([]byte(text), nil, false, 0, nil); string(out) != text || err != nil {
		tb.Fatalf("%q without a replacement is %q, %v", text, out, err)
	}
	return a
}

// TestArgumentsRead: a JSON text reads as whoever parses it has it, by whole
// characters: what has not arrived as a whole waits, unless nothing follows.
func TestArgumentsRead(t *testing.T) {
	for _, c := range []struct {
		name         string
		before, text string
		reads        string
		n            int    // The bytes read, all where it is 0.
		last         string // What it reads as where nothing follows, reads where it is "".
	}{
		{"nothing", ``, ``, ``, 0, ""},
		{"no escape", ``, `{"a": "tell", "b": [1, true]}`, `{"a": "tell", "b": [1, true]}`, 0, ""},
		{"the short escapes", ``, `"a\"b\\c\/d\be\ff\ng\rh\ti"`, "\"a\"b\\c/d\be\ff\ng\rh\ti\"", 0, ""},
		{"escapes of a code point", ``, `{"\u0061\u00E9\u4e16": "\u00e9"}`, `{"aé世": "é"}`, 0, ""},
		{"a surrogate pair", ``, `"x\ud83d\uDE00y"`, `"x😀y"`, 0, ""},
		{"half a pair", ``, `"\ud83dx\ude00\ud83d\n\ud83d\u0041"`, "\"\ufffdx\ufffd\ufffd\n\ufffdA\"", 0, ""},
		{"an escaped backslash", ``, `"\\u0041\\\u0041"`, `"\u0041\A"`, 0, ""},
		{"from the middle of a string", `{"a": "te`, `ll\u0041", "\u0042": 1}`, `llA", "B": 1}`, 0, ""},

		{"the start of an escape", `"`, `ab\`, `ab`, 2, `ab\`},
		{"the start of one of a code point", `"`, `ab\u`, `ab`, 2, `ab\u`},
		{"most of one", `"`, `\u00e`, ``, -1, `\u00e`},
		{"the first half of a pair", `"`, `a\ud83d`, `a`, 1, "a\ufffd"},
		{"the start of the second half", `"`, `a\ud83d\`, `a`, 1, "a\ufffd\\"},
		{"more of it", `"`, `a\ud83d\uD`, `a`, 1, "a\ufffd\\uD"},
		{"most of it", `"`, `a\ud83d\udEf`, `a`, 1, "a\ufffd\\udEf"},
		{"the start of what is no second half", `"`, `a\ud83d\n\ud83d\u00`, "a\ufffd\n\ufffd", 15, "a\ufffd\n\ufffd\\u00"},
		{"the start of another first half", `"`, `\ud83d\ud8`, "\ufffd", 6, "\ufffd\\ud8"},
		{"the second half alone", `"`, `\ude00\ude00`, "\ufffd\ufffd", 0, ""},
	} {
		a := behind(t, c.before)
		buf := make([]byte, 0, len(c.text))
		check := func(last bool, reads string, n int) {
			t.Helper()
			for _, as := range []Reading{AsWritten, AsRepaired} {
				got, read, two := a.Read(buf, []byte(c.text), as, last)
				if string(got) != reads || read != n || two {
					t.Errorf("%s: %q reads as %q up to %d with last %v, and in two ways: %v, want %q up to %d", c.name, c.text, got, read, last, two, reads, n)
				}
				if len(got) > len(c.text) {
					t.Errorf("%s: %q takes %d bytes to read", c.name, c.text, len(got))
				}
			}
		}
		n := max(c.n, 0)
		if c.n == 0 {
			n = len(c.text)
		}
		if c.last == "" {
			c.last = c.reads
		}
		check(false, c.reads, n)
		check(true, c.last, len(c.text))
	}
	text := []byte(`{"a": "no escape"}`)
	if got, _, _ := new(Arguments).Read(nil, text, AsWritten, false); &got[0] != &text[0] {
		t.Error("a text without an escape sequence is copied")
	}
}

// TestArgumentsBroken: from the first byte on that JSON does not have where it is,
// a text reads in two ways: as it is written, and with what looks like an escape
// sequence taken for one, as a client reads it that repairs it. Both wait for the
// rest of what may be one.
func TestArgumentsBroken(t *testing.T) {
	for _, c := range []struct {
		name                    string
		before, text            string
		n                       int // The bytes read, all where it is 0.
		written, repaired       string
		lastWritten, lastRepair string // Where nothing follows, if that is another.
	}{
		{"no JSON at all", ``, `tell \u0041 \n`, 0, `tell \u0041 \n`, "tell A \n", "", ""},
		{"no JSON at all, and no escape", ``, `tell \x \g`, 0, `tell \x \g`, `tell \x \g`, "", ""},
		{"a comma too many", ``, `{"\u0041":1,} {"\u0042":"\u0043"}`, 0, `{"A":1,} {"\u0042":"\u0043"}`, `{"A":1,} {"B":"C"}`, "", ""},
		{"a word that is none", ``, `{"\u0041": x, "\u0042"}`, 0, `{"A": x, "\u0042"}`, `{"A": x, "B"}`, "", ""},
		{"a line feed in a string", ``, "\"\\u0041\n\\u0042\"", 0, "\"A\n\\u0042\"", "\"A\nB\"", "", ""},
		{"an escape that is none", ``, `"\u0041\x\u0042"`, 0, `"A\x\u0042"`, `"A\xB"`, "", ""},
		{"that of a single quote, which JSON does not have", ``, `"\u0041\'s \u0042"`, 0, `"A\'s \u0042"`, `"A's B"`, "", ""},
		{"that of a single quote in broken text", `x`, `\'\\'\u0042`, 0, `\'\\'\u0042`, `'\'B`, "", ""},
		{"one with a digit that is none", ``, `"\u0041\u00g1\u0042"`, 0, `"A\u00g1\u0042"`, `"A\u00g1B"`, "", ""},
		{"one that another cuts short", ``, `"\u00\u0042"`, 0, `"\u00\u0042"`, `"\u00B"`, "", ""},
		{"an escape outside of a string", ``, `\u0041"\u0042"`, 0, `\u0041"\u0042"`, `A"B"`, "", ""},
		{"one behind a value", ``, `{"a":1\u0041}`, 0, `{"a":1\u0041}`, `{"a":1A}`, "", ""},
		{"an escaped backslash", `x`, `\\u0041\\\u0042`, 0, `\\u0041\\\u0042`, `\u0041\B`, "", ""},
		{"a surrogate pair", `x`, `\ud83d\ude00\ud83d.`, 0, `\ud83d\ude00\ud83d.`, "😀\ufffd.", "", ""},
		{"text behind a text", `{"a":1}`, ` \u0041 `, 0, ` \u0041 `, " A ", "", ""},

		{"the start of an escape", `x`, `ab\`, 2, `ab`, `ab`, `ab\`, `ab\`},
		{"most of one", `x`, `ab\u004`, 2, `ab`, `ab`, `ab\u004`, `ab\u004`},
		{"the first half of a pair", `x`, `\u0041\ud83d\ude`, 6, `\u0041`, `A`, `\u0041\ud83d\ude`, "A\ufffd\\ude"},
	} {
		a := behind(t, c.before)
		n := c.n
		if n == 0 {
			n = len(c.text)
		}
		if c.lastWritten == "" {
			c.lastWritten, c.lastRepair = c.written, c.repaired
		}
		for _, r := range []struct {
			as    Reading
			last  bool
			reads string
			n     int
			two   bool
		}{
			{AsWritten, false, c.written, n, c.written != c.repaired},
			{AsRepaired, false, c.repaired, n, c.written != c.repaired},
			{AsWritten, true, c.lastWritten, len(c.text), c.lastWritten != c.lastRepair},
			{AsRepaired, true, c.lastRepair, len(c.text), c.lastWritten != c.lastRepair},
		} {
			got, read, two := a.Read(nil, []byte(c.text), r.as, r.last)
			if string(got) != r.reads || read != r.n || two != r.two {
				t.Errorf("%s: %q reads as %q up to %d with %d and last %v, and in two ways: %v, want %q up to %d, and %v",
					c.name, c.text, got, read, r.as, r.last, two, r.reads, r.n, r.two)
			}
		}
	}
}

// TestArgumentsCut: a text is never cut inside of an escape sequence that a
// reading has.
func TestArgumentsCut(t *testing.T) {
	for _, c := range []struct {
		name         string
		before, text string
		as           Reading
		at           int
		place, reads int
	}{
		{"no escape", `"`, `tell`, AsWritten, 2, 2, 2},
		{"in front of an escape", `"`, `a\u0041b`, AsWritten, 1, 1, 1},
		{"in an escape", `"`, `a\u0041b`, AsWritten, 4, 1, 1},
		{"behind an escape", `"`, `a\u0041b`, AsWritten, 7, 7, 2},
		{"at the end", `"`, `a\u00e9b`, AsRepaired, 8, 8, 4},
		{"in the second half of a pair", `"`, `\n\ud83d\ude00b`, AsWritten, 8, 2, 1},
		{"in an escape of broken text, as written", `x`, `a\u0041b`, AsWritten, 4, 4, 4},
		{"in an escape of broken text, as repaired", `x`, `a\u0041b`, AsRepaired, 4, 1, 1},
		{"behind an escape of broken text, as written", `x`, `a\u0041b`, AsWritten, 7, 7, 7},
		{"behind an escape of broken text, as repaired", `x`, `a\u0041b`, AsRepaired, 7, 7, 2},
	} {
		if place, reads := behind(t, c.before).Cut([]byte(c.text), c.as, c.at); place != c.place || reads != c.reads {
			t.Errorf("%s: %q cut at %d is cut at %d, behind what reads as %d bytes, want %d and %d", c.name, c.text, c.at, place, reads, c.place, c.reads)
		}
	}
}

// TestArgumentsLocate: a place in what a text reads as is that of the same
// character in the text, and one inside of a character moves out of it.
func TestArgumentsLocate(t *testing.T) {
	for _, c := range []struct {
		name         string
		before, text string
		in, out      []Replacement
		as           Reading
	}{
		{"no escape", `"`, `tell AMBER`, []Replacement{{From: 5, To: 10}}, []Replacement{{From: 5, To: 10}}, AsWritten},
		{"behind an escape", `"`, `\u0041BC`, []Replacement{{From: 0, To: 1}, {From: 1, To: 2}, {From: 3, To: 3}}, []Replacement{{From: 0, To: 6}, {From: 6, To: 7}, {From: 8, To: 8}}, AsWritten},
		{"around escapes", `"`, `a\nb\u00e9c\ud83d\ude00d`, []Replacement{{From: 1, To: 5}, {From: 6, To: 10}}, []Replacement{{From: 1, To: 10}, {From: 11, To: 23}}, AsWritten},
		{"inside of characters", `"`, `a\u00e9\ud83d\ude00b`, []Replacement{{From: 2, To: 4}, {From: 6, To: 6}}, []Replacement{{From: 1, To: 19}, {From: 7, To: 19}}, AsWritten},
		{"empty ones at the ends", ``, `"\n"`, []Replacement{{From: 0, To: 0}, {From: 1, To: 1}, {From: 2, To: 2}, {From: 3, To: 3}}, []Replacement{{From: 0, To: 0}, {From: 1, To: 1}, {From: 3, To: 3}, {From: 4, To: 4}}, AsWritten},
		{"at an escape that has not arrived", `"`, `a\nb\ud8`, []Replacement{{From: 2, To: 3}, {From: 3, To: 3}}, []Replacement{{From: 3, To: 4}, {From: 4, To: 4}}, AsWritten},
		{"in plain text", ``, `x\nb`, []Replacement{{From: 1, To: 3}}, []Replacement{{From: 1, To: 3}}, AsWritten},
		{"in plain text as it is repaired", ``, `x\nb`, []Replacement{{From: 1, To: 3}}, []Replacement{{From: 1, To: 4}}, AsRepaired},
		{"over the byte that breaks the text", ``, `"\u0041" \u0042C`, []Replacement{{From: 1, To: 11}}, []Replacement{{From: 1, To: 16}}, AsWritten},
		{"over it as it is repaired", ``, `"\u0041" \u0042C`, []Replacement{{From: 1, To: 5}}, []Replacement{{From: 1, To: 15}}, AsRepaired},
		{"over an escaped single quote", `"`, `it\'s\u0042`, []Replacement{{From: 0, To: 4}, {From: 4, To: 5}}, []Replacement{{From: 0, To: 5}, {From: 5, To: 11}}, AsRepaired},
	} {
		got := append([]Replacement(nil), c.in...)
		a := behind(t, c.before)
		was := *a
		a.Locate([]byte(c.text), c.as, got)
		for i := range got {
			if got[i] != c.out[i] {
				t.Errorf("%s: %+v in what %q reads as is %+v, want %+v", c.name, c.in[i], c.text, got[i], c.out[i])
			}
		}
		if *a != was {
			t.Errorf("%s: Locate moves on", c.name)
		}
	}
}

// TestArgumentsMore: a match that goes over the border of two pieces shows once
// in each string that it is in, wherever the border is, and one that only comes
// next to another shows as well.
func TestArgumentsMore(t *testing.T) {
	for _, c := range []struct {
		name   string
		pieces string // with a | between them
		match  string
		want   string
	}{
		{"in a string", `{"a": "tell AM|BER now"}`, "AMBER", `{"a": "tell #| now"}`},
		{"over three pieces", `{"a": "tell A|MBE|R now"}`, "AMBER", `{"a": "tell #|| now"}`},
		{"with an empty piece", `{"a": "tell AM||BER now"}`, "AMBER", `{"a": "tell #|| now"}`},
		{"into the next string", `{"a": "AM", |"b": "BER"}`, `AM", "b": "BER`, `{"a": "#", |"#": "#"}`},
		{"up to the end of a string", `{"a": "AM|", "b": "BER"}`, `AM", "b": "BER`, `{"a": "#|", "#": "#"}`},
		{"an escape sequence", `{"a": "x\|nAMBER"}`, `\nAMBER`, `{"a": "x#\|/#"}`},
		{"behind an escape sequence", `{"a": "x\n|AMBER"}`, `\nAMBER`, `{"a": "x#|"}`},
		{"in plain text", `tell AM|B|ER now`, "AMBER", `tell #|| now`},
		{"in a string that is none", "\"AM\nB|ER\" 1", "AM\nBER", "\"#|\" 1"},
		{"up to where the text is plain", "\"AM|B\nER\" 1", "AMB\nER", "\"#|\" 1"},
	} {
		var got []string
		a := new(Arguments)
		text := strings.ReplaceAll(c.pieces, "|", "")
		from := strings.Index(text, c.match)
		to, at := from+len(c.match), 0
		for piece := range strings.SplitSeq(c.pieces, "|") {
			var rs []Replacement
			if from < at+len(piece) && to > at {
				rs = []Replacement{{From: max(from-at, 0), To: min(to-at, len(piece)), With: "#"}}
			}
			out, err := a.Redact([]byte(piece), rs, from < at, 0, nil)
			if err != nil {
				t.Fatalf("%s: %v", c.name, err)
			}
			got = append(got, string(out))
			at += len(piece)
		}
		if joined := strings.Join(got, "|"); joined != c.want {
			t.Errorf("%s: %q without %q is %q, want %q", c.name, c.pieces, c.match, joined, c.want)
		}
	}
	// Two matches side by side.
	a := new(Arguments)
	first, err := a.Redact([]byte(`"AM`), []Replacement{{From: 1, To: 3, With: "#"}}, false, 0, nil)
	if err != nil {
		t.Fatal(err)
	}
	if next, err := a.Redact([]byte(`BER"`), []Replacement{{From: 0, To: 3, With: "#"}}, false, 0, nil); string(first) != `"#` || string(next) != `#"` || err != nil {
		t.Errorf("another match at the border: %q, %q, %v", first, next, err)
	}
	// Nothing has changed after an error.
	was := *a
	if _, err := a.Redact([]byte(`, "AMBER"`), []Replacement{{From: 3, To: 8, With: "#"}}, false, 1, nil); !errors.Is(err, jsonval.ErrTooLarge) || *a != was {
		t.Errorf("without memory: %v, and %+v, want %+v", err, *a, was)
	}
}

// readings returns what a JSON text reads as in both ways, worked out without an
// Arguments: up to where it breaks by jsonval, and from there on by the escape
// sequences that encoding/json has. The second result says that the first part is
// known, which it is of a JSON text alone. JSON has no \', which breaks a text from its
// backslash on.
func readings(text string) (repaired string, known bool) {
	at := 0
	var s jsonState
	for at < len(text) {
		in := s.at
		if s = s.next(text[at]); s.at == jsonPlain {
			if in == jsonEscape && text[at] == '\'' {
				at--
			}
			break
		}
		at++
	}
	var out []byte
	if at == len(text) {
		opts := jsonval.ScanOptions{MaxDepth: jsonval.MaxDepthLimit, AllowDuplicateNames: true}
		if jsonval.Validate([]byte(text), opts) != nil {
			return "", false
		}
		scan, from := jsonval.NewScanner([]byte(text), opts), 0
		for tok, err := scan.Next(); err == nil; tok, err = scan.Next() {
			if tok.Kind == jsonval.KindString || tok.Kind == jsonval.KindName {
				out = append(out, text[from:tok.Offset+1]...)
				out = jsonval.AppendUnescaped(out, []byte(text)[tok.Offset+1:tok.End-1])
				from = tok.End - 1
			}
		}
		return string(out) + text[from:], true
	}
	before, _, _ := new(Arguments).Read(nil, []byte(text[:at]), AsWritten, true)
	sequence := regexp.MustCompile(`\\u[dD][89abAB][0-9a-fA-F]{2}\\u[dD][c-fC-F][0-9a-fA-F]{2}|\\u[0-9a-fA-F]{4}|\\['"\\/bfnrt]`)
	return string(before) + sequence.ReplaceAllStringFunc(text[at:], func(raw string) string {
		if raw == `\'` {
			return "'"
		}
		var char string
		if err := json.Unmarshal([]byte(`"`+raw+`"`), &char); err != nil {
			return "no escape sequence: " + raw
		}
		return char
	}), true
}

// FuzzArgumentsRead: however a text is cut, its pieces read as the whole does, in
// both ways, and that is what encoding a JSON text undoes. A range of what it reads
// as is located where the text that reads as it stands.
func FuzzArgumentsRead(f *testing.F) {
	for _, text := range []string{
		`{"CITY": "AMBER\n", "N": [4735, -0.5e+7, true], "\u00E9\n": {"A": "\\\""}}`,
		`{"\ud83d\ude00":"\uD83D\uDE00\ud83dx\ude00\u4e16"}`, `tell \u0041`, `{"a": "\x\u0041"}`, "\"\\u0041\n\\u0042\"", `"\ud83d\ud83d\ude`,
		`{"a":1,} {"\u0041":"\ud83d\ude00\\u0041"}`, `[1]\ud83d\ud83d\ude00\`, strings.Repeat(`[`, 70) + `"\u0041"`,
		`{"a":"it\'s \u0041"}`, `{\'a\':'\\\'\u0041'}`,
	} {
		for _, cuts := range [][]byte{{}, {3, 1, 4, 1, 5, 9, 2, 6}, {1, 1, 1, 1, 1, 1, 1, 1, 1, 1, 1, 1, 1, 1, 1, 1}} {
			f.Add(text, cuts, uint16(3), uint16(5))
		}
	}
	f.Fuzz(func(t *testing.T, text string, cuts []byte, from, size uint16) {
		if len(text) > 1<<12 {
			return
		}
		written, n, two := new(Arguments).Read(nil, []byte(text), AsWritten, true)
		repaired, m, again := new(Arguments).Read(nil, []byte(text), AsRepaired, true)
		if n != len(text) || m != len(text) || two != again || two == (string(written) == string(repaired)) {
			t.Fatalf("%q is read up to %d and %d, in two ways: %v and %v, as %q and %q", text, n, m, two, again, written, repaired)
		}
		if want, known := readings(text); known && string(repaired) != want {
			t.Fatalf("%q reads as %q, want %q", text, repaired, want)
		}
		if after(text).at != jsonPlain && two {
			t.Fatalf("%q does not break, and reads in two ways", text)
		}
		for as, whole := range map[Reading][]byte{AsWritten: written, AsRepaired: repaired} {
			checkReading(t, as, text, whole, cuts, int(from), int(size))
		}
	})
}

// checkReading checks that text reads as whole does when it is cut into pieces,
// and where a range of size bytes from the byte from on is located in it.
func checkReading(t *testing.T, as Reading, text string, whole, cuts []byte, from, size int) {
	t.Helper()
	var joined, held []byte
	a := new(Arguments)
	for i, piece := range append(cutText(text, cuts), "") {
		last := i > len(cuts)
		held = append(held, piece...)
		reads, n, _ := a.Read(nil, held, as, last)
		if _, m, _ := a.Read(nil, held, AsWritten, last); m != n {
			t.Fatalf("%q: %q is read up to %d, and as it is written up to %d", text, held, n, m)
		}
		if waits := len(held) - n; waits >= 12 || last && waits > 0 {
			t.Fatalf("%q: %d bytes of %q wait", text, waits, held)
		}
		joined = append(joined, reads...)
		if _, err := a.Redact(held[:n], nil, false, 0, nil); err != nil {
			t.Fatal(err)
		}
		held = held[n:]
	}
	if string(joined) != string(whole) {
		t.Fatalf("%q reads as %q in pieces, want %q", text, joined, whole)
	}
	if len(whole) == 0 {
		return
	}
	start := from % len(whole)
	end := min(start+size%len(whole), len(whole))
	rs := []Replacement{{From: start, To: end}}
	new(Arguments).Locate([]byte(text), as, rs)
	r := rs[0]
	if r.From < 0 || r.To < r.From || r.To > len(text) {
		t.Fatalf("%d to %d in what %q reads as is %+v", start, end, text, r)
	}
	// What is before, in and behind the range reads as its part of the whole.
	b := behind(t, text[:r.From])
	before, _, _ := new(Arguments).Read(nil, []byte(text[:r.From]), as, true)
	in, _, _ := b.Read(nil, []byte(text[r.From:r.To]), as, true)
	if len(before) > start || len(before)+len(in) < end || !strings.HasPrefix(string(whole), string(before)+string(in)) {
		t.Fatalf("%d to %d in what %q reads as is %+v: %q behind %q", start, end, text, r, in, before)
	}
	if start-len(before) >= utf8.UTFMax || len(before)+len(in)-end >= utf8.UTFMax {
		t.Fatalf("%d to %d in what %q reads as is %+v: %q behind %q is more than whole characters", start, end, text, r, in, before)
	}
	// A cut at either end is where it is, and one inside of an escape sequence in
	// front of that.
	for at, reads := range map[int]int{r.From: len(before), r.To: len(before) + len(in)} {
		if place, n := new(Arguments).Cut([]byte(text), as, at); place != at || n != reads {
			t.Fatalf("%q cut at %d is cut at %d, behind what reads as %d bytes, want %d", text, at, place, n, reads)
		}
	}
	for at := range len(text) {
		if !utf8.RuneStart(text[at]) {
			continue
		}
		place, n := new(Arguments).Cut([]byte(text), as, at)
		left, _, _ := new(Arguments).Read(nil, []byte(text[:place]), as, true)
		if place > at || at-place >= 12 || len(left) != n || !strings.HasPrefix(string(whole), string(left)) {
			t.Fatalf("%q cut at %d is cut at %d, behind what reads as %d bytes: %q", text, at, place, n, left)
		}
	}
}
