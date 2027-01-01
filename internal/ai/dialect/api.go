// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package dialect

import (
	"net/http"
	"net/url"
	"slices"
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
	// APIInvoke is Bedrock InvokeModel with the body of a Claude model, which is that of
	// Anthropic Messages with the version of that API in it, as the answer is.
	APIInvoke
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
	case APIInvoke:
		return "Bedrock InvokeModel"
	default:
		return "unknown"
	}
}

// messages reports whether the answers of the API are those of Anthropic Messages:
// the document, and the events of a stream whatever they come in.
func (a API) messages() bool { return a == APIMessages || a == APIInvoke }

// aws reports whether the API is one of AWS, with the event streams and the errors of
// that.
func (a API) aws() bool { return a == APIConverse || a == APIInvoke }

// SignsReasoning reports whether the provider signs the text of its reasoning and refuses
// that with another text when it comes back, but takes it with none. Anthropic documents
// both (https://platform.claude.com/docs/en/build-with-claude/thinking/reference/blocks).
// Of the other APIs that have such a signature none says what becomes of an empty text.
func (a API) SignsReasoning() bool { return a.messages() }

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
		e.matchBedrock(path)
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

// matchBedrock reads /model/{modelId}/converse and /converse-stream, and
// /model/{modelId}/invoke and /invoke-with-response-stream.
func (e *Endpoint) matchBedrock(path string) {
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
	case "invoke":
		e.API, e.Operation = APIInvoke, OpGenerate
	case "invoke-with-response-stream":
		e.API, e.Operation, e.Stream = APIInvoke, OpGenerate, true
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
	case APIInvoke:
		if e.Stream {
			return "/model/" + escapeSegment(model) + "/invoke-with-response-stream"
		}
		return "/model/" + escapeSegment(model) + "/invoke"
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

// The filters of a model list: the stages of life of the models of Anthropic, of which
// there are three, and the provider and the name of those of Mistral.
const (
	stagesFilter = "lifecycle[]"
	maxStages    = 3
	listFilters  = stagesFilter + " provider model"
	// maxFilter is the length of the longest value in bytes, that of a model in an
	// AIModel.
	maxFilter = 256
)

// params returns the query parameters that the row of the API allows for the operation
// on a native Route: the switch of the beta calls of Anthropic, the format of an
// answer of Gemini, and those that page through the model list of a provider or filter
// it (https://developers.openai.com/api/reference/resources/models/methods/list,
// https://platform.claude.com/docs/en/api/models/list,
// https://ai.google.dev/api/models#method:-models.list,
// https://docs.mistral.ai/openapi.yaml). That of ollama has neither.
func (e Endpoint) params() []string {
	list := e.Operation == OpModels
	switch {
	case e.API == APIChat && list && e.Dialect == v1alpha1.AIDialectOpenAI:
		return []string{"limit", "order", "after"}
	case e.API == APIChat && list && e.Dialect == v1alpha1.AIDialectMistral:
		return []string{"provider", "model"}
	case e.API == APIMessages && list:
		return []string{"beta", "limit", "before_id", "after_id", stagesFilter}
	case e.API == APIMessages:
		return []string{"beta"}
	case e.API == APIGemini && list:
		return []string{"alt", "pageSize", "pageToken"}
	case e.API == APIGemini:
		return []string{"alt"}
	default:
		return nil
	}
}

// checkQuery refuses a query with a parameter that is none of allowed or is there too
// often, a filter that is too long, a beta that is not true, and an alt that asks for a
// format which the Node cannot read. It returns the value of alt.
func (e Endpoint) checkQuery(query string, allowed []string) (alt string, err error) {
	values, perr := url.ParseQuery(query)
	// The query goes out as it came, so a space or a byte outside ASCII, which HTTP/2 lets
	// through, would end up in the request line to the provider.
	if perr != nil || strings.ContainsFunc(query, func(c rune) bool { return c <= ' ' || c > '~' }) {
		return "", refuse("query", "is malformed")
	}
	for name := range values {
		if !slices.Contains(allowed, name) {
			return "", refuse("query", "has a parameter this API does not forward")
		}
	}
	for _, name := range allowed {
		given := values[name]
		switch {
		case len(given) == 0:
		case len(given) > 1 && name != stagesFilter:
			return "", refuse("query."+name, "is there more than once")
		case len(given) > maxStages:
			return "", refuse("query."+name, "is there more than three times")
		case has(listFilters, name) && slices.ContainsFunc(given, func(v string) bool { return len(v) > maxFilter }):
			return "", refuse("query."+name, "has more than 256 bytes")
		case name == "beta" && given[0] != "true":
			return "", refuse("query.beta", "has another value than true")
		case name == "alt" && given[0] != "json" && (given[0] != "sse" || !e.Stream):
			return "", refuse("query.alt", "asks for an answer format this operation does not have")
		}
	}
	return values.Get("alt"), nil
}
