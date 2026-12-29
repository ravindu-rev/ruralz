// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package dialect

import (
	"errors"
	"slices"
	"strings"
	"testing"

	"github.com/ravindu-rev/ruralz/internal/jsonval"
	"github.com/ravindu-rev/ruralz/pkg/config/v1alpha1"
)

// sideBySide is a request with texts side by side in the parts of a message.
type sideBySide struct {
	name string
	of   fixture
	body string
	// want has the texts of the request, with a bar where one goes on in another part.
	want []string
}

// The requests that a sideBySide may be.
func chatRequest() fixture     { return fixtures()[0] }
func answersRequest() fixture  { return fixtures()[2] }
func messagesRequest() fixture { return fixtures()[3] }
func geminiRequest() fixture   { return fixtures()[4] }
func converseRequest() fixture { return fixtures()[6] }
func mistralRequest() fixture  { return fixtures()[7] }
func ollamaRequest() fixture   { return fixtures()[9] }
func facadeRequest() fixture   { return fixtures()[11] }

// rowsOfParts returns requests of every API whose messages have several parts.
func rowsOfParts() []sideBySide {
	const (
		image    = `{"type":"image_url","image_url":{"url":"data:image/png;base64,QQ=="}}`
		cited    = `{"type":"reference","reference_ids":[1]}`
		inline   = `{"inlineData":{"mimeType":"image/png","data":"QQ=="}}`
		pictured = `{"image":{"format":"png","source":{"bytes":"QQ=="}}}`
		photo    = `{"type":"image","source":{"type":"base64","media_type":"image/png","data":"QQ=="}}`
	)
	list := func(parts ...string) string { return "[" + strings.Join(parts, ",") + "]" }
	chat := func(role string, parts ...string) string {
		return `{"model":"m","messages":[{"role":"` + role + `","content":` + list(parts...) + `}]}`
	}
	turns := func(messages ...string) string {
		for i, m := range messages {
			role, text, _ := strings.Cut(m, " ")
			messages[i] = `{"role":"` + role + `","content":[` + textPart(text) + `]}`
		}
		return `{"model":"m","max_tokens":1,"messages":` + list(messages...) + `}`
	}
	typed := func(typ, text string) string { return `{"type":"` + typ + `","text":"` + text + `"}` }
	refused := func(text string) string { return `{"type":"refusal","refusal":"` + text + `"}` }
	input := func(items ...string) string { return `{"model":"m","input":` + list(items...) + `}` }
	said := func(parts ...string) string { return `{"role":"user","content":` + list(parts...) + `}` }
	messages := func(blocks ...string) string {
		return `{"model":"m","max_tokens":1,"messages":[{"role":"user","content":` + list(blocks...) + `}]}`
	}
	block := func(text string) string { return `{"text":"` + text + `"}` }
	thought := func(text string) string { return `{"text":"` + text + `","thought":true}` }
	gemini := func(parts ...string) string { return `{"contents":[{"role":"user","parts":` + list(parts...) + `}]}` }
	converse := func(blocks ...string) string {
		return `{"messages":[{"role":"user","content":` + list(blocks...) + `}]}`
	}
	guarded := func(text string) string { return `{"guardContent":{"text":{"text":"` + text + `"}}}` }
	return []sideBySide{
		{"chat, one part", chatRequest(), chat("user", textPart("a")), []string{"a"}},
		{"chat, a string", chatRequest(), `{"model":"m","messages":[{"role":"user","content":"a"}]}`, []string{"a"}},
		{"chat, two parts", chatRequest(), chat("user", textPart("a"), textPart("b")), []string{"a|b"}},
		{"chat, three parts of the system prompt", chatRequest(), chat("system", textPart("a"), textPart("b"), textPart("c")), []string{"a|b|c"}},
		{"chat, an image between", chatRequest(), chat("user", textPart("a"), image, textPart("b"), textPart("c")), []string{"a", "b|c"}},
		{"chat, a part of a new type between", chatRequest(), chat("user", textPart("a"), `{"type":"new"}`, textPart("b")), []string{"a", "b"}},
		{"chat, a part without a text between", chatRequest(), chat("user", textPart("a"), `{"type":"text"}`, textPart(""), textPart("b")), []string{"a||b"}},
		{"chat, cache markers", chatRequest(), chat("user", `{"type":"text","text":"a","prompt_cache_breakpoint":{"mode":"explicit"}}`, textPart("b")), []string{"a|b"}},
		{"chat, another role", chatRequest(), turns("user a", "assistant b"), []string{"a", "b"}},
		{"chat, another message of one role", chatRequest(), turns("user a", "user b"), []string{"a", "b"}},
		{"chat, a refusal between", chatRequest(), chat("assistant", textPart("a"), `{"type":"refusal","refusal":"b"}`, `{"type":"refusal","refusal":"c"}`, textPart("d")), []string{"a", "b|c", "d"}},
		{"chat, an empty refusal between", chatRequest(), chat("assistant", textPart("a"), refused(""), textPart("b"), refused(""), refused("c"), refused(""), textPart(""), refused("d")), []string{"a|b", "", "", "c||d", ""}},
		{"chat, an empty refusal and an image between", chatRequest(), chat("assistant", textPart("a"), refused(""), image, textPart("b"), image, refused(""), textPart("c")), []string{"a", "", "b", "", "c"}},
		{"chat, a call behind", chatRequest(), `{"model":"m","messages":[{"role":"assistant","content":[` + textPart("a") + `,` + textPart("b") + `],"tool_calls":[{"id":"t","type":"function","function":{"name":"f","arguments":"{}"}}]},{"role":"assistant","content":[` + textPart("c") + `]}]}`, []string{"a|b", "{}", "c"}},
		{"chat, the result of a tool", chatRequest(), `{"model":"m","messages":[{"role":"tool","tool_call_id":"t","content":[` + textPart("a") + `,` + textPart("b") + `]}]}`, []string{"a|b"}},
		{"chat, a prediction", chatRequest(), `{"model":"m","prediction":{"type":"content","content":[` + textPart("a") + `,` + textPart("b") + `]}}`, []string{"a|b"}},
		{"facade, cache markers", facadeRequest(), chat("user", `{"type":"text","text":"a","cache_control":{"type":"ephemeral"}}`, textPart("b"), image, textPart("c")), []string{"a|b", "c"}},
		{"facade, a refusal between", facadeRequest(), chat("assistant", textPart("a"), refused("b"), textPart("c")), []string{"a", "b", "c"}},
		{"facade, an empty refusal between", facadeRequest(), chat("assistant", textPart("a"), refused(""), textPart("b")), []string{"a|b", ""}},
		{"mistral, what a text cites", mistralRequest(), chat("assistant", textPart("a"), cited, textPart("b"), cited, cited, textPart("c")), []string{"a|b|c"}},
		{"mistral, what it cites first", mistralRequest(), chat("assistant", cited, textPart("a"), image, cited, textPart("b")), []string{"a", "b"}},
		{"mistral, thoughts", mistralRequest(), chat("assistant", thinkingPart("a", "b"), thinkingPart("c"), textPart("d"), textPart("e"), thinkingPart("f")), []string{"a|b|c", "d|e", "f"}},
		{"mistral, what a thought cites", mistralRequest(), chat("assistant", `{"type":"thinking","thinking":[`+textPart("a")+`,`+cited+`,`+textPart("b")+`,{"type":"new"},`+textPart("c")+`]}`), []string{"a|b", "c"}},
		{"mistral, empty thoughts between", mistralRequest(), chat("assistant", textPart("a"), thinkingPart(""), thinkingPart(), thinkingPart("", ""), textPart("b"), thinkingPart("c"), textPart(""), thinkingPart("d")), []string{"a|b", "", "", "", "c|d", ""}},

		{"responses, three types", answersRequest(), input(said(typed("input_text", "a"), typed("output_text", "b"), typed("text", "c"))), []string{"a|b|c"}},
		{"responses, an image between", answersRequest(), input(said(typed("input_text", "a"), `{"type":"input_image","image_url":"data:image/png;base64,QQ=="}`, typed("input_text", "b"))), []string{"a", "b"}},
		{"responses, a refusal and a thought between", answersRequest(), input(said(typed("output_text", "a"), refused("b"), typed("output_text", "c"), typed("reasoning_text", "d"), typed("output_text", "e"))), []string{"a", "b", "c", "d", "e"}},
		{"responses, an empty refusal and an empty thought between", answersRequest(), input(said(typed("output_text", "a"), refused(""), typed("output_text", "b"), typed("reasoning_text", ""), typed("output_text", "c"))), []string{"a|b|c", "", ""}},
		{"responses, two items", answersRequest(), input(said(typed("input_text", "a")), said(typed("input_text", "b"))), []string{"a", "b"}},
		{
			"responses, what a text cites", answersRequest(),
			input(said(`{"type":"output_text","text":"a","annotations":[{"type":"container_file_citation","container_id":"c1","file_id":"f1","filename":"n"}],"logprobs":[{"token":"a","logprob":0}]}`, typed("output_text", "b"))),
			[]string{"a|b"},
		},
		{"responses, the result of a tool", answersRequest(), input(`{"type":"function_call_output","call_id":"t","output":[` + typed("input_text", "a") + `,` + typed("input_text", "b") + `]}`), []string{"a|b"}},
		{"responses, reasoning", answersRequest(), input(`{"type":"reasoning","id":"r","summary":[` + typed("summary_text", "a") + `,` + typed("summary_text", "b") + `],"content":[` + typed("reasoning_text", "c") + `,` + typed("reasoning_text", "d") + `]}`), []string{"a|b", "c|d"}},
		{"responses, variables of a prompt", answersRequest(), `{"model":"m","prompt":{"id":"p","variables":{"x":` + typed("input_text", "a") + `,"y":` + typed("input_text", "b") + `,"z":"c"}}}`, []string{"a", "b", "c"}},

		{"messages, two blocks", messagesRequest(), messages(textPart("a"), textPart("b")), []string{"a|b"}},
		{"messages, an image between", messagesRequest(), messages(textPart("a"), photo, textPart("b")), []string{"a", "b"}},
		{"messages, another role", messagesRequest(), turns("user a", "assistant b", "user c"), []string{"a", "b", "c"}},
		{"messages, the system prompt", messagesRequest(), `{"model":"m","max_tokens":1,"system":[{"type":"text","text":"a","cache_control":{"type":"ephemeral"}},` + textPart("b") + `],"messages":[{"role":"user","content":[` + textPart("c") + `]}]}`, []string{"a|b", "c"}},
		{
			"messages, what a text cites", messagesRequest(),
			messages(`{"type":"text","text":"a","citations":[{"type":"char_location","cited_text":"q","document_title":"t"}]}`, textPart("b")),
			[]string{"a|b"},
		},
		{
			"messages, tools", messagesRequest(),
			messages(textPart("a"), `{"type":"tool_use","id":"t","name":"f","input":{"q":"x"}}`, textPart("b"), `{"type":"tool_result","tool_use_id":"t","content":[`+textPart("c")+`,`+textPart("d")+`,`+photo+`,`+textPart("e")+`]}`, textPart("f")),
			[]string{"a", "x", "b", "c|d", "e", "f"},
		},
		{
			"messages, a document and a search result", messagesRequest(),
			messages(textPart("a"), `{"type":"document","title":"t","context":"c","source":{"type":"content","content":[`+textPart("b")+`,`+textPart("d")+`]}}`,
				textPart("e"), `{"type":"search_result","source":"s","title":"u","content":[`+textPart("g")+`,`+textPart("h")+`]}`, textPart("i")),
			[]string{"a", "t", "c", "b|d", "e", "s", "u", "g|h", "i"},
		},
		{
			"messages, thinking", messagesRequest(),
			messages(`{"type":"thinking","thinking":"a","signature":"QQ=="}`, `{"type":"thinking","thinking":"b","signature":"QQ=="}`, `{"type":"redacted_thinking","data":"QQ=="}`, `{"type":"thinking","thinking":"c","signature":"QQ=="}`, textPart("d")),
			[]string{"a|b", "c", "d"},
		},
		{
			"messages, empty thinking between", messagesRequest(),
			messages(textPart("a"), `{"type":"thinking","thinking":"","signature":"QQ=="}`, textPart("b"), `{"type":"thinking","thinking":"c","signature":"QQ=="}`, textPart("d")),
			[]string{"a|b", "", "c", "d"},
		},

		{"gemini, two parts", geminiRequest(), gemini(block("a"), block("b")), []string{"a|b"}},
		{"gemini, one part that is no list", geminiRequest(), `{"contents":{"parts":{"text":"a"}}}`, []string{"a"}},
		{"gemini, data between", geminiRequest(), gemini(block("a"), inline, block("b")), []string{"a", "b"}},
		{"gemini, thoughts between", geminiRequest(), gemini(block("a"), thought("b"), thought("c"), block("d")), []string{"a", "b|c", "d"}},
		{"gemini, empty thoughts between", geminiRequest(), gemini(block("a"), thought(""), thought(""), block("b"), thought("c"), block(""), thought("d")), []string{"a|b", "", "", "c|d", ""}},
		{"gemini, a signature between", geminiRequest(), gemini(block("a"), `{"thoughtSignature":"QQ=="}`, block("b")), []string{"a|b"}},
		{"gemini, a call between", geminiRequest(), gemini(block("a"), `{"functionCall":{"name":"f","args":{"q":"x"}}}`, block("b")), []string{"a", "x", "b"}},
		{"gemini, the system instruction", geminiRequest(), `{"systemInstruction":{"parts":[{"text":"a"},{"text":"b"}]},"contents":[{"role":"user","parts":[{"text":"c"}]},{"role":"user","parts":[{"text":"d"}]}]}`, []string{"a|b", "c", "d"}},
		{"gemini, an embedding", fixtures()[5], `{"content":{"parts":[{"text":"a"},{"text":"b"}]},"title":"t"}`, []string{"a|b", "t"}},

		{"converse, two blocks", converseRequest(), converse(block("a"), block("b")), []string{"a|b"}},
		{"converse, a cache point between", converseRequest(), converse(block("a"), `{"cachePoint":{"type":"default"}}`, block("b")), []string{"a|b"}},
		{"converse, an image between", converseRequest(), converse(block("a"), pictured, block("b")), []string{"a", "b"}},
		{"converse, what a guardrail of Bedrock looks at", converseRequest(), converse(block("a"), guarded("b"), guarded("c"), block("d")), []string{"a|b|c|d"}},
		{
			"converse, what a text cites", converseRequest(),
			converse(block("a"), `{"citationsContent":{"content":[{"text":"b"},{"text":"c"}],"citations":[{"title":"t"}]}}`, block("d")),
			[]string{"a|b|c|d"},
		},
		{"converse, the system prompt", converseRequest(), `{"system":[{"text":"a"},{"text":"b"}],"messages":[{"role":"user","content":[{"text":"c"}]}]}`, []string{"a|b", "c"}},
		{
			"converse, tools", converseRequest(),
			converse(block("a"), `{"toolUse":{"toolUseId":"t","name":"f","input":{"q":"x"}}}`, block("b"), `{"toolResult":{"toolUseId":"t","content":[{"text":"c"},{"text":"d"},{"json":{"k":"y"}},{"text":"e"}]}}`, block("f")),
			[]string{"a", "x", "b", "c|d", "y", "e", "f"},
		},
		{
			"converse, a document and a search result", converseRequest(),
			converse(block("a"), `{"document":{"context":"c","source":{"content":[{"text":"b"},{"text":"d"}]}}}`, block("e"), `{"searchResult":{"source":"s","title":"u","content":[{"text":"g"},{"text":"h"}]}}`, block("i")),
			[]string{"a", "c", "b|d", "e", "s", "u", "g|h", "i"},
		},
		{
			"converse, reasoning", converseRequest(),
			converse(`{"reasoningContent":{"reasoningText":{"text":"a","signature":"QQ=="}}}`, `{"reasoningContent":{"reasoningText":{"text":"b"}}}`, block("c")),
			[]string{"a|b", "c"},
		},
		{
			"converse, empty reasoning between", converseRequest(),
			converse(block("a"), `{"reasoningContent":{"reasoningText":{"text":"","signature":"QQ=="}}}`, guarded("b"), `{"reasoningContent":{"reasoningText":{"text":"c"}}}`, block("d")),
			[]string{"a|b", "", "c", "d"},
		},

		{"ollama, two messages", ollamaRequest(), `{"model":"m","messages":[{"role":"user","content":"a","thinking":"b"},{"role":"user","content":"c"}]}`, []string{"a", "b", "c"}},
		{"embeddings, two inputs", fixtures()[1], `{"model":"m","input":["a","b"]}`, []string{"a", "b"}},
	}
}

// TestTextsSideBySide: the texts of one kind that stand side by side in the parts of a
// message are one text (docs/architecture/06-ai-llm-gateway.md "Pattern and deny-list
// detectors"), so that a client cannot split a phrase over two parts. Anything else that
// the model reads between them ends it, and so does the end of the list. What a text cites
// does not, and neither does a cache marker or an empty text of another kind.
func TestTextsSideBySide(t *testing.T) {
	for _, c := range rowsOfParts() {
		t.Run(c.name, func(t *testing.T) {
			r, err := c.of.decode([]byte(c.body))
			if err != nil {
				t.Fatal(err)
			}
			checkContent(t, &r.Content)
			if got := spoken(&r.Content); !slices.Equal(got, c.want) {
				t.Errorf("the request has the texts %q, want %q", got, c.want)
			}
		})
	}
}

// spoken returns the texts of the messages of c, with a bar where one goes on in another
// string.
func spoken(c *Content) []string {
	var out []string
	for i := range c.Texts {
		next, first := c.Next(i)
		if !first || !answered(c, i) {
			continue
		}
		text := string(c.TextBytes(nil, c.Texts[i]))
		for ; next >= 0; next, _ = c.Next(next) {
			text += "|" + string(c.TextBytes(nil, c.Texts[next]))
		}
		out = append(out, text)
	}
	return out
}

// TestLinksOfLongRows: what says that the parts of a message are one text takes no more
// memory than what is counted for it, however many parts there are, and a message with one
// part takes none.
func TestLinksOfLongRows(t *testing.T) {
	const image = `{"type":"image_url","image_url":{"url":"data:,x"}}`
	f := chatRequest()
	e, err := Match(f.dialect, "POST", f.path)
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct {
		name, part string
		links      int // how many of them each part has
	}{
		{"side by side", textPart("a"), 1},
		{"an image between", textPart("a") + "," + image, 0},
		{"in twos", textPart("a") + "," + textPart("b") + "," + image, 2},
	} {
		for _, n := range []int{1, 2, 7, 8, 9, 100, 900, 5000} {
			body := []byte(`{"model":"m","messages":[{"role":"user","content":[` + strings.Repeat(c.part+",", n-1) + c.part + `]}]}`)
			r, cost, err := decodeCounted(t, e, false, body)
			if err != nil {
				t.Fatal(err)
			}
			want := n * c.links
			if want == 1 {
				want = 0
			}
			if len(r.links) != want {
				t.Errorf("%s: %d times %s have %d links, want %d", c.name, n, c.part, len(r.links), want)
			}
			in := Input{Method: "POST", Path: f.path, Body: body}
			if _, err = Decode(v1alpha1.AIDialectOpenAI, in, Options{MaxCost: cost}); err != nil {
				t.Errorf("%s: %d times %s with a budget of what they take: %v", c.name, n, c.part, err)
			}
			if _, err = Decode(v1alpha1.AIDialectOpenAI, in, Options{MaxCost: cost - 1}); !errors.Is(err, jsonval.ErrTooLarge) {
				t.Errorf("%s: %d times %s with a budget of one byte less: %v, want %v", c.name, n, c.part, err, jsonval.ErrTooLarge)
			}
		}
	}
}
