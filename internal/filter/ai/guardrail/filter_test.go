// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package guardrail

import (
	"fmt"
	"maps"
	"net/http"
	"slices"
	"strings"
	"testing"

	"github.com/ravindu-rev/ruralz/internal/ai/modelcall/modelcalltest"
	"github.com/ravindu-rev/ruralz/internal/filter"
	"github.com/ravindu-rev/ruralz/internal/phase"
	"github.com/ravindu-rev/ruralz/internal/telemetry/catalog"
	"github.com/ravindu-rev/ruralz/pkg/config/v1alpha1"
)

// exchanged takes a message of the Chat Completions with the text through the Phase of the
// Policy: a request, a stream with the text in the pieces, or a whole answer.
func exchanged(t *testing.T, ph phase.Phase, p *policy, pieces ...string) (*modelcalltest.Exchange, *filter.Response) {
	t.Helper()
	s, text := chatSurface(), strings.Join(pieces, "")
	switch ph {
	case phase.OnRequestBody:
		x := modelcalltest.New(t, openai(chat(user(text)), nil))
		return x, ask(t.Context(), x, p)
	case phase.OnChunk:
		x := modelcalltest.New(t, s.streaming())
		flow(t.Context(), t, x, s, s.stream(pieces, nil), p)
		return x, nil
	default:
		x := modelcalltest.New(t, s.request(fill(s.ask, "fine")))
		x.Answer("application/json", fill(s.answer, text, "fine"))
		return x, respond(t.Context(), x, p)
	}
}

// TestDecision: a decision goes to the usage record, the metric, the span and the
// debug log, once for the request, the stream or the answer however many matches that
// has. It names the Policy, the Phase, the action and the detectors, each once: in the
// usage record sorted, and in the span and the log in the order of the config.
func TestDecision(t *testing.T) {
	// The detectors find something in the other order.
	text := card + ", a nightjar, a nightjar and " + card + "."
	for _, ph := range phases() {
		for _, action := range []v1alpha1.GuardrailAction{block, redact, flag} {
			t.Run(ph.String()+"/"+string(action), func(t *testing.T) {
				names := "words,card"
				if ph == phase.OnChunk && action == block {
					// The first match ends the stream.
					names = "card"
				}
				p := newPolicy(t, "guard", closed, detectors(action))
				x, _ := exchanged(t, ph, p, text)
				if got := decisions(x); !slices.Equal(got, decided(ph, action)) {
					t.Errorf("the usage record has %v, want one %s", got, action)
				}
				sorted := strings.Split(names, ",")
				slices.Sort(sorted)
				if got, want := detectorsOf(x), []string{string(action) + " " + strings.Join(sorted, " ")}; !slices.Equal(got, want) {
					t.Errorf("the usage record names %q, want %q", got, want)
				}
				if want := map[string]uint64{ph.String() + " " + string(action): 1}; !maps.Equal(p.counts, want) {
					t.Errorf("the metric has %v, want %v", p.counts, want)
				}
				if got := fmt.Sprint(x.Annotations); got != fmt.Sprintf("map[%s:%s %s:%s]", catalog.AttrGuardrailAction, action, catalog.AttrGuardrailDetectors, names) {
					t.Errorf("the span has %s", got)
				}
				if want := fmt.Sprintf("level=DEBUG msg=\"guardrail decided\" policy=guard phase=%s action=%s detectors=%s uninspected=\"\"\n", ph, action, names); p.logs.String() != want {
					t.Errorf("the log has %q, want %q", p.logs, want)
				}
			})
		}
	}

	t.Run("nothing", func(t *testing.T) {
		for _, ph := range phases() {
			p := newPolicy(t, "guard", closed, detectors(redact))
			x, resp := exchanged(t, ph, p, "a bird")
			if resp != nil || len(decisions(x)) != 0 || len(p.counts) != 0 || len(x.Annotations) != 0 || p.logs.Len() != 0 {
				t.Errorf("%s: %v, %v, %v and %q without a finding", ph, decisions(x), p.counts, x.Annotations, p.logs)
			}
		}
	})

	t.Run("input that no detector reads", func(t *testing.T) {
		const image = `{"role":"user","content":[{"type":"image_url","image_url":{"url":"https://img.example/a.png"}},{"type":"image_url","image_url":{"url":"data:image/png;base64,aGk="}}]}`
		p := newPolicy(t, "guard", closed, detectors(flag))
		x := modelcalltest.New(t, openai(chat(image), nil))
		if resp := ask(t.Context(), x, p); resp != nil {
			t.Fatalf("the response is %+v, want the request to go on", resp)
		}
		if got := fmt.Sprint(x.Annotations); got != fmt.Sprintf("map[%s:flag %s:by-reference,inline-media]", catalog.AttrGuardrailAction, catalog.AttrGuardrailUninspected) {
			t.Errorf("the span has %s", got)
		}
		if got := detectorsOf(x); !slices.Equal(got, []string{"flag"}) {
			t.Errorf("the usage record names %q, want a flag without a detector", got)
		}
		if want := "level=DEBUG msg=\"guardrail decided\" policy=guard phase=onRequestBody action=flag detectors=\"\" uninspected=by-reference,inline-media\n"; p.logs.String() != want {
			t.Errorf("the log has %q, want %q", p.logs, want)
		}
	})
}

// TestDecisionOfALaterDetector: a stream that goes on after its first finding adds the
// names of the detectors that find something later, also to its decision in the usage
// record, and still counts once.
func TestDecisionOfALaterDetector(t *testing.T) {
	for _, action := range []v1alpha1.GuardrailAction{redact, flag} {
		p := newPolicy(t, "guard", closed, detectors(action))
		x, _ := exchanged(t, phase.OnChunk, p, card+", ", "a nightjar, ", "a nightjar, ", card+", ")
		if got := decisions(x); !slices.Equal(got, decided(phase.OnChunk, action)) || p.counts["onChunk "+string(action)] != 1 {
			t.Errorf("%s: the decisions are %v and the counts %v, want one", action, got, p.counts)
		}
		if got := detectorsOf(x); !slices.Equal(got, []string{string(action) + " card words"}) {
			t.Errorf("%s: the usage record names %q, want both", action, got)
		}
		if got := x.Annotations[catalog.AttrGuardrailDetectors].String(); got != "words,card" {
			t.Errorf("%s: the span names %q, want both", action, got)
		}
		line := func(detectors string) string {
			return fmt.Sprintf("level=DEBUG msg=\"guardrail decided\" policy=guard phase=onChunk action=%s detectors=%s uninspected=\"\"\n", action, detectors)
		}
		if want := line("card") + line("words,card"); p.logs.String() != want {
			t.Errorf("%s: the log has %q, want %q", action, p.logs, want)
		}
	}
}

// TestDecisionsOfOneStream: a stream in which one match gives way to a marker and another
// goes on as it is has a decision for each. Either names every detector that has found
// something by the last time that the Policy has done it, whichever of the two has named
// it first.
func TestDecisionsOfOneStream(t *testing.T) {
	s := chatSurface()
	says := func(text string) string { return deltas("null", says(text+" ")) }
	for _, c := range []struct {
		name   string
		events []string
		want   []string
	}{
		{"a match goes on behind a marker", []string{says(card + ","), says("a nightjar")}, []string{"redact card", "flag card words"}},
		{"and another marker follows", []string{says(card + ","), says("a nightjar"), says("a nightjar")}, []string{"redact card words", "flag card words"}},
		{"and one that finds nothing new", []string{says(card + ","), says("a nightjar"), says(card + ",")}, []string{"redact card words", "flag card words"}},
		{"and an ordinary text", []string{says(card + ","), says("a nightjar"), says("a bird")}, []string{"redact card", "flag card words"}},
	} {
		t.Run(c.name, func(t *testing.T) {
			p := newPolicy(t, "guard", open, detectors(redact))
			x := modelcalltest.New(t, s.streaming())
			// The budget has no room for the marker of the second match.
			scarce(x, once(func(int, int64) bool { return at(x) != nil && at(x).v.n == 2 }))
			f := flow(t.Context(), t, x, s, append(c.events, done(1)...), p)
			if want := mark + ", a nightjar "; f.code != "" || len(f.runs) != 1 || !strings.HasPrefix(f.runs[0], want) {
				t.Fatalf("the client reads %q and the code %q, want it to begin with %q", f.runs, f.code, want)
			}
			if got := detectorsOf(x); !slices.Equal(got, c.want) {
				t.Errorf("the usage record names %q, want %q", got, c.want)
			}
			if want := map[string]uint64{"onChunk redact": 1, "onChunk flag": 1}; !maps.Equal(p.counts, want) {
				t.Errorf("the metric has %v, want %v", p.counts, want)
			}
		})
	}
}

// TestDecisionsOfOneRequest: a request, its answer and its stream each have decisions
// of their own.
func TestDecisionsOfOneRequest(t *testing.T) {
	s := chatSurface()
	p := newPolicy(t, "guard", closed, detectors(redact))
	x := modelcalltest.New(t, s.request(fill(s.ask, "a nightjar")))
	if resp := ask(t.Context(), x, p); resp != nil {
		t.Fatalf("the response is %+v, want the request to go on", resp)
	}
	x.Answer("application/json", fill(s.answer, "a nightjar"))
	if resp := respond(t.Context(), x, p); resp != nil {
		t.Fatalf("the response is %+v, want the answer to go on", resp)
	}
	if got, want := decisions(x), slices.Concat(decided(phase.OnRequestBody, redact), decided(phase.OnResponse, redact)); !slices.Equal(got, want) {
		t.Errorf("the decisions are %v, want %v", got, want)
	}
}

// TestTellsNothingOfTheText: neither a response, an error, the span nor the log holds a
// byte of what was found, or what the detectors look for, whatever becomes of the
// message.
func TestTellsNothingOfTheText(t *testing.T) {
	s := chatSurface()
	const text = "a nightjar with " + card + ", b"
	answer := fill(s.answer, text)
	for _, action := range []v1alpha1.GuardrailAction{block, redact, flag} {
		for _, mode := range []v1alpha1.FailureMode{closed, open} {
			for _, c := range []struct {
				name string
				do   func(t *testing.T, p *policy) (*modelcalltest.Exchange, *filter.Response)
			}{
				{"a request", func(t *testing.T, p *policy) (*modelcalltest.Exchange, *filter.Response) {
					return exchanged(t, phase.OnRequestBody, p, text)
				}},
				{"a request that is no JSON", func(t *testing.T, p *policy) (*modelcalltest.Exchange, *filter.Response) {
					x := modelcalltest.New(t, openai(chat(user("a")), nil))
					if err := x.Msg.SetBody(t.Context(), []byte(chat(user(text))[:70])); err != nil {
						t.Fatal(err)
					}
					return x, ask(t.Context(), x, p)
				}},
				{"an answer", func(t *testing.T, p *policy) (*modelcalltest.Exchange, *filter.Response) {
					return exchanged(t, phase.OnResponse, p, text)
				}},
				{"an answer that is no JSON", func(t *testing.T, p *policy) (*modelcalltest.Exchange, *filter.Response) {
					x := modelcalltest.New(t, s.request(fill(s.ask, "fine")))
					x.Answer("application/json", answer[:strings.Index(answer, card)+4])
					return x, respond(t.Context(), x, p)
				}},
				{"a stream", func(t *testing.T, p *policy) (*modelcalltest.Exchange, *filter.Response) {
					return exchanged(t, phase.OnChunk, p, cuts(text, 3)...)
				}},
				{"an event that is no JSON", func(t *testing.T, p *policy) (*modelcalltest.Exchange, *filter.Response) {
					x := modelcalltest.New(t, s.streaming())
					x.Stream(t.Context(), t, s.media, s.frame(t, s.stream([]string{text}, nil)), replacing(1, "data: {"+text+"\n\n"), p)
					return x, nil
				}},
				{"a stream without room", func(t *testing.T, p *policy) (*modelcalltest.Exchange, *filter.Response) {
					x := modelcalltest.New(t, s.streaming())
					scarce(x, behind(x))
					x.Stream(t.Context(), t, s.media, s.frame(t, s.stream([]string{text}, nil)), p)
					return x, nil
				}},
			} {
				p := newPolicy(t, "guard", mode, detectors(action))
				x, resp := c.do(t, p)
				told := fmt.Sprint(p.logs, x.Annotations, x.Call.Guardrails())
				if resp != nil {
					told += fmt.Sprintf("%d %s %s %s %v", resp.Status, resp.Code, resp.Detail, resp.Body, resp.Header)
				}
				for _, r := range p.failed {
					told += r.Err.Error()
				}
				for _, secret := range []string{secret, "4111", `[0-9]`} {
					if strings.Contains(strings.ToLower(told), secret) {
						t.Errorf("%s, %s, %s: the Policy tells %q of the text or its config: %q", action, mode, c.name, secret, told)
					}
				}
			}
		}
	}
}

// TestOtherPhases: the Policy has nothing to do in a Phase that is none of its own.
func TestOtherPhases(t *testing.T) {
	p := newPolicy(t, "guard", closed, detectors(block))
	x := modelcalltest.New(t, openai(chat(user("a nightjar")), nil))
	for ph := range phase.Count {
		if slices.Contains([]phase.Phase{phase.OnRequestBody, phase.OnChunk, phase.OnResponse}, ph) {
			continue
		}
		if r := p.Filter.Handle(t.Context(), ph, x); r.Outcome != filter.Continue {
			t.Errorf("%s: %+v, want Continue", ph, r)
		}
	}
	if resp := ask(t.Context(), x, p); resp == nil || resp.Status != http.StatusBadRequest {
		t.Errorf("the response is %+v, want 400 in onRequestBody", resp)
	}
}
