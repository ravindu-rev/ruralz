// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package dialect

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/ravindu-rev/ruralz/internal/jsonval"
	"github.com/ravindu-rev/ruralz/pkg/config/v1alpha1"
)

// facadeAnswers returns the fixtures of the answers that a call of the façade
// can get for a client of Chat Completions.
func facadeAnswers() []answerFixture {
	var out []answerFixture
	for _, f := range answerFixtures() {
		// It speaks Responses to an OpenAI for a client of that alone, never InvokeModel or
		// the native API of Ollama, and asks Gemini for server-sent events, with whole
		// arguments of the calls.
		if f.api != APIResponses && f.api != APIInvoke && f.api != APIOllama && f.framing() != FramingArray && !strings.Contains(f.file, "-partial.") {
			out = append(out, f)
		}
	}
	return out
}

// options returns those of the Node for an answer.
func options() TranslatorOptions {
	return TranslatorOptions{ID: "chatcmpl-node-1", Created: time.Unix(1767225600, 0)}
}

// asked returns the format of the answer for a client that wants a stream, or
// none.
func (f answerFixture) asked(stream bool) Format {
	out := f.format()
	out.Stream, out.model = stream, "provider-model"
	if f.operation == OpEmbed {
		out.texts = 2
	}
	if f.file == "gemini-embed.json" {
		out.texts = 1
	}
	return out
}

// answerOf returns the format in which a dialect answers a chat of the façade.
func answerOf(d v1alpha1.AIDialect, stream bool) Format {
	to := translated(Endpoint{Dialect: d, Operation: OpGenerate})
	return Format{Dialect: d, API: to.API, Operation: OpGenerate, Stream: stream, model: "provider-model"}
}

// asking is a client of the façade that waits for an answer: how the provider gives it,
// and what the Node says of it.
type asking struct {
	name   string
	format Format
	o      TranslatorOptions
}

// askings returns a client of every API that the façade translates the answers of the
// dialect d into.
func askings(tb testing.TB, d v1alpha1.AIDialect, stream bool) []asking {
	tb.Helper()
	fields := ""
	if stream {
		fields = asStream
	}
	f, o := responding(tb, targetOf(d), weather(reasoned+fields))
	return []asking{{"Chat Completions", answerOf(d, stream), options()}, {"Responses", f, o}}
}

// dumpTranslation writes down everything that a client gets for the frames of
// an answer, and what the Node learns of it.
func dumpTranslation(tb testing.TB, f Format, framing Framing, body []byte, o TranslatorOptions) string {
	tb.Helper()
	var b strings.Builder
	t := NewTranslator(f, framing, o)
	show := func(events []*Event, err error) {
		if err != nil {
			fmt.Fprintf(&b, "\terror %v\n", err)
			return
		}
		for _, e := range events {
			switch {
			case e.Failure != nil:
				fmt.Fprintf(&b, "\tfailure %s, status %d, code %q\n", e.Failure.Class, e.Failure.Status, e.Failure.Code)
			case e.Hidden:
				b.WriteString("\thidden\n")
			default:
				out, err := e.Bytes()
				if err != nil {
					tb.Fatal(err)
				}
				fmt.Fprintf(&b, "\t%s\n", bytes.ReplaceAll(bytes.TrimRight(out, "\n"), []byte("\n"), []byte("\n\t")))
			}
			if e.Commits {
				b.WriteString("\t\tcommits\n")
			}
			for piece, end := range e.Output() {
				fmt.Fprintf(&b, "\t\toutput %q, end %v\n", piece, end)
			}
		}
	}
	for i, frame := range frames(tb, framing, body) {
		name := ""
		if opened, err := openFrame(framing, frame, new(budget)); err == nil {
			name = " " + opened.name
		}
		fmt.Fprintf(&b, "frame %d%s\n", i, strings.TrimRight(name, " "))
		show(t.Read(frame))
	}
	b.WriteString("end\n")
	show(t.Close())
	dumpOutcome(&b, t.Outcome())
	return b.String()
}

// TestTranslatorFixtures compares what the client of the façade gets for the
// documented answers of every dialect with golden files: a stream as a stream,
// and a document both as a document and as a stream.
func TestTranslatorFixtures(t *testing.T) {
	for _, f := range facadeAnswers() {
		t.Run(f.file, func(t *testing.T) {
			var b strings.Builder
			for _, stream := range []bool{false, true} {
				if !stream && f.framing() != FramingNone || stream && f.operation != OpGenerate {
					continue
				}
				fmt.Fprintf(&b, "stream %v\n%s\n", stream, dumpTranslation(t, f.asked(stream), f.framing(), f.body(t), options()))
			}
			golden(t, []byte(b.String()), "facade", "answers", f.file+".txt")
		})
	}
}

// translation returns the events that a client gets for the payloads of an
// answer, those at its end included, and the Translator behind them. A stream
// has a payload for each of its events, and a document is one.
func translation(tb testing.TB, f Format, framing Framing, o TranslatorOptions, payloads ...string) ([]*Event, *Translator) {
	tb.Helper()
	t := NewTranslator(f, framing, o)
	var out []*Event
	for _, p := range payloads {
		events, err := t.Read(frameOf(tb, framing, p))
		if err != nil {
			tb.Fatalf("%s: %v", p, err)
		}
		out = append(out, events...)
	}
	events, err := t.Close()
	if err != nil {
		tb.Fatal(err)
	}
	return append(out, events...), t
}

// The types of an answer as the SDKs of OpenAI define them
// (https://github.com/openai/openai-python/blob/main/src/openai/types/chat/chat_completion.py,
// https://github.com/openai/openai-python/blob/main/src/openai/types/chat/chat_completion_chunk.py).
type (
	sdkAnswer struct {
		ID                string          `json:"id"`
		Object            string          `json:"object"`
		Created           int64           `json:"created"`
		Model             string          `json:"model"`
		ServiceTier       string          `json:"service_tier"`
		SystemFingerprint string          `json:"system_fingerprint"`
		Choices           []sdkChoice     `json:"choices"`
		Usage             json.RawMessage `json:"usage"`
	}
	sdkChoice struct {
		Index        *int         `json:"index"`
		Message      *sdkMessage  `json:"message"`
		Delta        *sdkMessage  `json:"delta"`
		Logprobs     *sdkLogprobs `json:"logprobs"`
		FinishReason *string      `json:"finish_reason"`
	}
	sdkMessage struct {
		Role         string       `json:"role"`
		Content      *string      `json:"content"`
		Refusal      *string      `json:"refusal"`
		ToolCalls    []sdkCall    `json:"tool_calls"`
		FunctionCall *sdkFunction `json:"function_call"`
	}
	sdkCall struct {
		Index    *int        `json:"index"`
		ID       string      `json:"id"`
		Type     string      `json:"type"`
		Function sdkFunction `json:"function"`
		Extra    *struct {
			Google struct {
				Signature string `json:"thought_signature"`
			} `json:"google"`
		} `json:"extra_content"`
	}
	sdkFunction struct {
		Name      *string `json:"name"`
		Arguments *string `json:"arguments"`
	}
	sdkLogprobs struct {
		Content []sdkToken `json:"content"`
		Refusal []sdkToken `json:"refusal"`
	}
	sdkToken struct {
		Token   *string    `json:"token"`
		Logprob *float64   `json:"logprob"`
		Bytes   []int      `json:"bytes"`
		Top     []sdkToken `json:"top_logprobs"`
	}
)

// reply is an answer of the façade once a client has read all of it: that of a
// document, or what the chunks of a stream add up to.
type reply struct {
	Head          string
	Text, Refusal string
	Calls         []replyCall
	// Function is the call of a client that offers functions, as before OpenAI
	// had tools.
	Function *replyCall
	Finish   string
	Tokens   []string
	Usage    string
}

// replyCall is a call of a tool in a reply.
type replyCall struct{ ID, Name, Arguments, Signature string }

// client reads an answer of the façade event by event, as strictly as no SDK
// does: whatever OpenAI would not send is an error.
type client struct {
	reply
	document, done bool
	// loose is set for an answer in which characters may be cut in two.
	loose bool
	said  []string
}

// wrong records what an event has that OpenAI would not send.
func (c *client) wrong(format string, args ...any) {
	c.said = append(c.said, fmt.Sprintf(format, args...))
}

// read reads a document or an event of a stream.
func (c *client) read(frame []byte) {
	if c.done || c.document {
		c.wrong("%q comes after the end", frame)
	}
	text, chunk := bytes.CutPrefix(frame, []byte("data: "))
	if c.document = !chunk; chunk {
		var ended bool
		if text, ended = bytes.CutSuffix(text, []byte("\n\n")); !ended || bytes.ContainsAny(text, "\r\n") {
			c.wrong("%q is no event of one line", frame)
		}
		if string(text) == "[DONE]" {
			if c.done = true; c.Finish == "" {
				c.wrong("the stream ends without a reason")
			}
			return
		}
	}
	if err := jsonval.Validate(text, jsonval.ScanOptions{}); err != nil && (!c.loose || !errors.Is(err, jsonval.ErrInvalidUTF8) && !errors.Is(err, jsonval.ErrSurrogate)) {
		c.wrong("%q: %v", text, err)
	}
	var a sdkAnswer
	d := json.NewDecoder(bytes.NewReader(text))
	d.DisallowUnknownFields()
	if err := d.Decode(&a); err != nil {
		c.wrong("%q: %v", text, err)
		return
	}
	first := c.Head == ""
	head := fmt.Sprintf("%s %d %s %s %s", a.ID, a.Created, a.Model, a.ServiceTier, a.SystemFingerprint)
	if first {
		c.Head = head
	}
	want := "chat.completion"
	if chunk {
		want = "chat.completion.chunk"
	}
	if head != c.Head || a.Object != want {
		c.wrong("%q has the head %s of a %s, want %s of a %s", text, head, a.Object, c.Head, want)
	}
	switch usage := string(a.Usage); {
	case usage == "" || usage == "null" && chunk:
	case chunk && (len(a.Choices) > 0 || c.Finish == ""):
		c.wrong("%q has the usage before the end", text)
	default:
		c.Usage = usage
	}
	switch {
	case len(a.Choices) == 1:
		c.choice(&a.Choices[0], chunk, first)
	case !chunk || len(a.Choices) > 1 || c.Usage == "":
		c.wrong("%q has %d choices", text, len(a.Choices))
	}
}

// choice reads the one choice of a document or a chunk.
func (c *client) choice(in *sdkChoice, chunk, first bool) {
	if c.Finish != "" {
		c.wrong("a choice goes on after its end")
	}
	if in.FinishReason != nil {
		c.Finish = *in.FinishReason
	} else if !chunk {
		c.wrong("a document has no finish_reason")
	}
	m := in.Message
	if chunk {
		m = in.Delta
	}
	if in.Index == nil || *in.Index != 0 || m == nil || in.Message != nil && in.Delta != nil {
		c.wrong("a choice has no number or no message: %+v", in)
		return
	}
	if says := m.Role == "assistant"; says != (first || !chunk) || m.Role != "" && !says {
		c.wrong("the role is %q", m.Role)
	}
	if m.Content != nil {
		c.Text += *m.Content
	}
	if m.Refusal != nil {
		c.Refusal += *m.Refusal
	}
	if !chunk && m.Content == nil && m.Refusal == nil && len(m.ToolCalls) == 0 && m.FunctionCall == nil {
		c.wrong("a message has nothing in it")
	}
	for i := range m.ToolCalls {
		c.call(&m.ToolCalls[i], chunk)
	}
	if f := m.FunctionCall; f != nil {
		if (f.Name != nil) != (c.Function == nil) || f.Arguments == nil {
			c.wrong("the function_call is %+v", f)
			return
		}
		if c.Function == nil {
			c.Function = &replyCall{Name: *f.Name}
		}
		c.Function.Arguments += *f.Arguments
	}
	if l := in.Logprobs; l != nil {
		if len(l.Content) == 0 || l.Refusal != nil {
			c.wrong("the logprobs are %+v", l)
		}
		for i := range l.Content {
			c.Tokens = append(c.Tokens, c.token(&l.Content[i], true))
		}
	}
}

// call reads a call of a tool, or what a chunk adds to one.
func (c *client) call(in *sdkCall, chunk bool) {
	at := len(c.Calls)
	if chunk {
		if in.Index == nil || *in.Index < 0 || *in.Index > at {
			c.wrong("a call has the number %v, and there are %d", in.Index, at)
			return
		}
		at = *in.Index
	} else if in.Index != nil {
		c.wrong("a call in a document has a number")
	}
	if starts := at == len(c.Calls); starts != (in.ID != "") || starts != (in.Type == "function") || starts != (in.Function.Name != nil) || in.Function.Arguments == nil {
		c.wrong("call %d of %d is %+v", at, len(c.Calls), in)
		return
	}
	if at == len(c.Calls) {
		c.Calls = append(c.Calls, replyCall{ID: in.ID, Name: *in.Function.Name})
	}
	c.Calls[at].Arguments += *in.Function.Arguments
	if in.Extra != nil {
		c.Calls[at].Signature = in.Extra.Google.Signature
	}
}

// token returns a token with its log probability, and those that were likely in
// its place.
func (c *client) token(in *sdkToken, lists bool) string {
	if in.Token == nil || in.Logprob == nil || lists != (in.Top != nil) {
		c.wrong("a token is %+v", in)
		return ""
	}
	out := fmt.Sprintf("%q %v %v", *in.Token, *in.Logprob, in.Bytes)
	for i := range in.Top {
		out += " | " + c.token(&in.Top[i], false)
	}
	return out
}

// readReply returns what a client makes of the events of an answer, and what
// it finds wrong with them.
func readReply(tb testing.TB, events []*Event) (reply, []string) {
	tb.Helper()
	var c client
	for _, e := range events {
		if e.Hidden {
			continue
		}
		frame, err := e.Bytes()
		if err != nil {
			tb.Fatal(err)
		}
		c.read(frame)
	}
	if c.Head != "" && !c.document && !c.done {
		c.wrong("the stream does not end")
	}
	for i, call := range c.Calls {
		if err := jsonval.Validate([]byte(call.Arguments), jsonval.ScanOptions{}); err != nil {
			c.wrong("the arguments of call %d are %q: %v", i, call.Arguments, err)
		}
	}
	return c.reply, c.said
}

// checkReply compares what a client gets with want.
func checkReply(t *testing.T, name string, events []*Event, want reply) {
	t.Helper()
	got, wrong := readReply(t, events)
	for _, w := range wrong {
		t.Errorf("%s: %s", name, w)
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("%s: the client has\n%+v, want\n%+v", name, got, want)
	}
}

// answering is what a model says in the format of one dialect, both as a stream
// and as a document.
type answering struct {
	dialect  v1alpha1.AIDialect
	stream   []string
	document string
	want     reply
}

// answers returns the same answer from every dialect that the façade
// translates: the model thinks, says something, and calls two functions of the
// client, the first without arguments. Beside that it uses what tools and
// notes its provider has.
func answers() []answering {
	const (
		node     = "chatcmpl-node-1 1767225600"
		text     = "It is \"18 °C\"\nin Porto 🌤."
		weather  = `{"city":"Por\"to","days":[1,2]}`
		used     = `{"prompt_tokens":16,"completion_tokens":30,"total_tokens":46,"prompt_tokens_details":{"cached_tokens":4,"cache_write_tokens":2},"completion_tokens_details":{"reasoning_tokens":9}}`
		usedRead = `{"prompt_tokens":16,"completion_tokens":30,"total_tokens":46,"prompt_tokens_details":{"cached_tokens":4,"cache_write_tokens":0},"completion_tokens_details":{"reasoning_tokens":9}}`
	)
	calls := func(first, second, signature string) []replyCall {
		return []replyCall{{first, "get_time", "{}", signature}, {second, "get_weather", weather, ""}}
	}
	made := func(id string) (string, string) {
		o := options()
		o.ID = id
		t := NewTranslator(answerOf(v1alpha1.AIDialectGemini, false), FramingNone, o)
		var w writer
		t.makeID(&w, "call_", 0)
		return string(w.buf), strings.TrimSuffix(string(w.buf), "0") + "1"
	}
	one, two := made("resp-1")
	return []answering{
		{
			dialect: v1alpha1.AIDialectAnthropic,
			stream: []string{
				`{"type":"message_start","message":{"id":"msg_1","type":"message","role":"assistant","model":"claude-opus-5-6","content":[],"stop_reason":null,"usage":{"input_tokens":10,"cache_read_input_tokens":4,"cache_creation_input_tokens":2,"output_tokens":1}}}`,
				`{"type":"ping"}`,
				`{"type":"content_block_start","index":0,"content_block":{"type":"thinking","thinking":"","signature":""}}`,
				`{"type":"content_block_delta","index":0,"delta":{"type":"thinking_delta","thinking":"Let me see."}}`,
				`{"type":"content_block_delta","index":0,"delta":{"type":"signature_delta","signature":"c2ln"}}`,
				`{"type":"content_block_stop","index":0}`,
				`{"type":"content_block_start","index":1,"content_block":{"type":"text","text":""}}`,
				`{"type":"content_block_delta","index":1,"delta":{"type":"text_delta","text":"It is \"18 "}}`,
				`{"type":"content_block_delta","index":1,"delta":{"type":"text_delta","text":"\u00b0C\"\nin Porto \ud83c\udf24"}}`,
				`{"type":"content_block_stop","index":1}`,
				`{"type":"content_block_start","index":2,"content_block":{"type":"server_tool_use","id":"srvtoolu_1","name":"web_search","input":{}}}`,
				`{"type":"content_block_delta","index":2,"delta":{"type":"input_json_delta","partial_json":"{\"query\":\"Porto\"}"}}`,
				`{"type":"content_block_stop","index":2}`,
				`{"type":"content_block_start","index":3,"content_block":{"type":"web_search_tool_result","tool_use_id":"srvtoolu_1","content":[{"type":"web_search_result","title":"Porto today","url":"https://weather.example"}]}}`,
				`{"type":"content_block_stop","index":3}`,
				`{"type":"content_block_start","index":4,"content_block":{"type":"text","text":"."}}`,
				`{"type":"content_block_stop","index":4}`,
				`{"type":"content_block_start","index":5,"content_block":{"type":"tool_use","id":"toolu_1","name":"get_time","input":{}}}`,
				`{"type":"content_block_delta","index":5,"delta":{"type":"input_json_delta","partial_json":""}}`,
				`{"type":"content_block_stop","index":5}`,
				`{"type":"content_block_start","index":6,"content_block":{"type":"tool_use","id":"toolu_2","name":"get_weather","input":{}}}`,
				`{"type":"content_block_delta","index":6,"delta":{"type":"input_json_delta","partial_json":"{\"city\":\"Por\\"}}`,
				`{"type":"content_block_delta","index":6,"delta":{"type":"input_json_delta","partial_json":"\"to\",\"days\":[1,"}}`,
				`{"type":"content_block_delta","index":6,"delta":{"type":"input_json_delta","partial_json":"2]}"}}`,
				`{"type":"content_block_stop","index":6}`,
				`{"type":"message_delta","delta":{"stop_reason":"tool_use","stop_sequence":null},"usage":{"output_tokens":30,"output_tokens_details":{"thinking_tokens":9}}}`,
				`{"type":"message_stop"}`,
			},
			document: `{"id":"msg_1","type":"message","role":"assistant","model":"claude-opus-5-6","content":[
				{"type":"thinking","thinking":"Let me see.","signature":"c2ln"},
				{"type":"text","text":"It is \"18 \u00b0C\"\nin Porto \ud83c\udf24","citations":[{"type":"web_search_result_location","cited_text":"18 degrees","title":"Porto today","url":"https://weather.example"}]},
				{"type":"server_tool_use","id":"srvtoolu_1","name":"web_search","input":{"query":"Porto"}},
				{"type":"web_search_tool_result","tool_use_id":"srvtoolu_1","content":[{"type":"web_search_result","title":"Porto today","url":"https://weather.example"}]},
				{"type":"text","text":"."},
				{"type":"tool_use","id":"toolu_1","name":"get_time","input":{ }},
				{"type":"tool_use","id":"toolu_2","name":"get_weather","input":{ "city" : "Por\"to", "days" : [1, 2] }}],
				"stop_reason":"tool_use","stop_sequence":null,"usage":{"input_tokens":10,"cache_read_input_tokens":4,"cache_creation_input_tokens":2,"output_tokens":30,"output_tokens_details":{"thinking_tokens":9}}}`,
			want: reply{Head: "msg_1 1767225600 claude-opus-5-6  ", Text: text, Calls: calls("toolu_1", "toolu_2", ""), Finish: "tool_calls", Usage: used},
		},
		{
			dialect: v1alpha1.AIDialectGemini,
			stream: []string{
				`{"candidates":[{"content":{"role":"model","parts":[{"text":"Let me see.","thought":true}]},"index":0}],"modelVersion":"gemini-3.5-flash","responseId":"resp-1","usageMetadata":{"promptTokenCount":16}}`,
				`{"candidates":[{"content":{"role":"model","parts":[{"text":"It is \"18 "},{"text":"\u00b0C\"\nin Porto "}]},"index":0}],"modelVersion":"gemini-3.5-flash","responseId":"resp-1"}`,
				`{"candidates":[{"content":{"role":"model","parts":[{"text":"🌤."},{"toolCall":{"toolType":"GOOGLE_SEARCH","args":{"q":"Porto"},"id":"s1"}},{"functionCall":{"name":"get_time","args":{}},"thoughtSignature":"c2ln"}]},"index":0}],"modelVersion":"gemini-3.5-flash","responseId":"resp-1"}`,
				`{"candidates":[{"content":{"role":"model","parts":[{"functionCall":{"name":"get_weather","args":{"city":"Por\"to","days":[1,2]}}}]},"finishReason":"STOP","index":0}],"modelVersion":"gemini-3.5-flash","responseId":"resp-1","usageMetadata":{"promptTokenCount":16,"cachedContentTokenCount":4,"candidatesTokenCount":21,"thoughtsTokenCount":9}}`,
			},
			document: `{"candidates":[{"content":{"role":"model","parts":[
				{"text":"Let me see.","thought":true},
				{"text":"It is \"18 \u00b0C\"\nin Porto 🌤"},
				{"toolCall":{"toolType":"GOOGLE_SEARCH","args":{"q":"Porto"},"id":"s1"}},
				{"text":"."},
				{"functionCall":{"name":"get_time"},"thoughtSignature":"c2ln"},
				{"functionCall":{"name":"get_weather","args":{ "city" : "Por\"to", "days" : [1, 2] }}}]},
				"finishReason":"STOP","index":0}],"modelVersion":"gemini-3.5-flash","responseId":"resp-1",
				"usageMetadata":{"promptTokenCount":16,"cachedContentTokenCount":4,"candidatesTokenCount":21,"thoughtsTokenCount":9}}`,
			want: reply{Head: "resp-1 1767225600 gemini-3.5-flash  ", Text: text, Calls: calls(one, two, "c2ln"), Finish: "tool_calls", Usage: usedRead},
		},
		{
			dialect: v1alpha1.AIDialectBedrock,
			stream: []string{
				`messageStart {"role":"assistant","p":"abcd"}`,
				`contentBlockDelta {"contentBlockIndex":0,"delta":{"reasoningContent":{"text":"Let me see."}}}`,
				`contentBlockDelta {"contentBlockIndex":0,"delta":{"reasoningContent":{"signature":"c2ln"}}}`,
				`contentBlockStop {"contentBlockIndex":0}`,
				`contentBlockDelta {"contentBlockIndex":1,"delta":{"text":"It is \"18 "}}`,
				`contentBlockDelta {"contentBlockIndex":1,"delta":{"text":"\u00b0C\"\nin Porto 🌤."}}`,
				`contentBlockStop {"contentBlockIndex":1}`,
				`contentBlockStart {"contentBlockIndex":2,"start":{"toolUse":{"toolUseId":"srv_1","name":"nova_grounding","type":"server_tool_use"}}}`,
				`contentBlockDelta {"contentBlockIndex":2,"delta":{"toolUse":{"input":"{\"q\":1}"}}}`,
				`contentBlockStop {"contentBlockIndex":2}`,
				`contentBlockStart {"contentBlockIndex":3,"start":{"toolUse":{"toolUseId":"tooluse_1","name":"get_time"}}}`,
				`contentBlockStop {"contentBlockIndex":3}`,
				`contentBlockStart {"contentBlockIndex":4,"start":{"toolUse":{"toolUseId":"tooluse_2","name":"get_weather"}}}`,
				`contentBlockDelta {"contentBlockIndex":4,"delta":{"toolUse":{"input":"{\"city\":\"Por\\\"to\""}}}`,
				`contentBlockDelta {"contentBlockIndex":4,"delta":{"toolUse":{"input":",\"days\":[1,2]}"}}}`,
				`contentBlockStop {"contentBlockIndex":4}`,
				`messageStop {"stopReason":"tool_use"}`,
				`metadata {"usage":{"inputTokens":10,"outputTokens":30,"totalTokens":46,"cacheReadInputTokens":4,"cacheWriteInputTokens":2},"metrics":{"latencyMs":551}}`,
			},
			document: `{"output":{"message":{"role":"assistant","content":[
				{"reasoningContent":{"reasoningText":{"text":"Let me see.","signature":"c2ln"}}},
				{"text":"It is \"18 \u00b0C\"\nin Porto 🌤."},
				{"toolUse":{"toolUseId":"srv_1","name":"nova_grounding","type":"server_tool_use","input":{"q":1}}},
				{"toolUse":{"toolUseId":"tooluse_1","name":"get_time","input":{}}},
				{"toolUse":{"toolUseId":"tooluse_2","name":"get_weather","input":{ "city" : "Por\"to", "days" : [1, 2] }}}]}},
				"stopReason":"tool_use","usage":{"inputTokens":10,"outputTokens":30,"totalTokens":46,"cacheReadInputTokens":4,"cacheWriteInputTokens":2},"metrics":{"latencyMs":551}}`,
			want: reply{
				Head: node + " provider-model  ", Text: text, Calls: calls("tooluse_1", "tooluse_2", ""), Finish: "tool_calls",
				Usage: strings.Replace(used, `"reasoning_tokens":9`, `"reasoning_tokens":0`, 1),
			},
		},
		{
			dialect: v1alpha1.AIDialectMistral,
			stream: []string{
				`{"id":"cmpl-1","object":"chat.completion.chunk","created":1790000000,"model":"mistral-large-latest","choices":[{"index":0,"delta":{"role":"assistant","content":""},"finish_reason":null}]}`,
				`{"id":"cmpl-1","object":"chat.completion.chunk","created":1790000000,"model":"mistral-large-latest","choices":[{"index":0,"delta":{"content":[{"type":"thinking","thinking":[{"type":"text","text":"Let me see."}]}]},"finish_reason":null}]}`,
				`{"id":"cmpl-1","object":"chat.completion.chunk","created":1790000000,"model":"mistral-large-latest","choices":[{"index":0,"delta":{"content":[{"type":"text","text":"It is \"18 "},{"type":"text","text":"\u00b0C\""}]},"finish_reason":null}]}`,
				`{"id":"cmpl-1","object":"chat.completion.chunk","created":1790000000,"model":"mistral-large-latest","choices":[{"index":0,"delta":{"content":"\nin Porto 🌤."},"finish_reason":null}]}`,
				`{"id":"cmpl-1","object":"chat.completion.chunk","created":1790000000,"model":"mistral-large-latest","choices":[{"index":0,"delta":{"tool_calls":[{"id":"D681PevKs","function":{"name":"get_time","arguments":"{}"},"index":0},{"id":"E792QfwLt","function":{"name":"get_weather","arguments":"{\"city\":\"Por\\\"to\",\"days\":[1,2]}"},"index":1}]},"finish_reason":"tool_calls"}],"usage":{"prompt_tokens":16,"total_tokens":46,"completion_tokens":30,"prompt_tokens_details":{"cached_tokens":4},"completion_tokens_details":{"reasoning_tokens":9}}}`,
				`[DONE]`,
			},
			document: `{"id":"cmpl-1","object":"chat.completion","created":1790000000,"model":"mistral-large-latest","choices":[{"index":0,"message":{"role":"assistant",
				"content":[{"type":"thinking","thinking":[{"type":"text","text":"Let me see."}]},{"type":"text","text":"It is \"18 \u00b0C\""},{"type":"text","text":"\nin Porto 🌤."}],
				"tool_calls":[{"id":"D681PevKs","function":{"name":"get_time","arguments":{}}},{"id":"E792QfwLt","function":{"name":"get_weather","arguments":{ "city" : "Por\"to", "days" : [1, 2] }}}]},
				"finish_reason":"tool_calls"}],"usage":{"prompt_tokens":16,"total_tokens":46,"completion_tokens":30,"prompt_tokens_details":{"cached_tokens":4},"completion_tokens_details":{"reasoning_tokens":9}}}`,
			want: reply{Head: "cmpl-1 1790000000 mistral-large-latest  ", Text: text, Calls: calls("D681PevKs", "E792QfwLt", ""), Finish: "tool_calls", Usage: usedRead},
		},
		{
			dialect: v1alpha1.AIDialectOllama,
			stream: []string{
				`{"id":"chatcmpl-7","object":"chat.completion.chunk","created":1790000001,"model":"llama4","system_fingerprint":"fp_ollama","choices":[{"index":0,"delta":{"role":"assistant","content":"","reasoning":"Let me see."},"finish_reason":null}]}`,
				`{"id":"chatcmpl-7","object":"chat.completion.chunk","created":1790000001,"model":"llama4","system_fingerprint":"fp_ollama","choices":[{"index":0,"delta":{"role":"assistant","content":"It is \"18 \u00b0C\"\n"},"finish_reason":null}]}`,
				`{"id":"chatcmpl-7","object":"chat.completion.chunk","created":1790000001,"model":"llama4","system_fingerprint":"fp_ollama","choices":[{"index":0,"delta":{"role":"assistant","content":"in Porto 🌤."},"finish_reason":null}]}`,
				`{"id":"chatcmpl-7","object":"chat.completion.chunk","created":1790000001,"model":"llama4","system_fingerprint":"fp_ollama","choices":[{"index":0,"delta":{"role":"assistant","content":"","tool_calls":[{"id":"call_a","index":0,"type":"function","function":{"name":"get_time","arguments":"{}"}}]},"finish_reason":null}]}`,
				`{"id":"chatcmpl-7","object":"chat.completion.chunk","created":1790000001,"model":"llama4","system_fingerprint":"fp_ollama","choices":[{"index":0,"delta":{"role":"assistant","content":"","tool_calls":[{"id":"call_b","index":1,"type":"function","function":{"name":"get_weather","arguments":"{\"city\":\"Por\\\"to\",\"days\":[1,2]}"}}]},"finish_reason":null}]}`,
				`{"id":"chatcmpl-7","object":"chat.completion.chunk","created":1790000001,"model":"llama4","system_fingerprint":"fp_ollama","choices":[{"index":0,"delta":{"role":"assistant","content":""},"finish_reason":"tool_calls"}]}`,
				`{"id":"chatcmpl-7","object":"chat.completion.chunk","created":1790000001,"model":"llama4","system_fingerprint":"fp_ollama","choices":[],"usage":{"prompt_tokens":16,"completion_tokens":30,"total_tokens":46}}`,
				`[DONE]`,
			},
			document: `{"id":"chatcmpl-7","object":"chat.completion","created":1790000001,"model":"llama4","system_fingerprint":"fp_ollama","choices":[{"index":0,"message":{"role":"assistant","content":"It is \"18 \u00b0C\"\nin Porto 🌤.","reasoning":"Let me see.",
				"tool_calls":[{"id":"call_a","index":0,"type":"function","function":{"name":"get_time","arguments":"{}"}},{"id":"call_b","index":1,"type":"function","function":{"name":"get_weather","arguments":"{\"city\":\"Por\\\"to\",\"days\":[1,2]}"}}]},
				"finish_reason":"tool_calls"}],"usage":{"prompt_tokens":16,"completion_tokens":30,"total_tokens":46}}`,
			want: reply{
				Head: "chatcmpl-7 1790000001 llama4  fp_ollama", Text: text, Calls: calls("call_a", "call_b", ""), Finish: "tool_calls",
				Usage: `{"prompt_tokens":16,"completion_tokens":30,"total_tokens":46,"prompt_tokens_details":{"cached_tokens":0,"cache_write_tokens":0},"completion_tokens_details":{"reasoning_tokens":0}}`,
			},
		},
	}
}

// TestTranslatedAnswers: an answer reads the same to the client whatever dialect
// it comes from, and whether the provider and the client stream it or not.
func TestTranslatedAnswers(t *testing.T) {
	for _, a := range answers() {
		stream := answerOf(a.dialect, true)
		events, _ := translation(t, stream, stream.Framing(""), options(), a.stream...)
		checkReply(t, string(a.dialect)+", a stream", events, a.want)
		events, _ = translation(t, stream, FramingNone, options(), a.document)
		checkReply(t, string(a.dialect)+", a document as a stream", events, a.want)
		events, tr := translation(t, answerOf(a.dialect, false), FramingNone, options(), a.document)
		checkReply(t, string(a.dialect)+", a document", events, a.want)
		if o := tr.Outcome(); o.Stop != StopTool || !o.HasContent || !o.Complete() || o.Refused() {
			t.Errorf("%s: the outcome is %+v", a.dialect, o)
		}

		// A client that does not ask for the usage gets nothing of it, and the
		// Node has it all the same.
		stream.HideUsage = true
		without := a.want
		without.Usage = ""
		for _, framing := range []Framing{stream.Framing(""), FramingNone} {
			payloads := a.stream
			if framing == FramingNone {
				payloads = []string{a.document}
			}
			events, tr = translation(t, stream, framing, options(), payloads...)
			checkReply(t, string(a.dialect)+", without the usage", events, without)
			for _, e := range events {
				if out, _ := e.Bytes(); !e.Hidden && bytes.Contains(out, []byte(`"usage"`)) {
					t.Errorf("%s: %s speaks of the usage", a.dialect, out)
				}
			}
			if u, state := tr.Outcome().Usage(); state != UsageFinal || u.AllInput() != 16 || u.Output != 30 {
				t.Errorf("%s: the Node has the usage %+v, %s", a.dialect, u, state)
			}
		}
	}
}

// TestThoughtInAString: a thought that a provider gives as a string, where its API has a
// list, is no part of the answer. A client of Chat Completions gets nothing of it, and one
// of Responses has it in the summary that it asks for.
func TestThoughtInAString(t *testing.T) {
	const (
		d        = v1alpha1.AIDialectMistral
		thinking = `{"type":"thinking","thinking":"a thought"}`
		text     = `{"type":"text","text":"Well."}`
		document = `{"id":"x","choices":[{"index":0,"message":{"role":"assistant","content":[` + thinking + `,` + text + `]},"finish_reason":"stop"}]}`
	)
	stream := []string{
		`{"id":"x","choices":[{"index":0,"delta":{"role":"assistant","content":[` + thinking + `]},"finish_reason":null}]}`,
		`{"id":"x","choices":[{"index":0,"delta":{"content":[` + text + `]},"finish_reason":"stop"}]}`,
		`[DONE]`,
	}
	for _, c := range []struct {
		name     string
		stream   bool
		framing  Framing
		payloads []string
	}{
		{"a stream", true, answerOf(d, true).Framing(""), stream},
		{"a document as a stream", true, FramingNone, []string{document}},
		{"a document", false, FramingNone, []string{document}},
	} {
		for _, a := range askings(t, d, c.stream) {
			name := a.name + ", " + c.name
			events, _ := translation(t, a.format, c.framing, a.o, c.payloads...)
			if a.format.client == APIResponses {
				checkResponse(t, name, events, "completed", `reasoning "a thought"`, `message "Well."`)
			} else if got, wrong := readReply(t, events); got.Text != "Well." || len(wrong) > 0 {
				t.Errorf("%s: the client has the text %q, %q", name, got.Text, wrong)
			}
		}
	}
}

// TestTranslatorSplits: however a stream is cut into pieces on its way, the
// client gets the same bytes, through either API of the façade.
func TestTranslatorSplits(t *testing.T) {
	type source struct {
		answerFixture
		asking
	}
	var all []source
	for _, f := range facadeAnswers() {
		all = append(all, source{f, asking{"Chat Completions", f.asked(true), options()}})
	}
	for _, f := range responsesAnswers() {
		format, o := responding(t, targetOf(f.dialect), weather(reasoned+asStream))
		all = append(all, source{f, asking{"Responses", format, o}})
	}
	for _, f := range all {
		if f.framing() == FramingNone {
			continue
		}
		t.Run(f.file+" for "+f.name, func(t *testing.T) {
			body := f.body(t)
			split := func(pieces ...[]byte) [][]byte { return feed(t, NewFramer(f.framing(), 1<<20), pieces...) }
			got := func(frames [][]byte) string {
				tr := NewTranslator(f.asking.format, f.framing(), f.o)
				var out []byte
				take := func(events []*Event, err error) {
					if err != nil {
						t.Fatal(err)
					}
					for _, e := range events {
						if frame, _ := e.Bytes(); !e.Hidden {
							out = append(out, frame...)
						}
					}
				}
				for _, frame := range frames {
					take(tr.Read(frame))
				}
				take(tr.Close())
				return string(out)
			}
			whole := split(body)
			want := got(whole)
			for i := range len(body) + 1 {
				// The same frames make the same answer.
				frames := split(body[:i], body[i:])
				if slices.EqualFunc(frames, whole, bytes.Equal) {
					continue
				}
				if out := got(frames); out != want {
					t.Fatalf("cut at %d the client gets\n%s, want\n%s", i, out, want)
				}
			}
			single := make([][]byte, len(body))
			for i := range body {
				single[i] = body[i : i+1]
			}
			if out := got(split(single...)); out != want {
				t.Errorf("byte by byte the client gets\n%s, want\n%s", out, want)
			}
		})
	}
}

// TestTranslatorPassesOpenAI: what a provider of dialect openai streams or
// answers goes to the client byte for byte, with nothing but the usage chunk
// taken out for one that did not ask for it, and an end put behind a stream
// that has none.
func TestTranslatorPassesOpenAI(t *testing.T) {
	const (
		first = "data: {\"id\":\"c\", \"choices\":[{\"index\":0,\"delta\":{\"role\":\"assistant\",\"content\":\"a\\u0062\", \"new\": [1]}}]}\r\n\r\n"
		note  = ": keep-alive\n\n"
		last  = "event: x\ndata: {\"id\":\"c\",\ndata: \"choices\":[{\"index\":0,\"delta\":{},\"finish_reason\":\"stop\"}]}\n\n"
		usage = "data: {\"choices\":[],\"usage\":{\"prompt_tokens\":3,\"completion_tokens\":2}}\n\n"
		done  = "data: [DONE]\n\n"
	)
	for _, c := range []struct {
		name   string
		hide   bool
		frames []string
		want   string
	}{
		{"with its end", false, []string{first, note, last, usage, done}, first + note + last + usage + done},
		{"without its usage", true, []string{first, note, last, usage, done}, first + note + last + done},
		{"without its end", false, []string{first, last}, first + last + done},
		{"with something behind its end", false, []string{first, last, done, first, usage}, first + last + done},
		{"that breaks off", false, []string{first, note}, first + note},
	} {
		f := answerOf(v1alpha1.AIDialectOpenAI, true)
		f.HideUsage = c.hide
		tr := NewTranslator(f, FramingSSE, options())
		got := ""
		take := func(events []*Event, err error) {
			t.Helper()
			if err != nil {
				t.Fatal(err)
			}
			for _, e := range events {
				frame, err := e.Bytes()
				if err != nil {
					t.Fatal(err)
				}
				if !e.Hidden {
					got += string(frame)
				}
			}
		}
		for _, frame := range c.frames {
			take(tr.Read([]byte(frame)))
		}
		take(tr.Close())
		if got != c.want {
			t.Errorf("a stream %s: the client gets %q, want %q", c.name, got, c.want)
		}
	}
	body := readTestdata(t, "answers", "openai-chat.json")
	events, _ := translation(t, answerOf(v1alpha1.AIDialectOpenAI, false), FramingNone, options(), string(body))
	if out, err := events[0].Bytes(); len(events) != 1 || err != nil || !bytes.Equal(out, body) {
		t.Errorf("a document: the client gets %d events, %v, the first %q", len(events), err, out)
	}
}

// TestReplay: a document of OpenAI as a stream has every member of its message,
// also those that no release of the Node knows, in one chunk, each call with
// its number, and why it ended in the next.
func TestReplay(t *testing.T) {
	const head = `data: {"id":"c-1","object":"chat.completion.chunk","created":7,"model":"m","service_tier":"flex","system_fingerprint":"fp","choices":[`
	f := answerOf(v1alpha1.AIDialectOpenAI, true)
	document := `{"id":"c-1","object":"chat.completion","created":7,"model":"m","service_tier":"flex","system_fingerprint":"fp","choices":[
		{"index":0,"message":{"role":"assistant","content":"a\u0062 c","refusal":null,"new":{ "x" : [1, "y z"] },
			"tool_calls":[{"id":"a","type":"function","function":{"name":"f","arguments":"{ }"}},{"id":"b","type":"custom","custom":{"name":"g","input":"h i"},"index":9}]},
			"logprobs":{ "content" : [ ] },"finish_reason":"tool_calls"},
		{"index":1,"message":{"role":"assistant","content":"d"}}],
		"usage":{ "prompt_tokens" : 1, "new" : [ 2 ] }}`
	want := head + `{"index":0,"delta":{"role":"assistant","content":"a\u0062 c","refusal":null,"new":{"x":[1,"y z"]},` +
		`"tool_calls":[{"index":0,"id":"a","type":"function","function":{"name":"f","arguments":"{ }"}},{"index":1,"id":"b","type":"custom","custom":{"name":"g","input":"h i"}}]},` +
		`"logprobs":{"content":[]},"finish_reason":null}],"usage":null}` + "\n\n" +
		head + `{"index":0,"delta":{},"finish_reason":"tool_calls"}],"usage":null}` + "\n\n" +
		head + `{"index":1,"delta":{"role":"assistant","content":"d"},"finish_reason":null}],"usage":null}` + "\n\n" +
		head + `{"index":1,"delta":{},"finish_reason":"stop"}],"usage":null}` + "\n\n" +
		head + `],"usage":{"prompt_tokens":1,"new":[2]}}` + "\n\n" +
		"data: [DONE]\n\n"
	got := func(f Format, document string) (out string) {
		events, _ := translation(t, f, FramingNone, options(), document)
		for _, e := range events {
			frame, err := e.Bytes()
			if err != nil {
				t.Fatal(err)
			}
			if out += string(frame); e.Commits != strings.Contains(document, "content") {
				t.Errorf("%s commits: %v", frame, e.Commits)
			}
		}
		return out
	}
	if out := got(f, document); out != want {
		t.Errorf("the client gets\n%s, want\n%s", out, want)
	}
	f.HideUsage = true
	want = strings.ReplaceAll(want, `,"usage":null`, "")
	at := strings.Index(want, head+`],"usage"`)
	want = want[:at] + "data: [DONE]\n\n"
	if out := got(f, document); out != want {
		t.Errorf("without the usage the client gets\n%s, want\n%s", out, want)
	}
	// Whatever else a server has written, the client gets a stream with an end.
	for _, document := range []string{`{}`, `{"choices":[]}`, `{"choices":7}`, `{"choices":[7]}`, `{"choices":[{}]}`, `{"choices":[{"message":[]}]}`} {
		if out := got(f, document); !strings.HasSuffix(out, "data: [DONE]\n\n") {
			t.Errorf("for %s the client gets %q", document, out)
		}
	}
}

// ending is an answer with one word that ends for a reason of its provider, and want that
// in the words of Chat Completions.
type ending struct {
	dialect      v1alpha1.AIDialect
	reason, want string
}

// endings returns one for every reason that a provider gives.
func endings() []ending {
	const (
		anthropic = v1alpha1.AIDialectAnthropic
		gemini    = v1alpha1.AIDialectGemini
		bedrock   = v1alpha1.AIDialectBedrock
		mistral   = v1alpha1.AIDialectMistral
		ollama    = v1alpha1.AIDialectOllama
	)
	return []ending{
		{anthropic, "end_turn", "stop"},
		{anthropic, "stop_sequence", "stop"},
		{anthropic, "max_tokens", "length"},
		{anthropic, "model_context_window_exceeded", "length"},
		{anthropic, "tool_use", "tool_calls"},
		{anthropic, "pause_turn", "length"},
		{anthropic, "refusal", "content_filter"},
		{anthropic, "a_new_reason", "stop"},
		{gemini, "STOP", "stop"},
		{gemini, "MAX_TOKENS", "length"},
		{gemini, "SAFETY", "content_filter"},
		{gemini, "RECITATION", "content_filter"},
		{gemini, "CONTINUATION", "length"},
		{gemini, "LANGUAGE", "stop"},
		{bedrock, "end_turn", "stop"},
		{bedrock, "stop_sequence", "stop"},
		{bedrock, "max_tokens", "length"},
		{bedrock, "model_context_window_exceeded", "length"},
		{bedrock, "tool_use", "tool_calls"},
		{bedrock, "content_filtered", "content_filter"},
		{bedrock, "guardrail_intervened", "content_filter"},
		{mistral, "stop", "stop"},
		{mistral, "length", "length"},
		{mistral, "model_length", "length"},
		{mistral, "tool_calls", "tool_calls"},
		{ollama, "stop", "stop"},
		{ollama, "length", "length"},
		{ollama, "tool_calls", "tool_calls"},
	}
}

// stream returns the payloads of the answer as a stream.
func (e ending) stream() []string {
	switch e.dialect {
	case v1alpha1.AIDialectAnthropic:
		return []string{
			`{"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"a"}}`,
			`{"type":"message_delta","delta":{"stop_reason":"` + e.reason + `"},"usage":{"output_tokens":1}}`, `{"type":"message_stop"}`,
		}
	case v1alpha1.AIDialectGemini:
		return []string{`{"candidates":[{"content":{"parts":[{"text":"a"}]},"finishReason":"` + e.reason + `"}]}`}
	case v1alpha1.AIDialectBedrock:
		return []string{`contentBlockDelta {"contentBlockIndex":0,"delta":{"text":"a"}}`, `messageStop {"stopReason":"` + e.reason + `"}`, `metadata {}`}
	case v1alpha1.AIDialectMistral:
		return []string{`{"choices":[{"delta":{"content":"a"},"finish_reason":"` + e.reason + `"}]}`, `[DONE]`}
	default:
		return []string{`{"choices":[{"delta":{"content":"a"},"finish_reason":null}]}`, `{"choices":[{"delta":{"content":""},"finish_reason":"` + e.reason + `"}]}`, `[DONE]`}
	}
}

// document returns the answer as one document.
func (e ending) document() string {
	switch e.dialect {
	case v1alpha1.AIDialectAnthropic:
		return `{"content":[{"type":"text","text":"a"}],"stop_reason":"` + e.reason + `"}`
	case v1alpha1.AIDialectGemini:
		return `{"candidates":[{"content":{"parts":[{"text":"a"}]},"finishReason":"` + e.reason + `"}]}`
	case v1alpha1.AIDialectBedrock:
		return `{"output":{"message":{"content":[{"text":"a"}]}},"stopReason":"` + e.reason + `"}`
	default:
		return `{"choices":[{"message":{"content":"a"},"finish_reason":"` + e.reason + `"}]}`
	}
}

// TestTranslatorReasons: every reason that a provider gives for the end of an
// answer has its word in the format of OpenAI, in a stream and in a document.
func TestTranslatorReasons(t *testing.T) {
	for _, c := range endings() {
		f := answerOf(c.dialect, true)
		f.HideUsage = true
		want := reply{Head: "chatcmpl-node-1 1767225600 provider-model  ", Text: "a", Finish: c.want}
		events, _ := translation(t, f, f.Framing(""), options(), c.stream()...)
		checkReply(t, string(c.dialect)+", a stream that ends with "+c.reason, events, want)
		events, _ = translation(t, f, FramingNone, options(), c.document())
		checkReply(t, string(c.dialect)+", a document as a stream that ends with "+c.reason, events, want)
		events, _ = translation(t, answerOf(c.dialect, false), FramingNone, options(), c.document())
		checkReply(t, string(c.dialect)+", a document that ends with "+c.reason, events, want)
	}
}

// TestTranslatorRefusals: an answer without any content still is one, with a
// role and the reason why there is nothing in it, and none of it commits, so
// that the Node can go on to another provider.
func TestTranslatorRefusals(t *testing.T) {
	for _, c := range []struct {
		name     string
		dialect  v1alpha1.AIDialect
		payloads []string
		want     reply
	}{
		{
			"a refusal of Anthropic", v1alpha1.AIDialectAnthropic,
			[]string{
				`{"type":"message_start","message":{"id":"msg_1","model":"claude-opus-5-6","content":[],"usage":{"input_tokens":4,"output_tokens":0}}}`,
				`{"type":"message_delta","delta":{"stop_reason":"refusal","stop_details":{"type":"refusal","category":"cyber"}},"usage":{"output_tokens":0}}`, `{"type":"message_stop"}`,
			},
			reply{Head: "msg_1 1767225600 claude-opus-5-6  "},
		},
		{
			"a prompt that Gemini blocks", v1alpha1.AIDialectGemini,
			[]string{`{"promptFeedback":{"blockReason":"PROHIBITED_CONTENT"},"usageMetadata":{"promptTokenCount":4},"modelVersion":"gemini-3.5-flash","responseId":"resp-1"}`},
			reply{Head: "resp-1 1767225600 gemini-3.5-flash  "},
		},
		{
			"an answer that Gemini blocks", v1alpha1.AIDialectGemini,
			[]string{`{"candidates":[{"finishReason":"SAFETY"}],"usageMetadata":{"promptTokenCount":4},"modelVersion":"gemini-3.5-flash","responseId":"resp-1"}`},
			reply{Head: "resp-1 1767225600 gemini-3.5-flash  "},
		},
		{
			"an answer that Bedrock filters", v1alpha1.AIDialectBedrock,
			[]string{`messageStart {"role":"assistant"}`, `messageStop {"stopReason":"content_filtered"}`, `metadata {"usage":{"inputTokens":4,"outputTokens":0}}`},
			reply{Head: "chatcmpl-node-1 1767225600 provider-model  "},
		},
	} {
		f := answerOf(c.dialect, true)
		c.want.Finish = "content_filter"
		c.want.Usage = `{"prompt_tokens":4,"completion_tokens":0,"total_tokens":4,"prompt_tokens_details":{"cached_tokens":0,"cache_write_tokens":0},"completion_tokens_details":{"reasoning_tokens":0}}`
		events, tr := translation(t, f, f.Framing(""), options(), c.payloads...)
		checkReply(t, c.name, events, c.want)
		responses := respondTo(t, targetOf(c.dialect), weather(asStream), c.payloads...)
		checkResponse(t, c.name+", in Responses", responses, "incomplete: content_filter", "usage 4 (0 read, 0 written) + 0 (0 reasoning) = 4")
		for _, e := range append(events, responses...) {
			if e.Commits {
				t.Errorf("%s: %q commits", c.name, e.Body)
			}
		}
		if !tr.Outcome().Refused() {
			t.Errorf("%s: that is no refusal: %+v", c.name, tr.Outcome())
		}
	}
}

// TestTranslatorBrokenOff: a stream that stops before its provider has said how
// it ends has no end for the client either.
func TestTranslatorBrokenOff(t *testing.T) {
	for _, a := range answers() {
		for _, c := range askings(t, a.dialect, true) {
			framing := c.format.Framing("")
			tr := NewTranslator(c.format, framing, c.o)
			for i, p := range a.stream {
				if _, err := tr.Read(frameOf(t, framing, p)); err != nil {
					t.Fatal(err)
				}
				if tr.in.Stop != StopNone {
					break
				}
				if events, err := tr.Close(); len(events) > 0 || err != nil || tr.Outcome().Complete() {
					t.Errorf("%s for %s: after event %d the client gets %d events, %v, of a stream that is complete: %v",
						a.dialect, c.name, i, len(events), err, tr.Outcome().Complete())
				}
			}
		}
	}
}

// TestTranslatorFailures: a failure that the provider reports ends the answer.
// The client gets nothing of the frame, nor of any that follows, and the Node
// learns what has failed. A model that breaks its answer off with an error is
// a failure as well.
func TestTranslatorFailures(t *testing.T) {
	const (
		anthropic = v1alpha1.AIDialectAnthropic
		gemini    = v1alpha1.AIDialectGemini
		bedrock   = v1alpha1.AIDialectBedrock
		mistral   = v1alpha1.AIDialectMistral
		ollama    = v1alpha1.AIDialectOllama
		openai    = v1alpha1.AIDialectOpenAI
	)
	text := map[v1alpha1.AIDialect]string{
		openai:    `{"choices":[{"index":0,"delta":{"content":"a"}}]}`,
		anthropic: `{"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"a"}}`,
		gemini:    `{"candidates":[{"content":{"parts":[{"text":"a"}]}}]}`,
		bedrock:   `contentBlockDelta {"contentBlockIndex":0,"delta":{"text":"a"}}`,
		mistral:   `{"choices":[{"index":0,"delta":{"content":"a"}}]}`,
		ollama:    `{"choices":[{"index":0,"delta":{"content":"a"}}]}`,
	}
	for _, c := range []struct {
		name    string
		dialect v1alpha1.AIDialect
		payload string
		// document is the same in an answer that is one.
		document string
		want     Failure
	}{
		{
			"an error of a server with the API of OpenAI", openai, `{"error":{"message":"out of memory","type":"server_error","code":500}}`,
			`{"error":{"message":"out of memory","type":"server_error","code":500}}`,
			Failure{Class: FailurePreContent, Status: 500, Code: "server_error"},
		},
		{
			"finish_reason error of a server with the API of OpenAI", openai, `{"choices":[{"index":0,"delta":{},"finish_reason":"error"}]}`,
			`{"choices":[{"index":0,"message":{"content":"a"},"finish_reason":"error"}]}`,
			Failure{Class: FailurePreContent, Code: "error"},
		},
		{
			"an error of Anthropic", anthropic, `{"type":"error","error":{"type":"overloaded_error","message":"Overloaded"}}`,
			`{"type":"error","error":{"type":"overloaded_error","message":"Overloaded"}}`,
			Failure{Class: FailurePreContent, Code: "overloaded_error"},
		},
		{
			"an answer of Anthropic that does not follow its schema", anthropic, `{"type":"message_delta","delta":{"stop_reason":"schema_enforcement_failed"}}`,
			`{"content":[{"type":"text","text":"a"}],"stop_reason":"schema_enforcement_failed"}`,
			Failure{Class: FailurePreContent, Code: "schema_enforcement_failed"},
		},
		{
			"an error of Gemini", gemini, `{"error":{"code":429,"message":"slow down","status":"RESOURCE_EXHAUSTED"}}`,
			`{"error":{"code":429,"message":"slow down","status":"RESOURCE_EXHAUSTED"}}`,
			Failure{Class: FailureRateLimit, Status: 429, Code: "RESOURCE_EXHAUSTED"},
		},
		{
			"a broken call of Gemini", gemini, `{"candidates":[{"finishReason":"MALFORMED_FUNCTION_CALL","finishMessage":"no such tool"}]}`,
			`{"candidates":[{"content":{"parts":[{"text":"a"}]},"finishReason":"MALFORMED_FUNCTION_CALL"}]}`,
			Failure{Class: FailurePreContent, Code: "MALFORMED_FUNCTION_CALL"},
		},
		{
			"a broken call of Bedrock", bedrock, `messageStop {"stopReason":"malformed_tool_use"}`,
			`{"output":{"message":{"content":[{"text":"a"}]}},"stopReason":"malformed_tool_use"}`,
			Failure{Class: FailurePreContent, Code: "malformed_tool_use"},
		},
		{
			"finish_reason error of Mistral", mistral, `{"choices":[{"index":0,"delta":{"content":"b"},"finish_reason":"error"}]}`,
			`{"choices":[{"index":0,"message":{"content":"a"},"finish_reason":"error"}]}`,
			Failure{Class: FailurePreContent, Code: "error"},
		},
		{
			"an error of Ollama", ollama, `{"error":{"message":"the runner has stopped","type":"api_error"}}`,
			`{"error":{"message":"the runner has stopped","type":"api_error"}}`,
			Failure{Class: FailurePreContent, Code: "api_error"},
		},
	} {
		check := func(name string, tr *Translator, events []*Event, err error) {
			t.Helper()
			if err != nil || len(events) != 1 || !events[0].Hidden || events[0].Failure == nil {
				t.Errorf("%s, %s: %d events, %v, want one with the failure", c.name, name, len(events), err)
				return
			}
			if f := *events[0].Failure; f.Class != c.want.Class || f.Status != c.want.Status || f.Code != c.want.Code {
				t.Errorf("%s, %s: the failure is %+v, want %+v", c.name, name, f, c.want)
			}
			framing := tr.in.framing
			after, err := tr.Read(frameOf(t, framing, text[c.dialect]))
			end, errEnd := tr.Close()
			if len(after)+len(end) > 0 || err != nil || errEnd != nil {
				t.Errorf("%s, %s: the answer goes on with %d and %d events, %v, %v", c.name, name, len(after), len(end), err, errEnd)
			}
		}
		for _, stream := range []bool{true, false} {
			all := askings(t, c.dialect, stream)
			if c.dialect == openai {
				// What it answers a client of Responses it has written for that itself.
				all = all[:1]
			}
			for _, a := range all {
				tr := NewTranslator(a.format, FramingNone, a.o)
				events, err := tr.Read([]byte(c.document))
				check(fmt.Sprintf("in a document for %s, stream %v", a.name, stream), tr, events, err)
				if !stream {
					continue
				}
				framing := a.format.Framing("")
				tr = NewTranslator(a.format, framing, a.o)
				events, err = tr.Read(frameOf(t, framing, c.payload))
				check("first for "+a.name, tr, events, err)
				tr = NewTranslator(a.format, framing, a.o)
				if events, err = tr.Read(frameOf(t, framing, text[c.dialect])); err != nil || len(events) == 0 {
					t.Fatalf("%s: %d events, %v", c.name, len(events), err)
				}
				events, err = tr.Read(frameOf(t, framing, c.payload))
				check("behind content for "+a.name, tr, events, err)
			}
		}
	}
}

// TestTranslatorExceptions: a message of AWS that is an exception or an error by
// itself fails the answer, and its sentence is there for a detector.
func TestTranslatorExceptions(t *testing.T) {
	f := answerOf(v1alpha1.AIDialectBedrock, true)
	for _, line := range []string{`exception throttlingException {"message":"slow down"}`, `error internalServerException slow down`} {
		tr := NewTranslator(f, FramingEvents, options())
		events, err := tr.Read(encodeEvents(t, []byte(line)))
		if err != nil || len(events) != 1 || events[0].Failure == nil || !events[0].Hidden {
			t.Fatalf("%s: %d events, %v", line, len(events), err)
		}
		if len(events[0].Texts) != 1 || string(events[0].TextBytes(nil, events[0].Texts[0])) != "slow down" {
			t.Errorf("%s: the event has %d texts", line, len(events[0].Texts))
		}
	}
}

// TestTranslatorCalls: how the calls of a stream begin, go on and end, where the
// provider does it in another way than most do.
func TestTranslatorCalls(t *testing.T) {
	const (
		anthropic = v1alpha1.AIDialectAnthropic
		bedrock   = v1alpha1.AIDialectBedrock
		mistral   = v1alpha1.AIDialectMistral
	)
	chat := func(calls string) string { return `{"choices":[{"delta":{"tool_calls":[` + calls + `]}}]}` }
	const end = `{"choices":[{"delta":{},"finish_reason":"tool_calls"}]}`
	for _, c := range []struct {
		name     string
		dialect  v1alpha1.AIDialect
		payloads []string
		want     []replyCall
	}{
		{
			"without arguments", mistral,
			[]string{chat(`{"index":0,"id":"a","function":{"name":"f","arguments":""}}`), chat(`{"index":1,"id":"b","function":{"name":"g"}}`), end, `[DONE]`},
			[]replyCall{{ID: "a", Name: "f", Arguments: "{}"}, {ID: "b", Name: "g", Arguments: "{}"}},
		},
		{
			"with arguments of null", mistral,
			[]string{chat(`{"index":0,"id":"a","function":{"name":"f","arguments":null}}`), end, `[DONE]`},
			[]replyCall{{ID: "a", Name: "f", Arguments: "{}"}},
		},
		{
			"with arguments that are an object", mistral,
			[]string{chat(`{"index":0,"id":"a","function":{"name":"f","arguments":{"x": [1, "\n \"y\""]}}}`), end, `[DONE]`},
			[]replyCall{{ID: "a", Name: "f", Arguments: `{"x":[1,"\n \"y\""]}`}},
		},
		{
			"in one frame with one number", mistral,
			[]string{chat(`{"id":"a","function":{"name":"f","arguments":"{\"x\":1}"}},{"index":0,"id":"b","function":{"name":"g","arguments":""}}`), end, `[DONE]`},
			[]replyCall{{ID: "a", Name: "f", Arguments: `{"x":1}`}, {ID: "b", Name: "g", Arguments: "{}"}},
		},
		{
			"in several frames with one number", mistral,
			[]string{chat(`{"index":0,"id":"a","function":{"name":"f","arguments":"{}"}}`), chat(`{"index":0,"id":"b","function":{"name":"g","arguments":"{\"y\""}}`), chat(`{"index":0,"function":{"arguments":":2}"}}`), end, `[DONE]`},
			[]replyCall{{ID: "a", Name: "f", Arguments: "{}"}, {ID: "b", Name: "g", Arguments: `{"y":2}`}},
		},
		{
			"that repeat their ID and their name", mistral,
			[]string{chat(`{"index":0,"id":"a","function":{"name":"f","arguments":"{\"x\""}}`), chat(`{"index":0,"id":"a","type":"function","function":{"name":"f","arguments":":1}"}}`), end, `[DONE]`},
			[]replyCall{{ID: "a", Name: "f", Arguments: `{"x":1}`}},
		},
		{
			"that take turns", mistral,
			[]string{
				chat(`{"index":0,"id":"a","function":{"name":"f","arguments":"{\"x\""}},{"index":1,"id":"b","function":{"name":"g","arguments":"{"}}`),
				chat(`{"index":1,"function":{"arguments":"}"}},{"index":0,"function":{"arguments":":1}"}}`), end, `[DONE]`,
			},
			[]replyCall{{ID: "a", Name: "f", Arguments: `{"x":1}`}, {ID: "b", Name: "g", Arguments: "{}"}},
		},
		{
			"without a reason to stop", mistral,
			[]string{chat(`{"index":0,"id":"a","function":{"name":"f","arguments":"{}"}}`), `[DONE]`},
			[]replyCall{{ID: "a", Name: "f", Arguments: "{}"}},
		},
		{
			"beside those of the provider", anthropic,
			[]string{
				`{"type":"content_block_start","index":0,"content_block":{"type":"mcp_tool_use","id":"m","name":"search","server_name":"docs","input":{}}}`,
				`{"type":"content_block_delta","index":0,"delta":{"type":"input_json_delta","partial_json":"{\"q\":1}"}}`, `{"type":"content_block_stop","index":0}`,
				`{"type":"content_block_start","index":1,"content_block":{"type":"tool_use","id":"t","name":"f","input":{}}}`, `{"type":"content_block_stop","index":1}`,
				`{"type":"message_delta","delta":{"stop_reason":"tool_use"}}`, `{"type":"message_stop"}`,
			},
			[]replyCall{{ID: "t", Name: "f", Arguments: "{}"}},
		},
		{
			"whose start has the arguments", anthropic,
			[]string{
				`{"type":"content_block_start","index":0,"content_block":{"type":"tool_use","id":"t","name":"f","input":{"x": 1}}}`, `{"type":"content_block_stop","index":0}`,
				`{"type":"message_delta","delta":{"stop_reason":"tool_use"}}`, `{"type":"message_stop"}`,
			},
			[]replyCall{{ID: "t", Name: "f", Arguments: `{"x":1}`}},
		},
		{
			"whose block does not end", bedrock,
			[]string{
				`contentBlockStart {"contentBlockIndex":0,"start":{"toolUse":{"toolUseId":"t","name":"f"}}}`,
				`contentBlockStart {"contentBlockIndex":1,"start":{"toolUse":{"toolUseId":"u","name":"g"}}}`,
				`messageStop {"stopReason":"tool_use"}`, `metadata {}`,
			},
			[]replyCall{{ID: "t", Name: "f", Arguments: "{}"}, {ID: "u", Name: "g", Arguments: "{}"}},
		},
		{
			"of which only a piece comes", bedrock,
			[]string{
				`contentBlockDelta {"contentBlockIndex":3,"delta":{"toolUse":{"input":"{}"}}}`, `contentBlockStop {"contentBlockIndex":3}`,
				`contentBlockStart {"contentBlockIndex":4,"start":{"toolUse":{"toolUseId":"t","name":"f"}}}`, `contentBlockStop {"contentBlockIndex":4}`,
				`messageStop {"stopReason":"tool_use"}`, `metadata {}`,
			},
			[]replyCall{{ID: "t", Name: "f", Arguments: "{}"}},
		},
	} {
		f := answerOf(c.dialect, true)
		f.HideUsage = true
		events, _ := translation(t, f, f.Framing(""), options(), c.payloads...)
		checkReply(t, "calls "+c.name, events, reply{Head: "chatcmpl-node-1 1767225600 provider-model  ", Calls: c.want, Finish: "tool_calls"})
		want := []string{"completed"}
		for _, call := range c.want {
			want = append(want, fmt.Sprintf("call %s %s %s", call.ID, call.Name, call.Arguments))
		}
		checkResponse(t, "calls "+c.name+", in Responses", respondTo(t, targetOf(c.dialect), weather(asStream), c.payloads...), want...)
	}
	// More calls that are open at once than a Translator keeps apart.
	for _, a := range askings(t, mistral, true) {
		tr := NewTranslator(a.format, FramingSSE, a.o)
		var err error
		n := 0
		for ; err == nil && n <= maxEntries; n++ {
			_, err = tr.Read(frameOf(t, FramingSSE, chat(fmt.Sprintf(`{"index":%d,"id":"a","function":{"name":"f","arguments":""}}`, n))))
		}
		if !errors.Is(err, jsonval.ErrTooLarge) || n < maxEntries {
			t.Errorf("for %s, after %d calls: %v, want %v", a.name, n, err, jsonval.ErrTooLarge)
		}
		if events, err := tr.Close(); len(events) > 0 || err != nil {
			t.Errorf("for %s, behind that the client gets %d events, %v", a.name, len(events), err)
		}
	}
}

// TestMadeCallIDs: a call that its provider gives no ID gets one of the Node,
// which no other answer has, and which the next request may carry to every
// dialect.
func TestMadeCallIDs(t *testing.T) {
	document := func(id string) string {
		return `{"responseId":"` + id + `","candidates":[{"content":{"parts":[{"functionCall":{"name":"f","args":{"a":"b"}}},{"functionCall":{"id":"own","name":"g"}},{"functionCall":{"name":"g"}}]},"finishReason":"STOP"}]}`
	}
	ids := func(o TranslatorOptions, document string) []string {
		events, _ := translation(t, answerOf(v1alpha1.AIDialectGemini, false), FramingNone, o, document)
		got, wrong := readReply(t, events)
		if len(wrong) > 0 || len(got.Calls) != 3 {
			t.Fatalf("%q in %+v", wrong, got)
		}
		return []string{got.Calls[0].ID, got.Calls[1].ID, got.Calls[2].ID}
	}
	other := options()
	other.ID = "chatcmpl-node-2"
	seen := map[string]bool{"own": true}
	for _, got := range [][]string{
		ids(options(), document("resp-1")), ids(options(), document("resp-2")),
		// An answer without an ID takes the one that the Node gives it.
		ids(options(), document("")), ids(other, document("")),
	} {
		if got[1] != "own" || seen[got[0]] || seen[got[2]] || got[0] == got[2] {
			t.Errorf("the calls have the IDs %q", got)
		}
		seen[got[0]], seen[got[2]] = true, true
		for _, id := range []string{got[0], got[2]} {
			if !strings.HasPrefix(id, madeCallID) || len(id) != len(madeCallID)+16+2 || !madeOf([]byte(id), alphanumeric+"_", 1, 40) {
				t.Errorf("the Node makes the ID %q", id)
			}
		}
	}
	if a, b := ids(options(), document("resp-1")), ids(other, document("resp-1")); !slices.Equal(a, b) {
		t.Errorf("the calls of one answer have the IDs %q and %q", a, b)
	}
}

// TestTranslatedAnswerGoesBack: what a client gets from one dialect it can send
// to every other one in its next request, as an application does that keeps the
// message and adds the results of its functions. Gemini gets back what is its
// own: the thought signature, and no ID that the Node has made.
func TestTranslatedAnswerGoesBack(t *testing.T) {
	for _, a := range answers() {
		events, _ := translation(t, answerOf(a.dialect, false), FramingNone, options(), a.document)
		x, err := jsonval.NewIndex(events[0].Body, jsonval.IndexOptions{})
		if err != nil {
			t.Fatal(err)
		}
		message := jsonval.NoPos
		for _, c := range x.Elements(x.Get(0, "choices")) {
			message = x.Get(c, "message")
		}
		body := `{"model":"assistant","messages":[` + saysHi + "," + string(x.Raw(message)) +
			`,{"role":"tool","tool_call_id":"` + a.want.Calls[0].ID + `","content":"12:00"},{"role":"tool","tool_call_id":"` + a.want.Calls[1].ID + `","content":"rain"}],` +
			`"tools":[{"type":"function","function":{"name":"get_time"}},{"type":"function","function":{"name":"get_weather"}}]}`
		for _, to := range targets() {
			c, err := facadeCallOf("/v1/chat/completions", body, to, nil)
			if err != nil {
				t.Errorf("from %s to %s: %v", a.dialect, to.dialect, err)
				continue
			}
			if to.dialect != v1alpha1.AIDialectGemini {
				continue
			}
			signed := bytes.Contains(c.Body, []byte(`"thoughtSignature":"c2ln"`))
			made := bytes.Contains(c.Body, []byte(madeCallID))
			if signed != (a.dialect == v1alpha1.AIDialectGemini) || made {
				t.Errorf("from %s Gemini gets %s", a.dialect, c.Body)
			}
		}
	}
}

// TestLegacyFunctions: a client that offers functions, as before OpenAI had
// tools, gets one function_call, whatever the model calls beside it.
func TestLegacyFunctions(t *testing.T) {
	r, err := DecodeFacade(Input{Method: http.MethodPost, Path: "/v1/chat/completions", Body: []byte(cell{fields: `"stream":true,"functions":[{"name":"f"}]`}.body())}, Options{})
	if err != nil {
		t.Fatal(err)
	}
	limit := int64(100)
	call, err := r.Call(http.Header{}, Attempt{Provider: &v1alpha1.AIProviderSpec{Dialect: v1alpha1.AIDialectAnthropic}, Model: "claude-opus-5-6", OutputCap: &limit})
	if err != nil {
		t.Fatal(err)
	}
	want := reply{
		Head: "chatcmpl-node-1 1767225600 claude-opus-5-6  ", Text: "Well.",
		Function: &replyCall{Name: "f", Arguments: `{"a":1}`}, Finish: "function_call",
	}
	events, _ := translation(t, call.Format, FramingSSE, options(),
		`{"type":"content_block_start","index":0,"content_block":{"type":"text","text":"Well."}}`, `{"type":"content_block_stop","index":0}`,
		`{"type":"content_block_start","index":1,"content_block":{"type":"tool_use","id":"t","name":"f","input":{}}}`,
		`{"type":"content_block_delta","index":1,"delta":{"type":"input_json_delta","partial_json":"{\"a\":"}}`,
		`{"type":"content_block_delta","index":1,"delta":{"type":"input_json_delta","partial_json":"1}"}}`, `{"type":"content_block_stop","index":1}`,
		`{"type":"content_block_start","index":2,"content_block":{"type":"tool_use","id":"u","name":"g","input":{}}}`,
		`{"type":"content_block_delta","index":2,"delta":{"type":"input_json_delta","partial_json":"{\"b\":2}"}}`, `{"type":"content_block_stop","index":2}`,
		`{"type":"message_delta","delta":{"stop_reason":"tool_use"}}`, `{"type":"message_stop"}`)
	checkReply(t, "a stream", events, want)
	const document = `{"content":[{"type":"text","text":"Well."},{"type":"tool_use","id":"t","name":"f","input":{"a":1}},{"type":"tool_use","id":"u","name":"g","input":{"b":2}}],"stop_reason":"tool_use"}`
	events, _ = translation(t, call.Format, FramingNone, options(), document)
	checkReply(t, "a document as a stream", events, want)
	call.Format.Stream = false
	events, _ = translation(t, call.Format, FramingNone, options(), document)
	checkReply(t, "a document", events, want)
	// Without arguments there is an object of nothing.
	events, _ = translation(t, call.Format, FramingNone, options(), `{"content":[{"type":"tool_use","id":"t","name":"f"}],"stop_reason":"tool_use"}`)
	want.Text, want.Function.Arguments = "", "{}"
	checkReply(t, "a document without arguments", events, want)
}

// TestTranslatorLogprobs: the log probabilities of a text come with it in the
// form of OpenAI, whatever a provider leaves out of its own.
func TestTranslatorLogprobs(t *testing.T) {
	const (
		gemini  = v1alpha1.AIDialectGemini
		mistral = v1alpha1.AIDialectMistral
		ollama  = v1alpha1.AIDialectOllama
		odd     = `{"token":"a","logprob":-1,"bytes":[9.7e1,0.0]},{"token":"b","logprob":-1,"bytes":[98,0.5]},{"token":"c","logprob":-1,"bytes":[256]},{"token":"d","logprob":-1,"bytes":[-1]},{"token":"e","logprob":-1,"bytes":["e"]},{"token":"f","logprob":-1e999,"bytes":[]}`
	)
	for _, c := range []struct {
		name             string
		dialect          v1alpha1.AIDialect
		stream, document string
		want             []string
		responses        string
	}{
		{
			"Mistral", mistral,
			`{"choices":[{"delta":{"content":"a b"},"logprobs":{"content":[{"token":"a","logprob":-0.1,"bytes":[97],"top_logprobs":[{"token":"a","logprob":-0.1,"bytes":[97]},{"token":"c","logprob":-2.5}]},{"token":" b","logprob":-1e-3,"bytes":null}]},"finish_reason":"stop"}]}`,
			`{"choices":[{"message":{"content":"a b"},"logprobs":{"content":[{"token":"a","logprob":-0.1,"bytes":[97],"top_logprobs":[{"token":"a","logprob":-0.1,"bytes":[97]},{"token":"c","logprob":-2.5}]},{"token":" b","logprob":-1e-3,"bytes":null}]},"finish_reason":"stop"}]}`,
			[]string{`"a" -0.1 [97] | "a" -0.1 [97] | "c" -2.5 []`, `" b" -0.001 []`},
			` <"a" -0.1 [97] | "a" -0.1 [97] | "c" -2.5 [99]> <" b" -0.001 [32 98]>`,
		},
		{
			"Ollama", ollama,
			`{"choices":[{"index":0,"delta":{"content":"a b"},"logprobs":{"content":[{"token":"a b"}]},"finish_reason":"stop"}]}`,
			`{"choices":[{"index":0,"message":{"content":"a b"},"logprobs":{"content":[{"token":"a b","logprob":"x","bytes":"y","top_logprobs":{}}]},"finish_reason":"stop"}]}`,
			[]string{`"a b" 0 []`},
			` <"a b" 0 [97 32 98]>`,
		},
		{
			"numbers that OpenAI would not write", ollama,
			`{"choices":[{"index":0,"delta":{"content":"a b"},"logprobs":{"content":[` + odd + `]},"finish_reason":"stop"}]}`,
			`{"choices":[{"index":0,"message":{"content":"a b"},"logprobs":{"content":[` + odd + `]},"finish_reason":"stop"}]}`,
			[]string{`"a" -1 [97 0]`, `"b" -1 []`, `"c" -1 []`, `"d" -1 []`, `"e" -1 []`, `"f" 0 []`},
			` <"a" -1 [97 0]> <"b" -1 [98]> <"c" -1 [99]> <"d" -1 [100]> <"e" -1 [101]> <"f" 0 []>`,
		},
		{
			"Gemini", gemini,
			`{"candidates":[{"content":{"parts":[{"text":"a b"}]},"finishReason":"STOP","logprobsResult":{"topCandidates":[{"candidates":[{"token":"a","tokenId":1,"logProbability":-0.1},{"token":"c","tokenId":3,"logProbability":-2.5}]}],"chosenCandidates":[{"token":"a","tokenId":1,"logProbability":-0.1},{"token":" b","tokenId":2,"logProbability":-0.25}],"logProbabilitySum":-0.35}}]}`,
			`{"candidates":[{"content":{"parts":[{"text":"a b"}]},"finishReason":"STOP","logprobsResult":{"chosenCandidates":[{"token":"a","logProbability":-0.1},{"token":" b","logProbability":-0.25}],"topCandidates":[{"candidates":[{"token":"a","logProbability":-0.1},{"token":"c","logProbability":-2.5}]}]}}]}`,
			[]string{`"a" -0.1 [] | "a" -0.1 [] | "c" -2.5 []`, `" b" -0.25 []`},
			` <"a" -0.1 [97] | "a" -0.1 [97] | "c" -2.5 [99]> <" b" -0.25 [32 98]>`,
		},
		{
			"another candidate of Gemini first", gemini,
			`{"candidates":[{"index":1,"logprobsResult":{"chosenCandidates":[{"token":"x"}]}},{"index":0,"content":{"parts":[{"text":"a b"}]},"finishReason":"STOP","logprobsResult":{"chosenCandidates":[{"token":"a b","logProbability":-1}]}}]}`,
			`{"candidates":[{"index":1,"logprobsResult":{"chosenCandidates":[{"token":"x"}]}},{"index":0,"content":{"parts":[{"text":"a b"}]},"finishReason":"STOP","logprobsResult":{"chosenCandidates":[{"token":"a b","logProbability":-1}]}}]}`,
			[]string{`"a b" -1 []`},
			` <"a b" -1 [97 32 98]>`,
		},
		{
			"none at all", gemini,
			`{"candidates":[{"content":{"parts":[{"text":"a b"}]},"finishReason":"STOP","logprobsResult":{"chosenCandidates":[]}}]}`,
			`{"candidates":[{"content":{"parts":[{"text":"a b"}]},"finishReason":"STOP","logprobsResult":{}}]}`,
			nil, "",
		},
		{
			"a token with a character of several bytes", mistral,
			`{"choices":[{"delta":{"content":"a b"},"logprobs":{"content":[{"token":"\u00e9\ud83c\udf24","logprob":-1}]},"finish_reason":"stop"}]}`,
			`{"choices":[{"message":{"content":"a b"},"logprobs":{"content":[{"token":"\u00e9\ud83c\udf24","logprob":-1}]},"finish_reason":"stop"}]}`,
			[]string{`"é🌤" -1 []`},
			` <"é🌤" -1 [195 169 240 159 140 164]>`,
		},
	} {
		f := answerOf(c.dialect, true)
		f.HideUsage = true
		want := reply{Head: "chatcmpl-node-1 1767225600 provider-model  ", Text: "a b", Finish: "stop", Tokens: c.want}
		payloads := []string{c.stream, "[DONE]"}
		if c.dialect == gemini {
			payloads = payloads[:1]
		}
		events, _ := translation(t, f, FramingSSE, options(), payloads...)
		checkReply(t, c.name+", a stream", events, want)
		events, _ = translation(t, f, FramingNone, options(), c.document)
		checkReply(t, c.name+", a document as a stream", events, want)
		events, _ = translation(t, answerOf(c.dialect, false), FramingNone, options(), c.document)
		checkReply(t, c.name+", a document", events, want)

		// Responses has the bytes of each token, those of its text where the provider gives
		// none, and the log probabilities for a client that asks for them alone.
		for fields, want := range map[string]string{
			`,"include":["message.output_text.logprobs"]`: `message "a b"` + c.responses, `,"top_logprobs":2`: `message "a b"`,
		} {
			to := targetOf(c.dialect)
			checkResponse(t, c.name+", a stream in Responses", respondTo(t, to, weather(fields+asStream), payloads...), "completed", want)
			checkResponse(t, c.name+", a document as a stream in Responses", respondWith(t, to, weather(fields+asStream), c.document), "completed", want)
			checkResponse(t, c.name+", a document in Responses", respondWith(t, to, weather(fields), c.document), "completed", want)
		}
	}
	// Those of a thought are of what the client does not get.
	payloads := []string{
		`{"choices":[{"index":0,"delta":{"content":"","reasoning":"hm"},"logprobs":{"content":[{"token":"hm","logprob":-1}]}}]}`,
		`{"choices":[{"index":0,"delta":{"content":"a"},"logprobs":{"content":[{"token":"a","logprob":-2}]}}]}`,
		`{"choices":[{"index":0,"delta":{"content":""},"logprobs":{"content":[{"token":"","logprob":-3}]},"finish_reason":"stop"}]}`, `[DONE]`,
	}
	events, _ := translation(t, answerOf(ollama, true), FramingSSE, options(), payloads...)
	checkReply(t, "beside a thought", events, reply{
		Head: "chatcmpl-node-1 1767225600 provider-model  ", Text: "a", Finish: "stop", Tokens: []string{`"a" -2 []`, `"" -3 []`},
	})
	body := weather(`,"include":["message.output_text.logprobs"],"reasoning":{"summary":"auto"}` + asStream)
	checkResponse(t, "beside a thought in Responses", respondTo(t, targetOf(ollama), body, payloads...),
		"completed", `reasoning "hm"`, `message "a" <"a" -2 [97]> <"" -3 []>`)
}

// TestTranslatorHalfCharacters: where a provider cuts a character in two between
// two events, the client gets both halves as they came.
func TestTranslatorHalfCharacters(t *testing.T) {
	f := answerOf(v1alpha1.AIDialectAnthropic, true)
	for _, halves := range [][2]string{{`\ud83d`, `\ude80`}, {"\xf0\x9f", "\x9a\x80"}} {
		events, _ := translation(t, f, FramingSSE, options(),
			`{"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"a `+halves[0]+`"}}`,
			`{"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"`+halves[1]+` b"}}`)
		var got []string
		for _, e := range events[1:] {
			out, err := e.Bytes()
			if err != nil {
				t.Fatal(err)
			}
			_, text, _ := strings.Cut(string(out), `"content":"`)
			text, _, _ = strings.Cut(text, `"}`)
			got = append(got, text)
		}
		if want := []string{"a " + halves[0], halves[1] + " b"}; !slices.Equal(got, want) {
			t.Errorf("the client gets %q, want %q", got, want)
		}
	}
	// In a document all of it is one text, and the arguments are the JSON text of
	// an object, where nothing may stand that is no character.
	events, _ := translation(t, answerOf(v1alpha1.AIDialectAnthropic, false), FramingNone, options(),
		`{"content":[{"type":"text","text":"\ud83d a"},{"type":"tool_use","id":"t","name":"f","input":{"a":"\ud83d`+"\xff"+`"}}],"stop_reason":"tool_use"}`)
	out, err := events[0].Bytes()
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{`"content":"\ud83d a"`, `"arguments":"{\"a\":\"\\ufffd?\"}"`} {
		if !strings.Contains(string(out), want) {
			t.Errorf("the client gets %s, want %s in it", out, want)
		}
	}
}

// TestTranslatorHead: every chunk says the same of the answer, and what the
// provider says of it only if that is a word. Whatever is no word, comes too
// late or is not there is that of the Node.
func TestTranslatorHead(t *testing.T) {
	const (
		text = `{"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"a"}}`
		node = "chatcmpl-node-1 1767225600 provider-model  "
	)
	long := strings.Repeat("x", maxWord+1)
	start := func(id, model string) string {
		return `{"type":"message_start","message":{"id":` + id + `,"model":` + model + `,"content":[]}}`
	}
	for _, c := range []struct {
		name     string
		dialect  v1alpha1.AIDialect
		payloads []string
		want     string
	}{
		{"what the provider says", v1alpha1.AIDialectAnthropic, []string{start(`"msg_1"`, `"claude-opus-5-6"`), text}, "msg_1 1767225600 claude-opus-5-6  "},
		{"a word in escapes", v1alpha1.AIDialectAnthropic, []string{start(`"msg\u005f1"`, `"claude\u002dopus"`), text}, "msg_1 1767225600 claude-opus  "},
		{"a sentence", v1alpha1.AIDialectAnthropic, []string{start(`"msg 1"`, `"\"claude\""`), text}, node},
		{"a long word", v1alpha1.AIDialectAnthropic, []string{start(`"`+long+`"`, `"`+long+`"`), text}, node},
		{"no string", v1alpha1.AIDialectAnthropic, []string{start(`7`, `null`), text}, node},
		{"an empty string", v1alpha1.AIDialectAnthropic, []string{start(`""`, `""`), text}, node},
		{"nothing", v1alpha1.AIDialectAnthropic, []string{text}, node},
		{"a head that comes late", v1alpha1.AIDialectAnthropic, []string{text, start(`"msg_1"`, `"claude-opus-5-6"`), text}, node},
		{"an event without data first", v1alpha1.AIDialectAnthropic, []string{"", start(`"msg_1"`, `"claude-opus-5-6"`), text}, "msg_1 1767225600 claude-opus-5-6  "},
		{"all that Chat has", v1alpha1.AIDialectOllama, []string{`{"id":"c","created":5,"model":"m","service_tier":"flex","system_fingerprint":"fp","choices":[{"delta":{"content":"a"}}]}`}, "c 5 m flex fp"},
		{"another one in every chunk", v1alpha1.AIDialectOllama, []string{
			`{"id":"c","created":5,"model":"m","choices":[{"delta":{"content":"a"}}]}`,
			`{"id":"d","created":6,"model":"n","service_tier":"flex","choices":[{"delta":{"content":"b"}}]}`,
		}, "c 5 m  "},
		{"a time that is none", v1alpha1.AIDialectOllama, []string{`{"id":"c","created":-5,"model":"m","choices":[{"delta":{"content":"a"}}]}`}, "c 1767225600 m  "},
	} {
		f := answerOf(c.dialect, true)
		tr := NewTranslator(f, FramingSSE, options())
		var r client
		for _, p := range c.payloads {
			events, err := tr.Read(frameOf(t, FramingSSE, p))
			if err != nil {
				t.Fatalf("%s: %v", c.name, err)
			}
			for _, e := range events {
				r.read(e.framed.frame)
			}
		}
		if r.Head != c.want || len(r.said) > 0 {
			t.Errorf("%s: the head is %q, want %q; %q", c.name, r.Head, c.want, r.said)
		}
	}
	// Those of the Node are its own, whatever is in them.
	f := answerOf(v1alpha1.AIDialectBedrock, false)
	f.model = "a \"b\"\xff"
	events, _ := translation(t, f, FramingNone, TranslatorOptions{ID: "x\xffy"}, `{"output":{"message":{"content":[{"text":"a"}]}},"stopReason":"end_turn"}`)
	checkReply(t, "odd words of the Node", events, reply{Head: `x?y 0 a "b"?  `, Text: "a", Finish: "stop"})
}

// TestTranslatorTags: the ID of a sound that a provider of dialect openai keeps
// has its tag, also where a document becomes a stream. No other dialect gives
// the client of the façade an ID of anything stored, so nothing asks for a tag.
func TestTranslatorTags(t *testing.T) {
	o := options()
	o.Tag = func(id string) string { return "~" + strings.ToUpper(id) }
	const audio = `{"role":"assistant","content":null,"audio":{"id":"audio_1","data":"AAAA","transcript":"a"}}`
	for name, c := range map[string]struct {
		format  Format
		framing Framing
		payload string
	}{
		"a stream":               {answerOf(v1alpha1.AIDialectOpenAI, true), FramingSSE, `{"choices":[{"index":0,"delta":` + audio + `}]}`},
		"a document":             {answerOf(v1alpha1.AIDialectOpenAI, false), FramingNone, `{"choices":[{"index":0,"message":` + audio + `}]}`},
		"a document as a stream": {answerOf(v1alpha1.AIDialectOpenAI, true), FramingNone, `{"choices":[{"index":0,"message":` + audio + `}]}`},
	} {
		events, _ := translation(t, c.format, c.framing, o, c.payload)
		out, err := events[0].Bytes()
		if err != nil || strings.Count(string(out), `"id":"audio_1~AUDIO_1"`) != 1 || strings.Count(string(out), "~") != 1 {
			t.Errorf("%s: the client gets %s, %v", name, out, err)
		}
	}
	o.Tag = func(id string) string {
		t.Errorf("the ID %q wants a tag", id)
		return ""
	}
	for _, a := range answers() {
		f := answerOf(a.dialect, true)
		translation(t, f, f.Framing(""), o, a.stream...)
		translation(t, f, FramingNone, o, a.document)
		translation(t, answerOf(a.dialect, false), FramingNone, o, a.document)
	}
}

// TestTranslatorModels: the model list of every provider is that of OpenAI to
// the client.
func TestTranslatorModels(t *testing.T) {
	for _, c := range []struct {
		name           string
		dialect        v1alpha1.AIDialect
		document, want string
	}{
		{
			"Anthropic", v1alpha1.AIDialectAnthropic,
			`{"data":[{"type":"model","id":"claude-opus-5-6","display_name":"Claude Opus 5.6","created_at":"2026-10-21T00:00:00Z"},{"type":"model","id":"claude\u002dold","created_at":"long ago"},{"type":"model"},7],"has_more":false,"first_id":"a","last_id":"b"}`,
			`{"object":"list","data":[{"id":"claude-opus-5-6","object":"model","created":1792540800,"owned_by":"anthropic"},{"id":"claude\u002dold","object":"model","created":0,"owned_by":"anthropic"}]}`,
		},
		{
			"Gemini", v1alpha1.AIDialectGemini,
			`{"models":[{"name":"models/gemini-3.5-flash","displayName":"Gemini 3.5 Flash","inputTokenLimit":1048576},{"name":"tunedModels\/a"}],"nextPageToken":"x"}`,
			`{"object":"list","data":[{"id":"gemini-3.5-flash","object":"model","created":0,"owned_by":"gemini"},{"id":"tunedModels\/a","object":"model","created":0,"owned_by":"gemini"}]}`,
		},
		{"Gemini without models", v1alpha1.AIDialectGemini, `{}`, `{"object":"list","data":[]}`},
		{"Mistral", v1alpha1.AIDialectMistral, `{ "object":"list","data":[{"id":"mistral-large-latest","capabilities":{}}]}`, `{ "object":"list","data":[{"id":"mistral-large-latest","capabilities":{}}]}`},
		{"Ollama", v1alpha1.AIDialectOllama, `{"object":"list","data":null}`, `{"object":"list","data":null}`},
		{"OpenAI", v1alpha1.AIDialectOpenAI, `{"object":"list", "data":[]}`, `{"object":"list", "data":[]}`},
	} {
		to := translated(Endpoint{Dialect: c.dialect, Operation: OpModels})
		f := Format{Dialect: c.dialect, API: to.API, Operation: OpModels}
		events, _ := translation(t, f, FramingNone, options(), c.document)
		if len(events) != 1 {
			t.Fatalf("%s: %d events", c.name, len(events))
		}
		if out, err := events[0].Bytes(); err != nil || string(out) != c.want {
			t.Errorf("%s: the client gets\n%s, %v, want\n%s", c.name, out, err, c.want)
		}
	}
	f := Format{Dialect: v1alpha1.AIDialectGemini, API: APIGemini, Operation: OpModels}
	if _, err := NewTranslator(f, FramingNone, options()).Read([]byte(`{"models":[`)); !errors.Is(err, ErrMalformed) {
		t.Errorf("half a list: %v, want %v", err, ErrMalformed)
	}
	o := options()
	o.MaxBody = 40
	var tooLarge *SizeError
	if _, err := NewTranslator(f, FramingNone, o).Read([]byte(`{"models":[{"name":"models/a"}]}`)); !errors.As(err, &tooLarge) || tooLarge.Limit != 40 {
		t.Errorf("a list over its limit: %v", err)
	}
}

// TestTranslatorFraming: a client that asks for a stream gets one, and every
// other one a document, whatever the provider does.
func TestTranslatorFraming(t *testing.T) {
	for _, a := range answers() {
		for _, stream := range []bool{false, true} {
			want := "application/json"
			if stream {
				want = "text/event-stream"
			}
			for _, c := range askings(t, a.dialect, stream) {
				for _, contentType := range []string{"", "application/json"} {
					if got := NewTranslator(c.format, c.format.Framing(contentType), c.o).Framing().String(); got != want {
						t.Errorf("%s for %s, stream %v: the client gets %s, want %s", a.dialect, c.name, stream, got, want)
					}
				}
			}
		}
	}
}

// TestTranslatorRefusesOtherAnswers: what is not what the API of the provider
// documents ends the answer, and nothing comes after it.
func TestTranslatorRefusesOtherAnswers(t *testing.T) {
	for _, a := range answers() {
		streams, documents := askings(t, a.dialect, true), askings(t, a.dialect, false)
		for i, stream := range streams {
			framing := stream.format.Framing("")
			broken := frameOf(t, framing, "event {")
			if framing == FramingEvents {
				broken = frameOf(t, framing, "contentBlockDelta {")
			}
			for name, c := range map[string]struct {
				asking
				framing Framing
				frame   []byte
				end     string
			}{
				"half an event":                  {stream, framing, broken, a.stream[0]},
				"an empty document":              {documents[i], FramingNone, nil, a.document},
				"an empty document for a stream": {stream, FramingNone, []byte(" \n"), a.document},
				"a page of HTML":                 {stream, FramingNone, []byte("<html></html>"), a.document},
				"an array":                       {documents[i], FramingNone, []byte("[]"), a.document},
			} {
				name = fmt.Sprintf("%s for %s, %s", a.dialect, c.name, name)
				tr := NewTranslator(c.format, c.framing, c.o)
				if events, err := tr.Read(c.frame); !errors.Is(err, ErrMalformed) || len(events) > 0 {
					t.Errorf("%s: %d events, %v, want %v", name, len(events), err, ErrMalformed)
				}
				events, err := tr.Read(frameOf(t, c.framing, c.end))
				end, errEnd := tr.Close()
				if len(events)+len(end) > 0 || err != nil || errEnd != nil {
					t.Errorf("%s: behind it the client gets %d and %d events, %v, %v", name, len(events), len(end), err, errEnd)
				}
			}
		}
	}
}

// TestTranslatedEventsRedact: a detector reads and redacts what the client gets,
// text and the arguments of calls alike, however the provider cuts them up.
func TestTranslatedEventsRedact(t *testing.T) {
	for _, a := range answers() {
		stream := answerOf(a.dialect, true)
		for name, c := range map[string]struct {
			format   Format
			framing  Framing
			payloads []string
		}{
			"a stream":               {stream, stream.Framing(""), a.stream},
			"a document":             {answerOf(a.dialect, false), FramingNone, []string{a.document}},
			"a document as a stream": {stream, FramingNone, []string{a.document}},
		} {
			events, _ := translation(t, c.format, c.framing, options(), c.payloads...)
			var r client
			for _, e := range events {
				if e.Hidden {
					continue
				}
				out, err := e.Redact(slices.Concat(find(&e.Content, "Porto", "[CITY]"), find(&e.Content, "days", "#"), find(&e.Content, "get_time", "g")), 0)
				if err != nil {
					t.Fatal(err)
				}
				r.read(out)
			}
			want := a.want
			want.Text = strings.ReplaceAll(want.Text, "Porto", "[CITY]")
			want.Calls = slices.Clone(want.Calls)
			want.Calls[0].Name = "g"
			want.Calls[1].Arguments = strings.ReplaceAll(want.Calls[1].Arguments, "days", "#")
			if !reflect.DeepEqual(r.reply, want) || len(r.said) > 0 {
				t.Errorf("%s, %s: the client has\n%+v, want\n%+v\n%q", a.dialect, name, r.reply, want, r.said)
			}
		}
	}
}
