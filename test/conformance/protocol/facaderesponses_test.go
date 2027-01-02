// Copyright 2027 Revington
// SPDX-License-Identifier: Apache-2.0

//go:build integration

package protocol

import (
	"bytes"
	"encoding/json"
	"net/http"
	"strings"
	"testing"

	"github.com/ravindu-rev/ruralz/internal/ai"
	"github.com/ravindu-rev/ruralz/internal/testkit/aiclient"
	"github.com/ravindu-rev/ruralz/internal/testkit/mockai"
	"github.com/ravindu-rev/ruralz/pkg/config/v1alpha1"
)

// reasoningDoc is the document of the rules of what a model has thought, as a client of the
// Responses API gets it and gives it back.
const reasoningDoc = "docs/architecture/06-ai-llm-gateway.md#reasoning-in-responses"

// responsesRequest returns a request to the façade for an answer of the AIModel model in the
// Responses API, whose body has the members more.
func responsesRequest(model, more string, header ...[2]string) request {
	return request{
		Method: http.MethodPost, Target: "/v1/responses", Host: facadeName + modelsHost,
		Header: append([][2]string{{"Content-Type", "application/json"}}, header...),
		Body:   []byte(`{"model":"` + model + `","instructions":"Be brief.","input":"Say hello."` + more + `}`),
	}
}

// readResponse reads r, an answer of the Responses API in one document or as a stream of
// events, to its end, as a client of that API does. What a provider of another dialect than
// openai has said the Node puts into the words of this one, and it may not use any that
// OpenAI would not.
func readResponse(t testing.TB, d v1alpha1.AIDialect, r *response, stream bool) *aiclient.Reader {
	t.Helper()
	media := "application/json"
	if stream {
		media = eventStreamType
	}
	if r.Status != http.StatusOK || r.Broken != nil || r.WasReset || !strings.HasPrefix(r.Header.Get("Content-Type"), media) {
		t.Fatalf("response %v of the type %s, want a whole %s", r, r.Header.Get("Content-Type"), media)
	}
	c := &aiclient.Reader{}
	c.ReadAll(r.Body, stream)
	if d != v1alpha1.AIDialectOpenAI {
		c.Check(t, string(d))
	}
	if c.Final == nil {
		t.Fatalf("response %v, want an answer that comes to its end", r)
	}
	return c
}

// caseResponsesCalls checks that a client of the façade speaks the Responses API to a
// provider of any dialect, streamed and not. The provider gets the model that it knows, C
// and no more of the client than the request, in its own API, and the client always gets the
// usage.
func caseResponsesCalls(t *testing.T, n *dialectNode) {
	for _, d := range spoken() {
		for _, form := range []struct {
			name, more string
			stream     bool
		}{
			{"a document", `,"max_output_tokens":` + clientCap, false},
			{"a stream", `,"stream":true`, true},
		} {
			t.Run(string(d)+", "+form.name, func(t *testing.T) {
				eachProto(t, servedProtos(), func(t *testing.T, p proto) {
					n.enqueue(t, d, mockai.Generate, mockai.Answer{Text: []string{"Hello ", "from ", string(d)}, Usage: &ai.Usage{Input: 11, Output: 3}, Header: accountOnly()})
					r := n.do(t, p, responsesRequest(string(d), form.more, n.burden()...))
					got := readResponse(t, d, r, form.stream)
					if want := "Hello from " + string(d); got.Text() != want || got.Final["status"] != "completed" {
						t.Errorf("the client reads %v, want %q and the status completed", got.Final, want)
					}
					if used, _ := got.Final["usage"].(map[string]any); used["input_tokens"] != 11.0 || used["output_tokens"] != 3.0 || used["total_tokens"] != 14.0 {
						t.Errorf("the client reads the usage %v, want 11 and 3, 14 in all", used)
					}
					for name := range accountOnly() {
						if got := r.Header.Values(name); len(got) > 0 {
							t.Errorf("the client gets %s: %q, which is for the Node alone", name, got)
						}
					}
					c, endpoint := n.called(t, d), facadeEndpoint(d, form.stream)
					if d == v1alpha1.AIDialectOpenAI {
						endpoint = "POST /v1/responses"
					}
					if c.Endpoint != endpoint || c.Model != n.accounts[d].model || c.Stream != form.stream {
						t.Errorf("the provider gets %s for %q, a stream: %v, want %s for %q", c.Endpoint, c.Model, c.Stream, endpoint, n.accounts[d].model)
					}
					if got := capIn(t, d, c.Body); got != nodeCap {
						t.Errorf("the provider may write %s tokens, want %s, in %s", got, nodeCap, c.Body)
					}
					for _, said := range []string{"Be brief.", "Say hello."} {
						if !strings.Contains(string(c.Body), said) {
							t.Errorf("the provider reads %s, want %q in it", c.Body, said)
						}
					}
				})
			})
		}
	}
}

// caseResponsesBytes checks that a provider of openai gets the client's own bytes on the
// façade too, with nothing but the edits of the Node, and the client those of the answer.
func caseResponsesBytes(t *testing.T, n *dialectNode) {
	for _, c := range nativeCalls() {
		if !strings.HasSuffix(c.path, "/responses") {
			continue
		}
		t.Run(c.name, func(t *testing.T) {
			answer, want := n.recorded(t, c)
			eachProto(t, servedProtos(), func(t *testing.T, p proto) {
				n.enqueue(t, c.dialect, c.op, answer)
				ask := c.request(string(c.dialect), n.burden()...)
				ask.Host = facadeName + modelsHost
				if r := n.do(t, p, ask); r.Status != http.StatusOK || r.Broken != nil || r.WasReset || !bytes.Equal(r.Body, want) {
					t.Errorf("response %v, want %s", r, brief(want))
				}
				if got, sent := n.called(t, c.dialect).Body, written(c.body, n.accounts[c.dialect].model, c.sent); string(got) != sent {
					t.Errorf("the provider reads\n%s, want\n%s", got, sent)
				}
			})
		})
	}
}

// agentTurn is a request of an agent, and what the model answers it.
type agentTurn struct {
	// asks is what the user says before it, if anything.
	asks   string
	answer mockai.Answer
	// thought and text are what the client reads of the answer.
	thought, text string
}

// agentTurns returns the turns of an agent: a question, for which the model thinks and calls
// a function, its result, to which it thinks and answers, and one more question.
func agentTurns() []agentTurn {
	return []agentTurn{
		{
			asks: "What do I wear in Oslo?", thought: "I look it up.",
			answer: mockai.Answer{Thinking: []string{"I look ", "it up."}, ToolCalls: []mockai.ToolCall{{Name: "weather", Arguments: []string{`{"city":`, `"Oslo"}`}}}},
		},
		{
			thought: "It is cold there.", text: "Take a coat.",
			answer: mockai.Answer{Thinking: []string{"It is ", "cold there."}, Text: []string{"Take ", "a coat."}},
		},
		{asks: "Does it rain?", text: "No, it does not.", answer: mockai.Answer{Text: []string{"No, ", "it does not."}}},
	}
}

// caseResponsesAgent checks an agent that holds its conversation itself: with each request it
// sends all that was said, the items of the answers as it has read them. The provider of a
// model that has thought gets that back as it has signed it, and refuses anything else. A
// client whom a Policy knows has the IDs of an account of openai with a tag, and the account
// gets them without.
func caseResponsesAgent(t *testing.T, n *dialectNode) {
	const more = `,"include":["reasoning.encrypted_content"],"reasoning":{"summary":"auto"},` +
		`"tools":[{"type":"function","name":"weather","description":"The weather of a city","parameters":{"type":"object","properties":{"city":{"type":"string"}}}}]`
	for _, d := range spoken() {
		for _, who := range []string{"", "ann"} {
			for name, stream := range map[string]bool{"a document": false, "a stream": true} {
				if who != "" {
					name += " for a Consumer"
				}
				t.Run(string(d)+", "+name, func(t *testing.T) {
					eachProto(t, servedProtos(), func(t *testing.T, p proto) {
						var items []any
						var signed []string
						for i, turn := range agentTurns() {
							if turn.asks != "" {
								items = append(items, map[string]any{"role": "user", "content": turn.asks})
							}
							input, err := json.Marshal(items)
							if err != nil {
								t.Fatal(err)
							}
							ask := responsesRequest(string(d), more)
							if stream {
								ask = responsesRequest(string(d), more+`,"stream":true`)
							}
							ask.Body = bytes.Replace(ask.Body, []byte(`"Say hello."`), input, 1)
							if who != "" {
								ask.Host, ask.Header = facadeName+callersHost, append(ask.Header, [2]string{"X-Api-Key", n.keys[who]})
							}
							n.enqueue(t, d, mockai.Generate, turn.answer)
							got := readResponse(t, d, n.do(t, p, ask), stream)
							call := n.called(t, d)
							for _, s := range signed {
								if strings.Count(string(call.Body), `"`+s+`"`) != 1 {
									t.Errorf("turn %d: the provider gets %s, want what it has signed %q", i+1, call.Body, s)
								}
							}
							if strings.Contains(string(call.Body), "ruralz") || strings.Contains(string(call.Body), "~") {
								t.Errorf("turn %d: the provider gets %s, with something in it that the Node has made for the client", i+1, call.Body)
							}
							if call.Signed != "" {
								signed = append(signed, call.Signed)
							}
							thought := ""
							output := aiclient.List(got.Final, "output")
							for _, x := range output {
								item, _ := x.(map[string]any)
								thought += strings.Join(guardedPlace{"reasoning", "summary.*.text"}.in(item), "")
								if tagged := taggedID.MatchString(aiclient.String(item, "id")); tagged != (who != "" && d == v1alpha1.AIDialectOpenAI) {
									t.Errorf("turn %d: the client gets the item %v, whose ID has a tag: %v", i+1, item, tagged)
								}
								items = append(items, x)
								if item["type"] == "function_call" {
									items = append(items, map[string]any{"type": "function_call_output", "call_id": item["call_id"], "output": "Snow."})
								}
							}
							if thought != turn.thought || got.Text() != turn.text || got.Final["input_transformations"] != nil {
								t.Errorf("turn %d: the client reads %v, want the thought %q and the text %q", i+1, got.Final, turn.thought, turn.text)
							}
						}
						if signs := d != v1alpha1.AIDialectMistral && d != v1alpha1.AIDialectOllama; signs != (len(signed) == 2) || !signs && len(signed) > 0 {
							t.Errorf("the provider has signed %q, want both of its thoughts: %v", signed, signs)
						}
					})
				})
			}
		}
	}
}

// caseResponsesRefused checks what nobody but OpenAI can answer: what it has in store for a
// client, and the tools that it runs itself. In front of any other dialect the client learns
// which part of its request that is, in the error that its SDK reads, and no provider hears
// of it.
func caseResponsesRefused(t *testing.T, n *dialectNode) {
	for _, c := range []struct{ field, members string }{
		{"previous_response_id", `"input":"Go on.","previous_response_id":"resp_1"`},
		{"conversation", `"input":"Go on.","conversation":{"id":"conv_1"}`},
		{"prompt", `"input":"Go on.","prompt":{"id":"pmpt_1","version":"2"}`},
		{"input[1]", `"input":[{"role":"user","content":"Go on."},{"type":"item_reference","id":"msg_1"}]`},
		{"background", `"input":"Go on.","background":true`},
		{"truncation", `"input":"Go on.","truncation":"auto"`},
		{"tools[0]", `"input":"Go on.","tools":[{"type":"web_search"}]`},
		{"tools[1]", `"input":"Go on.","tools":[{"type":"function","name":"look_up"},{"type":"mcp","server_label":"docs","server_url":"https://mcp.example.com"}]`},
	} {
		for i, d := range spoken()[1:] {
			t.Run(string(d)+", "+c.field, func(t *testing.T) {
				ps, before := servedProtos(), n.count(d)
				ask := responsesRequest(string(d), "")
				ask.Body = []byte(`{"model":"` + string(d) + `",` + c.members + `}`)
				r := n.do(t, ps[i%len(ps)], ask)
				wantProblem(t, r, http.StatusBadRequest, "RZ-AI-002")
				if detail, _ := wantAPIError(t, responsesAPI, r.Body, http.StatusBadRequest, "RZ-AI-002", c.field)["detail"].(string); !strings.HasPrefix(detail, c.field+" ") {
					t.Errorf("the detail is %q, want one that names %s", detail, c.field)
				}
				if got := n.count(d) - before; got != 0 {
					t.Errorf("the provider has got %d calls", got)
				}
			})
		}
	}
}
