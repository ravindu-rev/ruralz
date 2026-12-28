// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package dialect

import (
	"bytes"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/ravindu-rev/ruralz/internal/jsonval"
	"github.com/ravindu-rev/ruralz/internal/testkit/allocs"
	"github.com/ravindu-rev/ruralz/pkg/config/v1alpha1"
)

// calling returns a part that is a piece of a call with the entries of partialArgs,
// which goes on in the next part.
func calling(entries ...string) string {
	return `{"functionCall":{"partialArgs":[` + strings.Join(entries, ",") + `],"willContinue":true}}`
}

// entry returns a piece of the string at path, after which another one comes where
// more says so.
func entry(path, text string, more bool) string {
	out := `{"jsonPath":` + asString(path) + `,"stringValue":` + asString(text)
	if more {
		out += `,"willContinue":true`
	}
	return out + "}"
}

// asString returns text, which is UTF-8, as a JSON string.
func asString(text string) string {
	out, err := jsonval.AppendString(nil, text)
	if err != nil {
		return err.Error()
	}
	return string(out)
}

const (
	// named begins a call whose arguments follow, and called ends one.
	named  = `{"functionCall":{"name":"f","willContinue":true}}`
	called = `{"functionCall":{}}`
)

// geminiChunk returns the payload of a chunk with the parts, and with the reason
// for the end of the answer unless that is "".
func geminiChunk(parts, reason string) string {
	if reason != "" {
		reason = `,"finishReason":"` + reason + `"`
	}
	return `{"candidates":[{"content":{"role":"model","parts":[` + parts + `]}` + reason + `}],"modelVersion":"g","responseId":"r"}`
}

// runsOf writes down the pieces of runs that an event has, as the number of their
// block, their Place and their text, and behind a bar the runs that end with it, each
// with the jsonPath that Late writes for it.
func runsOf(e *Event) string {
	var out []string
	for i, t := range e.Texts {
		if run, ok := e.Run(i); ok {
			out = append(out, fmt.Sprintf("%d%s=%s", run.Block, run.Place, e.TextBytes(nil, t)))
		}
	}
	out = append(out, "|")
	paths := slices.Collect(e.Paths())
	for run := range e.Ends() {
		end := strconv.Itoa(run.Block) + run.Place
		if paths[0] != "" {
			end += " as " + paths[0]
		}
		out, paths = append(out, end), paths[1:]
	}
	return strings.Join(append(out, paths...), " ")
}

// TestRunsOfPartialArgs: each string that Vertex AI gives in pieces of partialArgs is
// a run of its own, named by its call and the place that its paths say. It ends with
// the piece that promises no other, with its call, or with the answer, and never with a
// chunk in which another one may follow.
func TestRunsOfPartialArgs(t *testing.T) {
	const signed = `{"thoughtSignature":"QQ=="}`
	for _, c := range []struct {
		name string
		// parts are those of each chunk, or the reason for the end of the answer.
		parts, want []string
	}{
		{
			"a string over many chunks",
			[]string{named, calling(entry("$.a", "New ", true)), calling(entry("$.a", "York", true)), calling(entry("$.a", "", false)), called},
			[]string{"|", "0$['a']=New  |", "0$['a']=York |", "0$['a']= | 0$['a'] as $.a", "|"},
		},
		{
			"a string that ends with its call",
			[]string{named, calling(entry("$.a", "x", true)), called},
			[]string{"|", "0$['a']=x |", "| 0$['a'] as $.a"},
		},
		{
			"a string that ends with a text",
			[]string{calling(entry("$.a", "x", true)), `{"text":"y"}`, "STOP"},
			[]string{"0$['a']=x |", "1=y | 0$['a'] as $.a", "| 1"},
		},
		{
			"a string that ends with a thought",
			[]string{calling(entry("$.a", "x", true)), `{"text":"y","thought":true}`},
			[]string{"0$['a']=x |", "1=y | 0$['a'] as $.a"},
		},
		{
			"a string that ends with another call",
			[]string{calling(entry("$.a", "x", true)), `{"executableCode":{"language":"PYTHON","code":"y z"}}`},
			[]string{"0$['a']=x |", "| 0$['a'] as $.a"},
		},
		{
			"a string that ends with the answer",
			[]string{calling(entry("$.a", "x", true)), "MAX_TOKENS"},
			[]string{"0$['a']=x |", "| 0$['a'] as $.a"},
		},
		{
			"strings side by side",
			[]string{calling(entry("$.a", "x", true)), calling(entry("$.b", "y", true)), calling(entry("$.a", "z", false)), calling(entry("$.b", "", false))},
			[]string{"0$['a']=x |", "0$['b']=y |", "0$['a']=z | 0$['a'] as $.a", "0$['b']= | 0$['b'] as $.b"},
		},
		{
			"strings side by side in a chunk",
			[]string{calling(entry("$.a", "x", true), entry("$.b", "y", true), entry("$.a", "z", false)), called},
			[]string{"0$['a']=x 0$['b']=y 0$['a']=z | 0$['a'] as $.a", "| 0$['b'] as $.b"},
		},
		{
			"a string that goes on behind its last piece",
			[]string{calling(entry("$.a", "x", false)), calling(entry("$.a", "y", true)), calling(entry("$.a", "z", false), entry("$.a", "", true)), called},
			[]string{"0$['a']=x | 0$['a'] as $.a", "0$['a']=y |", "0$['a']=z 0$['a']= |", "| 0$['a'] as $.a"},
		},
		{
			"two calls with one path",
			[]string{named, calling(entry("$.a", "x", true)), called, named, calling(entry("$.a", "y", true)), called},
			[]string{"|", "0$['a']=x |", "| 0$['a'] as $.a", "|", "1$['a']=y |", "| 1$['a'] as $.a"},
		},
		{
			"two calls in a chunk",
			[]string{calling(entry("$.a", "x", true)) + "," + called + "," + calling(entry("$.a", "y", true)), called},
			[]string{"0$['a']=x 1$['a']=y | 0$['a'] as $.a", "| 1$['a'] as $.a"},
		},
		{
			"a call that says nothing of a next part",
			[]string{`{"functionCall":{"name":"f","partialArgs":[` + entry("$.a", "x", true) + `]}}`, calling(entry("$.a", "y", true))},
			[]string{"0$['a']=x | 0$['a'] as $.a", "1$['a']=y |"},
		},
		{
			"a part that holds no data",
			[]string{calling(entry("$.a", "x", true)), signed, `{"thoughtSignature":"QQ==","functionCall":{"partialArgs":[` + entry("$.a", "y", false) + `]}}`},
			[]string{"0$['a']=x |", "|", "0$['a']=y | 0$['a'] as $.a"},
		},
		{
			"pieces without a path",
			[]string{calling(`{"stringValue":"x","willContinue":true}`), calling(`{"stringValue":"y"}`), called},
			[]string{"0=x |", "0=y |", "| 0"},
		},
		{
			"paths that say one place in many ways",
			[]string{
				calling(entry("$.a.b", "s", true)), calling(entry("$['a']['b']", "t", true)), calling(entry(`$["a"].b`, "u", true)),
				calling(entry("$ .a\n[ 'b' ]", "v", true)), calling(entry(`$['\u0061']["\u0062"]`, "w", true), entry("$.a['b']", "x", true)), called,
			},
			[]string{
				"0$['a']['b']=s |", "0$['a']['b']=t |", "0$['a']['b']=u |",
				"0$['a']['b']=v |", "0$['a']['b']=w 0$['a']['b']=x |", "| 0$['a']['b'] as $.a['b']",
			},
		},
		{
			"the last of them",
			[]string{calling(entry("$.a", "x", true)), calling(entry(`$["a"]`, "y", false)), calling(entry(`$[ 'a' ]`, "z", false))},
			[]string{"0$['a']=x |", `0$['a']=y | 0$['a'] as $["a"]`, "0$['a']=z | 0$['a'] as $[ 'a' ]"},
		},
		{
			"places that look alike",
			[]string{calling(entry("$.a[0]", "x", true), entry("$.a['0']", "y", true), entry("$.a.b", "z", true), entry("$['a.b']", "u", true)), called},
			[]string{"0$['a'][0]=x 0$['a']['0']=y 0$['a']['b']=z 0$['a.b']=u |", "| 0$['a'][0] as $.a[0] 0$['a']['0'] as $.a['0'] 0$['a']['b'] as $.a.b 0$['a.b'] as $['a.b']"},
		},
		{
			"a path that says no place within a string",
			[]string{calling(entry("$.a", "x", true)), calling(entry("$.a[*]", "y", false)), calling(`{"stringValue":"z"}`), calling(entry("$.a", "u", false))},
			[]string{"0$['a']=x |", "0$['a']=y |", "0$['a']=z |", "0$['a']=u | 0$['a'] as $.a"},
		},
		{
			"a path that says no place at the end of a string",
			[]string{calling(entry("$.a", "x", true)), calling(entry("a", "y", false)), called},
			[]string{"0$['a']=x |", "0$['a']=y |", "| 0$['a'] as $.a"},
		},
		{
			"a path that says no place behind two strings",
			[]string{calling(entry("$.a", "x", true)), calling(entry("$.b", "y", true)), calling(entry("$..c", "z", false)), calling(entry("$.b", "", false)), calling(entry("$..c", "u", false)), called},
			[]string{"0$['a']=x |", "0$['b']=y |", "0$['b']=z |", "0$['b']= | 0$['b'] as $.b", "0$['a']=u |", "| 0$['a'] as $.a"},
		},
		{
			"a path that says no place behind two strings in a chunk",
			[]string{calling(entry("$.a", "x", true), entry("$.b", "y", true), entry("$..c", "z", false), entry("$.b", "", false), entry("$..c", "u", false)), called},
			[]string{"0$['a']=x 0$['b']=y 0$['b']=z 0$['b']= 0$['a']=u | 0$['b'] as $.b", "| 0$['a'] as $.a"},
		},
		{
			"paths that say no place alone",
			[]string{calling(entry("$.a", "x", false), entry("$[-1]", "y", false)), calling(entry("$.*", "z", false)), calling(entry("$.a", "u", true)), calling(entry("$.a", "v", false), entry("", "w", false)), called},
			[]string{"0$['a']=x 0=y | 0$['a'] as $.a", "0=z |", "0$['a']=u |", "0$['a']=v 0=w | 0$['a'] as $.a", "| 0"},
		},
		{
			"paths that say no place in two calls",
			[]string{calling(entry("$.a", "x", true), entry("$[-1]", "y", false)) + "," + called + "," + calling(entry("$[-1]", "z", false)), called + "," + calling(entry("$[-1]", "u", false))},
			[]string{"0$['a']=x 0$['a']=y 1=z | 0$['a'] as $.a", "2=u | 1 as $[-1]"},
		},
		{
			"other values",
			[]string{calling(`{"jsonPath":"$.a","numberValue":4111}`, `{"jsonPath":"$.b","boolValue":true}`, `{"jsonPath":"$.c","nullValue":null}`), called},
			[]string{"|", "|"},
		},
		{
			"whole arguments",
			[]string{`{"functionCall":{"name":"f","args":{"a":"x"}}}`, "STOP"},
			[]string{"|", "|"},
		},
	} {
		t.Run(c.name, func(t *testing.T) {
			r := NewReader(streamOf(v1alpha1.AIDialectGemini, APIGemini), FramingSSE, AnswerOptions{Runs: true})
			for i, parts := range c.parts {
				payload := geminiChunk(parts, "")
				if parts != "" && parts[0] != '{' {
					payload = geminiChunk("", parts)
				}
				frame := frameOf(t, FramingSSE, payload)
				e, err := r.Read(frame)
				if err != nil {
					t.Fatal(err)
				}
				if got := runsOf(e); got != c.want[i] {
					t.Errorf("chunk %d has the runs %q, want %q", i, got, c.want[i])
				}
				// Another Filter reads the chunk as the Reader has, but for the ends.
				again, err := r.Again(frame, len(frame))
				if err != nil || len(again) != 1 {
					t.Fatalf("Again() = %d events, %v", len(again), err)
				}
				if got, want := runsOf(again[0]), c.want[i][:strings.Index(c.want[i], "|")+1]; got != want {
					t.Errorf("chunk %d has the runs %q for the next Filter, want %q", i, got, want)
				}
			}
		})
	}
}

// TestLatePartialArgs: a text that was held back of a string of partialArgs goes to
// the client as one more piece of it, in front of what ends the string: with every
// late event in its place the strings of the call are what the pieces and the late
// texts make, for an answer of either framing.
func TestLatePartialArgs(t *testing.T) {
	const odd = "$['the \"x\"\\\\ é']"
	chunks := []string{
		geminiChunk(named, ""),
		geminiChunk(calling(entry("$.a", "one", true), entry(odd, "two", true)), ""),
		geminiChunk(calling(entry("$.a", "", false)), ""),
		geminiChunk(called, ""),
		geminiChunk(calling(`{"stringValue":"three","willContinue":true}`), ""),
		geminiChunk("", "STOP"),
	}
	for _, framing := range []Framing{FramingSSE, FramingArray} {
		format := streamOf(v1alpha1.AIDialectGemini, APIGemini)
		body := ""
		for _, c := range chunks {
			body += string(frameOf(t, FramingSSE, c))
		}
		if framing == FramingArray {
			format.Array = true
			body = "[" + strings.Join(chunks, "\n,\n") + "\n]\n"
		}
		r := NewReader(format, framing, AnswerOptions{Runs: true})
		var out []byte
		var late []string
		for _, frame := range frames(t, framing, []byte(body)) {
			e, err := r.Read(frame)
			if err != nil {
				t.Fatal(err)
			}
			paths := slices.Collect(e.Paths())
			for run := range e.Ends() {
				said := paths[0]
				if paths = paths[1:]; slices.ContainsFunc(e.Texts, func(x Text) bool { return string(e.TextBytes(nil, x)) == said }) {
					// The event itself has a last piece of it.
					continue
				}
				piece, err := e.Late(run, []byte(`+"é"`+"\n"), 1<<16)
				if err != nil {
					t.Fatal(err)
				}
				at := len(piece.Texts) - 1
				if again, ok := piece.Run(at); !ok || again != run || !piece.Commits || len(piece.Parts) != 1 || !piece.Parts[0].partial {
					t.Errorf("the late piece is one of the run %+v, %t, want %+v", again, ok, run)
				}
				if path := string(piece.TextBytes(nil, piece.Texts[0])); said != "" && (at != 1 || path != said) || said == "" && at != 0 {
					t.Errorf("the late event of %q has %d texts, the first is %q, want %q", run.Place, at+1, path, said)
				}
				if said != "" {
					if of, again, ok := piece.Place(0); of != run || again || !ok {
						t.Errorf("the path of the late event is that of %+v, %t, %t, want %+v", of, again, ok, run)
					}
				}
				sent, err := piece.Bytes()
				if err != nil {
					t.Fatal(err)
				}
				late = append(late, string(sent))
				out = append(out, sent...)
			}
			out = append(out, frame...)
		}
		want := []string{
			geminiLate(`{"jsonPath":` + asString(odd) + `,"stringValue":"+\"é\"\n"}`),
			geminiLate(`{"stringValue":"+\"é\"\n"}`),
		}
		for i := range want {
			if framing == FramingSSE {
				want[i] = "data: " + want[i] + "\n\n"
			} else {
				want[i] = "," + want[i]
			}
		}
		if !slices.Equal(late, want) {
			t.Errorf("%s: the late events are\n%q, want\n%q", framing, late, want)
		}

		// What the client makes of it.
		client := NewReader(format, framing, AnswerOptions{})
		got := map[string]string{}
		for _, frame := range frames(t, framing, out) {
			e, err := client.Read(frame)
			if err != nil {
				t.Fatalf("%q: %v", frame, err)
			}
			for i, x := range e.Texts {
				if run, ok := e.Run(i); ok {
					got[strconv.Itoa(run.Block)+run.Place] += string(e.TextBytes(nil, x))
				}
			}
		}
		if want := map[string]string{"0$['a']": "one", "0" + odd: "two" + "+\"é\"\n", "1": "three" + "+\"é\"\n"}; fmt.Sprint(got) != fmt.Sprint(want) {
			t.Errorf("%s: the client reads %q, want %q", framing, got, want)
		}
	}
}

// geminiLate returns the payload of the event that Late makes with an entry of
// partialArgs.
func geminiLate(entry string) string {
	return `{"candidates":[{"content":{"parts":[{"functionCall":{"partialArgs":[` + entry + `],"willContinue":true}}],"role":"model"},"index":0}],"modelVersion":"g","responseId":"r"}`
}

// TestRunsOfPartialArgsAreBounded: a stream whose calls leave strings open without
// end is over the limit of what a Reader follows, however long their paths are, and
// one that ends them goes on. The same holds for a Reader that is not asked for the
// runs, which remembers the strings all the same for a path that says no place.
func TestRunsOfPartialArgsAreBounded(t *testing.T) {
	format := streamOf(v1alpha1.AIDialectGemini, APIGemini)
	open := func(r *Reader, path string, more bool) error {
		_, err := r.Read(frameOf(t, FramingSSE, geminiChunk(calling(entry(path, "x", more)), "")))
		return err
	}
	for _, length := range []int{0, maxAddress, 40 * maxAddress} {
		for _, runs := range []bool{true, false} {
			path := func(i int) string { return "$.a" + strings.Repeat("a", length) + strconv.Itoa(i) }
			n := 0
			var bound int64
			kept := allocs.Held(func() any {
				r := NewReader(format, FramingSSE, AnswerOptions{Runs: runs})
				for ; n <= maxEntries; n++ {
					bound = r.Kept()
					if err := open(r, path(n), true); err != nil {
						if !errors.Is(err, jsonval.ErrTooLarge) {
							t.Fatal(err)
						}
						break
					}
				}
				return r
			})
			want := maxEntries
			if runs {
				want /= 1 + length/maxAddress
			}
			if n != want {
				t.Errorf("with paths of %d bytes a Reader (%t) follows %d strings, want %d", length, runs, n, want)
			}
			if kept > 1<<20 {
				t.Errorf("with paths of %d bytes a Reader (%t) keeps %d bytes", length, runs, kept)
			}
			if !runs && kept > bound {
				t.Errorf("with paths of %d bytes a Reader keeps %d bytes, and says %d", length, kept, bound)
			}
			r := NewReader(format, FramingSSE, AnswerOptions{Runs: runs})
			for i := range 2 * maxEntries {
				if err := errors.Join(open(r, path(i), true), open(r, path(i), false)); err != nil {
					t.Fatalf("string %d: %v", i, err)
				}
				if len(r.runs) != 0 || r.entries != 0 {
					t.Fatalf("behind string %d a Reader (%t) follows %d, with %d entries", i, runs, len(r.runs), r.entries)
				}
			}
		}
	}
}

// TestNumbersOfPartialArgs: what takes the place of a numberValue is the number that
// it reads as, or else the stringValue of the entry, for a client that reads it as
// protobuf does. An entry that has both already cannot be redacted.
func TestNumbersOfPartialArgs(t *testing.T) {
	for _, c := range []struct{ name, entry, with, want string }{
		{"a number", `{"jsonPath":"$.a","numberValue":4111}`, "0", `{"jsonPath":"$.a","numberValue":0}`},
		{"a text", `{"jsonPath":"$.a","numberValue":4111}`, "[card]", `{"jsonPath":"$.a","stringValue":"[card]"}`},
		{"a text for a number in front", `{"numberValue" : 4111, "jsonPath":"$.a"}`, "[card]", `{"stringValue" : "[card]", "jsonPath":"$.a"}`},
		{"the other name", `{"json_path":"$.a","number_value":4111}`, "[card]", `{"json_path":"$.a","stringValue":"[card]"}`},
		{"a name that no API has", `{"jsonPath":"$.a","new_value":4111}`, "[card]", `{"jsonPath":"$.a","new_value":"[card]"}`},
		{"a string beside it", `{"jsonPath":"$.a","stringValue":"b","numberValue":4111}`, "[card]", ""},
	} {
		t.Run(c.name, func(t *testing.T) {
			body := `{"contents":[{"role":"model","parts":[` + calling(c.entry) + `]}]}`
			r, err := Decode(v1alpha1.AIDialectGemini, Input{Method: "POST", Path: geminiPath, Body: []byte(body)}, Options{})
			if err != nil {
				t.Fatal(err)
			}
			frame := frameOf(t, FramingSSE, geminiChunk(calling(c.entry), ""))
			e, err := NewReader(streamOf(v1alpha1.AIDialectGemini, APIGemini), FramingSSE, AnswerOptions{}).Read(frame)
			if err != nil {
				t.Fatal(err)
			}
			redacted, redactErr := r.Redact(find(&r.Content, "4111", c.with), 0)
			rewritten, rewriteErr := r.Rewrite([]Rewrite{{Text: number(t, &r.Content), With: []byte(c.with)}}, 1<<20)
			answered, answerErr := e.Rewrite([]Rewrite{{Text: number(t, &e.Content), With: []byte(c.with)}}, 1<<20)
			for name, got := range map[string]struct {
				out  []byte
				err  error
				want string
			}{
				"Redact":             {redacted, redactErr, `{"contents":[{"role":"model","parts":[` + calling(c.want) + `]}]}`},
				"Rewrite":            {rewritten, rewriteErr, `{"contents":[{"role":"model","parts":[` + calling(c.want) + `]}]}`},
				"Rewrite of a chunk": {answered, answerErr, string(frameOf(t, FramingSSE, geminiChunk(calling(c.want), "")))},
			} {
				if name == "Redact" && c.with == "0" {
					// A replacement of a match is no number, whatever it is.
					continue
				}
				switch {
				case c.want != "":
					if got.err != nil || string(got.out) != got.want {
						t.Errorf("%s = %s, %v, want %s", name, got.out, got.err, got.want)
					}
				case name == "Rewrite of a chunk":
					// What a provider sends twice is for its client to make sense of.
				case !errors.Is(got.err, jsonval.ErrDuplicateName):
					t.Errorf("%s = %s, %v, want %v", name, got.out, got.err, jsonval.ErrDuplicateName)
				}
			}
		})
	}
}

// number returns the position of the number in the texts of c.
func number(tb testing.TB, c *Content) int {
	tb.Helper()
	i := slices.IndexFunc(c.Texts, func(x Text) bool { return x.Form == FormNumber })
	if i < 0 {
		tb.Fatal("there is no number")
	}
	return i
}

// wholeTexts returns the texts of c, those in pieces as one with a bar between two of
// them.
func wholeTexts(c *Content) []string {
	var out []string
	for i := range c.Texts {
		next, first := c.Next(i)
		if !first {
			continue
		}
		text := string(c.TextBytes(nil, c.Texts[i]))
		for ; next >= 0; next, _ = c.Next(next) {
			text += "|" + string(c.TextBytes(nil, c.Texts[next]))
		}
		out = append(out, text)
	}
	return out
}

// TestJoinedPartialArgs: in the history of a conversation, and in an answer that is
// one document, the pieces of a string make one text: those of one call whose paths say
// one place, over parts and messages as long as the call says that it goes on. A piece
// whose path says no place goes on with the string that is open, or with the others
// like it.
func TestJoinedPartialArgs(t *testing.T) {
	const turn = `]},{"role":"model","parts":[`
	for _, c := range []struct {
		name  string
		parts string
		want  []string
	}{
		{"one piece", calling(entry("$.a", "x", false)), []string{"$.a", "x"}},
		{"in a part", calling(entry("$.a", "x", true), entry("$.a", "y", false)), []string{"$.a", "x|y", "$.a"}},
		{"with others between", calling(entry("$.a", "x", true), entry("$.b", "y", true), entry("$.a", "z", true), entry("$.b", "", false)), []string{"$.a", "x|z", "$.b", "y|", "$.a", "$.b"}},
		{"over parts", named + "," + calling(entry("$.a", "x", true)) + "," + calling(entry("$.a", "y", true)) + "," + calling(entry("$.a", "", false)) + "," + called, []string{"f", "$.a", "x|y|", "$.a", "$.a"}},
		{"that promise no other", calling(entry("$.a", "x", false)) + "," + calling(entry("$.a", "y", false)), []string{"$.a", "x|y", "$.a"}},
		{"over messages", calling(entry("$.a", "x", true)) + turn + calling(entry("$.a", "y", true)), []string{"$.a", "x|y", "$.a"}},
		{"with a signature between", calling(entry("$.a", "x", true)) + `,{"thoughtSignature":"QQ=="},` + calling(entry("$.a", "y", true)), []string{"$.a", "x|y", "$.a"}},
		{"of two calls", calling(entry("$.a", "x", true)) + "," + called + "," + calling(entry("$.a", "y", true)), []string{"$.a", "x", "$.a", "y"}},
		{"of a call that ends", `{"functionCall":{"partialArgs":[` + entry("$.a", "x", true) + `]}},` + calling(entry("$.a", "y", true)), []string{"$.a", "x", "$.a", "y"}},
		{"with a text between", calling(entry("$.a", "x", true)) + `,{"text":"t"},` + calling(entry("$.a", "y", true)), []string{"$.a", "x", "t", "$.a", "y"}},
		{"without a path", calling(`{"stringValue":"x"}`, `{"stringValue":"y"}`), []string{"x|y"}},
		{"with a path that says no place between", calling(entry("$.a", "x", true), entry("$.a[*]", "y", false), entry("$.a", "z", false)), []string{"$.a", "x|y|z", "$.a[*]", "$.a"}},
		{"without a path between", calling(entry("$.a", "x", true)) + "," + calling(`{"stringValue":"y"}`) + "," + calling(entry("$.a", "z", false)), []string{"$.a", "x|y|z", "$.a"}},
		{"with a path that is no string between", calling(entry("$.a", "x", true), `{"jsonPath":["n"],"stringValue":"y"}`, entry("$.a", "z", false)), []string{"$.a", "x|y|z", "n", "$.a"}},
		{"with a path that says no place at the end", calling(entry("$.a", "x", true)) + "," + calling(entry("$..a", "y", false)), []string{"$.a", "x|y", "$..a"}},
		{"with a path that says no place behind two strings", calling(entry("$.a", "x", true), entry("$.b", "y", true), entry("$..c", "z", false), entry("$.b", "u", false), entry("$..c", "v", false)), []string{"$.a", "x|v", "$.b", "y|z|u", "$..c", "$.b", "$..c"}},
		{"with a path that says no place behind a string that has ended", calling(entry("$.a", "x", true), entry("$.b", "y", true), entry("$.b", "", false), entry("$..c", "z", false)), []string{"$.a", "x|z", "$.b", "y|", "$.b", "$..c"}},
		{"with paths that say no place alone", calling(entry("$[-1]", "x", false), entry("$.a", "y", false), entry("$.*", "z", false)) + "," + calling(`{"stringValue":"u"}`), []string{"$[-1]", "x|z|u", "$.a", "y", "$.*"}},
		{"with paths that say no place in two calls", calling(entry("$[-1]", "x", false)) + "," + called + "," + calling(entry("$[-1]", "y", false)), []string{"$[-1]", "x", "$[-1]", "y"}},
		{"with a path that says no place in another call", calling(entry("$.a", "x", true)) + "," + called + "," + calling(entry("$[-1]", "y", false)), []string{"$.a", "x", "$[-1]", "y"}},
		{"with two values", calling(`{"jsonPath":"$.a","stringValue":"x","numberValue":1}`, entry("$.a", "y", false)), []string{"$.a", "x|y", "1", "$.a"}},
		{"with escapes", calling(`{"jsonPath":"$.\u0061","stringValue":"\u0078"}`, entry("$.a", "\n", false)), []string{"$.a", "x|\n", "$.a"}},
	} {
		t.Run(c.name, func(t *testing.T) {
			body := `{"contents":[{"role":"model","parts":[` + c.parts + `]}]}`
			r, err := Decode(v1alpha1.AIDialectGemini, Input{Method: "POST", Path: geminiPath, Body: []byte(body)}, Options{})
			if err != nil {
				t.Fatal(err)
			}
			if got := wholeTexts(&r.Content); !slices.Equal(got, c.want) {
				t.Errorf("the texts of the request are %q, want %q", got, c.want)
			}
			if strings.Contains(c.parts, turn) {
				return
			}
			whole := Format{Dialect: v1alpha1.AIDialectGemini, API: APIGemini, Operation: OpGenerate}
			e, err := NewReader(whole, FramingNone, AnswerOptions{Runs: true}).Read([]byte(geminiChunk(c.parts, "STOP")))
			if err != nil {
				t.Fatal(err)
			}
			if got := wholeTexts(&e.Content); !slices.Equal(got, c.want) {
				t.Errorf("the texts of the answer are %q, want %q", got, c.want)
			}
			if got := runsOf(e); got != "|" {
				t.Errorf("an answer that is one document has the runs %q", got)
			}
		})
	}
}

// spellings are JSONPaths that say one place.
func spellings() []string {
	return []string{"$.a.b", "$['a']['b']", `$["a"].b`, "$ .a\t[ 'b' ]", `$['\u0061'].b`, `$.a["\u0062"]`}
}

// strewn returns calls whose arguments come in pieces, each as its parts: a string whose
// paths are written in every way, paths that say no place within a string and beside
// others like them, and places that look alike.
func strewn() [][]string {
	spelled := []string{named}
	for _, path := range spellings() {
		spelled = append(spelled, calling(entry(path, "a b", true)))
	}
	return [][]string{
		append(spelled, called),
		{calling(entry("$.a", "a b", true)), calling(entry("$.a[*]", "c d", false)), calling(`{"stringValue":"e f"}`), calling(entry("$.a", "", false)), called},
		{calling(entry("$[-1]", "a b", false)), calling(entry("$..a", "c d", true)), called, calling(entry("$[-1]", "e f", false))},
		{calling(entry("$.a[0]", "a b", true), entry("$.a['0']", "c d", true)), calling(entry("$.a.b", "e f", true), entry("$['a.b']", "g h", true))},
	}
}

// TestSpellingsOfOnePlace: two pieces of one string are one text however each of them
// writes the path to it, and two strings are two however alike their paths look: in a
// request, in an answer that is one document, and in a stream.
func TestSpellingsOfOnePlace(t *testing.T) {
	type pair struct {
		one, other string
		same       bool
	}
	var pairs []pair
	for _, one := range spellings() {
		for _, other := range spellings() {
			pairs = append(pairs, pair{one, other, true})
		}
	}
	for _, p := range [][2]string{
		{"$.a[0]", "$.a['0']"},
		{"$.a.b", "$['a.b']"},
		{"$.a", "$.A"},
		{"$.a", "$"},
		{"$.a", "$.a.a"},
		{"$.a[1]", "$.a[10]"},
		{"$['a']", "$['a ']"},
		{"$['']", "$"},
		{"$.é", "$.e\u0301"},
		{`$['\\u0061']`, `$['\u0061']`},
		{`$["\""]`, `$["'"]`},
	} {
		pairs = append(pairs, pair{p[0], p[1], false}, pair{p[1], p[0], false})
	}
	for _, p := range pairs {
		want := []string{p.one, "blue ni", p.other, "ghtjar"}
		if p.same {
			want = []string{p.one, "blue ni|ghtjar", p.other}
		}
		parts := calling(entry(p.one, "blue ni", true)) + "," + calling(entry(p.other, "ghtjar", true))
		r, err := Decode(v1alpha1.AIDialectGemini, Input{
			Method: "POST", Path: geminiPath, Body: []byte(`{"contents":[{"role":"model","parts":[` + parts + `]}]}`),
		}, Options{})
		if err != nil {
			t.Fatal(err)
		}
		if got := wholeTexts(&r.Content); !slices.Equal(got, want) {
			t.Errorf("the texts of a request are %q, want %q", got, want)
		}
		whole := Format{Dialect: v1alpha1.AIDialectGemini, API: APIGemini, Operation: OpGenerate}
		e, err := NewReader(whole, FramingNone, AnswerOptions{}).Read([]byte(geminiChunk(parts, "STOP")))
		if err != nil {
			t.Fatal(err)
		}
		if got := wholeTexts(&e.Content); !slices.Equal(got, want) {
			t.Errorf("the texts of an answer are %q, want %q", got, want)
		}
		stream, texts := NewReader(streamOf(v1alpha1.AIDialectGemini, APIGemini), FramingSSE, AnswerOptions{Runs: true}), map[Run]string{}
		for _, payload := range []string{geminiChunk(calling(entry(p.one, "blue ni", true)), ""), geminiChunk(calling(entry(p.other, "ghtjar", true)), "")} {
			e, err := stream.Read(frameOf(t, FramingSSE, payload))
			if err != nil {
				t.Fatal(err)
			}
			for i, x := range e.Texts {
				if run, ok := e.Run(i); ok {
					texts[run] += string(e.TextBytes(nil, x))
				}
			}
		}
		if _, ok := texts[Run{Kind: KindToolCall, Type: "functionCall", Place: placeOf(t, p.one)}]; !ok || (len(texts) == 1) != p.same {
			t.Errorf("a stream with the paths %q and %q has the texts %v", p.one, p.other, texts)
		}
	}
}

// TestPlacesOfPartialArgs: what says where a string stands is a text of its own, at the
// place that it has in the entry, on either side of the string. A reader can tell which
// string it is about, and whether the piece in front of it has the same one.
func TestPlacesOfPartialArgs(t *testing.T) {
	const behind = `{"stringValue":"y","jsonPath":"$.a"}`
	for _, c := range []struct {
		name  string
		parts string
		want  []string
	}{
		{"in front", calling(entry("$.a", "x", true), entry("$.a", "y", false)), []string{"$.a of 0$['a']", "x", "$.a of 0$['a'] again", "y"}},
		{"behind", calling(`{"stringValue":"x","willContinue":true,"jsonPath":"$.a"}`, behind), []string{"x", "$.a of 0$['a']", "y", "$.a of 0$['a'] again"}},
		{"behind and in front", calling(behind, entry("$.b", "z", false)), []string{"y", "$.a of 0$['a']", "$.b of 0$['b']", "z"}},
		{"in front and behind", calling(entry("$.b", "z", false), behind), []string{"$.b of 0$['b']", "z", "y", "$.a of 0$['a']"}},
		{"with a field that is new between", calling(`{"jsonPath":"$.a","note":"n","stringValue":"x"}`), []string{"$.a of 0$['a']", "note", "n", "x"}},
		{"of a number", calling(`{"numberValue":1,"jsonPath":"$.a"}`), []string{"1", "$.a"}},
		{"of nothing", calling(`{"stringValue":"x","willContinue":true}`, `{"jsonPath":"","stringValue":"y"}`), []string{"x", "", "y"}},
		{"that is no string", calling(`{"jsonPath":{"b":["c",1]},"stringValue":"x"}`), []string{"b", "c", "1", "x"}},
		{"in two calls", calling(entry("$.a", "x", true)) + "," + called + "," + calling(entry("$.a", "y", false)), []string{"$.a of 0$['a']", "x", "$.a of 1$['a']", "y"}},
		{"in two ways", calling(entry("$.a", "x", true), entry("$['a']", "y", true), entry("$['a']", "z", true), entry("$.a", "u", false)), []string{"$.a of 0$['a']", "x", "$['a'] of 0$['a']", "y", "$['a'] of 0$['a'] again", "z", "$.a of 0$['a']", "u"}},
		{"in escapes", calling(entry("$.a", "x", true), `{"jsonPath":"$.\u0061","stringValue":"y"}`), []string{"$.a of 0$['a']", "x", "$.a of 0$['a']", "y"}},
		{"that say no place", calling(entry("$.*", "x", false), entry("$.a", "y", true), entry("$.*", "z", false), entry("$.*", "u", false)), []string{"$.* of 0", "x", "$.a of 0$['a']", "y", "$.* of 0$['a']", "z", "$.* of 0$['a'] again", "u"}},
	} {
		t.Run(c.name, func(t *testing.T) {
			body := `{"contents":[{"role":"model","parts":[` + c.parts + `]}]}`
			r, err := Decode(v1alpha1.AIDialectGemini, Input{Method: "POST", Path: geminiPath, Body: []byte(body)}, Options{})
			if err != nil {
				t.Fatal(err)
			}
			whole := Format{Dialect: v1alpha1.AIDialectGemini, API: APIGemini, Operation: OpGenerate}
			e, err := NewReader(whole, FramingNone, AnswerOptions{}).Read([]byte(geminiChunk(c.parts, "STOP")))
			if err != nil {
				t.Fatal(err)
			}
			for in, content := range map[string]*Content{"a request": &r.Content, "an answer": &e.Content} {
				var got []string
				for i, x := range content.Texts {
					text := string(content.TextBytes(nil, x))
					of, again, ok := content.Place(i)
					if ok {
						// The calls of a request have the numbers of their first parts.
						text += fmt.Sprintf(" of %d%s", min(of.Block, 1), of.Place)
					}
					if again {
						text += " again"
					}
					got = append(got, text)
					if i > 0 && x.Start < content.Texts[i-1].End {
						t.Errorf("text %d of %s starts in front of the end of the one before it", i, in)
					}
				}
				if !slices.Equal(got, c.want) {
					t.Errorf("the texts of %s are %q, want %q", in, got, c.want)
				}
			}
		})
	}
}

// TestPartialArgsUnderOtherNames: protobuf takes the fields of a request under two
// names each, and what has a wrong kind is refused, since nobody knows what a
// provider makes of it.
func TestPartialArgsUnderOtherNames(t *testing.T) {
	decode := func(call string) (*Request, error) {
		return Decode(v1alpha1.AIDialectGemini, Input{
			Method: "POST", Path: geminiPath, Body: []byte(`{"contents":[{"role":"model","parts":[` + call + `]}]}`),
		}, Options{})
	}
	r, err := decode(`{"function_call":{"partial_args":[{"json_path":"$.a","string_value":"x","will_continue":true}],"will_continue":true}},{"functionCall":{"partialArgs":[{"jsonPath":"$.a","stringValue":"y"}]}}`)
	if err != nil {
		t.Fatal(err)
	}
	if got, want := wholeTexts(&r.Content), []string{"$.a", "x|y", "$.a"}; !slices.Equal(got, want) {
		t.Errorf("the texts are %q, want %q", got, want)
	}
	for call, field := range map[string]string{
		`{"functionCall":{"partialArgs":7}}`:                                "contents[0].parts[0].functionCall.partialArgs",
		`{"functionCall":{"partialArgs":[7]}}`:                              "contents[0].parts[0].functionCall.partialArgs[0]",
		`{"functionCall":{"partialArgs":[{"willContinue":"no"}]}}`:          "contents[0].parts[0].functionCall.partialArgs[0].willContinue",
		`{"functionCall":{"willContinue":1}}`:                               "contents[0].parts[0].functionCall.willContinue",
		`{"functionCall":{"willContinue":true,"will_continue":false}}`:      "contents[0].parts[0].functionCall.will_continue",
		`{"functionCall":{"partialArgs":[{"jsonPath":"","json_path":""}]}}`: "contents[0].parts[0].functionCall.partialArgs[0].json_path",
	} {
		_, err := decode(call)
		var refusal *Refusal
		if !errors.As(err, &refusal) || refusal.Field != field {
			t.Errorf("%s: %v, want a refusal of %s", call, err, field)
		}
	}
}

// TestOutputOfPartialArgs: the streaming guard counts what the model wrote, and no
// path again with every piece.
func TestOutputOfPartialArgs(t *testing.T) {
	frame := frameOf(t, FramingSSE, geminiChunk(`{"functionCall":{"name":"f","partialArgs":[`+strings.Join([]string{
		entry("$.a", "x\ny", true), `{"jsonPath":"$.b","numberValue":4111}`, `{"jsonPath":"$.c","boolValue":true}`, entry("$.d", "z", false),
	}, ",")+`],"willContinue":true}}`, ""))
	e, err := NewReader(streamOf(v1alpha1.AIDialectGemini, APIGemini), FramingSSE, AnswerOptions{}).Read(frame)
	if err != nil {
		t.Fatal(err)
	}
	var got bytes.Buffer
	for piece, end := range e.Output() {
		if got.Write(piece); end {
			got.WriteByte('|')
		}
	}
	if want := "f|x\ny4111|z|"; got.String() != want {
		t.Errorf("the output is %q, want %q", got.String(), want)
	}
}
