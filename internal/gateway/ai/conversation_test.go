// Copyright 2027 Revington
// SPDX-License-Identifier: Apache-2.0

package ai

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"testing"

	"github.com/ravindu-rev/ruralz/internal/ai/modelcall"
	"github.com/ravindu-rev/ruralz/internal/filter"
	"github.com/ravindu-rev/ruralz/internal/testkit/aiclient"
	"github.com/ravindu-rev/ruralz/internal/testkit/mockai"
	"github.com/ravindu-rev/ruralz/pkg/config/v1alpha1"
)

// conversation is one that a client of the Responses API holds itself: with each request it
// sends all that was said, the items of the answers among it as it has read them.
type conversation struct {
	t     *testing.T
	items []any
}

// user has the user say text.
func (c *conversation) user(text string) {
	c.items = append(c.items, map[string]any{"type": "message", "role": "user", "content": text})
}

// model adds the items of answer, and for each call among them what the function returns.
func (c *conversation) model(answer map[string]any) {
	items := aiclient.List(answer, "output")
	c.items = append(c.items, items...)
	for _, x := range items {
		if item, _ := x.(map[string]any); item["type"] == "function_call" {
			c.items = append(c.items, map[string]any{"type": "function_call_output", "call_id": item["call_id"], "output": "Sunny."})
		}
	}
}

// asks returns the request of principal that goes on with the conversation, with more
// members.
func (c *conversation) asks(principal, more string) request {
	c.t.Helper()
	b, err := json.Marshal(c.items)
	if err != nil {
		c.t.Fatal(err)
	}
	q := asks(string(b), ","+more)
	q.principal = principal
	return q
}

// thoughts returns the items of answer that are reasoning.
func thoughts(answer map[string]any) (out []map[string]any) {
	for _, x := range aiclient.List(answer, "output") {
		if item, _ := x.(map[string]any); item["type"] == "reasoning" {
			out = append(out, item)
		}
	}
	return out
}

const (
	// weather is a function that the model can call, and recalls asks for its reasoning,
	// encrypted and as a summary.
	weather = `"tools":[{"type":"function","name":"weather","description":"The weather of a city.","parameters":{"type":"object","properties":{"city":{"type":"string"}}},"strict":false}]`
	recalls = `"include":["reasoning.encrypted_content"],"reasoning":{"summary":"auto"},` + weather
)

// wonders is an answer that calls the function weather behind some reasoning.
func wonders(thought string) mockai.Answer {
	return mockai.Answer{Thinking: []string{thought[:1], thought[1:]}, ToolCalls: []mockai.ToolCall{{Name: "weather", Arguments: []string{`{"city":`, `"Porto"}`}}}}
}

// account returns the name of the AIProvider of a test that is of dialect d. Its models have
// that in their names, and those of gemini from version 3 on refuse a call that comes back
// without the signature of its step.
func account(d v1alpha1.AIDialect) string {
	if d == v1alpha1.AIDialectGemini {
		return "gemini-3"
	}
	return string(d) + "-1"
}

// TestReasoningGoesBack: what a model has thought before it called a function, or said
// something, goes back to it in the next requests of a client that holds the conversation
// itself, with the signature that its provider has given it. The mock refuses what each
// provider documents that it refuses
// (docs/architecture/06-ai-llm-gateway.md "Reasoning in Responses").
func TestReasoningGoesBack(t *testing.T) {
	for _, d := range []v1alpha1.AIDialect{v1alpha1.AIDialectOpenAI, v1alpha1.AIDialectAnthropic, v1alpha1.AIDialectGemini, v1alpha1.AIDialectBedrock} {
		for _, stream := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s, streamed %v", d, stream), func(t *testing.T) {
				g, name, more := newRig(t), account(d), recalls
				g.provider(name, d)
				if stream {
					more += `,"stream":true`
				}
				g.enqueue(name, wonders("I look it up."), mockai.Answer{Thinking: []string{"It is sunny there."}, Text: []string{"Take ", "a hat."}})
				r := g.route(setup{options: Options{Isolated: true}, models: []*modelcall.Model{g.model("chat", capped(), name)}})
				c := &conversation{t: t}
				c.user("What do I wear in Porto?")
				for turn, want := range []struct{ thought, text string }{{"I look it up.", ""}, {"It is sunny there.", "Take a hat."}, {"", hello}} {
					s := g.send(r, c.asks("alice", more))
					call := g.call(name, turn)
					if s.status() != http.StatusOK || s.code() != "" || call.Problem != "" {
						t.Fatalf("turn %d is answered %d %s, for the provider says %q: %s", turn+1, s.status(), s.code(), call.Problem, call.Body)
					}
					for i := range turn {
						if signed := g.call(name, i).Signed; signed == "" || strings.Count(string(call.Body), `"`+signed+`"`) != 1 {
							t.Errorf("turn %d: the provider gets %s, want the reasoning of turn %d, signed %q", turn+1, call.Body, i+1, signed)
						}
					}
					if strings.Contains(string(call.Body), "ruralz") {
						t.Errorf("turn %d: the provider gets %s, with something in it that the Node has made for the client", turn+1, call.Body)
					}
					answer := readAnswer(t, s.got.String(), stream)
					thought := ""
					for _, item := range thoughts(answer.Final) {
						for _, part := range aiclient.List(item, "summary") {
							summary, _ := part.(map[string]any)
							thought += aiclient.String(summary, "text")
						}
					}
					if text := answer.Text(); thought != want.thought || text != want.text || answer.Final["input_transformations"] != nil {
						t.Errorf("turn %d: the client reads the thought %q and the text %q, want %q and %q: %v", turn+1, thought, text, want.thought, want.text, answer.Final)
					}
					c.model(answer.Final)
					if turn > 0 {
						c.user("And tomorrow?")
					}
				}
			})
		}
	}
}

// TestReasoningStaysWithItsMaker: the reasoning of one candidate is no use to another one,
// which would refuse the request for it. So behind a Provider Fallback the next candidate
// gets the conversation without it, and the first one gets its own back once it answers
// again, and nothing of what the other has thought meanwhile
// (docs/architecture/06-ai-llm-gateway.md "Reasoning in Responses").
func TestReasoningStaysWithItsMaker(t *testing.T) {
	signers := []v1alpha1.AIDialect{v1alpha1.AIDialectOpenAI, v1alpha1.AIDialectAnthropic, v1alpha1.AIDialectGemini, v1alpha1.AIDialectBedrock}
	for _, d := range signers {
		for _, other := range append(signers, v1alpha1.AIDialectMistral, v1alpha1.AIDialectOllama) {
			t.Run(string(d)+", then "+string(other), func(t *testing.T) {
				g, first, second := newRig(t), account(d), account(other)
				if second += "-other"; other == v1alpha1.AIDialectGemini {
					second = "gemini-3-other"
				}
				g.provider(first, d)
				g.provider(second, other)
				g.enqueue(first, wonders("I look it up."), mockai.Answer{Failure: mockai.Overloaded}, mockai.Answer{Text: []string{"Rain."}})
				g.enqueue(second, wonders("I had better ask again."))
				r := g.route(setup{options: Options{Isolated: true}, models: []*modelcall.Model{g.model("chat", capped(), first, second)}, spec: noRetry()})
				c := &conversation{t: t}
				c.user("How is the weather in Porto?")
				var answer map[string]any
				for turn, want := range [][]string{{first + " reported"}, {first + " failed", second + " reported"}, {first + " reported"}} {
					s := g.send(r, c.asks("alice", recalls))
					if got := s.attempts(); s.status() != http.StatusOK || !slices.Equal(got, want) {
						t.Fatalf("turn %d is answered %d %s after %v, want %v: %s", turn+1, s.status(), s.code(), got, want, s.got.String())
					}
					answer = readAnswer(t, s.got.String(), false).Final
					c.model(answer)
				}
				mine, theirs := g.call(first, 0).Signed, g.call(second, 0).Signed
				signs := other != v1alpha1.AIDialectMistral && other != v1alpha1.AIDialectOllama
				if mine == "" || (theirs != "") != signs || mine == theirs {
					t.Fatalf("the providers sign with %q and %q", mine, theirs)
				}
				for _, c := range []struct {
					what, body string
					want       bool
				}{
					{"the first candidate, asked again", string(g.call(first, 1).Body), true},
					{"the second candidate", string(g.call(second, 0).Body), false},
					{"the first candidate, as it answers again", string(g.call(first, 2).Body), true},
				} {
					if got := strings.Contains(c.body, mine); got != c.want || signs && strings.Contains(c.body, theirs) {
						t.Errorf("%s gets %s, want the reasoning of the first: %v, and none of the second", c.what, c.body, c.want)
					}
					for _, made := range []string{"ruralz", "better ask"} {
						if strings.Contains(c.body, made) {
							t.Errorf("%s gets %s, want nothing of %q in it", c.what, c.body, made)
						}
					}
				}
				// Where the Node writes the answer, it says what it has kept back.
				left := 0
				for _, x := range aiclient.List(answer, "input_transformations") {
					if o, _ := x.(map[string]any); o["reason"] == "model_mismatch" {
						left++
					}
				}
				if want := d != v1alpha1.AIDialectOpenAI && signs; (left == 1) != want || left > 1 {
					t.Errorf("the last answer names %d items of reasoning that the model does not get, want one: %v", left, want)
				}
			})
		}
	}
}

// TestReasoningOfAnotherConversation: Claude takes what it has thought only behind the same
// system prompt, functions and messages. Where the client changes one of them the request
// goes without the reasoning, and the answer says so, in the place of a refusal of the
// provider that the client could not explain. Gemini binds its signatures to nothing
// (docs/architecture/06-ai-llm-gateway.md "Reasoning in Responses").
func TestReasoningOfAnotherConversation(t *testing.T) {
	for _, d := range []v1alpha1.AIDialect{v1alpha1.AIDialectAnthropic, v1alpha1.AIDialectBedrock, v1alpha1.AIDialectGemini} {
		for _, tc := range []struct {
			name   string
			more   string
			change func(c *conversation)
			keeps  bool
		}{
			{"the same conversation", recalls + `,"instructions":"Be brief."`, nil, true},
			{"other instructions", recalls + `,"instructions":"Be kind."`, nil, false},
			{"another function", strings.Replace(recalls, `"The weather of a city."`, `"The weather of a town."`, 1) + `,"instructions":"Be brief."`, nil, false},
			{"another question", recalls + `,"instructions":"Be brief."`, func(c *conversation) {
				c.items[0] = map[string]any{"type": "message", "role": "user", "content": "And in Faro?"}
			}, false},
		} {
			t.Run(string(d)+", "+tc.name, func(t *testing.T) {
				g, name := newRig(t), account(d)
				g.provider(name, d)
				g.enqueue(name, wonders("I look it up."))
				r := g.route(setup{models: []*modelcall.Model{g.model("chat", capped(), name)}})
				c := &conversation{t: t}
				c.user("How is the weather in Porto?")
				s := g.send(r, c.asks("", recalls+`,"instructions":"Be brief."`))
				c.model(readAnswer(t, s.got.String(), false).Final)
				if tc.change != nil {
					tc.change(c)
				}
				s = g.send(r, c.asks("", tc.more))
				if s.status() != http.StatusOK {
					t.Fatalf("answered %d %s: %s", s.status(), s.code(), s.got.String())
				}
				keeps := tc.keeps || d == v1alpha1.AIDialectGemini
				if got := strings.Contains(string(g.call(name, 1).Body), g.call(name, 0).Signed); got != keeps {
					t.Errorf("the provider gets the reasoning: %v, want %v: %s", got, keeps, g.call(name, 1).Body)
				}
				var why []any
				for _, x := range aiclient.List(readAnswer(t, s.got.String(), false).Final, "input_transformations") {
					o, _ := x.(map[string]any)
					why = append(why, o["reason"])
				}
				if want := []any{"prefix_mismatch"}; keeps && len(why) != 0 || !keeps && !slices.Equal(why, want) {
					t.Errorf("the answer says that reasoning was kept back for %v, want that for %v: %v", why, want, !keeps)
				}
			})
		}
	}
}

// TestReasoningThatNobodyAsksFor: a client that asks for no reasoning gets none, neither
// what the model has thought nor what its provider has signed that with, and the answer goes
// back to the provider like that of a model that does not think
// (docs/architecture/06-ai-llm-gateway.md "Reasoning in Responses").
func TestReasoningThatNobodyAsksFor(t *testing.T) {
	for _, d := range dialects()[1:] {
		for _, stream := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s, streamed %v", d, stream), func(t *testing.T) {
				g, name, more := newRig(t), account(d), weather
				g.provider(name, d)
				if stream {
					more += `,"stream":true`
				}
				g.enqueue(name, wonders("I look it up."))
				r := g.route(setup{models: []*modelcall.Model{g.model("chat", capped(), name)}})
				c := &conversation{t: t}
				c.user("How is the weather in Porto?")
				s := g.send(r, c.asks("", more))
				answer := readAnswer(t, s.got.String(), stream).Final
				if got := s.got.String(); len(thoughts(answer)) != 0 || strings.Contains(got, "look it up") || strings.Contains(got, "ruralz1:") {
					t.Errorf("the client reads %s, want no reasoning in it", got)
				}
				c.model(answer)
				if s = g.send(r, c.asks("", more)); s.status() != http.StatusOK || g.call(name, 1).Problem != "" {
					t.Errorf("the next turn is answered %d %s, for the provider says %q", s.status(), s.code(), g.call(name, 1).Problem)
				}
			})
		}
	}
}

// TestReasoningBehindAPolicy: a Policy that words the answer anew leaves its reasoning as it
// is, and the client gives back what it has read. Behind a text that reads otherwise the
// provider would refuse what the model has thought, and without that the rest of the same
// message, so none of that message goes back
// (docs/architecture/06-ai-llm-gateway.md "Reasoning in Responses").
func TestReasoningBehindAPolicy(t *testing.T) {
	blocks := `{"type":"thinking","thinking":"First.","signature":"c2lnbmVkLTE="},{"type":"text","text":"Call 5550100."},` +
		`{"type":"thinking","thinking":"Then.","signature":"c2lnbmVkLTI="},{"type":"text","text":"Bye."}`
	for _, tc := range []struct {
		name, to string
		keeps    bool
	}{
		{"it changes nothing", "Call 5550100.", true},
		{"it takes a number out", "Call [PHONE].", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			g := newRig(t)
			m := g.provider("acme", v1alpha1.AIDialectAnthropic)
			m.Store("c2lnbmVkLTE=", "c2lnbmVkLTI=")
			g.enqueue("acme", raw(anthropicAnswer(blocks), "Content-Type", "application/json"))
			r := g.route(setup{options: Options{HoldDocuments: true}, models: []*modelcall.Model{g.model("chat", capped(), "acme")}})
			c := &conversation{t: t}
			c.user("How do I reach you?")
			q := c.asks("", recalls)
			q.hooks = &hooks{body: func(leg *filter.Leg) *filter.Response {
				rewrite(t, leg.Response, func(b []byte) []byte { return bytes.Replace(b, []byte("Call 5550100."), []byte(tc.to), 1) })
				return nil
			}}
			s := g.send(r, q)
			answer := readAnswer(t, s.got.String(), false)
			if text := answer.Text(); s.status() != http.StatusOK || text != tc.to+"Bye." || len(thoughts(answer.Final)) != 2 {
				t.Fatalf("answered %d %s: %s", s.status(), s.code(), s.got.String())
			}
			c.model(answer.Final)
			c.user("Thank you.")
			if s = g.send(r, c.asks("", recalls)); s.status() != http.StatusOK {
				t.Fatalf("the next turn is answered %d %s: %s", s.status(), s.code(), s.got.String())
			}
			body := string(g.call("acme", 1).Body)
			if first, second := strings.Contains(body, "c2lnbmVkLTE="), strings.Contains(body, "c2lnbmVkLTI="); first != tc.keeps || second != tc.keeps {
				t.Errorf("the provider gets its first thought: %v, and its second: %v, want both: %v: %s", first, second, tc.keeps, body)
			}
		})
	}
}

// TestItemsOfAConversation: the items that a client holds itself have in them all that they
// stand for, so the IDs that OpenAI has given them decide nothing about who can answer. On a
// Route with an auth-class Policy the client has them with tags, and each goes without the
// tag to the account that has given it to this caller. Any other account, and the same one
// for another caller or on a Node without a key, gets the item without its ID, and nothing of
// the reasoning that another account has encrypted. Without such a Policy the IDs pass as
// they are (docs/architecture/06-ai-llm-gateway.md "Shared provider accounts").
func TestItemsOfAConversation(t *testing.T) {
	const openai, anthropic = v1alpha1.AIDialectOpenAI, v1alpha1.AIDialectAnthropic
	for _, tc := range []struct {
		name string
		// open says that the Route has no auth-class Policy, and keyless that the Node has
		// lost its key by the second request, which caller sends.
		open, keyless bool
		caller        string
		// answers is who answers that, the first of the two candidates.
		answers string
		// ids says that it gets the IDs of the items, and reasons that it gets the reasoning.
		ids, reasons bool
	}{
		{name: "the account that has made them", caller: "alice", answers: "acme", ids: true, reasons: true},
		{name: "another account", caller: "alice", answers: "second"},
		{name: "an account of another API", caller: "alice", answers: "third"},
		{name: "another caller", caller: "bob", answers: "acme"},
		{name: "a caller without a name", caller: "", answers: "acme"},
		{name: "a Node without a key", caller: "alice", keyless: true, answers: "acme"},
		{name: "a Route that tells no callers apart", open: true, answers: "acme", ids: true, reasons: true},
	} {
		for _, stream := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s, streamed %v", tc.name, stream), func(t *testing.T) {
				g, more := newRig(t), recalls
				g.provider("acme", openai)
				g.provider("second", openai)
				g.provider("third", anthropic)
				if stream {
					more += `,"stream":true`
				}
				route := func(providers ...string) *Route {
					return g.route(setup{options: Options{Isolated: !tc.open}, models: []*modelcall.Model{g.model("chat", capped(), providers...)}})
				}
				who := "alice"
				if tc.open {
					who = ""
				}
				asks := func(r *Route, c *conversation, who string) *session {
					s := g.send(r, c.asks(who, more))
					if s.status() != http.StatusOK || s.code() != "" {
						t.Fatalf("answered %d %s after %v: %s", s.status(), s.code(), s.attempts(), s.got.String())
					}
					return s
				}
				answer := wonders("I look it up.")
				answer.Text = []string{"One moment."}
				g.enqueue("acme", answer)
				c := &conversation{t: t}
				c.user("How is the weather in Porto?")
				s := asks(route("acme"), c, who)
				c.model(readAnswer(t, s.got.String(), stream).Final)

				if tc.keyless {
					g.env.Keeper = nil
				}
				others := slices.DeleteFunc([]string{"acme", "second", "third"}, func(name string) bool { return name == tc.answers })
				s = asks(route(slices.Insert(others, 0, tc.answers)...), c, tc.caller)
				if got := s.attempts(); !slices.Equal(got, []string{tc.answers + " reported"}) {
					t.Errorf("the attempts are %v, want one of %s, which is asked first", got, tc.answers)
				}
				first := g.call("acme", 0)
				if len(first.Stored) != 4 || first.Signed == "" {
					t.Fatalf("the provider has stored %q and signed %q, want a response and three items", first.Stored, first.Signed)
				}
				calls := g.mocks[tc.answers].Calls()
				body := string(calls[len(calls)-1].Body)
				for _, id := range first.Stored[1:] {
					if got := strings.Contains(body, `"`+id+`"`); got != tc.ids {
						t.Errorf("the provider gets the ID %s: %v, want %v: %s", id, got, tc.ids, body)
					}
					if strings.Count(body, id) != map[bool]int{true: 1}[tc.ids] {
						t.Errorf("the provider gets %s, want %s in it without a tag or not at all", body, id)
					}
				}
				if got := strings.Contains(body, first.Signed); got != tc.reasons || !strings.Contains(body, "One moment.") || !strings.Contains(body, "Sunny.") {
					t.Errorf("the provider gets the reasoning: %v, want %v, and all that was said: %s", got, tc.reasons, body)
				}
			})
		}
	}
}
