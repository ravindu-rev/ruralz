// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package mockai

import (
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"maps"
	"mime"
	"net/http"
	"net/url"
	"slices"
	"strings"

	"github.com/ravindu-rev/ruralz/pkg/config/v1alpha1"
)

// Operation is what a call asks a provider for.
type Operation string

// The operations.
const (
	// Generate is a completion, streamed or whole.
	Generate Operation = "generate"
	// Embed is an embedding, of every dialect but anthropic and bedrock.
	Embed Operation = "embed"
	// Moderate is POST /v1/moderations of openai and mistral.
	Moderate Operation = "moderate"
	// CountTokens is the count endpoint of a dialect; ollama has none.
	CountTokens Operation = "count tokens"
	// ListModels is the list of models; the runtime API of bedrock has none.
	ListModels Operation = "list models"
)

// request is one call as the mock read it.
type request struct {
	op       Operation
	wire     wire
	endpoint string
	// model is the model named by the path or by the body.
	model string
	// stream asks for a stream, usage for the usage within one of Chat
	// Completions, array for the JSON array gemini streams without alt=sse.
	stream, usage, array bool
	// prompt are the texts of the prompt, inputs those to embed or moderate.
	prompt, inputs []string
	// dimensions is the length asked of an embedding, base64 its form, and batch
	// the call of gemini that embeds several texts.
	dimensions    int
	base64, batch bool
	// container is the container that the call names, previous the response it
	// follows.
	container, previous string
	// invoked is what a call of bedrock asks for beside the answer.
	invoked

	// signedBy finds the reasoning that the account has signed with a signature, nil for
	// one that checks none. behind is a hash of the conversation that the answer goes on
	// with, and sealed asks for the reasoning of Responses encrypted.
	signedBy func(signature string) (given []thought, known bool)
	behind   [sha256.Size]byte
	sealed   bool
}

// refusal is why the mock does not answer a request as a provider would.
type refusal struct {
	failure Failure
	code    string
	// problem is what is wrong, for the message of the error and the log.
	problem string
}

func refuse(f Failure, format string, a ...any) *refusal {
	return &refusal{failure: f, problem: fmt.Sprintf(format, a...)}
}

// route finds the endpoint of the dialect d that method and path, the path
// as it was sent, name below prefix.
func route(d v1alpha1.AIDialect, prefix, method, path string) *request {
	path, ok := strings.CutPrefix(path, prefix)
	if !ok {
		return nil
	}
	switch d {
	case v1alpha1.AIDialectGemini:
		return routeGemini(method, path, prefix != "")
	case v1alpha1.AIDialectBedrock:
		return routeBedrock(method, path)
	default:
	}
	type endpoint struct {
		op   Operation
		wire wire
	}
	chat := map[string]endpoint{
		"POST /v1/chat/completions": {Generate, wireChat},
		"POST /v1/embeddings":       {Embed, wireChat},
		"GET /v1/models":            {ListModels, wireChat},
	}
	var table map[string]endpoint
	switch d {
	case v1alpha1.AIDialectOpenAI:
		table = chat
		table["POST /v1/responses"] = endpoint{Generate, wireResponses}
		table["POST /v1/responses/input_tokens"] = endpoint{CountTokens, wireResponses}
		table["POST /v1/moderations"] = endpoint{Moderate, wireChat}
	case v1alpha1.AIDialectMistral:
		table = chat
		table["POST /v1/responses/input_tokens"] = endpoint{CountTokens, wireResponses}
		table["POST /v1/moderations"] = endpoint{Moderate, wireChat}
	case v1alpha1.AIDialectOllama:
		table = chat
		table["POST /api/chat"] = endpoint{Generate, wireOllama}
		table["POST /api/embed"] = endpoint{Embed, wireOllama}
		table["GET /api/tags"] = endpoint{ListModels, wireOllama}
	case v1alpha1.AIDialectAnthropic:
		table = map[string]endpoint{
			"POST /v1/messages":              {Generate, wireMessages},
			"POST /v1/messages/count_tokens": {CountTokens, wireMessages},
			"GET /v1/models":                 {ListModels, wireMessages},
		}
	default:
	}
	name := method + " " + path
	e, ok := table[name]
	if !ok {
		return nil
	}
	return &request{op: e.op, wire: e.wire, endpoint: name}
}

// routeGemini finds an endpoint of gemini: below /v1beta or /v1, or, with a
// prefix that holds the version, as that of Vertex AI does, right below it.
func routeGemini(method, path string, versioned bool) *request {
	version := ""
	for _, v := range []string{"/v1beta", "/v1"} {
		if strings.HasPrefix(path, v+"/") {
			version = v
			break
		}
	}
	if version == "" && !versioned {
		return nil
	}
	rest := path[len(version):]
	if method == http.MethodGet && rest == "/models" {
		return &request{op: ListModels, wire: wireGemini, endpoint: "GET " + version + "/models"}
	}
	name, ok := strings.CutPrefix(rest, "/models/")
	if !ok || method != http.MethodPost {
		return nil
	}
	cut := strings.LastIndexByte(name, ':')
	if cut <= 0 || strings.Contains(name, "/") {
		return nil
	}
	model, err := url.PathUnescape(name[:cut])
	if err != nil {
		return nil
	}
	q := &request{op: Generate, wire: wireGemini, model: model}
	switch name[cut+1:] {
	case "generateContent":
	case "streamGenerateContent":
		q.stream = true
	case "embedContent":
		q.op = Embed
	case "batchEmbedContents":
		q.op, q.batch = Embed, true
	case "countTokens":
		q.op = CountTokens
	default:
		return nil
	}
	q.endpoint = "POST " + version + "/models/{model}:" + name[cut+1:]
	return q
}

// routeBedrock finds an endpoint of the runtime API of bedrock, whose model
// segment is an ID or a percent-encoded ARN.
func routeBedrock(method, path string) *request {
	name, ok := strings.CutPrefix(path, "/model/")
	segment, operation, cut := strings.Cut(name, "/")
	if !ok || !cut || method != http.MethodPost {
		return nil
	}
	model, err := url.PathUnescape(segment)
	if err != nil || model == "" {
		return nil
	}
	q := &request{op: Generate, wire: wireConverse, model: model, endpoint: "POST /model/{modelId}/" + operation}
	switch operation {
	case "converse":
	case "converse-stream":
		q.stream = true
	case "invoke":
		q.wire = wireInvoke
	case "invoke-with-response-stream":
		q.wire, q.stream = wireInvoke, true
	case "count-tokens":
		q.op = CountTokens
	default:
		return nil
	}
	return q
}

// stages is the filter of the list of anthropic by the stage of life of a model.
const stages = "lifecycle[]"

// parameters returns the query parameters that the provider takes: the switch of the
// beta calls of anthropic, the format of an answer of gemini, and those that page
// through a list of models or filter it
// (https://developers.openai.com/api/reference/resources/models/methods/list,
// https://platform.claude.com/docs/en/api/models/list,
// https://ai.google.dev/api/models#method:-models.list,
// https://docs.mistral.ai/openapi.yaml).
func (q *request) parameters(d v1alpha1.AIDialect) []string {
	switch {
	case d == v1alpha1.AIDialectOpenAI && q.op == ListModels:
		return []string{"limit", "order", "after"}
	case d == v1alpha1.AIDialectAnthropic && q.op == ListModels:
		return []string{"beta", "limit", "before_id", "after_id", stages}
	case d == v1alpha1.AIDialectMistral && q.op == ListModels:
		return []string{"provider", "model"}
	case d == v1alpha1.AIDialectAnthropic && q.op == Generate:
		return []string{"beta"}
	case d == v1alpha1.AIDialectGemini && q.op == ListModels:
		return []string{"alt", "pageSize", "pageToken"}
	case d == v1alpha1.AIDialectGemini:
		return []string{"alt"}
	default:
		return nil
	}
}

// read fills in q from the call and holds it to what the documentation of
// the provider requires of one, so that a request no provider would take
// does not pass. known reports whether an ID names stored state of the
// account.
func (q *request) read(d v1alpha1.AIDialect, r *http.Request, body []byte, known func(id string) bool) *refusal {
	query, err := url.ParseQuery(r.URL.RawQuery)
	if err != nil {
		return refuse(Invalid, "the query %q does not parse", r.URL.RawQuery)
	}
	for _, name := range slices.Sorted(maps.Keys(query)) {
		if !slices.Contains(q.parameters(d), name) || len(query[name]) != 1 && name != stages {
			return refuse(Invalid, "unknown query parameter %q", name)
		}
	}
	if len(query[stages]) > 3 {
		return refuse(Invalid, "%s: a list of at most 3 items is required", stages)
	}
	for _, stage := range query[stages] {
		if stage != "active" && stage != "deprecated" && stage != "retired" {
			return refuse(Invalid, "%s: %q is no stage of a model", stages, stage)
		}
	}
	q.array = q.stream && q.wire == wireGemini && query.Get("alt") != "sse"
	if q.wire == wireMessages && r.Header.Get("Anthropic-Version") == "" {
		return refuse(Invalid, "anthropic-version: header is required")
	}
	if d == v1alpha1.AIDialectBedrock {
		if why := q.readInvokeHeader(r.Header); why != nil {
			return why
		}
	}
	if q.op == ListModels {
		return nil
	}
	if media, _, err := mime.ParseMediaType(r.Header.Get("Content-Type")); err != nil || media != "application/json" {
		return refuse(Invalid, "the Content-Type %q is not application/json", r.Header.Get("Content-Type"))
	}
	var doc map[string]any
	if err := json.Unmarshal(body, &doc); err != nil || doc == nil {
		return refuse(Invalid, "the body is not a JSON object")
	}
	if !q.wire.inPath() {
		q.model, _ = get[string](doc, "model")
		// Only the moderation and the count of openai have a default model.
		optional := d == v1alpha1.AIDialectOpenAI && (q.op == Moderate || q.op == CountTokens)
		if q.model == "" && !optional {
			return refuse(Invalid, "you must provide a model parameter")
		}
	}
	if d == v1alpha1.AIDialectMistral {
		if x := q.extra(doc); x != "" {
			return refuse(Invalid, "Extra inputs are not permitted: %s", x)
		}
	}
	switch q.op {
	case Embed:
		if q.batch {
			return q.readBatch(doc)
		}
		return q.readEmbed(doc)
	case Moderate:
		if q.inputs = moderated(doc["input"]); len(q.inputs) == 0 {
			return refuse(Invalid, "input: a text or a list of inputs is required")
		}
		return nil
	case CountTokens:
		return q.readCount(doc)
	default:
		return q.readGenerate(d, doc, known)
	}
}

// extra returns the first member of doc that mistral does not take, whose
// schemas are closed (https://docs.mistral.ai/openapi.yaml,
// ChatCompletionRequest, EmbeddingRequest, ClassificationRequest and
// CountResponseInputTokensRequest); "" for none.
func (q *request) extra(doc map[string]any) string {
	var fields []string
	switch q.op {
	case Embed:
		fields = []string{"model", "metadata", "output_dimension", "output_dtype", "encoding_format", "input"}
	case Moderate:
		fields = []string{"model", "metadata", "input"}
	case CountTokens:
		fields = []string{
			"model", "input", "instructions", "parallel_tool_calls", "previous_response_id", "truncation", "tools",
			"tool_choice", "reasoning", "conversation", "prompt", "text",
		}
	default:
		fields = []string{
			"model", "temperature", "top_p", "max_tokens", "stream", "stop", "random_seed", "metadata", "messages",
			"response_format", "tools", "tool_choice", "presence_penalty", "frequency_penalty", "min_tokens",
			"repetition_penalty", "top_k", "logprobs", "top_logprobs", "prompt_logprobs", "top_prompt_logprobs", "n",
			"prediction", "parallel_tool_calls", "reasoning_effort", "prompt_mode", "guardrails", "prompt_cache_key",
			"service_tier", "watermarking", "safe_prompt",
		}
	}
	for _, name := range slices.Sorted(maps.Keys(doc)) {
		if !slices.Contains(fields, name) {
			return name
		}
	}
	return ""
}

// readGenerate reads a call that generates.
func (q *request) readGenerate(d v1alpha1.AIDialect, doc map[string]any, known func(string) bool) *refusal {
	list, required := "messages", true
	switch q.wire {
	case wireGemini:
		list = "contents"
	case wireResponses:
		list, required = "input", false
	default:
	}
	if items, ok := get[[]any](doc, list); required && (!ok || len(items) == 0) {
		return refuse(Invalid, "%s: a list with at least one element is required", list)
	}
	q.prompt = prompt(q.wire, doc)
	if q.wire == wireResponses && len(q.prompt) == 0 {
		return refuse(Invalid, "input: a text or a list of items is required")
	}
	if v, sent := doc["stream"]; sent && !q.wire.inPath() {
		on, ok := v.(bool)
		if !ok {
			return refuse(Invalid, "stream: a boolean is required")
		}
		q.stream = on
	} else if q.wire == wireOllama {
		q.stream = true // https://docs.ollama.com/api/streaming
	}
	switch q.wire {
	case wireChat:
		if options, sent := doc["stream_options"]; sent && options != nil {
			if !q.stream {
				return refuse(Invalid, "The 'stream_options' parameter is only allowed when 'stream' is enabled.")
			}
			q.usage, _ = get[bool](options, "include_usage")
		}
	case wireConverse:
		if why := q.readGuardrail(doc); why != nil {
			return why
		}
	case wireMessages, wireInvoke:
		if q.wire == wireInvoke {
			if why := q.readInvoke(doc); why != nil {
				return why
			}
		}
		if n, ok := get[float64](doc, "max_tokens"); !ok || n < 1 {
			return refuse(Invalid, "max_tokens: Field required")
		}
	default:
	}
	if why := q.readReasoning(doc); why != nil {
		return why
	}
	return q.readStored(d, doc, known)
}

// readStored refuses a call that names stored state the account does not
// have, and keeps the container and the response it goes on with
// (docs/architecture/06-ai-llm-gateway.md "Shared provider accounts").
func (q *request) readStored(d v1alpha1.AIDialect, doc map[string]any, known func(string) bool) *refusal {
	type stored struct{ place, id string }
	var ids []stored
	name := func(place string, v any) string {
		id, _ := v.(string)
		if id != "" {
			ids = append(ids, stored{place, id})
		}
		return id
	}
	list := func(name string) []any { l, _ := get[[]any](doc, name); return l }
	switch q.wire {
	case wireResponses:
		if q.previous = name("previous_response_id", doc["previous_response_id"]); q.previous != "" && !known(q.previous) {
			return &refusal{Invalid, "previous_response_not_found", fmt.Sprintf("Previous response with id '%s' not found.", q.previous)}
		}
		options, _ := get[map[string]any](doc, "prompt_cache_options")
		name("prompt_cache_options.comparison_response_id", options["comparison_response_id"])
		for i, x := range list("input") {
			item, _ := x.(map[string]any)
			name(fmt.Sprintf("input[%d].id", i), item["id"])
			name(fmt.Sprintf("input[%d].container_id", i), item["container_id"])
		}
		for i, x := range list("tools") {
			tool, _ := x.(map[string]any)
			if id := name(fmt.Sprintf("tools[%d].container", i), tool["container"]); id != "" {
				q.container = id
			}
		}
	case wireChat:
		for i, x := range list("messages") {
			audio, _ := get[map[string]any](x, "audio")
			name(fmt.Sprintf("messages[%d].audio.id", i), audio["id"])
		}
	case wireMessages, wireInvoke:
		if q.container = name("container", doc["container"]); q.container == "" {
			container, _ := get[map[string]any](doc, "container")
			q.container = name("container.id", container["id"])
		}
	case wireGemini:
		for _, field := range []string{"cachedContent", "cached_content"} {
			name(field, doc[field])
		}
	default:
	}
	for _, s := range ids {
		if known(s.id) {
			continue
		}
		if d == v1alpha1.AIDialectGemini {
			return refuse(Forbidden, "%s: %q not found (or permission denied)", s.place, s.id)
		}
		return refuse(Invalid, "%s: nothing stored under the ID %q", s.place, s.id)
	}
	return nil
}

// readEmbed reads a call that embeds.
func (q *request) readEmbed(doc map[string]any) *refusal {
	var length any
	if q.wire == wireGemini {
		content, _ := get[map[string]any](doc, "content")
		if q.inputs = texts(content["parts"]); len(q.inputs) > 0 {
			q.inputs = []string{strings.Join(q.inputs, "")}
		}
		length = doc["outputDimensionality"]
		if config, ok := get[map[string]any](doc, "embedContentConfig"); ok && length == nil {
			length = config["outputDimensionality"]
		}
	} else {
		q.inputs = texts(doc["input"])
		// mistral names the field output_dimension, the others dimensions.
		if length = doc["output_dimension"]; length == nil {
			length = doc["dimensions"]
		}
		format, _ := get[string](doc, "encoding_format")
		q.base64 = format == "base64"
	}
	if len(q.inputs) == 0 {
		return refuse(Invalid, "a text to embed is required")
	}
	q.dimensions = DefaultDimensions
	if length != nil {
		n, ok := length.(float64)
		if !ok || n < 1 || n > maxDimensions || n != float64(int(n)) {
			return refuse(Invalid, "the dimensions %v are no length of an embedding", length)
		}
		q.dimensions = int(n)
	}
	return nil
}

// readBatch reads a call of batchEmbedContents, which has a request for each
// text, all for the model of the call
// (https://github.com/googleapis/googleapis/blob/master/google/ai/generativelanguage/v1beta/generative_service.proto,
// BatchEmbedContentsRequest). The mock takes one length for all of them.
func (q *request) readBatch(doc map[string]any) *refusal {
	requests, _ := get[[]any](doc, "requests")
	if len(requests) == 0 {
		return refuse(Invalid, "requests: a list with at least one element is required")
	}
	var inputs []string
	for i, r := range requests {
		one, _ := r.(map[string]any)
		if model, _ := get[string](one, "model"); model != "models/"+q.model {
			return refuse(Invalid, "requests[%d].model: %q is not the model of the batch", i, model)
		}
		before := q.dimensions
		if why := q.readEmbed(one); why != nil {
			return why
		}
		if i > 0 && q.dimensions != before {
			return refuse(Invalid, "requests[%d]: %d dimensions after %d", i, q.dimensions, before)
		}
		inputs = append(inputs, q.inputs...)
	}
	q.inputs = inputs
	return nil
}

// maxDimensions bounds the length of an embedding.
const maxDimensions = 1 << 14

// readCount reads a call of a count endpoint.
func (q *request) readCount(doc map[string]any) *refusal {
	switch q.wire {
	case wireGemini:
		if whole, ok := get[map[string]any](doc, "generateContentRequest"); ok {
			doc = whole
		}
	case wireConverse:
		input, _ := get[map[string]any](doc, "input")
		inner, ok := get[map[string]any](input, "converse")
		if invoke, is := get[map[string]any](input, "invokeModel"); is && !ok {
			// The body of an InvokeModel is a JSON document in base64.
			encoded, _ := get[string](invoke, "body")
			raw, err := base64.StdEncoding.DecodeString(encoded)
			if err != nil || json.Unmarshal(raw, &inner) != nil {
				return refuse(Invalid, "input.invokeModel.body is no JSON document in base64")
			}
		}
		doc = inner
	default:
	}
	if q.prompt = prompt(q.wire, doc); len(q.prompt) == 0 {
		return refuse(Invalid, "there is no text to count")
	}
	return nil
}

// prompt returns the texts of a prompt in the form of w, those that instruct
// the model first.
func prompt(w wire, doc map[string]any) []string {
	var fields []string
	switch w {
	case wireResponses:
		fields = []string{"instructions", "input"}
	case wireMessages, wireConverse, wireInvoke:
		fields = []string{"system", "messages"}
	case wireGemini:
		fields = []string{"systemInstruction", "system_instruction", "contents"}
	default:
		fields = []string{"messages"}
	}
	var out []string
	for _, f := range fields {
		out = append(out, texts(doc[f])...)
	}
	return out
}

// texts returns the texts in v: a text, a list of parts or messages, or one
// of those.
func texts(v any) []string {
	switch v := v.(type) {
	case string:
		return []string{v}
	case []any:
		var out []string
		for _, x := range v {
			out = append(out, texts(x)...)
		}
		return out
	case map[string]any:
		var out []string
		for _, name := range []string{"text", "content", "parts", "output"} {
			out = append(out, texts(v[name])...)
		}
		return out
	default:
		return nil
	}
}

// moderated returns the inputs of a moderation call: a list of texts holds
// one each, a list of parts is one input.
func moderated(v any) []string {
	list, ok := v.([]any)
	if !ok {
		return texts(v)
	}
	var out, parts []string
	for _, x := range list {
		if s, ok := x.(string); ok {
			out = append(out, s)
		} else {
			parts = append(parts, texts(x)...)
		}
	}
	if len(parts) > 0 {
		out = append(out, strings.Join(parts, "\n"))
	}
	return out
}
