// Copyright 2027 Revington
// SPDX-License-Identifier: Apache-2.0

package guardrail

import (
	"fmt"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/ravindu-rev/ruralz/internal/ai/dialect"
	"github.com/ravindu-rev/ruralz/internal/ai/modelcall/modelcalltest"
	"github.com/ravindu-rev/ruralz/internal/phase"
	"github.com/ravindu-rev/ruralz/pkg/config/v1alpha1"
)

// responsesAPI returns the façade as a client of the Responses API calls it, where the
// provider has another API: the Node writes each answer itself.
func responsesAPI(native surface) surface {
	return surface{
		name: "the façade, Responses", path: native.path, ask: native.ask, fields: native.fields,
		answer: translated(false, `{"id":"m1","type":"message","role":"assistant","model":"m","content":[{"type":"thinking","thinking":"@","signature":"c2ln"},`+
			`{"type":"text","text":"@"},{"type":"tool_use","id":"t1","name":"f","input":{"q":"@"}}],"stop_reason":"tool_use","usage":{"input_tokens":1,"output_tokens":2}}`)[0],
		media: sse, calls: true,
		stream: func(text, args []string) []string { return translated(true, messagesStream(text, args)...) },
	}
}

// translated returns what the Node makes of an answer of Messages for a client of the
// Responses API that asks for the reasoning of the model: the payloads of the events that
// the provider's frames become, or the one document.
func translated(stream bool, frames ...string) []string {
	body, framing := `{"model":"chat","input":"hello","include":["reasoning.encrypted_content"],"reasoning":{"summary":"auto"}`, dialect.FramingNone
	if stream {
		body, framing = body+`,"stream":true`, dialect.FramingSSE
	}
	r, err := dialect.DecodeFacade(dialect.Input{Method: http.MethodPost, Path: "/v1/responses", Body: []byte(body + "}")}, dialect.Options{})
	if err != nil {
		panic(err)
	}
	call, err := r.Call(http.Header{}, dialect.Attempt{
		Provider: &v1alpha1.AIProviderSpec{Dialect: v1alpha1.AIDialectAnthropic}, Model: "m", Account: "acme", OutputCap: ptr(int64(1000)),
	})
	if err != nil {
		panic(err)
	}
	var out []string
	add := func(events []*dialect.Event, err error) {
		if err != nil {
			panic(err)
		}
		for _, e := range events {
			b, err := e.Bytes()
			if err != nil {
				panic(err)
			}
			payload := string(b)
			if stream {
				_, payload, _ = strings.Cut(strings.TrimSpace(payload), "\ndata: ")
			}
			out = append(out, payload)
		}
	}
	tr := dialect.NewTranslator(call.Format, framing, dialect.TranslatorOptions{ID: "resp_ruralz_0123456789abcdef", Created: time.Unix(1, 0), Echo: call.Echo})
	for _, f := range frames {
		if stream {
			f = "data: " + f + "\n\n"
		}
		add(tr.Read([]byte(f)))
	}
	add(tr.Close())
	return out
}

// repeating returns what the Node says with the payloads to a client whose request had the
// instructions: the answer repeats them wherever it is there as a whole.
func repeating(instructions string, payloads ...string) []string {
	out := make([]string, len(payloads))
	for i, p := range payloads {
		out[i] = strings.Replace(p, `"instructions":null,`, `"instructions":`+quote(instructions)+`,`, 1)
	}
	return out
}

// TestAnswerRepeatsTheRequest: an answer of the Responses API has the instructions, the
// functions and the metadata of its request in it, which no model has written. A detector
// that reads answers finds nothing there, as a system prompt may well name what the model is
// not to say, and a redaction leaves them as they are: in a document, in a stream, and in
// one that the Node holds
// (docs/architecture/06-ai-llm-gateway.md "Pattern and deny-list detectors").
func TestAnswerRepeatsTheRequest(t *testing.T) {
	const own = `"instructions":"Never say nightjar.","metadata":{"team":"nightjar"},`
	s := named("the façade, Responses")
	with := func(event string) string {
		return strings.Replace(repeating("Never say nightjar.", event)[0], `"metadata":{},`, `"metadata":{"team":"nightjar"},`, 1)
	}
	for _, c := range []struct{ name, text, want string }{
		{"an answer without a match", "a bird", "a bird"},
		{"an answer with one", "a nightjar b", "a " + mark + " b"},
	} {
		for _, action := range []v1alpha1.GuardrailAction{block, redact} {
			found := c.text != c.want
			blocked := found && action == block
			request := modelcalltest.Request{Path: s.path, Body: `{"model":"chat",` + own + `"input":"hello"}`}
			check := func(t *testing.T, ph phase.Phase, x *modelcalltest.Exchange, got, code, repeated string, times int) {
				t.Helper()
				if (code == CodeBlocked) != blocked || !blocked && (code != "" || strings.Count(got, `"text":"`+c.want+`"`) == 0) {
					t.Errorf("the client gets the code %q and %s, want %q", code, got, c.want)
				}
				if n := strings.Count(got, repeated); !blocked && n != times || strings.Contains(strings.ReplaceAll(got, repeated, ""), c.text) && found {
					t.Errorf("the client gets %s, want what it has asked with as it was, %d times", got, times)
				}
				var want []deed
				if found {
					want = decided(ph, action)
				}
				if did := decisions(x); !slices.Equal(did, want) {
					t.Errorf("the decisions are %v, want %v", did, want)
				}
			}
			t.Run(fmt.Sprintf("%s/%s/a document", c.name, action), func(t *testing.T) {
				x := modelcalltest.New(t, request)
				x.Answer("application/json", with(fill(s.answer, c.text)))
				code := ""
				if resp := respond(t.Context(), x, newPolicy(t, "guard", closed, detectors(action))); resp != nil {
					code = resp.Code
				}
				check(t, phase.OnResponse, x, x.Body(t), code, `"instructions":"Never say nightjar."`, 1)
			})
			var events []string
			for _, e := range s.stream([]string{c.text}, nil) {
				events = append(events, with(e))
			}
			request.Body = strings.Replace(request.Body, `"input"`, `"stream":true,"input"`, 1)
			t.Run(fmt.Sprintf("%s/%s/a stream", c.name, action), func(t *testing.T) {
				x := modelcalltest.New(t, request)
				f := flow(t.Context(), t, x, s, events, newPolicy(t, "guard", closed, detectors(action)))
				check(t, phase.OnChunk, x, strings.Join(f.sent, ""), f.code, `"metadata":{"team":"nightjar"}`, 3)
			})
			t.Run(fmt.Sprintf("%s/%s/a held stream", c.name, action), func(t *testing.T) {
				x := modelcalltest.New(t, request)
				x.Answer(s.media, s.frame(t, events))
				code := ""
				if resp := respond(t.Context(), x, newPolicy(t, "guard", closed, buffered(detectors(action)))); resp != nil {
					code = resp.Code
				}
				check(t, phase.OnResponse, x, x.Body(t), code, `"metadata":{"team":"nightjar"}`, 3)
			})
		}
	}
}

// TestAnswerReasoningOfTheFacade: what a client of the Responses API reads of the reasoning
// of a model is a text like any other, wherever the events say it again. What its provider
// has signed that with stays as it is, so the client can send the item back
// (docs/architecture/06-ai-llm-gateway.md "Signed reasoning").
func TestAnswerReasoningOfTheFacade(t *testing.T) {
	s := named("the façade, Responses")
	for _, c := range []struct {
		name   string
		pieces []string
		want   string
	}{
		{"without a match", []string{"a night", "ingale ", "sings"}, "a nightingale sings"},
		{"a match in one piece", []string{"a ", "nightjar ", "sings"}, "a " + mark + " sings"},
		{"a match over two pieces", []string{"a night", "jar ", "sings"}, "a " + mark + " sings"},
	} {
		events := translated(true, thinking(thoughts(c.pieces...), []string{"fine"}, nil)...)
		sealed := strings.Count(strings.Join(events, ""), "c2ln")
		if sealed != 2 {
			t.Fatalf("the events have the signature %d times, want it in the end of the item and in that of the answer: %s", sealed, events)
		}
		found := c.want != strings.Join(c.pieces, "")
		for _, action := range []v1alpha1.GuardrailAction{block, redact, flag} {
			check := func(t *testing.T, got, code string) {
				t.Helper()
				blocked := found && action == block
				if (code == CodeBlocked) != blocked {
					t.Fatalf("the code is %q, want a block: %v", code, blocked)
				}
				if blocked {
					return
				}
				want := c.want
				if action == flag {
					want = strings.Join(c.pieces, "")
				}
				read := s.read(t, dialect.Format{Dialect: v1alpha1.AIDialectOpenAI, API: dialect.APIResponses, Operation: dialect.OpGenerate, Stream: true}, got, true)
				if !slices.Equal(read.runs, []string{want, "fine"}) || strings.Count(got, `"text":"`+want+`"`) != 4 {
					t.Errorf("the client reads %q of %s, want %q and fine, and the first in the ends of the text, of its part, of its item and of the answer", read.runs, got, want)
				}
				if n := strings.Count(got, "c2ln"); n != sealed {
					t.Errorf("the client gets the signature %d times, want it as it was: %s", n, got)
				}
			}
			t.Run(c.name+"/"+string(action)+"/as it arrives", func(t *testing.T) {
				x := modelcalltest.New(t, s.streaming())
				f := flow(t.Context(), t, x, s, events, newPolicy(t, "guard", closed, detectors(action)))
				check(t, strings.Join(f.sent, ""), f.code)
			})
			t.Run(c.name+"/"+string(action)+"/held", func(t *testing.T) {
				x := modelcalltest.New(t, s.streaming())
				x.Answer(s.media, s.frame(t, events))
				code := ""
				if resp := respond(t.Context(), x, newPolicy(t, "guard", closed, buffered(detectors(action)))); resp != nil {
					code = resp.Code
				}
				check(t, x.Body(t), code)
			})
		}
	}
}
