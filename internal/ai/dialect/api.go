// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package dialect

import (
	"net/http"
	"net/url"
	"strings"

	"github.com/ravindu-rev/ruralz/pkg/config/v1alpha1"
)

// API is one wire format of requests and answers, a row of the table in
// docs/architecture/06-ai-llm-gateway.md "Native APIs, caps and events".
type API uint8

// The APIs.
const (
	// APIChat is Chat Completions with its embeddings and model list, as
	// openai and mistral serve it and as the façade does.
	APIChat API = iota + 1
	// APIResponses is the Responses API of openai.
	APIResponses
	// APIMessages is Anthropic Messages.
	APIMessages
	// APIGemini is the generateContent family of gemini.
	APIGemini
	// APIConverse is Bedrock Converse.
	APIConverse
	// APIOllama is the native API of ollama.
	APIOllama
)

// String returns the name the design gives the API.
func (a API) String() string {
	switch a {
	case APIChat:
		return "Chat Completions"
	case APIResponses:
		return "Responses"
	case APIMessages:
		return "Anthropic Messages"
	case APIGemini:
		return "Gemini"
	case APIConverse:
		return "Bedrock Converse"
	case APIOllama:
		return "Ollama"
	default:
		return "unknown"
	}
}

// Operation is what a request asks a provider for.
type Operation uint8

// The operations.
const (
	// OpGenerate asks for one answer of a model, streamed or not.
	OpGenerate Operation = iota + 1
	// OpEmbed asks for embeddings.
	OpEmbed
	// OpModels asks for the list of models. Such a request has no body and
	// names no model.
	OpModels
)

// String returns the operation in a word.
func (o Operation) String() string {
	switch o {
	case OpGenerate:
		return "generate"
	case OpEmbed:
		return "embed"
	case OpModels:
		return "models"
	default:
		return "unknown"
	}
}

// Endpoint is one operation of one API as a request addresses it.
type Endpoint struct {
	// Dialect is the dialect whose provider takes the request as it is.
	Dialect v1alpha1.AIDialect
	// API is the format of its body and of the answer.
	API API
	// Operation is what the request asks for.
	Operation Operation
	// Stream reports a path that asks for a stream by itself, as those of
	// Gemini and Bedrock do. The other APIs say so in the body.
	Stream bool
	// ModelInPath reports that the path names the model, Model, decoded.
	ModelInPath bool
	Model       string
	// version is the API version in a Gemini path, and batch asks Gemini for
	// several embeddings at once, which only the façade does.
	version string
	batch   bool
}

// Match returns the endpoint of dialect d that a request with this method
// and escaped path addresses. Anything outside the operations of "Native
// APIs, caps and events" is a Refusal. The endpoint that comes with one still
// says the dialect and its API, for Endpoint.Problem.
func Match(d v1alpha1.AIDialect, method, path string) (Endpoint, error) {
	e := Endpoint{Dialect: d}
	want := http.MethodPost
	switch d {
	case v1alpha1.AIDialectOpenAI, v1alpha1.AIDialectMistral:
		e.API = APIChat
		switch {
		case path == "/v1/chat/completions":
			e.Operation = OpGenerate
		case path == "/v1/embeddings":
			e.Operation = OpEmbed
		case path == "/v1/models":
			e.Operation, want = OpModels, http.MethodGet
		case path == "/v1/responses" && d == v1alpha1.AIDialectOpenAI:
			e.API, e.Operation = APIResponses, OpGenerate
		}
	case v1alpha1.AIDialectAnthropic:
		e.API = APIMessages
		switch path {
		case "/v1/messages":
			e.Operation = OpGenerate
		case "/v1/models":
			e.Operation, want = OpModels, http.MethodGet
		}
	case v1alpha1.AIDialectGemini:
		e.API = APIGemini
		want = e.matchGemini(path)
	case v1alpha1.AIDialectBedrock:
		e.API = APIConverse
		e.matchConverse(path)
	case v1alpha1.AIDialectOllama:
		e.API = APIOllama
		switch path {
		case "/api/chat":
			e.Operation = OpGenerate
		case "/api/embed":
			e.Operation = OpEmbed
		case "/api/tags":
			e.Operation, want = OpModels, http.MethodGet
		}
	}
	switch {
	case e.Operation == 0:
		return e, refuse("path", "names no operation this API forwards")
	case method != want:
		return e, refuse("method", "is not the one of this operation")
	default:
		return e, nil
	}
}

// matchGemini reads /{version}/models and /{version}/models/{model}:{verb},
// and returns the method the operation takes.
func (e *Endpoint) matchGemini(path string) string {
	version, rest, _ := strings.Cut(strings.TrimPrefix(path, "/"), "/")
	if version != "v1" && version != "v1beta" {
		return ""
	}
	e.version = version
	if rest == "models" {
		e.Operation = OpModels
		return http.MethodGet
	}
	segment, ok := strings.CutPrefix(rest, "models/")
	if !ok || strings.Contains(segment, "/") {
		return ""
	}
	// Some clients escape the colon before the verb.
	name, err := url.PathUnescape(segment)
	if err != nil {
		return ""
	}
	i := strings.LastIndexByte(name, ':')
	if i <= 0 {
		return ""
	}
	switch name[i+1:] {
	case "generateContent":
		e.Operation = OpGenerate
	case "streamGenerateContent":
		e.Operation, e.Stream = OpGenerate, true
	case "embedContent":
		e.Operation = OpEmbed
	default:
		return ""
	}
	e.ModelInPath, e.Model = true, name[:i]
	return http.MethodPost
}

// matchConverse reads /model/{modelId}/converse and /converse-stream.
func (e *Endpoint) matchConverse(path string) {
	rest, ok := strings.CutPrefix(path, "/model/")
	if !ok {
		return
	}
	segment, verb, _ := strings.Cut(rest, "/")
	name, err := url.PathUnescape(segment)
	if err != nil || name == "" {
		return
	}
	switch verb {
	case "converse":
		e.Operation = OpGenerate
	case "converse-stream":
		e.Operation, e.Stream = OpGenerate, true
	default:
		return
	}
	e.ModelInPath, e.Model = true, name
}

// Path returns the escaped path that calls the endpoint for the provider's
// model. The model is ignored where the body names it.
func (e Endpoint) Path(model string) string {
	switch e.API {
	case APIChat, APIResponses:
		switch {
		case e.API == APIResponses:
			return "/v1/responses"
		case e.Operation == OpEmbed:
			return "/v1/embeddings"
		case e.Operation == OpModels:
			return "/v1/models"
		default:
			return "/v1/chat/completions"
		}
	case APIMessages:
		if e.Operation == OpModels {
			return "/v1/models"
		}
		return "/v1/messages"
	case APIGemini:
		version := e.version
		if version == "" {
			version = "v1beta"
		}
		p := "/" + version + "/models"
		switch {
		case e.Operation == OpModels:
			return p
		case e.batch:
			return p + "/" + escapeSegment(model) + ":batchEmbedContents"
		case e.Operation == OpEmbed:
			return p + "/" + escapeSegment(model) + ":embedContent"
		case e.Stream:
			return p + "/" + escapeSegment(model) + ":streamGenerateContent"
		default:
			return p + "/" + escapeSegment(model) + ":generateContent"
		}
	case APIConverse:
		if e.Stream {
			return "/model/" + escapeSegment(model) + "/converse-stream"
		}
		return "/model/" + escapeSegment(model) + "/converse"
	case APIOllama:
		switch e.Operation {
		case OpEmbed:
			return "/api/embed"
		case OpModels:
			return "/api/tags"
		default:
			return "/api/chat"
		}
	default:
		return ""
	}
}

// Method returns the HTTP method of the endpoint.
func (e Endpoint) Method() string {
	if e.Operation == OpModels {
		return http.MethodGet
	}
	return http.MethodPost
}

// escapeSegment escapes everything but the unreserved characters of RFC
// 3986. AWS signs a path in that form, and a Bedrock model may be an ARN,
// with colons and slashes.
func escapeSegment(s string) string {
	const hex = "0123456789ABCDEF"
	var b strings.Builder
	for i := range len(s) {
		c := s[i]
		if c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || c == '-' || c == '.' || c == '_' || c == '~' {
			b.WriteByte(c)
			continue
		}
		b.WriteByte('%')
		b.WriteByte(hex[c>>4])
		b.WriteByte(hex[c&15])
	}
	return b.String()
}

// checkQuery refuses query parameters outside those the API's row allows,
// which is alt of Gemini alone. Its value picks the format of the answer:
// one the Node cannot read is refused too.
func (e Endpoint) checkQuery(query string) (alt string, err error) {
	if query == "" {
		return "", nil
	}
	values, perr := url.ParseQuery(query)
	if perr != nil {
		return "", refuse("query", "is malformed")
	}
	for name := range values {
		if e.API != APIGemini || name != "alt" {
			return "", refuse("query", "has a parameter this API does not forward")
		}
	}
	alts := values["alt"]
	switch {
	case len(alts) == 0:
		return "", nil
	case len(alts) == 1 && (alts[0] == "json" || alts[0] == "sse" && e.Stream):
		return alts[0], nil
	default:
		return "", refuse("query.alt", "asks for an answer format this operation does not have")
	}
}
