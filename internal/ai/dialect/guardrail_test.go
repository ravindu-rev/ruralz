// Copyright 2027 Revington
// SPDX-License-Identifier: Apache-2.0

package dialect

import (
	"fmt"
	"maps"
	"net/http"
	"slices"
	"strings"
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

// beside returns the JSON object body with more members at its end.
func beside(body, members string) string { return strings.TrimSuffix(body, "}") + members + "}" }

// guardedRequests returns one of each operation that generates, on both surfaces.
func guardedRequests() []guarded {
	const chat, responses = `{"model":"m","messages":[{"role":"user","content":"A"}]}`, `{"model":"m","input":"A"}`
	return []guarded{
		{"Chat Completions", chatPath, chat, false},
		{"Chat Completions, streamed", chatPath, beside(chat, asStream), false},
		{"Responses", responsesPath, responses, false},
		{"the façade", chatPath, chat, true},
		{"the façade, streamed", chatPath, beside(chat, asStream), true},
		{"the façade, Responses", responsesPath, responses, true},
		{"the façade, Responses, streamed", responsesPath, beside(responses, asStream), true},
	}
}

// guardedFacade returns those of guardedRequests that go to the façade.
func guardedFacade() []guarded {
	return slices.DeleteFunc(guardedRequests(), func(g guarded) bool { return !g.facade })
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

// converses returns the attempt at an account of dialect bedrock.
func converses() Attempt {
	return Attempt{Provider: &v1alpha1.AIProviderSpec{Dialect: v1alpha1.AIDialectBedrock}, Model: "m"}
}

// TestGuardrailOfAClient: a client of the API of OpenAI that names a guardrail of Bedrock in
// its header gets it from an account there that speaks the same API, on both surfaces. With
// any other candidate of that API, and with one of a dialect that has no such guardrail, the
// request is refused by the name of the field, so no answer comes without the guardrail. A
// native request is never translated, so dialect bedrock is one of those for it.
func TestGuardrailOfAClient(t *testing.T) {
	named := fields(sentGuardrail, "gr1", sentRelease, "DRAFT", sentTrace, "ENABLED")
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
			if !maps.EqualFunc(got, named, slices.Equal[[]string]) || len(call.InBody) > 0 {
				t.Errorf("Bedrock gets %v, and %v of it in the body, want %v", got, call.InBody, named)
			}
			refused := []*v1alpha1.AIProviderSpec{
				{Dialect: v1alpha1.AIDialectOpenAI},
				{Dialect: v1alpha1.AIDialectOpenAI, BaseURL: "https://api.example/openai"},
				{Dialect: v1alpha1.AIDialectOpenAI, BaseURL: "https://bedrock-mantle.eu-west-1.api.aws"},
			}
			without := []v1alpha1.AIDialect{v1alpha1.AIDialectAnthropic, v1alpha1.AIDialectGemini, v1alpha1.AIDialectMistral, v1alpha1.AIDialectOllama}
			if !g.facade {
				without = []v1alpha1.AIDialect{v1alpha1.AIDialectBedrock}
			}
			for _, d := range without {
				refused = append(refused, &v1alpha1.AIProviderSpec{Dialect: d, BaseURL: atBedrock().BaseURL})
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

// TestGuardrailOfAClientInConverse: the façade names the guardrail of the header where
// Converse and ConverseStream read it, with the word for the trace that these have, for a
// client of either API. Nothing of it stays in the header. A stream gets no
// streamProcessingMode, for which the header has no field.
func TestGuardrailOfAClientInConverse(t *testing.T) {
	for _, tc := range []struct {
		name string
		in   http.Header
		want string
	}{
		{"a version", fields(sentGuardrail, "gr1abc2def3g", sentRelease, "7"), `{"guardrailIdentifier":"gr1abc2def3g","guardrailVersion":"7"}`},
		{"the draft", fields(sentGuardrail, "gr1", sentRelease, "DRAFT"), `{"guardrailIdentifier":"gr1","guardrailVersion":"DRAFT"}`},
		{"a trace", fields(sentGuardrail, "gr1", sentRelease, "7", sentTrace, "ENABLED"), `{"guardrailIdentifier":"gr1","guardrailVersion":"7","trace":"enabled"}`},
		{"no trace", fields(sentGuardrail, "gr1", sentRelease, "7", sentTrace, "DISABLED"), `{"guardrailIdentifier":"gr1","guardrailVersion":"7","trace":"disabled"}`},
		{"the full trace", fields(sentGuardrail, "gr1", sentRelease, "7", sentTrace, "ENABLED_FULL"), `{"guardrailIdentifier":"gr1","guardrailVersion":"7","trace":"enabled_full"}`},
		{"an empty field for the trace", fields(sentGuardrail, "gr1", sentRelease, "7", sentTrace, ""), `{"guardrailIdentifier":"gr1","guardrailVersion":"7"}`},
	} {
		for _, g := range guardedFacade() {
			name := tc.name + ", " + g.name
			r, err := g.decode(tc.in)
			if err != nil {
				t.Fatalf("%s: %v", name, err)
			}
			call, err := r.Call(tc.in, converses())
			if err != nil {
				t.Errorf("%s: %v", name, err)
				continue
			}
			if want := `{"messages":[{"role":"user","content":[{"text":"A"}]}],"guardrailConfig":` + tc.want + `}`; string(call.Body) != want {
				t.Errorf("%s: the provider gets %s, want %s", name, call.Body, want)
			}
			if !slices.Equal(call.InBody, guardrailFields()) {
				t.Errorf("%s: the body has the fields %q, want %q", name, call.InBody, guardrailFields())
			}
			for field := range call.Header {
				if strings.HasPrefix(field, invokeHeader) {
					t.Errorf("%s: the provider gets %s: %q beside the body", name, field, call.Header[field])
				}
			}
			// It is a request of that API as any client may send one.
			if _, err = Decode(v1alpha1.AIDialectBedrock, Input{Method: call.Method, Path: call.Path, Body: call.Body}, Options{}); err != nil {
				t.Errorf("%s: %s: %v", name, call.Path, err)
			}
		}
	}
}

// TestTraceThatConverseDoesNotKnow: a word for the trace that Converse does not have is
// refused for dialect bedrock alone. An account that speaks the API of OpenAI gets it, and
// says itself what it makes of it.
func TestTraceThatConverseDoesNotKnow(t *testing.T) {
	for _, word := range []string{"enabled", "FULL", "ENABLED_FULLY", "true"} {
		in := fields(sentGuardrail, "gr1", sentRelease, "7", sentTrace, word)
		for _, g := range guardedFacade() {
			r, err := g.decode(in)
			if err != nil {
				t.Fatalf("%s, %s: %v", word, g.name, err)
			}
			_, err = r.Call(in, converses())
			checkRefusal(t, err, "header.x-amzn-bedrock-trace")
			call, err := r.Call(in, Attempt{Provider: atBedrock(), Model: "m"})
			if err != nil {
				t.Errorf("%s, %s: %v", word, g.name, err)
			} else if got := call.Header.Get(sentTrace); got != word {
				t.Errorf("%s, %s: the provider gets the trace %q", word, g.name, got)
			}
		}
	}
}

// TestGuardrailOfAPolicy: the body for Converse names the guardrail that the Policies of an
// attempt have left in the header, whatever the client has named: another one, also by the
// ARN that only an operator may choose, or none. One that lacks a half of its name, or whose
// trace Converse does not know, is refused, since the model would run without it.
func TestGuardrailOfAPolicy(t *testing.T) {
	const (
		arn    = "arn:aws:bedrock:eu-west-1:111122223333:guardrail/gr2"
		prefix = "header.x-amzn-bedrock-"
	)
	for _, tc := range []struct {
		name string
		left http.Header
		// want is the guardrail in the body, or "", and refused the field of a refusal.
		want, refused string
	}{
		{"another one", fields(sentGuardrail, "gr2", sentRelease, "DRAFT"), `{"guardrailIdentifier":"gr2","guardrailVersion":"DRAFT"}`, ""},
		{"one by its ARN", fields(sentGuardrail, arn, sentRelease, "2", sentTrace, "ENABLED"), `{"guardrailIdentifier":"` + arn + `","guardrailVersion":"2","trace":"enabled"}`, ""},
		{"none", nil, "", ""},
		{"a trace alone", fields(sentTrace, "ENABLED"), "", ""},
		{"empty fields", fields(sentGuardrail, "", sentRelease, "", sentTrace, "ENABLED"), "", ""},
		{"a text", fields(sentGuardrail, `gr"2`, sentRelease, "\xff"), `{"guardrailIdentifier":"gr\"2","guardrailVersion":"?"}`, ""},
		{"an ID alone", fields(sentGuardrail, "gr2"), "", "guardrailversion"},
		{"a version alone", fields(sentRelease, "2"), "", "guardrailidentifier"},
		{"a word for the trace that does not exist", fields(sentGuardrail, "gr2", sentRelease, "2", sentTrace, "ENABLED DISABLED"), "", "trace"},
	} {
		for client, in := range map[string]http.Header{"no guardrail": nil, "another guardrail": fields(sentGuardrail, "gr1", sentRelease, "7", sentTrace, "ENABLED_FULL")} {
			for _, g := range guardedFacade() {
				name := tc.name + " in the place of " + client + ", " + g.name
				r, err := g.decode(in)
				if err != nil {
					t.Fatalf("%s: %v", name, err)
				}
				a, left := converses(), GuardrailOf(tc.left)
				a.Guardrail = &left
				call, err := r.Call(in, a)
				if tc.refused != "" {
					checkRefusal(t, err, prefix+tc.refused)
					continue
				} else if err != nil {
					t.Errorf("%s: %v", name, err)
					continue
				}
				want := `{"messages":[{"role":"user","content":[{"text":"A"}]}]}`
				if tc.want != "" {
					want = beside(want, `,"guardrailConfig":`+tc.want)
				}
				if string(call.Body) != want {
					t.Errorf("%s: the provider gets %s, want %s", name, call.Body, want)
				}
			}
		}
	}
}

// TestNoGuardrailOfAClient: a request that names no guardrail goes to any provider, and the
// fields of one that says nothing do not go with it. They mean nothing to an operation that
// does not generate and to the API of another dialect.
func TestNoGuardrailOfAClient(t *testing.T) {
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
			candidates := []Attempt{{Provider: &v1alpha1.AIProviderSpec{Dialect: v1alpha1.AIDialectOpenAI}, Model: "m"}}
			if g.facade {
				candidates = append(candidates, converses())
			}
			for _, a := range candidates {
				call, err := r.Call(in, a)
				if err != nil {
					t.Errorf("%s, %s, %s: %v", name, g.name, a.Provider.Dialect, err)
					continue
				}
				for _, field := range guardrailFields() {
					if v, sent := call.Header[field]; sent {
						t.Errorf("%s, %s, %s: the provider gets %s: %q", name, g.name, a.Provider.Dialect, field, v)
					}
				}
				if strings.Contains(string(call.Body), "uardrail") {
					t.Errorf("%s, %s, %s: the provider gets %s", name, g.name, a.Provider.Dialect, call.Body)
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
		} else if v := call.Header.Values(sentGuardrail); len(v) > 0 || string(call.Body) != tc.body {
			t.Errorf("%s: the provider gets the guardrail %q and the body %s", tc.name, v, call.Body)
		}
	}
}

// TestGuardrailOfAClientRefuses: the fields of a guardrail obey the rules of InvokeModel, for
// any provider: no guardrail of another account, no text, and none of them twice. An ID goes
// with a version and a version with an ID, or Bedrock would run another guardrail than the
// client means, or none.
func TestGuardrailOfAClientRefuses(t *testing.T) {
	const prefix = "header.x-amzn-bedrock-"
	for _, tc := range []struct {
		name  string
		in    http.Header
		field string
	}{
		{"a guardrail of another account", fields(sentGuardrail, "arn:aws:bedrock:eu-west-1:111122223333:guardrail/abc", sentRelease, "1"), "guardrailidentifier"},
		{"two guardrails", fields(sentGuardrail, "a", sentGuardrail, "b", sentRelease, "1"), "guardrailidentifier"},
		{"one behind an empty field", fields(sentGuardrail, "", sentGuardrail, "b", sentRelease, "1"), "guardrailidentifier"},
		{"two versions", fields(sentGuardrail, "a", sentRelease, "1", sentRelease, "2"), "guardrailversion"},
		{"two traces", fields(sentGuardrail, "a", sentRelease, "1", sentTrace, "ENABLED", sentTrace, "DISABLED"), "trace"},
		{"a text for a version", fields(sentGuardrail, "a", sentRelease, "the last one"), "guardrailversion"},
		{"a version alone that is a text", fields(sentRelease, "the last one"), "guardrailversion"},
		{"a text for a trace", fields(sentGuardrail, "a", sentRelease, "1", sentTrace, "say it all"), "trace"},
		{"an ID without a version", fields(sentGuardrail, "a", sentTrace, "ENABLED"), "guardrailversion"},
		{"an ID with an empty version", fields(sentGuardrail, "a", sentRelease, ""), "guardrailversion"},
		{"a version without an ID", fields(sentRelease, "1", sentTrace, "ENABLED"), "guardrailidentifier"},
		{"a version with an empty ID", fields(sentGuardrail, "", sentRelease, "1"), "guardrailidentifier"},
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

// TestGuardrailSettingsInTheBody: the settings of a guardrail that the API of OpenAI at
// Bedrock has in its body are no field of OpenAI's, so the façade gives them to a candidate
// of that API alone.
func TestGuardrailSettingsInTheBody(t *testing.T) {
	const settings = `"amazon-bedrock-guardrailConfig":{"tagSuffix":"x"}`
	named := fields(sentGuardrail, "gr1", sentRelease, "7")
	for _, g := range guardedFacade() {
		g.body = beside(g.body, ","+settings)
		r, err := g.decode(named)
		if err != nil {
			t.Fatalf("%s: %v", g.name, err)
		}
		_, err = r.Call(named, converses())
		checkRefusal(t, err, "amazon-bedrock-guardrailConfig")
		call, err := r.Call(named, Attempt{Provider: atBedrock(), Model: "m"})
		if err != nil {
			t.Errorf("%s: %v", g.name, err)
		} else if !strings.Contains(string(call.Body), settings) {
			t.Errorf("%s: the provider gets %s", g.name, call.Body)
		}
	}
}

// TestGuardrailOfAClientAnswers: what the guardrail of a client has done comes back in the
// API of that client: the text that the guardrail has left, and the end that the API has for
// such an answer, in a document and in a stream. The trace quotes what the guardrail has
// taken out, and no part of it is in the answer.
func TestGuardrailOfAClientAnswers(t *testing.T) {
	const (
		sorry  = "Sorry, the shop cannot help with that."
		masked = "Ask {NAME} for the amber lamp."
	)
	for _, tc := range []struct {
		file, text string
		in, out    int
	}{
		{"bedrock-converse-guardrail.json", sorry, 0, 0},
		{"bedrock-converse-guardrail.events", sorry, 0, 0},
		{"bedrock-converse-masked.json", masked, 60, 14},
	} {
		all := answerFixtures()
		f := all[slices.IndexFunc(all, func(f answerFixture) bool { return f.file == tc.file })]
		for _, stream := range []bool{false, true} {
			if !stream && f.framing() != FramingNone {
				continue
			}
			for _, client := range askings(t, f.dialect, stream) {
				name := tc.file + ", " + client.name
				if stream {
					name += ", streamed"
				}
				events, tr := frameByFrame(t, client.format, f.framing(), f.body(t), client.o)
				if client.format.client == APIResponses {
					checkResponse(t, name, events, "incomplete: content_filter", `message "`+tc.text+`" (incomplete)`,
						fmt.Sprintf("usage %d (0 read, 0 written) + %d (0 reasoning) = %d", tc.in, tc.out, tc.in+tc.out))
				} else {
					checkReply(t, name, events, reply{
						Head: "chatcmpl-node-1 1767225600 provider-model  ", Text: tc.text, Finish: "content_filter",
						Usage: fmt.Sprintf(`{"prompt_tokens":%d,"completion_tokens":%d,"total_tokens":%d,"prompt_tokens_details":{"cached_tokens":0,"cache_write_tokens":0},"completion_tokens_details":{"reasoning_tokens":0}}`, tc.in, tc.out, tc.in+tc.out),
					})
				}
				if o := tr.Outcome(); o.Stop != StopGuardrail || o.Refused() {
					t.Errorf("%s: the answer ends as %s, refused %v", name, o.Stop, o.Refused())
				}
				for _, e := range events {
					sent, err := e.Bytes()
					if err != nil {
						t.Fatal(err)
					}
					for _, quoted := range []string{"gr1abc2def3g", "amber alarms", "Ann", "uardrail", "INTERVENED"} {
						if strings.Contains(string(sent), quoted) {
							t.Errorf("%s: the client reads %q of the trace: %s", name, quoted, sent)
						}
					}
				}
			}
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
				fields(sentGuardrail, "a", sentRelease, "1"), fields(sentGuardrail, "b", sentRelease, "1"),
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
