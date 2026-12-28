// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package guardrail

import (
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/ravindu-rev/ruralz/internal/ai/modelcall/modelcalltest"
	"github.com/ravindu-rev/ruralz/internal/phase"
	"github.com/ravindu-rev/ruralz/pkg/config/v1alpha1"
)

// escaped returns text with an escape sequence for each of its characters, all of
// them ASCII.
func escaped(text string) string {
	var b strings.Builder
	for _, c := range text {
		fmt.Fprintf(&b, `\u%04x`, c)
	}
	return b.String()
}

// deep returns a JSON text with the string, as JSON writes it, inside of n arrays.
func deep(n int, text string) string {
	return strings.Repeat("[", n) + `"` + text + `"` + strings.Repeat("]", n)
}

// innermost returns the string that deep has put into n arrays, as a parser reads
// it.
func innermost(t *testing.T, n int, text string) string {
	t.Helper()
	var v any
	if err := json.Unmarshal([]byte(text), &v); err != nil {
		t.Fatalf("%.80q is no JSON: %v", text, err)
	}
	for range n {
		list, _ := v.([]any)
		if len(list) != 1 {
			t.Fatalf("%.80q does not nest %d deep", text, n)
		}
		v = list[0]
	}
	s, _ := v.(string)
	return s
}

// caller returns those of the surfaces whose tool calls have a JSON text in a
// string, whole in a request and an answer, or in pieces in a stream.
func callers(t *testing.T, whole bool) []surface {
	t.Helper()
	return slices.DeleteFunc(surfaces(), func(s surface) bool {
		return !s.calls || whole && !strings.Contains(s.answer, `"arguments":"`)
	})
}

// TestArgumentsInEscapes: a phrase and a match of a pattern that the arguments of
// a tool call spell in escape sequences are found however deep they stand, as every
// parser of a client reads them there: in a request, which has those of earlier
// calls, in a whole answer, and in a stream, whole, cut anywhere and cut inside of a
// sequence. What a redaction leaves is JSON.
func TestArgumentsInEscapes(t *testing.T) {
	matches := []struct{ detector, text string }{{"words", secret}, {"card", card}}
	for _, m := range matches {
		for _, n := range []int{0, 63, 64, 65, 1000} {
			args := deep(n, "a "+escaped(m.text)+", b")
			name := fmt.Sprintf("%s/%d", m.detector, n)
			check := func(t *testing.T, got string) {
				t.Helper()
				if s := innermost(t, n, got); s != "a "+mark+", b" {
					t.Errorf("the client reads %q there, want a marker in the place of the match", s)
				}
			}
			for _, s := range callers(t, true) {
				t.Run(name+"/"+s.name+"/request", func(t *testing.T) {
					body := s.earlier(args)
					x := modelcalltest.New(t, s.request(body))
					if resp := ask(t.Context(), x, newPolicy(t, "guard", closed, detectors(block))); resp == nil || resp.Code != CodeBlocked || !strings.Contains(resp.Detail, "arguments holds") {
						t.Errorf("block: the response is %+v, want RZ-AI-010 for the arguments", resp)
					}
					x = modelcalltest.New(t, s.request(body))
					if resp := ask(t.Context(), x, newPolicy(t, "guard", closed, detectors(redact))); resp != nil {
						t.Fatalf("redact: the response is %+v, want the request to go on", resp)
					}
					check(t, argumentsOf(t, x.Body(t)))
				})
				t.Run(name+"/"+s.name+"/answer", func(t *testing.T) {
					body := strings.Replace(fill(s.answer, "fine"), quote(`{"q":"fine"}`), quote(args), 1)
					x := modelcalltest.New(t, s.request(fill(s.ask, "fine")))
					x.Answer("application/json", body)
					if resp := respond(t.Context(), x, newPolicy(t, "guard", closed, detectors(block))); resp == nil || resp.Code != CodeBlocked {
						t.Errorf("block: the response is %+v, want RZ-AI-010", resp)
					}
					x = modelcalltest.New(t, s.request(fill(s.ask, "fine")))
					x.Answer("application/json", body)
					if resp := respond(t.Context(), x, newPolicy(t, "guard", closed, detectors(redact))); resp != nil {
						t.Fatalf("redact: the response is %+v, want the answer to go on", resp)
					}
					check(t, argumentsOf(t, x.Body(t)))
				})
			}
			middle := strings.Index(args, `\u`) + 3
			for _, s := range callers(t, false) {
				for _, c := range []struct {
					name   string
					pieces []string
				}{
					{"in one piece", []string{args}},
					{"cut in a sequence", []string{args[:middle], args[middle:]}},
					{"cut everywhere", cuts(args, 1)},
				} {
					t.Run(name+"/"+s.name+"/stream "+c.name, func(t *testing.T) {
						x := modelcalltest.New(t, s.streaming())
						f := flow(t.Context(), t, x, s, s.stream(nil, c.pieces), newPolicy(t, "guard", closed, detectors(redact)))
						if f.code != "" || len(f.runs) == 0 {
							t.Fatalf("redact: the client reads %q and the code %q", f.runs, f.code)
						}
						check(t, f.runs[len(f.runs)-1])
						for _, whole := range f.whole {
							if strings.Contains(whole, "[") || strings.Contains(whole, `"`) {
								check(t, whole)
							}
						}
						x = modelcalltest.New(t, s.streaming())
						f = flow(t.Context(), t, x, s, s.stream(nil, c.pieces), newPolicy(t, "guard", closed, detectors(block)))
						before, _, _ := strings.Cut(args, `\u`)
						if read := strings.Join(f.runs, ""); f.code != CodeBlocked || !strings.HasPrefix(before, read) {
							t.Errorf("block: the client reads %.80q and the code %q, want at most what is in front of the match", read, f.code)
						}
						if got := x.Call.Guardrails(); !slices.Equal(got, decided(phase.OnChunk, block)) {
							t.Errorf("block: the decisions are %v, want one", got)
						}
					})
				}
			}
		}
	}
}

// earlier returns a request of the surface that sends an earlier tool call with
// the arguments back.
func (s surface) earlier(args string) string {
	if s.path == "/v1/responses" {
		return `{"model":"chat","input":[{"type":"function_call","call_id":"t1","name":"f","arguments":` + quote(args) + `}]}`
	}
	return `{"model":"chat","messages":[{"role":"assistant","tool_calls":[{"id":"t1","type":"function","function":{"name":"f","arguments":` + quote(args) + `}}]}]}`
}

// argumentsOf returns the string that the first member arguments of body has.
func argumentsOf(t *testing.T, body string) string {
	t.Helper()
	_, rest, ok := strings.Cut(body, `"arguments":`)
	if !ok {
		t.Fatalf("%.80q has no arguments", body)
	}
	var out string
	if err := json.NewDecoder(strings.NewReader(rest)).Decode(&out); err != nil {
		t.Fatal(err)
	}
	return out
}

// TestArgumentsThatAreNoJSON: from the first byte on that JSON does not have, some
// clients take what a model has written as it stands and others repair it, so it
// reads in two ways: with its escape sequences as they are written, and read. What
// is found in either is found, whole and in a stream however that is cut, and a
// redaction takes it out of the text itself.
func TestArgumentsThatAreNoJSON(t *testing.T) {
	const broken = `{"a":1,} {"x":"`
	for _, c := range []struct{ name, args, want string }{
		{"a match as it is written", broken + `a nightjar b"}`, broken + `a ` + mark + ` b"}`},
		{"a match in a sequence", broken + `a \u006eightjar b"}`, broken + `a ` + mark + ` b"}`},
		{"a match in sequences alone", broken + `a ` + escaped(secret) + ` b"}`, broken + `a ` + mark + ` b"}`},
		{"one of each", broken + `nightjar \u006eightjar"}`, broken + mark + ` ` + mark + `"}`},
		{"a match of a pattern in sequences", broken + `a ` + escaped(card) + `, b"}`, broken + `a ` + mark + `, b"}`},
		{"no quotes at all", `q=\u006eightjar`, `q=` + mark},
		{"in front of it", `{"x":"\u006eightjar"} and more`, `{"x":"` + mark + `"} and more`},
		{"a sequence of a sequence, which no reader takes for the match", broken + `\\u006eightjar"}`, broken + `\\u006eightjar"}`},
	} {
		found := c.args != c.want
		for _, s := range callers(t, true) {
			t.Run(c.name+"/"+s.name+"/request", func(t *testing.T) {
				x := modelcalltest.New(t, s.request(s.earlier(c.args)))
				if resp := ask(t.Context(), x, newPolicy(t, "guard", closed, detectors(redact))); resp != nil {
					t.Fatalf("redact: the response is %+v", resp)
				}
				if got := argumentsOf(t, x.Body(t)); got != c.want {
					t.Errorf("redact: the provider reads %q, want %q", got, c.want)
				}
				x = modelcalltest.New(t, s.request(s.earlier(c.args)))
				if resp := ask(t.Context(), x, newPolicy(t, "guard", closed, detectors(block))); resp != nil != found {
					t.Errorf("block: the response is %+v, want a block: %v", resp, found)
				}
			})
		}
		for _, s := range callers(t, false) {
			for _, n := range []int{1, 2, 3, 5, 7, len(c.args)} {
				t.Run(fmt.Sprintf("%s/%s/stream in pieces of %d", c.name, s.name, n), func(t *testing.T) {
					for _, action := range []v1alpha1.GuardrailAction{redact, block, flag} {
						x := modelcalltest.New(t, s.streaming())
						f := flow(t.Context(), t, x, s, s.stream(nil, cuts(c.args, n)), newPolicy(t, "guard", closed, detectors(action)))
						read := strings.Join(f.runs, "")
						switch {
						case action == block && found:
							if before, _, _ := strings.Cut(c.want, mark); f.code != CodeBlocked || !strings.HasPrefix(before, read) {
								t.Errorf("block: the client reads %q and the code %q, want at most %q", read, f.code, before)
							}
						case action == redact:
							if f.code != "" || read != c.want {
								t.Errorf("redact: the client reads %q and the code %q, want %q", read, f.code, c.want)
							}
						default:
							if f.code != "" || read != c.args {
								t.Errorf("%s: the client reads %q and the code %q, want %q", action, read, f.code, c.args)
							}
						}
						if got := len(x.Call.Guardrails()); got != map[bool]int{true: 1, false: 0}[found] {
							t.Errorf("%s: there are %d decisions, want one: %v", action, got, found)
						}
					}
				})
			}
		}
	}
}

// TestArgumentsWithAnEscapedQuote: a backslash in front of a single quote is an escape
// sequence of many languages and none of JSON, so arguments with one are among those
// that a client repairs. It hides no phrase that has the quote.
func TestArgumentsWithAnEscapedQuote(t *testing.T) {
	cfg := func(action v1alpha1.GuardrailAction) *v1alpha1.AIGuardrailConfig {
		return &v1alpha1.AIGuardrailConfig{Action: &action, Detectors: []v1alpha1.GuardrailDetector{{Name: "words", DenyList: []string{"night's jar"}}}}
	}
	for _, c := range []struct{ name, args, want string }{
		{"as JSON has it", `{"q":"a night's jar b"}`, `{"q":"a ` + mark + ` b"}`},
		{"with a backslash", `{"q":"a night\'s jar b"}`, `{"q":"a ` + mark + ` b"}`},
		{"between single quotes", `{'q':'a night\'s jar b'}`, `{'q':'a ` + mark + ` b'}`},
		{"with a sequence behind it", `{"q":"a night\'s \u006aar b"}`, `{"q":"a ` + mark + ` b"}`},
	} {
		for _, s := range callers(t, true) {
			t.Run(c.name+"/"+s.name+"/request", func(t *testing.T) {
				x := modelcalltest.New(t, s.request(s.earlier(c.args)))
				if resp := ask(t.Context(), x, newPolicy(t, "guard", closed, cfg(redact))); resp != nil {
					t.Fatalf("redact: the response is %+v", resp)
				}
				if got := argumentsOf(t, x.Body(t)); got != c.want {
					t.Errorf("redact: the provider reads %q, want %q", got, c.want)
				}
				x = modelcalltest.New(t, s.request(s.earlier(c.args)))
				if resp := ask(t.Context(), x, newPolicy(t, "guard", closed, cfg(block))); resp == nil || resp.Code != CodeBlocked {
					t.Errorf("block: the response is %+v, want RZ-AI-010", resp)
				}
			})
		}
		for _, s := range callers(t, false) {
			for n := 1; n <= len(c.args); n++ {
				t.Run(fmt.Sprintf("%s/%s/stream in pieces of %d", c.name, s.name, n), func(t *testing.T) {
					x := modelcalltest.New(t, s.streaming())
					f := flow(t.Context(), t, x, s, s.stream(nil, cuts(c.args, n)), newPolicy(t, "guard", closed, cfg(redact)))
					if read := strings.Join(f.runs, ""); f.code != "" || read != c.want {
						t.Errorf("redact: the client reads %q and the code %q, want %q", read, f.code, c.want)
					}
					x = modelcalltest.New(t, s.streaming())
					f = flow(t.Context(), t, x, s, s.stream(nil, cuts(c.args, n)), newPolicy(t, "guard", closed, cfg(block)))
					if before, _, _ := strings.Cut(c.want, mark); f.code != CodeBlocked || !strings.HasPrefix(before, strings.Join(f.runs, "")) {
						t.Errorf("block: the client reads %q and the code %q, want at most %q", f.runs, f.code, before)
					}
				})
			}
		}
	}
}

// TestArgumentsAcrossSyntax: a match that goes over the syntax of the arguments
// takes nothing of it, so they stay JSON, whole and in a stream.
func TestArgumentsAcrossSyntax(t *testing.T) {
	cfg := &v1alpha1.AIGuardrailConfig{Action: ptr(redact), Detectors: []v1alpha1.GuardrailDetector{{Name: "span", Pattern: `x.*y`}}}
	const args = `{"a":"1x","b":[true,47,"y2"]}`
	for _, s := range callers(t, true) {
		x := modelcalltest.New(t, s.request(s.earlier(args)))
		if resp := ask(t.Context(), x, newPolicy(t, "guard", closed, cfg)); resp != nil {
			t.Fatalf("%s: the response is %+v", s.name, resp)
		}
		if got := argumentsOf(t, x.Body(t)); !json.Valid([]byte(got)) || strings.ContainsAny(got, "xy7") {
			t.Errorf("%s: the provider reads %q, want JSON without the match", s.name, got)
		}
	}
	for _, s := range callers(t, false) {
		for n := 1; n <= len(args); n++ {
			x := modelcalltest.New(t, s.streaming())
			f := flow(t.Context(), t, x, s, s.stream(nil, cuts(args, n)), newPolicy(t, "guard", closed, cfg))
			got := f.runs[len(f.runs)-1]
			if f.code != "" || !json.Valid([]byte(got)) || strings.ContainsAny(got, "xy7") || !strings.HasPrefix(got, `{"a":"1`+mark) || !strings.HasSuffix(got, `2"]}`) {
				t.Errorf("%s in pieces of %d: the client reads %q and the code %q, want JSON without the match", s.name, n, got, f.code)
			}
		}
	}
}
