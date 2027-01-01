// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package guardrail

import (
	"context"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/ravindu-rev/ruralz/internal/ai/modelcall/modelcalltest"
	"github.com/ravindu-rev/ruralz/internal/filter"
	"github.com/ravindu-rev/ruralz/internal/phase"
	"github.com/ravindu-rev/ruralz/internal/telemetry/catalog"
	"github.com/ravindu-rev/ruralz/pkg/config/v1alpha1"
)

// cuts returns text in pieces of n bytes.
func cuts(text string, n int) []string {
	var out []string
	for len(text) > n {
		out, text = append(out, text[:n]), text[n:]
	}
	return append(out, text)
}

// TestStream: every action on a stream of each API, with a match in the text and
// one in the arguments of a tool call, in one piece, cut in two and cut everywhere.
func TestStream(t *testing.T) {
	const text, args = "a Nightjar b", `{"q":"x nightjar y"}`
	for _, s := range surfaces() {
		for _, c := range []struct {
			name       string
			text, args []string
		}{
			{"in one piece", []string{text}, []string{args}},
			{"cut in two", []string{"a Night", "jar b"}, []string{`{"q":"x nig`, `htjar y"}`}},
			{"cut everywhere", cuts(text, 1), cuts(args, 1)},
		} {
			for _, action := range []v1alpha1.GuardrailAction{block, redact, flag} {
				t.Run(s.name+"/"+c.name+"/"+string(action), func(t *testing.T) {
					p := newPolicy(t, "guard", closed, detectors(action))
					x := modelcalltest.New(t, s.streaming())
					f := flow(t.Context(), t, x, s, s.stream(c.text, c.args), p)
					want := redacted(s.read(t, x.Format(), s.frame(t, s.stream(c.text, c.args)), true))
					switch action {
					case block:
						// The event of the match has gone, with the text in front of it.
						before, _, _ := strings.Cut(text, "Nightjar")
						if read := strings.Join(f.runs, "|"); f.code != CodeBlocked || !strings.HasPrefix(before, read) {
							t.Errorf("the client reads %q and the code %q, want the text before the match and %s", f.runs, f.code, CodeBlocked)
						}
					case redact:
						if f.code != "" || !slices.Equal(f.runs, want.runs) || !slices.Equal(f.whole, want.whole) {
							t.Errorf("the client reads %q and %q with the code %q, want %q and %q", f.runs, f.whole, f.code, want.runs, want.whole)
						}
					default:
						if f.code != "" || strings.Join(f.sent, "") != s.frame(t, s.stream(c.text, c.args)) {
							t.Errorf("the client gets %q with the code %q, want what the provider sent", f.sent, f.code)
						}
					}
					if got, want := decisions(x), decided(phase.OnChunk, action); !slices.Equal(got, want) {
						t.Errorf("the decisions are %v, want %v", got, want)
					}
				})
			}
		}
	}
}

// TestStreamBlocksAfterContent: a match that is certain late ends a stream of which
// the client has a part. That part stays as the provider has sent it, up to where the
// match begins, and the event that completes the match goes nowhere.
func TestStreamBlocksAfterContent(t *testing.T) {
	text := []string{"The bird ", "is a night", "jar, and", " so on"}
	for _, s := range surfaces() {
		for name, events := range s.plain(text) {
			t.Run(name, func(t *testing.T) {
				p := newPolicy(t, "guard", closed, detectors(block))
				x := modelcalltest.New(t, s.streaming())
				f := flow(t.Context(), t, x, s, events, p)
				if f.code != CodeBlocked || !slices.Equal(f.runs, []string{"The bird is a "}) || f.sent[len(f.sent)-1] != "" {
					t.Errorf("the client gets %q, reads %q and the code %q, want all up to the match and %s", f.sent, f.runs, f.code, CodeBlocked)
				}
				// The events that nothing is held back of are those of the provider.
				if first := s.frame(t, s.plain(text[:1])[name]); !strings.HasPrefix(first, f.sent[0]) {
					t.Errorf("the first event is %q, want the one of the provider", f.sent[0])
				}
			})
		}
	}
}

// TestStreamSideBySide: texts that arrive at the same time, in the choices of an
// answer, in its blocks and in its tool calls, are texts of their own: what waits of
// one goes on with that one, and no match goes from one into another.
func TestStreamSideBySide(t *testing.T) {
	responses, messages, converse := named("Responses"), named("Messages"), named("Converse")
	blocks := slices.Concat(
		messages.stream(nil, nil)[:1],
		[]string{
			`{"type":"content_block_start","index":0,"content_block":{"type":"thinking","thinking":"","signature":""}}`,
			`{"type":"content_block_start","index":1,"content_block":{"type":"text","text":""}}`,
			`{"type":"content_block_delta","index":0,"delta":{"type":"thinking_delta","thinking":"a night"}}`,
			`{"type":"content_block_delta","index":1,"delta":{"type":"text_delta","text":"jar night"}}`,
			`{"type":"content_block_delta","index":0,"delta":{"type":"thinking_delta","thinking":"jar"}}`,
			`{"type":"content_block_stop","index":0}`,
			`{"type":"content_block_delta","index":1,"delta":{"type":"text_delta","text":"jar"}}`,
			`{"type":"content_block_stop","index":1}`,
		},
		messages.stream(nil, nil)[1:],
	)
	call := func(index int, first bool, args string) string {
		id := ""
		if first {
			id = `"id":"t` + strconv.Itoa(index) + `","type":"function",`
		}
		name := ""
		if first {
			name = `"name":"f",`
		}
		return `{"index":` + strconv.Itoa(index) + `,` + id + `"function":{` + name + `"arguments":` + quote(args) + `}}`
	}
	for _, c := range []struct {
		name   string
		s      surface
		events []string
		want   []string
	}{
		{
			"choices", chatSurface(),
			append([]string{
				deltas("null", says("a night"), says("jar 4111 1111 1111")), deltas("null", says("jar b night"), says(" 1111, night")), deltas("null", says("ingale"), says("jar")),
			}, done(2)...),
			[]string{"a " + mark + " b nightingale", "jar " + mark + ", " + mark},
		},
		{
			"the texts and the tool calls of a choice", chatSurface(),
			append([]string{
				deltas("null", `{"reasoning_content":"a night","content":"jar night","tool_calls":[`+call(0, true, `{"q":"night`)+`,`+call(1, true, `{"nightjar`)+`]}`),
				deltas("null", `{"reasoning_content":"jar","content":"","tool_calls":[`+call(1, false, `":1,"b":"jar `)+`]}`),
				deltas("null", `{"content":"jar","tool_calls":[`+call(0, false, `jar"}`)+`,`+call(1, false, `night"}`)+`]}`),
			}, done(1)...),
			[]string{"a " + mark, "jar " + mark, `{"q":"` + mark + `"}`, `{"` + mark + `":1,"b":"jar night"}`},
		},
		{
			"output items", responses, slices.Concat(
				responses.stream(nil, nil)[:1],
				[]string{
					`{"type":"response.output_text.delta","sequence_number":1,"item_id":"m1","output_index":0,"content_index":0,"delta":"a night"}`,
					`{"type":"response.output_text.delta","sequence_number":2,"item_id":"m2","output_index":1,"content_index":0,"delta":"jar night"}`,
					`{"type":"response.function_call_arguments.delta","sequence_number":3,"item_id":"f1","output_index":2,"delta":` + quote(`{"q":"night`) + `}`,
					`{"type":"response.output_text.delta","sequence_number":4,"item_id":"m1","output_index":0,"content_index":0,"delta":"jar"}`,
					`{"type":"response.output_text.delta","sequence_number":5,"item_id":"m2","output_index":1,"content_index":0,"delta":"s"}`,
					`{"type":"response.function_call_arguments.delta","sequence_number":6,"item_id":"f1","output_index":2,"delta":` + quote(`jar"}`) + `}`,
				},
				responses.stream(nil, nil)[1:],
			),
			[]string{"a " + mark, "jar nights", `{"q":"` + mark + `"}`},
		},
		{
			"the commands of a shell and what they write", responses, slices.Concat(
				responses.stream(nil, nil)[:1],
				[]string{
					`{"type":"response.shell_call_command.delta","sequence_number":1,"output_index":0,"command_index":0,"delta":"a night"}`,
					`{"type":"response.shell_call_command.delta","sequence_number":2,"output_index":0,"command_index":1,"delta":"jar night"}`,
					`{"type":"response.shell_call_command.done","sequence_number":3,"output_index":0,"command_index":1,"command":"jar night"}`,
					`{"type":"response.shell_call_command.delta","sequence_number":4,"output_index":0,"command_index":0,"delta":"jar"}`,
					`{"type":"response.shell_call_command.done","sequence_number":5,"output_index":0,"command_index":0,"command":"a nightjar"}`,
					`{"type":"response.shell_call_output_content.delta","sequence_number":6,"output_index":1,"command_index":0,"delta":{"stdout":"b night","stderr":"jar night"}}`,
					`{"type":"response.shell_call_output_content.delta","sequence_number":7,"output_index":1,"command_index":1,"delta":{"stdout":"jar b night"}}`,
					`{"type":"response.shell_call_output_content.done","sequence_number":8,"output_index":1,"command_index":1,"output":[{"stdout":"jar b night","stderr":""}]}`,
					`{"type":"response.shell_call_output_content.delta","sequence_number":9,"output_index":1,"command_index":0,"delta":{"stdout":"jar","stderr":"s"}}`,
					`{"type":"response.shell_call_output_content.done","sequence_number":10,"output_index":1,"command_index":0,"output":[{"stdout":"b nightjar","stderr":"jar nights"}]}`,
				},
				responses.stream(nil, nil)[1:],
			),
			[]string{"a " + mark, "jar night", "b " + mark, "jar nights", "jar b night"},
		},
		{"blocks", messages, blocks, []string{"", "jar " + mark}},
		{"blocks in chunks", named("InvokeModel"), blocks, []string{"", "jar " + mark}},
		{
			"blocks of Converse", converse, slices.Concat(
				converse.stream(nil, nil)[:1],
				[]string{
					`contentBlockDelta {"contentBlockIndex":0,"delta":{"text":"a night"}}`, `contentBlockDelta {"contentBlockIndex":1,"delta":{"text":"jar night"}}`,
					`contentBlockDelta {"contentBlockIndex":0,"delta":{"text":"jar"}}`, `contentBlockStop {"contentBlockIndex":0}`,
					`contentBlockDelta {"contentBlockIndex":1,"delta":{"text":"s"}}`, `contentBlockStop {"contentBlockIndex":1}`,
				},
				converse.stream(nil, nil)[1:],
			),
			[]string{"a " + mark, "jar nights"},
		},
	} {
		t.Run(c.name, func(t *testing.T) {
			p := newPolicy(t, "guard", closed, detectors(redact))
			x := modelcalltest.New(t, c.s.streaming())
			f := flow(t.Context(), t, x, c.s, c.events, p)
			slices.Sort(f.runs)
			if slices.Sort(c.want); f.code != "" || !slices.Equal(f.runs, c.want) {
				t.Errorf("the client reads %q and the code %q, want %q", f.runs, f.code, c.want)
			}
			if st := p.state.(*stream); len(st.runs) != 0 || len(st.spare) > maxSpare {
				t.Errorf("%d texts are open and %d kept behind the end, want none and at most %d", len(st.runs), len(st.spare), maxSpare)
			}
		})
	}
}

// TestStreamGivesOutWhatWaits: what waits at the end of a text is no match after all,
// and goes on in front of the event that ends the text, in every API: that of an
// answer, and that of a tool call whose arguments end where JSON does not.
func TestStreamGivesOutWhatWaits(t *testing.T) {
	for _, s := range surfaces() {
		events := s.stream([]string{"a ", "night"}, nil)
		switch {
		case s.calls:
			events = s.stream([]string{"a ", "night"}, []string{`{"q":1,} `, "night"})
		case s.pieced:
			events = s.stream([]string{"a ", "night"}, []string{"a ", "night"})
		}
		for _, action := range []v1alpha1.GuardrailAction{block, redact} {
			x := modelcalltest.New(t, s.streaming())
			f := flow(t.Context(), t, x, s, events, newPolicy(t, "guard", closed, detectors(action)))
			want := s.read(t, x.Format(), s.frame(t, events), true)
			if f.code != "" || !slices.Equal(f.runs, want.runs) || !slices.Equal(f.whole, want.whole) || len(decisions(x)) != 0 {
				t.Errorf("%s, %s: the client reads %q and %q with the code %q, want %q and %q", s.name, action, f.runs, f.whole, f.code, want.runs, want.whole)
			}
		}
	}
}

// TestStreamLongMatch: of a match that is longer than the window the start has gone on
// by the time it is certain. A block ends the stream all the same, a flag names the
// detector, and a redaction takes what still waits.
func TestStreamLongMatch(t *testing.T) {
	// What has gone on is all but the window, and the event at hand.
	const window, piece = 4 << 10, 500
	text := "a <" + strings.Repeat("b", 2*window) + "> c"
	least, most := len(text)-window-piece, len(text)-window
	cfg := func(action v1alpha1.GuardrailAction) *v1alpha1.AIGuardrailConfig {
		return &v1alpha1.AIGuardrailConfig{Action: &action, Detectors: []v1alpha1.GuardrailDetector{{Name: "long", Pattern: `<[^>]*>`}}}
	}
	for _, s := range surfaces() {
		for name, events := range s.plain(cuts(text, piece)) {
			for _, action := range []v1alpha1.GuardrailAction{block, redact, flag} {
				t.Run(name+"/"+string(action), func(t *testing.T) {
					p := newPolicy(t, "guard", closed, cfg(action))
					x := modelcalltest.New(t, s.streaming())
					f := flow(t.Context(), t, x, s, events, p)
					got, rest := "", ""
					if len(f.runs) == 1 {
						got = f.runs[0]
					}
					begun := strings.TrimRight(got, "b"+mark+" c>")
					switch action {
					case block:
						if f.code != CodeBlocked || begun != "a <" || len(got) < least || len(got) > most {
							t.Errorf("the client reads %d bytes and the code %q, want the start of the match alone and %s", len(got), f.code, CodeBlocked)
						}
					case redact:
						got, rest, _ = strings.Cut(got, mark)
						if f.code != "" || begun != "a <" || len(got) < least || len(got) > most || rest != " c" {
							t.Errorf("the client reads %d bytes and %q behind the marker with the code %q, want the start of the match and %q", len(got), rest, f.code, " c")
						}
					default:
						if f.code != "" || got != text {
							t.Errorf("the client reads %d bytes with the code %q, want all %d", len(got), f.code, len(text))
						}
					}
					if got := decisions(x); !slices.Equal(got, decided(phase.OnChunk, action)) {
						t.Errorf("the decisions are %v, want one %s", got, action)
					}

					// Held whole, it has no window.
					x = modelcalltest.New(t, s.streaming())
					x.Answer(s.media, s.frame(t, events))
					resp := respond(t.Context(), x, newPolicy(t, "guard", closed, buffered(cfg(action))))
					if action == redact && !slices.Equal(s.read(t, x.Format(), x.Body(t), true).runs, []string{"a " + mark + " c"}) || (resp != nil) != (action == block) {
						t.Errorf("the response to the stream that is held is %+v", resp)
					}
				})
			}
		}
	}
}

// TestStreamNames: the name of a tool that the model calls is a text that comes whole.
func TestStreamNames(t *testing.T) {
	for _, s := range surfaces() {
		if !s.calls {
			continue
		}
		var events []string
		for _, e := range s.stream([]string{"a"}, []string{`{}`}) {
			events = append(events, strings.ReplaceAll(e, `"name":"f"`, `"name":"my_nightjar"`))
		}
		for _, action := range []v1alpha1.GuardrailAction{block, redact} {
			x := modelcalltest.New(t, s.streaming())
			f := flow(t.Context(), t, x, s, events, newPolicy(t, "guard", closed, detectors(action)))
			if got := s.opened(t, strings.Join(f.sent, "")); strings.Contains(got, secret) || action == block && f.code != CodeBlocked || action == redact && (f.code != "" || !slices.Contains(f.whole, "my_"+mark)) {
				t.Errorf("%s, %s: the client reads %q and the code %q", s.name, action, f.whole, f.code)
			}
		}
	}
}

// TestStreamFlagsAndGoesOn: under flag the bytes of the stream are those of the
// provider, and once every detector has found something nobody looks at the rest, for
// which nothing stays reserved.
func TestStreamFlagsAndGoesOn(t *testing.T) {
	s := chatSurface()
	p := newPolicy(t, "guard", closed, detectors(flag))
	x := modelcalltest.New(t, s.streaming())
	before := x.Budget.Reserved
	events := s.stream([]string{"a nightjar, ", "a bird, ", card, ", and ", "a nightjar"}, nil)
	over := 0
	x.Budget.Full = func(int64) bool {
		// Nobody asks for room behind the event with both.
		st := at(x)
		if st != nil && st.v.n == 2 {
			over++
		}
		return false
	}
	f := flow(t.Context(), t, x, s, events, p)
	if got := strings.Join(f.sent, ""); f.code != "" || got != s.frame(t, events) {
		t.Errorf("the client gets %q with the code %q, want what the provider sent", got, f.code)
	}
	if st := p.state.(*stream); st.runs != nil || x.Budget.Reserved != before || over != 0 {
		t.Errorf("%d texts are open, %d bytes reserved and %d asked for behind the last finding, want none", len(st.runs), x.Budget.Reserved-before, over)
	}
	if got := decisions(x); !slices.Equal(got, decided(phase.OnChunk, flag)) || p.counts["onChunk flag"] != 1 {
		t.Errorf("the decisions are %v and the counts %v, want one", got, p.counts)
	}
	if got := x.Annotations[catalog.AttrGuardrailDetectors].String(); got != "words,card" {
		t.Errorf("the span names %q, want both detectors", got)
	}
}

// TestStreamOfTwoPolicies: the chain runs backward, so the guardrail of the Gateway
// reads what that of the Route lets go on, also in the event in which that gives out
// what it has held back, in every API.
func TestStreamOfTwoPolicies(t *testing.T) {
	phrase := func(action v1alpha1.GuardrailAction, text string) *v1alpha1.AIGuardrailConfig {
		return &v1alpha1.AIGuardrailConfig{Action: &action, Detectors: []v1alpha1.GuardrailDetector{{Name: "words", DenyList: []string{text}}}}
	}
	guard := func(policy string, action v1alpha1.GuardrailAction) deed {
		return deed{policy, phase.OnChunk, action}
	}
	for _, c := range []struct {
		name           string
		gateway, route *v1alpha1.AIGuardrailConfig
		text           []string
		code, want     string
		decisions      []deed
	}{
		{
			"what the first gives out at the end has a match for the second", phrase(redact, secret), phrase(redact, "nightjar sings"),
			[]string{"a ", "nightjar"},
			"", "a " + mark,
			[]deed{guard("gateway", redact)},
		},
		{
			"what the first gives out at the end is a part of one", phrase(redact, "a nightjar"), phrase(redact, "jar sings"),
			[]string{"a night", "jar"},
			"", mark,
			[]deed{guard("gateway", redact)},
		},
		{
			"what the first gives out at the end ends the stream", phrase(block, secret), phrase(redact, "nightjar sings"),
			[]string{"a ", "nightjar"},
			CodeBlocked, "a ",
			[]deed{guard("gateway", block)},
		},
		{
			"both redact", phrase(redact, "bird"), phrase(redact, secret),
			[]string{"a night", "jar is a b", "ird, yes"},
			"", "a " + mark + " is a " + mark + ", yes",
			[]deed{guard("route", redact), guard("gateway", redact)},
		},
		{
			"the first ends the stream while the second holds text", phrase(redact, "the nightingale"), phrase(block, "nightjar"),
			[]string{"so the nig", "htjar"},
			CodeBlocked, "so ",
			[]deed{guard("route", block)},
		},
		{
			"both flag", phrase(flag, "bird"), phrase(flag, secret),
			[]string{"a nightjar is a bird"},
			"", "a nightjar is a bird",
			[]deed{guard("route", flag), guard("gateway", flag)},
		},
	} {
		for _, s := range surfaces() {
			for name, events := range s.plain(c.text) {
				t.Run(c.name+"/"+name, func(t *testing.T) {
					x := modelcalltest.New(t, s.streaming())
					f := flow(t.Context(), t, x, s, events, newPolicy(t, "gateway", closed, c.gateway), newPolicy(t, "route", closed, c.route))
					if f.code != c.code || !slices.Equal(f.runs, []string{c.want}) {
						t.Errorf("the client reads %q and the code %q, want %q and %q", f.runs, f.code, c.want, c.code)
					}
					if got := decisions(x); !slices.Equal(got, c.decisions) {
						t.Errorf("the decisions are %v, want %v", got, c.decisions)
					}
				})
			}
		}
	}
}

// other is a Policy of onChunk that is no guardrail, such as a Plugin.
type other func(c filter.Chunk) error

// Handle implements filter.Filter.
func (f other) Handle(_ context.Context, _ phase.Phase, x filter.Exchange) filter.Result {
	if err := f(x.Chunk()); err != nil {
		panic(err)
	}
	return filter.Next()
}

// replacing returns a Policy that puts data in the place of the event n.
func replacing(n int, data string) other {
	at := 0
	return func(c filter.Chunk) error {
		at++
		if at-1 != n {
			return nil
		}
		return c.Replace([]byte(data))
	}
}

// TestStreamOfAnotherPolicy: the Policy reads an event as the Policy before it has left
// it. One that is none of the API it cannot decide about: closed ends the stream, and
// open lets the event go on, but where the Policy holds text that belongs in front.
func TestStreamOfAnotherPolicy(t *testing.T) {
	s := chatSurface()
	event := func(text string) string { return "data: " + chunkOf(says(text), "null") + "\n\n" }
	const broken = "data: {nightjar\n\n"
	for _, c := range []struct {
		name   string
		mode   v1alpha1.FailureMode
		action v1alpha1.GuardrailAction
		text   []string
		data   string
		code   string
		sent   string
		failed int
	}{
		{"another text with a match", closed, block, []string{"a ", "bird"}, event("nightjar"), CodeBlocked, "a ", 0},
		{"another text that completes one", closed, redact, []string{"a night", "ingale"}, event("jar b"), "", "a " + mark + " b", 0},
		{"another text without the match", closed, block, []string{"a ", "nightjar"}, event("bird"), "", "a bird", 0},
		{"nothing", closed, block, []string{"a ", "nightjar"}, "", "", "a ", 0},
		{"no event of the API", closed, redact, []string{"a ", "bird"}, broken, CodeUndecided, "a ", 1},
		{"no event of the API, under open", open, redact, []string{"a ", "bird"}, broken, "", broken, 1},
		{"no event of the API while text waits", closed, redact, []string{"a night", "bird"}, broken, CodeUndecided, "a ", 1},
		{"no event of the API while text waits, under open", open, redact, []string{"a night", "bird"}, broken, CodeUndecided, "a ", 1},
		{"no event of the API under flag, which holds nothing", open, flag, []string{"a night", "bird"}, broken, "", broken, 1},
	} {
		t.Run(c.name, func(t *testing.T) {
			p := newPolicy(t, "guard", c.mode, detectors(c.action))
			x := modelcalltest.New(t, s.streaming())
			out := x.Stream(t.Context(), t, s.media, s.frame(t, s.stream(c.text, nil)), replacing(2, c.data), p)
			got := out.Code
			if out.Undecided != nil {
				got = code(phase.OnChunk, *out.Undecided)
			}
			if got != c.code || len(p.failed) != c.failed {
				t.Errorf("the stream ends with %q after the failures %+v, want %q after %d", got, p.failed, c.code, c.failed)
			}
			sent := strings.Join(out.Sent, "")
			if c.sent == broken {
				if !strings.Contains(sent, broken) || got != "" {
					t.Errorf("the client gets %q, want the event as the other Policy has left it", sent)
				}
				return
			}
			if f := s.read(t, x.Format(), sent, got == ""); !slices.Equal(f.runs, []string{c.sent}) {
				t.Errorf("the client reads %q, want %q", f.runs, c.sent)
			}
		})
	}
}

// TestStreamOverTheChunkLimit: an event that a redaction makes longer than
// limits.maxChunkBytes ends the stream with the code of the executor, under either
// failureMode, for the Policy has not failed.
func TestStreamOverTheChunkLimit(t *testing.T) {
	s := chatSurface()
	many := &v1alpha1.AIGuardrailConfig{Action: ptr(redact), Detectors: []v1alpha1.GuardrailDetector{{Name: "a", Pattern: "a"}}}
	for _, mode := range []v1alpha1.FailureMode{closed, open} {
		r := s.streaming()
		r.Options.Limits = modelcalltest.Limits()
		r.Options.Limits.Chunk = 700
		p := newPolicy(t, "guard", mode, many)
		x := modelcalltest.New(t, r)
		f := flow(t.Context(), t, x, s, s.stream([]string{strings.Repeat("-a", 50), strings.Repeat("-a", 250)}, nil), p)
		if f.code != "RZ-RT-013" || !slices.Equal(f.runs, []string{strings.Repeat("-"+mark, 50)}) {
			t.Errorf("%s: the client reads %q and the code %q, want the first event and RZ-RT-013", mode, f.runs, f.code)
		}
		if got := decisions(x); !slices.Equal(got, append(decided(phase.OnChunk, redact), decided(phase.OnChunk, block)...)) {
			t.Errorf("%s: the decisions are %v, want one for the marker and one for the end", mode, got)
		}
	}
}

// TestStreamThatIsNotForIt: under streaming: buffer no event comes to the Policy, so
// one that does is a fault of the Node that it cannot decide about, and without a
// pattern or a denyList it has nothing to look for in one.
func TestStreamThatIsNotForIt(t *testing.T) {
	s := chatSurface()
	events := s.stream([]string{"a nightjar"}, nil)
	for _, c := range []struct {
		name string
		mode v1alpha1.FailureMode
		cfg  *v1alpha1.AIGuardrailConfig
		code string
	}{
		{"buffer", closed, buffered(detectors(block)), CodeUndecided},
		{"buffer under open", open, buffered(detectors(block)), ""},
		{"moderation alone", closed, moderated(block, "asked"), ""},
	} {
		p := newPolicy(t, "guard", c.mode, c.cfg)
		r := s.streaming()
		acc := &modelcalltest.Accounts{Flagged: true}
		r.Options.Accounts = acc
		x := modelcalltest.New(t, r)
		before := x.Budget.Reserved
		f := flow(t.Context(), t, x, s, events, p)
		if f.code != c.code || c.code == "" && strings.Join(f.sent, "") != s.frame(t, events) || len(acc.Moderations) != 0 {
			t.Errorf("%s: the client gets %q and the code %q after %d questions, want the code %q", c.name, f.sent, f.code, len(acc.Moderations), c.code)
		}
		if x.Budget.Reserved != before {
			t.Errorf("%s: the Policy reserves %d bytes", c.name, x.Budget.Reserved-before)
		}
		if p.finish(t.Context(), x); p.state != nil {
			t.Errorf("%s: the Policy keeps %v", c.name, p.state)
		}
	}
}

// TestStreamEndsWithItsRequest: a stream whose client has left ends as one that is
// out of time, under either failureMode, and with no failure of the Policy.
func TestStreamEndsWithItsRequest(t *testing.T) {
	s := chatSurface()
	for _, mode := range []v1alpha1.FailureMode{closed, open} {
		ctx, cancel := context.WithCancel(t.Context())
		cancel()
		p := newPolicy(t, "guard", mode, detectors(redact))
		x := modelcalltest.New(t, s.streaming())
		out := x.Stream(ctx, t, s.media, s.frame(t, s.stream([]string{"a nightjar"}, nil)), p.Filter)
		if out.Undecided == nil || out.Undecided.Code != "" || out.Undecided.Passed || !outOfTime(out.Undecided.Err) {
			t.Errorf("%s: %+v, want that the Policy cannot decide since the request has ended", mode, out.Undecided)
		}
	}
}

// TestStreamGivesBack: Finish gives back all that the Policy has reserved, wherever
// the stream has ended.
func TestStreamGivesBack(t *testing.T) {
	s := chatSurface()
	events := s.stream([]string{"a night", "jar and a night"}, []string{`{"q":"\u006eight`, `jar","n":"night`})
	for n := range events {
		p := newPolicy(t, "guard", closed, detectors(redact))
		x := modelcalltest.New(t, s.streaming())
		before := x.Budget.Reserved
		x.Stream(t.Context(), t, s.media, s.frame(t, events[:n+1]), p)
		p.finish(t.Context(), x)
		if x.Budget.Reserved != before || p.state != nil {
			t.Errorf("behind %d events %d bytes stay reserved, and the state is %v", n+1, x.Budget.Reserved-before, p.state)
		}
		// Nothing is given back twice.
		if p.finish(t.Context(), x); x.Budget.Reserved != before {
			t.Errorf("behind %d events a second Finish gives back %d bytes", n+1, before-x.Budget.Reserved)
		}
	}
}
