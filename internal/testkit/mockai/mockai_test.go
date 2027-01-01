// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package mockai

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"math"
	"net/http"
	"net/http/httptrace"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ravindu-rev/ruralz/internal/ai"
	"github.com/ravindu-rev/ruralz/internal/testkit/awssig"
	"github.com/ravindu-rev/ruralz/internal/testkit/pki"
	"github.com/ravindu-rev/ruralz/pkg/config/v1alpha1"
)

// TestStartRefuses checks the configurations that make no provider.
func TestStartRefuses(t *testing.T) {
	key := Credentials{APIKey: "k"}
	token := func(string) bool { return true }
	for _, tc := range []struct {
		name string
		c    Config
	}{
		{"no dialect", Config{Credentials: key}},
		{"an unknown dialect", Config{Dialect: "cohere", Credentials: key}},
		{"no credentials", Config{Dialect: v1alpha1.AIDialectOpenAI}},
		{"an OAuth2 token for bedrock", Config{Dialect: v1alpha1.AIDialectBedrock, Credentials: Credentials{Token: token}}},
		{"AWS keys for openai", Config{Dialect: v1alpha1.AIDialectOpenAI, Credentials: Credentials{APIKey: "k", AWS: awsKeys(), Region: "eu-west-1"}}},
		{"AWS keys without a Region", Config{Dialect: v1alpha1.AIDialectBedrock, Credentials: Credentials{AWS: awsKeys()}}},
		{"a prefix without a slash", Config{Dialect: v1alpha1.AIDialectGemini, Credentials: key, Prefix: "v1"}},
		{"a prefix that ends in a slash", Config{Dialect: v1alpha1.AIDialectGemini, Credentials: key, Prefix: "/v1/"}},
		{"an address that is none", Config{Dialect: v1alpha1.AIDialectGemini, Credentials: key, Listen: "nowhere:x"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if s, err := Start(t.Context(), tc.c); err == nil {
				_ = s.Close()
				t.Error("started")
			}
		})
	}
}

// TestAuthentication checks what each account takes and that a second
// credential, in the header or the query, is refused.
func TestAuthentication(t *testing.T) {
	good := func(s string) bool { return s == "token-1" }
	sign := func(region, service string, k awssig.Keys) func(*http.Request, []byte) {
		return func(r *http.Request, body []byte) { signV4(r, body, region, service, k) }
	}
	set := func(name, value string) func(*http.Request, []byte) {
		return func(r *http.Request, _ []byte) { r.Header.Add(name, value) }
	}
	query := func(q string) func(*http.Request, []byte) {
		return func(r *http.Request, _ []byte) { r.URL.RawQuery = q }
	}
	other := awsKeys()
	other.SecretAccessKey = "another"
	temporary := awsKeys()
	temporary.SessionToken = "session"
	aws := Credentials{AWS: awsKeys(), Region: "eu-west-1"}
	for _, tc := range []struct {
		name    string
		api     string
		creds   Credentials
		sent    []func(*http.Request, []byte)
		want    Auth
		refused int // the status of a refusal; 0 for a call that passes
	}{
		{"openai key", "openai chat", Credentials{APIKey: "k"}, list(set("Authorization", "Bearer k")), AuthKey, 0},
		{"mistral key", "mistral chat", Credentials{APIKey: "k"}, list(set("Authorization", "Bearer k")), AuthKey, 0},
		{"anthropic key", "anthropic messages", Credentials{APIKey: "k"}, list(set("X-Api-Key", "k")), AuthKey, 0},
		{"gemini key", "gemini", Credentials{APIKey: "k"}, list(set("X-Goog-Api-Key", "k")), AuthKey, 0},
		{"bedrock key", "bedrock converse", Credentials{APIKey: "k"}, list(set("Authorization", "Bearer k")), AuthKey, 0},
		{"ollama key", "ollama", Credentials{APIKey: "k"}, list(set("Authorization", "Bearer k")), AuthKey, 0},
		{"ollama without a key", "ollama", Credentials{}, nil, AuthNone, 0},
		{"ollama without a key gets one", "ollama", Credentials{}, list(set("Authorization", "Bearer k")), AuthNone, 401},
		{"openai token", "openai chat", Credentials{Token: good}, list(set("Authorization", "Bearer token-1")), AuthToken, 0},
		{"anthropic token", "anthropic messages", Credentials{Token: good}, list(set("Authorization", "Bearer token-1")), AuthToken, 0},
		{"gemini token", "gemini", Credentials{Token: good}, list(set("Authorization", "Bearer token-1")), AuthToken, 0},
		{"a refused token", "gemini", Credentials{Token: good}, list(set("Authorization", "Bearer token-2")), AuthNone, 401},
		{"bedrock signature", "bedrock converse", aws, list(sign("eu-west-1", "bedrock", awsKeys())), AuthSignature, 0},
		{"bedrock signature of an InvokeModel", "bedrock invoke", aws, list(sign("eu-west-1", "bedrock", awsKeys())), AuthSignature, 0},
		{"bedrock signature of a session", "bedrock converse", Credentials{AWS: temporary, Region: "eu-west-1"}, list(sign("eu-west-1", "bedrock", temporary)), AuthSignature, 0},
		{"a signature of another key", "bedrock converse", aws, list(sign("eu-west-1", "bedrock", other)), AuthNone, 403},
		{"a signature for another Region", "bedrock converse", aws, list(sign("us-east-1", "bedrock", awsKeys())), AuthNone, 403},
		{"a signature for another service", "bedrock converse", aws, list(sign("eu-west-1", "bedrock-runtime", awsKeys())), AuthNone, 403},
		{"a signature an account without AWS keys gets", "bedrock converse", Credentials{APIKey: "k"}, list(sign("eu-west-1", "bedrock", awsKeys())), AuthNone, 403},
		{"no credential", "openai chat", Credentials{APIKey: "k"}, nil, AuthNone, 401},
		{"another key", "openai chat", Credentials{APIKey: "k"}, list(set("Authorization", "Bearer x")), AuthNone, 401},
		{"the key without its scheme", "openai chat", Credentials{APIKey: "k"}, list(set("Authorization", "k")), AuthNone, 401},
		{"the key in the field of another dialect", "anthropic messages", Credentials{APIKey: "k"}, list(set("Authorization", "Bearer k")), AuthNone, 401},
		{"the key twice", "openai chat", Credentials{APIKey: "k"}, list(set("Authorization", "Bearer k"), set("Authorization", "Bearer k")), AuthNone, 401},
		{"a key of a client beside it", "anthropic messages", Credentials{APIKey: "k"}, list(set("X-Api-Key", "k"), set("Authorization", "Bearer client")), AuthNone, 401},
		{"an AWS field of a client beside it", "openai chat", Credentials{APIKey: "k"}, list(set("Authorization", "Bearer k"), set("X-Amz-Security-Token", "client")), AuthNone, 401},
		{"a cookie of a client beside it", "openai chat", Credentials{APIKey: "k"}, list(set("Authorization", "Bearer k"), set("Cookie", "a=b")), AuthNone, 401},
		{"a key of a client in the trailer", "openai chat", Credentials{APIKey: "k"}, list(set("Authorization", "Bearer k"), func(r *http.Request, _ []byte) {
			r.Trailer, r.ContentLength = http.Header{"X-Api-Key": {"client"}}, -1
		}), AuthNone, 401},
		{"a key of a client in the query", "gemini", Credentials{APIKey: "k"}, list(set("X-Goog-Api-Key", "k"), query("key=client")), AuthNone, 401},
		{"a token of a client in the query", "gemini", Credentials{APIKey: "k"}, list(set("X-Goog-Api-Key", "k"), query("access_token=client")), AuthNone, 401},
		{"a key of a client beside a signature", "bedrock converse", aws, list(set("X-Api-Key", "client"), sign("eu-west-1", "bedrock", awsKeys())), AuthNone, 403},
	} {
		t.Run(tc.name, func(t *testing.T) {
			a := find(t, tc.api)
			s := start(t, a.dialect, func(c *Config) { c.Credentials = tc.creds })
			r := newCall(t.Context(), t, s, a.path, a.body)
			for _, name := range []string{"Authorization", "X-Api-Key", "X-Goog-Api-Key"} {
				r.Header.Del(name)
			}
			for _, f := range tc.sent {
				f(r, []byte(a.body))
			}
			res := do(t, http.DefaultClient, r)
			c := s.Calls()[0]
			if want := max(tc.refused, http.StatusOK); res.status != want {
				t.Fatalf("status %d, want %d: %s (%s)", res.status, want, res.body, c.Problem)
			}
			if c.Auth != tc.want {
				t.Errorf("authenticated by %q, want %q", c.Auth, tc.want)
			}
			if (c.Problem != "") != (tc.refused != 0) {
				t.Errorf("problem %q", c.Problem)
			}
			if tc.want == AuthSignature && (c.Signature.Service != "bedrock" || c.Signature.Region != "eu-west-1") {
				t.Errorf("signature %+v", c.Signature)
			}
		})
	}
	t.Run("a rotated key", func(t *testing.T) {
		a := find(t, "openai chat")
		s := start(t, a.dialect, nil)
		if err := s.SetCredentials(Credentials{APIKey: "next"}); err != nil {
			t.Fatal(err)
		}
		if res := send(t, s, a.path, a.body); res.status != http.StatusUnauthorized {
			t.Errorf("the old key gets %d", res.status)
		}
		if err := s.SetCredentials(Credentials{}); err == nil {
			t.Error("an openai account without credentials")
		}
	})
}

// list returns fs, which reads better than a slice literal in a table.
func list(fs ...func(*http.Request, []byte)) []func(*http.Request, []byte) { return fs }

// signV4 signs r with AWS Signature Version 4 as
// https://docs.aws.amazon.com/IAM/latest/UserGuide/reference_sigv-create-signed-request.html
// says, for a path that needs no encoding.
func signV4(r *http.Request, body []byte, region, service string, k awssig.Keys) {
	const day, at = "20261001", "20261001T120000Z"
	hash := func(b []byte) string { sum := sha256.Sum256(b); return hex.EncodeToString(sum[:]) }
	r.Header.Set("X-Amz-Date", at)
	names, lines := "host;x-amz-date", "host:"+r.URL.Host+"\nx-amz-date:"+at+"\n"
	if k.SessionToken != "" {
		r.Header.Set("X-Amz-Security-Token", k.SessionToken)
		names, lines = names+";x-amz-security-token", lines+"x-amz-security-token:"+k.SessionToken+"\n"
	}
	canonical := strings.Join([]string{r.Method, r.URL.Path, "", lines, names, hash(body)}, "\n")
	scope := strings.Join([]string{day, region, service, "aws4_request"}, "/")
	key := []byte("AWS4" + k.SecretAccessKey)
	for _, step := range append(strings.Split(scope, "/"), strings.Join([]string{"AWS4-HMAC-SHA256", at, scope, hash([]byte(canonical))}, "\n")) {
		key = mac(key, step)
	}
	r.Header.Set("Authorization", "AWS4-HMAC-SHA256 Credential="+k.AccessKeyID+"/"+scope+", SignedHeaders="+names+", Signature="+hex.EncodeToString(key))
}

// TestRequestRules checks what a call has to hold for its provider to
// answer it. Each case is a call that some provider would refuse.
func TestRequestRules(t *testing.T) {
	const messages = `"messages":[{"role":"user","content":"hi"}]`
	for _, tc := range []struct {
		name       string
		dialect    v1alpha1.AIDialect
		path, body string
		change     func(*http.Request)
		status     int
		problem    string
	}{
		{"no such endpoint", v1alpha1.AIDialectOpenAI, "/v1/completions", `{}`, nil, 404, "no endpoint POST /v1/completions"},
		{"a method it has not", v1alpha1.AIDialectOpenAI, "/v1/chat/completions", "", nil, 404, "no endpoint GET"},
		{"an endpoint of another dialect", v1alpha1.AIDialectAnthropic, "/v1/chat/completions", `{}`, nil, 404, "no endpoint"},
		{"gemini without a version", v1alpha1.AIDialectGemini, "/models/m:generateContent", `{}`, nil, 404, "no endpoint"},
		{"an operation gemini has not", v1alpha1.AIDialectGemini, "/v1beta/models/m:predict", `{}`, nil, 404, "no endpoint"},
		{"an operation bedrock has not", v1alpha1.AIDialectBedrock, "/model/m/invoke-async", `{}`, nil, 404, "no endpoint"},
		{"Responses of mistral", v1alpha1.AIDialectMistral, "/v1/responses", `{}`, nil, 404, "no endpoint"},
		{"Responses of ollama", v1alpha1.AIDialectOllama, "/v1/responses", `{}`, nil, 404, "no endpoint"},
		{"a query parameter", v1alpha1.AIDialectOpenAI, "/v1/chat/completions?fields=id", `{"model":"m",` + messages + `}`, nil, 400, `unknown query parameter "fields"`},
		{"a field mask of gemini", v1alpha1.AIDialectGemini, "/v1beta/models/m:generateContent?alt=json&fields=x", `{"contents":[{"parts":[{"text":"hi"}]}]}`, nil, 400, `unknown query parameter "fields"`},
		{"the beta switch of anthropic with openai", v1alpha1.AIDialectOpenAI, "/v1/chat/completions?beta=true", `{"model":"m",` + messages + `}`, nil, 400, `unknown query parameter "beta"`},
		{"a page of what has none", v1alpha1.AIDialectAnthropic, "/v1/messages?limit=5", `{"model":"m","max_tokens":1,` + messages + `}`, nil, 400, `unknown query parameter "limit"`},
		{"a page of another dialect", v1alpha1.AIDialectGemini, "/v1beta/models?limit=5", "", nil, 400, `unknown query parameter "limit"`},
		{"a page twice", v1alpha1.AIDialectAnthropic, "/v1/models?limit=5&limit=6", "", nil, 400, `unknown query parameter "limit"`},
		{"a page of mistral", v1alpha1.AIDialectMistral, "/v1/models?limit=5", "", nil, 422, `unknown query parameter "limit"`},
		{"a filter of mistral twice", v1alpha1.AIDialectMistral, "/v1/models?model=a&model=b", "", nil, 422, `unknown query parameter "model"`},
		{"a filter of mistral with openai", v1alpha1.AIDialectOpenAI, "/v1/models?provider=a", "", nil, 400, `unknown query parameter "provider"`},
		{"four stages of the models of anthropic", v1alpha1.AIDialectAnthropic, "/v1/models?lifecycle[]=active&lifecycle[]=active&lifecycle[]=active&lifecycle[]=active", "", nil, 400, "at most 3 items"},
		{"a stage that no model has", v1alpha1.AIDialectAnthropic, "/v1/models?lifecycle[]=young", "", nil, 400, `"young" is no stage of a model`},
		{"no media type", v1alpha1.AIDialectOpenAI, "/v1/chat/completions", `{"model":"m",` + messages + `}`, func(r *http.Request) { r.Header.Del("Content-Type") }, 400, "is not application/json"},
		{"a body that is no JSON", v1alpha1.AIDialectOpenAI, "/v1/chat/completions", `{"model":`, nil, 400, "not a JSON object"},
		{"a body that is no object", v1alpha1.AIDialectOpenAI, "/v1/chat/completions", `[]`, nil, 400, "not a JSON object"},
		{"no model", v1alpha1.AIDialectOpenAI, "/v1/chat/completions", `{` + messages + `}`, nil, 400, "model parameter"},
		{"no messages", v1alpha1.AIDialectOpenAI, "/v1/chat/completions", `{"model":"m"}`, nil, 400, "messages: a list"},
		{"empty messages", v1alpha1.AIDialectAnthropic, "/v1/messages", `{"model":"m","max_tokens":1,"messages":[]}`, nil, 400, "messages: a list"},
		{"no contents", v1alpha1.AIDialectGemini, "/v1beta/models/m:generateContent", `{}`, nil, 400, "contents: a list"},
		{"no input", v1alpha1.AIDialectOpenAI, "/v1/responses", `{"model":"m"}`, nil, 400, "input: a text"},
		{"stream options without a stream", v1alpha1.AIDialectOpenAI, "/v1/chat/completions", `{"model":"m",` + messages + `,"stream_options":{"include_usage":true}}`, nil, 400, "only allowed when 'stream' is enabled"},
		{"a stream that is no boolean", v1alpha1.AIDialectOpenAI, "/v1/chat/completions", `{"model":"m",` + messages + `,"stream":"yes"}`, nil, 400, "stream: a boolean"},
		{"stream options of mistral", v1alpha1.AIDialectMistral, "/v1/chat/completions", `{"model":"m",` + messages + `,"stream":true,"stream_options":{"include_usage":true}}`, nil, 422, "Extra inputs are not permitted: stream_options"},
		{"the cap field of openai with mistral", v1alpha1.AIDialectMistral, "/v1/chat/completions", `{"model":"m",` + messages + `,"max_completion_tokens":5}`, nil, 422, "Extra inputs are not permitted: max_completion_tokens"},
		{"the dimensions of openai with mistral", v1alpha1.AIDialectMistral, "/v1/embeddings", `{"model":"m","input":"a","dimensions":4}`, nil, 422, "Extra inputs are not permitted: dimensions"},
		{"no cap for anthropic", v1alpha1.AIDialectAnthropic, "/v1/messages", `{"model":"m",` + messages + `}`, nil, 400, "max_tokens: Field required"},
		{"no version for anthropic", v1alpha1.AIDialectAnthropic, "/v1/messages", `{"model":"m","max_tokens":1,` + messages + `}`, func(r *http.Request) { r.Header.Del("Anthropic-Version") }, 400, "anthropic-version: header is required"},
		{"nothing to embed", v1alpha1.AIDialectOpenAI, "/v1/embeddings", `{"model":"m"}`, nil, 400, "a text to embed"},
		{"no length of an embedding", v1alpha1.AIDialectOpenAI, "/v1/embeddings", `{"model":"m","input":"a","dimensions":0}`, nil, 400, "no length of an embedding"},
		{"nothing to moderate", v1alpha1.AIDialectOpenAI, "/v1/moderations", `{}`, nil, 400, "input: a text"},
		{"nothing to count", v1alpha1.AIDialectAnthropic, "/v1/messages/count_tokens", `{"model":"m"}`, nil, 400, "no text to count"},
		{"a count of an InvokeModel without its body", v1alpha1.AIDialectBedrock, "/model/m/count-tokens", `{"input":{"invokeModel":{"body":"%"}}}`, nil, 400, "no JSON document in base64"},
		{"a model of another account", v1alpha1.AIDialectOpenAI, "/v1/chat/completions", `{"model":"other",` + messages + `}`, nil, 404, `the model "other" does not exist`},
		{"a model of another account in the path", v1alpha1.AIDialectBedrock, "/model/other/converse", `{` + messages + `}`, nil, 404, `the model "other" does not exist`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := start(t, tc.dialect, func(c *Config) { c.Models = []string{"m"} })
			r := newCall(t.Context(), t, s, tc.path, tc.body)
			if tc.change != nil {
				tc.change(r)
			}
			res := do(t, http.DefaultClient, r)
			if res.status != tc.status {
				t.Errorf("status %d, want %d", res.status, tc.status)
			}
			c := ended(t, s, 1)[0]
			if !strings.Contains(c.Problem, tc.problem) || c.Status != tc.status || c.Outcome != Finished {
				t.Errorf("logged problem %q, status %d, outcome %q; want the problem %q", c.Problem, c.Status, c.Outcome, tc.problem)
			}
			if !json.Valid(res.body) {
				t.Errorf("the refusal is no JSON: %s", res.body)
			}
		})
	}
}

// TestQueryParameters checks that each provider takes the query parameters that its
// documentation lists.
func TestQueryParameters(t *testing.T) {
	for _, tc := range []struct {
		dialect    v1alpha1.AIDialect
		path, body string
	}{
		{v1alpha1.AIDialectAnthropic, "/v1/messages?beta=true", `{"model":"m","max_tokens":1,"messages":[{"role":"user","content":"hi"}]}`},
		{v1alpha1.AIDialectAnthropic, "/v1/models?limit=5&after_id=a", ""},
		{v1alpha1.AIDialectAnthropic, "/v1/models?beta=true&limit=5", ""},
		{v1alpha1.AIDialectAnthropic, "/v1/models?before_id=a", ""},
		{v1alpha1.AIDialectAnthropic, "/v1/models?lifecycle[]=active&lifecycle%5B%5D=deprecated&lifecycle[]=retired", ""},
		{v1alpha1.AIDialectMistral, "/v1/models?provider=a&model=b", ""},
		{v1alpha1.AIDialectOpenAI, "/v1/models?limit=5&order=asc&after=a", ""},
		{v1alpha1.AIDialectGemini, "/v1beta/models?alt=json&pageSize=5&pageToken=a", ""},
	} {
		t.Run(string(tc.dialect)+" "+tc.path, func(t *testing.T) {
			s := start(t, tc.dialect, nil)
			if res := send(t, s, tc.path, tc.body); res.status != http.StatusOK {
				t.Errorf("status %d: %s", res.status, res.body)
			}
		})
	}
}

// TestModelNames checks the ways a path names a model.
func TestModelNames(t *testing.T) {
	const converse = `{"messages":[{"role":"user","content":[{"text":"hi"}]}]}`
	const invoke = `{"anthropic_version":"bedrock-2023-05-31","max_tokens":1,"messages":[{"role":"user","content":"hi"}]}`
	const contents = `{"contents":[{"parts":[{"text":"hi"}]}]}`
	for _, tc := range []struct {
		name           string
		dialect        v1alpha1.AIDialect
		prefix         string
		path, body     string
		model, against string
	}{
		{"a model ID of bedrock", v1alpha1.AIDialectBedrock, "", "/model/anthropic.claude-v1:0/converse", converse, "anthropic.claude-v1:0", "POST /model/{modelId}/converse"},
		{"an ARN of bedrock", v1alpha1.AIDialectBedrock, "", "/model/arn%3Aaws%3Abedrock%3Aeu-west-1%3A1%3Ainference-profile%2Fx/converse", converse, "arn:aws:bedrock:eu-west-1:1:inference-profile/x", "POST /model/{modelId}/converse"},
		{"a Claude model of InvokeModel", v1alpha1.AIDialectBedrock, "", "/model/eu.anthropic.claude-v1:0/invoke", invoke, "eu.anthropic.claude-v1:0", "POST /model/{modelId}/invoke"},
		{"an ARN of InvokeModel", v1alpha1.AIDialectBedrock, "", "/model/arn%3Aaws%3Abedrock%3Aeu-west-1%3A1%3Aapplication-inference-profile%2Fx/invoke-with-response-stream", invoke, "arn:aws:bedrock:eu-west-1:1:application-inference-profile/x", "POST /model/{modelId}/invoke-with-response-stream"},
		{"gemini", v1alpha1.AIDialectGemini, "", "/v1beta/models/gemini-x:generateContent", contents, "gemini-x", "POST /v1beta/models/{model}:generateContent"},
		{"the stable version of gemini", v1alpha1.AIDialectGemini, "", "/v1/models/gemini-x:generateContent", contents, "gemini-x", "POST /v1/models/{model}:generateContent"},
		{"Vertex AI", v1alpha1.AIDialectGemini, "/v1/projects/p/locations/l/publishers/google", "/models/gemini-x:generateContent", contents, "gemini-x", "POST /models/{model}:generateContent"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := start(t, tc.dialect, func(c *Config) { c.Prefix = tc.prefix })
			if res := send(t, s, tc.path, tc.body); res.status != http.StatusOK {
				t.Fatalf("status %d: %s", res.status, res.body)
			}
			if c := s.Calls()[0]; c.Model != tc.model || c.Endpoint != tc.against || c.Operation != Generate {
				t.Errorf("%s of the model %q at %q", c.Operation, c.Model, c.Endpoint)
			}
		})
	}
}

// TestStoredState checks that only IDs of the account name stored state, and
// that the IDs of an answer do from then on.
func TestStoredState(t *testing.T) {
	for _, tc := range []struct {
		name, api string
		answer    Answer
		// with places an ID in a call; index is that of the ID in Call.Stored.
		with    func(id string) string
		index   int
		missing int
	}{
		{
			"a previous response", "openai responses",
			Answer{Text: []string{"a"}},
			func(id string) string {
				return `{"model":"m","input":"hi","previous_response_id":"` + id + `"}`
			}, 0, 400,
		},
		{
			"an output item", "openai responses",
			Answer{Text: []string{"a"}},
			func(id string) string {
				return `{"model":"m","input":[{"type":"item_reference","id":"` + id + `"},{"role":"user","content":"hi"}]}`
			}, 1, 400,
		},
		{
			"a container of a tool", "openai responses",
			Answer{Container: true},
			func(id string) string {
				return `{"model":"m","input":"hi","tools":[{"type":"code_interpreter","container":"` + id + `"}]}`
			}, 1, 400,
		},
		{
			"a compared response", "openai responses",
			Answer{Text: []string{"a"}},
			func(id string) string {
				return `{"model":"m","input":"hi","prompt_cache_options":{"comparison_response_id":"` + id + `"}}`
			}, 0, 400,
		},
		{
			"an audio", "openai chat",
			Answer{Audio: []string{"a"}},
			func(id string) string {
				return `{"model":"m","messages":[{"role":"assistant","audio":{"id":"` + id + `"}},{"role":"user","content":"hi"}]}`
			}, 0, 400,
		},
		{
			"a container of anthropic", "anthropic messages",
			Answer{Container: true},
			func(id string) string {
				return `{"model":"m","max_tokens":1,"container":"` + id + `","messages":[{"role":"user","content":"hi"}]}`
			}, 0, 400,
		},
		{
			"a container object of anthropic", "anthropic messages",
			Answer{Container: true},
			func(id string) string {
				return `{"model":"m","max_tokens":1,"container":{"id":"` + id + `"},"messages":[{"role":"user","content":"hi"}]}`
			}, 0, 400,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			a := find(t, tc.api)
			s := start(t, a.dialect, nil)
			if err := s.SetAnswer(Generate, tc.answer); err != nil {
				t.Fatal(err)
			}
			first := send(t, s, a.path, a.body)
			stored := s.Calls()[0].Stored
			if len(stored) <= tc.index {
				t.Fatalf("stored %q", stored)
			}
			id := stored[tc.index]
			if !strings.Contains(string(first.body), `"`+id+`"`) {
				t.Errorf("the answer does not name %s: %s", id, first.body)
			}
			if res := send(t, s, a.path, tc.with(id)); res.status != http.StatusOK {
				t.Errorf("the ID of the answer gets %d: %s", res.status, res.body)
			}
			res := send(t, s, a.path, tc.with(id+"~tag"))
			if res.status != tc.missing || !strings.Contains(string(res.body), id+"~tag") {
				t.Errorf("an ID it never gave gets %d: %s", res.status, res.body)
			}
			s.Store("older")
			if res := send(t, s, a.path, tc.with("older")); res.status != http.StatusOK {
				t.Errorf("an ID from before gets %d: %s", res.status, res.body)
			}
		})
	}
	t.Run("a cache of gemini", func(t *testing.T) {
		s := start(t, v1alpha1.AIDialectGemini, nil)
		body := `{"cachedContent":"cachedContents/x","contents":[{"parts":[{"text":"hi"}]}]}`
		if res := send(t, s, "/v1beta/models/m:generateContent", body); res.status != http.StatusForbidden {
			t.Errorf("an unknown cache gets %d", res.status)
		}
		s.Store("cachedContents/x")
		if res := send(t, s, "/v1beta/models/m:generateContent", body); res.status != http.StatusOK {
			t.Errorf("a known cache gets %d", res.status)
		}
	})
	t.Run("an answer in the container it was given", func(t *testing.T) {
		s := start(t, v1alpha1.AIDialectAnthropic, nil)
		s.Store("container_x")
		if err := s.SetAnswer(Generate, Answer{Container: true}); err != nil {
			t.Fatal(err)
		}
		res := send(t, s, "/v1/messages", `{"model":"m","max_tokens":1,"container":"container_x","messages":[{"role":"user","content":"hi"}]}`)
		if !strings.Contains(string(res.body), `"container":{"id":"container_x"`) || len(s.Calls()[0].Stored) != 0 {
			t.Errorf("the answer names another container: %s", res.body)
		}
	})
	t.Run("only the newest", func(t *testing.T) {
		x := newScript(Credentials{})
		x.store("first")
		for n := range maxStored {
			x.store(numbered("x", n))
		}
		if x.known("first") || !x.known(numbered("x", 0)) || len(x.stored) != maxStored {
			t.Errorf("keeps %d IDs, the first %t", len(x.stored), x.known("first"))
		}
	})
}

// TestUsage checks the usage a stream reports in the places a test asks for.
func TestUsage(t *testing.T) {
	u := &ai.Usage{Input: 10, Output: 40}
	pieces := []string{"a", "b", "c"}
	for _, tc := range []struct {
		name, api string
		at        UsageAt
		// field is the member that holds the output count, want its values.
		field string
		want  []string
	}{
		{"openai asked for it", "openai chat stream", UsageLast, `"completion_tokens":`, []string{"40"}},
		{"openai without it", "openai chat stream", UsageNever, `"completion_tokens":`, nil},
		{"mistral with the reason", "mistral chat stream", UsageLast, `"completion_tokens":`, []string{"40"}},
		{"mistral after it", "mistral chat stream", UsageAfter, `"completion_tokens":`, []string{"40"}},
		{"mistral without it", "mistral chat stream", UsageNever, `"completion_tokens":`, nil},
		{"anthropic once", "anthropic messages stream", UsageLast, `"output_tokens":`, []string{"1", "40"}},
		{"anthropic growing", "anthropic messages stream", UsageEvery, `"output_tokens":`, []string{"1", "13", "26", "40"}},
		{"gemini once", "gemini stream", UsageLast, `"candidatesTokenCount":`, []string{"40"}},
		{"gemini growing", "gemini stream", UsageEvery, `"candidatesTokenCount":`, []string{"10", "20", "30", "40"}},
		{"gemini without it", "gemini stream", UsageNever, `"candidatesTokenCount":`, nil},
		{"bedrock once", "bedrock converse stream", UsageLast, `"outputTokens":`, []string{"40"}},
		{"bedrock without it", "bedrock converse stream", UsageNever, `"outputTokens":`, nil},
		{"InvokeModel once", "bedrock invoke stream", UsageLast, `"output_tokens":`, []string{"1", "40"}},
		{"InvokeModel growing", "bedrock invoke stream", UsageEvery, `"output_tokens":`, []string{"1", "13", "26", "40"}},
		{"InvokeModel without it", "bedrock invoke stream", UsageNever, `"output_tokens":`, nil},
		{"responses once", "openai responses stream", UsageLast, `"output_tokens":`, []string{"40"}},
		{"responses without it", "openai responses stream", UsageNever, `"output_tokens":`, nil},
		{"ollama once", "ollama stream", UsageLast, `"eval_count":`, []string{"40"}},
		{"ollama without it", "ollama stream", UsageNever, `"eval_count":`, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			a := find(t, tc.api)
			s := start(t, a.dialect, nil)
			if err := s.Enqueue(Generate, Answer{Text: pieces, Usage: u, UsageAt: tc.at}); err != nil {
				t.Fatal(err)
			}
			res := send(t, s, a.path, a.body)
			body := text(t, res.header, res.body)
			var got []string
			for _, part := range strings.Split(body, tc.field)[1:] {
				got = append(got, part[:strings.IndexAny(part, ",}")])
			}
			if !slices.Equal(got, tc.want) {
				t.Errorf("counts %q, want %q in\n%s", got, tc.want, body)
			}
		})
	}
	t.Run("openai not asked for it", func(t *testing.T) {
		s := start(t, v1alpha1.AIDialectOpenAI, nil)
		res := send(t, s, "/v1/chat/completions", `{"model":"m","messages":[{"role":"user","content":"hi"}],"stream":true}`)
		if strings.Contains(string(res.body), "usage") {
			t.Errorf("a usage nobody asked for:\n%s", res.body)
		}
	})
	t.Run("counted by the mock", func(t *testing.T) {
		s := start(t, v1alpha1.AIDialectAnthropic, func(c *Config) { c.Count = func(text string) int64 { return int64(len(text)) } })
		res := send(t, s, "/v1/messages", `{"model":"m","max_tokens":1,"system":"abc","messages":[{"role":"user","content":[{"type":"text","text":"de"}]}]}`)
		if !strings.Contains(string(res.body), `"input_tokens":5,`) || !strings.Contains(string(res.body), `"output_tokens":4`) {
			t.Errorf("five characters and four pieces are counted as %s", res.body)
		}
	})
}

// TestJoin checks that the last piece can come with the end of the answer.
func TestJoin(t *testing.T) {
	for name, want := range map[string]string{
		"openai chat stream":             `"delta":{"content":"b"},"logprobs":null,"finish_reason":"stop"`,
		"mistral chat stream":            `"delta":{"content":"b"},"finish_reason":"stop"}],"usage":{"prompt_tokens":2`,
		"ollama chat completions stream": `"delta":{"content":"b"},"finish_reason":"stop"`,
		"gemini stream":                  `"parts":[{"text":"b"}],"role":"model"},"finishReason":"STOP","index":0}],"usageMetadata"`,
		"ollama stream":                  `"content":"b"},"done":true,"done_reason":"stop"`,
	} {
		t.Run(name, func(t *testing.T) {
			a := find(t, name)
			s := start(t, a.dialect, nil)
			if err := s.Enqueue(Generate, Answer{Text: []string{"a", "b"}, Join: true}); err != nil {
				t.Fatal(err)
			}
			body := string(send(t, s, a.path, a.body).body)
			if strings.Count(body, want) != 1 {
				t.Errorf("no %s in\n%s", want, body)
			}
			for _, end := range []string{`"finish_reason":"stop"`, `"finishReason"`, `"done":true`} {
				if strings.Count(body, end) > 1 {
					t.Errorf("%s more than once in\n%s", end, body)
				}
			}
		})
	}
}

// TestPreamble checks the events without content that a Node holds: more
// than 64 KiB of them, and none of the content before its gate opens.
func TestPreamble(t *testing.T) {
	const events = 2000
	for name, want := range map[string]string{
		"anthropic messages stream": "event: ping",
		"gemini stream":             `data: {"usageMetadata"`,
	} {
		t.Run(name, func(t *testing.T) {
			a := find(t, name)
			s := start(t, a.dialect, nil)
			gate := NewGate()
			if err := s.Enqueue(Generate, Answer{Text: []string{"a"}, Preamble: events, Holds: []Hold{{BeforeContent(), gate}}}); err != nil {
				t.Fatal(err)
			}
			res, err := http.DefaultClient.Do(newCall(t.Context(), t, s, a.path, a.body))
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = res.Body.Close() }()
			body, held, size := bufio.NewReader(res.Body), 0, 0
			for held < events {
				line, err := body.ReadString('\n')
				if err != nil {
					t.Fatalf("%d events, then %v", held, err)
				}
				if size += len(line); strings.HasPrefix(line, want) {
					held++
				}
				if strings.Contains(line, `"text":"a"`) {
					t.Fatalf("content after %d events", held)
				}
			}
			if size <= 64<<10 {
				t.Errorf("%d events hold only %d bytes", events, size)
			}
			if err := gate.Wait(t.Context(), 1); err != nil {
				t.Fatal(err)
			}
			gate.Open()
			rest, err := io.ReadAll(body)
			if err != nil || !strings.Contains(string(rest), `"text":"a"`) {
				t.Errorf("no content after the gate: %v\n%s", err, rest)
			}
		})
	}
}

// TestHolds checks where a gate holds an answer: everything before the
// Position has arrived, nothing after it.
func TestHolds(t *testing.T) {
	for _, tc := range []struct {
		name, api   string
		at          Position
		last, after string
	}{
		{"before the body", "openai chat stream", BeforeBody(), "", `"role":"assistant"`},
		{"before the first content of openai", "openai chat stream", BeforeContent(), "", `"role":"assistant"`},
		{"after a piece", "openai chat stream", AfterPiece(1), `"content":"a"`, `"content":"b"`},
		{"before the usage", "openai chat stream", BeforeUsage(), `"finish_reason":"stop"`, `"completion_tokens"`},
		{"before the end", "openai chat stream", BeforeEnd(), `"completion_tokens"`, "[DONE]"},
		{"before the first content of anthropic", "anthropic messages stream", BeforeContent(), "event: ping", "content_block_delta"},
		{"before the usage of anthropic", "anthropic messages stream", BeforeUsage(), "content_block_stop", "message_delta"},
		{"before the end of anthropic", "anthropic messages stream", BeforeEnd(), "message_delta", "message_stop"},
		{"before the first content of responses", "openai responses stream", BeforeContent(), "response.content_part.added", "response.output_text.delta"},
		{"before the first content of gemini", "gemini stream", BeforeContent(), "", `"text":"a"`},
		{"before the first content of bedrock", "bedrock converse stream", BeforeContent(), "messageStart", `"text":"a"`},
		{"before the usage of bedrock", "bedrock converse stream", BeforeUsage(), "messageStop", "inputTokens"},
		{"after a piece of ollama", "ollama stream", AfterPiece(2), `"content":"b"`, `"done":true`},
		{"halfway a document", "openai chat", AfterPiece(1), `"object":"chat.completion"`, `"system_fingerprint"`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			a := find(t, tc.api)
			s := start(t, a.dialect, nil)
			gate := NewGate()
			if err := s.Enqueue(Generate, Answer{Text: []string{"a", "b"}, Holds: []Hold{{tc.at, gate}}}); err != nil {
				t.Fatal(err)
			}
			res, err := http.DefaultClient.Do(newCall(t.Context(), t, s, a.path, a.body))
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = res.Body.Close() }()
			if err := gate.Wait(t.Context(), 1); err != nil {
				t.Fatal(err)
			}
			// The bytes before the gate have been flushed; they end where the
			// reader sees tc.last.
			var before []byte
			for buf := make([]byte, 512); !strings.Contains(string(before), tc.last); {
				n, err := res.Body.Read(buf)
				if before = append(before, buf[:n]...); err != nil {
					t.Fatalf("no %q before the gate: %v\n%s", tc.last, err, before)
				}
			}
			if strings.Contains(string(before), tc.after) {
				t.Errorf("%q came before the gate", tc.after)
			}
			if c := s.Calls()[0]; c.Outcome != Pending || c.Status != http.StatusOK {
				t.Errorf("a held answer has the outcome %q and status %d", c.Outcome, c.Status)
			}
			gate.Open()
			gate.Open()
			rest, err := io.ReadAll(res.Body)
			if err != nil {
				t.Fatal(err)
			}
			if !strings.Contains(string(rest), tc.after) {
				t.Errorf("no %q after the gate:\n%s", tc.after, rest)
			}
		})
	}
	t.Run("before the headers", func(t *testing.T) {
		a := find(t, "openai chat stream")
		s := start(t, a.dialect, nil)
		gate := NewGate()
		if err := s.Enqueue(Generate, Answer{Holds: []Hold{{Gate: gate}}}); err != nil {
			t.Fatal(err)
		}
		first := make(chan struct{})
		ctx := httptrace.WithClientTrace(t.Context(), &httptrace.ClientTrace{GotFirstResponseByte: func() { close(first) }})
		done := make(chan answer, 1)
		r := newCall(ctx, t, s, a.path, a.body)
		go func() {
			res, err := http.DefaultClient.Do(r)
			if err != nil {
				done <- answer{err: err}
				return
			}
			defer func() { _ = res.Body.Close() }()
			body, err := io.ReadAll(res.Body)
			done <- answer{status: res.StatusCode, body: body, err: err}
		}()
		if err := gate.Wait(t.Context(), 1); err != nil {
			t.Fatal(err)
		}
		select {
		case <-first:
			t.Error("the response began before the gate opened")
		default:
		}
		if c := s.Calls()[0]; c.Status != 0 {
			t.Errorf("status %d before the headers", c.Status)
		}
		gate.Open()
		if res := <-done; res.err != nil || res.status != http.StatusOK {
			t.Errorf("status %d, %v", res.status, res.err)
		}
	})
	t.Run("a gate that a test gives up on", func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		cancel()
		if err := NewGate().Wait(ctx, 1); !errors.Is(err, context.Canceled) {
			t.Errorf("Wait = %v", err)
		}
	})
}

// TestFaults checks how an answer breaks, on HTTP/1.1 and on HTTP/2, and
// what the log says of it.
func TestFaults(t *testing.T) {
	ca, err := pki.NewCA(pki.CAOptions{})
	if err != nil {
		t.Fatal(err)
	}
	leaf, err := ca.Server("127.0.0.1")
	if err != nil {
		t.Fatal(err)
	}
	secure := func(c *Config) {
		if c.TLS, err = leaf.ServerTLS(nil); err != nil {
			t.Fatal(err)
		}
	}
	clients := map[string]*http.Client{}
	for _, name := range []string{"HTTP/1.1", "HTTP/2.0"} {
		p := new(http.Protocols)
		p.SetHTTP1(name == "HTTP/1.1")
		p.SetHTTP2(name == "HTTP/2.0")
		config, err := pki.ClientTLS(ca, nil)
		if err != nil {
			t.Fatal(err)
		}
		transport := &http.Transport{TLSClientConfig: config, Protocols: p}
		t.Cleanup(transport.CloseIdleConnections)
		clients[name] = &http.Client{Transport: transport}
	}
	for _, tc := range []struct {
		name, api string
		fault     Fault
		last, no  string
		broken    bool // the body ends in an error of the transport
		outcome   Outcome
	}{
		{"cut before the usage", "openai chat stream", Fault{At: BeforeUsage(), Kind: Cut}, `"finish_reason":"stop"`, "completion_tokens", true, Faulted},
		{"end before the usage", "openai chat stream", Fault{At: BeforeUsage(), Kind: Quit}, `"finish_reason":"stop"`, "completion_tokens", false, Faulted},
		{"cut after the first piece", "anthropic messages stream", Fault{At: AfterPiece(1), Kind: Cut}, `"text":"a"`, `"text":"b"`, true, Faulted},
		{"end before the first content", "bedrock converse stream", Fault{At: BeforeContent(), Kind: Quit}, "messageStart", `"text":"a"`, false, Faulted},
		{"report after the first piece", "anthropic messages stream", Fault{At: AfterPiece(1), Kind: Report}, `event: error` + "\n" + `data: {"type":"error","error":{"type":"overloaded_error"`, `"text":"b"`, false, Faulted},
		{"report before the first content", "bedrock converse stream", Fault{At: BeforeContent(), Kind: Report}, "modelStreamErrorException", `"text":"a"`, false, Faulted},
		{"cut halfway a document", "openai chat", Fault{At: BeforeEnd(), Kind: Cut}, `"object":"chat.completion"`, `"system_fingerprint"`, true, Faulted},
		{"end halfway a document", "openai chat", Fault{At: BeforeEnd(), Kind: Quit}, `"object":"chat.completion"`, `"system_fingerprint"`, false, Faulted},
		{"report without a stream", "anthropic messages", Fault{At: AfterPiece(1), Kind: Report}, `"type":"overloaded_error"`, `"text"`, false, Finished},
	} {
		for proto, client := range clients {
			t.Run(tc.name+"/"+proto, func(t *testing.T) {
				a := find(t, tc.api)
				s := start(t, a.dialect, secure)
				if !strings.HasPrefix(s.URL(), "https://") {
					t.Fatalf("URL %s", s.URL())
				}
				if err := s.Enqueue(Generate, Answer{Text: []string{"a", "b"}, Fault: &tc.fault}); err != nil {
					t.Fatal(err)
				}
				res := do(t, client, newCall(t.Context(), t, s, a.path, a.body))
				if (res.err != nil) != tc.broken {
					t.Errorf("the body ended with %v", res.err)
				}
				if !bytes.Contains(res.body, []byte(tc.last)) || bytes.Contains(res.body, []byte(tc.no)) {
					t.Errorf("the body has not %q, or has %q:\n%s", tc.last, tc.no, res.body)
				}
				if c := ended(t, s, 1)[0]; c.Outcome != tc.outcome || c.Proto != proto {
					t.Errorf("outcome %q over %s", c.Outcome, c.Proto)
				}
			})
		}
	}
	for proto, client := range clients {
		t.Run("cut before the headers/"+proto, func(t *testing.T) {
			a := find(t, "openai chat stream")
			s := start(t, a.dialect, secure)
			if err := s.SetAnswer(Generate, Answer{Fault: &Fault{Kind: Cut}}); err != nil {
				t.Fatal(err)
			}
			res, err := client.Do(newCall(t.Context(), t, s, a.path, a.body))
			if err == nil {
				_ = res.Body.Close()
				t.Errorf("status %d", res.StatusCode)
			}
			if c := s.Calls()[0]; c.Status != 0 {
				t.Errorf("logged status %d", c.Status)
			}
		})
	}
}

// TestChunk checks that a body cut into slices of any size is the same body.
func TestChunk(t *testing.T) {
	for _, name := range []string{"openai chat stream", "gemini stream", "bedrock converse stream", "ollama"} {
		a := find(t, name)
		s := start(t, a.dialect, nil)
		want := ""
		for _, n := range []int{0, 1, 7, 4096} {
			if err := s.Enqueue(Generate, Answer{Text: []string{"a", "b"}, Chunk: n, UsageAt: UsageNever}); err != nil {
				t.Fatal(err)
			}
			body := text(t, http.Header{}, send(t, s, a.path, a.body).body)
			// IDs are numbered, so they differ from one answer to the next.
			body = strings.Map(func(r rune) rune {
				if r >= '0' && r <= '9' {
					return -1
				}
				return r
			}, body)
			if a.dialect == v1alpha1.AIDialectBedrock {
				continue // checksums follow the IDs; TestChunked covers its bytes
			}
			if want == "" {
				want = body
			}
			if body != want {
				t.Errorf("%s in slices of %d:\n%s\nwant:\n%s", name, n, body, want)
			}
		}
	}
}

// TestChunked checks how writes are cut around gates and faults.
func TestChunked(t *testing.T) {
	gate := NewGate()
	in := []step{{data: []byte("abc")}, {data: []byte("de")}, {gate: gate}, {data: []byte("f")}, {fault: Cut}}
	var got []string
	for _, x := range chunked(in, 2) {
		switch {
		case x.gate != nil:
			got = append(got, "gate")
		case x.fault != "":
			got = append(got, string(x.fault))
		default:
			got = append(got, string(x.data))
		}
	}
	if want := []string{"ab", "cd", "e", "gate", "f", "cut"}; !slices.Equal(got, want) {
		t.Errorf("steps %q, want %q", got, want)
	}
	if got := chunked(in, 0); len(got) != len(in) {
		t.Errorf("0 changes the steps: %d", len(got))
	}
}

// TestRaw checks a response given byte for byte.
func TestRaw(t *testing.T) {
	a := find(t, "openai chat stream")
	s := start(t, a.dialect, nil)
	gate := NewGate()
	if err := s.Enqueue(
		Generate,
		Answer{Raw: &Raw{Status: 201, Writes: [][]byte{[]byte("data: {\n"), []byte("no json")}}, Header: http.Header{"X-Extra": {"1"}}, Holds: []Hold{{AfterPiece(1), gate}}},
		Answer{Raw: &Raw{}, Header: http.Header{"Content-Type": {"text/html"}}},
	); err != nil {
		t.Fatal(err)
	}
	gate.Open()
	res := send(t, s, a.path, a.body)
	if res.status != 201 || string(res.body) != "data: {\nno json" || res.header.Get("X-Extra") != "1" || !strings.HasPrefix(res.header.Get("Content-Type"), "text/event-stream") {
		t.Errorf("%d %v %q", res.status, res.header, res.body)
	}
	if res = send(t, s, a.path, a.body); res.status != 200 || len(res.body) != 0 || res.header.Get("Content-Type") != "text/html" {
		t.Errorf("%d %v %q", res.status, res.header, res.body)
	}
}

// TestHeader checks that a test adds the fields a provider sends with an
// error, and sets them in place of the mock's.
func TestHeader(t *testing.T) {
	a := find(t, "anthropic messages")
	s := start(t, a.dialect, nil)
	reset := http.Header{"Retry-After": {"7"}, "anthropic-ratelimit-requests-reset": {"2026-01-01T00:00:07Z"}, "Request-Id": {"req_x"}}
	if err := s.Enqueue(Generate, Answer{Failure: RateLimited, Header: reset}); err != nil {
		t.Fatal(err)
	}
	res := send(t, s, a.path, a.body)
	for name, want := range map[string]string{"Retry-After": "7", "Anthropic-Ratelimit-Requests-Reset": "2026-01-01T00:00:07Z", "Request-Id": "req_x"} {
		if got := res.header.Values(name); !slices.Equal(got, []string{want}) {
			t.Errorf("%s: %q, want %q", name, got, want)
		}
	}
}

// TestScriptRefuses checks that an answer no API of the dialect can send is
// refused when it is scripted, and never sent.
func TestScriptRefuses(t *testing.T) {
	gate := NewGate()
	for _, tc := range []struct {
		name    string
		dialect v1alpha1.AIDialect
		op      Operation
		answer  Answer
		want    string
	}{
		{"thinking of anthropic to Chat Completions", v1alpha1.AIDialectOllama, Generate, Answer{Container: true}, "no Container"},
		{"a refusal of gemini", v1alpha1.AIDialectGemini, Generate, Answer{Refusal: []string{"no"}}, "no Refusal"},
		{"an audio of anthropic", v1alpha1.AIDialectAnthropic, Generate, Answer{Audio: []string{"a"}}, "no Audio"},
		{"tool use of a prompt apart from its input", v1alpha1.AIDialectGemini, Generate, Answer{ToolUsePrompt: 3, Usage: &ai.Usage{Input: 2}}, "ToolUsePrompt"},
		{"tool use of a prompt nobody counted", v1alpha1.AIDialectGemini, Generate, Answer{ToolUsePrompt: 3}, "ToolUsePrompt"},
		{"tool use of a prompt of openai", v1alpha1.AIDialectOpenAI, Generate, Answer{ToolUsePrompt: 1, Usage: &ai.Usage{Input: 2}}, "no ToolUsePrompt"},
		{"pings of openai", v1alpha1.AIDialectOpenAI, Generate, Answer{Preamble: 1}, "no Preamble"},
		{"a joined end of anthropic", v1alpha1.AIDialectAnthropic, Generate, Answer{Text: []string{"a"}, Join: true}, "no Join"},
		{"a joined end of nothing", v1alpha1.AIDialectGemini, Generate, Answer{Join: true}, "Join needs a piece"},
		{"a joined end before its usage", v1alpha1.AIDialectMistral, Generate, Answer{Text: []string{"a"}, Join: true, UsageAt: UsageAfter}, "Join needs a piece"},
		{"cache reads of nothing", v1alpha1.AIDialectGemini, Generate, Answer{Usage: &ai.Usage{CacheWrite: 1}}, "no Usage.CacheWrite"},
		{"web searches of bedrock", v1alpha1.AIDialectBedrock, Generate, Answer{Usage: &ai.Usage{WebSearches: 1}}, "no Usage.WebSearches"},
		{"reasoning beyond the output", v1alpha1.AIDialectOpenAI, Generate, Answer{Usage: &ai.Usage{Reasoning: 1}}, "reasoning tokens"},
		{"a negative count", v1alpha1.AIDialectOpenAI, Generate, Answer{Usage: &ai.Usage{Input: -1}}, "negative count"},
		{"web fetches of openai", v1alpha1.AIDialectOpenAI, Generate, Answer{Usage: &ai.Usage{WebFetches: 1}}, "no Usage.WebFetches"},
		{"a growing usage of mistral", v1alpha1.AIDialectMistral, Generate, Answer{UsageAt: UsageEvery}, `no UsageAt "every"`},
		{"an anthropic message without usage", v1alpha1.AIDialectAnthropic, Generate, Answer{UsageAt: UsageNever}, `no UsageAt "never"`},
		{"a guardrail of anthropic", v1alpha1.AIDialectAnthropic, Generate, Answer{Stop: StopGuardrail}, "no reason to stop"},
		{"content of a blocked prompt", v1alpha1.AIDialectGemini, Generate, Answer{Text: []string{"a"}, Stop: StopBlocked}, "without content"},
		{"arguments that are no object", v1alpha1.AIDialectGemini, Generate, Answer{ToolCalls: []ToolCall{{Name: "f", Arguments: []string{"[1]"}}}}, "not a JSON object"},
		{"a piece it has not", v1alpha1.AIDialectOpenAI, Generate, Answer{Text: []string{"a"}, Holds: []Hold{{AfterPiece(2), gate}}}, "after piece 2"},
		{"the content of nothing", v1alpha1.AIDialectAnthropic, Generate, Answer{Fault: &Fault{At: BeforeContent(), Kind: Cut}}, "before the first content event"},
		{"a hold without a gate", v1alpha1.AIDialectOpenAI, Generate, Answer{Holds: []Hold{{At: BeforeEnd()}}}, "no Gate"},
		{"an unknown fault", v1alpha1.AIDialectOpenAI, Generate, Answer{Fault: &Fault{Kind: "melt"}}, "unknown fault"},
		{"a failure of a cut", v1alpha1.AIDialectOpenAI, Generate, Answer{Fault: &Fault{Kind: Cut, Failure: Broken}}, "reports none"},
		{"a report before the headers", v1alpha1.AIDialectOpenAI, Generate, Answer{Fault: &Fault{Kind: Report}}, "before the headers"},
		{"an end before the headers", v1alpha1.AIDialectOpenAI, Generate, Answer{Fault: &Fault{Kind: Quit}}, "before the headers"},
		{"an exception bedrock has not", v1alpha1.AIDialectBedrock, Generate, Answer{Fault: &Fault{At: BeforeEnd(), Kind: Report, Failure: Forbidden}}, "no exception"},
		{"a report within a raw answer", v1alpha1.AIDialectOpenAI, Generate, Answer{Raw: &Raw{}, Fault: &Fault{At: BeforeEnd(), Kind: Report}}, "within a Raw"},
		{"a raw answer with a text", v1alpha1.AIDialectOpenAI, Generate, Answer{Raw: &Raw{}, Text: []string{"a"}}, "both Raw and Text"},
		{"a raw failure", v1alpha1.AIDialectOpenAI, Generate, Answer{Raw: &Raw{}, Failure: Broken}, "both Raw and Failure"},
		{"a status that is none", v1alpha1.AIDialectOpenAI, Generate, Answer{Raw: &Raw{Status: 99}}, "status 99"},
		{"a code of no failure", v1alpha1.AIDialectOpenAI, Generate, Answer{Code: "x"}, "without the Failure"},
		{"a negative preamble", v1alpha1.AIDialectAnthropic, Generate, Answer{Preamble: -1}, "negative Preamble"},
		{"a negative chunk", v1alpha1.AIDialectAnthropic, Generate, Answer{Chunk: -1}, "negative Chunk"},
		{"a text of an embedding", v1alpha1.AIDialectOpenAI, Embed, Answer{Text: []string{"a"}}, "belongs to a completion"},
		{"an embedding of anthropic", v1alpha1.AIDialectAnthropic, Embed, Answer{}, "no such operation"},
		{"a moderation of gemini", v1alpha1.AIDialectGemini, Moderate, Answer{}, "no such operation"},
		{"a count of ollama", v1alpha1.AIDialectOllama, CountTokens, Answer{}, "no such operation"},
		{"the models of bedrock", v1alpha1.AIDialectBedrock, ListModels, Answer{}, "no such operation"},
		{"an unknown operation", v1alpha1.AIDialectOpenAI, "dream", Answer{}, "no such operation"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := start(t, tc.dialect, nil)
			for how, err := range map[string]error{
				"Enqueue": s.Enqueue(tc.op, Answer{}, tc.answer), "SetAnswer": s.SetAnswer(tc.op, tc.answer),
			} {
				if err == nil || !strings.Contains(err.Error(), tc.want) {
					t.Errorf("%s = %v, want an error with %q", how, err, tc.want)
				}
			}
			if tc.op == Generate {
				if err := s.SetModel("m", tc.answer); err == nil {
					t.Error("SetModel took it")
				}
			}
			if len(s.script.queue[tc.op]) != 0 || len(s.script.set) != 0 || len(s.script.models) != 0 {
				t.Error("a refused answer was kept")
			}
		})
	}
	t.Run("an answer for the other API of the dialect", func(t *testing.T) {
		s := start(t, v1alpha1.AIDialectOpenAI, nil)
		if err := s.Enqueue(Generate, Answer{Container: true}); err != nil {
			t.Fatal(err) // Responses has it
		}
		a := find(t, "openai chat")
		res := send(t, s, a.path, a.body)
		if c := s.Calls()[0]; res.status != http.StatusInternalServerError || !strings.Contains(c.Problem, "Chat Completions of openai: the API has no Container") || len(c.Stored) != 0 {
			t.Errorf("status %d, problem %q, stored %q", res.status, c.Problem, c.Stored)
		}
	})
}

// TestScriptOrder checks which answer a call gets.
func TestScriptOrder(t *testing.T) {
	a := find(t, "openai chat")
	s := start(t, a.dialect, nil)
	one := Answer{Text: []string{"queued"}}
	if err := errors.Join(
		s.Enqueue(Generate, one),
		s.SetModel("m", Answer{Text: []string{"of the model"}}),
		s.SetAnswer(Generate, Answer{Text: []string{"of the operation"}}),
	); err != nil {
		t.Fatal(err)
	}
	one.Text[0] = "changed"
	for _, tc := range []struct{ model, want string }{
		{"m", "queued"}, {"m", "of the model"}, {"n", "of the operation"},
	} {
		body := strings.Replace(a.body, `"m"`, `"`+tc.model+`"`, 1)
		if res := send(t, s, a.path, body); !strings.Contains(string(res.body), `"content":"`+tc.want+`"`) {
			t.Errorf("the model %s gets %s, want %q", tc.model, res.body, tc.want)
		}
	}
}

// TestEmbeddings checks the vectors of each dialect that embeds.
func TestEmbeddings(t *testing.T) {
	type api struct {
		dialect    v1alpha1.AIDialect
		path       string
		body       string // of the texts one and two, or of one alone
		dimensions int
		read       func(t *testing.T, body []byte) (vectors [][]float64, tokens int64)
	}
	openAI := func(t *testing.T, body []byte) ([][]float64, int64) {
		t.Helper()
		var doc struct {
			Data []struct {
				Index     int
				Embedding []float64
			}
			Usage struct {
				Prompt int64 `json:"prompt_tokens"`
			}
		}
		if err := json.Unmarshal(body, &doc); err != nil {
			t.Fatal(err)
		}
		var out [][]float64
		for i, d := range doc.Data {
			if d.Index != i {
				t.Errorf("embedding %d has the index %d", i, d.Index)
			}
			out = append(out, d.Embedding)
		}
		return out, doc.Usage.Prompt
	}
	for name, a := range map[string]api{
		"openai":              {v1alpha1.AIDialectOpenAI, "/v1/embeddings", `{"model":"m","input":["one","two"],"dimensions":5}`, 5, openAI},
		"mistral":             {v1alpha1.AIDialectMistral, "/v1/embeddings", `{"model":"m","input":["one","two"],"output_dimension":5}`, 5, openAI},
		"ollama as openai":    {v1alpha1.AIDialectOllama, "/v1/embeddings", `{"model":"m","input":["one","two"]}`, DefaultDimensions, openAI},
		"openai, one text":    {v1alpha1.AIDialectOpenAI, "/v1/embeddings", `{"model":"m","input":"one"}`, DefaultDimensions, openAI},
		"gemini":              {v1alpha1.AIDialectGemini, "/v1beta/models/m:embedContent", `{"content":{"parts":[{"text":"one"}]},"outputDimensionality":3}`, 3, geminiVector},
		"gemini, by a config": {v1alpha1.AIDialectGemini, "/v1beta/models/m:embedContent", `{"content":{"parts":[{"text":"one"}]},"embedContentConfig":{"outputDimensionality":4}}`, 4, geminiVector},
		"ollama": {v1alpha1.AIDialectOllama, "/api/embed", `{"model":"m","input":["one","two"],"dimensions":5}`, 5, func(t *testing.T, body []byte) ([][]float64, int64) {
			t.Helper()
			var doc struct {
				Embeddings [][]float64
				Count      int64 `json:"prompt_eval_count"`
			}
			if err := json.Unmarshal(body, &doc); err != nil {
				t.Fatal(err)
			}
			return doc.Embeddings, doc.Count
		}},
	} {
		t.Run(name, func(t *testing.T) {
			s := start(t, a.dialect, nil)
			res := send(t, s, a.path, a.body)
			got, tokens := a.read(t, res.body)
			texts := []string{"one", "two"}
			if !strings.Contains(a.body, "two") {
				texts = texts[:1]
			}
			if len(got) != len(texts) || tokens != int64(len(texts)) {
				t.Fatalf("%d vectors and %d tokens of %d texts: %s", len(got), tokens, len(texts), res.body)
			}
			for i, v := range got {
				if !slices.Equal(v, vector(texts[i], a.dimensions)) {
					t.Errorf("the vector of %s is %v", texts[i], v)
				}
			}
			s.SetEmbedding("one", []float64{0.5, 0.25})
			if got, _ = a.read(t, send(t, s, a.path, a.body).body); !slices.Equal(got[0], []float64{0.5, 0.25}) {
				t.Errorf("the vector of the test is %v", got[0])
			}
			if err := s.Enqueue(Embed, Answer{Usage: &ai.Usage{Input: 77}}, Answer{Failure: Broken}); err != nil {
				t.Fatal(err)
			}
			if _, tokens = a.read(t, send(t, s, a.path, a.body).body); tokens != 77 {
				t.Errorf("%d tokens, want 77", tokens)
			}
			if res := send(t, s, a.path, a.body); res.status != http.StatusInternalServerError {
				t.Errorf("a failure has the status %d", res.status)
			}
		})
	}
	t.Run("a batch of gemini", func(t *testing.T) {
		const path = "/v1beta/models/m:batchEmbedContents"
		request := func(model, text, more string) string {
			return `{"model":"` + model + `","content":{"parts":[{"text":"` + text + `"}]}` + more + `}`
		}
		s := start(t, v1alpha1.AIDialectGemini, nil)
		res := send(t, s, path, `{"requests":[`+request("models/m", "one", `,"outputDimensionality":3`)+`,`+request("models/m", "two", `,"outputDimensionality":3`)+`]}`)
		var doc struct{ Embeddings []struct{ Values []float64 } }
		if err := json.Unmarshal(res.body, &doc); err != nil {
			t.Fatal(err)
		}
		if len(doc.Embeddings) != 2 || !slices.Equal(doc.Embeddings[0].Values, vector("one", 3)) || !slices.Equal(doc.Embeddings[1].Values, vector("two", 3)) {
			t.Errorf("the answer is %s, want the vectors of both texts", res.body)
		}
		if strings.Contains(string(res.body), "usageMetadata") {
			t.Errorf("the answer %s has a usage, which the API does not document", res.body)
		}
		for name, body := range map[string]string{
			"nothing to embed": `{"requests":[]}`,
			"another model":    `{"requests":[` + request("models/n", "one", "") + `]}`,
			"no model":         `{"requests":[{"content":{"parts":[{"text":"one"}]}}]}`,
			"no text":          `{"requests":[{"model":"models/m"}]}`,
			"two lengths":      `{"requests":[` + request("models/m", "one", "") + `,` + request("models/m", "two", `,"outputDimensionality":3`) + `]}`,
		} {
			if res := send(t, s, path, body); res.status != http.StatusBadRequest {
				t.Errorf("%s: status %d, want 400", name, res.status)
			}
		}
		if err := s.Enqueue(Embed, Answer{Usage: &ai.Usage{Input: 77}}); err != nil {
			t.Fatal(err)
		}
		if res := send(t, s, path, `{"requests":[`+request("models/m", "one", "")+`]}`); res.status != http.StatusInternalServerError {
			t.Errorf("a usage that the API has no place for is answered with %d", res.status)
		}
	})
	t.Run("in base64", func(t *testing.T) {
		s := start(t, v1alpha1.AIDialectOpenAI, nil)
		res := send(t, s, "/v1/embeddings", `{"model":"m","input":"one","dimensions":3,"encoding_format":"base64"}`)
		var doc struct{ Data []struct{ Embedding string } }
		if err := json.Unmarshal(res.body, &doc); err != nil {
			t.Fatal(err)
		}
		raw, err := base64.StdEncoding.DecodeString(doc.Data[0].Embedding)
		if err != nil || len(raw) != 12 {
			t.Fatalf("%d bytes, %v", len(raw), err)
		}
		for i, want := range vector("one", 3) {
			if got := math.Float32frombits(binary.LittleEndian.Uint32(raw[4*i:])); got != float32(want) {
				t.Errorf("value %d is %v, want %v", i, got, want)
			}
		}
	})
	t.Run("vectors", func(t *testing.T) {
		one, two := vector("one", 300), vector("two", 300)
		square, product := 0.0, 0.0
		for i := range one {
			square += one[i] * one[i]
			product += one[i] * two[i]
		}
		if math.Abs(square-1) > 1e-9 || math.Abs(product) > 0.5 {
			t.Errorf("length %v, similarity of two texts %v", square, product)
		}
	})
}

func geminiVector(t *testing.T, body []byte) ([][]float64, int64) {
	t.Helper()
	var doc struct {
		Embedding     struct{ Values []float64 }
		UsageMetadata struct{ PromptTokenCount int64 }
	}
	if err := json.Unmarshal(body, &doc); err != nil {
		t.Fatal(err)
	}
	return [][]float64{doc.Embedding.Values}, doc.UsageMetadata.PromptTokenCount
}

// TestModeration compares the answers of the moderation endpoints with
// golden files.
func TestModeration(t *testing.T) {
	for d, category := range map[v1alpha1.AIDialect]string{v1alpha1.AIDialectOpenAI: "violence", v1alpha1.AIDialectMistral: "violence_and_threats"} {
		t.Run(string(d), func(t *testing.T) {
			s := start(t, d, nil)
			if err := s.Flag("attack", category); err != nil {
				t.Fatal(err)
			}
			res := send(t, s, "/v1/moderations", `{"model":"m","input":["a calm text","an attack plan"]}`)
			golden(t, string(d)+" moderation", string(res.body))
			for _, bad := range [][]string{{"no such"}, {}} {
				if err := s.Flag("x", bad...); err == nil {
					t.Errorf("Flag took the categories %q", bad)
				}
			}
		})
	}
	t.Run("parts are one input", func(t *testing.T) {
		s := start(t, v1alpha1.AIDialectOpenAI, nil)
		if err := s.Flag("attack", "violence"); err != nil {
			t.Fatal(err)
		}
		res := send(t, s, "/v1/moderations", `{"input":[{"type":"text","text":"calm"},{"type":"text","text":"attack"}]}`)
		if strings.Count(string(res.body), `"flagged"`) != 1 || !strings.Contains(string(res.body), `"flagged":true`) || !strings.Contains(string(res.body), `"model":"omni-moderation-latest"`) {
			t.Errorf("%s", res.body)
		}
	})
}

// TestCounts checks the count endpoint of each dialect.
func TestCounts(t *testing.T) {
	invoke := base64.StdEncoding.EncodeToString([]byte(`{"messages":[{"role":"user","content":"four words in it"}]}`))
	for _, tc := range []struct {
		name       string
		dialect    v1alpha1.AIDialect
		path, body string
		want       string
	}{
		{"openai", v1alpha1.AIDialectOpenAI, "/v1/responses/input_tokens", `{"model":"m","input":"four words in it"}`, `{"object":"response.input_tokens","input_tokens":4}`},
		{"openai with instructions", v1alpha1.AIDialectOpenAI, "/v1/responses/input_tokens", `{"instructions":"be brief","input":[{"role":"user","content":[{"type":"input_text","text":"four words in it"}]}]}`, `{"object":"response.input_tokens","input_tokens":6}`},
		{"mistral", v1alpha1.AIDialectMistral, "/v1/responses/input_tokens", `{"model":"m","input":"four words in it"}`, `{"object":"response.input_tokens","input_tokens":4}`},
		{"anthropic", v1alpha1.AIDialectAnthropic, "/v1/messages/count_tokens", `{"model":"m","messages":[{"role":"user","content":"four words in it"}]}`, `{"input_tokens":4}`},
		{"gemini", v1alpha1.AIDialectGemini, "/v1beta/models/m:countTokens", `{"contents":[{"parts":[{"text":"four words in it"}]}]}`, `{"totalTokens":4,"promptTokensDetails":[{"modality":"TEXT","tokenCount":4}]}`},
		{"gemini of a whole request", v1alpha1.AIDialectGemini, "/v1beta/models/m:countTokens", `{"generateContentRequest":{"system_instruction":{"parts":[{"text":"be brief"}]},"contents":[{"parts":[{"text":"four words in it"}]}]}}`, `{"totalTokens":6,"promptTokensDetails":[{"modality":"TEXT","tokenCount":6}]}`},
		{"bedrock", v1alpha1.AIDialectBedrock, "/model/m/count-tokens", `{"input":{"converse":{"messages":[{"role":"user","content":[{"text":"four words in it"}]}]}}}`, `{"inputTokens":4}`},
		{"bedrock of an InvokeModel", v1alpha1.AIDialectBedrock, "/model/m/count-tokens", `{"input":{"invokeModel":{"body":"` + invoke + `"}}}`, `{"inputTokens":4}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := start(t, tc.dialect, nil)
			if res := send(t, s, tc.path, tc.body); string(res.body) != tc.want {
				t.Errorf("%s, want %s", res.body, tc.want)
			}
			if err := s.Enqueue(CountTokens, Answer{Usage: &ai.Usage{Input: 99}}); err != nil {
				t.Fatal(err)
			}
			if res := send(t, s, tc.path, tc.body); !strings.Contains(string(res.body), "99") {
				t.Errorf("%s, want 99", res.body)
			}
		})
	}
}

// TestModelLists compares the model lists with golden files.
func TestModelLists(t *testing.T) {
	for _, tc := range []struct {
		name    string
		dialect v1alpha1.AIDialect
		path    string
	}{
		{"openai models", v1alpha1.AIDialectOpenAI, "/v1/models"},
		{"mistral models", v1alpha1.AIDialectMistral, "/v1/models"},
		{"anthropic models", v1alpha1.AIDialectAnthropic, "/v1/models"},
		{"gemini models", v1alpha1.AIDialectGemini, "/v1beta/models"},
		{"ollama models", v1alpha1.AIDialectOllama, "/api/tags"},
		{"ollama models as openai", v1alpha1.AIDialectOllama, "/v1/models"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := start(t, tc.dialect, func(c *Config) { c.Models = []string{"model-a", "model-b"} })
			golden(t, tc.name, string(send(t, s, tc.path, "").body))
			if c := s.Calls()[0]; c.Operation != ListModels {
				t.Errorf("operation %q", c.Operation)
			}
		})
	}
	t.Run("without models of the test", func(t *testing.T) {
		s := start(t, v1alpha1.AIDialectOpenAI, nil)
		if res := send(t, s, "/v1/models", ""); !strings.Contains(string(res.body), `"id":"mock-model"`) {
			t.Errorf("%s", res.body)
		}
	})
}

// TestConcurrentStreams mixes answers and faults across streams that run at
// the same time: each model gets its own.
func TestConcurrentStreams(t *testing.T) {
	s := start(t, v1alpha1.AIDialectAnthropic, nil)
	gate := NewGate()
	hold := []Hold{{BeforeContent(), gate}}
	models := map[string]Answer{
		"whole":     {Text: []string{"whole"}, Holds: hold},
		"growing":   {Text: []string{"growing"}, UsageAt: UsageEvery, Holds: hold},
		"no usage":  {Text: []string{"no usage"}, Fault: &Fault{At: BeforeUsage(), Kind: Quit}, Holds: hold},
		"broken":    {Text: []string{"broken"}, Fault: &Fault{At: AfterPiece(1), Kind: Report}, Holds: hold},
		"throttled": {Failure: RateLimited},
		"refused":   {Stop: StopRefused},
	}
	ends := map[string]string{
		"whole": "message_stop", "growing": "message_stop", "no usage": "content_block_stop", "broken": "overloaded_error",
		"throttled": "rate_limit_error", "refused": `"stop_reason":"refusal"`,
	}
	for m, a := range models {
		if err := s.SetModel(m, a); err != nil {
			t.Fatal(err)
		}
	}
	var wg sync.WaitGroup
	var mu sync.Mutex
	got := map[string]string{}
	for m := range models {
		r := newCall(t.Context(), t, s, "/v1/messages", `{"model":"`+m+`","max_tokens":1,"stream":true,"messages":[{"role":"user","content":"hi"}]}`)
		wg.Go(func() {
			res, err := http.DefaultClient.Do(r)
			if err != nil {
				t.Error(err)
				return
			}
			defer func() { _ = res.Body.Close() }()
			body, err := io.ReadAll(res.Body)
			if err != nil {
				t.Error(err)
			}
			mu.Lock()
			defer mu.Unlock()
			got[m] = string(body)
		})
	}
	if err := gate.Wait(t.Context(), 4); err != nil {
		t.Fatal(err)
	}
	gate.Open()
	wg.Wait()
	for m, end := range ends {
		if !strings.Contains(got[m], end) {
			t.Errorf("the model %s got\n%s", m, got[m])
		}
		for other := range models {
			if other != m && len(models[other].Text) > 0 && strings.Contains(got[m], `"text":"`+other+`"`) {
				t.Errorf("the model %s got the text of %s", m, other)
			}
		}
	}
	if err := s.WaitEnded(t.Context(), len(models)); err != nil {
		t.Fatal(err)
	}
	outcomes := map[Outcome]int{}
	for _, c := range s.Calls() {
		outcomes[c.Outcome]++
	}
	if outcomes[Finished] != 4 || outcomes[Faulted] != 2 {
		t.Errorf("outcomes %v", outcomes)
	}
}

// TestAbandoned checks that a client that leaves, and a Server that closes,
// end a held answer.
func TestAbandoned(t *testing.T) {
	a := find(t, "openai chat stream")
	held := func(t *testing.T) (*Server, *Gate, context.CancelFunc) {
		t.Helper()
		s := start(t, a.dialect, nil)
		gate := NewGate()
		if err := s.Enqueue(Generate, Answer{Text: []string{"a", "b"}, Holds: []Hold{{AfterPiece(1), gate}}}); err != nil {
			t.Fatal(err)
		}
		ctx, cancel := context.WithCancel(t.Context())
		res, err := http.DefaultClient.Do(newCall(ctx, t, s, a.path, a.body))
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { cancel(); _ = res.Body.Close() })
		if err := gate.Wait(t.Context(), 1); err != nil {
			t.Fatal(err)
		}
		return s, gate, cancel
	}
	t.Run("the client leaves", func(t *testing.T) {
		s, _, cancel := held(t)
		cancel()
		if c := ended(t, s, 1)[0]; c.Outcome != Abandoned {
			t.Errorf("outcome %q", c.Outcome)
		}
	})
	t.Run("the Server closes", func(t *testing.T) {
		s, _, _ := held(t)
		if err := s.Close(); err != nil {
			t.Fatal(err)
		}
		if c := s.Calls()[0]; c.Outcome != Abandoned {
			t.Errorf("outcome %q", c.Outcome)
		}
		if err := s.WaitCalls(t.Context(), 1); err != nil {
			t.Errorf("WaitCalls of a call it had = %v", err)
		}
		if err := s.WaitCalls(t.Context(), 2); !errors.Is(err, ErrClosed) {
			t.Errorf("WaitCalls after Close = %v", err)
		}
	})
	t.Run("the context of Start ends", func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		s, err := Start(ctx, Config{Dialect: v1alpha1.AIDialectOllama})
		if err != nil {
			t.Fatal(err)
		}
		cancel()
		if err := s.WaitEnded(t.Context(), 1); !errors.Is(err, ErrClosed) {
			t.Errorf("WaitEnded = %v", err)
		}
	})
	t.Run("a wait that a test gives up on", func(t *testing.T) {
		s := start(t, a.dialect, nil)
		ctx, cancel := context.WithTimeout(t.Context(), time.Nanosecond)
		defer cancel()
		if err := s.WaitCalls(ctx, 1); !errors.Is(err, context.DeadlineExceeded) {
			t.Errorf("WaitCalls = %v", err)
		}
	})
}

// TestLog checks what the log keeps of a call and what it drops.
func TestLog(t *testing.T) {
	s := start(t, v1alpha1.AIDialectOllama, func(c *Config) { c.LogSize, c.MaxLoggedBody = 2, 30 })
	for _, model := range []string{"a", "b", "c"} {
		send(t, s, "/api/chat", `{"model":"`+model+`","stream":false,"messages":[{"role":"user","content":"hi"}]}`)
	}
	calls := ended(t, s, 3)
	if len(calls) != 2 || calls[0].Model != "b" || calls[1].Model != "c" {
		t.Fatalf("%d calls: %+v", len(calls), calls)
	}
	if st := s.Stats(); st != (Stats{Received: 3, Ended: 3, LogEvicted: 1}) {
		t.Errorf("stats %+v", st)
	}
	c := calls[1]
	if string(c.Body) != `{"model":"c","stream":false,"m` || !c.BodyTruncated {
		t.Errorf("body %q, truncated %t", c.Body, c.BodyTruncated)
	}
	if c.Method != http.MethodPost || c.URI != "/api/chat" || c.Host != s.Addr() || c.Header.Get("Authorization") != "Bearer "+apiKey || c.Outcome != Finished || c.Status != 200 {
		t.Errorf("call %+v", c)
	}
	c.Header.Set("Authorization", "changed")
	if s.Calls()[1].Header.Get("Authorization") == "changed" {
		t.Error("a caller changes the log")
	}
	none := start(t, v1alpha1.AIDialectOllama, func(c *Config) { c.LogSize = -1 })
	send(t, none, "/api/tags", "")
	calls = ended(t, none, 1)
	if st := none.Stats(); len(calls) != 0 || st != (Stats{Received: 1, Ended: 1}) {
		t.Errorf("without a log: %d calls, stats %+v", len(calls), st)
	}
}
