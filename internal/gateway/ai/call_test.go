// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package ai

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"testing"

	"github.com/ravindu-rev/ruralz/internal/ai"
	"github.com/ravindu-rev/ruralz/internal/ai/modelcall"
	"github.com/ravindu-rev/ruralz/internal/ai/usage"
	"github.com/ravindu-rev/ruralz/internal/secret"
	"github.com/ravindu-rev/ruralz/internal/testkit/awssig"
	"github.com/ravindu-rev/ruralz/internal/testkit/mockai"
	"github.com/ravindu-rev/ruralz/pkg/config/v1alpha1"
)

// said by the mock where nobody says otherwise, in the tokens of the mock.
const hello = "Hello from the mock"

// dialects are those that a provider can have.
func dialects() []v1alpha1.AIDialect {
	return []v1alpha1.AIDialect{
		v1alpha1.AIDialectOpenAI, v1alpha1.AIDialectAnthropic, v1alpha1.AIDialectGemini,
		v1alpha1.AIDialectBedrock, v1alpha1.AIDialectMistral, v1alpha1.AIDialectOllama,
	}
}

// operation is one of a native API, with a request for the model chat.
type operation struct {
	name    string
	dialect v1alpha1.AIDialect
	stream  bool
	q       request
	// target and body are what the provider acme gets for it under a cap of 40 output
	// tokens.
	target, body string
}

// messages reports whether the answers of o are those of Anthropic Messages.
func (o operation) messages() bool {
	return o.dialect == v1alpha1.AIDialectAnthropic || o.invokes()
}

// invokes reports whether o is one of Bedrock InvokeModel.
func (o operation) invokes() bool { return strings.Contains(o.target, "/invoke") }

// operations are those that generate, streamed and not, of every native API.
func operations() []operation {
	version := http.Header{"Anthropic-Version": {"2023-06-01"}}
	const ofBedrock = `"anthropic_version":"bedrock-2023-05-31"`
	const chatPath, contents = "/v1/chat/completions", `"contents":[{"parts":[{"text":"Say hello."}]}]`
	const messages, blocks = `"messages":[{"role":"user","content":"Say hello."}]`, `"messages":[{"role":"user","content":[{"text":"Say hello."}]}]`
	return []operation{
		{
			name: "chat", dialect: v1alpha1.AIDialectOpenAI,
			// The order of the members, their white space and what the Node does not know
			// are the client's.
			q:      request{body: `{` + messages + `, "model":"chat","x_new":{"b":1,"a":[2]},"max_tokens":50 }`},
			target: chatPath, body: `{` + messages + `, "model":"acme-model","x_new":{"b":1,"a":[2]},"max_completion_tokens":40 }`,
		},
		{
			name: "chat, streamed", dialect: v1alpha1.AIDialectOpenAI, stream: true,
			q:      request{body: `{` + messages + `, "model":"chat","stream":true}`},
			target: chatPath, body: `{` + messages + `, "model":"acme-model","stream":true,"max_completion_tokens":40,"stream_options":{"include_usage":true}}`,
		},
		{
			name: "responses", dialect: v1alpha1.AIDialectOpenAI,
			q:      request{path: "/v1/responses", body: `{"model":"chat","input":"Say hello."}`},
			target: "/v1/responses", body: `{"model":"acme-model","input":"Say hello.","max_output_tokens":40}`,
		},
		{
			name: "responses, streamed", dialect: v1alpha1.AIDialectOpenAI, stream: true,
			q:      request{path: "/v1/responses", body: `{"model":"chat","input":"Say hello.","stream":true}`},
			target: "/v1/responses", body: `{"model":"acme-model","input":"Say hello.","stream":true,"max_output_tokens":40}`,
		},
		{
			name: "messages", dialect: v1alpha1.AIDialectAnthropic,
			q:      request{path: "/v1/messages", header: version.Clone(), body: `{"model":"chat","max_tokens":50,` + messages + `}`},
			target: "/v1/messages", body: `{"model":"acme-model","max_tokens":40,` + messages + `}`,
		},
		{
			name: "messages, streamed", dialect: v1alpha1.AIDialectAnthropic, stream: true,
			q:      request{path: "/v1/messages", header: version.Clone(), body: `{"model":"chat","max_tokens":50,"stream":true,` + messages + `}`},
			target: "/v1/messages", body: `{"model":"acme-model","max_tokens":40,"stream":true,` + messages + `}`,
		},
		{
			name: "messages of a beta call", dialect: v1alpha1.AIDialectAnthropic,
			q:      request{path: "/v1/messages", query: "beta=true", header: version.Clone(), body: `{"model":"chat","max_tokens":50,` + messages + `}`},
			target: "/v1/messages?beta=true", body: `{"model":"acme-model","max_tokens":40,` + messages + `}`,
		},
		{
			name: "messages of a beta call, streamed", dialect: v1alpha1.AIDialectAnthropic, stream: true,
			q:      request{path: "/v1/messages", query: "beta=true", header: version.Clone(), body: `{"model":"chat","max_tokens":50,"stream":true,` + messages + `}`},
			target: "/v1/messages?beta=true", body: `{"model":"acme-model","max_tokens":40,"stream":true,` + messages + `}`,
		},
		{
			name: "generateContent", dialect: v1alpha1.AIDialectGemini,
			q:      request{path: "/v1beta/models/chat:generateContent", body: `{` + contents + `}`},
			target: "/v1beta/models/acme-model:generateContent", body: `{` + contents + `,"generationConfig":{"maxOutputTokens":40}}`,
		},
		{
			name: "streamGenerateContent as an array", dialect: v1alpha1.AIDialectGemini, stream: true,
			q:      request{path: "/v1beta/models/chat:streamGenerateContent", body: `{` + contents + `}`},
			target: "/v1beta/models/acme-model:streamGenerateContent", body: `{` + contents + `,"generationConfig":{"maxOutputTokens":40}}`,
		},
		{
			name: "streamGenerateContent as SSE", dialect: v1alpha1.AIDialectGemini, stream: true,
			q:      request{path: "/v1beta/models/chat:streamGenerateContent", query: "alt=sse", body: `{` + contents + `}`},
			target: "/v1beta/models/acme-model:streamGenerateContent?alt=sse", body: `{` + contents + `,"generationConfig":{"maxOutputTokens":40}}`,
		},
		{
			name: "converse", dialect: v1alpha1.AIDialectBedrock,
			q:      request{path: "/model/chat/converse", body: `{` + blocks + `}`},
			target: "/model/anthropic.claude-acme/converse", body: `{` + blocks + `,"inferenceConfig":{"maxTokens":40}}`,
		},
		{
			name: "converse-stream", dialect: v1alpha1.AIDialectBedrock, stream: true,
			q:      request{path: "/model/chat/converse-stream", body: `{` + blocks + `}`},
			target: "/model/anthropic.claude-acme/converse-stream", body: `{` + blocks + `,"inferenceConfig":{"maxTokens":40}}`,
		},
		{
			name: "invoke", dialect: v1alpha1.AIDialectBedrock,
			q:      request{path: "/model/chat/invoke", body: `{` + ofBedrock + `, "max_tokens":50,` + messages + ` }`},
			target: "/model/anthropic.claude-acme/invoke", body: `{` + ofBedrock + `, "max_tokens":40,` + messages + ` }`,
		},
		{
			name: "invoke-with-response-stream", dialect: v1alpha1.AIDialectBedrock, stream: true,
			q:      request{path: "/model/chat/invoke-with-response-stream", body: `{` + ofBedrock + `,"max_tokens":50,` + messages + `}`},
			target: "/model/anthropic.claude-acme/invoke-with-response-stream", body: `{` + ofBedrock + `,"max_tokens":40,` + messages + `}`,
		},
		{
			name: "chat of mistral", dialect: v1alpha1.AIDialectMistral,
			q:      request{body: `{"model":"chat",` + messages + `}`},
			target: chatPath, body: `{"model":"acme-model",` + messages + `,"max_tokens":40}`,
		},
		{
			name: "chat of mistral, streamed", dialect: v1alpha1.AIDialectMistral, stream: true,
			q:      request{body: `{"model":"chat","stream":true,` + messages + `}`},
			target: chatPath, body: `{"model":"acme-model","stream":true,` + messages + `,"max_tokens":40}`,
		},
		{
			name: "chat of ollama", dialect: v1alpha1.AIDialectOllama,
			q:      request{path: "/api/chat", body: `{"model":"chat","stream":false,` + messages + `}`},
			target: "/api/chat", body: `{"model":"acme-model","stream":false,` + messages + `,"options":{"num_predict":40}}`,
		},
		{
			name: "chat of ollama, streamed", dialect: v1alpha1.AIDialectOllama, stream: true,
			q:      request{path: "/api/chat", body: `{"model":"chat",` + messages + `}`},
			target: "/api/chat", body: `{"model":"acme-model",` + messages + `,"options":{"num_predict":40}}`,
		},
	}
}

// named returns the operation called name.
func named(name string) operation {
	all := operations()
	return all[slices.IndexFunc(all, func(o operation) bool { return o.name == name })]
}

// capped is the spec of a model that answers with 40 tokens at most.
func capped() v1alpha1.AIModelSpec {
	return limits(v1alpha1.AIModelLimits{MaxOutputTokens: ptr(int64(40))})
}

// native returns a Route with the operation o, whose model chat is at the provider
// acme.
func (g *rig) native(o operation, options Options) *Route {
	g.t.Helper()
	g.provider("acme", o.dialect)
	return g.route(setup{native: o.dialect, options: options, models: []*modelcall.Model{g.model("chat", capped(), "acme")}})
}

// recorded returns the bytes that the provider acme answers to o with, and what the
// client gets of them: all but the usage chunk of a stream of openai that it has not
// asked for.
func (g *rig) recorded(o operation) (from, to []byte) {
	g.t.Helper()
	header := http.Header{}
	if v := o.q.header["Anthropic-Version"]; v != nil {
		header["Anthropic-Version"] = v
	}
	from = g.ask("acme", http.MethodPost, o.target, header, o.body)
	if o.name != "chat, streamed" {
		return from, from
	}
	for event := range bytes.SplitAfterSeq(from, []byte("\n\n")) {
		if !bytes.Contains(event, []byte(`"choices":[]`)) {
			to = append(to, event...)
		}
	}
	if len(to) == len(from) {
		g.t.Fatalf("the provider sends no usage chunk in %s", from)
	}
	return from, to
}

// pieces cuts b into pieces of n bytes.
func pieces(b []byte, n int) [][]byte { return slices.Collect(slices.Chunk(b, n)) }

// TestNativeCalls: a provider gets the client's own bytes with nothing but the edits
// of docs/architecture/06-ai-llm-gateway.md "Native passthrough", and the client gets
// its answer byte for byte, however the network cuts that, with the usage in the
// record.
func TestNativeCalls(t *testing.T) {
	for _, o := range operations() {
		t.Run(o.name, func(t *testing.T) {
			g := newRig(t)
			r := g.native(o, Options{})
			from, to := g.recorded(o)
			for _, size := range []int{len(from), 700, 1} {
				g.enqueue("acme", mockai.Answer{Raw: &mockai.Raw{Writes: pieces(from, size)}})
				s := g.send(r, o.q)
				if s.status() != http.StatusOK || s.code() != "" {
					t.Fatalf("answered %d %s in pieces of %d bytes", s.status(), s.code(), size)
				}
				if !bytes.Equal(s.got.Bytes(), to) {
					t.Errorf("in pieces of %d bytes the client reads\n%q, want\n%q", size, s.got.Bytes(), to)
				}
				if (s.u.Source != nil) != o.stream {
					t.Errorf("a stream: %v, want %v", s.u.Source != nil, o.stream)
				}
				if got := s.records[0].Attempts; len(got) != 1 || got[0].Settlement != usage.SettlementReported || got[0].Usage != (ai.Usage{Input: 2, Output: 4}) {
					t.Errorf("the record holds %+v, want the usage that the provider reports", got)
				}
			}
			c := g.call("acme", 1)
			if got := c.Method + " " + c.URI; got != "POST "+o.target {
				t.Errorf("the provider gets %s, want POST %s", got, o.target)
			}
			if string(c.Body) != o.body {
				t.Errorf("the provider reads\n%s, want\n%s", c.Body, o.body)
			}
			if c.Auth != mockai.AuthKey {
				t.Errorf("the call is authenticated by %q, want the key of the account", c.Auth)
			}
		})
	}
}

// completion is what a client reads in an answer of Chat Completions.
type completion struct {
	text, finish string
	// usage is that of the document or of the usage chunk, and nil without one.
	usage *struct {
		Prompt int64 `json:"prompt_tokens"`
		Output int64 `json:"completion_tokens"`
	}
}

// readChat reads got, a completion or its stream.
func readChat(t *testing.T, got string, stream bool) completion {
	t.Helper()
	var out completion
	documents := []string{got}
	if stream {
		documents = data(got)
		if n := len(documents); n == 0 || documents[n-1] != "[DONE]" {
			t.Fatalf("the stream does not end with [DONE]: %s", got)
		}
		documents = documents[:len(documents)-1]
	}
	for _, d := range documents {
		type message struct{ Content string }
		var v struct {
			Object  string
			Choices []struct {
				Message, Delta message
				Finish         string `json:"finish_reason"`
			}
			Usage *struct {
				Prompt int64 `json:"prompt_tokens"`
				Output int64 `json:"completion_tokens"`
			}
		}
		if err := json.Unmarshal([]byte(d), &v); err != nil {
			t.Fatalf("%v in %s", err, d)
		}
		if want := map[bool]string{false: "chat.completion", true: "chat.completion.chunk"}[stream]; v.Object != want {
			t.Errorf("the client gets a %q, want a %q", v.Object, want)
		}
		for _, c := range v.Choices {
			out.text += c.Message.Content + c.Delta.Content
			out.finish += c.Finish
		}
		if v.Usage != nil {
			out.usage = v.Usage
		}
	}
	return out
}

// TestFacadeCalls: a client of the façade speaks Chat Completions to a provider of
// any dialect, streamed and not, and the usage chunk is for the client that has asked
// for it, while the Node always reads it.
func TestFacadeCalls(t *testing.T) {
	targets := map[v1alpha1.AIDialect][2]string{
		v1alpha1.AIDialectOpenAI:    {"/v1/chat/completions", "/v1/chat/completions"},
		v1alpha1.AIDialectAnthropic: {"/v1/messages", "/v1/messages"},
		v1alpha1.AIDialectGemini:    {"/v1beta/models/acme-model:generateContent", "/v1beta/models/acme-model:streamGenerateContent?alt=sse"},
		v1alpha1.AIDialectBedrock:   {"/model/anthropic.claude-acme/converse", "/model/anthropic.claude-acme/converse-stream"},
		v1alpha1.AIDialectMistral:   {"/v1/chat/completions", "/v1/chat/completions"},
		v1alpha1.AIDialectOllama:    {"/v1/chat/completions", "/v1/chat/completions"},
	}
	for _, d := range dialects() {
		for _, tc := range []struct {
			name, more    string
			stream, usage bool
		}{
			{"a document", "", false, true},
			{"a stream", `"stream":true`, true, false},
			{"a stream with its usage", `"stream":true,"stream_options":{"include_usage":true}`, true, true},
		} {
			t.Run(string(d)+", "+tc.name, func(t *testing.T) {
				g := newRig(t)
				g.provider("acme", d)
				s := g.send(g.route(setup{models: []*modelcall.Model{g.model("chat", capped(), "acme")}}), request{body: chat(tc.more)})
				if s.status() != http.StatusOK || s.code() != "" {
					t.Fatalf("answered %d %s: %s", s.status(), s.code(), s.got.String())
				}
				want := "application/json"
				if tc.stream {
					want = "text/event-stream"
				}
				if got := s.u.Header.Get("Content-Type"); !strings.HasPrefix(got, want) {
					t.Errorf("the client gets %s, want %s", got, want)
				}
				got := readChat(t, s.got.String(), tc.stream)
				if got.text != hello || got.finish != "stop" {
					t.Errorf("the client reads %q, %q; want %q, stop", got.text, got.finish, hello)
				}
				switch {
				case (got.usage != nil) != tc.usage:
					t.Errorf("the client gets a usage %v, want %v", got.usage != nil, tc.usage)
				case tc.usage && (got.usage.Prompt != 2 || got.usage.Output != 4):
					t.Errorf("the client reads the usage %+v, want 2 and 4 tokens", *got.usage)
				}
				if a := s.records[0].Attempts[0]; a.Settlement != usage.SettlementReported || a.Usage != (ai.Usage{Input: 2, Output: 4}) {
					t.Errorf("the record holds %+v, want the usage that the provider reports", a)
				}
				c := g.call("acme", 0)
				if want := targets[d][map[bool]int{false: 0, true: 1}[tc.stream]]; c.URI != want {
					t.Errorf("the provider is called at %s, want %s", c.URI, want)
				}
				if c.Model != g.modelAt("acme") || c.Auth != mockai.AuthKey {
					t.Errorf("the provider is asked for %q by %q, want its own model and the key of the account", c.Model, c.Auth)
				}
			})
		}
	}
}

// TestNothingOfTheClientReachesAProvider: no credential, organization or project of
// a client reaches a provider, nor a beta that the operator has not allowed
// (docs/architecture/06-ai-llm-gateway.md "Native passthrough"), on either surface.
func TestNothingOfTheClientReachesAProvider(t *testing.T) {
	sent := func(h http.Header) http.Header {
		h = h.Clone()
		if h == nil {
			h = http.Header{}
		}
		for name, value := range map[string]string{
			"Authorization": "Bearer " + clientKey, "X-Api-Key": clientKey, "X-Goog-Api-Key": clientKey, "X-Amz-Security-Token": clientKey,
			"Proxy-Authorization": clientKey, "Cookie": "session=" + clientKey,
			"Openai-Organization": "org-of-the-client", "Openai-Project": "project-of-the-client",
			"X-Goog-User-Project": "project-of-the-client", "X-Forwarded-For": "203.0.113.7", "User-Agent": "client/1.0",
			"X-Custom": "something", "Accept": "application/json", "Accept-Encoding": "gzip",
			"Anthropic-Beta": "allowed-beta, secret-beta", "Openai-Beta": "secret-beta,allowed-beta",
		} {
			h[name] = []string{value}
		}
		return h
	}
	check := func(t *testing.T, c mockai.Call) {
		t.Helper()
		for name, values := range c.Header {
			line := name + ": " + strings.Join(values, ", ")
			for _, no := range []string{clientKey, "of-the-client", "secret-beta", "203.0.113.7", "client/1.0", "something", "gzip"} {
				if strings.Contains(line, no) {
					t.Errorf("the provider gets %s", line)
				}
			}
		}
		if got := c.Header.Values("User-Agent"); len(got) != 0 {
			t.Errorf("the provider learns of the client %q", got)
		}
		if strings.Contains(string(c.Body), "secret-beta") {
			t.Errorf("the provider reads %s", c.Body)
		}
		if c.Auth != mockai.AuthKey {
			t.Errorf("the call is authenticated by %q, want the key of the account", c.Auth)
		}
	}
	allow := func(s *v1alpha1.AIProviderSpec) { s.AllowedBetas = []string{"allowed-beta"} }
	for _, o := range operations() {
		t.Run("native "+o.name, func(t *testing.T) {
			g := newRig(t)
			g.provider("acme", o.dialect, allow)
			q := o.q
			q.header = sent(q.header)
			// The betas of a model of Bedrock are in the body.
			sentBetas, allowed := "", ""
			switch {
			case o.invokes():
				sentBetas, allowed = `"anthropic_beta":["secret-beta","allowed-beta"]`, `"anthropic_beta":["allowed-beta"]`
			case o.dialect == v1alpha1.AIDialectBedrock:
				sentBetas, allowed = `"additionalModelRequestFields":{"anthropic_beta":["secret-beta","allowed-beta"]}`, `"additionalModelRequestFields":{"anthropic_beta":["allowed-beta"]}`
			}
			if sentBetas != "" {
				q.body = strings.TrimSuffix(q.body, "}") + "," + sentBetas + "}"
			}
			r := g.route(setup{native: o.dialect, models: []*modelcall.Model{g.model("chat", capped(), "acme")}})
			if s := g.send(r, q); s.status() != http.StatusOK {
				t.Fatalf("answered %d %s: %s", s.status(), s.code(), s.got.String())
			}
			c := g.call("acme", 0)
			check(t, c)
			beta := map[v1alpha1.AIDialect]string{v1alpha1.AIDialectOpenAI: "Openai-Beta", v1alpha1.AIDialectAnthropic: "Anthropic-Beta"}[o.dialect]
			switch {
			case allowed != "":
				if !strings.Contains(string(c.Body), allowed) {
					t.Errorf("the provider reads %s, want the beta that the operator allows", c.Body)
				}
			case beta != "":
				if got := c.Header.Values(beta); !slices.Equal(got, []string{"allowed-beta"}) {
					t.Errorf("the provider gets the betas %q, want the one that the operator allows", got)
				}
			}
			if got := c.Header.Get("Accept"); got != "application/json" {
				t.Errorf("the provider gets Accept: %q, want that of the client", got)
			}
		})
	}
	for _, d := range dialects() {
		for _, api := range facades() {
			t.Run("façade "+string(d)+", "+api.name, func(t *testing.T) {
				g := newRig(t)
				g.provider("acme", d, allow)
				r := g.route(setup{models: []*modelcall.Model{g.model("chat", capped(), "acme")}})
				q := api.ask(false, "")
				q.header = sent(nil)
				if s := g.send(r, q); s.status() != http.StatusOK {
					t.Fatalf("answered %d %s: %s", s.status(), s.code(), s.got.String())
				}
				check(t, g.call("acme", 0))
			})
		}
	}
	// What a client puts into the query beside the parameters of the operation never gets
	// as far as a provider.
	contents := request{path: "/v1beta/models/chat:generateContent", body: `{"contents":[{"parts":[{"text":"Say hello."}]}]}`}
	version := http.Header{"Anthropic-Version": {"2023-06-01"}}
	message := request{path: "/v1/messages", header: version, body: `{"model":"chat","max_tokens":5,"messages":[{"role":"user","content":"Say hello."}]}`}
	list := request{method: http.MethodGet, path: "/v1/models", header: version}
	for _, tc := range []struct {
		dialect v1alpha1.AIDialect
		q       request
		query   string
	}{
		{v1alpha1.AIDialectGemini, contents, "key=" + clientKey},
		{v1alpha1.AIDialectGemini, contents, "access_token=" + clientKey},
		{v1alpha1.AIDialectGemini, contents, "fields=candidates"},
		{v1alpha1.AIDialectGemini, contents, "alt=json&key=" + clientKey},
		{v1alpha1.AIDialectAnthropic, message, "beta=false"},
		{v1alpha1.AIDialectAnthropic, message, "beta=true&beta=true"},
		{v1alpha1.AIDialectAnthropic, message, "beta=true&key=" + clientKey},
		{v1alpha1.AIDialectAnthropic, list, "beta=false"},
		{v1alpha1.AIDialectAnthropic, list, "beta=true&key=" + clientKey},
		{v1alpha1.AIDialectAnthropic, list, "limit=5&limit=6"},
		{v1alpha1.AIDialectAnthropic, list, "limit=5&key=" + clientKey},
		{v1alpha1.AIDialectAnthropic, list, "lifecycle[]=active&lifecycle[]=active&lifecycle[]=active&lifecycle[]=active"},
		{v1alpha1.AIDialectMistral, list, "model=a&model=b"},
		{v1alpha1.AIDialectMistral, list, "provider=a&key=" + clientKey},
		{v1alpha1.AIDialectOpenAI, list, "provider=a"},
	} {
		t.Run("the query "+tc.query+" of "+tc.q.path, func(t *testing.T) {
			g := newRig(t)
			g.provider("acme", tc.dialect)
			r := g.route(setup{native: tc.dialect, models: []*modelcall.Model{g.model("chat", capped(), "acme")}})
			q := tc.q
			q.query = tc.query
			s := g.send(r, q)
			if s.status() != 400 || s.code() != "RZ-AI-002" {
				t.Errorf("answered %d %s, want 400 RZ-AI-002", s.status(), s.code())
			}
			if n := len(g.mocks["acme"].Calls()); n != 0 {
				t.Errorf("the provider has got %d calls", n)
			}
		})
	}
}

// TestEmbeddings: the façade embeds with every dialect that has an operation for it,
// and refuses a request for a model that has only candidates that cannot.
func TestEmbeddings(t *testing.T) {
	for _, d := range dialects() {
		t.Run(string(d), func(t *testing.T) {
			g := newRig(t)
			g.provider("acme", d)
			r := g.route(setup{models: []*modelcall.Model{g.model("vectors", capped(), "acme")}})
			s := g.send(r, request{path: "/v1/embeddings", body: `{"model":"vectors","input":["one two","three"]}`})
			if d == v1alpha1.AIDialectAnthropic || d == v1alpha1.AIDialectBedrock {
				if s.status() != 400 || s.code() != "RZ-AI-002" || len(g.mocks["acme"].Calls()) != 0 {
					t.Errorf("answered %d %s after %d calls, want 400 RZ-AI-002 without one", s.status(), s.code(), len(g.mocks["acme"].Calls()))
				}
				return
			}
			var got struct {
				Object string
				Data   []struct {
					Index     int
					Embedding []float64
				}
			}
			if err := json.Unmarshal(s.got.Bytes(), &got); err != nil || s.status() != http.StatusOK {
				t.Fatalf("answered %d %s: %s (%v)", s.status(), s.code(), s.got.String(), err)
			}
			if got.Object != "list" || len(got.Data) != 2 || got.Data[1].Index != 1 || len(got.Data[0].Embedding) == 0 {
				t.Errorf("the client reads %s, want one vector for each text", s.got.String())
			}
			if c := g.call("acme", 0); c.Operation != mockai.Embed || c.Auth != mockai.AuthKey {
				t.Errorf("the provider is asked to %v by %q", c.Operation, c.Auth)
			}
			if a := s.records[0].Attempts[0]; a.Usage.Output != 0 || a.Settlement != usage.SettlementReported && d != v1alpha1.AIDialectGemini {
				t.Errorf("the record holds %+v, want the usage without output", a)
			}
			if tokens, bound := s.calls.One().Output(); tokens != 0 || bound {
				t.Errorf("embeddings may write %d tokens, %v; want no output", tokens, bound)
			}
		})
	}
}

// TestModelList: the Node lists the models of a façade itself, and the list of a
// native API is that of the first candidate's provider, which costs nothing.
func TestModelList(t *testing.T) {
	t.Run("façade", func(t *testing.T) {
		g := newRig(t)
		g.provider("acme", v1alpha1.AIDialectAnthropic)
		r := g.route(setup{models: []*modelcall.Model{g.model("support", capped(), "acme"), g.model("chat", capped(), "acme")}})
		s := g.send(r, request{method: http.MethodGet, path: "/v1/models"})
		const want = `{"object":"list","data":[` +
			`{"id":"support","object":"model","created":1790856000,"owned_by":"ruralz"},` +
			`{"id":"chat","object":"model","created":1790856000,"owned_by":"ruralz"}]}`
		if s.status() != http.StatusOK || s.got.String() != want {
			t.Errorf("answered %d %s, want %s", s.status(), s.got.String(), want)
		}
		if n := len(g.mocks["acme"].Calls()); n != 0 {
			t.Errorf("the provider has got %d calls", n)
		}
		if len(s.attempts()) != 0 {
			t.Errorf("the record holds the attempts %v of a list that no provider gives", s.attempts())
		}
	})
	for _, tc := range []struct {
		dialect v1alpha1.AIDialect
		path    string
		// page is the query that asks for a part of the list, and goes to the provider.
		page string
	}{
		{v1alpha1.AIDialectOpenAI, "/v1/models", ""},
		{v1alpha1.AIDialectOpenAI, "/v1/models", "order=asc&limit=5&after=a%2Fb"},
		{v1alpha1.AIDialectAnthropic, "/v1/models", ""},
		{v1alpha1.AIDialectAnthropic, "/v1/models", "limit=5&after_id=a%2Fb"},
		{v1alpha1.AIDialectAnthropic, "/v1/models", "before_id=a%2Fb"},
		{v1alpha1.AIDialectAnthropic, "/v1/models", "beta=true&limit=5"},
		{v1alpha1.AIDialectAnthropic, "/v1/models", "lifecycle[]=active&limit=5&lifecycle%5B%5D=retired"},
		{v1alpha1.AIDialectGemini, "/v1beta/models", ""},
		{v1alpha1.AIDialectGemini, "/v1beta/models", "pageToken=a%2Fb%3D&pageSize=5"},
		{v1alpha1.AIDialectMistral, "/v1/models", ""},
		{v1alpha1.AIDialectMistral, "/v1/models", "provider=acme&model=a%2Fb"},
		{v1alpha1.AIDialectOllama, "/api/tags", ""},
	} {
		t.Run("native "+string(tc.dialect)+" "+tc.page, func(t *testing.T) {
			g := newRig(t)
			g.provider("first", tc.dialect)
			g.provider("second", tc.dialect)
			r := g.route(setup{native: tc.dialect, models: []*modelcall.Model{g.model("chat", capped(), "first", "second"), g.model("other", capped(), "second")}})
			q := request{method: http.MethodGet, path: tc.path, query: tc.page}
			if tc.dialect == v1alpha1.AIDialectAnthropic {
				q.header = http.Header{"Anthropic-Version": {"2023-06-01"}}
			}
			want := g.ask("first", http.MethodGet, tc.path, q.header, "")
			s := g.send(r, q)
			if s.status() != http.StatusOK || !bytes.Equal(s.got.Bytes(), want) {
				t.Fatalf("answered %d %s, want %s", s.status(), s.got.String(), want)
			}
			if got := s.attempts(); !slices.Equal(got, []string{"first reported"}) || s.records[0].Attempts[0].Usage != (ai.Usage{}) {
				t.Errorf("the record holds %v with %+v, want one attempt that costs nothing", got, s.records[0].Attempts)
			}
			uri := strings.TrimSuffix(tc.path+"?"+tc.page, "?")
			if c := g.call("first", 1); c.Operation != mockai.ListModels || c.URI != uri || len(c.Body) != 0 || len(g.mocks["second"].Calls()) != 0 {
				t.Errorf("the provider is asked to %v at %s with %q, want %s", c.Operation, c.URI, c.Body, uri)
			}
		})
	}
}

// TestPromptCacheMarkers: the markers that ask a provider to cache a prefix pass as
// the client wrote them, and cache.prompt.mode: disabled takes them out
// (docs/architecture/06-ai-llm-gateway.md "Prompt Cache").
func TestPromptCacheMarkers(t *testing.T) {
	disabled := capped()
	disabled.Cache = &v1alpha1.AIModelCache{Prompt: &v1alpha1.PromptCache{Mode: ptr(v1alpha1.PromptCacheModeDisabled)}}
	const anthropicBody = `{"model":"%m","max_tokens":%c,"system":[{"type":"text","text":"Be brief."%k}],"messages":[{"role":"user","content":[{"type":"text","text":"Say hello."%k}]}]}`
	const bedrockBody = `{"system":[{"text":"Be brief."}%k],"messages":[{"role":"user","content":[{"text":"Say hello."}%k]}]%c}`
	const invokeBody = `{"anthropic_version":"bedrock-2023-05-31","max_tokens":%c,"system":[{"type":"text","text":"Be brief."%k}],"messages":[{"role":"user","content":[{"type":"text","text":"Say hello."%k}]}]}`
	fill := func(s, model, limit, marker string) string {
		return strings.NewReplacer("%m", model, "%c", limit, "%k", marker).Replace(s)
	}
	for _, tc := range []struct {
		name    string
		dialect v1alpha1.AIDialect
		path    string
		spec    v1alpha1.AIModelSpec
		body    string
		want    string
	}{
		{
			"anthropic", v1alpha1.AIDialectAnthropic, "/v1/messages", capped(),
			fill(anthropicBody, "chat", "50", `, "cache_control": {"ttl":"1h","type":"ephemeral"}`),
			fill(anthropicBody, "acme-model", "40", `, "cache_control": {"ttl":"1h","type":"ephemeral"}`),
		},
		{
			"anthropic, disabled", v1alpha1.AIDialectAnthropic, "/v1/messages", disabled,
			fill(anthropicBody, "chat", "50", `, "cache_control": {"ttl":"1h","type":"ephemeral"}`),
			fill(anthropicBody, "acme-model", "40", ""),
		},
		{
			"bedrock", v1alpha1.AIDialectBedrock, "/model/chat/converse", capped(),
			fill(bedrockBody, "", "", `,{"cachePoint":{"type":"default"}}`),
			fill(bedrockBody, "", `,"inferenceConfig":{"maxTokens":40}`, `,{"cachePoint":{"type":"default"}}`),
		},
		{
			"bedrock, disabled", v1alpha1.AIDialectBedrock, "/model/chat/converse", disabled,
			fill(bedrockBody, "", "", `,{"cachePoint":{"type":"default"}}`),
			fill(bedrockBody, "", `,"inferenceConfig":{"maxTokens":40}`, ""),
		},
		{
			"bedrock, InvokeModel", v1alpha1.AIDialectBedrock, "/model/chat/invoke", capped(),
			fill(invokeBody, "", "50", `, "cache_control": {"ttl":"1h","type":"ephemeral"}`),
			fill(invokeBody, "", "40", `, "cache_control": {"ttl":"1h","type":"ephemeral"}`),
		},
		{
			"bedrock, InvokeModel, disabled", v1alpha1.AIDialectBedrock, "/model/chat/invoke", disabled,
			fill(invokeBody, "", "50", `, "cache_control": {"ttl":"1h","type":"ephemeral"}`),
			fill(invokeBody, "", "40", ""),
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			g := newRig(t)
			g.provider("acme", tc.dialect)
			r := g.route(setup{native: tc.dialect, models: []*modelcall.Model{g.model("chat", tc.spec, "acme")}})
			if s := g.send(r, request{path: tc.path, header: http.Header{"Anthropic-Version": {"2023-06-01"}}, body: tc.body}); s.status() != http.StatusOK {
				t.Fatalf("answered %d %s: %s", s.status(), s.code(), s.got.String())
			}
			if got := string(g.call("acme", 0).Body); got != tc.want {
				t.Errorf("the provider reads\n%s, want\n%s", got, tc.want)
			}
		})
	}
}

// member returns the string value of a member of the JSON object b, "" without it.
func member(t *testing.T, b []byte, name string) string {
	t.Helper()
	var v map[string]json.RawMessage
	if err := json.Unmarshal(b, &v); err != nil {
		t.Fatalf("%v in %s", err, b)
	}
	return strings.Trim(string(v[name]), `"`)
}

// TestPromptCacheKey: on a Route with an auth-class Policy each caller has a Prompt
// Cache of its own at the account that all share, whatever key the client asks for,
// and one that nobody knows shares its own with no other request
// (docs/architecture/06-ai-llm-gateway.md "Shared provider accounts").
func TestPromptCacheKey(t *testing.T) {
	const own = `"prompt_cache_key":"mine"`
	for _, api := range facades() {
		key := func(t *testing.T, native v1alpha1.AIDialect, isolated bool, d v1alpha1.AIDialect, principal, more string) string {
			t.Helper()
			g := newRig(t)
			g.provider("acme", d)
			r := g.route(setup{native: native, options: Options{Isolated: isolated}, models: []*modelcall.Model{g.model("chat", capped(), "acme")}})
			q := api.ask(false, more)
			q.principal = principal
			if s := g.send(r, q); s.status() != http.StatusOK {
				t.Fatalf("answered %d %s: %s", s.status(), s.code(), s.got.String())
			}
			return member(t, g.call("acme", 0).Body, "prompt_cache_key")
		}
		for _, d := range []v1alpha1.AIDialect{v1alpha1.AIDialectOpenAI, v1alpha1.AIDialectMistral} {
			for _, native := range []v1alpha1.AIDialect{"", d} {
				if native == v1alpha1.AIDialectMistral && api.name == "responses" {
					continue // it has no such API
				}
				alice, again := key(t, native, true, d, "alice", ""), key(t, native, true, d, "alice", "")
				mine, bob := key(t, native, true, d, "alice", own), key(t, native, true, d, "bob", own)
				nobody := key(t, native, true, d, "", own)
				if alice == "" || alice != again {
					t.Errorf("%s, %s: alice gets the keys %q and %q, want the same twice", api.name, d, alice, again)
				}
				if all := []string{alice, mine, bob, nobody}; len(slices.Compact(slices.Sorted(slices.Values(all)))) != 4 || slices.Contains(all, "mine") {
					t.Errorf("%s, %s: the keys %q are not four, or one is that of a client", api.name, d, all)
				}
				if got := key(t, native, false, d, "", own); got != "mine" {
					t.Errorf("%s, %s: without an auth-class Policy the key is %q, want that of the client", api.name, d, got)
				}
			}
		}
		// No other dialect takes one.
		for _, d := range []v1alpha1.AIDialect{v1alpha1.AIDialectAnthropic, v1alpha1.AIDialectGemini, v1alpha1.AIDialectBedrock, v1alpha1.AIDialectOllama} {
			if got := key(t, "", true, d, "alice", own); got != "" {
				t.Errorf("%s, %s: the provider gets the key %q", api.name, d, got)
			}
		}
	}
	// A request without a principal gets another key every time.
	g := newRig(t)
	g.provider("acme", v1alpha1.AIDialectOpenAI)
	r := g.route(setup{options: Options{Isolated: true}, models: []*modelcall.Model{g.model("chat", capped(), "acme")}})
	g.send(r, request{body: chat("")})
	g.send(r, request{body: chat("")})
	if a, b := member(t, g.call("acme", 0).Body, "prompt_cache_key"), member(t, g.call("acme", 1).Body, "prompt_cache_key"); a == "" || a == b {
		t.Errorf("two requests without a principal get the keys %q and %q", a, b)
	}
}

// TestStoredState: on a Route with an auth-class Policy an ID that a provider gives
// for what it stores goes to the client with a tag, which the Node takes off again
// for the caller that it is for, and the request goes to the provider that has the
// state. Without such a Policy it passes as it is.
func TestStoredState(t *testing.T) {
	first := func(stream bool) request {
		more := ""
		if stream {
			more = `,"stream":true`
		}
		return request{path: "/v1/responses", principal: "alice", body: `{"model":"chat","input":"Say hello."` + more + `}`}
	}
	id := func(t *testing.T, got string, stream bool) string {
		t.Helper()
		if !stream {
			return member(t, []byte(got), "id")
		}
		ids := map[string]bool{}
		for _, d := range data(got) {
			var v struct{ Response struct{ ID string } }
			if err := json.Unmarshal([]byte(d), &v); err != nil {
				t.Fatal(err)
			}
			if v.Response.ID != "" {
				ids[v.Response.ID] = true
			}
		}
		if len(ids) != 1 {
			t.Fatalf("the events name the responses %v, want one", ids)
		}
		for id := range ids {
			return id
		}
		return ""
	}
	for _, native := range []v1alpha1.AIDialect{v1alpha1.AIDialectOpenAI, ""} {
		for _, stream := range []bool{false, true} {
			for _, isolated := range []bool{true, false} {
				t.Run(fmt.Sprintf("surface %q, streamed %v, isolated %v", native, stream, isolated), func(t *testing.T) {
					g := newRig(t)
					g.provider("acme", v1alpha1.AIDialectOpenAI)
					g.provider("second", v1alpha1.AIDialectOpenAI)
					model := func(providers ...string) *Route {
						return g.route(setup{native: native, options: Options{Isolated: isolated}, models: []*modelcall.Model{g.model("chat", capped(), providers...)}})
					}
					s := g.send(model("acme"), first(stream))
					if s.status() != http.StatusOK || s.code() != "" {
						t.Fatalf("answered %d %s: %s", s.status(), s.code(), s.got.String())
					}
					got := id(t, s.got.String(), stream)
					own := strings.HasPrefix(got, "resp_") && len(got) == len("resp_000000000000000000000001")
					if own == isolated {
						t.Errorf("the client gets the ID %q", got)
					}
					// The candidate that is asked first has not stored the response.
					order := []string{"acme", "second"}
					if isolated {
						order = []string{"second", "acme"}
					}
					next := first(false)
					next.body = `{"model":"chat","previous_response_id":"` + got + `","input":"Go on."}`
					if s := g.send(model(order...), next); s.status() != http.StatusOK {
						t.Fatalf("the next turn is answered %d %s: %s", s.status(), s.code(), s.got.String())
					}
					c := g.call("acme", 1)
					if stored := member(t, c.Body, "previous_response_id"); !strings.HasPrefix(stored, "resp_") || len(stored) != len("resp_000000000000000000000001") {
						t.Errorf("the provider reads the ID %q, want its own", stored)
					}
					if n := len(g.mocks["second"].Calls()); n != 0 {
						t.Errorf("a provider that does not have the state has got %d calls", n)
					}
				})
			}
		}
	}
}

// TestSignedCall: a call of bedrock is signed as the last thing that is done to it,
// over the path, the header fields and the body that the provider gets.
func TestSignedCall(t *testing.T) {
	const model, inPath = "eu.anthropic.claude-sonnet-4-5-20250929-v1:0", "/model/eu.anthropic.claude-sonnet-4-5-20250929-v1:0/"
	keys := awssig.Keys{AccessKeyID: "AKIDEXAMPLE", SecretAccessKey: "secret-of-the-account"}
	for _, tc := range []struct {
		name   string
		native v1alpha1.AIDialect
		q      request
		target string
		signed []string
	}{
		{"façade", "", request{body: chat("")}, inPath + "converse", nil},
		{
			"converse", v1alpha1.AIDialectBedrock,
			request{path: "/model/chat/converse", body: `{"messages":[{"role":"user","content":[{"text":"Say hello."}]}]}`},
			inPath + "converse", nil,
		},
		{
			"invoke", v1alpha1.AIDialectBedrock,
			request{
				path: "/model/chat/invoke", header: http.Header{"X-Amzn-Bedrock-Guardrailidentifier": {"abc"}, "X-Amzn-Bedrock-Guardrailversion": {"1"}},
				body: `{"anthropic_version":"bedrock-2023-05-31","max_tokens":50,"messages":[{"role":"user","content":"Say hello."}]}`,
			},
			inPath + "invoke",
			[]string{"x-amzn-bedrock-guardrailidentifier", "x-amzn-bedrock-guardrailversion"},
		},
	} {
		g := newRig(t)
		g.secrets[secret.RefOf(secretOf("AWS").SecretRef)] = secret.NewValue([]byte(keys.SecretAccessKey))
		m := g.provider("acme", v1alpha1.AIDialectBedrock, func(s *v1alpha1.AIProviderSpec) {
			s.Credentials = &v1alpha1.AICredentials{SigV4: &v1alpha1.AISigV4{
				Region: "eu-west-1", Source: v1alpha1.SigV4CredentialsStatic, AccessKeyID: keys.AccessKeyID, SecretAccessKey: secretOf("AWS"),
			}}
		})
		if err := m.SetCredentials(mockai.Credentials{AWS: keys, Region: "eu-west-1"}); err != nil {
			t.Fatal(err)
		}
		q := tc.q
		if q.header == nil {
			q.header = http.Header{}
		}
		q.header["Authorization"], q.header["X-Amz-Date"] = []string{"AWS4-HMAC-SHA256 of the client"}, []string{"20260101T000000Z"}
		spec := capped()
		spec.Candidates = []v1alpha1.AIModelCandidate{{Name: "acme", Provider: "acme", Model: model}}
		s := g.send(g.route(setup{native: tc.native, models: []*modelcall.Model{g.model("chat", spec)}}), q)
		if s.status() != http.StatusOK {
			t.Fatalf("%s: answered %d %s: %s", tc.name, s.status(), s.code(), s.got.String())
		}
		c := g.call("acme", 0)
		if c.Auth != mockai.AuthSignature || c.Signature.Time != "20261001T120000Z" {
			t.Errorf("%s: the call is authenticated by %q of %s, want a signature of the Node's time", tc.name, c.Auth, c.Signature.Time)
		}
		if uri, err := url.PathUnescape(c.URI); err != nil || uri != tc.target {
			t.Errorf("%s: the provider is called at %s (%v), want %s", tc.name, c.URI, err, tc.target)
		}
		for _, field := range tc.signed {
			if !slices.Contains(c.Signature.Headers, field) {
				t.Errorf("%s: the signature is over the fields %q, want %s among them", tc.name, c.Signature.Headers, field)
			}
		}
	}
}

// TestBaseURL: a call goes to the path of the API behind that of baseUrl.
func TestBaseURL(t *testing.T) {
	for _, tc := range []struct {
		dialect      v1alpha1.AIDialect
		prefix, want string
	}{
		{v1alpha1.AIDialectOpenAI, "/proxy", "/proxy/v1/chat/completions"},
		{v1alpha1.AIDialectAnthropic, "/anthropic", "/anthropic/v1/messages"},
		// That of Vertex AI holds the version of the API.
		{v1alpha1.AIDialectGemini, "/v1/projects/p/locations/global/publishers/google", "/v1/projects/p/locations/global/publishers/google/models/acme-model:generateContent"},
	} {
		g := newRig(t)
		g.prefix = tc.prefix
		g.provider("acme", tc.dialect)
		s := g.send(g.route(setup{models: []*modelcall.Model{g.model("chat", capped(), "acme")}}), request{body: chat("")})
		if c := g.call("acme", 0); c.URI != tc.want || s.status() != http.StatusOK {
			t.Errorf("the provider is called at %s (%d %s), want %s", c.URI, s.status(), s.code(), tc.want)
		}
	}
}
