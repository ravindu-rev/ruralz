// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package guardrail

import (
	"context"
	"errors"
	"runtime"
	"strconv"
	"strings"
	"testing"

	"github.com/ravindu-rev/ruralz/internal/ai/modelcall"
	"github.com/ravindu-rev/ruralz/internal/ai/modelcall/modelcalltest"
	"github.com/ravindu-rev/ruralz/internal/ai/usage"
	"github.com/ravindu-rev/ruralz/internal/filter"
	"github.com/ravindu-rev/ruralz/internal/phase"
	"github.com/ravindu-rev/ruralz/internal/testkit/allocs"
	"github.com/ravindu-rev/ruralz/pkg/config/v1alpha1"
)

// load is a message that takes a Policy much memory for its length.
type load struct {
	name string
	cfg  *v1alpha1.AIGuardrailConfig
	// The message is one of the API s: the request ask, or answer, which the Node holds,
	// a document or with stream the bytes of a stream, or the payloads of the events of a
	// stream that passes by.
	s           surface
	ask, answer string
	stream      bool
	events      []string
}

// asked returns what goes through the Policy in the Exchange that take needs.
func (l load) asked() modelcalltest.Request {
	switch {
	case l.ask != "":
		return l.s.request(l.ask)
	case l.answer != "" && !l.stream:
		return l.s.request(chat(user("a")))
	default:
		return l.s.streaming()
	}
}

// take takes the message through f. ready runs once all is there but what f makes.
func (l load) take(ctx context.Context, t *testing.T, f filter.Filter, acc modelcall.Accounts, ready func(x *modelcalltest.Exchange)) (*modelcalltest.Exchange, error) {
	t.Helper()
	r := l.asked()
	r.Options.Accounts = acc
	x := modelcalltest.New(t, r)
	ph := phase.OnRequestBody
	switch {
	case l.events != nil:
		body := l.s.frame(t, l.events)
		ready(x)
		if out := x.Stream(ctx, t, l.s.media, body, f); out.Undecided != nil {
			return x, out.Undecided.Err
		}
		return x, nil
	case l.answer != "":
		ph = phase.OnResponse
		x.Answer(map[bool]string{true: l.s.media, false: "application/json"}[l.stream], l.answer)
	}
	ready(x)
	return x, f.Handle(ctx, ph, x).Err
}

// each returns n times what of makes of the number.
func each(n int, of func(i int) string) []string {
	out := make([]string, n)
	for i := range out {
		out[i] = of(i)
	}
	return out
}

// pieces returns the text in n pieces of the same length, but for the last one.
func pieces(text string, n int) []string { return cuts(text, (len(text)+n-1)/n) }

// loads are messages of some 200 KiB: of long texts, of many, and of many matches, in
// texts and in the arguments of calls, which parsers read in one way or in two.
func loads(tb testing.TB) []load {
	tb.Helper()
	const n = 200 << 10
	fill := func(line string) string { return strings.Repeat(line, n/len(line)) }
	more := strings.Repeat("some more words. ", 12)
	long, matches := fill(more), fill("some words around the "+secret+" and more. ")
	touching := fill("a " + secret + card)
	args := func(text string) string { return `{"q":"` + text + `"}` }
	// The first byte in the arguments that JSON does not have.
	broken := func(text string) string { return `{"q":"\'` + text + `"}` }
	plain, escaped := fill("some words around the "+secret+" and more. "+more), `some words\naround the \"`+secret+`\" and more.\n`+more
	short := len(escaped)
	escaped = fill(escaped)

	calls := func(of ...string) string {
		for i, a := range of {
			of[i] = `{"id":"t` + strconv.Itoa(i) + `","type":"function","function":{"name":"f","arguments":` + quote(a) + `}}`
		}
		return chat(user("a") + `,{"role":"assistant","content":null,"tool_calls":[` + strings.Join(of, ",") + `]}`)
	}
	turns := func(texts ...string) string {
		for i, text := range texts {
			texts[i] = user(text)
		}
		return chat(strings.Join(texts, ","))
	}
	// split is a message with each of the texts in a part of its own.
	split := func(texts ...string) string {
		for i, text := range texts {
			texts[i] = `{"type":"text","text":` + quote(text) + `}`
		}
		return chat(`{"role":"user","content":[` + strings.Join(texts, ",") + `]}`)
	}
	said := func(content string) string {
		return `{"id":"c1","object":"chat.completion","created":1,"model":"m","choices":[{"index":0,"message":{"role":"assistant","content":` +
			quote(content) + `},"finish_reason":"stop"}]}`
	}
	s, gemini, messages, facade := chatSurface(), geminiSurface(), named("Messages"), named("the façade, Responses")
	// think is a stream with the text as a signed thinking in n pieces.
	think := func(text string, n int) []string {
		return thinking(thoughts(pieces(text, n)...), []string{"a " + secret}, nil)
	}
	// events returns events with a piece for each of so many choices, and their end.
	events := func(choices int, piece func(first bool) string) []string {
		out := each(4, func(i int) string {
			return deltas("null", each(choices, func(int) string { return piece(i == 0) })...)
		})
		return append(out, done(choices)...)
	}

	var out []load
	for _, action := range []v1alpha1.GuardrailAction{redact, block, flag} {
		add := func(name string, l load) {
			if l.name = string(action) + "/" + name; l.cfg == nil {
				l.cfg = detectors(action)
			}
			if l.answer != "" {
				l.cfg = buffered(l.cfg)
			}
			out = append(out, l)
		}
		for name, body := range map[string]string{
			"a long text":                  turns(long),
			"a text of matches":            turns(matches),
			"a text of matches that touch": turns(touching),
			"texts that get longer":        turns(each(40, func(i int) string { return matches[:200*(i+1)] })...),
			"many short texts":             turns(each(3000, func(int) string { return "a " + secret })...),
			"a long text in parts":         split(pieces(long, 50)...),
			"matches over parts":           split(pieces(matches, 500)...),
			"parts inside of matches":      split(pieces(strings.Repeat(secret, 1500), 4000)...),
			"long arguments":               calls(args(long)),
			"arguments of matches":         calls(args(plain)),
			"arguments with escapes":       calls(args(escaped)),
			"arguments read in two ways":   calls(broken(plain)),
			"escapes read in two ways":     calls(broken(escaped)),
			"arguments that get longer":    calls(each(40, func(i int) string { return broken(escaped[:short*(i/2+1)]) })...),
			"many arguments":               calls(each(2000, func(int) string { return broken("a " + secret) })...),
		} {
			add(name, load{s: s, ask: body})
		}
		add("an answer of matches", load{s: s, answer: said(matches)})
		for name, payloads := range map[string][]string{
			"text":                       chatStream(pieces(matches, 40), nil),
			"one event":                  chatStream([]string{matches}, nil),
			"arguments":                  chatStream(nil, pieces(args(escaped), 40)),
			"arguments read in two ways": chatStream(nil, pieces(broken(escaped), 40)),
		} {
			add("a held stream of "+name, load{s: s, stream: true, answer: s.frame(tb, payloads)})
		}
		for name, payloads := range map[string][]string{
			"text":                       chatStream(pieces(long, 20), nil),
			"matches":                    chatStream(pieces(matches, 20), nil),
			"matches in one event":       chatStream([]string{matches}, nil),
			"matches that touch":         chatStream(pieces(touching, 20), nil),
			"arguments":                  chatStream(nil, pieces(args(escaped), 20)),
			"arguments in one event":     chatStream(nil, []string{args(escaped)}),
			"arguments read in two ways": chatStream(nil, pieces(broken(escaped), 20)),
			"many texts":                 events(200, func(bool) string { return says("a " + secret[:4]) }),
			"many arguments in two ways": events(100, func(first bool) string { return passes(first, `{"q":"\'a `+secret[:4]) }),
			"many texts with a match": events(200, func(first bool) string {
				return says(map[bool]string{true: "a " + secret[:4], false: secret[4:]}[first])
			}),
			"texts that wait, and longer": chatStream(each(30, func(i int) string { return strings.Repeat("1 ", 8*i) }), nil),
		} {
			add("a stream of "+name, load{s: s, events: payloads})
		}
		for name, payloads := range map[string][]string{
			"a thinking":                         think(long, 20),
			"a thinking of matches":              think(matches, 20),
			"a thinking with a match at its end": think(long+secret, 20),
			"a thinking with escapes":            think(strings.ReplaceAll(long, ". ", "\".\n"), 20),
			"a thinking too long to wait":        think(long+long+secret, 40),
			"a thinking in one event":            think(long, 1),
		} {
			add("a stream of "+name, load{s: messages, events: payloads})
		}
		// What an answer repeats of its request is read past.
		add("an answer that repeats its request", load{s: facade, answer: repeating(matches, strings.ReplaceAll(facade.answer, "@", "a "+secret))[0]})
		for name, instructions := range map[string]string{"long instructions": long, "instructions of matches": matches} {
			payloads := repeating(instructions, facade.stream(pieces(matches, 20), pieces(args(escaped), 20))...)
			add("a stream that repeats "+name, load{s: facade, events: payloads})
			add("a held stream that repeats "+name, load{s: facade, stream: true, answer: facade.frame(tb, payloads)})
		}
		add("a held stream of a thinking", load{s: messages, stream: true, answer: messages.frame(tb, think(matches, 40))})
		add("thinking in blocks", load{s: messages, ask: `{"model":"chat","max_tokens":5,"messages":[{"role":"assistant","content":[` + strings.Join(each(40, func(i int) string {
			return `{"type":"thinking","thinking":` + quote(matches[:100*(i+1)]) + `,"signature":"c2ln"}`
		}), ",") + `]}]}`})
		add("a stream of texts that come whole", load{s: gemini, events: []string{
			parts(false, each(50, func(i int) string {
				return `{"functionCall":{"name":"f","args":{"q":` + quote(matches[:100*(i+1)]) + `}}}`
			})...),
			parts(true, `{"text":"a"}`),
		}})
		if action == redact {
			// A provider names no place of what it finds.
			continue
		}
		responses := named("Responses")
		for name, l := range map[string]load{
			"many texts":           {s: s, ask: turns(each(3000, func(int) string { return "a text" })...)},
			"a text in many parts": {s: s, ask: split(pieces(long, 3000)...)},
			"arguments":            {s: s, ask: calls(broken(escaped))},
			"many arguments":       {s: s, ask: calls(each(2000, func(int) string { return broken(`a \u0041`) })...)},
			"texts that are twice": {s: responses, stream: true, answer: responses.frame(tb, responses.stream(pieces(long, 40), pieces(args(escaped), 40)))},
		} {
			l.cfg = moderated(action, "asked")
			add("moderation of "+name, l)
		}
	}
	return out
}

// gauge is a Policy that compares the heap in use with what is reserved while it handles
// a message, and a modelcall.Accounts that does so while it reads the texts.
type gauge struct {
	*policy
	heap *allocs.Heap
}

// Handle implements filter.Filter.
func (g *gauge) Handle(ctx context.Context, ph phase.Phase, x filter.Exchange) filter.Result {
	o, c := x.(*modelcalltest.Exchange), x.Chunk()
	o.State, g.state, o.RouteMetricsV = g.state, o.State, &g.route
	defer func() { o.State, g.state = g.state, o.State }()
	var was []byte
	beside := int64(0)
	if c != nil {
		was, beside = c.Data(), o.Beside()
	}
	o.Budget.Reserved, o.Budget.Heap = o.Budget.Reserved+beside, g.heap
	r := g.Filter.Handle(ctx, ph, x)
	held := o.Budget.Reserved
	if c != nil && len(c.Data()) > 0 && (len(was) == 0 || &c.Data()[0] != &was[0]) {
		// The source of the stream has the new bytes.
		held += int64(cap(c.Data()))
	}
	g.heap.Measure(held)
	o.Budget.Reserved, o.Budget.Heap = o.Budget.Reserved-beside, nil
	return r
}

// Moderate implements modelcall.Accounts.
func (g *gauge) Moderate(_ context.Context, x filter.Exchange, m modelcall.Moderation) (bool, *usage.Attempt, error) {
	n := 0
	for range m.Texts {
		if n++; n%500 == 1 {
			g.heap.Measure(x.(*modelcalltest.Exchange).Budget.Reserved)
		}
	}
	return false, &usage.Attempt{Provider: m.Provider}, nil
}

// Embed implements modelcall.Accounts.
func (*gauge) Embed(context.Context, filter.Exchange, modelcall.Embedding) ([][]float32, *usage.Attempt, error) {
	return nil, nil, errors.New("a guardrail embeds nothing")
}

// rest returns how many bytes stay reserved once nobody needs the message of x or what
// that reads as.
func rest(t *testing.T, x *modelcalltest.Exchange) int64 {
	t.Helper()
	x.Calls.LetGo(x, false)
	x.Calls.LetGo(x, true)
	if err := x.Msg.SetBody(t.Context(), nil); err != nil {
		t.Fatal(err)
	}
	return x.Budget.Reserved
}

// idle is a Filter that does nothing.
type idle struct{}

// Handle implements filter.Filter.
func (idle) Handle(context.Context, phase.Phase, filter.Exchange) filter.Result { return filter.Next() }

// TestReservesFirst: whatever a Policy takes for a message is reserved before it is
// there: its detectors, what a text reads as, the list of its matches, the text with the
// markers and what waits of a stream. Everything goes back at the end.
func TestReservesFirst(t *testing.T) {
	if raceEnabled {
		t.Skip("small allocations take more under the race detector")
	}
	// ofAMessage is what a message takes that does not grow with it, such as the reader of an
	// answer.
	const ofAMessage = 5 << 9
	defer runtime.GOMAXPROCS(runtime.GOMAXPROCS(1))
	for _, l := range loads(t) {
		t.Run(l.name, func(t *testing.T) {
			g := &gauge{policy: newPolicy(t, "guard", closed, l.cfg)}
			x, err := l.take(t.Context(), t, g, g, func(x *modelcalltest.Exchange) {
				x.Budget.Reserved, g.heap = 0, allocs.Watch()
			})
			if err != nil {
				t.Fatalf("the Policy cannot decide: %v", err)
			}
			if g.heap.Over > ofAMessage {
				t.Errorf("the heap was %d bytes above what was reserved", g.heap.Over)
			}
			g.finish(t.Context(), x)
			without, err := l.take(t.Context(), t, idle{}, nil, func(x *modelcalltest.Exchange) { x.Budget.Reserved = 0 })
			if err != nil {
				t.Fatal(err)
			}
			if got, want := rest(t, x), rest(t, without); got != want {
				t.Errorf("%d bytes stay reserved, want %d", got, want)
			}
		})
	}
}

// TestReservesEachLook: the detectors look at a text in several parts as a whole and at each
// part by itself, and what they take is reserved for both looks, once for all texts.
func TestReservesEachLook(t *testing.T) {
	const parts = `{"role":"user","content":[{"type":"text","text":"a bird"},{"type":"text","text":"and more"}]}`
	for _, c := range []struct {
		name, messages string
		want           int
	}{
		{"two texts", user("a bird") + "," + user("and more"), 1},
		{"a text in two parts", parts, 2},
		{"several such texts", user("a bird") + "," + parts + "," + parts, 2},
	} {
		p := newPolicy(t, "guard", closed, detectors(block))
		x := modelcalltest.New(t, openai(chat(c.messages), nil))
		looks := 0
		x.Budget.Full = func(n int64) bool {
			if n == p.set.Cost(0) {
				looks++
			}
			return false
		}
		if resp := ask(t.Context(), x, p); resp != nil || looks != c.want {
			t.Errorf("%s: the response is %+v after %d reservations for the detectors, want %d", c.name, resp, looks, c.want)
		}
	}
}

// canceled returns the context of a request that has ended.
func canceled(t *testing.T) context.Context {
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	return ctx
}

// TestCanceledGivesBack: nothing stays reserved of a message whose request has ended.
func TestCanceledGivesBack(t *testing.T) {
	for _, l := range loads(t) {
		t.Run(l.name, func(t *testing.T) {
			p := newPolicy(t, "guard", closed, l.cfg)
			nothing := func(x *modelcalltest.Exchange) { x.Budget.Reserved = 0 }
			x, err := l.take(canceled(t), t, p, new(modelcalltest.Accounts), nothing)
			if len(p.moderators) == 0 && !errors.Is(err, context.Canceled) {
				t.Errorf("the error is %v, want that of the request", err)
			}
			p.finish(canceled(t), x)
			without, err := l.take(t.Context(), t, idle{}, nil, nothing)
			if err != nil {
				t.Fatal(err)
			}
			if got, want := rest(t, x), rest(t, without); got != want {
				t.Errorf("%d bytes stay reserved, want %d", got, want)
			}
		})
	}
}

// TestNotes: what the hashes of so many texts take is what is reserved for them.
func TestNotes(t *testing.T) {
	if raceEnabled {
		t.Skip("small allocations take more under the race detector")
	}
	for _, n := range []int{1, 8, 9, 100, 1000, 7000, 100_000} {
		held := allocs.Held(func() any {
			given := make(map[uint64]struct{}, n)
			for i := range n {
				given[uint64(i)*0x9e3779b97f4a7c15] = struct{}{}
			}
			return given
		})
		if want := notes(n); held > want+256 || want > 3*held+256 {
			t.Errorf("notes(%d) = %d, and they take %d", n, want, held)
		}
	}
}
