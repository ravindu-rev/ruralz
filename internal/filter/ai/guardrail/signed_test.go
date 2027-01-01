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

// signature is the event behind the text of a thinking of Messages, with what the provider
// has signed that with.
const signature = `{"type":"content_block_delta","index":0,"delta":{"type":"signature_delta","signature":"c2ln"}}`

// thought returns an event with a piece of a thinking.
func thought(text string) string {
	return `{"type":"content_block_delta","index":0,"delta":{"type":"thinking_delta","thinking":` + quote(text) + `}}`
}

// thoughts returns the events of a thinking in the pieces, with its signature.
func thoughts(pieces ...string) []string {
	var out []string
	for _, p := range pieces {
		out = append(out, thought(p))
	}
	return append(out, signature)
}

// thinking returns a stream of Messages with the events, which are those of a thinking, in
// front of a text in the pieces of text and a call with those of args.
func thinking(events, text, args []string) []string {
	answer := messagesStream(text, args)
	behind := strings.NewReplacer(`"index":0`, `"index":1`, `"index":1`, `"index":2`)
	out := []string{answer[0], `{"type":"content_block_start","index":0,"content_block":{"type":"thinking","thinking":"","signature":""}}`}
	out = append(append(out, events...), `{"type":"content_block_stop","index":0}`)
	for _, e := range answer[1:] {
		out = append(out, behind.Replace(e))
	}
	return out
}

// signing runs a test for each API whose provider is Anthropic's model with its signatures.
func signing(t *testing.T, test func(t *testing.T, s surface)) {
	for _, name := range []string{"Messages", "InvokeModel"} {
		t.Run(name, func(t *testing.T) { test(t, named(name)) })
	}
}

// thinkingSurface returns the one of signing with the name as an API whose streams have
// their text as a thinking with a signature.
func thinkingSurface(name string) surface {
	s := named(name)
	s.name += ", thinking"
	s.stream = func(text, args []string) []string {
		if len(text) == 0 {
			return messagesStream(nil, args)
		}
		return thinking(thoughts(text...), nil, args)
	}
	return s
}

// left returns what a redaction leaves of the text n of the template: marked, which has a
// marker for each match, or nothing of one that its provider has signed.
func left(template string, n int, marked string) string {
	if strings.HasSuffix(strings.Split(template, "@")[n], `{"type":"thinking","thinking":"`) {
		return ""
	}
	return marked
}

// TestStreamThinking: Anthropic refuses a thinking that comes back with another text, and
// takes one without a text. So under redact a thinking waits for its end, and goes on as it
// is in front of its signature, or where something is found in it not at all. Under block
// and flag it goes on as every other text does.
func TestStreamThinking(t *testing.T) { signing(t, streamThinking) }

func streamThinking(t *testing.T, s surface) {
	for _, c := range []struct {
		name   string
		pieces []string
		// at is where the match starts, and -1 where there is none.
		at int
	}{
		{"without a match", []string{"a ", "\"bird\"\n", "sings"}, -1},
		{"with what may become one at the end", []string{"a bird, a ", "night"}, -1},
		{"with what comes to nothing", []string{"a night", "ingale"}, -1},
		{"with empty pieces", []string{"", "a bird", ""}, -1},
		{"without a text", nil, -1},
		{"a match in one piece", []string{"a nightjar b"}, 2},
		{"a match in the first piece", []string{"Nightjar ", "and ", "so on"}, 0},
		{"a match over two pieces", []string{"a night", "jar b"}, 2},
		{"a match in the last piece", []string{"a ", "bird, ", "a nightjar"}, 10},
		{"a match that is certain at the end", []string{"a 4111 1111 ", "1111 1111"}, 2},
		{"cut everywhere", cuts("a Nightjar b", 1), 2},
	} {
		for _, end := range []string{"its signature", "its block"} {
			for _, action := range []v1alpha1.GuardrailAction{block, redact, flag} {
				t.Run(c.name+"/ends with "+end+"/"+string(action), func(t *testing.T) {
					events, text := thoughts(c.pieces...), strings.Join(c.pieces, "")
					if end == "its block" {
						events = events[:len(c.pieces)]
					}
					frames := thinking(events, []string{"fine"}, nil)
					x := modelcalltest.New(t, s.streaming())
					f := flow(t.Context(), t, x, s, frames, newPolicy(t, "guard", closed, detectors(action)))
					sent, provided := strings.Join(f.sent, ""), s.frame(t, frames)
					switch {
					case action == redact:
						// Every event is there, and one more with the text that has waited.
						want := slices.Repeat([]string{thought("")}, len(c.pieces))
						if text != "" && c.at < 0 {
							want = append(want, thought(text))
						}
						want = thinking(append(want, events[len(c.pieces):]...), []string{"fine"}, nil)
						if sent, want := s.opened(t, sent), s.opened(t, s.frame(t, want)); f.code != "" || sent != want {
							t.Errorf("the client gets the code %q and\n%s\nwant\n%s", f.code, sent, want)
						}
					case action == flag:
						if f.code != "" || sent != provided {
							t.Errorf("the client gets the code %q and\n%s\nwant what the provider sent", f.code, sent)
						}
					case c.at >= 0:
						if read := strings.Join(f.runs, "|"); f.code != CodeBlocked || !strings.HasPrefix(text[:c.at], read) {
							t.Errorf("the client reads %q and the code %q, want the text before the match and %s", f.runs, f.code, CodeBlocked)
						}
					default:
						if want := s.read(t, x.Format(), provided, true); f.code != "" || !slices.Equal(f.runs, want.runs) {
							t.Errorf("the client reads %q and the code %q, want %q", f.runs, f.code, want.runs)
						}
						sent := s.opened(t, sent)
						if at := strings.Index(sent, "signature_delta"); at >= 0 && strings.LastIndex(sent, "thinking_delta") > at {
							t.Errorf("the client gets\n%s\nwant no text behind the signature", sent)
						}
					}
					var want []deed
					if c.at >= 0 {
						want = decided(phase.OnChunk, action)
					}
					if got := decisions(x); !slices.Equal(got, want) {
						t.Errorf("the decisions are %v, want %v", got, want)
					}
				})
			}
		}
	}
}

// TestStreamThinkingBesideTheAnswer: each thinking of an answer is one text, and what is
// found in it says nothing of the others or of the answer, which has a marker in the place
// of each match. All of it is one decision, with the name of every detector that finds
// something, also in a thinking of which nothing goes on any more.
func TestStreamThinkingBesideTheAnswer(t *testing.T) { signing(t, streamThinkingBesideTheAnswer) }

func streamThinkingBesideTheAnswer(t *testing.T, s surface) {
	second := func(events ...string) []string {
		for i, e := range events {
			events[i] = strings.Replace(e, `"index":0`, `"index":2`, 1)
		}
		return events
	}
	for _, c := range []struct {
		name   string
		frames []string
		// want is what the client reads, and names are the detectors on the span.
		want  []string
		names string
	}{
		{
			"a match in both", thinking(thoughts("a night", "jar b"), []string{"c night", "jar d"}, []string{`{"q":"a night`, `jar"}`}),
			[]string{"", "c " + mark + " d", `{"q":"a ` + mark + `"}`},
			"words",
		},
		{"a match in the answer alone", thinking(thoughts("a night"), []string{"jar, a nightjar"}, nil), []string{"a night", "jar, a " + mark}, "words"},
		{"a match in the thinking alone", thinking(thoughts("a nightjar"), []string{"a bird"}, nil), []string{"", "a bird"}, "words"},
		{
			"several detectors", thinking(thoughts("a nightjar, ", "a bird, ", card, " and so on"), []string{"a bird"}, nil),
			[]string{"", "a bird"},
			"words,card",
		},
		{
			"another thinking at the same time", thinking(slices.Concat(
				thoughts("a night")[:1],
				second(`{"type":"content_block_start","index":0,"content_block":{"type":"thinking","thinking":"","signature":""}}`, thought("jar b")),
				thoughts("jar"),
				second(thought(" c"), signature, `{"type":"content_block_stop","index":0}`),
			), []string{"fine"}, nil),
			[]string{"", "jar b c", "fine"},
			"words",
		},
	} {
		t.Run(c.name, func(t *testing.T) {
			p := newPolicy(t, "guard", closed, detectors(redact))
			x := modelcalltest.New(t, s.streaming())
			f := flow(t.Context(), t, x, s, c.frames, p)
			if f.code != "" || !slices.Equal(f.runs, c.want) {
				t.Errorf("the client reads %q and the code %q, want %q", f.runs, f.code, c.want)
			}
			if got, sent := strings.Count(s.opened(t, strings.Join(f.sent, "")), `"signature":"c2ln"`), strings.Count(strings.Join(c.frames, ""), `"signature":"c2ln"`); got != sent {
				t.Errorf("the client gets %d signatures, want all %d", got, sent)
			}
			if got := decisions(x); !slices.Equal(got, decided(phase.OnChunk, redact)) || p.counts["onChunk redact"] != 1 {
				t.Errorf("the decisions are %v and the counts %v, want one", got, p.counts)
			}
			if got := x.Annotations[catalog.AttrGuardrailDetectors].String(); got != c.names {
				t.Errorf("the span names %q, want %q", got, c.names)
			}
			if st := p.state.(*stream); len(st.runs) != 0 {
				t.Errorf("%d texts are open behind the end, want none", len(st.runs))
			}
		})
	}
}

// TestStreamLongThinking: of a thinking at most a quarter of limits.maxChunkBytes waits, as
// a JSON string, so that it goes on in one chunk with a long signature. A longer one goes on
// from there as every other text does, with a marker in the place of a match. One in which
// something is found before stays empty, however long it gets.
func TestStreamLongThinking(t *testing.T) { signing(t, streamLongThinking) }

func streamLongThinking(t *testing.T, s surface) {
	const limit, most, piece = 64 << 10, 16 << 10, 1000
	// The signature takes the rest of the chunk, which a chunk of InvokeModel has in base64.
	rest := limit - most
	if s.chunked() {
		rest = limit/4*3 - most
	}
	long := strings.Repeat("so ", most/3) + "."
	if len(long) != most {
		t.Fatalf("the text has %d bytes, want %d", len(long), most)
	}
	for _, c := range []struct {
		name   string
		pieces []string
		// want is what the client reads, and waits says that it gets nothing of it before the
		// signature.
		want  string
		waits bool
	}{
		{"all that may wait", cuts(long, piece), long, true},
		{"all that may wait, in small pieces", cuts(long, 7), long, true},
		{"one byte more", append(cuts(long, piece), "."), long + ".", false},
		{"one byte more in one piece", []string{long + "."}, long + ".", false},
		{"all that may wait, with escapes", cuts(strings.Repeat("\n", most/2), piece), strings.Repeat("\n", most/2), true},
		{"one escape more", cuts(strings.Repeat("\n", most/2+1), piece), strings.Repeat("\n", most/2+1), false},
		{"a match behind it", append(cuts(long+long, piece), "a nightjar b"), long + long + "a " + mark + " b", false},
		{"a match over the end of it", append(cuts(long, piece), " night", "jar b"), long + " " + mark + " b", false},
		{"a match in the piece that is too much", append(cuts(long, piece), " nightjar b"), "", true},
		{"a match before it", append([]string{"a nightjar "}, cuts(long+long, piece)...), "", true},
		{"a match before it and one behind it", append([]string{"a nightjar "}, append(cuts(long+long, piece), "a nightjar b")...), "", true},
	} {
		t.Run(c.name, func(t *testing.T) {
			events := thoughts(c.pieces...)
			events[len(c.pieces)] = strings.Replace(signature, "c2ln", strings.Repeat("c2ln", rest/4-100), 1)
			r := s.streaming()
			r.Options.Limits = modelcalltest.Limits()
			r.Options.Limits.Chunk = limit
			x := modelcalltest.New(t, r)
			f := flow(t.Context(), t, x, s, thinking(events, []string{"fine"}, nil), newPolicy(t, "guard", closed, detectors(redact)))
			if f.code != "" || !slices.Equal(f.runs, []string{c.want, "fine"}) {
				t.Fatalf("the client reads %.100q and the code %q, want %.100q", f.runs, f.code, c.want)
			}
			// In front of the pieces are the start of the message and that of the block.
			read := s.read(t, x.Format(), strings.Join(f.sent[:2+len(c.pieces)], ""), false).runs[0]
			if c.waits != (read == "") || !c.waits && len(read) < len(c.want)-10 {
				t.Errorf("the client reads %d bytes of %d before the signature, want none: %v", len(read), len(c.want), c.waits)
			}
		})
	}
}

// noting is a Policy that notes something of each event.
type noting func(x *modelcalltest.Exchange)

// Handle implements filter.Filter.
func (f noting) Handle(_ context.Context, _ phase.Phase, x filter.Exchange) filter.Result {
	f(x.(*modelcalltest.Exchange))
	return filter.Next()
}

// TestStreamThinkingGivesBack: the room in which a thinking has waited goes back with the
// next event, both at its end and once it is too long to wait any longer.
func TestStreamThinkingGivesBack(t *testing.T) { signing(t, streamThinkingGivesBack) }

func streamThinkingGivesBack(t *testing.T, s surface) {
	const piece = 4 << 10
	for _, c := range []struct {
		name string
		// pieces are those of the thinking, of which waiting do before the event over which
		// it goes on.
		pieces, waiting, over int
	}{{"at its end", 40, 40, 42}, {"too long to wait", 100, 64, 66}} {
		x := modelcalltest.New(t, s.streaming())
		before := x.Budget.Reserved
		var held []int64
		frames := thinking(thoughts(slices.Repeat([]string{strings.Repeat("so a", piece/4)}, c.pieces)...), []string{"a bird"}, nil)
		x.Stream(t.Context(), t, s.media, s.frame(t, frames), newPolicy(t, "guard", closed, detectors(redact)), noting(func(x *modelcalltest.Exchange) {
			held = append(held, x.Budget.Reserved-before)
		}))
		if got := held[c.over-1]; len(held) != len(frames) || got < int64(c.waiting*piece) {
			t.Errorf("%s: %d bytes are reserved while %d wait", c.name, got, c.waiting*piece)
		}
		if got := slices.Max(held[c.over+1:]); got > 4*piece {
			t.Errorf("%s: %d bytes are reserved once nothing waits, want at most %d", c.name, got, 4*piece)
		}
	}
}

// TestStreamThinkingOfTwoPolicies: the guardrail of the Gateway reads the thinking that the
// one of the Route has held back, in the event in which that goes on, and may still empty it
// or end the stream there. Of a thinking that the first has emptied it has nothing to read.
func TestStreamThinkingOfTwoPolicies(t *testing.T) { signing(t, streamThinkingOfTwoPolicies) }

func streamThinkingOfTwoPolicies(t *testing.T, s surface) {
	phrase := func(action v1alpha1.GuardrailAction, text string) *v1alpha1.AIGuardrailConfig {
		return &v1alpha1.AIGuardrailConfig{Action: &action, Detectors: []v1alpha1.GuardrailDetector{{Name: "words", DenyList: []string{text}}}}
	}
	guard := func(policy string, action v1alpha1.GuardrailAction) deed {
		return deed{policy, phase.OnChunk, action}
	}
	for _, c := range []struct {
		name           string
		gateway, route *v1alpha1.AIGuardrailConfig
		code           string
		want           []string
		decisions      []deed
	}{
		{"neither finds anything", phrase(redact, "a bird"), phrase(redact, "a cat"), "", []string{"a nightjar sings", "fine"}, nil},
		{"the first empties it", phrase(redact, "sings"), phrase(redact, "jar"), "", []string{"", "fine"}, []deed{guard("route", redact)}},
		{"the second empties it", phrase(redact, "sings"), phrase(redact, "bird"), "", []string{"", "fine"}, []deed{guard("gateway", redact)}},
		{"the second ends the stream", phrase(block, "nightjar"), phrase(redact, "bird"), CodeBlocked, []string{""}, []deed{guard("gateway", block)}},
		{"the first flags it", phrase(redact, "sings"), phrase(flag, "jar"), "", []string{"", "fine"}, []deed{guard("route", flag), guard("gateway", redact)}},
	} {
		t.Run(c.name, func(t *testing.T) {
			x := modelcalltest.New(t, s.streaming())
			frames := thinking(thoughts("a night", "jar ", "sings"), []string{"fine"}, nil)
			f := flow(t.Context(), t, x, s, frames, newPolicy(t, "gateway", closed, c.gateway), newPolicy(t, "route", closed, c.route))
			if f.code != c.code || !slices.Equal(f.runs, c.want) {
				t.Errorf("the client reads %q and the code %q, want %q and %q", f.runs, f.code, c.want, c.code)
			}
			if got := decisions(x); !slices.Equal(got, c.decisions) {
				t.Errorf("the decisions are %v, want %v", got, c.decisions)
			}
		})
	}
}

// TestStreamOtherReasoning: no other API says that it takes an empty text beside a
// signature, so the reasoning of these has a marker in the place of a match and goes on as
// it arrives, like any other text. So does that which a server of the façade gives without a
// signature.
func TestStreamOtherReasoning(t *testing.T) {
	for _, c := range []struct {
		name string
		s    surface
		// events are those with the thinking, and with what is signed.
		events []string
	}{
		{"the façade", named("the façade"), []string{chunkOf(`{"reasoning_content":"a night"}`, "null"), chunkOf(`{"reasoning_content":"jar b"}`, "null")}},
		{"Converse", named("Converse"), []string{
			`contentBlockDelta {"contentBlockIndex":0,"delta":{"reasoningContent":{"text":"a night"}}}`,
			`contentBlockDelta {"contentBlockIndex":0,"delta":{"reasoningContent":{"text":"jar b"}}}`,
			`contentBlockDelta {"contentBlockIndex":0,"delta":{"reasoningContent":{"signature":"c2ln"}}}`,
			`contentBlockStop {"contentBlockIndex":0}`,
		}},
		{"generateContent", geminiSurface(), []string{
			generated(`{"text":"a night","thought":true}`), generated(`{"text":"jar b","thought":true,"thoughtSignature":"c2ln"}`),
		}},
		{"Mistral", named("Mistral"), []string{
			chunkOf(`{"content":[{"type":"thinking","thinking":[{"type":"text","text":"a night"}]}]}`, "null"),
			chunkOf(`{"content":[{"type":"thinking","thinking":[{"type":"text","text":"jar b"}],"signature":"c2ln"}]}`, "null"),
		}},
	} {
		t.Run(c.name, func(t *testing.T) {
			// They stand behind what starts the message, where the API has that.
			frames := c.s.stream(nil, nil)
			frames = slices.Insert(frames, min(1, len(frames)-1), c.events...)
			x := modelcalltest.New(t, c.s.streaming())
			f := flow(t.Context(), t, x, c.s, frames, newPolicy(t, "guard", closed, detectors(redact)))
			if want := "a " + mark + " b"; f.code != "" || strings.Join(f.runs, "") != want {
				t.Errorf("the client reads %q and the code %q, want %q", f.runs, f.code, want)
			}
		})
	}
}

// TestAnswerThinking: a thinking that the Node has whole goes on as it is or without a text
// as well, and all else in the answer stays: in a stream that the Node holds, however the
// provider cuts it. TestAnswer has the same for a document.
func TestAnswerThinking(t *testing.T) { signing(t, answerThinking) }

func answerThinking(t *testing.T, s surface) {
	for _, c := range []struct {
		name   string
		pieces []string
		found  bool
	}{
		{"without a match", []string{"a night", "ingale ", "sings"}, false},
		{"a match in one piece", []string{"a ", "nightjar ", "sings"}, true},
		{"a match over two pieces", []string{"a night", "jar ", "sings"}, true},
	} {
		for _, action := range []v1alpha1.GuardrailAction{block, redact, flag} {
			t.Run(c.name+"/"+string(action), func(t *testing.T) {
				body := s.frame(t, thinking(thoughts(c.pieces...), []string{"fine"}, nil))
				want, code, did := body, "", []deed(nil)
				if c.found {
					did = decided(phase.OnResponse, action)
				}
				switch {
				case !c.found:
				case action == block:
					want, code = "", CodeBlocked
				case action == redact:
					want = s.frame(t, thinking(thoughts(make([]string, len(c.pieces))...), []string{"fine"}, nil))
				}
				x := modelcalltest.New(t, s.streaming())
				x.Answer(s.media, body)
				got := ""
				if resp := respond(t.Context(), x, newPolicy(t, "guard", closed, buffered(detectors(action)))); resp != nil {
					got = resp.Code
				}
				if got != code || x.Body(t) != want {
					t.Errorf("the client gets the code %q and\n%s\nwant %q and\n%s", got, x.Body(t), code, want)
				}
				if got := decisions(x); !slices.Equal(got, did) {
					t.Errorf("the decisions are %v, want %v", got, did)
				}
			})
		}
	}
}

// TestRequestThinking: Anthropic gets a thinking back as it has signed it, or without its
// text. Blocks of it side by side are one text, of which every block is emptied that has
// something of a match, and none else.
func TestRequestThinking(t *testing.T) { signing(t, requestThinking) }

func requestThinking(t *testing.T, s surface) {
	ask1 := `{"model":"chat","max_tokens":5,"messages":[{"role":"user","content":"hello"},{"role":"assistant","content":[` +
		`{"type":"thinking","thinking":"@","signature":"c2lnMQ=="},{"type":"thinking","thinking":"@","signature":"c2lnMg=="},` +
		`{"type":"thinking","thinking":"@","signature":"c2lnMw=="},{"type":"text","text":"fine"}]},{"role":"user","content":"go on"}]}`
	if s.chunked() {
		ask1 = versioned(ask1)
	}
	for _, c := range []struct {
		name string
		// in are the texts of the blocks, and out what a redaction leaves of them.
		in, out [3]string
		// at is the block in which the first match starts, and -1 without one.
		at int
	}{
		{"without a match", [3]string{"a night", "ingale", " sings"}, [3]string{"a night", "ingale", " sings"}, -1},
		{"in the first", [3]string{"a nightjar", " sings", " well"}, [3]string{"", " sings", " well"}, 0},
		{"in the last", [3]string{"it is", " a", " nightjar"}, [3]string{"it is", " a", ""}, 2},
		{"in the first and the last", [3]string{"a nightjar", " and", " a Nightjar"}, [3]string{"", " and", ""}, 0},
		{"over two", [3]string{"it is ", "a night", "jar"}, [3]string{"it is ", "", ""}, 1},
		{"over all", [3]string{"a nig", "htj", "ar"}, [3]string{"", "", ""}, 0},
		{"over an empty one", [3]string{"a night", "", "jar"}, [3]string{"", "", ""}, 0},
		{"in one by itself alone", [3]string{"it is", "4111 1111 1111 1111", "a bird"}, [3]string{"it is", "", "a bird"}, 1},
	} {
		for _, action := range []v1alpha1.GuardrailAction{block, redact, flag} {
			t.Run(c.name+"/"+string(action), func(t *testing.T) {
				before := fill(ask1, c.in[:]...)
				want, did := before, []deed(nil)
				if c.at >= 0 {
					did = decided(phase.OnRequestBody, action)
				}
				if action == redact {
					want = fill(ask1, c.out[:]...)
				}
				x := modelcalltest.New(t, s.request(before))
				resp := ask(t.Context(), x, newPolicy(t, "guard", closed, detectors(action)))
				if action == block && c.at >= 0 {
					if want := "messages[1].content[" + strconv.Itoa(c.at) + "].thinking holds text that a guardrail refuses"; resp == nil || resp.Code != CodeBlocked || resp.Detail != want {
						t.Errorf("the response is %+v, want RZ-AI-010 with the detail %q", resp, want)
					}
				} else if resp != nil {
					t.Errorf("the response is %+v, want the request to go on", resp)
				}
				if got := x.Body(t); got != want {
					t.Errorf("the body is\n%s\nwant\n%s", got, want)
				}
				if got := decisions(x); !slices.Equal(got, did) {
					t.Errorf("the decisions are %v, want %v", got, did)
				}
			})
		}
	}
}
