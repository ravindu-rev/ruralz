// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package guardrail

import (
	"context"
	"fmt"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/ravindu-rev/ruralz/internal/ai/modelcall/modelcalltest"
	"github.com/ravindu-rev/ruralz/internal/ai/usage"
	"github.com/ravindu-rev/ruralz/internal/filter"
	"github.com/ravindu-rev/ruralz/internal/phase"
	"github.com/ravindu-rev/ruralz/pkg/config/v1alpha1"
)

// codeBudgetFull is what the executor gives for a buffer budget without room.
const codeBudgetFull = "RZ-RT-004"

// scarce has the budget of x refuse the reservations for which when returns true: i
// is the number of one, from 1 on, and n its size. It returns the number of the last.
func scarce(x *modelcalltest.Exchange, when func(i int, n int64) bool) *int {
	last := new(int)
	x.Budget.Full = func(n int64) bool {
		*last++
		return when(*last, n)
	}
	return last
}

// once returns when for scarce: the first reservation for which it is true.
func once(when func(i int, n int64) bool) func(i int, n int64) bool {
	done := false
	return func(i int, n int64) bool {
		if done || !when(i, n) {
			return false
		}
		done = true
		return true
	}
}

// at returns the stream of the Policy that runs on x, and nil without one.
func at(x *modelcalltest.Exchange) *stream {
	st, _ := x.State.(*stream)
	return st
}

// deltas returns a chunk of Chat Completions with a choice for each of the deltas.
func deltas(finish string, of ...string) string {
	choices := make([]string, len(of))
	for i, d := range of {
		choices[i] = `{"index":` + strconv.Itoa(i) + `,"delta":` + d + `,"finish_reason":` + finish + `}`
	}
	return `{"id":"c1","object":"chat.completion.chunk","created":1,"model":"m","choices":[` + strings.Join(choices, ",") + `]}`
}

// says returns a delta with the text, and passes one with a piece of the arguments of
// the one tool call, which the first of them opens.
func says(text string) string { return `{"content":` + quote(text) + `}` }

func passes(first bool, args string) string {
	if first {
		return `{"tool_calls":[{"index":0,"id":"t1","type":"function","function":{"name":"f","arguments":` + quote(args) + `}}]}`
	}
	return `{"tool_calls":[{"index":0,"function":{"arguments":` + quote(args) + `}}]}`
}

// done returns the events that end a stream of Chat Completions with n choices.
func done(n int) []string {
	return []string{deltas(`"stop"`, slices.Repeat([]string{`{}`}, n)...), "[DONE]"}
}

// chatSurface returns the surface of the OpenAI Chat Completions, and geminiSurface that
// of generateContent.
func chatSurface() surface { return named("Chat Completions") }

func geminiSurface() surface { return named("generateContent") }

// named returns the surface with the name.
func named(name string) surface {
	all := surfaces()
	return all[slices.IndexFunc(all, func(s surface) bool { return s.name == name })]
}

// parts returns an event of generateContent with the parts, and says that it is the
// last one.
func parts(last bool, of ...string) string {
	end := ""
	if last {
		end = `,"finishReason":"STOP"`
	}
	return `{"candidates":[{"content":{"role":"model","parts":[` + strings.Join(of, ",") + `]},"index":0` + end + `}],"modelVersion":"m"}`
}

// TestStreamBlockWins: what a detector has found is decided, whatever keeps the
// Policy from the rest of the same event, so no failureMode lets the event go on.
func TestStreamBlockWins(t *testing.T) {
	const call = `{"functionCall":{"name":"f","args":{"q":"a nightjar"}}}`
	for _, c := range []struct {
		name string
		s    surface
		// events are those of the stream, the last one with the match, and full says
		// what the budget has no room for.
		events []string
		full   func(x *modelcalltest.Exchange) func(i int, n int64) bool
	}{
		{"a later text is not read", chatSurface(), []string{deltas("null", says("a nightjar"), says("b"))}, behind},
		{"a later text cannot be read", chatSurface(), []string{deltas("null", says("a nightjar"), passes(true, `{"q":"\n"}`))}, behind},
		{"a later whole text is not read", geminiSurface(), []string{parts(false, `{"text":"a nightjar"}`, call)}, behind},
		{"a later text behind a whole one", geminiSurface(), []string{parts(false, call, `{"text":"a"}`)}, behind},
		{
			"the text waits, and the next one is not read", chatSurface(),
			[]string{deltas("null", says("a night"), says("")), deltas("null", says("jar"), says("b"))},
			behind,
		},
		{
			"the same text is not read the other way", chatSurface(),
			[]string{deltas("null", passes(true, `{"a":1,} nightjar \u0061`))},
			second,
		},
	} {
		for _, mode := range []v1alpha1.FailureMode{closed, open} {
			t.Run(c.name+"/"+string(mode), func(t *testing.T) {
				p := newPolicy(t, "guard", mode, detectors(block))
				x := modelcalltest.New(t, c.s.streaming())
				failed := false
				full := c.full(x)
				scarce(x, func(i int, n int64) bool {
					no := full(i, n)
					failed = failed || no
					return no
				})
				f := flow(t.Context(), t, x, c.s, c.events, p)
				if f.code != CodeBlocked || f.sent[len(f.sent)-1] != "" || strings.Contains(strings.Join(f.sent, ""), "jar") {
					t.Errorf("the client gets %q and the code %q, want nothing of the event and %s", f.sent, f.code, CodeBlocked)
				}
				if got := x.Call.Guardrails(); !slices.Equal(got, decided(phase.OnChunk, block)) || p.counts["onChunk block"] != 1 {
					t.Errorf("the decisions are %v and the counts %v, want one block", got, p.counts)
				}
				if len(p.failed) != 0 {
					t.Errorf("the Policy says %+v, want a decision", p.failed)
				}
				if c.name == "the same text is not read the other way" && !failed {
					t.Error("nothing has failed")
				}
			})
		}
	}
}

// behind returns when for scarce: every reservation behind the first finding of the
// stream.
func behind(x *modelcalltest.Exchange) func(i int, n int64) bool {
	return func(int, int64) bool { st := at(x); return st != nil && st.v.n > 0 }
}

// second returns when for scarce: the first reservation behind that of the storage
// for what a JSON text reads as, which is the one of the detectors that read a text
// the other way.
func second(x *modelcalltest.Exchange) func(i int, n int64) bool {
	return once(func(int, int64) bool { st := at(x); return st != nil && cap(st.view.buffer) > 0 })
}

// TestStreamBlocksBehindAFailure: under failureMode open a text that the Policy
// cannot look through goes on alone, so a match in another one of the same event, or
// of the next one, still ends the stream.
func TestStreamBlocksBehindAFailure(t *testing.T) {
	// The budget has no room for the detectors of the first text.
	first := func(x *modelcalltest.Exchange) func(int, int64) bool {
		return once(func(_ int, n int64) bool { return at(x) != nil && n == at(x).flt.set.Cost(0) })
	}
	for _, c := range []struct {
		name   string
		s      surface
		events []string
		sent   int
	}{
		{"in the same event", chatSurface(), []string{deltas("null", says("a bird"), says("a nightjar"))}, 1},
		{"in the same event, whole", geminiSurface(), []string{parts(false, `{"text":"a bird"}`, `{"functionCall":{"name":"f","args":{"q":"a nightjar"}}}`)}, 1},
		{"in the next event", chatSurface(), []string{deltas("null", says("a bird")), deltas("null", says("a nightjar"))}, 2},
		{"in the same text", chatSurface(), []string{deltas("null", says("a night")), deltas("null", says("a nightjar"))}, 2},
	} {
		p := newPolicy(t, "guard", open, detectors(block))
		x := modelcalltest.New(t, c.s.streaming())
		last := scarce(x, first(x))
		f := flow(t.Context(), t, x, c.s, c.events, p)
		if *last < 2 || f.code != CodeBlocked || len(f.sent) != c.sent || f.sent[c.sent-1] != "" {
			t.Errorf("%s: the client gets %q and the code %q, want no event with the match and %s", c.name, f.sent, f.code, CodeBlocked)
		}
		if got := x.Call.Guardrails(); !slices.Equal(got, decided(phase.OnChunk, block)) {
			t.Errorf("%s: the decisions are %v, want a block", c.name, got)
		}
	}
}

// waits reports whether something waits of the first run that the event at hand has a
// piece of, from the events before.
func waits(st *stream) bool { return len(st.touched) > 0 && len(st.touched[0].was.rest) > 0 }

// TestStreamOpenRedacts: under failureMode open a match that is found goes, whatever
// happens to another text of the event, and only what the Policy cannot look through
// or cannot replace goes on as it is.
func TestStreamOpenRedacts(t *testing.T) {
	const word = "a nightjar b"
	marked := "a " + mark + " b"
	first := func(when func(x *modelcalltest.Exchange, n int64) bool) func(x *modelcalltest.Exchange) func(int, int64) bool {
		return func(x *modelcalltest.Exchange) func(int, int64) bool {
			return once(func(_ int, n int64) bool { return at(x) != nil && when(x, n) })
		}
	}
	later := first(func(x *modelcalltest.Exchange, _ int64) bool { return len(at(x).touched) == 2 })
	found := first(func(x *modelcalltest.Exchange, _ int64) bool { return at(x).v.n > 0 })
	waiting := first(func(x *modelcalltest.Exchange, _ int64) bool { return at(x).v.n > 0 && waits(at(x)) })
	// The end of the second text waits, so the detectors are through with the event.
	changing := first(func(x *modelcalltest.Exchange, _ int64) bool {
		runs := at(x).touched
		return len(runs) == 2 && len(runs[1].now.rest) > 0
	})
	for _, c := range []struct {
		name   string
		s      surface
		events []string
		full   func(x *modelcalltest.Exchange) func(i int, n int64) bool
		// runs is what the client reads, code what the stream ends with, and actions
		// are the decisions. failed is the error.type of the failure.
		runs    []string
		code    string
		actions []v1alpha1.GuardrailAction
	}{
		{
			"a later text is not read", chatSurface(), append([]string{deltas("null", says(word), says("a bird"))}, done(2)...),
			later,
			[]string{marked, "a bird"},
			"",
			[]v1alpha1.GuardrailAction{redact},
		},
		{
			"a text with a match is not read", chatSurface(), append([]string{deltas("null", says(word), says(word))}, done(2)...),
			later,
			[]string{marked, word},
			"",
			[]v1alpha1.GuardrailAction{redact},
		},
		{
			"a match is not replaced", chatSurface(), append([]string{deltas("null", says(word), says(word))}, done(2)...),
			found,
			[]string{word, marked},
			"",
			[]v1alpha1.GuardrailAction{redact, flag},
		},
		{
			"a match in the arguments is not replaced", chatSurface(), append([]string{deltas("null", passes(true, `{"q":"a nightjar"}`))}, done(1)...),
			found,
			[]string{`{"q":"a nightjar"}`},
			"",
			[]v1alpha1.GuardrailAction{flag},
		},
		{
			// What may still become a match goes on too, and the match of a pattern that has
			// begun there is not found.
			"the end of the text cannot wait", chatSurface(), append([]string{deltas("null", says(word+" 4111 1111")), deltas("null", says(" 1111 1111 c"))}, done(1)...),
			found,
			[]string{marked + " 4111 1111 1111 1111 c"},
			"",
			[]v1alpha1.GuardrailAction{redact},
		},
		{
			"the end of the arguments cannot wait", chatSurface(), append([]string{deltas("null", passes(true, `{"q":"a nightjar b night`)), deltas("null", passes(false, `jar"}`))}, done(1)...),
			found,
			[]string{`{"q":"` + marked + ` nightjar"}`},
			"",
			[]v1alpha1.GuardrailAction{redact},
		},
		{
			// It has a match in the one way and another in the other.
			"the arguments are not read the other way", chatSurface(), append([]string{deltas("null", passes(true, `{"a":1,} nightjar \u006eightjar x`))}, done(1)...),
			second,
			[]string{`{"a":1,} ` + mark + ` \u006eightjar x`},
			"",
			[]v1alpha1.GuardrailAction{redact},
		},
		{
			// What has gone out is not matched with what comes behind it.
			"the event cannot be changed", chatSurface(), append([]string{deltas("null", says(word), says("a night")), deltas("null", says(word), says("jar"))}, done(2)...),
			changing,
			[]string{word + marked, "a nightjar"},
			"",
			[]v1alpha1.GuardrailAction{flag, redact},
		},
		{
			// It is certain with the first event, and waits since a longer phrase may begin in
			// front of it.
			"a match that waits goes out as it is", chatSurface(), append([]string{deltas("null", says("the nightjar si")), deltas("null", says("lent"+strings.Repeat(" c", 200)))}, done(1)...),
			waiting,
			[]string{"the nightjar silent" + strings.Repeat(" c", 200)},
			"",
			[]v1alpha1.GuardrailAction{redact, flag},
		},
		{
			// The match has gone out as a marker, and what may have made it longer has not.
			"what comes behind a match goes out as it is", chatSurface(), append([]string{deltas("null", says("a 4111 1111 1111 1 ")), deltas("null", says("2 b"+strings.Repeat(" c", 200)))}, done(1)...),
			waiting,
			[]string{"a " + mark + " 2 b" + strings.Repeat(" c", 200)},
			"",
			[]v1alpha1.GuardrailAction{redact},
		},
		{
			"a whole text is not read", geminiSurface(),
			[]string{parts(true, `{"text":"`+word+`"}`, `{"functionCall":{"name":"f","args":{"q":"a bird"}}}`)},
			// That is the name of the function.
			first(func(x *modelcalltest.Exchange, n int64) bool {
				return at(x).v.marked && n == at(x).flt.set.Cost(len("f"))
			}),
			[]string{marked},
			"",
			[]v1alpha1.GuardrailAction{redact},
		},
		{
			// Its provider refuses it then with the marker in it, and would without what has
			// gone on.
			"a thinking cannot wait", named("Messages"), thinking(thoughts("a bird ", word), nil, nil),
			first(func(*modelcalltest.Exchange, int64) bool { return true }),
			[]string{"a bird " + marked},
			"",
			[]v1alpha1.GuardrailAction{redact},
		},
		{
			"a piece of a thinking that is emptied cannot be taken out", named("Messages"), thinking(thoughts(word, " and more"), nil, nil),
			first(func(x *modelcalltest.Exchange, _ int64) bool {
				runs := at(x).touched
				return len(runs) == 1 && runs[0].was.fate == fateEmptied
			}),
			[]string{" and more"},
			"",
			[]v1alpha1.GuardrailAction{redact, flag},
		},
	} {
		t.Run(c.name, func(t *testing.T) {
			cfg := detectors(redact)
			cfg.Detectors = append(cfg.Detectors, v1alpha1.GuardrailDetector{Name: "song", DenyList: []string{"the nightjar sings"}})
			p := newPolicy(t, "guard", open, cfg)
			x := modelcalltest.New(t, c.s.streaming())
			scarce(x, c.full(x))
			f := flow(t.Context(), t, x, c.s, c.events, p)
			if f.code != c.code || !slices.Equal(f.runs, c.runs) {
				t.Errorf("the client reads %q and the code %q, want %q and %q", f.runs, f.code, c.runs, c.code)
			}
			var got []v1alpha1.GuardrailAction
			for _, g := range x.Call.Guardrails() {
				got = append(got, v1alpha1.GuardrailAction(g.Action))
			}
			if !slices.Equal(got, c.actions) {
				t.Errorf("the decisions are %v, want %v", got, c.actions)
			}
			if len(p.failed) != 1 || code(phase.OnChunk, p.failed[0]) != codeBudgetFull || !p.failed[0].Passed {
				t.Errorf("the Policy says %+v, want that it could not decide about one event", p.failed)
			}
		})
	}
}

// TestStreamEndsWhereTextWouldMiss: what the Policy holds back goes out in front of
// an event that it cannot look through. Where that cannot be, the stream ends under
// failureMode open too, since nobody would know that text is missing.
func TestStreamEndsWhereTextWouldMiss(t *testing.T) {
	events := append([]string{deltas("null", says("a night")), deltas("null", says("ingale"+strings.Repeat(" sings", 100)))}, done(1)...)
	for _, c := range []struct {
		mode v1alpha1.FailureMode
		sent int
	}{{closed, 1}, {open, 2}} {
		p := newPolicy(t, "guard", c.mode, detectors(redact))
		x := modelcalltest.New(t, chatSurface().streaming())
		before := x.Budget.Reserved
		// From the second event on the budget has no room.
		scarce(x, func(int, int64) bool { st := at(x); return st != nil && waits(st) })
		f := flow(t.Context(), t, x, chatSurface(), events, p)
		if f.code != codeBudgetFull || !slices.Equal(f.runs, []string{"a "}) || len(f.sent) != c.sent || c.sent == 2 && f.sent[1] != "" {
			t.Errorf("%s: the client gets %q, reads %q and the code %q, want nothing of the second event and %s", c.mode, f.sent, f.runs, f.code, codeBudgetFull)
		}
		if len(p.failed) != 1 || p.failed[0].Passed != (c.mode == open) {
			t.Errorf("%s: the Policy says %+v, want one failure, which has ended the stream itself: %v", c.mode, p.failed, c.mode == open)
		}
		if got := x.Call.Guardrails(); len(got) != 0 {
			t.Errorf("%s: the decisions are %v, want none", c.mode, got)
		}
		if p.finish(t.Context(), x); x.Budget.Reserved != before {
			t.Errorf("%s: %d bytes stay reserved, want %d", c.mode, x.Budget.Reserved, before)
		}
	}
}

// either returns text with every choice of the matches in it, all of them different,
// replaced or not.
func either(text string, matches ...string) []string {
	out := []string{text}
	for _, m := range matches {
		for _, s := range out {
			out = append(out, strings.Replace(s, m, mark, 1))
		}
	}
	return out
}

// emptied returns what a client may read of a signed text in the pieces with a match: under
// failureMode open every piece goes on that the Policy cannot look through or cannot take
// out, and nothing does where all goes well, which is the last.
func emptied(pieces ...string) []string {
	var out []string
	for some := range 1 << len(pieces) {
		text := ""
		for i, p := range pieces {
			if some>>i&1 == 1 {
				text += p
			}
		}
		out = append(out, either(text, secret)...)
	}
	return append(out, "")
}

// TestStreamEveryReservation has the budget refuse each reservation of a stream in
// turn, that one alone or all from there on. Whatever it is for, closed lets no match
// out, open loses no text, what is found is blocked or decided for what became of it,
// and everything that was reserved is given back.
func TestStreamEveryReservation(t *testing.T) {
	responses, messages := named("Responses"), named("Messages")
	long := strings.Repeat("so ", 1000)
	for _, c := range []struct {
		name   string
		s      surface
		events []string
		// runs and whole are what each text may read as.
		runs, whole [][]string
		// signed is what the first of them may read as under redact, where its provider has
		// signed it.
		signed []string
		// limit is limits.maxChunkBytes, where it is not the default.
		limit int64
	}{
		{
			"several texts at once", chatSurface(),
			append([]string{
				deltas("null", says("a night"), says("b nightjar 4111 1111 11"), passes(true, `{"q":"\u006eight`)),
				deltas("null", says("jar b"), says("11 1111, c"), passes(false, `jar \u00e9 `)),
				deltas("null", says(" and so on"), says(" d nightj"), passes(false, `4111-1111-1111-1111"}`)),
			}, done(3)...),
			[][]string{either("a nightjar b and so on", "nightjar"), either("b nightjar 4111 1111 1111 1111, c d nightj", "nightjar", card), either(`{"q":"\u006eightjar \u00e9 4111-1111-1111-1111"}`, `\u006eightjar`, "4111-1111-1111-1111")},
			nil, nil, 0,
		},
		{
			"arguments that are no JSON", chatSurface(),
			append([]string{
				deltas("null", passes(true, `{"a":1,} night`)), deltas("null", passes(false, `jar \u006eight`)),
				deltas("null", passes(false, `jar 4111 1111 1111 111`)), deltas("null", passes(false, `1, x`)),
			}, done(1)...),
			[][]string{either(`{"a":1,} nightjar \u006eightjar 4111 1111 1111 1111, x`, secret, `\u006eightjar`, card)},
			nil, nil, 0,
		},
		{
			"texts that come whole", geminiSurface(),
			[]string{
				parts(false, `{"text":"a night"}`), parts(false, `{"text":"jar b"}`, `{"functionCall":{"name":"f","args":{"q":"a nightjar"}}}`),
				parts(true, `{"functionCall":{"name":"g","args":{"q":"\u006eightjar"}}}`),
			},
			[][]string{either("a nightjar b", "nightjar")},
			[][]string{{"f"}, {"q"}, either("a nightjar", "nightjar"), {"g"}, {"q"}, {secret, mark}},
			nil, 0,
		},
		{
			"texts that come again", responses, responses.stream([]string{"a night", "jar b"}, []string{`{"q":"night`, `jar"}`}),
			[][]string{either("a nightjar b", "nightjar"), either(`{"q":"nightjar"}`, "nightjar")},
			nil, nil, 0,
		},
		{
			"a signed thinking", messages, thinking(thoughts("a night", "jar b", " and so on"), []string{"a night", "jar"}, nil),
			[][]string{either("a nightjar b and so on", "nightjar"), either("a nightjar", "nightjar")},
			nil, emptied("a night", "jar b", " and so on"), 0,
		},
		{
			// Of which 2 KiB may wait.
			"a long one with a match behind what waits", messages, thinking(thoughts(append(cuts(long, 500), "a night", "jar b")...), nil, nil),
			[][]string{either(long+"a nightjar b", "nightjar")},
			nil, nil, 8 << 10,
		},
	} {
		for _, action := range []v1alpha1.GuardrailAction{block, redact, flag} {
			for _, mode := range []v1alpha1.FailureMode{closed, open} {
				for _, always := range []bool{false, true} {
					t.Run(fmt.Sprintf("%s/%s/%s/from there on %v", c.name, action, mode, always), func(t *testing.T) {
						n, runs := 1, c.runs
						if action == redact && c.signed != nil {
							runs = slices.Concat([][]string{c.signed}, runs[1:])
						}
						r := c.s.streaming()
						if r.Options.Limits = modelcalltest.Limits(); c.limit > 0 {
							r.Options.Limits.Chunk = c.limit
						}
						for everyReservation(t, r, c.s, c.events, runs, c.whole, action, mode, n, always) && !t.Failed() {
							n++
						}
						if !t.Failed() && n < 3 {
							t.Errorf("the stream makes %d reservations, want more", n-1)
						}
					})
				}
			}
		}
	}
}

// everyReservation is TestStreamEveryReservation with the n-th one refused, for the
// request r. It reports whether there was one.
func everyReservation(t *testing.T, r modelcalltest.Request, s surface, events []string, runs, whole [][]string, action v1alpha1.GuardrailAction, mode v1alpha1.FailureMode, n int, always bool) bool {
	t.Helper()
	p := newPolicy(t, "guard", mode, detectors(action))
	x := modelcalltest.New(t, r)
	before := x.Budget.Reserved
	last := scarce(x, func(i int, _ int64) bool { return i == n || always && i > n })
	f := flow(t.Context(), t, x, s, events, p)
	refused := *last >= n
	fail := func(format string, args ...any) {
		t.Helper()
		t.Errorf("without the reservation %d: the client reads %q and %q with the code %q and the decisions %v: %s", n, f.runs, f.whole, f.code, x.Call.Guardrails(), fmt.Sprintf(format, args...))
	}

	// What the client reads is the text, each match of it as it was or replaced, and
	// up to where the stream has ended.
	reads := func(got []string, want [][]string) {
		t.Helper()
		if len(got) > len(want) || f.code == "" && len(got) != len(want) {
			fail("want %d texts", len(want))
			return
		}
		for i, text := range got {
			if !slices.ContainsFunc(want[i], func(w string) bool { return text == w || f.code != "" && strings.HasPrefix(w, text) }) {
				fail("the text %d is none of %q", i, want[i])
			}
			if mode == closed && action != flag && !strings.HasPrefix(want[i][len(want[i])-1], text) {
				fail("the text %d has a match", i)
			}
		}
	}
	reads(f.runs, runs)
	if whole != nil {
		reads(f.whole, whole)
	}

	st, _ := p.state.(*stream)
	found := st.v.n > 0
	actions := map[usage.GuardrailAction]bool{}
	for _, g := range x.Call.Guardrails() {
		actions[g.Action] = true
	}
	text := strings.Join(slices.Concat(f.runs, f.whole), "\n")
	switch {
	case found != (len(actions) > 0):
		fail("something was found: %v", found)
	case action == block && found != (f.code == CodeBlocked):
		fail("what is found has to end the stream")
	case action == redact && strings.Contains(text, mark) && !actions[usage.GuardrailRedact]:
		fail("want the decision for the marker")
	case action == flag && (actions[usage.GuardrailBlock] || actions[usage.GuardrailRedact]):
		fail("want no other action than flag")
	case mode == closed && refused && f.code != codeBudgetFull && f.code != CodeBlocked:
		fail("want the end of the stream")
	case mode == open && f.code != "" && f.code != CodeBlocked && action == flag:
		fail("want the stream to go on, since nothing is held")
	case !refused && f.code != "" && action != block:
		fail("want the stream to go on")
	}
	if action == redact && mode == open && f.code == "" && !refused {
		for i, r := range f.runs {
			if want := runs[i][len(runs[i])-1]; r != want {
				fail("the text %d still has a match", i)
			}
		}
	}
	if p.finish(t.Context(), x); x.Budget.Reserved != before {
		fail("%d bytes stay reserved", x.Budget.Reserved-before)
	}
	return refused
}

// TestWholeEveryReservation is TestStreamEveryReservation for a request and an
// answer. The buffer budget ends the request under either failureMode, and what was
// found by then is recorded.
func TestWholeEveryReservation(t *testing.T) {
	const args = `{"a":1,} nightjar \u006eightjar`
	const split = `{"role":"user","content":[{"type":"text","text":"a night"},{"type":"text","text":"jar b"}]}`
	ask1 := chat(user("a nightjar") + `,` + split + `,{"role":"assistant","tool_calls":[{"id":"t1","type":"function","function":{"name":"f","arguments":` + quote(args) + `}}]}`)
	const answered = `{"id":"c1","object":"chat.completion","created":1,"model":"m","choices":[{"index":0,"message":{"role":"assistant","content":"a nightjar","tool_calls":[{"id":"t1","type":"function","function":{"name":"f","arguments":@}}]},"finish_reason":"stop"}]}`
	for _, ph := range []phase.Phase{phase.OnRequestBody, phase.OnResponse} {
		for _, action := range []v1alpha1.GuardrailAction{block, redact, flag} {
			for _, mode := range []v1alpha1.FailureMode{closed, open} {
				t.Run(ph.String()+"/"+string(action)+"/"+string(mode), func(t *testing.T) {
					for n := 1; ; n++ {
						p := newPolicy(t, "guard", mode, detectors(action))
						x := modelcalltest.New(t, openai(ask1, nil))
						if ph == phase.OnResponse {
							x.Answer("application/json", strings.Replace(answered, "@", quote(args), 1))
						}
						// What reading the message takes stays reserved for the Policies behind.
						var err error
						if ph == phase.OnResponse {
							_, err = x.Call.Answer(t.Context(), x)
						} else {
							_, err = x.Call.Request(t.Context(), x)
						}
						if err != nil {
							t.Fatal(err)
						}
						before := x.Budget.Reserved
						last := scarce(x, func(i int, _ int64) bool { return i >= n })
						resp := respondOrAsk(t.Context(), t, ph, x, p)
						actions := x.Call.Guardrails()
						if *last < n {
							// Nothing is refused, and all of it is found.
							if (action == block) != (resp != nil) || !slices.Equal(actions, decided(ph, action)) || n < 3 {
								t.Errorf("%d reservations: the response is %+v and the decisions are %v", n-1, resp, actions)
							}
							return
						}
						if resp == nil || resp.Code != codeBudgetFull && (resp.Code != CodeBlocked || action != block) {
							t.Fatalf("without the reservations from %d on: the response is %+v, want %s", n, resp, codeBudgetFull)
						}
						want := []usage.Guardrail(nil)
						switch {
						case action == block && resp.Code == CodeBlocked, action == redact && len(actions) > 0:
							want = decided(ph, block)
						case action == flag && len(actions) > 0:
							want = decided(ph, flag)
						}
						if !slices.Equal(actions, want) {
							t.Errorf("without the reservations from %d on: the decisions are %v, want %v", n, actions, want)
						}
						if x.Budget.Reserved != before {
							t.Errorf("without the reservations from %d on: %d bytes stay reserved", n, x.Budget.Reserved-before)
						}
					}
				})
			}
		}
	}
}

// respondOrAsk takes x through the Phase of the Policy.
func respondOrAsk(ctx context.Context, t *testing.T, ph phase.Phase, x *modelcalltest.Exchange, p *policy) *filter.Response {
	t.Helper()
	if ph == phase.OnResponse {
		return respond(ctx, x, p)
	}
	return ask(ctx, x, p)
}

// TestWholeFoundIsRecorded: what a detector has found in a request or an answer is
// recorded where a later text, or the replacement itself, fails.
func TestWholeFoundIsRecorded(t *testing.T) {
	// More places than the bound of the arguments has room for.
	many := `{"q":"` + strings.Repeat("a-", 3000) + `"}`
	cfg := func(action v1alpha1.GuardrailAction) *v1alpha1.AIGuardrailConfig {
		cfg := detectors(action)
		cfg.Detectors = append(cfg.Detectors, v1alpha1.GuardrailDetector{Name: "many", Pattern: `a`})
		return cfg
	}
	const answered = `{"id":"c1","object":"chat.completion","created":1,"model":"m","choices":[{"index":0,"message":{"role":"assistant","content":"x nightjar y","tool_calls":[{"id":"t1","type":"function","function":{"name":"f","arguments":@}}]},"finish_reason":"stop"}]}`
	asked := chat(user("x nightjar y") + `,{"role":"assistant","tool_calls":[{"id":"t1","type":"function","function":{"name":"f","arguments":@}}]}`)
	for _, c := range []struct {
		ph     phase.Phase
		body   string
		status int
	}{{phase.OnRequestBody, asked, http.StatusServiceUnavailable}, {phase.OnResponse, answered, http.StatusBadGateway}} {
		body := strings.Replace(c.body, "@", quote(many), 1)
		for _, mode := range []v1alpha1.FailureMode{closed, open} {
			t.Run(c.ph.String()+"/"+string(mode), func(t *testing.T) {
				p := newPolicy(t, "guard", mode, cfg(redact))
				x := modelcalltest.New(t, openai(chat(user("hi")), nil))
				if c.ph == phase.OnResponse {
					x.Answer("application/json", body)
				} else {
					x = modelcalltest.New(t, openai(body, nil))
				}
				resp := respondOrAsk(t.Context(), t, c.ph, x, p)
				if len(p.failed) != 1 || p.failed[0].Code != CodeUndecided {
					t.Fatalf("the Policy says %+v, want RZ-AI-014 for the redaction", p.failed)
				}
				got := x.Call.Guardrails()
				if mode == closed {
					if resp == nil || resp.Status != c.status || resp.Code != CodeUndecided {
						t.Errorf("the response is %+v, want %d RZ-AI-014", resp, c.status)
					}
					if !slices.Equal(got, decided(c.ph, block)) {
						t.Errorf("the decisions are %v, want a block", got)
					}
					return
				}
				// The other text has its marker all the same.
				if want := strings.Replace(body, secret, mark, 1); resp != nil || x.Body(t) != want {
					t.Errorf("the response is %+v and the body %.200q, want %.200q", resp, x.Body(t), want)
				}
				if want := slices.Concat(decided(c.ph, redact), decided(c.ph, flag)); !slices.Equal(got, want) {
					t.Errorf("the decisions are %v, want %v", got, want)
				}
			})
		}
	}
}
