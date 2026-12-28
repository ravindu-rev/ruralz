// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package guardrail

import (
	"encoding/json"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"testing"

	"github.com/ravindu-rev/ruralz/internal/ai/dialect"
	"github.com/ravindu-rev/ruralz/internal/ai/modelcall/modelcalltest"
	"github.com/ravindu-rev/ruralz/internal/ai/usage"
	"github.com/ravindu-rev/ruralz/internal/filter"
	"github.com/ravindu-rev/ruralz/internal/phase"
	"github.com/ravindu-rev/ruralz/pkg/config/v1alpha1"
)

// vertex is the surface of Vertex AI, which gives the strings of arguments in pieces.
func vertex() surface { return named("generateContent, in pieces") }

// history returns a request with the parts in one message of the model each.
func history(parts ...string) string {
	return `{"contents":[{"role":"model","parts":[` + strings.Join(parts, `]},{"role":"model","parts":[`) + `]}]}`
}

// stringsOf returns the texts of a request of generateContent as a model reads them:
// the pieces of a string as one.
func stringsOf(t *testing.T, body string) []string {
	t.Helper()
	r, err := dialect.Decode(v1alpha1.AIDialectGemini, dialect.Input{
		Method: http.MethodPost, Path: "/v1beta/models/m:generateContent", Body: []byte(body),
	}, dialect.Options{})
	if err != nil {
		t.Fatalf("read %s: %v", body, err)
	}
	var out []string
	for i := range r.Texts {
		if _, first := r.Next(i); !first {
			continue
		}
		text := ""
		for at := i; at >= 0; at, _ = r.Next(at) {
			text += string(r.TextBytes(nil, r.Texts[at]))
		}
		out = append(out, text)
	}
	return out
}

// TestPiecesEnd: what waits of a string that arrives in pieces goes on in front of what
// ends the string, whatever that is: its last piece, the end of its call or of the
// answer, or the next part. The client then has the string, and the marker in it.
func TestPiecesEnd(t *testing.T) {
	texts := []struct{ first, second, want string }{
		{"a night", "jar", "a " + mark},
		{"a night", "ingale", "a nightingale"},
		{"a night", "", "a night"},
		// Another digit may follow, so the match is certain with the end alone.
		{"a 4111 1111", " 1111 1111", "a " + mark},
		{"a 4111 1111", " 1111", "a 4111 1111 1111"},
	}
	s := vertex()
	for _, c := range []struct {
		name string
		// next is the chunk that has the second piece, and behind what follows it.
		next   func(text string) string
		behind []string
	}{
		{"with its last piece", func(text string) string { return called(piece("$.q", text, false)) }, []string{over}},
		{"with an empty piece", func(text string) string { return called(piece("$.q", text, true)) }, []string{called(piece("$.q", "", false)), over}},
		{"with its call", func(text string) string { return called(piece("$.q", text, true)) }, []string{over}},
		{"with the last part of its call", func(text string) string { return called(piece("$.q", text, true)) }, []string{`{"functionCall":{"partialArgs":[{"jsonPath":"$.n","boolValue":true}]}}`}},
		{"in the last part of its call", func(text string) string { return `{"functionCall":{"partialArgs":[` + piece("$.q", text, true) + `]}}` }, nil},
		{"with a text", func(text string) string { return called(piece("$.q", text, true)) }, []string{`{"text":"."}`}},
		{"with the answer", func(text string) string { return called(piece("$.q", text, true)) }, nil},
		{"with another call", func(text string) string { return called(piece("$.q", text, true)) }, []string{over + "," + begun, called(piece("$.q", "jar", false)), over}},
	} {
		for _, text := range texts {
			var events []string
			for _, parts := range append([]string{begun, called(piece("$.q", text.first, true)), c.next(text.second)}, c.behind...) {
				events = append(events, generated(parts))
			}
			events = append(events, stopped)
			found := strings.Contains(text.want, mark)
			for _, action := range []v1alpha1.GuardrailAction{block, redact, flag} {
				t.Run(c.name+"/"+text.want+"/"+string(action), func(t *testing.T) {
					x := modelcalltest.New(t, s.streaming())
					f := flow(t.Context(), t, x, s, events, newPolicy(t, "guard", closed, detectors(action)))
					switch {
					case action == flag:
						if f.code != "" || strings.Join(f.sent, "") != s.frame(t, events) {
							t.Errorf("the client gets %q with the code %q, want what the provider sent", f.sent, f.code)
						}
					case action == block && found:
						if f.code != CodeBlocked || !slices.Equal(f.runs, []string{"a "}) {
							t.Errorf("the client reads %q and the code %q, want what is in front of the match and %s", f.runs, f.code, CodeBlocked)
						}
					case f.code != "" || len(f.runs) == 0 || f.runs[0] != text.want:
						t.Errorf("the client reads %q and the code %q, want %q", f.runs, f.code, text.want)
					}
					if got := len(x.Call.Guardrails()); got != map[bool]int{true: 1}[found] {
						t.Errorf("there are %d decisions, want one: %v", got, found)
					}
				})
			}
		}
	}
}

// TestPiecesLate: an event of its own for what has waited names the place of the
// string, as the Policy leaves that, and says that the call goes on.
func TestPiecesLate(t *testing.T) {
	s := vertex()
	for _, c := range []struct{ name, path, text, sent, rest string }{
		{"a match", "$.q", "a " + card, "$.q", mark},
		{"no match", "$.q", "a night", "$.q", "night"},
		{"a match in the place", "$['nightjar']", "a night", "$['" + mark + "']", "night"},
		{"one in both", "$.x[0]['the \"nightjar\"']", "a " + card, "$.x[0]['the \"" + mark + "\"']", mark},
	} {
		t.Run(c.name, func(t *testing.T) {
			events := []string{generated(begun), generated(called(piece(c.path, c.text, true))), generated(over), stopped}
			x := modelcalltest.New(t, s.streaming())
			f := flow(t.Context(), t, x, s, events, newPolicy(t, "guard", closed, detectors(redact)))
			late := s.frame(t, []string{`{"candidates":[{"content":{"parts":[` + called(piece(c.sent, c.rest, false)) + `],"role":"model"},"index":0}],"modelVersion":"m"}`})
			if want := late + s.frame(t, []string{generated(over)}); f.code != "" || f.sent[2] != want {
				t.Errorf("the client gets %q and the code %q in the place of the end of the call, want %q", f.sent[2], f.code, want)
			}
			if want := []string{"a " + c.rest}; !slices.Equal(f.runs, want) || !slices.Equal(f.whole, []string{"f", c.sent}) {
				t.Errorf("the client reads %q at %q, want %q", f.runs, f.whole, want)
			}
		})
	}
}

// TestPiecesSideBySide: strings that arrive at the same time are texts of their own,
// and so are those of two calls and the texts of the answer.
func TestPiecesSideBySide(t *testing.T) {
	s := vertex()
	for _, c := range []struct {
		name  string
		parts []string
		want  []string
	}{
		{
			"strings of a call",
			[]string{begun, called(piece("$.a", "a night", true), piece("$.b", "jar night", true)), called(piece("$.b", "jar", false), piece("$.a", "ingale", false)), over},
			[]string{"a nightingale", "jar " + mark},
		},
		{
			"strings that take turns, of which neither ends",
			[]string{begun, called(piece("$.a", "a night", true)), called(piece("$.b", "night", true)), called(piece("$.a", "jar", true)), called(piece("$.b", "s", true)), over},
			[]string{"a " + mark, "nights"},
		},
		{
			"one place in two calls",
			[]string{begun, called(piece("$.a", "a night", true)), over, begun, called(piece("$.a", "jar", true)), over},
			[]string{"a night", "jar"},
		},
		{
			"a string between two texts",
			[]string{`{"text":"a night"}`, begun, called(piece("$.a", "jar night", true)), over, `{"text":"jar"}`},
			[]string{"a night", "jar night", "jar"},
		},
		{
			"a string without a place",
			[]string{begun, called(`{"stringValue":"a night","willContinue":true}`), called(`{"stringValue":"jar"}`), over},
			[]string{"a " + mark},
		},
	} {
		t.Run(c.name, func(t *testing.T) {
			var events []string
			for _, p := range c.parts {
				events = append(events, generated(p))
			}
			p := newPolicy(t, "guard", closed, detectors(redact))
			x := modelcalltest.New(t, s.streaming())
			f := flow(t.Context(), t, x, s, append(events, stopped), p)
			if f.code != "" || !slices.Equal(f.runs, c.want) {
				t.Errorf("the client reads %q and the code %q, want %q", f.runs, f.code, c.want)
			}
			if st := p.state.(*stream); len(st.runs) != 0 {
				t.Errorf("%d texts are open behind the end", len(st.runs))
			}
		})
	}
}

// strewn are strings of one call whose pieces say their places in ways of their own.
type strewn struct {
	name   string
	pieces []strewnPiece
	// want is what a reader has of each string where the match gives way.
	want []string
}

// strewnPiece is a piece of the string with the number of, at a path, or without one
// where that is "".
type strewnPiece struct {
	path, text string
	of         int
}

// parts returns the parts of generateContent that have the pieces, each in one of its
// own.
func (s *strewn) parts() []string {
	out := []string{begun}
	for _, p := range s.pieces {
		entry := piece(p.path, p.text, true)
		if p.path == "" {
			entry = `{"stringValue":` + quote(p.text) + `,"willContinue":true}`
		}
		out = append(out, called(entry))
	}
	return append(out, over)
}

// read returns the strings that the entries with the paths of the pieces add up to in
// the bodies.
func (s *strewn) read(t *testing.T, bodies []string) []string {
	t.Helper()
	out := make([]string, len(s.want))
	for _, e := range entriesOf(t, bodies) {
		n := slices.IndexFunc(s.pieces, func(p strewnPiece) bool { return p.path == e.path })
		if n < 0 {
			t.Fatalf("%q has a string at %q", bodies, e.path)
		}
		out[s.pieces[n].of] += e.text
	}
	return out
}

// entriesOf returns the paths and the strings of partialArgs in the bodies, as
// encoding/json reads them.
func entriesOf(t *testing.T, bodies []string) (out []strewnPiece) {
	t.Helper()
	type message struct {
		Parts []struct {
			FunctionCall struct {
				PartialArgs []struct{ JSONPath, StringValue string }
			}
		}
	}
	for _, body := range bodies {
		var v struct {
			Contents   []message
			Candidates []struct{ Content message }
		}
		if err := json.Unmarshal([]byte(body), &v); err != nil {
			t.Fatalf("read %q: %v", body, err)
		}
		for _, c := range v.Candidates {
			v.Contents = append(v.Contents, c.Content)
		}
		for _, m := range v.Contents {
			for _, p := range m.Parts {
				for _, e := range p.FunctionCall.PartialArgs {
					out = append(out, strewnPiece{path: e.JSONPath, text: e.StringValue})
				}
			}
		}
	}
	return out
}

// payloads returns the data of the events in the frames of a stream.
func payloads(frames ...string) (out []string) {
	for line := range strings.Lines(strings.Join(frames, "")) {
		if data, ok := strings.CutPrefix(line, "data: "); ok {
			out = append(out, data)
		}
	}
	return out
}

// way is one in which the parts of a message go through the Policies of a Route.
type way struct {
	name    string
	phase   phase.Phase
	request modelcalltest.Request
	// run returns the code that the message ends with, and the bodies that go on.
	run func(t *testing.T, x *modelcalltest.Exchange, ps ...*policy) (code string, bodies []string)
}

// ways returns those of the parts: in the history of a request, and as an answer that
// comes whole, event by event, or event by event to a Node that holds it.
func ways(t *testing.T, parts []string) []way {
	t.Helper()
	s := vertex()
	var events []string
	for _, p := range parts {
		events = append(events, generated(p))
	}
	events = append(events, stopped)
	whole := func(t *testing.T, x *modelcalltest.Exchange, resp *filter.Response) (string, []string) {
		t.Helper()
		if resp != nil {
			return resp.Code, nil
		}
		body := x.Body(t)
		if strings.HasPrefix(body, "data: ") {
			return "", payloads(body)
		}
		return "", []string{body}
	}
	answered := func(contentType, body string) func(*testing.T, *modelcalltest.Exchange, ...*policy) (string, []string) {
		return func(t *testing.T, x *modelcalltest.Exchange, ps ...*policy) (string, []string) {
			t.Helper()
			x.Answer(contentType, body)
			return whole(t, x, respond(t.Context(), x, ps...))
		}
	}
	return []way{
		{"request", phase.OnRequestBody, s.request(history(strings.Join(parts, ","))), func(t *testing.T, x *modelcalltest.Exchange, ps ...*policy) (string, []string) {
			t.Helper()
			return whole(t, x, ask(t.Context(), x, ps...))
		}},
		{"answer", phase.OnResponse, s.request(fill(s.ask, "fine")), answered("application/json",
			`{"candidates":[{"content":{"role":"model","parts":[`+strings.Join(parts, ",")+`]},"finishReason":"STOP","index":0}]}`)},
		{"stream", phase.OnChunk, s.streaming(), func(t *testing.T, x *modelcalltest.Exchange, ps ...*policy) (string, []string) {
			t.Helper()
			f := flow(t.Context(), t, x, s, events, ps...)
			return f.code, payloads(f.sent...)
		}},
		{"held stream", phase.OnResponse, s.streaming(), answered(s.media, s.frame(t, events))},
	}
}

// guarding returns a config for the way with the action of the detectors.
func (w *way) guarding(cfg *v1alpha1.AIGuardrailConfig) *v1alpha1.AIGuardrailConfig {
	if w.name == "held stream" {
		return buffered(cfg)
	}
	return cfg
}

// TestPiecesOfOnePlace: pieces belong to one string by the place that their paths say,
// however each is written, and one whose path says no place goes on with the string
// that is open. So no way to write a path takes a match apart, and two places stay two
// texts.
func TestPiecesOfOnePlace(t *testing.T) {
	for _, c := range []strewn{
		{"a dot and single quotes", []strewnPiece{{"$.a.b", "a night", 0}, {"$['a']['b']", "jar b", 0}}, []string{"a " + mark + " b"}},
		{"single and double quotes", []strewnPiece{{"$['a']['b']", "a night", 0}, {`$["a"].b`, "jar b", 0}}, []string{"a " + mark + " b"}},
		{"three ways", []strewnPiece{{"$.a.b", "a ni", 0}, {"$['a']['b']", "ght", 0}, {`$["a"].b`, "jar b", 0}}, []string{"a " + mark + " b"}},
		{"an escape sequence", []strewnPiece{{"$.a", "a night", 0}, {`$['\u0061']`, "jar b", 0}}, []string{"a " + mark + " b"}},
		{"white space", []strewnPiece{{"$.a[0]", "a night", 0}, {"$ [ 'a' ]\t[ 0 ]", "jar b", 0}}, []string{"a " + mark + " b"}},
		{"in the middle a path that is none", []strewnPiece{{"$.a", "a nig", 0}, {"a", "ht", 0}, {"$.a", "jar b", 0}}, []string{"a " + mark + " b"}},
		{"in the middle no path", []strewnPiece{{"$.a", "a nig", 0}, {"", "ht", 0}, {"$['a']", "jar b", 0}}, []string{"a " + mark + " b"}},
		{"in the middle a path of many places", []strewnPiece{{"$.a", "a nig", 0}, {"$.*", "ht", 0}, {"$.a", "jar b", 0}}, []string{"a " + mark + " b"}},
		{"paths that are none", []strewnPiece{{"a", "a night", 0}, {"$..b", "jar b", 0}}, []string{"a " + mark + " b"}},
		{"behind the other of two strings", []strewnPiece{{"$.a", "a night", 0}, {"$.b", "a night", 1}, {"?", "jar b", 1}}, []string{"a night", "a " + mark + " b"}},
		{"a member of a member and one with a dot", []strewnPiece{{"$.a.b", "a night", 0}, {"$['a.b']", "jar b", 1}}, []string{"a night", "jar b"}},
		{"an element and a member", []strewnPiece{{"$.a[0]", "a night", 0}, {"$.a['0']", "jar b", 1}}, []string{"a night", "jar b"}},
		{"two sizes of a letter", []strewnPiece{{"$.a", "a night", 0}, {"$.A", "jar b", 1}}, []string{"a night", "jar b"}},
	} {
		all := make([]string, len(c.want))
		for _, p := range c.pieces {
			all[p.of] += p.text
		}
		found := !slices.Equal(all, c.want)
		for _, w := range ways(t, c.parts()) {
			for _, action := range []v1alpha1.GuardrailAction{block, redact, flag} {
				t.Run(c.name+"/"+w.name+"/"+string(action), func(t *testing.T) {
					x := modelcalltest.New(t, w.request)
					code, bodies := w.run(t, x, newPolicy(t, "guard", closed, w.guarding(detectors(action))))
					got := c.read(t, bodies)
					switch {
					case action == block && found:
						if code != CodeBlocked {
							t.Errorf("the message ends with %q, want %s", code, CodeBlocked)
						}
						for i, want := range c.want {
							if before, _, _ := strings.Cut(want, mark); !strings.HasPrefix(before, got[i]) {
								t.Errorf("the reader has %q, want at most %q", got[i], before)
							}
						}
					case action == redact:
						if code != "" || !slices.Equal(got, c.want) {
							t.Errorf("the reader has %q and the code %q, want %q", got, code, c.want)
						}
					default:
						if code != "" || !slices.Equal(got, all) {
							t.Errorf("the reader has %q and the code %q, want %q", got, code, all)
						}
					}
					var want []usage.Guardrail
					if found {
						want = decided(w.phase, action)
					}
					if got := x.Call.Guardrails(); !slices.Equal(got, want) {
						t.Errorf("the decisions are %v, want %v", got, want)
					}
				})
			}
		}
	}
}

// TestPiecesAtAPathOfAnotherPolicy: what a guardrail takes out of the path of a string
// stays out where another one holds the text of the string back, although the event that
// gives the client the rest of it is none that the first has seen.
func TestPiecesAtAPathOfAnotherPolicy(t *testing.T) {
	config := func(ds ...v1alpha1.GuardrailDetector) *v1alpha1.AIGuardrailConfig {
		return &v1alpha1.AIGuardrailConfig{Action: ptr(redact), Detectors: ds}
	}
	word := func(name, phrase string) v1alpha1.GuardrailDetector {
		return v1alpha1.GuardrailDetector{Name: name, DenyList: []string{phrase}}
	}
	// The match of the pattern is certain with the character behind it alone.
	number := detectors(redact).Detectors[1]
	path, robin := "$['"+secret+"']['robin']", word("robin", "robin")
	for _, c := range []struct {
		name string
		// chain are the Policies in the order of the Route: the last has a stream first.
		chain []*v1alpha1.AIGuardrailConfig
		text  string
		want  []strewnPiece
	}{
		{
			"the first changes it, and the second holds a match back",
			[]*v1alpha1.AIGuardrailConfig{config(number), config(word("words", secret))},
			"a " + card,
			[]strewnPiece{{path: "$['" + mark + "']['robin']", text: "a "}, {path: "$['" + mark + "']['robin']", text: mark}},
		},
		{
			"the first changes it, and the second holds back what is no match",
			[]*v1alpha1.AIGuardrailConfig{config(number), config(word("words", secret))},
			"a 4111 1111",
			[]strewnPiece{{path: "$['" + mark + "']['robin']", text: "a "}, {path: "$['" + mark + "']['robin']", text: "4111 1111"}},
		},
		{
			"one between them does nothing",
			[]*v1alpha1.AIGuardrailConfig{config(number), config(word("none", "wren")), config(word("words", secret))},
			"a 4111 1111",
			[]strewnPiece{{path: "$['" + mark + "']['robin']", text: "a "}, {path: "$['" + mark + "']['robin']", text: "4111 1111"}},
		},
		{
			"the second changes it again",
			[]*v1alpha1.AIGuardrailConfig{config(number, robin), config(word("words", secret))},
			"a 4111 1111",
			[]strewnPiece{{path: "$['" + mark + "']['" + mark + "']", text: "a "}, {path: "$['" + mark + "']['" + mark + "']", text: "4111 1111"}},
		},
		{
			"one behind the two changes it again",
			[]*v1alpha1.AIGuardrailConfig{config(robin), config(number), config(word("words", secret))},
			"a 4111 1111",
			[]strewnPiece{{path: "$['" + mark + "']['" + mark + "']", text: "a "}, {path: "$['" + mark + "']['" + mark + "']", text: "4111 1111"}},
		},
		{
			"the first holds text back, and the second changes the path",
			[]*v1alpha1.AIGuardrailConfig{config(word("words", secret)), config(number)},
			"a 4111 1111",
			[]strewnPiece{{path: "$['" + mark + "']['robin']", text: "a "}, {path: "$['" + mark + "']['robin']", text: "4111 1111"}},
		},
	} {
		t.Run(c.name, func(t *testing.T) {
			var ps []*policy
			for i, cfg := range c.chain {
				ps = append(ps, newPolicy(t, fmt.Sprint("guard", i), closed, cfg))
			}
			s := vertex()
			x := modelcalltest.New(t, s.streaming())
			f := flow(t.Context(), t, x, s, []string{generated(begun), generated(called(piece(path, c.text, true))), generated(over), stopped}, ps...)
			if got := entriesOf(t, payloads(f.sent...)); f.code != "" || !slices.Equal(got, c.want) {
				t.Errorf("the client gets %+v and the code %q, want %+v", got, f.code, c.want)
			}
			if sent := strings.Join(f.sent, ""); strings.Contains(sent, secret) {
				t.Errorf("the client gets the path that the first Policy has changed: %q", sent)
			}
		})
	}
}

// TestPiecesAtAnEscapedPath: a path has escape sequences of its own, which hide nothing
// from the detectors or a provider either.
func TestPiecesAtAnEscapedPath(t *testing.T) {
	parts := []string{begun, called(piece(`$['\u006eightjar'].q`, "x", true)), over}
	for _, w := range ways(t, parts) {
		t.Run(w.name, func(t *testing.T) {
			code, bodies := w.run(t, modelcalltest.New(t, w.request), newPolicy(t, "guard", closed, w.guarding(detectors(redact))))
			if got, want := entriesOf(t, bodies), []strewnPiece{{path: "$['" + mark + "'].q", text: "x"}}; code != "" || !slices.Equal(got, want) {
				t.Errorf("redact: the reader has %+v and the code %q, want %+v", got, code, want)
			}
			x := modelcalltest.New(t, w.request)
			if code, bodies := w.run(t, x, newPolicy(t, "guard", closed, w.guarding(detectors(block)))); code != CodeBlocked || len(entriesOf(t, bodies)) > 0 {
				t.Errorf("block: the reader has %q and the code %q, want nothing and %s", bodies, code, CodeBlocked)
			}
			if w.phase == phase.OnChunk {
				return
			}
			acc := new(modelcalltest.Accounts)
			w.request.Options.Accounts = acc
			w.run(t, modelcalltest.New(t, w.request), newPolicy(t, "guard", closed, w.guarding(moderated(block, "asked"))))
			want := []string{"f", `$['\u006eightjar'].q`, "$['nightjar'].q", "x"}
			if len(acc.Moderated) != 1 || !slices.Equal(acc.Moderated[0], want) {
				t.Errorf("the provider gets %q, want %q", acc.Moderated, want)
			}
		})
	}
}

// TestPiecesOfARequest: in the history of a conversation the pieces of a string are one
// text, over parts and messages. A block names the first of them, and a redaction
// changes those that have a part of the match.
func TestPiecesOfARequest(t *testing.T) {
	body := history(begun+","+called(piece("$.p", "a bird", true), piece("$.q", "a night", true)), called(piece("$.q", "jar b", true))+","+called(piece("$.q", " c", false))+","+over)
	for _, c := range []struct {
		action v1alpha1.GuardrailAction
		detail string
		want   []string
	}{
		{block, "contents[0].parts[1].functionCall.partialArgs[1].stringValue holds text that a guardrail refuses", nil},
		{redact, "", []string{"f", "$.p", "a bird", "$.q", "a " + mark + " b c", "$.q", "$.q"}},
		{flag, "", []string{"f", "$.p", "a bird", "$.q", "a nightjar b c", "$.q", "$.q"}},
	} {
		x := modelcalltest.New(t, vertex().request(body))
		resp := ask(t.Context(), x, newPolicy(t, "guard", closed, detectors(c.action)))
		if c.detail != "" {
			if resp == nil || resp.Status != http.StatusBadRequest || resp.Code != CodeBlocked || resp.Detail != c.detail {
				t.Errorf("%s: the response is %+v, want 400 RZ-AI-010 with the detail %q", c.action, resp, c.detail)
			}
		} else if got := stringsOf(t, x.Body(t)); resp != nil || !slices.Equal(got, c.want) {
			t.Errorf("%s: the provider reads %q, with the response %+v, want %q", c.action, got, resp, c.want)
		}
		if got, want := x.Call.Guardrails(), decided(phase.OnRequestBody, c.action); !slices.Equal(got, want) {
			t.Errorf("%s: the decisions are %v, want %v", c.action, got, want)
		}
	}
}

// TestPiecesThatAreNumbers: a number among the pieces is a text too, and what takes its
// place is a string, as protobuf has it: of a request, an answer, a stream and one that
// the Node holds.
func TestPiecesThatAreNumbers(t *testing.T) {
	const number, instead = `{"jsonPath":"$.card","numberValue":4111111111111111}`, `{"jsonPath":"$.card","stringValue":"` + mark + `"}`
	s := vertex()
	document := func(parts string) string {
		return `{"candidates":[{"content":{"role":"model","parts":[` + parts + `]},"finishReason":"STOP","index":0}],"modelVersion":"m"}`
	}
	stream := func(entry string) []string {
		return []string{generated(begun), generated(called(entry)), generated(over), stopped}
	}

	x := modelcalltest.New(t, s.request(history(called(number))))
	if resp := ask(t.Context(), x, newPolicy(t, "guard", closed, detectors(redact))); resp != nil || x.Body(t) != history(called(instead)) {
		t.Errorf("the request is %s with the response %+v, want %s", x.Body(t), resp, history(called(instead)))
	}
	x = modelcalltest.New(t, s.request(history(called(number))))
	const field = "contents[0].parts[0].functionCall.partialArgs[0].numberValue"
	if resp := ask(t.Context(), x, newPolicy(t, "guard", closed, detectors(block))); resp == nil || resp.Code != CodeBlocked || !strings.HasPrefix(resp.Detail, field+" ") {
		t.Errorf("the response is %+v, want RZ-AI-010 for %s", resp, field)
	}

	x = modelcalltest.New(t, s.request(fill(s.ask, "fine")))
	x.Answer("application/json", document(called(number)))
	if resp := respond(t.Context(), x, newPolicy(t, "guard", closed, detectors(redact))); resp != nil || x.Body(t) != document(called(instead)) {
		t.Errorf("the answer is %s with the response %+v, want %s", x.Body(t), resp, document(called(instead)))
	}

	want := s.frame(t, stream(instead))
	x = modelcalltest.New(t, s.streaming())
	if f := flow(t.Context(), t, x, s, stream(number), newPolicy(t, "guard", closed, detectors(redact))); f.code != "" || strings.Join(f.sent, "") != want {
		t.Errorf("the stream is %q with the code %q, want %q", f.sent, f.code, want)
	}
	x = modelcalltest.New(t, s.streaming())
	x.Answer(s.media, s.frame(t, stream(number)))
	if resp := respond(t.Context(), x, newPolicy(t, "guard", closed, buffered(detectors(redact)))); resp != nil || x.Body(t) != want {
		t.Errorf("the stream that the Node holds is %q with the response %+v, want %q", x.Body(t), resp, want)
	}
}

// TestPiecesWithTwoValues: an entry that has a string and a number, which no provider
// takes, cannot have two strings in the place of the two. The request is refused, by the
// Policy or, where the two have the two names of protobuf, by whoever reads it next.
func TestPiecesWithTwoValues(t *testing.T) {
	for name, action := range map[string]v1alpha1.GuardrailAction{"stringValue": block, "string_value": redact} {
		x := modelcalltest.New(t, vertex().request(history(called(`{"`+name+`":"a","numberValue":4111111111111111}`))))
		resp := ask(t.Context(), x, newPolicy(t, "guard", closed, detectors(redact)))
		if action == redact && resp == nil {
			_, err := x.Call.Request(t.Context(), x)
			resp, _ = x.Call.Refuse(err)
		}
		if resp == nil || resp.Status != http.StatusBadRequest || resp.Code != "RZ-AI-002" {
			t.Errorf("%s: the response is %+v, want 400 RZ-AI-002", name, resp)
		}
		if got, want := x.Call.Guardrails(), decided(phase.OnRequestBody, action); !slices.Equal(got, want) {
			t.Errorf("%s: the decisions are %v, want %v", name, got, want)
		}
	}
}

// TestPiecesAreModerated: a provider gets a string that came in pieces as one text, and
// what says where it stands once.
func TestPiecesAreModerated(t *testing.T) {
	s := vertex()
	parts := []string{begun, called(piece("$.q", "one ", true)), called(piece("$.q", "text", true), piece("$.r", "two", false)), called(piece("$.q", ".", false)), over}
	want := []string{"f", "$.q", "one text.", "$.r", "two"}
	asked := func(name string, r modelcalltest.Request, do func(x *modelcalltest.Exchange, p *policy)) {
		t.Helper()
		acc := new(modelcalltest.Accounts)
		r.Options.Accounts = acc
		do(modelcalltest.New(t, r), newPolicy(t, "guard", closed, buffered(moderated(block, "asked"))))
		if len(acc.Moderated) != 1 || !slices.Equal(acc.Moderated[0], want) {
			t.Errorf("%s: the provider gets %q, want %q", name, acc.Moderated, want)
		}
	}
	asked("a request", s.request(history(parts...)), func(x *modelcalltest.Exchange, p *policy) { ask(t.Context(), x, p) })
	r := s.request(`{"contents":[]}`)
	asked("an answer", r, func(x *modelcalltest.Exchange, p *policy) {
		x.Answer("application/json", `{"candidates":[{"content":{"role":"model","parts":[`+strings.Join(parts, ",")+`]},"finishReason":"STOP"}]}`)
		respond(t.Context(), x, p)
	})
	asked("a stream", s.streaming(), func(x *modelcalltest.Exchange, p *policy) {
		var events []string
		for _, p := range parts {
			events = append(events, generated(p))
		}
		x.Answer(s.media, s.frame(t, append(events, stopped)))
		respond(t.Context(), x, p)
	})
}
