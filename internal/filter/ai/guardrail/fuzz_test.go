// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package guardrail

import (
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"testing"
	"unicode/utf16"
	"unicode/utf8"

	"github.com/ravindu-rev/ruralz/internal/ai/dialect"
	"github.com/ravindu-rev/ruralz/internal/ai/modelcall/modelcalltest"
	"github.com/ravindu-rev/ruralz/internal/filter/ai/guardrail/detect"
	"github.com/ravindu-rev/ruralz/internal/telemetry/catalog"
	"github.com/ravindu-rev/ruralz/pkg/config/v1alpha1"
)

// fragments are what the fuzz target builds its texts of, so that these have matches,
// parts of matches, escape sequences and the syntax of JSON, one beside the other.
func fragments() []string {
	return []string{
		"night", "jar", "Nightjar", "the ", " sings", "n", "ight", "4111", " 1111", "-", "<", ">", "secret ", "a", "é", "😀", mark, " ", ".", "\n",
		`"`, `\`, "{", "}", "[", "]", ":", ",", "1", "true", "null", `\u006e`, `\u00`, `6eight`, `\ud83d`, `\ude00`, `\n`, `\"`, `"q":"`, `"}`,
	}
}

// built returns the text that the bytes stand for.
func built(data []byte) string {
	of := fragments()
	var b strings.Builder
	for _, c := range data {
		b.WriteString(of[int(c)%len(of)])
	}
	return b.String()
}

// sliced returns text in pieces of as many characters as the bytes say, up to 7, and
// the rest in one.
func sliced(text string, at []byte) []string {
	var out []string
	for _, n := range at {
		end := 0
		for range n % 8 {
			_, width := utf8.DecodeRuneInString(text[end:])
			end += width
		}
		if end >= len(text) {
			break
		}
		out, text = append(out, text[:end]), text[end:]
	}
	return append(out, text)
}

// sequenced returns text as a JSON string in which the characters that the bytes say are
// written as escape sequences.
func sequenced(text string, at []byte) string {
	var b strings.Builder
	b.WriteByte('"')
	i := 0
	for _, r := range text {
		if len(at) > 0 && at[i%len(at)]&1 == 1 {
			for _, unit := range utf16.Encode([]rune{r}) {
				fmt.Fprintf(&b, `\u%04x`, unit)
			}
		} else {
			q := quote(string(r))
			b.WriteString(q[1 : len(q)-1])
		}
		i++
	}
	b.WriteByte('"')
	return b.String()
}

// spelled are paths for the pieces of strings, with the number of the string that each
// says: 0 and 1 for two places in more ways than one, and -1 for none.
func spelled() []strewnPiece {
	return []strewnPiece{
		{path: "$.q", of: 0},
		{path: "$['q']", of: 0},
		{path: `$["q"]`, of: 0},
		{path: `$['\u0071']`, of: 0},
		{path: "$ [ 'q' ]", of: 0},
		{path: "", of: -1},
		{path: "q", of: -1},
		{path: "$.*", of: -1},
		{path: "$.Q", of: 1},
		{path: `$["\u0051"]`, of: 1},
	}
}

// spread returns the pieces as those of strings at the paths that the bytes say, one
// after the other. One without a place goes on with the string of the last that has one,
// and those in front of every place are a string of their own, with the number 2.
func spread(pieces []string, paths []byte) strewn {
	of, last := spelled(), 2
	out := strewn{want: make([]string, 3)}
	for i, text := range pieces {
		p := of[0]
		if len(paths) > 0 {
			p = of[int(paths[i%len(paths)])%len(of)]
		}
		if p.of >= 0 {
			last = p.of
		}
		out.pieces = append(out.pieces, strewnPiece{path: p.path, text: text, of: last})
	}
	return out
}

// mixed reports whether s has pieces that are a string without a place beside others
// with one. What waits of that string comes behind the others, where a reader that puts
// a piece without a place to the last string takes it for more of that.
func (s *strewn) mixed() bool {
	first := func(p strewnPiece) bool { return p.of == 2 }
	return slices.ContainsFunc(s.pieces, first) && slices.ContainsFunc(s.pieces, func(p strewnPiece) bool { return !first(p) })
}

// joined returns the strings that the bodies give with the pieces of s, changed or not,
// and behind them with those that hold what has waited.
func (s *strewn) joined(t *testing.T, bodies []string) []string {
	t.Helper()
	out := make([]string, len(s.want))
	for i, e := range entriesOf(t, bodies) {
		n := 2
		if i < len(s.pieces) {
			n = s.pieces[i].of
		} else if at := slices.IndexFunc(spelled(), func(p strewnPiece) bool { return p.path == e.path }); at >= 0 && spelled()[at].of >= 0 {
			n = spelled()[at].of
		}
		out[n] += e.text
	}
	return out
}

// fuzzed returns the config of the fuzz target: phrases that begin and end in one
// another, a pattern with a limit and one without, and one that goes over the syntax of
// JSON.
func fuzzed(action v1alpha1.GuardrailAction) *v1alpha1.AIGuardrailConfig {
	return &v1alpha1.AIGuardrailConfig{Action: &action, Detectors: []v1alpha1.GuardrailDetector{
		{Name: "words", DenyList: []string{secret, "the nightjar sings", "jar secret", "sings the"}},
		{Name: "card", Pattern: `\b(?:[0-9][ -]?){13,16}\b`},
		{Name: "tag", Pattern: `<[^>]*>`},
		{Name: "said", Pattern: `(?i)secret\s+\w+`},
		{Name: "member", Pattern: `"q":"n[a-z]*`},
	}}
}

// FuzzStream: however the provider cuts its text and the arguments of its tool calls,
// the client reads the same of a stream that passes the Policy event by event as of one
// that the Node holds and the Policy reads whole, and the same detectors find
// something. Under block no text of a match has gone on, and nothing of a match in the
// arguments does under redact, as whoever parses or repairs them reads it, or puts the
// pieces of their strings together by the places that the paths say.
func FuzzStream(f *testing.F) {
	apis := append(surfaces(), thinkingSurface("Messages"), thinkingSurface("InvokeModel"))
	for i, seed := range []struct{ text, args, at string }{
		{"\x00\x01", "\x00\x01", "\x01\x02\x03"},
		{"\x03\x02\x04\x0d\x07\x08\x08\x08", "\x02\x1f\x06\x01", "\x04\x04\x04\x04\x04\x04\x04\x04\x04\x04"},
		{"\x0a\x0d\x0e\x0f\x10\x0b\x0c\x02", "\x1c\x07\x07\x07\x07\x1b\x02", "\x01\x01\x01\x01\x01\x01\x01\x01\x01"},
		{"\x07\x08\x08\x08\x09\x02", "\x26\x05\x06\x01\x27\x1b\x26\x07", "\x03\x00\x05\x02\x01\x07"},
		{"\x03\x00\x01\x04\x03\x00\x01\x04", "\x1f\x21\x01\x20\x22\x23\x15", "\x07\x01\x06\x02\x05"},
		{"\x0c\x02\x11\x13\x0c\x13\x0d", "\x1d\x1e\x02\x1d\x01\x00\x14\x01", "\x02\x02\x02\x02\x02\x02\x02"},
		{"\x10\x00\x10\x01\x0a\x0b", "\x16\x26\x02\x27", ""},
	} {
		for api := range apis {
			f.Add([]byte(seed.text), []byte(seed.args), []byte(seed.at), []byte(nil), uint8(api), i%2 == 0)
		}
	}
	pieced := slices.IndexFunc(apis, func(s surface) bool { return s.pieced })
	for _, paths := range []string{
		"\x00\x01", "\x01\x02", "\x00\x01\x02", "\x00\x03", "\x03", "\x00\x04", // Two spellings of one place, or three.
		"\x00\x05\x00", "\x00\x06\x01", "\x00\x07\x00", "\x05\x06\x07", "\x06\x00\x06", // A path that says no place.
		"\x00\x08", "\x08\x09\x05\x00", // Two places.
	} {
		for _, at := range []string{"\x05", "\x02\x03", "\x03\x03\x03\x03", "\x01\x01\x01\x01\x01\x01\x01\x01"} {
			f.Add([]byte("\x03"), []byte("\x00\x01\x04\x07\x08\x08\x08"), []byte(at), []byte(paths), uint8(pieced), true) //nolint:gosec // G115: a few APIs.
		}
	}
	policies := map[v1alpha1.GuardrailAction]*Filter{}
	for _, action := range []v1alpha1.GuardrailAction{block, redact, flag} {
		policies[action] = newPolicy(f, "guard", closed, fuzzed(action)).Filter
	}
	words := fuzzed(redact)
	words.Detectors = words.Detectors[:1]
	letters, err := detect.Compile(words)
	if err != nil {
		f.Fatal(err)
	}
	f.Fuzz(func(t *testing.T, text, args, at, paths []byte, api uint8, strict bool) {
		if len(text) > 300 || len(args) > 300 || len(at) > 300 || len(paths) > 300 {
			t.Skip("a match has to fit the window")
		}
		s, said, given := apis[int(api)%len(apis)], built(text), built(args)
		if !s.pieced && (!s.calls || strict) {
			strict = true
			given = `{"q":` + sequenced(given, at) + `}`
		}
		pieces, given2 := sliced(said, at), sliced(given, at)
		if said == "" {
			pieces = nil
		}
		if given == "" {
			given2 = nil
		}
		frames := s.stream(pieces, given2)
		var places strewn
		if s.pieced && given != "" {
			places = spread(given2, paths)
			frames = s.stream(pieces, nil)
			frames = frames[:len(frames)-1]
			for _, p := range places.parts() {
				frames = append(frames, generated(p))
			}
			frames = append(frames, stopped)
		}
		body := s.frame(t, frames)

		for action, flt := range policies {
			p := &policy{Filter: flt}
			x := modelcalltest.New(t, s.streaming())
			before := x.Budget.Reserved
			got := flow(t.Context(), t, x, s, frames, p)
			if p.finish(t.Context(), x); x.Budget.Reserved != before {
				t.Fatalf("%s: %d bytes stay reserved", action, x.Budget.Reserved-before)
			}
			held := modelcalltest.New(t, s.streaming())
			held.Answer(s.media, body)
			resp := respond(t.Context(), held, &policy{Filter: flt})

			names := func(x *modelcalltest.Exchange) string {
				return fmt.Sprint(x.Annotations[catalog.AttrGuardrailDetectors])
			}
			if (got.code == CodeBlocked) != (resp != nil) || got.code != "" && got.code != CodeBlocked {
				t.Fatalf("%s: %q and %q in %s: the stream ends with %q, and held whole with %+v", action, pieces, given2, s.name, got.code, resp)
			}
			if action != block && names(x) != names(held) {
				t.Fatalf("%s: %q and %q in %s: %s find something in the stream, and %s in the whole", action, pieces, given2, s.name, names(x), names(held))
			}
			switch action {
			case flag:
				if strings.Join(got.sent, "") != body {
					t.Fatalf("flag: %q and %q in %s: the client gets %q", pieces, given2, s.name, got.sent)
				}
			case block:
				if resp != nil {
					blocked(t, flt.set, said, got)
				}
			default:
				whole := s.read(t, held.Format(), held.Body(t), true)
				if !places.mixed() {
					same(t, letters, s.calls, said, strict, got, whole)
				}
				if s.pieced && given != "" {
					apart(t, letters, places.joined(t, payloads(got.sent...)), places.joined(t, payloads(held.Body(t))))
				}
			}
		}
	})
}

// apart fails where the strings of arguments, put together from their pieces, are others
// in the stream than in the whole one, or have a phrase in them.
func apart(t *testing.T, letters *detect.Set, got, held []string) {
	t.Helper()
	if !slices.Equal(got, held) {
		t.Fatalf("redact: the client puts the strings %q together, and held whole %q", got, held)
	}
	for _, text := range got {
		scan := letters.Scan()
		if err := scan.Text(t.Context(), []byte(text)); err != nil {
			t.Fatal(err)
		}
		if scan.Found() > 0 {
			t.Fatalf("redact: the client puts the string %q together, which has a phrase in it", text)
		}
	}
}

// blocked fails where the client has read something of the first match of the text said
// in a stream that a match has ended.
func blocked(t *testing.T, set *detect.Set, said string, got flowed) {
	t.Helper()
	if len(got.runs) == 0 || said == "" {
		return
	}
	first := len(said)
	scan := set.Scan()
	if err := scan.Text(t.Context(), []byte(said)); err != nil {
		t.Fatal(err)
	}
	for _, f := range scan.Findings() {
		first = min(first, f.Start)
	}
	if !strings.HasPrefix(said, got.runs[0]) || len(got.runs[0]) > first {
		t.Fatalf("block: the client reads %q of %q, whose first match is at %d", got.runs[0], said, first)
	}
}

// same fails where the client reads something else of the stream than of the whole one,
// or a phrase in arguments. calls says that these come as a JSON text, and strict that
// the model has written one. Otherwise they come whole, or have a text for each string.
func same(t *testing.T, letters *detect.Set, calls bool, said string, strict bool, got flowed, whole client) {
	t.Helper()
	runs, held := got.runs, whole.runs
	if len(runs) != len(held) || len(got.whole) != len(whole.whole) {
		t.Fatalf("redact: the client reads %q and %q, and held whole %q and %q", runs, got.whole, held, whole.whole)
	}
	reads := ""
	if said != "" {
		if reads = runs[0]; reads != held[0] {
			t.Fatalf("redact: the client reads %q of %q, and held whole %q", reads, said, held[0])
		}
		runs, held = runs[1:], held[1:]
	}
	for i, text := range slices.Concat(runs, got.whole) {
		if text == reads {
			// The stream gives the text again.
			continue
		}
		var args dialect.Arguments
		for as := dialect.AsWritten; as <= dialect.AsRepaired && (calls || as == dialect.AsWritten); as++ {
			scan := letters.Scan()
			written := []byte(text)
			if calls {
				written, _, _ = args.Read(nil, written, as, true)
			}
			if err := scan.Text(t.Context(), written); err != nil {
				t.Fatal(err)
			}
			if scan.Found() > 0 {
				t.Fatalf("redact: the client reads %q, which has a phrase in it", text)
			}
		}
		switch {
		case i >= len(runs), calls && !strict:
			continue
		case !calls:
			if text != held[i] {
				t.Fatalf("redact: the client reads the string %q of the arguments, and held whole %q", text, held[i])
			}
			continue
		}
		var a, b struct{ Q string }
		if err := json.Unmarshal([]byte(text), &a); err != nil {
			t.Fatalf("redact: the client reads the arguments %q: %v", text, err)
		}
		if err := json.Unmarshal([]byte(held[i]), &b); err != nil || a != b {
			t.Fatalf("redact: the client reads the arguments %q, and held whole %q, %v", text, held[i], err)
		}
	}
}
