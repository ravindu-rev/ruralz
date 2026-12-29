// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package guardrail

import (
	"context"
	"errors"
	"maps"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/ravindu-rev/ruralz/internal/ai"
	"github.com/ravindu-rev/ruralz/internal/ai/modelcall"
	"github.com/ravindu-rev/ruralz/internal/ai/modelcall/modelcalltest"
	"github.com/ravindu-rev/ruralz/internal/ai/price"
	"github.com/ravindu-rev/ruralz/internal/ai/usage"
	"github.com/ravindu-rev/ruralz/internal/errcode"
	"github.com/ravindu-rev/ruralz/internal/expr"
	"github.com/ravindu-rev/ruralz/internal/filter"
	"github.com/ravindu-rev/ruralz/internal/phase"
	"github.com/ravindu-rev/ruralz/internal/telemetry/catalog"
	"github.com/ravindu-rev/ruralz/pkg/config/v1alpha1"
)

// spoken is what a provider answers: whether it flags the texts, or why there is no
// answer, and the attempt, which is nil where nothing was sent.
type spoken struct {
	flagged bool
	attempt *usage.Attempt
	err     error
	// before, when not nil, runs while the call does.
	before func()
}

// providers is a modelcall.Accounts whose AIProviders answer by their names, and which
// keeps whom it asked.
type providers struct {
	answers map[string]spoken
	asked   []string
}

// Moderate implements modelcall.Accounts.
func (a *providers) Moderate(ctx context.Context, _ filter.Exchange, m modelcall.Moderation) (bool, *usage.Attempt, error) {
	a.asked = append(a.asked, m.Provider)
	s := a.answers[m.Provider]
	if s.before != nil {
		s.before()
	}
	if err := ctx.Err(); err != nil {
		return false, s.attempt, err
	}
	return s.flagged, s.attempt, s.err
}

// Embed implements modelcall.Accounts.
func (*providers) Embed(context.Context, filter.Exchange, modelcall.Embedding) ([][]float32, *usage.Attempt, error) {
	return nil, nil, errors.New("a guardrail embeds nothing")
}

// through takes a message of the façade with one text through the Phase of the Policy,
// and returns what the client gets in its place, or nil, and the Exchange.
func through(ctx context.Context, t *testing.T, ph phase.Phase, p *policy, acc modelcall.Accounts) (*filter.Response, *modelcalltest.Exchange) {
	t.Helper()
	x := modelcalltest.New(t, modelcalltest.Request{Body: chat(user("a")), Options: modelcall.Options{Accounts: acc}})
	if ph == phase.OnResponse {
		x.Answer("application/json", `{"choices":[{"index":0,"message":{"role":"assistant","content":"b"},"finish_reason":"stop"}]}`)
	}
	return respondOrAsk(ctx, t, ph, x, p), x
}

// numbered returns n texts, each of them another one.
func numbered(n int) []string {
	out := make([]string, n)
	for i := range out {
		out[i] = "text " + strconv.Itoa(i) + "."
	}
	return out
}

// TestModerationTexts: one call in each Phase has every text that the document names
// for the API, each once, and no empty one: of a request, of a whole answer, and of a
// stream that the Node holds, whose pieces are one text again.
func TestModerationTexts(t *testing.T) {
	holds := func(t *testing.T, acc *modelcalltest.Accounts, texts []string) {
		t.Helper()
		if len(acc.Moderated) != 1 {
			t.Fatalf("the provider is asked %d times, want once", len(acc.Moderated))
		}
		got := acc.Moderated[0]
		if slices.Contains(got, "") {
			t.Errorf("the provider gets an empty text among %q", got)
		}
		for _, text := range texts {
			if n := strings.Count(strings.Join(got, "\n"), text); n != 1 {
				t.Errorf("the provider gets %q, with %q %d times, want it once", got, text, n)
			}
		}
	}
	for _, s := range surfaces() {
		t.Run(s.name, func(t *testing.T) {
			p := newPolicy(t, "guard", closed, buffered(moderated(block, "asked")))
			start := func(r modelcalltest.Request) (*modelcalltest.Exchange, *modelcalltest.Accounts) {
				acc := new(modelcalltest.Accounts)
				r.Options.Accounts = acc
				return modelcalltest.New(t, r), acc
			}

			texts := numbered(len(s.fields))
			x, acc := start(s.request(fill(s.ask, texts...)))
			if resp := ask(t.Context(), x, p); resp != nil {
				t.Errorf("the response is %+v, want the request to go on", resp)
			}
			holds(t, acc, texts)

			texts = numbered(strings.Count(s.answer, "@"))
			x, acc = start(s.request(fill(s.ask, "fine")))
			x.Answer("application/json", fill(s.answer, texts...))
			if resp := respond(t.Context(), x, p); resp != nil {
				t.Errorf("the response is %+v, want the answer to go on", resp)
			}
			holds(t, acc, texts)

			texts = numbered(2)
			x, acc = start(s.streaming())
			x.Answer(s.media, s.frame(t, s.stream(cuts(texts[0], 2), cuts(`{"q":"`+texts[1]+`"}`, 3))))
			if resp := respond(t.Context(), x, p); resp != nil {
				t.Errorf("the response is %+v, want the stream to go on", resp)
			}
			holds(t, acc, texts)
		})
	}
}

// TestModerationReads: a provider gets the arguments of a tool call as whoever parses
// them reads them, in both ways where they are no JSON. It gets nothing that the
// answer gives back of its request, and what the end of a stream says again only
// where that is something else.
func TestModerationReads(t *testing.T) {
	call := func(args string) string {
		return chat(`{"role":"assistant","tool_calls":[{"id":"t1","type":"function","function":{"name":"f","arguments":` + quote(args) + `}}]}`)
	}
	responses := named("Responses")
	held := responses.stream([]string{"one ", "text"}, nil)
	for _, c := range []struct {
		name string
		r    modelcalltest.Request
		// contentType and answer are those of an answer, "" for a request.
		contentType, answer string
		want                []string
	}{
		{
			"a text in two parts, and another message", openai(chat(`{"role":"user","content":[{"type":"text","text":"one "},{"type":"text","text":"text"}]},`+user("b")), nil), "", "",
			[]string{"one text", "b"},
		},
		{"arguments", openai(call(`{"q":"a \u006eight","n":1}`), nil), "", "", []string{"t1", "f", `{"q":"a night","n":1}`}},
		{"arguments that are no JSON", openai(call(`{"q":1,} a \u006eight`), nil), "", "", []string{"t1", "f", `{"q":1,} a \u006eight`, `{"q":1,} a night`}},
		{
			"what an answer gives back of its request", responses.request(`{"model":"chat","instructions":"be kind","input":"hello"}`), "application/json",
			`{"id":"r1","object":"response","status":"completed","model":"m","instructions":"be kind","output":[{"id":"m1","type":"message","role":"assistant","content":[{"type":"output_text","text":"hi","annotations":[]}]}]}`,
			[]string{"hi"},
		},
		{"what a stream says again", responses.streaming(), sse, responses.frame(t, held), []string{"one text"}},
		{
			"something else at the end of a stream", responses.streaming(), sse,
			strings.ReplaceAll(responses.frame(t, held), "one text", "another text"),
			[]string{"one text", "another text"},
		},
	} {
		t.Run(c.name, func(t *testing.T) {
			acc := new(modelcalltest.Accounts)
			c.r.Options.Accounts = acc
			x := modelcalltest.New(t, c.r)
			p := newPolicy(t, "guard", closed, moderated(block, "asked"))
			resp := (*filter.Response)(nil)
			if c.answer == "" {
				resp = ask(t.Context(), x, p)
			} else {
				x.Answer(c.contentType, c.answer)
				resp = respond(t.Context(), x, p)
			}
			if resp != nil || len(acc.Moderated) != 1 || !slices.Equal(acc.Moderated[0], c.want) {
				t.Errorf("the response is %+v, and the provider gets %q, want %q", resp, acc.Moderated, c.want)
			}
		})
	}
}

// TestModerationOfStreams: the client reads a stream while it arrives unless the
// config says otherwise, so no provider is asked about it, and one that a provider
// would flag goes on as it is, with the decision skip. Under streaming: buffer there is
// one call about the whole text, in onResponse and so before anything is committed: the
// client gets nothing of a stream that the provider flags, and all of any other.
func TestModerationOfStreams(t *testing.T) {
	incremental := func(cfg *v1alpha1.AIGuardrailConfig) *v1alpha1.AIGuardrailConfig {
		cfg.Streaming = ptr(v1alpha1.GuardrailStreamingIncremental)
		return cfg
	}
	start := func(t *testing.T, s surface, flagged bool) (*modelcalltest.Exchange, *modelcalltest.Accounts) {
		t.Helper()
		acc := &modelcalltest.Accounts{Flagged: flagged}
		r := s.streaming()
		r.Options.Accounts = acc
		return modelcalltest.New(t, r), acc
	}
	for _, s := range surfaces() {
		events := s.stream([]string{"one ", "text"}, nil)
		body := s.frame(t, events)
		for _, c := range []struct {
			name string
			cfg  *v1alpha1.AIGuardrailConfig
		}{
			{"without streaming", moderated(block, "asked")},
			{"streaming incremental", incremental(moderated(block, "asked"))},
			{"beside a deny list", incremental(asking(detectors(block), "asked"))},
		} {
			t.Run(s.name+"/"+c.name, func(t *testing.T) {
				x, acc := start(t, s, true)
				f := flow(t.Context(), t, x, s, events, newPolicy(t, "guard", closed, c.cfg))
				if got := strings.Join(f.sent, ""); f.code != "" || got != body {
					t.Errorf("the client gets %q and the code %q, want the stream as it is", got, f.code)
				}
				if len(acc.Moderated) != 0 {
					t.Errorf("the provider is asked about %q, want never", acc.Moderated)
				}
				if got := detectorsOf(x); !slices.Equal(got, []string{"skip asked"}) {
					t.Errorf("the usage record names %q, want that asked is skipped", got)
				}
			})
		}
		for _, flagged := range []bool{false, true} {
			t.Run(s.name+"/streaming buffer/"+map[bool]string{false: "fine", true: "flagged"}[flagged], func(t *testing.T) {
				x, acc := start(t, s, flagged)
				x.Answer(s.media, body)
				acc.Block = func(context.Context) error {
					if held := x.Body(t); x.Replaced != nil || held != body { //nolint:contextcheck // the test reads what is held, whatever becomes of the call.
						t.Errorf("while the provider is asked the answer is %q, with %+v in its place, want it held", held, x.Replaced)
					}
					return nil
				}
				resp := respond(t.Context(), x, newPolicy(t, "guard", closed, buffered(moderated(block, "asked"))))
				if len(acc.Moderated) != 1 || !slices.Contains(acc.Moderated[0], "one text") {
					t.Errorf("the provider is asked about %q, want once, about the whole text", acc.Moderated)
				}
				switch got := x.Body(t); {
				case flagged && (resp == nil || resp.Status != http.StatusBadRequest || resp.Code != CodeBlocked || got != ""):
					t.Errorf("the client gets %+v and %q, want 400 RZ-AI-010 alone", resp, got)
				case !flagged && (resp != nil || got != body):
					t.Errorf("the client gets %+v and %q, want the stream as it is", resp, got)
				}
			})
		}
	}
}

// TestModerationSkips: an answer that the client gets event by event, and that so no
// moderation detector has read, is one decision skip, however many events it has and
// whatever the other detectors find in it. The usage record names the moderation
// detectors, sorted, and the metric counts it. The span and the debug log tell of what is
// found alone.
func TestModerationSkips(t *testing.T) {
	s := chatSurface()
	for _, c := range []struct {
		name string
		mode v1alpha1.FailureMode
		cfg  *v1alpha1.AIGuardrailConfig
		// record is what the usage record has, and found what the span and the log do.
		record []string
		found  string
	}{
		{"nothing but moderation", closed, moderated(block, "b", "a"), []string{"skip a b"}, ""},
		{"under failureMode open", open, moderated(flag, "a"), []string{"skip a"}, ""},
		{"beside a detector that blocks", closed, asking(detectors(block), "b", "a"), []string{"skip a b", "block words"}, "words"},
		{"beside one that flags", closed, asking(detectors(flag), "a"), []string{"skip a", "flag words"}, "words"},
		{"without moderation", closed, detectors(flag), []string{"flag words"}, "words"},
	} {
		t.Run(c.name, func(t *testing.T) {
			acc := &modelcalltest.Accounts{Flagged: true}
			r := s.streaming()
			r.Options.Accounts = acc
			x := modelcalltest.New(t, r)
			before := x.Budget.Reserved
			p := newPolicy(t, "guard", c.mode, c.cfg)
			flow(t.Context(), t, x, s, s.stream([]string{"a bird, ", "a nightjar", " and a nightjar"}, nil), p)
			if got := detectorsOf(x); !slices.Equal(got, c.record) {
				t.Errorf("the usage record names %q, want %q", got, c.record)
			}
			counts := map[string]uint64{}
			for _, d := range decisions(x) {
				counts["onChunk "+string(d.action)] = 1
				if d.policy != "guard" || d.phase != phase.OnChunk {
					t.Errorf("the decision %v is none of the Policy in onChunk", d)
				}
			}
			if !maps.Equal(p.counts, counts) {
				t.Errorf("the metric has %v, want %v", p.counts, counts)
			}
			if got := x.Annotations[catalog.AttrGuardrailDetectors].String(); c.found == "" && len(x.Annotations) != 0 || c.found != "" && got != c.found {
				t.Errorf("the span has %v, want the detectors %q", x.Annotations, c.found)
			}
			if got := p.logs.String(); strings.Contains(got, "skip") || (got == "") != (c.found == "") {
				t.Errorf("the log has %q, want the detectors %q", got, c.found)
			}
			if len(acc.Moderations) != 0 || len(p.failed) != 0 {
				t.Errorf("the provider is asked %d times and the failures are %+v, want none", len(acc.Moderations), p.failed)
			}
			if p.finish(t.Context(), x); p.state != nil || x.Budget.Reserved != before {
				t.Errorf("the Policy keeps %v and %d bytes", p.state, x.Budget.Reserved-before)
			}
		})
	}
}

// TestModerationSkipsNoWholeAnswer: an answer that the moderation detectors have read in
// onResponse is no decision skip: a document, a stream that the Node holds for another
// Policy, and one of the Semantic Cache. The events of the last two go out behind that.
func TestModerationSkipsNoWholeAnswer(t *testing.T) {
	s := chatSurface()
	stream := s.frame(t, s.stream([]string{"one ", "text"}, nil))
	for _, c := range []struct {
		name              string
		r                 modelcalltest.Request
		contentType, body string
		cached            bool
	}{
		{"a document", s.request(fill(s.ask, "fine")), "application/json", fill(s.answer, "one text"), false},
		{"a stream that is held", s.streaming(), s.media, stream, false},
		{"a stream of the Semantic Cache", s.streaming(), s.media, stream, true},
	} {
		t.Run(c.name, func(t *testing.T) {
			acc := new(modelcalltest.Accounts)
			c.r.Options.Accounts = acc
			x := modelcalltest.New(t, c.r)
			if c.cached {
				x.Call.Cached(usage.CacheHit, &modelcall.Hit{})
			}
			x.Answer(c.contentType, c.body)
			p := newPolicy(t, "guard", closed, asking(detectors(block), "asked"))
			if resp := respond(t.Context(), x, p); resp != nil {
				t.Fatalf("the response is %+v, want the answer to go on", resp)
			}
			if c.contentType == s.media {
				if out := x.Replay(t.Context(), t, p); strings.Join(out.Sent, "") != c.body {
					t.Errorf("the client gets %q, want %q", out.Sent, c.body)
				}
			}
			if len(acc.Moderations) != 1 || len(decisions(x)) != 0 || p.counts["onChunk skip"] != 0 {
				t.Errorf("the provider is asked %d times, with the decisions %v and the counts %v, want once and no decision", len(acc.Moderations), decisions(x), p.counts)
			}
		})
	}
}

// TestModerationWithoutText: there is nothing to ask about without a text, so no
// provider is called.
func TestModerationWithoutText(t *testing.T) {
	const image = `{"role":"user","content":[{"type":"image_url","image_url":{"url":"data:image/png;base64,aGk="}},{"type":"text","text":""}]}`
	cfg := moderated(block, "asked")
	cfg.Allow = []v1alpha1.GuardrailInput{media}
	acc := &modelcalltest.Accounts{Flagged: true}
	x := modelcalltest.New(t, openai(chat(image), acc))
	p := newPolicy(t, "guard", closed, cfg)
	if resp := ask(t.Context(), x, p); resp != nil {
		t.Errorf("the response is %+v, want the request to go on", resp)
	}
	x.Answer("application/json", `{"id":"c1","choices":[{"index":0,"message":{"role":"assistant","content":""},"finish_reason":"stop"}]}`)
	if resp := respond(t.Context(), x, p); resp != nil {
		t.Errorf("the response is %+v, want the answer to go on", resp)
	}
	if len(acc.Moderations) != 0 || len(x.Calls.Records()) != 1 {
		t.Errorf("the provider is asked %d times, want never", len(acc.Moderations))
	}
}

// TestModerationCalls: each detector asks its own provider for its own model, within
// its timeout, 2 seconds without one, in the order of the config.
func TestModerationCalls(t *testing.T) {
	cfg := detectors(flag)
	cfg.Detectors = []v1alpha1.GuardrailDetector{
		{Name: "first", Moderation: &v1alpha1.GuardrailModeration{Provider: "one", Model: "omni", Timeout: ptr(v1alpha1.Duration(500 * time.Millisecond))}},
		cfg.Detectors[0],
		{Name: "second", Moderation: &v1alpha1.GuardrailModeration{Provider: "two"}},
		{Name: "third", Moderation: &v1alpha1.GuardrailModeration{Provider: "one", Model: "text"}},
	}
	for _, ph := range []phase.Phase{phase.OnRequestBody, phase.OnResponse} {
		acc := &modelcalltest.Accounts{Flagged: true}
		_, x := through(t.Context(), t, ph, newPolicy(t, "guard", closed, cfg), acc)
		type call struct {
			provider, model string
			timeout         time.Duration
		}
		var got []call
		for _, m := range acc.Moderations {
			got = append(got, call{m.Provider, m.Model, m.Timeout})
		}
		want := []call{{"one", "omni", 500 * time.Millisecond}, {"two", "", 2 * time.Second}, {"one", "text", 2 * time.Second}}
		if !slices.Equal(got, want) {
			t.Errorf("%s: the calls are %+v, want %+v", ph, got, want)
		}
		if names := x.Annotations[catalog.AttrGuardrailDetectors].String(); names != "first,second,third" {
			t.Errorf("%s: the span names %q, want all three", ph, names)
		}
	}
}

// TestModerationVerdict: under block the first provider that flags the texts settles
// it, and under flag all are asked.
func TestModerationVerdict(t *testing.T) {
	for _, ph := range []phase.Phase{phase.OnRequestBody, phase.OnResponse} {
		for _, c := range []struct {
			action    v1alpha1.GuardrailAction
			asked     []string
			detectors string
		}{{block, []string{"a", "b"}, "b"}, {flag, []string{"a", "b", "c"}, "b,c"}} {
			acc := &providers{answers: map[string]spoken{"b": {flagged: true}, "c": {flagged: true}}}
			resp, x := through(t.Context(), t, ph, newPolicy(t, "guard", closed, moderated(c.action, "a", "b", "c")), acc)
			if blocked := resp != nil && resp.Status == http.StatusBadRequest && resp.Code == CodeBlocked; blocked != (c.action == block) || !blocked && resp != nil {
				t.Errorf("%s, %s: the response is %+v", ph, c.action, resp)
			}
			if !slices.Equal(acc.asked, c.asked) {
				t.Errorf("%s, %s: the providers %q are asked, want %q", ph, c.action, acc.asked, c.asked)
			}
			if got := decisions(x); !slices.Equal(got, decided(ph, c.action)) || x.Annotations[catalog.AttrGuardrailDetectors].String() != c.detectors {
				t.Errorf("%s, %s: the decisions are %v by %v, want one by %s", ph, c.action, got, x.Annotations[catalog.AttrGuardrailDetectors], c.detectors)
			}
			if got, want := detectorsOf(x), []string{string(c.action) + " " + strings.ReplaceAll(c.detectors, ",", " ")}; !slices.Equal(got, want) {
				t.Errorf("%s, %s: the usage record names %q, want %q", ph, c.action, got, want)
			}
		}
	}
}

// noAnswer returns the error of the Node for a call that why has left without an
// answer.
func noAnswer(why error) error { return errcode.Wrap(CodeUndecided, why) }

// TestModerationFails: a provider that is down, late, refuses or answers nonsense gives
// no answer, which failureMode decides about: closed ends the request with 503 and the
// answer with 502, and open lets both go on. A buffer budget without room keeps its own
// code under either.
func TestModerationFails(t *testing.T) {
	for _, c := range []struct {
		name string
		err  error
		code string
		// lapses says that failureMode open lets the message go on.
		lapses bool
	}{
		{"is down", noAnswer(errors.New("connection refused")), CodeUndecided, true},
		{"is late", noAnswer(context.DeadlineExceeded), CodeUndecided, true},
		{"refuses", noAnswer(errors.New("status 401")), CodeUndecided, true},
		{"answers nonsense", noAnswer(errors.New("invalid character '<'")), CodeUndecided, true},
		{"has no room for its answer", filter.ErrBudget, codeBudgetFull, false},
	} {
		for ph, status := range map[phase.Phase]int{phase.OnRequestBody: http.StatusServiceUnavailable, phase.OnResponse: http.StatusBadGateway} {
			for _, mode := range []v1alpha1.FailureMode{closed, open} {
				t.Run(c.name+"/"+ph.String()+"/"+string(mode), func(t *testing.T) {
					acc := &providers{answers: map[string]spoken{"a": {err: c.err}}}
					p := newPolicy(t, "guard", mode, moderated(block, "a"))
					resp, x := through(t.Context(), t, ph, p, acc)
					if goesOn := mode == open && c.lapses; goesOn != (resp == nil) || !goesOn && (resp.Status != status || resp.Code != c.code) {
						t.Errorf("the response is %+v, want %d %s but under open", resp, status, c.code)
					}
					if len(p.failed) != 1 || !errors.Is(p.failed[0].Err, c.err) || len(decisions(x)) != 0 {
						t.Errorf("the failures are %+v and the decisions %v, want one failure alone", p.failed, decisions(x))
					}
				})
			}
		}
	}
}

// TestModerationFailsBesideOthers: what one provider flags is decided whether or not
// another has no answer. Under open the others are asked all the same, and under
// closed the first failure ends it.
func TestModerationFailsBesideOthers(t *testing.T) {
	down := spoken{err: noAnswer(errors.New("connection refused"))}
	flags := spoken{flagged: true}
	for _, c := range []struct {
		name     string
		action   v1alpha1.GuardrailAction
		mode     v1alpha1.FailureMode
		a, b     spoken
		asked    int
		code     string
		decision bool
		failed   int
	}{
		{"open, a failure before a block", block, open, down, flags, 2, CodeBlocked, true, 0},
		{"open, a failure behind a block", block, open, flags, down, 1, CodeBlocked, true, 0},
		{"open, a failure before a flag", flag, open, down, flags, 2, "", true, 1},
		{"open, a failure behind a flag", flag, open, flags, down, 2, "", true, 1},
		{"open, two failures", block, open, down, down, 2, "", false, 1},
		{"closed, a failure before a block", block, closed, down, flags, 1, CodeUndecided, false, 1},
		{"closed, a failure behind a block", block, closed, flags, down, 1, CodeBlocked, true, 0},
		{"closed, a failure behind a flag", flag, closed, flags, down, 2, CodeUndecided, true, 1},
	} {
		for _, ph := range []phase.Phase{phase.OnRequestBody, phase.OnResponse} {
			t.Run(c.name+"/"+ph.String(), func(t *testing.T) {
				acc := &providers{answers: map[string]spoken{"a": c.a, "b": c.b}}
				p := newPolicy(t, "guard", c.mode, moderated(c.action, "a", "b"))
				resp, x := through(t.Context(), t, ph, p, acc)
				if got := (resp != nil); got != (c.code != "") || got && resp.Code != c.code {
					t.Errorf("the response is %+v, want %q", resp, c.code)
				}
				if len(acc.asked) != c.asked || len(p.failed) != c.failed {
					t.Errorf("the providers %q are asked and the failures are %+v, want %d and %d", acc.asked, p.failed, c.asked, c.failed)
				}
				var want []deed
				if c.decision {
					want = decided(ph, c.action)
				}
				if got := decisions(x); !slices.Equal(got, want) {
					t.Errorf("the decisions are %v, want %v", got, want)
				}
			})
		}
	}
}

// TestModerationOfAClientThatLeaves: a request that ends while a call runs is no
// failure of the Policy, under either failureMode, and nobody else is asked.
func TestModerationOfAClientThatLeaves(t *testing.T) {
	for _, ph := range []phase.Phase{phase.OnRequestBody, phase.OnResponse} {
		for _, mode := range []v1alpha1.FailureMode{closed, open} {
			ctx, cancel := context.WithCancel(t.Context())
			acc := &providers{answers: map[string]spoken{"a": {flagged: true, before: cancel}, "b": {flagged: true}}}
			p := newPolicy(t, "guard", mode, moderated(block, "a", "b"))
			_, x := through(ctx, t, ph, p, acc)
			if len(p.failed) != 1 || p.failed[0].Code != "" || !errors.Is(p.failed[0].Err, context.Canceled) || !outOfTime(p.failed[0].Err) {
				t.Errorf("%s, %s: the failures are %+v, want the end of the request without a code", ph, mode, p.failed)
			}
			if !slices.Equal(acc.asked, []string{"a"}) || len(decisions(x)) != 0 {
				t.Errorf("%s, %s: the providers %q are asked and the decisions are %v, want the first alone and none", ph, mode, acc.asked, decisions(x))
			}
		}
	}
}

// TestModerationMetrics: each call counts under its own detector, with its duration
// and the attempt as the usage record has it, and one that was not sent counts
// nothing.
func TestModerationMetrics(t *testing.T) {
	cost, err := price.ParseCost("0.25")
	if err != nil {
		t.Fatal(err)
	}
	attempt := func(provider string, s usage.Settlement, input int64) *usage.Attempt {
		return &usage.Attempt{Provider: provider, Settlement: s, Usage: ai.Usage{Input: input}, Currency: "USD", Cost: cost}
	}
	for _, consumer := range []*expr.Consumer{nil, {Name: "c", Tier: "gold", TierIndex: 1}} {
		p := newPolicy(t, "guard", open, asking(detectors(flag), "a", "b", "c", "d"))
		takes := func(d time.Duration) func() { return func() { p.clock.Advance(d) } }
		acc := &providers{answers: map[string]spoken{
			"a": {attempt: attempt("a", usage.SettlementReported, 7), before: takes(30 * time.Millisecond)},
			"b": {attempt: attempt("b", usage.SettlementInterrupted, 0), before: takes(2 * time.Second), err: noAnswer(context.DeadlineExceeded)},
			"c": {err: noAnswer(errors.New("no credential")), before: takes(time.Second)},
			"d": {attempt: attempt("d", usage.SettlementReported, 5), flagged: true},
		}}
		x := modelcalltest.New(t, modelcalltest.Request{Body: chat(user("a")), Options: modelcall.Options{Accounts: acc}})
		tier := "0"
		if consumer != nil {
			x.Ident, tier = &filter.Identity{Consumer: consumer}, "1"
		}
		if resp := ask(t.Context(), x, p); resp != nil {
			t.Fatalf("the response is %+v, want the request to go on", resp)
		}
		want := map[string]uint64{
			"a input": 7, "a duration": 30e6, "a settled": 1, "a cost " + tier: 250_000,
			"b duration": 2e9, "b interrupted": 1, "b cost " + tier: 250_000,
			"d input": 5, "d duration": 0, "d settled": 1, "d cost " + tier: 250_000,
			"onRequestBody flag": 1,
		}
		for name, n := range want {
			if got, ok := p.counts[name]; !ok || got != n {
				t.Errorf("%s = %d, want %d", name, got, n)
			}
			delete(p.counts, name)
		}
		if len(p.counts) != 0 {
			t.Errorf("the Policy counts %v too", p.counts)
		}
		var records []string
		for _, r := range x.Calls.Records()[1:] {
			records = append(records, r.Attempts[0].Provider)
		}
		if !slices.Equal(records, []string{"a", "b", "d"}) || len(x.Usage) != 0 {
			t.Errorf("the usage records are those of %q, and the Policy adds %v itself, want each of the calls that were sent", records, x.Usage)
		}
	}
}
