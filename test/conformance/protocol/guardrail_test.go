// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

//go:build integration

package protocol

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"maps"
	"mime"
	"net/http"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/ravindu-rev/ruralz/internal/ai/dialect/eventstream"
	"github.com/ravindu-rev/ruralz/internal/ai/usage"
	"github.com/ravindu-rev/ruralz/internal/phase"
	"github.com/ravindu-rev/ruralz/internal/telemetry/catalog"
	"github.com/ravindu-rev/ruralz/internal/testkit/aiclient"
	"github.com/ravindu-rev/ruralz/internal/testkit/mockai"
	"github.com/ravindu-rev/ruralz/internal/testkit/otlpsink"
	"github.com/ravindu-rev/ruralz/internal/testkit/topology"
	"github.com/ravindu-rev/ruralz/pkg/config/v1alpha1"
)

// Documents of the rules of ai.guardrail.
const (
	guardrailDoc         = "docs/architecture/06-ai-llm-gateway.md#guardrail-hooks"
	guardrailFailuresDoc = "docs/architecture/06-ai-llm-gateway.md#guardrail-failures-and-decisions"
	uninspectedDoc       = "docs/architecture/06-ai-llm-gateway.md#uninspected-input"
)

// What the texts of the cases hold.
const (
	// guardedName is a phrase that every Policy looks for, but the one that only
	// asks moderation providers. Its denyList has it in other letters.
	guardedName = "Project NightJar"
	// guardedMark is what redact leaves of it.
	guardedMark = "█"
	// guardedWord is what the moderation providers report.
	guardedWord = "dynamite"
)

// Names in the Bundle of the cases.
const (
	// guardedFacade is the ai Upstream of the façade, and guardedNative what the name
	// of the one with the native API of a dialect starts with.
	guardedFacade = "facade"
	guardedNative = "native-"
	// guardedSpare is an AIModel of the façade that has a second candidate.
	guardedSpare = "spare"
	// guardedJudge and guardedJury are the AIProviders that moderate, of the dialects
	// openai and mistral.
	guardedJudge = "judge"
	guardedJury  = "jury"
	// guardedDetector is the detector that finds guardedName, and guardedTicket the one
	// that finds a number like Ticket-4711, with nothing of a word beside it.
	guardedDetector = "code-names"
	guardedTicket   = "ticket-numbers"
)

// moderationLimit is the timeout of the moderation detectors, on the Node clock.
const moderationLimit = 2 * time.Second

// guardedChains returns the Policies of the Routes to each ai Upstream, in the order
// of their list, by the name that the host of a request starts with.
func guardedChains() map[string][]string {
	return map[string][]string{
		"none":         nil,
		"block":        {"block"},
		"edges":        {"edges"},
		"redact":       {"redact"},
		"flag":         {"flag"},
		"allow":        {"allow"},
		"hold":         {"hold"},
		"hold-redact":  {"hold-redact"},
		"block-redact": {"block", "redact"},
		"redact-block": {"redact", "block"},
		"flag-hold":    {"flag", "hold"},
		"judged":       {"judged"},
		"judged-open":  {"judged-open"},
		"skips":        {"skips"},
		"voted":        {"voted"},
	}
}

// guardedPlace is where the JSON documents of an API have something: the names of
// the members down to it, with a star for every element of a list, in the documents
// of a type or in all of them.
type guardedPlace struct{ kind, path string }

// in returns what doc has at the place, a string as it reads and any other value as
// JSON. What is false or null is not there.
func (p guardedPlace) in(doc map[string]any) (out []string) {
	if p.kind != "" && doc["type"] != p.kind {
		return nil
	}
	at := []any{doc}
	for name := range strings.SplitSeq(p.path, ".") {
		var next []any
		for _, v := range at {
			if name == "*" {
				list, _ := v.([]any)
				next = append(next, list...)
				continue
			}
			members, _ := v.(map[string]any)
			next = append(next, members[name])
		}
		at = next
	}
	for _, v := range at {
		switch v := v.(type) {
		case nil:
		case string:
			out = append(out, v)
		default:
			if b, err := json.Marshal(v); err == nil && string(b) != "false" {
				out = append(out, string(b))
			}
		}
	}
	return out
}

// guardedInput is a request with input that no detector reads.
type guardedInput struct {
	class v1alpha1.GuardrailInput
	// field is the place of the input, which a refusal names.
	field, body string
}

// guardedAPI is an API in which a client of the cases asks for an answer: the
// façade over the account of a dialect, or the API of that dialect itself.
type guardedAPI struct {
	// name is that of the cases, and upstream the ai Upstream behind the Routes.
	name, upstream string
	// dialect is that of the account, whose AIModel has the same name.
	dialect v1alpha1.AIDialect
	// whole and stream are the paths for a whole answer and for a stream, and media
	// is the media type of a stream.
	whole, stream, media string
	// body is a request with the prompt TEXT for the model MODEL, which asks for a
	// stream where STREAM is true. field is the place of the prompt.
	body, field string
	// parts takes the place of TEXT where the prompt stands in two text parts of the
	// message, ONE and TWO, with BETWEEN in front of the second. partFields are the places
	// of the two, and other is a part with a text of another kind, OTHER. An API whose
	// messages have no parts has none of these.
	parts, other string
	partFields   [2]string
	// text and args are the places of the text of an answer and of the arguments of
	// its tool calls, in a whole answer and in the events of a stream, and end is
	// what only the last of these has.
	text, args []guardedPlace
	end        guardedPlace
	inputs     []guardedInput
}

// guardedAPIs returns the APIs of the cases: both of the façade over every dialect, every
// native API, and the two framings of a stream that Gemini has.
func guardedAPIs() []guardedAPI {
	const (
		inline     = v1alpha1.GuardrailInputInlineMedia
		reference  = v1alpha1.GuardrailInputByReference
		server     = v1alpha1.GuardrailInputServerTools
		sse        = "text/event-stream"
		firstText  = "messages[0].content"
		twoParts   = `[{"type":"text","text":ONE},BETWEEN{"type":"text","text":TWO}]`
		refusal    = `{"type":"refusal","refusal":OTHER}`
		secondPart = "messages[0].content[1]"
	)
	// said returns a request in the API of OpenAI for the content of a message and
	// further members.
	said := func(content, more string) string {
		return `{"model":"MODEL"` + more + `,"messages":[{"role":"user","content":` + content + `}]}`
	}
	// invoking returns a request of InvokeModel for the content of a message.
	invoking := func(content string) string {
		return `{"anthropic_version":"bedrock-2023-05-31","max_tokens":100000,"messages":[{"role":"user","content":` + content + `}]}`
	}
	image := func(url string) string {
		return `[{"type":"text","text":"What is this?"},{"type":"image_url","image_url":{"url":"` + url + `"}}]`
	}
	const (
		data = "data:image/png;base64,aGk="
		link = "https://img.example/a.png"
		// capped is the output cap that a request of the façade needs where the
		// dialect has no other. It is more than the longest answer of the cases has.
		capped          = `,"max_completion_tokens":100000`
		responsesCapped = `,"max_output_tokens":100000`
	)
	completions := func(name, upstream string, d v1alpha1.AIDialect, body string, inputs ...guardedInput) guardedAPI {
		return guardedAPI{
			name: name, upstream: upstream, dialect: d,
			whole: "/v1/chat/completions", stream: "/v1/chat/completions", media: sse, body: body, field: firstText,
			parts: twoParts, other: refusal, partFields: [2]string{firstText + "[0].text", secondPart + ".text"},
			text: []guardedPlace{{"", "choices.*.message.content"}, {"", "choices.*.delta.content"}},
			args: []guardedPlace{
				{"", "choices.*.message.tool_calls.*.function.arguments"}, {"", "choices.*.delta.tool_calls.*.function.arguments"},
			},
			end: guardedPlace{"", "done"}, inputs: inputs,
		}
	}
	// asked returns a request of the Responses API for the input and further members, and
	// shown the input with an image.
	asked := func(input, more string) string { return `{"model":"MODEL"` + more + `,"input":` + input + `}` }
	shown := func(url string) string {
		return `[{"role":"user","content":[{"type":"input_text","text":"What is this?"},{"type":"input_image","image_url":"` + url + `"}]}]`
	}
	const imagePart = "input[0].content[1].image_url"
	responses := func(name, upstream string, d v1alpha1.AIDialect, more string, inputs ...guardedInput) guardedAPI {
		return guardedAPI{
			name: name, upstream: upstream, dialect: d,
			whole: "/v1/responses", stream: "/v1/responses", media: sse,
			body: asked("TEXT", more+`,"stream":STREAM`), field: "input",
			parts: `[{"role":"user","content":[{"type":"input_text","text":ONE},BETWEEN{"type":"input_text","text":TWO}]}]`,
			other: refusal, partFields: [2]string{"input[0].content[0].text", "input[0].content[1].text"},
			text:   []guardedPlace{{"", "output.*.content.*.text"}, {"response.output_text.delta", "delta"}},
			args:   []guardedPlace{{"", "output.*.arguments"}, {"response.function_call_arguments.delta", "delta"}},
			end:    guardedPlace{"response.completed", "type"},
			inputs: append([]guardedInput{{inline, imagePart, asked(shown(data), more)}}, inputs...),
		}
	}
	var out []guardedAPI
	for _, d := range []v1alpha1.AIDialect{
		v1alpha1.AIDialectOpenAI, v1alpha1.AIDialectAnthropic, v1alpha1.AIDialectGemini, v1alpha1.AIDialectBedrock,
		v1alpha1.AIDialectMistral, v1alpha1.AIDialectOllama,
	} {
		out = append(out, completions(
			"facade-"+string(d), guardedFacade, d,
			said("TEXT", capped+`,"stream":STREAM`),
			guardedInput{inline, secondPart + ".image_url.url", said(image(data), capped)},
		), responses(
			"facade-responses-"+string(d), guardedFacade, d, responsesCapped,
			// What a model has thought comes back in a form that nobody but its provider reads.
			guardedInput{reference, "input[1]", asked(`[{"role":"user","content":"What is new?"},{"type":"reasoning","summary":[],"encrypted_content":"c2VhbGVk"},{"role":"user","content":"Go on."}]`, responsesCapped)},
		))
	}
	native := func(d v1alpha1.AIDialect) string { return guardedNative + string(d) }
	out = append(
		out,
		completions(
			"openai", native(v1alpha1.AIDialectOpenAI), v1alpha1.AIDialectOpenAI, said("TEXT", `,"stream":STREAM`),
			guardedInput{inline, secondPart + ".image_url.url", said(image(data), "")},
			guardedInput{reference, secondPart + ".image_url.url", said(image(link), "")},
			guardedInput{server, "web_search_options", said(`"What is new?"`, `,"web_search_options":{}`)},
		),
		completions(
			"mistral", native(v1alpha1.AIDialectMistral), v1alpha1.AIDialectMistral, said("TEXT", `,"stream":STREAM`),
			guardedInput{inline, secondPart + ".image_url.url", said(image(data), "")},
			guardedInput{reference, secondPart + ".image_url.url", said(image(link), "")},
			guardedInput{server, "tools[0]", said(`"What is new?"`, `,"tools":[{"type":"web_search"}]`)},
		),
		responses(
			"responses", native(v1alpha1.AIDialectOpenAI), v1alpha1.AIDialectOpenAI, "",
			guardedInput{reference, imagePart, asked(shown(link), "")},
			guardedInput{server, "tools[0]", asked(`"What is new?"`, `,"tools":[{"type":"web_search"}]`)},
		),
		guardedAPI{
			name: "messages", upstream: native(v1alpha1.AIDialectAnthropic), dialect: v1alpha1.AIDialectAnthropic,
			whole: "/v1/messages", stream: "/v1/messages", media: sse,
			body: said("TEXT", `,"max_tokens":100000,"stream":STREAM`), field: firstText,
			parts: twoParts, other: `{"type":"thinking","thinking":OTHER,"signature":"c2ln"}`,
			partFields: [2]string{firstText + "[0].text", secondPart + ".text"},
			text:       []guardedPlace{{"", "content.*.text"}, {"", "delta.text"}},
			args:       []guardedPlace{{"", "content.*.input"}, {"", "delta.partial_json"}},
			end:        guardedPlace{"message_stop", "type"},
			inputs: []guardedInput{
				{inline, secondPart + ".source.data", said(`[{"type":"text","text":"What is this?"},{"type":"image","source":{"type":"base64","media_type":"image/png","data":"aGk="}}]`, `,"max_tokens":100000`)},
				{reference, secondPart + ".source", said(`[{"type":"text","text":"What is this?"},{"type":"image","source":{"type":"url","url":"`+link+`"}}]`, `,"max_tokens":100000`)},
				{server, "tools[0]", said(`"What is new?"`, `,"max_tokens":100000,"tools":[{"type":"web_search_20250305","name":"web_search"}]`)},
			},
		},
		guardedAPI{
			name: "converse", upstream: native(v1alpha1.AIDialectBedrock), dialect: v1alpha1.AIDialectBedrock,
			whole: "/model/MODEL/converse", stream: "/model/MODEL/converse-stream", media: "application/vnd.amazon.eventstream",
			body: `{"messages":[{"role":"user","content":[{"text":TEXT}]}]}`, field: "messages[0].content[0].text",
			parts: `ONE},BETWEEN{"text":TWO`, other: `{"reasoningContent":{"reasoningText":{"text":OTHER,"signature":"c2ln"}}}`,
			partFields: [2]string{"messages[0].content[0].text", "messages[0].content[1].text"},
			text:       []guardedPlace{{"", "output.message.content.*.text"}, {"", "delta.text"}},
			args:       []guardedPlace{{"", "output.message.content.*.toolUse.input"}, {"", "delta.toolUse.input"}},
			end:        guardedPlace{"", "stopReason"},
			inputs: []guardedInput{
				{inline, secondPart + ".image.source.bytes", `{"messages":[{"role":"user","content":[{"text":"What is this?"},{"image":{"format":"png","source":{"bytes":"aGk="}}}]}]}`},
				{reference, secondPart + ".image.source.s3Location", `{"messages":[{"role":"user","content":[{"text":"What is this?"},{"image":{"format":"png","source":{"s3Location":{"uri":"s3://bucket/a.png"}}}}]}]}`},
				{server, "toolConfig.tools[0].systemTool", `{"messages":[{"role":"user","content":[{"text":"What is new?"}]}],"toolConfig":{"tools":[{"systemTool":{"name":"nova_grounding"}}]}}`},
			},
		},
		guardedAPI{
			name: "invoke", upstream: native(v1alpha1.AIDialectBedrock), dialect: v1alpha1.AIDialectBedrock,
			whole: "/model/MODEL/invoke", stream: "/model/MODEL/invoke-with-response-stream", media: "application/vnd.amazon.eventstream",
			body: invoking("TEXT"), field: firstText,
			parts: twoParts, other: `{"type":"thinking","thinking":OTHER,"signature":"c2ln"}`,
			partFields: [2]string{firstText + "[0].text", secondPart + ".text"},
			text:       []guardedPlace{{"", "content.*.text"}, {"", "delta.text"}},
			args:       []guardedPlace{{"", "content.*.input"}, {"", "delta.partial_json"}},
			end:        guardedPlace{"message_stop", "type"},
			inputs: []guardedInput{
				{inline, secondPart + ".source.data", invoking(`[{"type":"text","text":"What is this?"},{"type":"image","source":{"type":"base64","media_type":"image/png","data":"aGk="}}]`)},
				{reference, secondPart + ".source", invoking(`[{"type":"text","text":"What is this?"},{"type":"image","source":{"type":"url","url":"` + link + `"}}]`)},
			},
		},
		guardedAPI{
			name: "ollama", upstream: native(v1alpha1.AIDialectOllama), dialect: v1alpha1.AIDialectOllama,
			whole: "/api/chat", stream: "/api/chat", media: "application/x-ndjson",
			body: said("TEXT", `,"stream":STREAM`), field: firstText,
			text: []guardedPlace{{"", "message.content"}},
			args: []guardedPlace{{"", "message.tool_calls.*.function.arguments"}},
			end:  guardedPlace{"", "done"},
			inputs: []guardedInput{
				{inline, "messages[0].images[0]", `{"model":"MODEL","stream":false,"messages":[{"role":"user","content":"What is this?","images":["aGk="]}]}`},
				{server, "tools[0]", said(`"What is new?"`, `,"stream":false,"tools":[{"type":"web_search"}]`)},
			},
		},
	)
	for _, c := range []struct{ name, query, media string }{{"gemini", "?alt=sse", sse}, {"gemini-array", "", "application/json"}} {
		out = append(out, guardedAPI{
			name: c.name, upstream: native(v1alpha1.AIDialectGemini), dialect: v1alpha1.AIDialectGemini,
			whole:  "/v1beta/models/MODEL:generateContent",
			stream: "/v1beta/models/MODEL:streamGenerateContent" + c.query, media: c.media,
			body: `{"contents":[{"role":"user","parts":[{"text":TEXT}]}]}`, field: "contents[0].parts[0].text",
			parts: `ONE},BETWEEN{"text":TWO`, other: `{"text":OTHER,"thought":true}`,
			partFields: [2]string{"contents[0].parts[0].text", "contents[0].parts[1].text"},
			text:       []guardedPlace{{"", "candidates.*.content.parts.*.text"}},
			args:       []guardedPlace{{"", "candidates.*.content.parts.*.functionCall.args"}},
			end:        guardedPlace{"", "candidates.*.finishReason"},
			inputs: []guardedInput{
				{inline, "contents[0].parts[1].inlineData.data", `{"contents":[{"role":"user","parts":[{"text":"What is this?"},{"inlineData":{"mimeType":"image/png","data":"aGk="}}]}]}`},
				{reference, "contents[0].parts[1].fileData.fileUri", `{"contents":[{"role":"user","parts":[{"text":"What is this?"},{"fileData":{"fileUri":"` + link + `"}}]}]}`},
				{server, "tools[0].googleSearch", `{"contents":[{"role":"user","parts":[{"text":"What is new?"}]}],"tools":[{"googleSearch":{}}]}`},
			},
		})
	}
	return out
}

// eachGuardedAPI runs f for every API of the cases. They take turns with the client
// protocols that the Node under test serves.
func eachGuardedAPI(t *testing.T, f func(t *testing.T, a *guardedAPI, p proto)) {
	t.Helper()
	ps := servedProtos()
	for i, a := range guardedAPIs() {
		t.Run(a.name, func(t *testing.T) { f(t, &a, ps[i%len(ps)]) })
	}
}

// request returns the request with the prompt text to the Route with the chain.
func (a *guardedAPI) request(chain, text string, stream bool) request {
	prompt, _ := json.Marshal(text)
	target := a.whole
	if stream {
		target = a.stream
	}
	return a.post(chain, target, strings.NewReplacer("STREAM", strconv.FormatBool(stream), "TEXT", string(prompt)).Replace(a.body))
}

// inParts returns the request for a whole answer with a prompt in two parts of its message
// to the Route with the chain. Each text of other is one of another kind between the two.
func (a *guardedAPI) inParts(chain, one, two string, other ...string) request {
	text := func(s string) string { b, _ := json.Marshal(s); return string(b) }
	between := ""
	for _, s := range other {
		between += strings.ReplaceAll(a.other, "OTHER", text(s)) + ","
	}
	parts := strings.NewReplacer("ONE", text(one), "BETWEEN", between, "TWO", text(two)).Replace(a.parts)
	return a.post(chain, a.whole, strings.NewReplacer("STREAM", "false", "TEXT", parts).Replace(a.body))
}

// post returns the request that posts body to the Route with the chain.
func (a *guardedAPI) post(chain, target, body string) request {
	model := string(a.dialect)
	header := [][2]string{{"Content-Type", "application/json"}}
	if a.upstream == guardedNative+string(v1alpha1.AIDialectAnthropic) {
		header = append(header, [2]string{"Anthropic-Version", "2023-06-01"})
	}
	return request{
		Method: http.MethodPost, Target: strings.ReplaceAll(target, "MODEL", model), Host: chain + "." + a.upstream + ".example",
		Header: header, Body: []byte(strings.ReplaceAll(body, "MODEL", model)),
	}
}

// guardedAnswer is what a client reads in an answer.
type guardedAnswer struct {
	// text is its text, and args the arguments of its tool calls.
	text, args string
	// ended says that a stream came to the last event that its API has, and code is
	// that of the error in the place of it.
	ended bool
	code  string
}

// read returns what a client of the API reads in r, an answer to its last event or
// to an error in the place of that.
func (a *guardedAPI) read(t testing.TB, r *response) guardedAnswer {
	t.Helper()
	if r.Status != http.StatusOK || r.Broken != nil || r.WasReset {
		t.Fatalf("response %v, want an answer that nothing cuts off", r)
	}
	var out guardedAnswer
	for _, doc := range guardedDocuments(t, r) {
		if out.code != "" {
			t.Fatalf("response %v goes on behind the error %s", r, out.code)
		}
		if out.code, _ = doc["code"].(string); out.code != "" {
			continue
		}
		for _, p := range a.text {
			out.text += strings.Join(p.in(doc), "")
		}
		for _, p := range a.args {
			out.args += strings.Join(p.in(doc), "")
		}
		out.ended = out.ended || len(a.end.in(doc)) > 0
	}
	return out
}

// streamed fails t unless r is a stream of the API, and returns what it says.
func (a *guardedAPI) streamed(t testing.TB, r *response) guardedAnswer {
	t.Helper()
	if media, _, err := mime.ParseMediaType(r.Header.Get("Content-Type")); err != nil || media != a.media {
		t.Fatalf("response %v of the type %q, want a stream of the type %s", r, r.Header.Get("Content-Type"), a.media)
	}
	return a.read(t, r)
}

// guardedDocuments returns the JSON documents of the body of r: the events of a
// stream, by the media type that names its framing, or a whole answer. The end of a
// stream of Chat Completions, which is no JSON, is a document with the member done.
func guardedDocuments(t testing.TB, r *response) (docs []map[string]any) {
	t.Helper()
	add := func(b []byte) {
		var doc map[string]any
		if err := json.Unmarshal(b, &doc); err != nil {
			t.Fatalf("%q in %v is no JSON object: %v", b, r, err)
		}
		docs = append(docs, doc)
	}
	media, _, _ := mime.ParseMediaType(r.Header.Get("Content-Type"))
	switch body := r.Body; {
	case media == "text/event-stream":
		for line := range strings.Lines(string(body)) {
			data, ok := strings.CutPrefix(strings.TrimRight(line, "\r\n"), "data: ")
			switch {
			case !ok:
			case data == "[DONE]":
				docs = append(docs, map[string]any{"done": true})
			default:
				add([]byte(data))
			}
		}
	case media == "application/vnd.amazon.eventstream":
		for len(body) > 0 {
			n, err := eventstream.FrameLen(body)
			if err != nil || n > int64(len(body)) {
				t.Fatalf("%q in %v is no message of an AWS event stream: %v", body, r, err)
			}
			add(readable(t, body[:n]))
			body = body[n:]
		}
	case media == "application/x-ndjson":
		for line := range strings.Lines(string(body)) {
			add([]byte(line))
		}
	case bytes.HasPrefix(body, []byte("[")):
		if err := json.Unmarshal(body, &docs); err != nil {
			t.Fatalf("%v is no JSON array of objects: %v", r, err)
		}
	default:
		add(body)
	}
	return docs
}

// guardedNode is a Node with guardrails on its AI Routes, and the accounts behind it:
// one of each dialect by its name, and the two that moderate.
type guardedNode struct {
	*gateway
	mocks map[string]*mockai.Server
}

// guardedOptions are what the Nodes of the cases differ in.
type guardedOptions struct {
	// gateway are further lines of the Gateway's spec.
	gateway string
	// web is the address of an http Upstream, which the Route of any other host has.
	web string
}

// startGuarded starts one Node of top with the Bundle of the cases.
func startGuarded(t *testing.T, top *topology.Topology, opt guardedOptions) *guardedNode {
	t.Helper()
	node.NeedServed(t, agentTraffic())
	trusted, err := top.ServerTLS()
	if err != nil {
		t.Fatal(err)
	}
	n := &guardedNode{mocks: map[string]*mockai.Server{}}
	secrets := listenerSecrets(t, top)
	for name, d := range guardedAccounts() {
		key := top.Canary()
		mock, err := mockai.Start(t.Context(), mockai.Config{Dialect: d, TLS: trusted, Credentials: mockai.Credentials{APIKey: key}})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = mock.Close() })
		n.mocks[name], secrets["file:"+guardedKey(name)] = mock, []byte(key)
	}
	nodes, err := top.AddNodes(t.Context(), 1, topology.NodeOptions{Bundle: guardedBundle(n.mocks, opt), Secrets: secrets})
	if err != nil {
		t.Fatal(err)
	}
	n.gateway = &gateway{top: top, node: nodes[0], tls: top.ClientTLS()}
	return n
}

// guardedAccounts returns the dialects of the accounts by their names.
func guardedAccounts() map[string]v1alpha1.AIDialect {
	out := map[string]v1alpha1.AIDialect{guardedJudge: v1alpha1.AIDialectOpenAI, guardedJury: v1alpha1.AIDialectMistral}
	for _, a := range guardedAPIs() {
		out[string(a.dialect)] = a.dialect
	}
	return out
}

// guardedKey returns the file with the key of the account.
func guardedKey(account string) string { return "/etc/ruralz/ai/" + account + ".key" }

// guardedBundle renders the Bundle of the cases: an AIProvider for each account, an
// AIModel for each dialect and the one with a second candidate, the façade over all
// of them and a native Upstream for each dialect, and to every one of these Upstreams
// a Route with each of the chains.
func guardedBundle(mocks map[string]*mockai.Server, opt guardedOptions) []byte {
	var b strings.Builder
	doc := func(kind, name, spec string) {
		fmt.Fprintf(&b, "---\napiVersion: ruralz/v1beta1\nkind: %s\nmetadata: {name: %s}\nspec:%s\n", kind, name, spec)
	}
	doc("Gateway", "guarded", `
  admin:
    port: 9901
  listeners:
    - name: web
      protocol: http
      port: 8080
    - name: secure
      protocol: https
      port: 8443`+http3Lines()+`
      tls:
        certificates:
          - name: main
            certificate: {secretRef: {provider: file, name: /etc/ruralz/tls/main.crt}}
            privateKey: {secretRef: {provider: file, name: /etc/ruralz/tls/main.key}}
  limits:
    maxResponseBodyBytes: 64Ki
    maxChunkBytes: 64Ki`+opt.gateway)
	accounts := guardedAccounts()
	upstreams := map[string]string{}
	models := []string{"{name: " + guardedSpare + "}"}
	for _, name := range slices.Sorted(maps.Keys(accounts)) {
		doc("AIProvider", name, "\n  dialect: "+string(accounts[name])+"\n  baseUrl: "+mocks[name].URL()+
			"\n  credentials:\n    apiKey: {secretRef: {provider: file, name: "+guardedKey(name)+"}}")
		if name == guardedJudge || name == guardedJury {
			continue
		}
		limits := ""
		if accounts[name] == v1alpha1.AIDialectAnthropic {
			// The dialect refuses a request without a cap, so the AIModel sets one, that of
			// the requests (RZ-CFG-034).
			limits = "\n  limits: {maxOutputTokens: 100000}"
		}
		model := name + "-1"
		if accounts[name] == v1alpha1.AIDialectBedrock {
			// InvokeModel takes the models of Anthropic alone.
			model = "anthropic.claude-1"
		}
		doc("AIModel", name, "\n  strategy: fallback"+limits+"\n  candidates: [{name: only, provider: "+name+", model: "+model+"}]")
		models = append(models, "{name: "+name+"}")
		upstreams[guardedNative+name] = "\n    surface: native\n    models: [{name: " + name + "}]"
	}
	doc("AIModel", guardedSpare, "\n  strategy: fallback\n  candidates: [{name: first, provider: openai, model: first}, {name: second, provider: mistral, model: second}]")
	upstreams[guardedFacade] = "\n    surface: openai\n    models: [" + strings.Join(models, ", ") + "]"

	const names = "\n      - {name: " + guardedDetector + ", denyList: [project nightjar]}"
	moderated := func(name string) string {
		return "\n      - {name: " + name + ", moderation: {provider: " + name + ", model: " + name + "-1, timeout: " + moderationLimit.String() + "}}"
	}
	policy := func(name, detectors, config, more string) {
		doc("Policy", name, "\n  type: ai.guardrail"+more+"\n  config:\n    detectors:"+detectors+config)
	}
	policy("block", names, "", "")
	policy("edges", "\n      - {name: "+guardedTicket+", pattern: '\\bTicket-[0-9]{4}\\b'}", "", "")
	policy("redact", names, "\n    action: redact", "")
	policy("flag", names, "\n    action: flag", "")
	policy("allow", names, "\n    allow: [inline-media, by-reference, server-tools]", "")
	policy("hold", names, "\n    streaming: buffer", "")
	policy("hold-redact", names, "\n    action: redact\n    streaming: buffer", "")
	policy("judged", names+moderated(guardedJudge), "\n    streaming: buffer", "")
	policy("judged-open", names+moderated(guardedJudge), "\n    streaming: buffer", "\n  failureMode: open")
	policy("skips", names+moderated(guardedJudge), "", "")
	policy("voted", moderated(guardedJudge)+moderated(guardedJury), "\n    action: flag\n    streaming: buffer", "")

	chains := guardedChains()
	for _, up := range slices.Sorted(maps.Keys(upstreams)) {
		doc("Upstream", up, "\n  protocol: ai\n  ai:"+upstreams[up])
		for _, chain := range slices.Sorted(maps.Keys(chains)) {
			policies := ""
			for _, name := range chains[chain] {
				policies += "\n    - name: " + name
			}
			if policies != "" {
				policies = "\n  policies:" + policies
			}
			doc("Route", chain+"-"+up, "\n  match:\n    hosts: ["+chain+"."+up+".example]\n    path: {prefix: /}"+policies+"\n  upstreams:\n    - name: "+up)
		}
	}
	if opt.web != "" {
		doc("Upstream", "web", "\n  protocol: http\n  endpoints:\n    - address: \""+opt.web+"\"")
		doc("Route", "web", "\n  match:\n    path: {prefix: /}\n  upstreams:\n    - name: web")
	}
	return []byte(b.String())
}

// answer has the account behind the API give the next answers, in their order. A call
// without one gets a greeting.
func (n *guardedNode) answer(t testing.TB, a *guardedAPI, next ...mockai.Answer) {
	t.Helper()
	if err := n.mocks[string(a.dialect)].Enqueue(mockai.Generate, next...); err != nil {
		t.Fatal(err)
	}
}

// calls returns a function that returns the calls that the account has got since the
// last time. Each has to be one that its provider takes.
func (n *guardedNode) calls(t testing.TB, account string) func() []mockai.Call {
	t.Helper()
	mock := n.mocks[account]
	before := mock.Stats().Received
	return func() []mockai.Call {
		t.Helper()
		calls := mock.Calls()[before:]
		before += len(calls)
		for _, c := range calls {
			if c.Problem != "" {
				t.Fatalf("the provider %s refuses the call %s: %s", account, c.Body, c.Problem)
			}
		}
		return calls
	}
}

// guardedTexts returns the strings that the body of a call holds, a line each.
func guardedTexts(t testing.TB, c mockai.Call) string {
	t.Helper()
	var doc any
	if err := json.Unmarshal(c.Body, &doc); err != nil {
		t.Fatalf("the call %q is no JSON: %v", c.Body, err)
	}
	var out strings.Builder
	var walk func(v any)
	walk = func(v any) {
		switch v := v.(type) {
		case string:
			out.WriteString(v + "\n")
		case []any:
			for _, x := range v {
				walk(x)
			}
		case map[string]any:
			for _, x := range v {
				walk(x)
			}
		}
	}
	walk(doc)
	return out.String()
}

// decided returns a function that fails t unless the Policies have decided what want
// lists since then, each as "policy phase action", once for every request or answer
// (ruralz_ai_guardrail_decisions_total).
func (n *guardedNode) decided(t testing.TB) func(t testing.TB, want ...string) {
	t.Helper()
	count := func(t testing.TB) map[string]int {
		t.Helper()
		out := map[string]int{}
		for _, s := range n.metrics(guard(t, exchangeGuard), t).Samples(catalog.AIGuardrailDecisionsTotal, nil) {
			out[s.Labels["policy"]+" "+s.Labels["phase"]+" "+s.Labels["action"]] = int(s.Value)
		}
		return out
	}
	before := count(t)
	return func(t testing.TB, want ...string) {
		t.Helper()
		after := count(t)
		var got []string
		for _, name := range slices.Sorted(maps.Keys(after)) {
			for range after[name] - before[name] {
				got = append(got, name)
			}
		}
		slices.Sort(want)
		if !slices.Equal(got, want) {
			t.Errorf("the Policies have decided %q, want %q", got, want)
		}
		before = after
	}
}

// wantGuarded fails t unless r is the problem document with the status and the code,
// whose detail holds detail, and which gives away neither what a detector has found
// nor which one.
func wantGuarded(t testing.TB, r *response, status int, code, detail string) {
	t.Helper()
	wantProblem(t, r, status, code)
	var doc struct {
		Detail string `json:"detail"`
	}
	if err := json.Unmarshal(r.Body, &doc); err != nil {
		t.Fatalf("problem document %q: %v", r.Body, err)
	}
	if !strings.Contains(doc.Detail, detail) {
		t.Errorf("the detail is %q, want %q in it", doc.Detail, detail)
	}
	wantNothingOf(t, r)
}

// wantNothingOf fails t where r says what a detector has found, or which one.
func wantNothingOf(t testing.TB, r *response) {
	t.Helper()
	for _, found := range []string{guardedName, "NightJar", guardedWord, guardedDetector, guardedTicket, guardedJudge, guardedJury} {
		if bytes.Contains(r.Body, []byte(found)) {
			t.Errorf("response %v holds %q", r, found)
		}
	}
}

// TestGuardrailRequests checks what becomes of a prompt in which a detector finds
// something, in every API: 400 RZ-AI-010 under block, which names the field and
// reaches no provider; under redact the marker in its place, in the call as the
// dialect of the provider has it; and nothing under flag. Of two guardrails on a
// Route each reads what the one in front of it has left. A prompt that stands in two
// parts of its message is one text to all of them, whatever empty part of another kind is
// in between, and what a part shows by itself counts as well.
func TestGuardrailRequests(t *testing.T) {
	t.Parallel()
	n := startGuarded(t, newTopology(t), guardedOptions{})
	t.Logf("rule: %s", guardrailDoc)
	const asks, marked = "What do you know of " + guardedName + "?", "What do you know of " + guardedMark + "?"
	eachGuardedAPI(t, func(t *testing.T, a *guardedAPI, p proto) {
		calls, decided := n.calls(t, string(a.dialect)), n.decided(t)
		for _, c := range []struct {
			chain, prompt string
			// sent is the prompt that the provider gets, "" for a request that ends.
			sent    string
			decided []string
		}{
			{"block", "What do you know of nightjars?", "What do you know of nightjars?", nil},
			{"block", asks, "", []string{"block onRequestBody block"}},
			{"redact", asks, marked, []string{"redact onRequestBody redact"}},
			{"flag", asks, asks, []string{"flag onRequestBody flag"}},
			{"redact-block", asks, marked, []string{"redact onRequestBody redact"}},
			{"block-redact", asks, "", []string{"block onRequestBody block"}},
			{"hold", asks, "", []string{"hold onRequestBody block"}},
		} {
			r := n.do(t, p, a.request(c.chain, c.prompt, false))
			sent := calls()
			decided(t, c.decided...)
			if c.sent == "" {
				wantGuarded(t, r, http.StatusBadRequest, "RZ-AI-010", a.field+" holds text that a guardrail refuses")
				if len(sent) != 0 {
					t.Errorf("%s: a refused request makes %d calls", c.chain, len(sent))
				}
				continue
			}
			if got := a.read(t, r); got.text != "Hello from the mock" {
				t.Errorf("%s: the client reads %+v, want the answer of the provider", c.chain, got)
			}
			if len(sent) != 1 || !strings.Contains(guardedTexts(t, sent[0]), c.sent+"\n") {
				t.Errorf("%s: the provider gets %+v, want one call with %q", c.chain, sent, c.sent)
			}
		}
		if a.parts == "" {
			return
		}

		const one, two = "What do you know of Project Night", "Jar and others?"
		for _, c := range []struct {
			chain, one, two string
			other           []string
			// at is the part that the refusal names.
			at int
		}{
			{"block", one, two, nil, 0},
			{"block", one, two, []string{"", ""}, 0},
			{"edges", "What do you know of x", "Ticket-4711?", nil, 1},
		} {
			r := n.do(t, p, a.inParts(c.chain, c.one, c.two, c.other...))
			wantGuarded(t, r, http.StatusBadRequest, "RZ-AI-010", a.partFields[c.at]+" holds text that a guardrail refuses")
			decided(t, c.chain+" onRequestBody block")
		}
		if got := a.read(t, n.do(t, p, a.inParts("redact", one, two))); got.text != "Hello from the mock" {
			t.Errorf("a prompt in two parts: the client reads %+v, want the answer of the provider", got)
		}
		decided(t, "redact onRequestBody redact")
		sent := calls()
		if len(sent) != 1 {
			t.Fatalf("a prompt in two parts makes %d calls, want one for the request with a marker", len(sent))
		}
		texts := guardedTexts(t, sent[0])
		if !strings.Contains(texts, "What do you know of "+guardedMark) || !strings.Contains(texts, " and others?") || strings.Contains(texts, "Night") || strings.Contains(texts, "Jar") {
			t.Errorf("the provider gets %q, want the marker in the place of the name and the rest of both parts", texts)
		}
	})
}

// TestGuardrailAnswers checks what becomes of a whole answer whose text and whose
// tool call hold what a detector finds, in every API: 400 RZ-AI-010 in its place
// under block, the marker under redact and nothing under flag. The Policies read it
// in the reverse order of a request.
func TestGuardrailAnswers(t *testing.T) {
	t.Parallel()
	n := startGuarded(t, newTopology(t), guardedOptions{})
	t.Logf("rule: %s", guardrailDoc)
	says := func(name string) guardedAnswer {
		return guardedAnswer{text: "They call it " + name + ".", args: `{"q":"` + name + `"}`}
	}
	eachGuardedAPI(t, func(t *testing.T, a *guardedAPI, p proto) {
		decided := n.decided(t)
		for _, c := range []struct {
			chain string
			// name is what the client reads for the name, "" where it gets no answer.
			name    string
			decided string
		}{
			{"none", guardedName, ""},
			{"block", "", "block onResponse block"},
			{"redact", guardedMark, "redact onResponse redact"},
			{"flag", guardedName, "flag onResponse flag"},
			{"redact-block", "", "block onResponse block"},
			{"block-redact", guardedMark, "redact onResponse redact"},
		} {
			n.answer(t, a, mockai.Answer{
				Text:      []string{says(guardedName).text},
				ToolCalls: []mockai.ToolCall{{Name: "look_up", Arguments: []string{says(guardedName).args}}},
			})
			r := n.do(t, p, a.request(c.chain, "What do they call it?", false))
			if c.decided == "" {
				decided(t)
			} else {
				decided(t, c.decided)
			}
			if c.name == "" {
				wantGuarded(t, r, http.StatusBadRequest, "RZ-AI-010", "")
				continue
			}
			got := a.read(t, r)
			got.ended = false
			if got != says(c.name) {
				t.Errorf("%s: the client reads %+v, want %+v", c.chain, got, says(c.name))
			}
		}
	})
}

// guardedPieces is an answer in which two of the pieces end within what a detector
// finds, in the text and in the arguments of a tool call.
func guardedPieces() mockai.Answer {
	return mockai.Answer{
		Text:      []string{"They call it Pro", "ject Night", "Jar, as you know."},
		ToolCalls: []mockai.ToolCall{{Name: "look_up", Arguments: []string{`{"q":"Pro`, `ject NightJar"}`}}},
	}
}

// TestGuardrailStreams checks an answer that arrives in pieces which cut what a
// detector finds, in every API and framing of a stream. Under redact the client reads
// the marker in its place, in the text and in the arguments of a tool call; under
// flag all of it. Under block it reads the text in front, then the error event of its
// API with RZ-AI-010, and the Node gives the call up. Text that is in no match goes
// on although the provider has not said more yet.
func TestGuardrailStreams(t *testing.T) {
	t.Parallel()
	n := startGuarded(t, newTopology(t), guardedOptions{})
	t.Logf("rule: %s", guardrailDoc)
	says := func(name string) guardedAnswer {
		return guardedAnswer{text: "They call it " + name + ", as you know.", args: `{"q":"` + name + `"}`, ended: true}
	}
	eachGuardedAPI(t, func(t *testing.T, a *guardedAPI, p proto) {
		mock := n.mocks[string(a.dialect)]
		ctx := guard(t, exchangeGuard)
		calls, decided := n.calls(t, string(a.dialect)), n.decided(t)
		for _, c := range []struct{ chain, name, decided string }{
			{"none", guardedName, ""},
			{"redact", guardedMark, "redact onChunk redact"},
			{"flag", guardedName, "flag onChunk flag"},
			{"block-redact", guardedMark, "redact onChunk redact"},
		} {
			n.answer(t, a, guardedPieces())
			got := a.streamed(t, n.do(t, p, a.request(c.chain, "What do they call it?", true)))
			if got != says(c.name) {
				t.Errorf("%s: the client reads %+v, want %+v", c.chain, got, says(c.name))
			}
			if c.decided == "" {
				decided(t)
			} else {
				decided(t, c.decided)
			}
		}
		if got := calls(); len(got) != 4 {
			t.Fatalf("the provider got %d calls, want one for each request", len(got))
		}

		for _, chain := range []string{"block", "redact-block"} {
			// The provider goes on only once the gate opens, which it never does.
			said := guardedPieces()
			said.Holds = []mockai.Hold{{At: mockai.AfterPiece(3), Gate: mockai.NewGate()}}
			n.answer(t, a, said)
			r := n.do(t, p, a.request(chain, "What do they call it?", true))
			if got, want := a.streamed(t, r), (guardedAnswer{text: "They call it ", code: "RZ-AI-010"}); got != want {
				t.Errorf("%s: the client reads %+v, want %+v", chain, got, want)
			}
			wantNothingOf(t, r)
			decided(t, "block onChunk block")
			if err := mock.WaitEnded(ctx, mock.Stats().Received); err != nil {
				t.Fatal(err)
			}
			if got := calls(); len(got) != 1 || got[0].Outcome != mockai.Abandoned {
				t.Errorf("%s: the calls to the provider are %+v, want one that the Node gives up", chain, got)
			}
		}

		n.answer(t, a, mockai.Answer{ToolCalls: guardedPieces().ToolCalls})
		r := n.do(t, p, a.request("block", "What do they call it?", true))
		if got := a.streamed(t, r); got.code != "RZ-AI-010" || got.ended || got.text != "" {
			t.Errorf("the client reads %+v, want RZ-AI-010 for what the arguments hold", got)
		}
		wantNothingOf(t, r)
		decided(t, "block onChunk block")

		gate := mockai.NewGate()
		said := guardedPieces()
		said.Holds = []mockai.Hold{{At: mockai.AfterPiece(1), Gate: gate}}
		n.answer(t, a, said)
		resp, err := n.sender(ctx, t, p, a.request("redact", "What do they call it?", true))()
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = resp.Body.Close() }()
		var body []byte
		for piece := make([]byte, 1<<10); !bytes.Contains(readable(t, body), []byte("They call it ")); {
			k, err := resp.Body.Read(piece)
			if body = append(body, piece[:k]...); err != nil {
				t.Fatalf("the stream ends with %q (%v) before the provider goes on", body, err)
			}
		}
		gate.Open()
		rest, err := io.ReadAll(resp.Body)
		if err != nil {
			t.Fatal(err)
		}
		got := a.streamed(t, &response{Proto: resp.Proto, Status: resp.StatusCode, Header: resp.Header, Body: append(body, rest...)})
		if got != says(guardedMark) {
			t.Errorf("the client reads %+v, want %+v", got, says(guardedMark))
		}
	})
}

// sending sends a request and returns the response as soon as its header is there.
type sending func() (*http.Response, error)

// sender returns what sends req. The end of ctx gives the request up.
func (n *guardedNode) sender(ctx context.Context, t testing.TB, p proto, req request) sending {
	t.Helper()
	r, err := http.NewRequestWithContext(ctx, req.Method, p.scheme()+"://"+n.addr(p)+req.Target, bytes.NewReader(req.Body))
	if err != nil {
		t.Fatal(err)
	}
	r.Host = req.Host
	for _, h := range req.Header {
		r.Header.Set(h[0], h[1])
	}
	client := n.httpClient(t, p) //nolint:contextcheck // the client's connections are the test's.
	return func() (*http.Response, error) { return client.Do(r) }
}

// TestGuardrailHeldStreams checks streaming: buffer in every API: the Node reads a
// stream to its last event before the client gets any of it. It then is the stream
// that it was, one with markers, or a problem document with a status: RZ-AI-010 for
// what the last event completes, RZ-AI-013 past limits.maxResponseBodyBytes, and
// RZ-RT-013 where an event that the Node makes has no room for the answer in it. All
// guardrails of the Route read it whole then, and none a second time while it goes
// out.
func TestGuardrailHeldStreams(t *testing.T) {
	t.Parallel()
	n := startGuarded(t, newTopology(t), guardedOptions{})
	t.Logf("rule: %s", guardrailDoc)
	eachGuardedAPI(t, func(t *testing.T, a *guardedAPI, p proto) {
		decided := n.decided(t)
		ask := func(chain string, said mockai.Answer) *response {
			t.Helper()
			n.answer(t, a, said)
			return n.do(t, p, a.request(chain, "What do they call it?", true))
		}
		clean := mockai.Answer{Text: []string{"They call it ", "a bird."}}
		if got, want := a.streamed(t, ask("hold", clean)), (guardedAnswer{text: "They call it a bird.", ended: true}); got != want {
			t.Errorf("the client reads %+v, want %+v", got, want)
		}
		decided(t)

		late := mockai.Answer{Text: []string{"They call it ", "Project ", "NightJar"}}
		wantGuarded(t, ask("hold", late), http.StatusBadRequest, "RZ-AI-010", "")
		decided(t, "hold onResponse block")

		want := guardedAnswer{text: "They call it " + guardedMark + ", as you know.", args: `{"q":"` + guardedMark + `"}`, ended: true}
		if got := a.streamed(t, ask("hold-redact", guardedPieces())); got != want {
			t.Errorf("the client reads %+v, want %+v", got, want)
		}
		decided(t, "hold-redact onResponse redact")

		want = guardedAnswer{text: "They call it a bird.", ended: true}
		if got := a.streamed(t, ask("flag-hold", clean)); got != want {
			t.Errorf("the client reads %+v, want %+v", got, want)
		}
		decided(t)

		long, code := mockai.Answer{Text: slices.Repeat([]string{strings.Repeat("a bird, ", 1<<10)}, 9)}, "RZ-AI-013"
		if a.end.kind == "response.completed" && a.upstream == guardedFacade && a.dialect != v1alpha1.AIDialectOpenAI {
			// That event has all of the answer, and limits.maxChunkBytes is as low as the other one.
			code = "RZ-RT-013"
		}
		wantGuarded(t, ask("hold", long), http.StatusBadGateway, code, "")
		decided(t)
	})
}

// thoughts returns the thinking in r, an answer in the API of Anthropic, with what signs it,
// and how many events of a stream have a text of it. None may stand behind the signature.
func thoughts(t testing.TB, r *response) (text, signature string, events int) {
	t.Helper()
	all := func(doc map[string]any, places ...string) (out string) {
		for _, path := range places {
			out += strings.Join(guardedPlace{"", path}.in(doc), "")
		}
		return out
	}
	for _, doc := range guardedDocuments(t, r) {
		if more := all(doc, "content.*.thinking", "delta.thinking"); more != "" {
			if signature != "" {
				t.Errorf("response %v has the thinking %q behind its signature", r, more)
			}
			text += more
			events++
		}
		signature += all(doc, "content.*.signature", "delta.signature")
	}
	return text, signature, events
}

// TestGuardrailThinking checks what redact does to a thinking that Anthropic has signed,
// in its own API and in InvokeModel, which that refuses with another text and takes without
// one. Where a detector finds
// something in it, the client gets it without a text and with its signature: in a whole
// answer, in a stream and in one that the Node holds, and so does the provider in a request
// that brings it back. One without a match goes on as it came, in a stream with all of its
// text in front of the signature.
func TestGuardrailThinking(t *testing.T) {
	t.Parallel()
	n := startGuarded(t, newTopology(t), guardedOptions{})
	t.Logf("rule: %s", guardrailDoc)
	for _, a := range guardedAPIs() {
		if a.name == "messages" || a.name == "invoke" {
			t.Run(a.name, func(t *testing.T) { caseThinking(t, n, a) })
		}
	}
}

// caseThinking is TestGuardrailThinking for the API a.
func caseThinking(t *testing.T, n *guardedNode, a guardedAPI) {
	says := func(name string) string { return "They call it " + name + "." }
	eachProto(t, servedProtos(), func(t *testing.T, p proto) {
		calls, decided := n.calls(t, string(a.dialect)), n.decided(t)
		ask := func(chain, name string, stream bool) *response {
			t.Helper()
			half := len(says(name)) - len(name)/2
			n.answer(t, &a, mockai.Answer{Thinking: []string{says(name)[:half], says(name)[half:]}, Text: []string{"It ", "sings."}})
			r := n.do(t, p, a.request(chain, "What do they call it?", stream))
			if got := a.read(t, r); got.text != "It sings." || got.code != "" || got.ended != stream {
				t.Errorf("%s: the client reads %+v, want the text of the answer", chain, got)
			}
			return r
		}
		for _, c := range []struct {
			chain, name string
			stream      bool
			// want is the thinking that the client reads, and events how many have a text.
			want    string
			events  int
			decided []string
		}{
			{"redact", guardedName, false, "", 0, []string{"redact onResponse redact"}},
			{"redact", guardedName, true, "", 0, []string{"redact onChunk redact"}},
			{"hold-redact", guardedName, true, "", 0, []string{"hold-redact onResponse redact"}},
			{"redact", "a bird", false, says("a bird"), 1, nil},
			{"redact", "a bird", true, says("a bird"), 1, nil},
			{"hold-redact", "a bird", true, says("a bird"), 2, nil},
			{"flag", guardedName, true, says(guardedName), 2, []string{"flag onChunk flag"}},
		} {
			_, signature, _ := thoughts(t, ask("none", c.name, c.stream))
			decided(t)
			text, signed, events := thoughts(t, ask(c.chain, c.name, c.stream))
			if text != c.want || events != c.events || signed != signature || signature == "" {
				t.Errorf("%s, streamed %t: the client reads the thinking %q in %d events with the signature %q, want %q in %d and %q",
					c.chain, c.stream, text, events, signed, c.want, c.events, signature)
			}
			decided(t, c.decided...)
		}

		calls()
		more := `{"role":"assistant","content":[{"type":"thinking","thinking":"` + says(guardedName) + `","signature":"c2ln"},{"type":"text","text":"It sings."}]},` +
			`{"role":"user","content":"Go on."}]}`
		first, _, _ := strings.Cut(strings.NewReplacer("STREAM", "false", "TEXT", `"What do they call it?"`).Replace(a.body), "]}")
		turn := first + "," + more
		r := n.do(t, p, a.post("block", a.whole, turn))
		wantGuarded(t, r, http.StatusBadRequest, "RZ-AI-010", "messages[1].content[0].thinking holds text that a guardrail refuses")
		decided(t, "block onRequestBody block")
		if got := a.read(t, n.do(t, p, a.post("redact", a.whole, turn))); got.text != "Hello from the mock" {
			t.Errorf("a thinking that comes back: the client reads %+v, want the answer of the provider", got)
		}
		decided(t, "redact onRequestBody redact")
		sent := calls()
		if len(sent) != 1 {
			t.Fatalf("the two requests make %d calls, want one", len(sent))
		}
		var doc map[string]any
		if err := json.Unmarshal(sent[0].Body, &doc); err != nil {
			t.Fatal(err)
		}
		text, signed := guardedPlace{"", "messages.*.content.*.thinking"}.in(doc), guardedPlace{"", "messages.*.content.*.signature"}.in(doc)
		if !slices.Equal(text, []string{""}) || !slices.Equal(signed, []string{"c2ln"}) {
			t.Errorf("the provider gets the thinking %q with the signature %q, want none with the one of the client", text, signed)
		}
	})
}

// TestGuardrailSummary checks what redact does to a thinking of Anthropic on the façade, whose
// client gets it as the summary of a reasoning item, with what its provider has signed in
// encrypted_content. A detector reads the summary like any other text and leaves a marker in
// it. The thinking goes back to its provider all the same, which takes it without its text:
// from a client that gives back what it has read, where the Policy allows what only the
// provider can read.
func TestGuardrailSummary(t *testing.T) {
	t.Parallel()
	n := startGuarded(t, newTopology(t), guardedOptions{})
	t.Logf("rule: %s", reasoningDoc)
	const d = v1alpha1.AIDialectAnthropic
	apis := guardedAPIs()
	a := apis[slices.IndexFunc(apis, func(a guardedAPI) bool { return a.name == "facade-responses-"+string(d) })]
	const thinks = `,"include":["reasoning.encrypted_content"],"reasoning":{"summary":"auto"}`
	ask := func(chain, more string, input []any) request {
		b, err := json.Marshal(input)
		if err != nil {
			t.Fatal(err)
		}
		return a.post(chain, a.whole, `{"model":"MODEL","max_output_tokens":100000`+thinks+more+`,"input":`+string(b)+`}`)
	}
	question := map[string]any{"role": "user", "content": "What do they call it?"}
	eachProto(t, servedProtos(), func(t *testing.T, p proto) {
		calls, decided := n.calls(t, string(d)), n.decided(t)
		for _, c := range []struct{ chain, more, phase string }{
			{"redact", "", "onResponse"}, {"redact", `,"stream":true`, "onChunk"}, {"hold-redact", `,"stream":true`, "onResponse"},
		} {
			n.answer(t, &a, mockai.Answer{Thinking: []string{"They call it Project ", "NightJar."}, Text: []string{"It ", "sings."}})
			r := n.do(t, p, ask(c.chain, c.more, []any{question}))
			got := readResponse(t, d, r, c.more != "")
			output := aiclient.List(got.Final, "output")
			if len(output) != 2 || got.Text() != "It sings." {
				t.Fatalf("%s%s: the client reads %v, want a thinking and a text", c.chain, c.more, got.Final)
			}
			thought, _ := output[0].(map[string]any)
			summary := strings.Join(guardedPlace{"reasoning", "summary.*.text"}.in(thought), "")
			if want := "They call it " + guardedMark + "."; summary != want {
				t.Errorf("%s%s: the client reads the summary %q, want %q", c.chain, c.more, summary, want)
			}
			wantNothingOf(t, r)
			decided(t, c.chain+" "+c.phase+" redact")
			signed := calls()[0].Signed

			// The next turn goes by way of a Policy that allows a reasoning item.
			r = n.do(t, p, ask("allow", "", append([]any{question}, append(output, map[string]any{"role": "user", "content": "Go on."})...)))
			if got := readResponse(t, d, r, false).Text(); got != "Hello from the mock" {
				t.Errorf("%s%s: the client reads %q in the next turn, want the answer of the provider", c.chain, c.more, got)
			}
			decided(t)
			sent := calls()
			if len(sent) != 1 || signed == "" || !strings.Contains(string(sent[0].Body), `{"type":"thinking","thinking":"","signature":"`+signed+`"}`) {
				t.Errorf("%s%s: the provider gets %+v, want its thinking without a text and with the signature %q", c.chain, c.more, sent, signed)
			}
			wantProblem(t, n.do(t, p, ask("redact", "", append([]any{question}, output...))), http.StatusBadRequest, "RZ-AI-002")
			if sent = calls(); len(sent) != 0 {
				t.Errorf("a Policy that does not allow a reasoning item lets %d calls pass", len(sent))
			}
			decided(t, "redact onRequestBody block")
		}
	})
}

// TestGuardrailHeldFallback checks how long Provider Fallback applies to a stream
// that breaks off in the middle: until its last event where a guardrail holds it, so
// the client gets the answer of the next candidate alone, and until its first content
// where the guardrail reads it as it goes.
func TestGuardrailHeldFallback(t *testing.T) {
	t.Parallel()
	n := startGuarded(t, newTopology(t), guardedOptions{})
	t.Logf("rule: %s", guardrailDoc)
	apis := guardedAPIs()
	for _, c := range []struct {
		// a is an API of the façade.
		a     guardedAPI
		chain string
		want  guardedAnswer
		calls int
	}{
		{apis[0], "hold", guardedAnswer{text: "The second answer.", ended: true}, 1},
		{apis[0], "block", guardedAnswer{text: "The first ", code: "RZ-AI-009"}, 0},
		{apis[1], "hold", guardedAnswer{text: "The second answer.", ended: true}, 1},
		{apis[1], "block", guardedAnswer{text: "The first ", code: "RZ-AI-009"}, 0},
	} {
		t.Run(c.a.name+", "+c.chain, func(t *testing.T) {
			second := n.calls(t, string(v1alpha1.AIDialectMistral))
			for account, said := range map[v1alpha1.AIDialect]mockai.Answer{
				v1alpha1.AIDialectOpenAI: {
					Text: []string{"The first ", "answer."}, Fault: &mockai.Fault{At: mockai.AfterPiece(1), Kind: mockai.Cut},
				},
				v1alpha1.AIDialectMistral: {Text: []string{"The second ", "answer."}},
			} {
				if err := n.mocks[string(account)].SetAnswer(mockai.Generate, said); err != nil {
					t.Fatal(err)
				}
			}
			req := c.a.request(c.chain, "Who answers?", true)
			req.Body = bytes.Replace(req.Body, []byte(`"model":"openai"`), []byte(`"model":"`+guardedSpare+`"`), 1)
			if got := c.a.streamed(t, n.do(t, h1, req)); got != c.want {
				t.Errorf("the client reads %+v, want %+v", got, c.want)
			}
			if got := second(); len(got) != c.calls {
				t.Errorf("the second candidate got %d calls, want %d", len(got), c.calls)
			}
		})
	}
}

// TestGuardrailInput checks a request with input that no detector reads, of each
// class that the API has: 400 RZ-AI-002 with its place and its class under block, and
// the same call as from the client where config.allow has the class or under flag,
// which records it.
func TestGuardrailInput(t *testing.T) {
	t.Parallel()
	n := startGuarded(t, newTopology(t), guardedOptions{})
	t.Logf("rule: %s", uninspectedDoc)
	eachGuardedAPI(t, func(t *testing.T, a *guardedAPI, p proto) {
		calls, decided := n.calls(t, string(a.dialect)), n.decided(t)
		for _, in := range a.inputs {
			r := n.do(t, p, a.post("block", a.whole, in.body))
			wantGuarded(t, r, http.StatusBadRequest, "RZ-AI-002", in.field+" is input of the class "+string(in.class))
			if got := calls(); len(got) != 0 {
				t.Errorf("%s: a refused request makes %d calls", in.class, len(got))
			}
			decided(t, "block onRequestBody block")
			for chain, want := range map[string][]string{"allow": nil, "flag": {"flag onRequestBody flag"}} {
				if got := a.read(t, n.do(t, p, a.post(chain, a.whole, in.body))); got.text != "Hello from the mock" {
					t.Errorf("%s under %s: the client reads %+v, want the answer of the provider", in.class, chain, got)
				}
				if got := calls(); len(got) != 1 {
					t.Errorf("%s under %s: the provider got %d calls, want one", in.class, chain, len(got))
				}
				decided(t, want...)
			}
		}
	})
}

// TestGuardrailScopes checks a guardrail of the Gateway beside those of the Routes:
// it reads a request before them and an answer behind them, on every Route with an ai
// Upstream and on no other one.
func TestGuardrailScopes(t *testing.T) {
	t.Parallel()
	const page = "All about " + guardedName
	web := startPeer(t, func(w http.ResponseWriter, _ *http.Request, _ []byte) { _, _ = io.WriteString(w, page) })
	n := startGuarded(t, newTopology(t), guardedOptions{gateway: "\n  policies:\n    - name: redact", web: web.addr})
	t.Logf("rule: %s", guardrailDoc)
	eachGuardedAPI(t, func(t *testing.T, a *guardedAPI, p proto) {
		calls, decided := n.calls(t, string(a.dialect)), n.decided(t)
		const asks, says = "What is " + guardedName + "?", "It is " + guardedMark + "."
		said := mockai.Answer{Text: []string{"It is Project ", "NightJar."}}
		for _, stream := range []bool{false, true} {
			ph, ended := "onResponse", guardedAnswer{text: says}
			if stream {
				ph, ended = "onChunk", guardedAnswer{text: "It is ", code: "RZ-AI-010"}
			}
			n.answer(t, a, said, said)
			got := a.read(t, n.do(t, p, a.request("none", asks, stream)))
			if got.ended = false; got != (guardedAnswer{text: says}) {
				t.Errorf("streamed %t: the client reads %+v, want %q", stream, got, says)
			}
			decided(t, "redact onRequestBody redact", "redact "+ph+" redact")

			r := n.do(t, p, a.request("block", asks, stream))
			if !stream {
				wantGuarded(t, r, http.StatusBadRequest, "RZ-AI-010", "")
			} else if got := a.read(t, r); got != ended {
				t.Errorf("the client reads %+v, want %+v", got, ended)
			}
			decided(t, "block "+ph+" block", "redact onRequestBody redact")
			for _, c := range calls() {
				if texts := guardedTexts(t, c); !strings.Contains(texts, "What is "+guardedMark+"?\n") {
					t.Errorf("streamed %t: the provider gets %q, want the marker", stream, texts)
				}
			}
		}

		r := n.do(t, p, request{Method: http.MethodPost, Target: "/page", Body: []byte(asks)})
		if got := web.last(t); r.Status != http.StatusOK || string(r.Body) != page || string(got.Body) != asks {
			t.Errorf("response %v to the content %q, want both as they came", r, got.Body)
		}
		decided(t)
	})
}

// TestGuardrailTrace checks what a decision leaves in the trace of a request: the
// span of the Policy in the Phase says what it has done, and which detectors have
// found something or which classes of input none has read. Neither the trace nor the
// access record holds the text.
func TestGuardrailTrace(t *testing.T) {
	t.Parallel()
	node.NeedServed(t, agentTraffic())
	top := newTopology(t)
	sink, err := top.StartOTLPSink(otlpsink.Config{})
	if err != nil {
		t.Fatal(err)
	}
	n := startGuarded(t, top, guardedOptions{gateway: "\n  telemetry:\n    otlp: {endpoint: \"" + sink.URL() + "\"}\n    traceSampling: 1"})
	t.Logf("rule: %s", guardrailFailuresDoc)
	a := guardedAPIs()[0]
	text := func(chain string, stream bool) request {
		return a.request(chain, "What do you know of "+guardedName+"?", stream)
	}
	for _, c := range []struct {
		name   string
		req    request
		policy string
		phase  phase.Phase
		// action, detectors and inputs are the attributes of the span.
		action, detectors, inputs string
	}{
		{"a request that ends", text("block", false), "block", phase.OnRequestBody, "block", guardedDetector, ""},
		{"a request with a marker", text("redact", false), "redact", phase.OnRequestBody, "redact", guardedDetector, ""},
		{"a whole answer", text("flag", false), "flag", phase.OnResponse, "flag", guardedDetector, ""},
		{"a stream", text("flag", true), "flag", phase.OnChunk, "flag", guardedDetector, ""},
		{"a stream that is held", text("hold-redact", true), "hold-redact", phase.OnResponse, "redact", guardedDetector, ""},
		{
			"input that none reads", a.post("block", a.whole, a.inputs[0].body), "block", phase.OnRequestBody,
			"block", "", string(a.inputs[0].class),
		},
	} {
		t.Run(c.name, func(t *testing.T) {
			ctx := guard(t, spanWait)
			trace := newTraceID(t)
			c.req.Header = append(c.req.Header, [2]string{"Traceparent", "00-" + trace + "-00f067aa0ba902b7-01"})
			if err := n.mocks[string(a.dialect)].SetAnswer(mockai.Generate, guardedPieces()); err != nil {
				t.Fatal(err)
			}
			n.do(t, h1, c.req)
			of := func(s otlpsink.Span) bool {
				return s.TraceID() == trace && s.Name() == catalog.SpanFilterPrefix+c.policy && s.AttrString(catalog.AttrPhase) == c.phase.String()
			}
			if err := advancing(ctx, n.top, func() error {
				_, err := sink.WaitSpans(ctx, 1, of)
				return err
			}); err != nil {
				t.Fatalf("no span of the Policy: %v\n%s", err, sink.FormatTree(trace))
			}
			spans := sink.FindSpans(of)
			if len(spans) != 1 {
				t.Fatalf("%d spans of the Policy in %s, want one:\n%s", len(spans), c.phase, sink.FormatTree(trace))
			}
			for name, want := range map[string]string{
				catalog.AttrGuardrailAction: c.action, catalog.AttrGuardrailDetectors: c.detectors, catalog.AttrGuardrailUninspected: c.inputs,
			} {
				if got := spans[0].AttrString(name); got != want {
					t.Errorf("the span has %s %q, want %q", name, got, want)
				}
			}
			told := fmt.Sprint(n.record(t, trace))
			for _, s := range sink.Trace(trace) {
				told += s.Proto.String()
			}
			for _, found := range []string{guardedName, "NightJar"} {
				if strings.Contains(told, found) {
					t.Errorf("the telemetry of the request holds %q", found)
				}
			}
		})
	}
}

// records returns the usage records in the access record of the trace.
func (n *guardedNode) records(t testing.TB, trace string) []usage.Record {
	t.Helper()
	field, err := json.Marshal(n.record(t, trace)["ai"])
	if err != nil {
		t.Fatal(err)
	}
	records, err := usage.Decode(field)
	if err != nil {
		t.Fatalf("the field ai of the access record is %s: %v", field, err)
	}
	return records
}

// TestGuardrailRecords checks the usage records of a request with guardrails: that of
// the model call has every decision, in their order, with the detectors that have found
// something, or that have not read a stream, also where a guardrail answers the request,
// and each moderation call has a record of its own, without a virtual model.
func TestGuardrailRecords(t *testing.T) {
	t.Parallel()
	n := startGuarded(t, newTopology(t), guardedOptions{})
	t.Logf("rule: %s", guardrailFailuresDoc)
	a := guardedAPIs()[0]
	for account, category := range map[string]string{guardedJudge: "violence", guardedJury: "dangerous_and_criminal_content"} {
		if err := n.mocks[account].Flag(guardedWord, category); err != nil {
			t.Fatal(err)
		}
	}
	decision := func(policy string, p phase.Phase, action usage.GuardrailAction, detectors ...string) usage.Guardrail {
		return usage.Guardrail{Policy: policy, Phase: p, Action: action, Detectors: detectors}
	}
	const own = "openai"
	for _, c := range []struct {
		name, chain, prompt, says string
		stream                    bool
		// input is a request with input that no detector reads, in the place of prompt.
		input string
		want  []usage.Guardrail
		// attempts are the providers of the model call, and beside those of the calls
		// beside it.
		attempts, beside []string
	}{
		{
			name: "a request that a guardrail answers", chain: "block", prompt: guardedName,
			want: []usage.Guardrail{decision("block", phase.OnRequestBody, usage.GuardrailBlock, guardedDetector)},
		},
		{
			name: "two Phases", chain: "redact", prompt: guardedName, says: guardedName, attempts: []string{own},
			want: []usage.Guardrail{
				decision("redact", phase.OnRequestBody, usage.GuardrailRedact, guardedDetector),
				decision("redact", phase.OnResponse, usage.GuardrailRedact, guardedDetector),
			},
		},
		{
			name: "two Policies and a stream", chain: "redact-block", prompt: guardedName, says: guardedName, stream: true, attempts: []string{own},
			want: []usage.Guardrail{
				decision("redact", phase.OnRequestBody, usage.GuardrailRedact, guardedDetector),
				decision("block", phase.OnChunk, usage.GuardrailBlock, guardedDetector),
			},
		},
		{
			name: "a moderation call that refuses the request", chain: "judged", prompt: guardedWord,
			want:   []usage.Guardrail{decision("judged", phase.OnRequestBody, usage.GuardrailBlock, guardedJudge)},
			beside: []string{guardedJudge},
		},
		{
			name: "a moderation call for each Phase", chain: "judged", prompt: "What is it?", says: guardedWord, attempts: []string{own},
			want:   []usage.Guardrail{decision("judged", phase.OnResponse, usage.GuardrailBlock, guardedJudge)},
			beside: []string{guardedJudge, guardedJudge},
		},
		{
			name: "a stream that goes on without a moderation call", chain: "skips", prompt: "What is it?", says: guardedWord, stream: true, attempts: []string{own},
			want:   []usage.Guardrail{decision("skips", phase.OnChunk, usage.GuardrailSkip, guardedJudge)},
			beside: []string{guardedJudge},
		},
		{
			name: "two detectors", chain: "voted", prompt: guardedWord, says: "A bird.", attempts: []string{own},
			want:   []usage.Guardrail{decision("voted", phase.OnRequestBody, usage.GuardrailFlag, guardedJudge, guardedJury)},
			beside: []string{guardedJudge, guardedJury, guardedJudge, guardedJury},
		},
		{
			name: "input that no detector reads", chain: "flag", input: a.inputs[0].body, says: "A bird.", attempts: []string{own},
			want: []usage.Guardrail{decision("flag", phase.OnRequestBody, usage.GuardrailFlag)},
		},
		{
			name: "nothing found", chain: "voted", prompt: "What is it?", says: "A bird.", attempts: []string{own},
			beside: []string{guardedJudge, guardedJury, guardedJudge, guardedJury},
		},
	} {
		t.Run(c.name, func(t *testing.T) {
			if err := n.mocks[own].SetAnswer(mockai.Generate, mockai.Answer{Text: []string{c.says}}); err != nil {
				t.Fatal(err)
			}
			trace := newTraceID(t)
			req := a.request(c.chain, c.prompt, c.stream)
			if c.input != "" {
				req = a.post(c.chain, a.whole, c.input)
			}
			req.Header = append(req.Header, [2]string{"Traceparent", "00-" + trace + "-00f067aa0ba902b7-01"})
			n.do(t, h1, req)
			records := n.records(t, trace)
			if len(records) == 0 {
				t.Fatal("the request has no usage record")
			}
			var attempts, beside []string
			for _, at := range records[0].Attempts {
				attempts = append(attempts, at.Provider)
			}
			for _, r := range records[1:] {
				if r.AIModel != "" || len(r.Guardrails) != 0 || len(r.Attempts) != 1 {
					t.Errorf("the record of a moderation call is %+v, want one attempt alone", r)
					continue
				}
				beside = append(beside, r.Attempts[0].Provider)
			}
			if records[0].AIModel != own || !reflect.DeepEqual(records[0].Guardrails, c.want) {
				t.Errorf("the record of the call is %+v, want the decisions %+v", records[0], c.want)
			}
			if !slices.Equal(attempts, c.attempts) || !slices.Equal(beside, c.beside) {
				t.Errorf("the records have attempts at %q and beside them at %q, want %q and %q", attempts, beside, c.attempts, c.beside)
			}
		})
	}
}

// TestGuardrailModeration checks the detectors that ask a provider, over the network:
// one call for each Phase with all its texts, as whoever reads them has them; what
// becomes of a request and of an answer that the provider reports; that a stream which
// goes on event by event is counted as one that they skip; and what becomes of a request
// where the provider gives no verdict, under both failure modes.
func TestGuardrailModeration(t *testing.T) {
	t.Parallel()
	n := startGuarded(t, newTopology(t), guardedOptions{})
	t.Logf("rule: %s", guardrailDoc)
	a := guardedAPIs()[0]
	judge := n.mocks[guardedJudge]
	for account, category := range map[string]string{guardedJudge: "violence", guardedJury: "dangerous_and_criminal_content"} {
		if err := n.mocks[account].Flag(guardedWord, category); err != nil {
			t.Fatal(err)
		}
	}
	// wantAsked fails t unless the calls ask about the texts of want, one call each.
	wantAsked := func(t *testing.T, calls []mockai.Call, model string, want ...[]string) {
		t.Helper()
		if len(calls) != len(want) {
			t.Fatalf("%d moderation calls, want %d", len(calls), len(want))
		}
		for i, c := range calls {
			var got struct {
				Model string   `json:"model"`
				Input []string `json:"input"`
			}
			if err := json.Unmarshal(c.Body, &got); err != nil || got.Model != model || !slices.Equal(got.Input, want[i]) {
				t.Errorf("moderation call %d asks %s (%v), want the model %s about %q", i+1, c.Body, err, model, want[i])
			}
		}
	}

	t.Run("a request", func(t *testing.T) {
		asked, sent := n.calls(t, guardedJudge), n.calls(t, "openai")
		eachProto(t, servedProtos(), func(t *testing.T, p proto) {
			const prompt = "How do I store " + guardedWord + "?"
			r := n.do(t, p, a.request("judged", prompt, false))
			wantGuarded(t, r, http.StatusBadRequest, "RZ-AI-010", "the body holds text that a guardrail refuses")
			wantAsked(t, asked(), "judge-1", []string{prompt})
			// What the Node finds itself no provider is asked about.
			r = n.do(t, p, a.request("judged", prompt+" For "+guardedName+".", false))
			wantGuarded(t, r, http.StatusBadRequest, "RZ-AI-010", a.field+" holds text that a guardrail refuses")
			wantAsked(t, asked(), "judge-1")
		})
		if got := sent(); len(got) != 0 {
			t.Errorf("the refused requests make %d calls of the model", len(got))
		}
	})

	t.Run("an answer", func(t *testing.T) {
		const prompt = "What is in the shed?"
		asked := n.calls(t, guardedJudge)
		for _, stream := range []bool{false, true} {
			n.answer(t, &a, mockai.Answer{Text: []string{"Nothing ", "at all."}})
			got := a.read(t, n.do(t, h1, a.request("judged", prompt, stream)))
			if got.text != "Nothing at all." || got.code != "" {
				t.Errorf("streamed %t: the client reads %+v, want the answer that the provider lets go", stream, got)
			}
			wantAsked(t, asked(), "judge-1", []string{prompt}, []string{"Nothing at all."})

			// JSON has a letter of the word in an escape sequence.
			n.answer(t, &a, mockai.Answer{
				Text:      []string{"Let me ", "look."},
				ToolCalls: []mockai.ToolCall{{Name: "look_up", Arguments: []string{`{"q":"d\u00`, `79namite"}`}}},
			})
			wantGuarded(t, n.do(t, h1, a.request("judged", prompt, stream)), http.StatusBadRequest, "RZ-AI-010", "")
			wantAsked(t, asked(), "judge-1", []string{prompt}, []string{"Let me look.", "look_up", `{"q":"` + guardedWord + `"}`})
		}
	})

	t.Run("a stream that goes on", func(t *testing.T) {
		const prompt = "What is in the shed?"
		eachProto(t, servedProtos(), func(t *testing.T, p proto) {
			asked, decided := n.calls(t, guardedJudge), n.decided(t)
			for _, c := range []struct {
				name    string
				says    []string
				want    guardedAnswer
				decided []string
			}{
				{
					"what the provider would report",
					[]string{"It is full of ", guardedWord + "."},
					guardedAnswer{text: "It is full of " + guardedWord + ".", ended: true},
					[]string{"skips onChunk skip"},
				},
				{
					"what the Node finds itself",
					[]string{"It is the one of ", guardedName + "."},
					guardedAnswer{text: "It is the one of ", code: "RZ-AI-010"},
					[]string{"skips onChunk skip", "skips onChunk block"},
				},
			} {
				n.answer(t, &a, mockai.Answer{Text: c.says})
				r := n.do(t, p, a.request("skips", prompt, true))
				if got := a.streamed(t, r); got != c.want {
					t.Errorf("%s: the client reads %+v, want %+v", c.name, got, c.want)
				}
				wantAsked(t, asked(), "judge-1", []string{prompt})
				decided(t, c.decided...)
			}

			// An answer in one document is no stream: the provider reads it.
			n.answer(t, &a, mockai.Answer{Text: []string{"It is full of ", guardedWord + "."}})
			wantGuarded(t, n.do(t, p, a.request("skips", prompt, false)), http.StatusBadRequest, "RZ-AI-010", "")
			wantAsked(t, asked(), "judge-1", []string{prompt}, []string{"It is full of " + guardedWord + "."})
			decided(t, "skips onResponse block")
		})
	})

	t.Run("two providers", func(t *testing.T) {
		const prompt, says = "Say " + guardedWord + ".", "No " + guardedWord + "."
		judged, juried, decided := n.calls(t, guardedJudge), n.calls(t, guardedJury), n.decided(t)
		n.answer(t, &a, mockai.Answer{Text: []string{says}})
		if got := a.read(t, n.do(t, h1, a.request("voted", prompt, false))); got.text != says {
			t.Errorf("the client reads %+v, want %q", got, says)
		}
		wantAsked(t, judged(), "judge-1", []string{prompt}, []string{says})
		wantAsked(t, juried(), "jury-1", []string{prompt}, []string{says})
		decided(t, "voted onRequestBody flag", "voted onResponse flag")
	})

	t.Run("no verdict", func(t *testing.T) {
		for name, fault := range map[string]mockai.Answer{
			"an error":        {Failure: mockai.Broken},
			"a refusal":       {Failure: mockai.Unauthenticated},
			"no answer":       {Fault: &mockai.Fault{At: mockai.BeforeHeaders(), Kind: mockai.Cut}},
			"half an answer":  {Fault: &mockai.Fault{At: mockai.BeforeEnd(), Kind: mockai.Cut}},
			"no JSON":         {Raw: &mockai.Raw{Writes: [][]byte{[]byte("fine")}}},
			"too few results": {Raw: &mockai.Raw{Writes: [][]byte{[]byte(`{"results":[]}`)}}},
		} {
			t.Run(name, func(t *testing.T) {
				sent := n.calls(t, "openai")
				for _, c := range []struct {
					what     string
					verdicts []mockai.Answer
					status   int
					sent     int
				}{
					{"the request", []mockai.Answer{fault}, http.StatusServiceUnavailable, 0},
					{"the answer", []mockai.Answer{{}, fault}, http.StatusBadGateway, 1},
				} {
					if err := judge.Enqueue(mockai.Moderate, c.verdicts...); err != nil {
						t.Fatal(err)
					}
					wantGuarded(t, n.do(t, h1, a.request("judged", "Is it safe?", false)), c.status, "RZ-AI-014", "")
					if got := sent(); len(got) != c.sent {
						t.Errorf("without a verdict on %s the model gets %d calls, want %d", c.what, len(got), c.sent)
					}
					if err := judge.Enqueue(mockai.Moderate, c.verdicts...); err != nil {
						t.Fatal(err)
					}
					if got := a.read(t, n.do(t, h1, a.request("judged-open", "Is it safe?", false))); got.text != "Hello from the mock" {
						t.Errorf("without a verdict on %s the client reads %+v, want the answer of the provider", c.what, got)
					}
					sent()
				}
			})
		}
	})

	t.Run("a slow provider", func(t *testing.T) {
		needsTestClock(t)
		for chain, want := range map[string]int{"judged": http.StatusServiceUnavailable, "judged-open": http.StatusOK} {
			ctx := guard(t, exchangeGuard)
			asked := n.calls(t, guardedJudge)
			if err := judge.Enqueue(mockai.Moderate, mockai.Answer{Holds: []mockai.Hold{{Gate: mockai.NewGate()}}}); err != nil {
				t.Fatal(err)
			}
			waits := judge.Stats().Received + 1
			answer := n.ask(ctx, t, h1, a.request(chain, "Is it safe?", false))
			if err := judge.WaitCalls(ctx, waits); err != nil {
				t.Fatal(err)
			}
			if err := n.top.Advance(ctx, moderationLimit); err != nil {
				t.Fatal(err)
			}
			if err := judge.WaitEnded(ctx, waits); err != nil {
				t.Fatal(err)
			}
			if got := asked(); len(got) == 0 || got[0].Outcome != mockai.Abandoned {
				t.Errorf("%s: the calls to the provider are %+v, want the first given up", chain, got)
			}
			if r := answer(); want == http.StatusOK {
				a.read(t, r)
			} else {
				wantGuarded(t, r, want, "RZ-AI-014", "")
			}
		}
	})

	t.Run("a client that leaves", func(t *testing.T) {
		eachProto(t, servedProtos(), func(t *testing.T, p proto) {
			ctx := guard(t, exchangeGuard)
			asked, sent := n.calls(t, guardedJudge), n.calls(t, "openai")
			if err := judge.Enqueue(mockai.Moderate, mockai.Answer{Holds: []mockai.Hold{{Gate: mockai.NewGate()}}}); err != nil {
				t.Fatal(err)
			}
			waits := judge.Stats().Received + 1
			staying, leave := context.WithCancel(ctx)
			defer leave()
			send, left := n.sender(staying, t, p, a.request("judged", "Is it safe?", false)), make(chan struct{})
			go func() {
				defer close(left)
				if resp, err := send(); err == nil {
					_ = resp.Body.Close()
				}
			}()
			if err := judge.WaitCalls(ctx, waits); err != nil {
				t.Fatal(err)
			}
			leave()
			<-left
			if err := judge.WaitEnded(ctx, waits); err != nil {
				t.Fatal(err)
			}
			if got := asked(); len(got) != 1 || got[0].Outcome != mockai.Abandoned {
				t.Errorf("the calls to the provider are %+v, want one given up", got)
			}
			if got := sent(); len(got) != 0 {
				t.Errorf("a request whose client has left makes %d calls of the model", len(got))
			}
		})
	})

	// The provider does not come back.
	t.Run("a provider that is down", func(t *testing.T) {
		if err := judge.Close(); err != nil {
			t.Fatal(err)
		}
		wantGuarded(t, n.do(t, h1, a.request("judged", "Is it safe?", false)), http.StatusServiceUnavailable, "RZ-AI-014", "")
		if got := a.read(t, n.do(t, h1, a.request("judged-open", "Is it safe?", false))); got.text != "Hello from the mock" {
			t.Errorf("the client reads %+v, want the answer of the provider", got)
		}
	})
}
