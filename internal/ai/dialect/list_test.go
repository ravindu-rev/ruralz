// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package dialect

import (
	"errors"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/ravindu-rev/ruralz/internal/jsonval"
	"github.com/ravindu-rev/ruralz/pkg/config/v1alpha1"
)

// inLists is an answer with a text in several strings of a list, as one document and as
// the events of a stream. One without a document has an API that never cuts a text there.
type inLists struct {
	name    string
	dialect v1alpha1.AIDialect
	api     API
	whole   string
	events  []string
	// want has the texts of the answer, with a bar where one goes on in another string.
	want []string
}

// textPart returns a part with a text as Chat Completions, Messages and Responses have it.
func textPart(text string) string { return `{"type":"text","text":"` + text + `"}` }

// thinkingPart returns the part in which Mistral gives what its model thinks, in pieces.
func thinkingPart(pieces ...string) string {
	parts := make([]string, 0, len(pieces))
	for _, p := range pieces {
		parts = append(parts, textPart(p))
	}
	return `{"type":"thinking","thinking":[` + strings.Join(parts, ",") + `]}`
}

// chatInLists returns an answer of Mistral with the parts, each an event of a stream.
func chatInLists(name string, want []string, parts ...string) inLists {
	l := inLists{name: "chat, " + name, dialect: v1alpha1.AIDialectMistral, api: APIChat, want: want}
	l.whole = `{"choices":[{"index":0,"message":{"role":"assistant","content":[` + strings.Join(parts, ",") + `]},"finish_reason":"stop"}]}`
	for _, p := range parts {
		l.events = append(l.events, `{"choices":[{"index":0,"delta":{"content":[`+p+`]}}]}`)
	}
	l.events = append(l.events, `{"choices":[{"index":0,"delta":{},"finish_reason":"stop"}]}`)
	return l
}

// geminiInLists is chatInLists for Gemini.
func geminiInLists(name string, want []string, parts ...string) inLists {
	l := inLists{name: "Gemini, " + name, dialect: v1alpha1.AIDialectGemini, api: APIGemini, want: want}
	l.whole = `{"candidates":[{"index":0,"content":{"parts":[` + strings.Join(parts, ",") + `]},"finishReason":"STOP"}]}`
	for _, p := range parts {
		l.events = append(l.events, geminiChunk(p, ""))
	}
	l.events = append(l.events, geminiChunk("", "STOP"))
	return l
}

// converseInLists is chatInLists for the blocks that a tool of Bedrock has answered with.
func converseInLists(name string, want []string, blocks ...string) inLists {
	l := inLists{name: "Converse, " + name, dialect: v1alpha1.AIDialectBedrock, api: APIConverse, want: want}
	l.whole = `{"output":{"message":{"role":"assistant","content":[{"toolResult":{"toolUseId":"t","content":[` + strings.Join(blocks, ",") + `]}}]}},"stopReason":"end_turn"}`
	for _, b := range blocks {
		l.events = append(l.events, `contentBlockDelta {"contentBlockIndex":0,"delta":{"toolResult":[`+b+`]}}`)
	}
	l.events = append(l.events, `contentBlockStop {"contentBlockIndex":0}`, `messageStop {"stopReason":"end_turn"}`)
	return l
}

// answersInLists returns the answers of each API that has lists of parts, and of those whose
// parts are texts of their own.
func answersInLists() []inLists {
	const (
		openai    = v1alpha1.AIDialectOpenAI
		anthropic = v1alpha1.AIDialectAnthropic
		gemini    = v1alpha1.AIDialectGemini
		bedrock   = v1alpha1.AIDialectBedrock
		mistral   = v1alpha1.AIDialectMistral
		cited     = `{"type":"reference","reference_ids":[1]}`
		found     = `{"searchResult":{"source":"s","title":"t","content":[{"text":"x"},{"text":"y"}]}}`
		file      = `{"document":{"context":"c","source":{"content":[{"text":"x"},{"text":"y"}]}}}`
	)
	block := func(text string) string { return `{"text":"` + text + `"}` }
	return []inLists{
		chatInLists("a text", []string{"a"}, textPart("a")),
		chatInLists("side by side", []string{"a|b|c"}, textPart("a"), textPart("b"), textPart("c")),
		chatInLists("around what it cites", []string{"a|b"}, textPart("a"), cited, textPart("b")),
		chatInLists("a list in a list", []string{"a|b", "c"}, thinkingPart("a", "b"), textPart("c")),
		chatInLists("of two kinds in turns", []string{"a|c|d", "b|e", "f"}, thinkingPart("a"), textPart("b"), thinkingPart("c", "d"), textPart("e"), `{"type":"refusal","refusal":"f"}`),
		chatInLists("an empty one between", []string{"a||b"}, textPart("a"), textPart(""), textPart("b")),
		{
			"chat, two choices", mistral, APIChat,
			`{"choices":[{"index":0,"message":{"content":[` + textPart("a") + `,` + textPart("b") + `]}},{"index":1,"message":{"content":[` + textPart("c") + `,` + textPart("d") + `]}}]}`,
			[]string{
				`{"choices":[{"index":0,"delta":{"content":[` + textPart("a") + `]}},{"index":1,"delta":{"content":"c"}}]}`,
				`{"choices":[{"index":1,"delta":{"content":[` + textPart("d") + `]}},{"index":0,"delta":{"content":"b"}}]}`,
			},
			[]string{"a|b", "c|d"},
		},
		{
			// Texts of one kind that have two names in the API.
			"chat, a choice in two entries, and two types that take turns", openai, APIChat,
			`{"choices":[{"index":0,"message":{"content":"a","reasoning":"b","reasoning_content":"c"}},{"index":0,"message":{"content":"d","reasoning":"e","reasoning_content":"f"}}]}`,
			[]string{
				`{"choices":[{"index":0,"delta":{"content":"a","reasoning":"b","reasoning_content":"c"}}]}`,
				`{"choices":[{"index":0,"delta":{"content":"d","reasoning":"e","reasoning_content":"f"}}]}`,
			},
			[]string{"a|d", "b|e", "c|f"},
		},
		{
			"chat, beside a list", openai, APIChat,
			`{"choices":[{"index":0,"message":{"content":[` + textPart("a") + `,` + textPart("b") + `],"reasoning":"c","reasoning_content":"d","refusal":"e","audio":{"transcript":"f"}}}]}`,
			[]string{
				`{"choices":[{"index":0,"delta":{"content":"a"}}]}`,
				`{"choices":[{"index":0,"delta":{"content":"b","reasoning":"c","reasoning_content":"d","refusal":"e","audio":{"transcript":"f"}}}]}`,
			},
			[]string{"a|b", "c", "d", "e", "f"},
		},
		geminiInLists("side by side", []string{"a|b|c"}, block("a"), block("b"), `{"text":"c","thoughtSignature":"QQ=="}`),
		geminiInLists("behind its thoughts", []string{"a|b", "c|d"}, `{"text":"a","thought":true}`, `{"thought":true,"text":"b"}`, block("c"), block("d")),
		geminiInLists("around a call", []string{"a", "b"}, block("a"), `{"functionCall":{}}`, block("b")),
		geminiInLists("around its thoughts", []string{"a", "b", "c"}, block("a"), `{"text":"b","thought":true}`, block("c")),
		geminiInLists("outputs of its tools", []string{"a", "b", "1", "2"},
			`{"codeExecutionResult":{"output":"a"}}`, `{"codeExecutionResult":{"output":"b"}}`, `{"toolResponse":{"response":1}}`, `{"toolResponse":{"response":2}}`),
		{
			"Gemini, two candidates", gemini, APIGemini,
			`{"candidates":[{"index":0,"content":{"parts":[{"text":"a"},{"text":"b"}]}},{"index":1,"content":{"parts":[{"text":"c"},{"text":"d"}]}}]}`,
			[]string{`{"candidates":[{"index":0,"content":{"parts":[{"text":"a"},{"text":"b"}]}},{"index":1,"content":{"parts":[{"text":"c"},{"text":"d"}]}}]}`},
			[]string{"a|b", "c|d"},
		},
		{
			"Gemini, a candidate in two entries", gemini, APIGemini,
			`{"candidates":[{"index":0,"content":{"parts":[{"text":"a"}]}},{"index":1,"content":{"parts":[{"text":"b"}]}},{"index":0,"content":{"parts":[{"text":"c"}]}}]}`,
			[]string{`{"candidates":[{"index":0,"content":{"parts":[{"text":"a"}]}},{"index":1,"content":{"parts":[{"text":"b"}]}},{"index":0,"content":{"parts":[{"text":"c"}]}}]}`},
			[]string{"a|c", "b"},
		},
		{
			"Converse, a text with citations", bedrock, APIConverse,
			`{"output":{"message":{"role":"assistant","content":[{"citationsContent":{"content":[{"text":"a"},{"text":"b"}],"citations":[]}},{"text":"c"},{"text":"d"},` +
				`{"reasoningContent":{"reasoningText":{"text":"e"}}}]}},"stopReason":"end_turn"}`,
			[]string{
				`contentBlockDelta {"contentBlockIndex":0,"delta":{"text":"a"}}`, `contentBlockDelta {"contentBlockIndex":0,"delta":{"text":"b"}}`,
				`contentBlockDelta {"contentBlockIndex":1,"delta":{"text":"c"}}`, `contentBlockDelta {"contentBlockIndex":2,"delta":{"text":"d"}}`,
				`contentBlockDelta {"contentBlockIndex":3,"delta":{"reasoningContent":{"text":"e"}}}`,
			},
			[]string{"a|b", "c", "d", "e"},
		},
		{
			"Converse, two results", bedrock, APIConverse,
			`{"output":{"message":{"role":"assistant","content":[{"toolResult":{"toolUseId":"t","content":[{"text":"a"},{"json":{"k":"v"}},{"text":"b"}]}},` +
				`{"toolResult":{"toolUseId":"u","content":[{"text":"c"}]}}]}},"stopReason":"end_turn"}`,
			[]string{
				`contentBlockDelta {"contentBlockIndex":0,"delta":{"toolResult":[{"text":"a"}]}}`, `contentBlockDelta {"contentBlockIndex":0,"delta":{"toolResult":[{"json":{"k":"v"}}]}}`,
				`contentBlockDelta {"contentBlockIndex":0,"delta":{"toolResult":[{"text":"b"}]}}`, `contentBlockDelta {"contentBlockIndex":1,"delta":{"toolResult":[{"text":"c"}]}}`,
			},
			[]string{"a|b", "v", "c"},
		},
		converseInLists("a number between", []string{"a|b", "5"}, block("a"), `{"json":5}`, block("b")),
		converseInLists("a string of JSON between", []string{"a|b", "x"}, block("a"), `{"json":"x"}`, block("b")),
		converseInLists("no text between", []string{"a|b"}, block("a"), `{"json":true}`, `{"json":null}`, `{"json":[]}`, block("b")),
		converseInLists("a member text of JSON between", []string{"a|b", "x"}, block("a"), `{"json":{"text":"x"}}`, block("b")),
		converseInLists("a search result between", []string{"a|b", "s", "t", "x", "y"}, block("a"), found, block("b")),
		converseInLists("a document between", []string{"a|b", "c", "x", "y"}, block("a"), file, block("b")),
		converseInLists("two types that take turns", []string{"a|b|c", "1", "x"}, block("a"), `{"json":1}`, block("b"), `{"json":"x"}`, block("c")),
		converseInLists("numbers", []string{"1", "2", "-3.5e1"}, `{"json":1}`, `{"json":2}`, `{"json":false}`, `{"json":-3.5e1}`),
		converseInLists("strings of JSON", []string{"a", "b"}, `{"json":"a"}`, `{"json":"b"}`),
		converseInLists("a name with an escape", []string{"a|b"}, block("a"), `{"t\u0065xt":"b"}`),
		{
			"two calls", openai, APIChat,
			`{"choices":[{"index":0,"message":{"content":"a","tool_calls":[{"id":"t","type":"function","function":{"name":"f","arguments":"{}"}},` +
				`{"id":"u","type":"function","function":{"name":"f","arguments":"{}"}}]}}]}`,
			[]string{`{"choices":[{"index":0,"delta":{"content":"a","tool_calls":[{"index":0,"id":"t","type":"function","function":{"name":"f","arguments":"{}"}},` +
				`{"index":1,"id":"u","type":"function","function":{"name":"f","arguments":"{}"}}]}}]}`},
			[]string{"a", "{}", "{}"},
		},
		{
			"Messages, two blocks", anthropic, APIMessages,
			`{"type":"message","role":"assistant","content":[` + textPart("a") + `,` + textPart("b") + `],"stop_reason":"end_turn"}`,
			[]string{
				`{"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"a"}}`,
				`{"type":"content_block_delta","index":1,"delta":{"type":"text_delta","text":"b"}}`,
			},
			[]string{"a", "b"},
		},
		{
			"Responses, two parts", openai, APIResponses,
			`{"object":"response","status":"completed","output":[{"type":"message","content":[{"type":"output_text","text":"a"},{"type":"output_text","text":"b"}]}]}`,
			[]string{
				`{"type":"response.output_text.delta","output_index":0,"content_index":0,"delta":"a"}`,
				`{"type":"response.output_text.delta","output_index":0,"content_index":1,"delta":"b"}`,
			},
			[]string{"a", "b"},
		},
	}
}

// answered reports whether the text at the position i of Texts is one of the answer: what
// the model wrote, or what a tool of the provider has found, and neither a name nor an ID.
func answered(e *Event, i int) bool {
	s := e.Texts[i]
	p := &e.Parts[s.Part]
	return p.Kind <= KindToolResult && s.Form != FormName && s.Span != p.Name && s.Span != p.ID
}

// document returns the texts of the answer as one document has them.
func (l *inLists) document(t *testing.T) []string {
	t.Helper()
	f := Format{Dialect: l.dialect, API: l.api, Operation: OpGenerate}
	e, err := NewReader(f, FramingNone, AnswerOptions{}).Read([]byte(l.whole))
	if err != nil {
		t.Fatal(err)
	}
	checkContent(t, &e.Content)
	var got []string
	for i := range e.Texts {
		next, first := e.Next(i)
		if !first || !answered(e, i) {
			continue
		}
		text := string(e.TextBytes(nil, e.Texts[i]))
		for ; next >= 0; next, _ = e.Next(next) {
			text += "|" + string(e.TextBytes(nil, e.Texts[next]))
		}
		got = append(got, text)
	}
	return got
}

// stream returns the texts of the answer as a stream has them, and checks that each run
// which ends there can take one more piece.
func (l *inLists) stream(t *testing.T) []string {
	t.Helper()
	f := streamOf(l.dialect, l.api)
	r, following := NewReader(f, f.Framing(""), AnswerOptions{}), NewReader(f, f.Framing(""), AnswerOptions{Runs: true})
	var got []string
	at := map[Run]int{}
	for _, payload := range l.events {
		frame := frameOf(t, f.Framing(""), payload)
		e, err := r.Read(frame)
		if err != nil {
			t.Fatal(err)
		}
		checkContent(t, &e.Content)
		for i := range e.Texts {
			if next, first := e.Next(i); next >= 0 || !first {
				t.Errorf("the event %s has a text that goes on in %d", payload, next)
			}
			if !answered(e, i) {
				continue
			}
			text := string(e.TextBytes(nil, e.Texts[i]))
			run, ok := e.Run(i)
			if n, there := at[run]; ok && there {
				got[n] += "|" + text
				continue
			}
			if ok {
				at[run] = len(got)
			}
			got = append(got, text)
		}
		checkRuns(t, following, frame)
	}
	return got
}

// TestTextsInLists: where an answer has a text in several strings of a list, those are
// one text (docs/architecture/06-ai-llm-gateway.md "Pattern and deny-list detectors"):
// in an answer that is one JSON document the same as in a stream, whatever stands
// between them. What is no piece of a text there is a text of its own in both.
func TestTextsInLists(t *testing.T) {
	for _, l := range answersInLists() {
		t.Run(l.name, func(t *testing.T) {
			if got := l.document(t); !slices.Equal(got, l.want) {
				t.Errorf("the document has the texts %q, want %q", got, l.want)
			}
			if got := l.stream(t); !slices.Equal(got, l.want) {
				t.Errorf("the stream has the texts %q, want %q", got, l.want)
			}
		})
	}
}

// TestTextsInEveryOrder: a document and a stream have the same texts in every order of
// what an API may have in one list.
func TestTextsInEveryOrder(t *testing.T) {
	for _, c := range []struct {
		name  string
		lists func(name string, want []string, entries ...string) inLists
		// entries are the values of the list, with an @ for each text.
		entries []string
	}{
		{"Chat Completions", chatInLists, []string{
			textPart("@"), thinkingPart("@", "@"), `{"type":"refusal","refusal":"@"}`, `{"type":"reference","reference_ids":[1]}`, `{"type":"new","new":"@"}`,
		}},
		{"Gemini", geminiInLists, []string{
			`{"text":"@"}`, `{"text":"@","thought":true}`, `{"functionCall":{"name":"f","args":{"q":"@"}}}`, `{"codeExecutionResult":{"output":"@"}}`, `{"toolResponse":{"response":7}}`,
		}},
		{"Converse", converseInLists, []string{
			`{"text":"@"}`, `{"json":7}`, `{"json":"@"}`, `{"json":{"text":"@"}}`,
			`{"searchResult":{"source":"@","title":"@","content":[{"text":"@"},{"text":"@"}]}}`, `{"document":{"context":"@","source":{"content":[{"text":"@"},{"text":"@"}]}}}`,
		}},
	} {
		t.Run(c.name, func(t *testing.T) {
			// follow checks every list that starts with the entries.
			var follow func(entries []string)
			follow = func(entries []string) {
				if len(entries) > 0 {
					l := c.lists("", nil, entries...)
					if got, want := l.stream(t), l.document(t); !slices.Equal(got, want) {
						t.Errorf("the stream of %s has the texts %q, and the document %q", entries, got, want)
					}
				}
				if len(entries) == 4 {
					return
				}
				for _, e := range c.entries {
					for n := 0; strings.Contains(e, "@"); n++ {
						e = strings.Replace(e, "@", strconv.Itoa(len(entries))+string(rune('a'+n)), 1)
					}
					follow(append(slices.Clone(entries), e))
				}
			}
			follow(nil)
		})
	}
}

// TestRunsAreStrings: a stream goes on with the strings that stand where its API gives a
// text in pieces, and with nothing else. A value of another kind, or one that stands in
// another place, is a text of its own, so that nobody holds back what no later event has a
// place for.
func TestRunsAreStrings(t *testing.T) {
	const (
		openai  = v1alpha1.AIDialectOpenAI
		bedrock = v1alpha1.AIDialectBedrock
	)
	result := func(value string) string {
		return `contentBlockDelta {"contentBlockIndex":0,"delta":{"toolResult":` + value + `}}`
	}
	shell := func(value string) string {
		return `{"type":"response.shell_call_output_content.delta","output_index":0,"command_index":0,"delta":` + value + `}`
	}
	const stop = `contentBlockStop {"contentBlockIndex":0}`
	for _, l := range []inLists{
		{name: "a result that is a string", dialect: bedrock, api: APIConverse, events: []string{result(`"a"`), result(`"b"`), stop}, want: []string{"a", "b"}},
		{name: "a result that is a number", dialect: bedrock, api: APIConverse, events: []string{result(`4`), result(`1`), stop}, want: []string{"4", "1"}},
		{name: "a result without a list", dialect: bedrock, api: APIConverse, events: []string{result(`{"text":"a"}`), result(`{"text":"b"}`), stop}, want: []string{"a", "b"}},
		{name: "a list of strings", dialect: bedrock, api: APIConverse, events: []string{result(`["a"]`), result(`["b"]`), stop}, want: []string{"a", "b"}},
		{name: "a text that is a number", dialect: bedrock, api: APIConverse, events: []string{result(`[{"text":4}]`), result(`[{"text":1}]`), stop}, want: []string{"4", "1"}},
		{name: "two texts of one event", dialect: bedrock, api: APIConverse, events: []string{result(`[{"text":"a"},{"json":{"text":"x"}},{"text":"b"}]`), result(`[{"text":"c"}]`), stop}, want: []string{"a|b|c", "x"}},
		{
			name: "an input that is a number", dialect: bedrock, api: APIConverse, want: []string{"4", "1"},
			events: []string{`contentBlockDelta {"contentBlockIndex":0,"delta":{"toolUse":{"input":4}}}`, `contentBlockDelta {"contentBlockIndex":0,"delta":{"toolUse":{"input":1}}}`, stop},
		},
		{
			name: "arguments that are a number", dialect: openai, api: APIChat, want: []string{"4", "1"},
			events: []string{
				`{"choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"type":"function","function":{"arguments":4}}]}}]}`,
				`{"choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"function":{"arguments":1}}]},"finish_reason":"tool_calls"}]}`,
			},
		},
		{
			name: "a delta that is a number", dialect: openai, api: APIResponses, want: []string{"4", "1", "41"},
			events: []string{
				`{"type":"response.output_text.delta","output_index":0,"content_index":0,"delta":4}`, `{"type":"response.output_text.delta","output_index":0,"content_index":0,"delta":1}`,
				`{"type":"response.output_text.done","output_index":0,"content_index":0,"text":"41"}`,
			},
		},
		{name: "the output of a command", dialect: openai, api: APIResponses, events: []string{shell(`{"stdout":"a","stderr":"x"}`), shell(`{"std\u006fut":"b"}`), shell(`{"stderr":"y"}`)}, want: []string{"a|b", "x|y"}},
		{name: "an output that is a string", dialect: openai, api: APIResponses, events: []string{shell(`"a"`), shell(`"b"`)}, want: []string{"a", "b"}},
		{name: "an output further in", dialect: openai, api: APIResponses, events: []string{shell(`{"new":{"stdout":"a"}}`), shell(`{"new":{"stdout":"b"}}`)}, want: []string{"a", "b"}},
	} {
		t.Run(l.name, func(t *testing.T) {
			if got := l.stream(t); !slices.Equal(got, l.want) {
				t.Errorf("the stream has the texts %q, want %q", got, l.want)
			}
		})
	}
}

// TestRunsOfCommands: the commands of one shell call, and what each of them writes, are
// texts of their own, however their events take turns. One that ends takes nothing of the
// others with it, and what is given out late names its command.
func TestRunsOfCommands(t *testing.T) {
	f := streamOf(v1alpha1.AIDialectOpenAI, APIResponses)
	r := NewReader(f, f.Framing(""), AnswerOptions{Runs: true})
	command := func(event string, item, at int, member, value string) string {
		return `{"type":"response.shell_call_` + event + `","output_index":` + strconv.Itoa(item) + `,"command_index":` + strconv.Itoa(at) + `,"` + member + `":` + value + `}`
	}
	texts := map[Run]string{}
	for _, c := range []struct {
		payload string
		// ends are the texts that end with the event, and again says that it repeats one.
		ends  []string
		again bool
	}{
		{command("command.delta", 0, 0, "delta", `"ls "`), nil, false},
		{command("command.delta", 0, 1, "delta", `"cat "`), nil, false},
		{command("command.delta", 0, 0, "delta", `"a"`), nil, false},
		{command("command.done", 0, 0, "command", `"ls a"`), []string{"ls a"}, true},
		{command("command.delta", 0, 1, "delta", `"b"`), nil, false},
		{command("command.done", 0, 1, "command", `"cat b"`), []string{"cat b"}, true},
		// No event has given anything of this one before.
		{command("command.done", 0, 2, "command", `"pwd"`), nil, false},
		{command("output_content.delta", 1, 1, "delta", `{"stdout":"one ","stderr":"no "}`), nil, false},
		{command("output_content.delta", 1, 0, "delta", `{"stdout":"two "}`), nil, false},
		{command("output_content.delta", 1, 1, "delta", `{"stderr":"such file"}`), nil, false},
		{command("output_content.done", 1, 1, "output", `[{"stdout":"one ","stderr":"no such file"}]`), []string{"one ", "no such file"}, true},
		{command("output_content.delta", 1, 0, "delta", `{"stdout":"lines"}`), nil, false},
		{command("output_content.done", 1, 0, "output", `[{"stdout":"two lines","stderr":""}]`), []string{"two lines"}, true},
	} {
		e, err := r.Read(frameOf(t, f.Framing(""), c.payload))
		if err != nil {
			t.Fatal(err)
		}
		for i := range e.Texts {
			if run, ok := e.Run(i); ok {
				texts[run] += string(e.TextBytes(nil, e.Texts[i]))
			}
		}
		if e.Parts[0].Repeat != c.again {
			t.Errorf("%s: it repeats a text: %t, want %t", c.payload, e.Parts[0].Repeat, c.again)
		}
		var ends []string
		for run := range e.Ends() {
			ends = append(ends, texts[run])
			late, err := e.Late(run, []byte("zq"), 1<<20)
			if err != nil {
				t.Fatal(err)
			}
			out, err := late.Bytes()
			if err != nil {
				t.Fatal(err)
			}
			if at := `"command_index":` + strconv.Itoa(run.Block%itemBlocks); !strings.Contains(c.payload, at+",") || !strings.Contains(string(out), at) {
				t.Errorf("%s: the late event is %s, want one with %s", c.payload, out, at)
			}
			if again, ok := late.Run(0); !ok || again != run || late.Parts[0].Type != strings.TrimSuffix(strings.TrimSuffix(run.Type, ".stdout"), ".stderr") {
				t.Errorf("the late event of %+v is a piece of %+v in a part of the type %s", run, again, late.Parts[0].Type)
			}
		}
		if !slices.Equal(ends, c.ends) {
			t.Errorf("%s: it ends the texts %q, want %q", c.payload, ends, c.ends)
		}
	}
}

// TestLinksOfLongLists: the strings of a list that make one text take no more memory
// than what is counted for them, and so do those of an answer that has none, however many
// there are and however often they take turns.
func TestLinksOfLongLists(t *testing.T) {
	const converse = `{"output":{"message":{"content":[@]}}}`
	for _, c := range []struct {
		name string
		api  API
		// body has the part n times in the place of the @.
		body, part string
		// texts and strings are how many texts one part has of its own, and how many strings
		// of a text that all of them share.
		texts, strings int
	}{
		{"one text", APIGemini, `{"candidates":[{"content":{"parts":[@]}}]}`, `{"text":"a"}`, 0, 1},
		{"no text in two strings", APIGemini, `{"candidates":[{"content":{"parts":[@]}}]}`, `{"text":"a"},{"text":"b","thought":true}`, 2, 0},
		{"a text and what is between its strings", APIConverse, strings.Replace(converse, "@", `{"toolResult":{"content":[@]}}`, 1), `{"text":"a"},{"json":1}`, 1, 1},
		{"a text in every block", APIConverse, converse, `{"toolResult":{"content":[{"text":"a"},{"json":1},{"text":"b"}]}}`, 2, 0},
	} {
		format := Format{Dialect: v1alpha1.AIDialectGemini, API: c.api, Operation: OpGenerate}
		if c.api == APIConverse {
			format.Dialect = v1alpha1.AIDialectBedrock
		}
		for _, n := range []int{1, 2, 7, 8, 9, 100, 900, 5000} {
			body := []byte(strings.Replace(c.body, "@", strings.Repeat(c.part+",", n-1)+c.part, 1))
			e, cost, err := readCounted(t, NewReader(format, FramingNone, AnswerOptions{}), body)
			if err != nil {
				t.Fatal(err)
			}
			texts := 0
			for i := range e.Texts {
				if _, first := e.Next(i); first && answered(e, i) {
					texts++
				}
			}
			want := c.texts * n
			if c.strings > 0 {
				want++
			}
			if texts != want {
				t.Errorf("%s: %d times %s are %d texts, want %d", c.name, n, c.part, texts, want)
			}
			if _, err = NewReader(format, FramingNone, AnswerOptions{MaxCost: cost}).Read(body); err != nil {
				t.Errorf("%s: %d times %s with a budget of what they take: %v", c.name, n, c.part, err)
			}
			if _, err = NewReader(format, FramingNone, AnswerOptions{MaxCost: cost - 1}).Read(body); !errors.Is(err, jsonval.ErrTooLarge) {
				t.Errorf("%s: %d times %s with a budget of one byte less: %v, want %v", c.name, n, c.part, err, jsonval.ErrTooLarge)
			}
		}
	}
}
