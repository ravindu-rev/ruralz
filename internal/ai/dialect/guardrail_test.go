// Copyright 2027 Revington
// SPDX-License-Identifier: Apache-2.0

package dialect

import (
	"maps"
	"net/http"
	"slices"
	"testing"

	"github.com/ravindu-rev/ruralz/pkg/config/v1alpha1"
)

// fields returns a header with the names and values of pairs, in their order.
func fields(pairs ...string) http.Header {
	h := http.Header{}
	for i := 1; i < len(pairs); i += 2 {
		h.Add(pairs[i-1], pairs[i])
	}
	return h
}

// The fields that name a guardrail, as the documentation of Bedrock writes them.
const (
	sentGuardrail = "X-Amzn-Bedrock-GuardrailIdentifier"
	sentRelease   = "X-Amzn-Bedrock-GuardrailVersion"
	sentTrace     = "X-Amzn-Bedrock-Trace"
)

// guarded is a request in the API of OpenAI that may name a guardrail.
type guarded struct {
	name, path, body string
	facade           bool
}

// guardedRequests returns one of each operation that generates, on both surfaces.
func guardedRequests() []guarded {
	const chat, responses = `{"model":"m","messages":[{"role":"user","content":"A"}]}`, `{"model":"m","input":"A"}`
	return []guarded{
		{"Chat Completions", "/v1/chat/completions", chat, false},
		{"Chat Completions, streamed", "/v1/chat/completions", chat[:len(chat)-1] + `,"stream":true}`, false},
		{"Responses", "/v1/responses", responses, false},
		{"the façade", "/v1/chat/completions", chat, true},
		{"the façade, Responses", "/v1/responses", responses, true},
	}
}

// decode reads g with the header in.
func (g guarded) decode(in http.Header) (*Request, error) {
	input := Input{Method: http.MethodPost, Path: g.path, Header: in, Body: []byte(g.body)}
	if g.facade {
		return DecodeFacade(input, Options{})
	}
	return Decode(v1alpha1.AIDialectOpenAI, input, Options{})
}

// atBedrock returns an account of Amazon Bedrock that speaks the API of OpenAI.
func atBedrock() *v1alpha1.AIProviderSpec {
	return &v1alpha1.AIProviderSpec{Dialect: v1alpha1.AIDialectOpenAI, BaseURL: "https://bedrock-runtime.eu-west-1.amazonaws.com/openai"}
}

// TestGuardrailOfAClient: a client of the API of OpenAI that names a guardrail of Bedrock in
// its header gets it from an account there, on both surfaces. With any other candidate, and
// with one of another dialect, the request is refused by the name of the field, so no answer
// comes without the guardrail.
func TestGuardrailOfAClient(t *testing.T) {
	named := fields(sentGuardrail, "gr1", sentRelease, "DRAFT", sentTrace, "ENABLED")
	others := []*v1alpha1.AIProviderSpec{
		{Dialect: v1alpha1.AIDialectOpenAI},
		{Dialect: v1alpha1.AIDialectOpenAI, BaseURL: "https://api.example/openai"},
		{Dialect: v1alpha1.AIDialectOpenAI, BaseURL: "https://bedrock-mantle.eu-west-1.api.aws"},
	}
	for _, g := range guardedRequests() {
		t.Run(g.name, func(t *testing.T) {
			r, err := g.decode(named)
			if err != nil {
				t.Fatal(err)
			}
			call, err := r.Call(named, Attempt{Provider: atBedrock(), Model: "m"})
			if err != nil {
				t.Fatal(err)
			}
			got := maps.Clone(call.Header)
			maps.DeleteFunc(got, func(name string, _ []string) bool { return name == "Content-Type" })
			if !maps.EqualFunc(got, named, slices.Equal[[]string]) {
				t.Errorf("Bedrock gets %v, want %v", got, named)
			}
			refused := others
			if g.facade {
				for _, d := range []v1alpha1.AIDialect{
					v1alpha1.AIDialectAnthropic, v1alpha1.AIDialectBedrock, v1alpha1.AIDialectGemini, v1alpha1.AIDialectMistral, v1alpha1.AIDialectOllama,
				} {
					refused = append(refused, &v1alpha1.AIProviderSpec{Dialect: d, BaseURL: atBedrock().BaseURL})
				}
			}
			for _, to := range refused {
				limit := int64(10)
				if _, err := r.Call(named, Attempt{Provider: to, Model: "m", OutputCap: &limit}); err == nil {
					t.Errorf("%s at %q gets the request", to.Dialect, to.BaseURL)
				} else {
					checkRefusal(t, err, "header.x-amzn-bedrock-guardrailidentifier")
				}
			}
		})
	}
}

// TestNoGuardrailOfAClient: a request that names no guardrail goes to any provider, and the
// fields of one that says nothing do not go with it. They mean nothing to an operation that
// does not generate and to the API of another dialect.
func TestNoGuardrailOfAClient(t *testing.T) {
	to := &v1alpha1.AIProviderSpec{Dialect: v1alpha1.AIDialectOpenAI}
	for name, in := range map[string]http.Header{
		"nothing":          nil,
		"a trace of none":  fields(sentTrace, "ENABLED"),
		"an empty field":   fields(sentGuardrail, "", sentRelease, ""),
		"a field of SigV4": fields("X-Amzn-Trace-Id", "Root=1"),
	} {
		for _, g := range guardedRequests() {
			r, err := g.decode(in)
			if err != nil {
				t.Errorf("%s, %s: %v", name, g.name, err)
				continue
			}
			call, err := r.Call(in, Attempt{Provider: to, Model: "m"})
			if err != nil {
				t.Errorf("%s, %s: %v", name, g.name, err)
				continue
			}
			for _, field := range guardrailFields() {
				if v, sent := call.Header[field]; sent {
					t.Errorf("%s, %s: the provider gets %s: %q", name, g.name, field, v)
				}
			}
		}
	}
	named := fields(sentGuardrail, "arn:aws:bedrock:eu-west-1:111122223333:guardrail/abc", sentRelease, "1")
	for _, tc := range []struct {
		name       string
		dialect    v1alpha1.AIDialect
		path, body string
	}{
		{"embeddings", v1alpha1.AIDialectOpenAI, "/v1/embeddings", `{"model":"m","input":"A"}`},
		{"chat of mistral", v1alpha1.AIDialectMistral, "/v1/chat/completions", `{"model":"m","messages":[{"role":"user","content":"A"}]}`},
		{"Converse", v1alpha1.AIDialectBedrock, "/model/m/converse", `{"messages":[{"role":"user","content":[{"text":"A"}]}]}`},
	} {
		r, err := Decode(tc.dialect, Input{Method: http.MethodPost, Path: tc.path, Header: named, Body: []byte(tc.body)}, Options{})
		if err != nil {
			t.Errorf("%s: %v", tc.name, err)
			continue
		}
		call, err := r.Call(named, Attempt{Provider: &v1alpha1.AIProviderSpec{Dialect: tc.dialect}, Model: "m"})
		if err != nil {
			t.Errorf("%s: %v", tc.name, err)
		} else if v := call.Header.Values(sentGuardrail); len(v) > 0 {
			t.Errorf("%s: the provider gets the guardrail %q", tc.name, v)
		}
	}
}

// TestGuardrailOfAClientRefuses: the fields of a guardrail obey the rules of InvokeModel: no
// guardrail of another account, no text, and none of them twice.
func TestGuardrailOfAClientRefuses(t *testing.T) {
	const prefix = "header.x-amzn-bedrock-"
	for _, tc := range []struct {
		name  string
		in    http.Header
		field string
	}{
		{"a guardrail of another account", fields(sentGuardrail, "arn:aws:bedrock:eu-west-1:111122223333:guardrail/abc", sentRelease, "1"), "guardrailidentifier"},
		{"two guardrails", fields(sentGuardrail, "a", sentGuardrail, "b"), "guardrailidentifier"},
		{"one behind an empty field", fields(sentGuardrail, "", sentGuardrail, "b"), "guardrailidentifier"},
		{"a text for a version", fields(sentGuardrail, "a", sentRelease, "the last one"), "guardrailversion"},
		{"a version alone that is a text", fields(sentRelease, "the last one"), "guardrailversion"},
		{"a text for a trace", fields(sentGuardrail, "a", sentTrace, "say it all"), "trace"},
	} {
		for _, g := range guardedRequests() {
			_, err := g.decode(tc.in)
			if err == nil {
				t.Errorf("%s, %s: the request passes", tc.name, g.name)
				continue
			}
			checkRefusal(t, err, prefix+tc.field)
		}
	}
}

// TestGuardrailOfAClientInQuestion: a guardrail, its version and its trace part two requests
// for the Semantic Cache, and a trace that no guardrail goes with does not.
func TestGuardrailOfAClientInQuestion(t *testing.T) {
	for _, g := range guardedRequests() {
		t.Run(g.name, func(t *testing.T) {
			rest := func(in http.Header) [32]byte {
				r, err := g.decode(in)
				if err != nil {
					t.Fatal(err)
				}
				return question(t, r, in).Rest
			}
			plain := rest(nil)
			if rest(fields(sentTrace, "ENABLED")) != plain {
				t.Error("a trace of no guardrail parts two requests")
			}
			seen := map[[32]byte]string{plain: "no guardrail"}
			for _, in := range []http.Header{
				fields(sentGuardrail, "a"), fields(sentGuardrail, "b"), fields(sentGuardrail, "a", sentRelease, "1"),
				fields(sentGuardrail, "a", sentRelease, "2"), fields(sentGuardrail, "a", sentRelease, "1", sentTrace, "ENABLED"),
			} {
				got := rest(in)
				if other, ok := seen[got]; ok {
					t.Errorf("%v is as good as %s", in, other)
				}
				seen[got] = "another guardrail"
			}
		})
	}
}
