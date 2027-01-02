// Copyright 2027 Revington
// SPDX-License-Identifier: Apache-2.0

package ai

import (
	"encoding/json"
	"net/http"
	"strconv"
	"strings"
	"testing"

	"github.com/ravindu-rev/ruralz/internal/ai/modelcall"
	"github.com/ravindu-rev/ruralz/internal/filter"
	"github.com/ravindu-rev/ruralz/internal/testkit/mockai"
	"github.com/ravindu-rev/ruralz/pkg/config/v1alpha1"
)

// asks returns a request of the Responses API with the input, a JSON value, and more
// members.
func asks(input, more string) request {
	return request{path: "/v1/responses", body: `{"model":"chat","input":` + input + more + `}`}
}

// messageItem returns an item of a conversation that the role says, as JSON writes the text.
func messageItem(role, text string) string {
	return `{"type":"message","role":"` + role + `","content":"` + text + `"}`
}

// bedrockAnswer is the answer of Converse whose content is the blocks.
func bedrockAnswer(blocks string) string {
	return `{"output":{"message":{"role":"assistant","content":[` + blocks +
		`]}},"stopReason":"end_turn","usage":{"inputTokens":2,"outputTokens":3,"totalTokens":5},"metrics":{"latencyMs":1}}`
}

// thinking returns n blocks of reasoning of anthropic, each in front of a call, with texts
// of size bytes.
func thinking(n, size int) string {
	text := strings.Repeat("a", size)
	return list(n, func(i int) string {
		id := strconv.Itoa(i)
		return `{"type":"thinking","thinking":"` + text + `","signature":"c2lnbmF0dXJl` + id + `"},{"type":"tool_use","id":"t` + id + `","name":"f","input":{"a":1}}`
	})
}

// again returns the request in which a client gives all items of the answer that the model
// has given it, and what its calls have come to, back to the provider that has said blocks.
func again(t *testing.T, blocks, more string) request {
	t.Helper()
	g := newRig(t)
	g.env.Limits = modelcall.Limits{RequestBody: 4 << 20, ResponseBody: 4 << 20, Chunk: 1 << 20}
	g.provider("acme", v1alpha1.AIDialectAnthropic)
	g.enqueue("acme", raw(anthropicAnswer(blocks), "Content-Type", "application/json"))
	first := messageItem("user", "a")
	spec := limits(v1alpha1.AIModelLimits{MaxOutputTokens: ptr(int64(1 << 20))})
	spec.CaptureContent = ptr(false)
	r := g.route(setup{models: []*modelcall.Model{g.model("chat", spec, "acme")}})
	s := g.send(r, asks("["+first+"]", more))
	var answer struct {
		Output []json.RawMessage `json:"output"`
	}
	if err := json.Unmarshal(s.got.Bytes(), &answer); err != nil || s.status() != http.StatusOK || len(answer.Output) == 0 {
		t.Fatalf("answered %d %s (%v): %.300s", s.status(), s.code(), err, s.got.String())
	}
	items := first
	var results string
	for _, item := range answer.Output {
		var call struct {
			Type string `json:"type"`
			ID   string `json:"call_id"`
		}
		if err := json.Unmarshal(item, &call); err != nil {
			t.Fatal(err)
		}
		if items += "," + string(item); call.Type == "function_call" {
			results += `,{"type":"function_call_output","call_id":"` + call.ID + `","output":"r"}`
		}
	}
	q := asks("["+items+results+"]", more)
	g.send(r, q)
	if said, back := strings.Count(blocks, `"signature":"`), strings.Count(string(g.call("acme", 1).Body), `"signature":"`); said == 0 || back != said {
		t.Fatalf("the provider gets %d of its %d signatures back", back, said)
	}
	return q
}

// responsesCalls returns the calls in which a client of the façade speaks the Responses API
// that take the most memory for what they are.
func responsesCalls(t *testing.T) []calling {
	const (
		openai, anthropic, gemini = v1alpha1.AIDialectOpenAI, v1alpha1.AIDialectAnthropic, v1alpha1.AIDialectGemini
		bedrock, mistral, ollama  = v1alpha1.AIDialectBedrock, v1alpha1.AIDialectMistral, v1alpha1.AIDialectOllama
	)
	const functions = `"tools":[{"type":"function","name":"f","parameters":{"type":"object"},"strict":false}]`
	const reasons = `,"include":["reasoning.encrypted_content"],"reasoning":{"summary":"auto"},` + functions
	long := strings.Repeat("a word ", longText/7)
	text := `{"type":"text","text":"` + long + `"}`
	short := map[v1alpha1.AIDialect]func(*rig) []reply{
		openai:    docReply(responsesAnswer(`{"type":"message","id":"msg_1","status":"completed","role":"assistant","content":[{"type":"output_text","text":"Hello.","annotations":[]}]}`)),
		anthropic: docReply(anthropicAnswer(`{"type":"text","text":"Hello."}`)), gemini: docReply(geminiAnswer(`{"text":"Hello."}`)),
		bedrock: docReply(bedrockAnswer(`{"text":"Hello."}`)), mistral: docReply(chatAnswer(`"content":"Hello."`, "stop")),
		ollama: docReply(chatAnswer(`"content":"Hello."`, "stop")),
	}
	many := "[" + list(8000, func(i int) string {
		if i%2 == 0 {
			return messageItem("user", "a")
		}
		return messageItem("assistant", "b")
	}) + "]"
	parts := `[{"type":"message","role":"user","content":[` + list(6000, always(`{"type":"input_text","text":"a"}`)) + `]}]`
	tools := `,"tools":[` + list(1500, func(i int) string {
		return `{"type":"function","name":"f` + strconv.Itoa(i) + `","description":"d","parameters":{"type":"object","properties":{"a":{"type":"string"}}},"strict":false}`
	}) + `]`
	turns := "[" + messageItem("user", "a") + "," + list(3000, func(i int) string {
		return `{"type":"function_call","call_id":"t` + strconv.Itoa(i) + `","name":"f","arguments":"{\"a\":\"\\n\"}"}`
	}) + "," + list(3000, func(i int) string {
		return `{"type":"function_call_output","call_id":"t` + strconv.Itoa(i) + `","output":"r"}`
	}) + "]"
	image := `[{"type":"message","role":"user","content":[{"type":"input_text","text":"a"},{"type":"input_image","detail":"auto","image_url":"data:image/png;base64,` +
		strings.Repeat("iVBORw0KGgoA", longText/12) + `"}]}]`
	foreign := "[" + messageItem("user", "a") + "," + list(3000, func(i int) string {
		return `{"type":"reasoning","id":"rs_` + strconv.Itoa(i) + `","summary":[],"encrypted_content":"c2lnbmF0dXJl"}`
	}) + "," + messageItem("user", "b") + "]"
	named := "[" + list(3000, func(i int) string {
		return `{"type":"message","id":"` + tagged(t, "msg_"+strconv.Itoa(i), "alice", "acme") + `","status":"completed","role":"assistant","content":[{"type":"output_text","text":"a","annotations":[]}]}`
	}) + "," + messageItem("user", "b") + "]"
	isolated, hold := Options{Isolated: true}, Options{HoldStreams: true, HoldDocuments: true}

	var out []calling
	for _, d := range []v1alpha1.AIDialect{openai, anthropic, gemini, bedrock, mistral, ollama} {
		of := func(what string, q request) calling {
			return calling{name: "responses, " + what + ", to " + string(d), dialect: d, q: q, says: short[d]}
		}
		out = append(out,
			of("a common request", respond("")),
			of("a long text", asks(`"`+long+`"`, "")),
			of("a text of escapes", asks(`"`+strings.Repeat(`\"`, longText)+`"`, "")),
			of("a text of code points", asks(`"`+strings.Repeat(`\u00e9`, longText/6)+`"`, "")),
			of("many messages", asks(many, "")),
			of("a message of many parts", asks(parts, "")),
			of("many tools", asks(`"a"`, tools)),
			of("many tool calls", asks(turns, ","+functions)),
			of("an image", asks(image, "")),
			of("long instructions", asks(`"a"`, `,"instructions":"`+long+`"`)),
			of("much metadata", asks(`"a"`, `,"metadata":{`+list(16, func(i int) string {
				return `"k` + strconv.Itoa(i) + `":"` + strings.Repeat("a", 512) + `"`
			})+`}`)),
		)
		if d != openai {
			out = append(out, of("reasoning that it has not made", asks(foreign, reasons)))
		}
		with := of("items with IDs", asks(named, ""))
		with.options, with.q.principal = isolated, "alice"
		out = append(out, with)
	}
	out = append(out,
		calling{name: "responses, reasoning that goes back", dialect: anthropic, q: again(t, thinking(400, 20), reasons), says: short[anthropic]},
		calling{name: "responses, long reasoning that goes back", dialect: anthropic, q: again(t, thinking(8, longText/8), reasons), says: short[anthropic]},
		calling{name: "responses, a text that a Policy of the Route changes", dialect: anthropic, q: asks(`"`+long+`"`, ""), policy: changesRequest(), says: short[anthropic]},
		calling{name: "responses, many texts that a Policy of the Route changes", dialect: anthropic, q: asks(many, ""), policy: changesRequest(), says: short[anthropic]},
		calling{name: "responses, a body of a Policy of the Upstream", dialect: anthropic, q: replacedBy(respond(""), asks(many, tools).body), says: short[anthropic]},
		calling{name: "responses, a body of a Policy of the Upstream with IDs", dialect: openai, options: isolated, q: replacedBy(request{path: "/v1/responses", principal: "alice", body: respond("").body}, asks(named, "").body), says: short[openai]},
		calling{name: "responses, a body that ends early", dialect: anthropic, q: request{path: "/v1/responses", body: strings.TrimSuffix(asks(many, "").body, "}")}, says: short[anthropic], code: "RZ-AI-002"},
		calling{name: "responses, many items and a field that cannot be expressed", dialect: anthropic, q: asks(many, `,"truncation":"auto"`), says: short[anthropic], code: "RZ-AI-002"},
		calling{name: "responses, more than the events of a stream have room for", dialect: anthropic, q: asks(`"a"`, `,"stream":true,"instructions":"`+strings.Repeat("a", 1<<20)+`"`), says: short[anthropic], code: "RZ-AI-002"},
	)

	ask, streamed := respond(""), respond(`"stream":true`)
	think, thinkStreamed := respond(reasons[1:]), respond(reasons[1:]+`,"stream":true`)
	calls := list(3000, func(i int) string {
		return `{"type":"tool_use","id":"t` + strconv.Itoa(i) + `","name":"f","input":{"a":1}}`
	})
	someCalls := list(300, func(i int) string {
		return `{"type":"tool_use","id":"t` + strconv.Itoa(i) + `","name":"f","input":{"a":1}}`
	})
	manyEvents := strings.Repeat("data: {\"id\":\"c1\",\"object\":\"chat.completion.chunk\",\"created\":7,\"model\":\"m\",\"choices\":[{\"index\":0,\"delta\":{\"content\":\"a\"},\"finish_reason\":null}]}\n\n", 3000) +
		"data: {\"id\":\"c1\",\"object\":\"chat.completion.chunk\",\"created\":7,\"model\":\"m\",\"choices\":[{\"index\":0,\"delta\":{},\"finish_reason\":\"stop\"}]}\n\ndata: [DONE]\n\n"
	likely := chatAnswer(`"content":"`+strings.Repeat("a", 3000)+`"`, "stop")
	likely = strings.Replace(likely, `"finish_reason"`, `"logprobs":{"content":[`+list(3000, always(`{"token":"a","logprob":-0.5,"bytes":[97],"top_logprobs":[]}`))+`]},"finish_reason"`, 1)
	oneWord := mockai.Answer{Text: []string{"one ", long, "two "}}
	captured := v1alpha1.AIModelSpec{CaptureContent: ptr(true)}
	out = append(out,
		calling{name: "responses, a document that passes", dialect: openai, q: ask, says: docReply(responsesAnswer(`{"type":"message","id":"msg_1","status":"completed","role":"assistant","content":[{"type":"output_text","text":"` + long + `","annotations":[]}]}`))},
		calling{name: "responses, a translated document", dialect: anthropic, q: ask, says: docReply(anthropicAnswer(text))},
		calling{name: "responses, a translated document of escapes", dialect: anthropic, q: ask, says: docReply(anthropicAnswer(`{"type":"text","text":"` + strings.Repeat(`\u0001`, longText/6) + `"}`))},
		calling{name: "responses, a translated document of many texts", dialect: anthropic, q: ask, says: docReply(anthropicAnswer(list(8000, always(`{"type":"text","text":"a"}`))))},
		calling{name: "responses, a translated document of many tool calls", dialect: anthropic, q: ask, says: docReply(anthropicAnswer(calls))},
		calling{name: "responses, a translated document of much reasoning", dialect: anthropic, q: think, says: docReply(anthropicAnswer(thinking(1000, 20)))},
		calling{name: "responses, a translated document of long reasoning", dialect: anthropic, q: think, says: docReply(anthropicAnswer(thinking(4, longText/4)))},
		calling{name: "responses, a translated document of bedrock", dialect: bedrock, q: think, says: docReply(bedrockAnswer(list(1000, func(i int) string {
			return `{"reasoningContent":{"reasoningText":{"text":"a","signature":"c2ln"}}},{"toolUse":{"toolUseId":"t` + strconv.Itoa(i) + `","name":"f","input":{"a":1}}}`
		})))},
		calling{name: "responses, a translated document of many parts", dialect: gemini, q: think, says: docReply(geminiAnswer(list(2000, always(`{"text":"a"},{"thought":true,"text":"b"},{"functionCall":{"name":"f","args":{"a":1}},"thoughtSignature":"c2ln"}`))))},
		calling{name: "responses, a translated document with log probabilities", dialect: ollama, q: respond(`"include":["message.output_text.logprobs"]`), says: docReply(likely)},
		calling{name: "responses, a translated document that a Policy reads", dialect: anthropic, options: hold, q: ask, says: docReply(anthropicAnswer(text)), answered: changesAnswer()},
		calling{name: "responses, a translated document with a fault in its last byte", dialect: anthropic, q: ask, says: docReply(strings.TrimSuffix(anthropicAnswer(calls), "}") + "]"), code: "RZ-AI-005"},
		calling{name: "responses, a long prompt and a long answer that a span shows", dialect: anthropic, spec: captured, q: asks(`"`+long+`"`, ""), says: docReply(anthropicAnswer(text))},

		calling{name: "responses, a document for a stream", dialect: anthropic, q: streamed, says: docReply(anthropicAnswer(text))},
		calling{name: "responses, a document of many tool calls for a stream", dialect: anthropic, q: streamed, says: docReply(anthropicAnswer(someCalls))},
		calling{name: "responses, a document of many texts for a stream", dialect: anthropic, q: streamed, says: docReply(anthropicAnswer(list(1000, always(`{"type":"text","text":"a"}`))))},
		calling{name: "responses, a document of much reasoning for a stream", dialect: anthropic, q: thinkStreamed, says: docReply(anthropicAnswer(thinking(300, 20)))},

		calling{name: "responses, a stream of many events", dialect: mistral, q: streamed, says: streamReply(manyEvents)},
		calling{name: "responses, a stream with an event of many tool calls", dialect: gemini, q: streamed, says: streamReply(eventsOf(geminiAnswer(list(300, always(`{"functionCall":{"name":"f","args":{"a":1}}}`)))))},
		calling{name: "responses, a stream with an event of many texts", dialect: gemini, q: thinkStreamed, says: streamReply(eventsOf(geminiAnswer(list(500, always(`{"text":"a"},{"thought":true,"text":"b"}`)))))},
		calling{name: "responses, a stream that begins with a long event", dialect: anthropic, q: streamed, says: streamOf(anthropicStream, mockai.Answer{Text: []string{long, "two "}})},
		calling{name: "responses, a stream with a long thought", dialect: anthropic, q: thinkStreamed, says: streamOf(anthropicStream, mockai.Answer{Thinking: []string{long}, Text: []string{"one "}})},
		calling{name: "responses, a stream that a Policy changes event by event", dialect: anthropic, options: Options{Chunks: true}, q: streamed, says: streamOf(anthropicStream, oneWord), chunk: changesEvents()},
		calling{name: "responses, a stream that a Policy reads whole", dialect: anthropic, options: hold, q: streamed, says: streamOf(anthropicStream, oneWord), answered: changesAnswer()},
		calling{name: "responses, a stream that a Policy reads whole and leaves", dialect: anthropic, options: hold, q: streamed, says: streamOf(anthropicStream, oneWord), answered: keeps},
		calling{name: "responses, a long stream that a span shows", dialect: anthropic, spec: captured, q: streamed, says: streamOf(anthropicStream, oneWord)},
		calling{name: "responses, a stream with long instructions", dialect: anthropic, q: respond(`"stream":true,"instructions":"` + long + `"`), says: streamOf(anthropicStream, mockai.Answer{Text: words(20)})},
	)
	for _, s := range []struct {
		d    v1alpha1.AIDialect
		name string
	}{
		{openai, responsesStream}, {anthropic, anthropicStream}, {gemini, geminiStream}, {bedrock, bedrockStream}, {mistral, mistralStream},
	} {
		out = append(out, calling{name: "responses, a stream with a long event from " + string(s.d), dialect: s.d, q: streamed, says: streamOf(s.name, oneWord)})
	}

	step := func(name string) v1alpha1.CompositionStep {
		return v1alpha1.CompositionStep{Name: name, Upstream: "llm", Path: "/v1/responses", Group: name}
	}
	three := []v1alpha1.CompositionStep{step("one"), step("two"), step("three")}
	for _, c := range []calling{
		{name: "three models of Responses", q: respond(""), says: short[anthropic]},
		{name: "three models of Responses get many messages", q: asks(many, ""), says: short[anthropic]},
		{name: "three models of Responses get long instructions", q: asks(`"a"`, `,"instructions":"`+long+`"`), says: short[anthropic]},
		{name: "three models of Responses say a long text", q: respond(""), says: docReply(anthropicAnswer(text))},
	} {
		c.dialect, c.mode, c.steps = anthropic, v1alpha1.CompositionModeAggregate, three
		out = append(out, c)
	}
	return out
}

// replacedBy returns q with a Policy of the Upstream that puts body in the place of its own.
func replacedBy(q request, body string) request {
	q.hooks = &hooks{request: func(leg *filter.Leg) *filter.Response {
		swap(leg.Request, body)
		return nil
	}}
	return q
}
