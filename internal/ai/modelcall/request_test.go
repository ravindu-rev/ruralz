// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package modelcall_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"
	"weak"

	"github.com/ravindu-rev/ruralz/internal/ai"
	"github.com/ravindu-rev/ruralz/internal/ai/dialect"
	"github.com/ravindu-rev/ruralz/internal/ai/estimate"
	"github.com/ravindu-rev/ruralz/internal/ai/modelcall"
	"github.com/ravindu-rev/ruralz/internal/ai/modelcall/modelcalltest"
	"github.com/ravindu-rev/ruralz/internal/ai/usage"
	"github.com/ravindu-rev/ruralz/internal/errcode"
	"github.com/ravindu-rev/ruralz/internal/filter"
	"github.com/ravindu-rev/ruralz/internal/filter/filtertest"
	"github.com/ravindu-rev/ruralz/internal/jsonval"
	"github.com/ravindu-rev/ruralz/internal/problem"
	"github.com/ravindu-rev/ruralz/pkg/config/v1alpha1"
)

// mask gives every text that is no name other content: each secret in it becomes
// [X]. It returns the texts that it has read.
func mask(texts *modelcall.Texts) []string {
	var read []string
	for t := range texts.All() {
		read = append(read, string(t.Bytes()))
		if !t.Name {
			t.Set([]byte(strings.ReplaceAll(string(t.Bytes()), "secret", "[X]")))
		}
	}
	return read
}

// TestRequestTexts changes the texts of a request of every API: the next Policy
// and the attempt see the new body, in which every other byte is the client's.
func TestRequestTexts(t *testing.T) {
	for _, c := range []struct {
		name    string
		dialect v1alpha1.AIDialect
		path    string
		body    string
		read    []string
		want    string
	}{
		{
			"the façade", "", "",
			`{"model":"chat", "messages":[{"role":"system","content":"a secret"},{"role":"user","content":[{"type":"text","text":"caf\u00e9 secret"}]}], "x":1}`,
			[]string{"a secret", "café secret"},
			`{"model":"chat", "messages":[{"role":"system","content":"a [X]"},{"role":"user","content":[{"type":"text","text":"café [X]"}]}], "x":1}`,
		},
		{
			"arguments of a tool call", v1alpha1.AIDialectOpenAI, "",
			`{"model":"chat","messages":[{"role":"assistant","tool_calls":[{"id":"1","type":"function","function":{"name":"f","arguments":"{\"q\":\"secret\"}"}}]}]}`,
			[]string{"1", "f", `{"q":"secret"}`},
			`{"model":"chat","messages":[{"role":"assistant","tool_calls":[{"id":"1","type":"function","function":{"name":"f","arguments":"{\"q\":\"[X]\"}"}}]}]}`,
		},
		{
			"Messages", v1alpha1.AIDialectAnthropic, "",
			`{"model":"chat","max_tokens":5,"system":"secret","messages":[{"role":"user","content":"secret two"}]}`,
			[]string{"secret", "secret two"},
			`{"model":"chat","max_tokens":5,"system":"[X]","messages":[{"role":"user","content":"[X] two"}]}`,
		},
		{
			"generateContent", v1alpha1.AIDialectGemini, "",
			`{"contents":[{"role":"user","parts":[{"text":"secret"}]}]}`,
			[]string{"secret"},
			`{"contents":[{"role":"user","parts":[{"text":"[X]"}]}]}`,
		},
		{
			"generateContent, with a string of arguments in pieces", v1alpha1.AIDialectGemini, "",
			`{"contents":[{"role":"model","parts":[{"functionCall":{"name":"f","partialArgs":[{"jsonPath":"$.q","stringValue":"caf\u00e9 se","willContinue":true},{"jsonPath":"$.n","numberValue":5}],"willContinue":true}}]},` +
				`{"role":"model","parts":[{"functionCall":{"partialArgs":[{"jsonPath":"$.q","stringValue":"c","willContinue":true},{"jsonPath":"$.q","stringValue":"ret \"b\""},{"jsonPath":"$.r","stringValue":"sec"}]}},{"functionCall":{"partialArgs":[{"jsonPath":"$.r","stringValue":"ret"}]}}]}]}`,
			[]string{"f", "$.q", `café secret "b"`, "$.n", "5", "$.q", "$.q", "$.r", "sec", "$.r", "ret"},
			`{"contents":[{"role":"model","parts":[{"functionCall":{"name":"f","partialArgs":[{"jsonPath":"$.q","stringValue":"café [X","willContinue":true},{"jsonPath":"$.n","numberValue":5}],"willContinue":true}}]},` +
				`{"role":"model","parts":[{"functionCall":{"partialArgs":[{"jsonPath":"$.q","stringValue":"]","willContinue":true},{"jsonPath":"$.q","stringValue":" \"b\""},{"jsonPath":"$.r","stringValue":"sec"}]}},{"functionCall":{"partialArgs":[{"jsonPath":"$.r","stringValue":"ret"}]}}]}]}`,
		},
		{
			"Converse, with a document as the result of a tool", v1alpha1.AIDialectBedrock, "",
			`{"messages":[{"role":"user","content":[{"toolResult":{"toolUseId":"1","content":[{"json":{"k":"secret","n":5}}]}}]}]}`,
			[]string{"k", "secret", "n", "5", "1"},
			`{"messages":[{"role":"user","content":[{"toolResult":{"toolUseId":"1","content":[{"json":{"k":"[X]","n":5}}]}}]}]}`,
		},
		{
			"Ollama", v1alpha1.AIDialectOllama, "",
			`{"model":"chat","messages":[{"role":"user","content":"secret"}]}`,
			[]string{"secret"},
			`{"model":"chat","messages":[{"role":"user","content":"[X]"}]}`,
		},
		{
			"InvokeModel", v1alpha1.AIDialectBedrock, "/model/chat/invoke",
			`{"anthropic_version":"bedrock-2023-05-31","max_tokens":5,"system":"secret","messages":[{"role":"user","content":"secret two"}]}`,
			[]string{"secret", "secret two"},
			`{"anthropic_version":"bedrock-2023-05-31","max_tokens":5,"system":"[X]","messages":[{"role":"user","content":"[X] two"}]}`,
		},
	} {
		t.Run(c.name, func(t *testing.T) {
			x := modelcalltest.New(t, modelcalltest.Request{Dialect: c.dialect, Path: c.path, Body: c.body, Options: modelcall.Options{Budgeted: true}})
			r, err := x.Call.Request(t.Context(), x)
			if err != nil {
				t.Fatal(err)
			}
			texts := r.Texts()
			if got := mask(texts); !slices.Equal(got, c.read) {
				t.Errorf("the texts are %q, want %q", got, c.read)
			}
			if !texts.Changed() || x.Body(t) != c.body {
				t.Error("a change shows before Apply")
			}
			if err := texts.Apply(t.Context(), x); err != nil {
				t.Fatal(err)
			}
			if got := x.Body(t); got != c.want {
				t.Errorf("the body is %s\nwant %s", got, c.want)
			}

			next, err := x.Call.Request(t.Context(), x)
			if err != nil {
				t.Fatal(err)
			}
			again := next.Texts()
			if got := strings.Join(mask(again), " "); strings.Contains(got, "secret") || !strings.Contains(got, "[X]") || again.Changed() {
				t.Errorf("the next Policy reads %q", got)
			}
			if err := again.Apply(t.Context(), x); err != nil || x.Body(t) != c.want {
				t.Errorf("Apply without a change = %v, and the body %s", err, x.Body(t))
			}
			if same, err := x.Call.Request(t.Context(), x); err != nil || same != next {
				t.Error("a body that nobody has changed is decoded again")
			}
		})
	}
}

// TestRequestOfAPolicy: a Policy that puts a body of its own in the place of the
// client's is read like the client, and cannot make another request of it.
func TestRequestOfAPolicy(t *testing.T) {
	refused := errors.New("refused by the Route")
	for _, c := range []struct {
		name  string
		body  string
		check func(*dialect.Request) error
		field string
		err   error
	}{
		{"another text", `{"model":"chat","messages":[{"role":"user","content":"other"}]}`, nil, "", nil},
		{"another model, which is not looked at", `{"model":"other","messages":[{"role":"user","content":"other"}]}`, nil, "", nil},
		{"no JSON", `{"model":`, nil, "", errors.New("")},
		{"messages of another type", `{"model":"chat","messages":5}`, nil, "messages", errors.New("")},
		{"a stream where the client asked for none", `{"model":"chat","stream":true,"messages":[{"role":"user","content":"other"}]}`, nil, "stream", errors.New("")},
		{"what the Route does not allow", `{"model":"chat","messages":[{"role":"user","content":"other"}]}`, func(*dialect.Request) error { return refused }, "", refused},
	} {
		t.Run(c.name, func(t *testing.T) {
			m := two(t, nil)
			x := modelcalltest.New(t, modelcalltest.Request{Body: chat, Models: []*modelcall.Model{m}, Input: 5})
			first, err := x.Call.Request(t.Context(), x)
			if err != nil {
				t.Fatal(err)
			}
			if c.check != nil {
				in := dialect.Input{Method: http.MethodPost, Path: "/v1/chat/completions", Body: []byte(chat)}
				x.Call.Decode(modelcall.Decoded{In: in, Request: first.Decoded, Model: m, Candidates: m.Candidates, Input: 5, Estimated: true, Check: c.check})
				if err := x.Msg.SetBody(t.Context(), in.Body); err != nil {
					t.Fatal(err)
				}
			}
			body := []byte(c.body)
			if err := x.Msg.SetBody(t.Context(), body); err != nil {
				t.Fatal(err)
			}
			r, err := x.Call.Request(t.Context(), x)
			if (err != nil) != (c.err != nil) || c.err != nil && c.err.Error() != "" && !errors.Is(err, c.err) {
				t.Fatalf("Request = %v, want %v", err, c.err)
			}
			if err != nil {
				if refusal := (*dialect.Refusal)(nil); errors.As(err, &refusal) && refusal.Field != c.field {
					t.Errorf("the refusal names %q, want %q", refusal.Field, c.field)
				}
				if want := int64(cap(body)); x.Budget.Reserved != want {
					t.Errorf("%d bytes stay reserved after a refusal, want the %d of the body", x.Budget.Reserved, want)
				}
				return
			}
			if want := r.Decoded.Cost() + int64(cap(body)); r == first || x.Call.Model() != m || x.Budget.Reserved != want {
				t.Errorf("the request keeps %d bytes and names the AIModel %s, want %d and %s", x.Budget.Reserved, x.Call.Model().Name, want, m.Name)
			}
			if input, _ := x.Call.Input(); input != 5 {
				t.Errorf("E is %d after a change, want the 5 of the client's request", input)
			}
		})
	}
}

// TestAgain: the Forwarder reads the body of a Policy of the Upstream, which is that
// of one attempt, by the rules of the Route and in memory of the attempt.
func TestAgain(t *testing.T) {
	x := modelcalltest.New(t, modelcalltest.Request{Body: chat})
	first, err := x.Call.Request(t.Context(), x)
	if err != nil {
		t.Fatal(err)
	}
	held := x.Budget.Reserved
	var attempt filtertest.Budget
	r, err := x.Call.Again(&attempt, []byte(`{"model":"other","messages":[{"role":"user","content":"other"}]}`))
	if err != nil || string(r.Decoded.TextBytes(nil, r.Decoded.Texts[0])) != "other" || attempt.Reserved != r.Decoded.Cost() {
		t.Fatalf("Again = %v, and %d bytes are reserved for the attempt", err, attempt.Reserved)
	}
	if now, err := x.Call.Request(t.Context(), x); err != nil || now != first || x.Budget.Reserved != held {
		t.Errorf("the request of the Route is another one after it: %v, with %d bytes reserved, want %d", err, x.Budget.Reserved, held)
	}
	attempt = filtertest.Budget{}
	var refusal *dialect.Refusal
	if _, err := x.Call.Again(&attempt, []byte(strings.Replace(chat, "{", `{"stream":true,`, 1))); !errors.As(err, &refusal) || refusal.Field != "stream" {
		t.Errorf("Again for another kind of answer = %v, want a refusal of stream", err)
	}
	if attempt.Reserved != 0 {
		t.Errorf("%d bytes stay reserved after a refusal", attempt.Reserved)
	}
}

// TestForget: a step of a composition whose answer is over has no request any more, so
// that nothing holds the memory which it has given back. What it has used stays on its
// record.
func TestForget(t *testing.T) {
	x := modelcalltest.New(t, modelcalltest.Request{Body: chat})
	x.Call.Begin(x.Call.Candidates()[0], time.Unix(10, 0)).End(time.Unix(12, 0), modelcall.End{Settlement: usage.SettlementReported, Usage: ai.Usage{Input: 7, Output: 3}})
	before := x.Calls.Records()
	decoded := func() weak.Pointer[dialect.Request] {
		r, err := x.Call.Request(t.Context(), x)
		if err != nil {
			t.Fatal(err)
		}
		return weak.Make(r.Decoded)
	}()
	x.Call.Forget()
	if runtime.GC(); decoded.Value() != nil {
		t.Error("the call still holds the request")
	}
	if _, err := x.Call.Request(t.Context(), x); !errors.Is(err, filter.ErrNotAvailable) {
		t.Errorf("Request = %v, want filter.ErrNotAvailable", err)
	}
	if f, ok := x.Call.Format(); ok {
		t.Errorf("Format() = %+v, want none", f)
	}
	if got := x.Calls.Records(); len(got) != 1 || got[0].AIModel != before[0].AIModel || !slices.Equal(got[0].Attempts, before[0].Attempts) {
		t.Errorf("the records are %+v, want %+v", got, before)
	}
}

// TestCallFormat is how the client gets the answer, which nobody knows before the
// request is decoded.
func TestCallFormat(t *testing.T) {
	if f, ok := modelcalltest.Aggregate(map[string]modelcall.Share{"a": {}}, "a").Step("a").Format(); ok {
		t.Errorf("the format of a step that has not run is %+v", f)
	}
	for _, c := range []struct {
		name string
		r    modelcalltest.Request
		want dialect.Format
	}{
		{"the façade", modelcalltest.Request{Body: chat}, dialect.Format{Dialect: v1alpha1.AIDialectOpenAI, API: dialect.APIChat, Operation: dialect.OpGenerate}},
		{
			"a stream of Gemini",
			modelcalltest.Request{Dialect: v1alpha1.AIDialectGemini, Stream: true, Body: `{"contents":[{"parts":[{"text":"hi"}]}]}`},
			dialect.Format{Dialect: v1alpha1.AIDialectGemini, API: dialect.APIGemini, Operation: dialect.OpGenerate, Stream: true},
		},
	} {
		t.Run(c.name, func(t *testing.T) {
			if got, ok := modelcalltest.New(t, c.r).Call.Format(); !ok || got != c.want {
				t.Errorf("Format() = %+v, %v, want %+v", got, ok, c.want)
			}
		})
	}
}

// TestRequestTakesMemory: what a request and its changes take is reserved, and
// given back when it is not in use any more. A text with escape sequences takes a
// buffer to read, and so does one in pieces.
func TestRequestTakesMemory(t *testing.T) {
	t.Run("a text with escape sequences", func(t *testing.T) {
		checkRequestMemory(t, "", `{"model":"chat","messages":[{"role":"user","content":"a \"secret\""}]}`, int64(len(`"a \"secret\""`)))
	})
	t.Run("a text in parts", func(t *testing.T) {
		checkRequestMemory(
			t, "", `{"model":"chat","messages":[{"role":"user","content":[{"type":"text","text":"a sec"},{"type":"text","text":"ret"}]}]}`,
			int64(len(`"a sec""ret"`)),
		)
	})
	t.Run("a text in pieces", func(t *testing.T) {
		checkRequestMemory(
			t, v1alpha1.AIDialectGemini,
			`{"contents":[{"role":"model","parts":[{"functionCall":{"name":"f","partialArgs":[{"stringValue":"a sec"},{"stringValue":"ret"}]}}]}]}`,
			int64(len(`"a sec""ret"`)),
		)
	})
}

// checkRequestMemory checks what a request with the body, which has a secret, keeps
// beside its Cost to read its longest text.
func checkRequestMemory(t *testing.T, d v1alpha1.AIDialect, body string, longest int64) {
	x := modelcalltest.New(t, modelcalltest.Request{Dialect: d, Body: body})
	r, err := x.Call.Request(t.Context(), x)
	if err != nil {
		t.Fatal(err)
	}
	cost := r.Decoded.Cost()
	if buffer := jsonval.AllocSize(longest, false); x.Budget.Reserved != cost+buffer {
		t.Errorf("the request keeps %d bytes, want %d and the %d of its longest text", x.Budget.Reserved, cost, buffer)
	}
	held := x.Budget.Reserved
	for _, room := range []struct {
		name string
		left int64
	}{
		{"for the list of changes", 1}, {"for the new body", 1 << 10},
	} {
		x.Budget.Limit = held + room.left
		texts := r.Texts()
		if mask(texts); !texts.Changed() {
			t.Errorf("without room %s nothing has changed", room.name)
		}
		if err := texts.Apply(t.Context(), x); !errors.Is(err, filter.ErrBudget) || x.Body(t) != body {
			t.Errorf("Apply without room %s = %v, and the body %s, want filter.ErrBudget and the client's", room.name, err, x.Body(t))
		}
		if x.Budget.Reserved != held {
			t.Errorf("%d bytes are reserved after an Apply without room %s, want %d", x.Budget.Reserved, room.name, held)
		}
	}
	x.Budget.Limit = 0
	texts := r.Texts()
	mask(texts)
	if err := texts.Apply(t.Context(), x); err != nil {
		t.Fatal(err)
	}
	// The request goes with the body that it was read from.
	held = jsonval.AllocSize(int64(len(x.Body(t))), false)
	if x.Budget.Reserved != held {
		t.Errorf("%d bytes are reserved after an Apply, want the %d of the new body", x.Budget.Reserved, held)
	}
	x.Budget.Limit = held + 1
	if _, err := x.Call.Request(t.Context(), x); !errors.Is(err, filter.ErrBudget) || x.Budget.Reserved != held {
		t.Errorf("Request without room = %v, and %d bytes are reserved, want filter.ErrBudget and %d", err, x.Budget.Reserved, held)
	}
}

// TestRequestIsTooLarge: a body that takes more than the Node allows for one is
// refused like that of a client.
func TestRequestIsTooLarge(t *testing.T) {
	limits := modelcalltest.Limits()
	limits.RequestBody = 2 << 10
	x := modelcalltest.New(t, modelcalltest.Request{Body: chat, Options: modelcall.Options{Limits: limits}})
	large := []byte(`{"model":"chat","messages":[` + strings.Repeat(`{"role":"user","content":"a"},`, 60) + `{"role":"user","content":"a"}]}`)
	if err := x.Msg.SetBody(t.Context(), large); err != nil {
		t.Fatal(err)
	}
	_, err := x.Call.Request(t.Context(), x)
	if r, ok := x.Call.Refuse(err); !errors.Is(err, jsonval.ErrTooLarge) || !ok || r.Status != http.StatusRequestEntityTooLarge || r.Code != "RZ-RT-003" {
		t.Errorf("Request = %v, answered with %+v, want 413 RZ-RT-003", err, r)
	}
	if held := int64(cap(large)); x.Budget.Reserved != held {
		t.Errorf("%d bytes stay reserved, want the %d of the body", x.Budget.Reserved, held)
	}
}

// TestRequestOutsideOfItsPhases has nothing to give: no request in onResponse, for
// a step that has not run, and after a body that a Policy may not read.
func TestRequestOutsideOfItsPhases(t *testing.T) {
	x := modelcalltest.New(t, modelcalltest.Request{Body: chat})
	x.Answer("application/json", `{"choices":[]}`)
	if _, err := x.Call.Request(t.Context(), x); !errors.Is(err, filter.ErrNotAvailable) {
		t.Errorf("Request in onResponse = %v, want filter.ErrNotAvailable", err)
	}
	step := modelcalltest.Aggregate(map[string]modelcall.Share{"a": {}}, "a").Step("a")
	if _, err := step.Request(t.Context(), x); !errors.Is(err, filter.ErrNotAvailable) {
		t.Errorf("Request of a step = %v, want filter.ErrNotAvailable", err)
	}
	if a, err := step.Answer(t.Context(), x); a != nil || err != nil {
		t.Errorf("Answer of a step = %v, %v, want none", a, err)
	}
}

// TestTextFields names the texts, and says what each one is.
func TestTextFields(t *testing.T) {
	x := modelcalltest.New(t, modelcalltest.Request{Dialect: v1alpha1.AIDialectAnthropic, Body: `{"model":"chat","max_tokens":5,"messages":[
		{"role":"user","content":[{"type":"text","text":"one"}]},
		{"role":"assistant","content":[{"type":"tool_use","id":"1","name":"f","input":{"k":"v"}}]}]}`})
	r, err := x.Call.Request(t.Context(), x)
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	for text := range r.Texts().All() {
		got = append(got, fmt.Sprintf("%s=%s %s name=%v last=%v piece=%v", text.Field(0), text.Bytes(), text.Type, text.Name, text.Last, text.Piece))
	}
	want := []string{
		"messages[0].content[0].text=one text name=false last=true piece=false",
		"messages[1].content[0].id=1 tool_use name=false last=true piece=false",
		"messages[1].content[0].name=f tool_use name=true last=true piece=false",
		"messages[1].content[0].input.k=k tool_use name=true last=true piece=false",
		"messages[1].content[0].input.k=v tool_use name=false last=true piece=false",
	}
	if !slices.Equal(got, want) {
		t.Errorf("the texts are\n%s\nwant\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
}

// TestTextSigned: of all texts only the thinking of Anthropic Messages, which InvokeModel
// has as well, is one that its provider has signed and takes back empty: in a request, in
// an answer that is a document or a stream that the Node holds, and in every piece of a
// stream, the empty last one included.
func TestTextSigned(t *testing.T) {
	wantSigned := func(t *testing.T, what string, texts *modelcall.Texts, api dialect.API) (n int) {
		t.Helper()
		for text := range texts.All() {
			want := (api == dialect.APIMessages || api == dialect.APIInvoke) && text.Kind == dialect.KindReasoning
			if n++; text.Signed() != want {
				t.Errorf("%s: the %s %q is signed: %v, want %v", what, text.Kind, text.Bytes(), text.Signed(), want)
			}
		}
		return n
	}
	for _, c := range []struct {
		name          string
		dialect       v1alpha1.AIDialect
		path          string
		body, answers string
	}{
		{
			"Messages", v1alpha1.AIDialectAnthropic, "",
			`{"model":"chat","max_tokens":5,"messages":[{"role":"user","content":"a"},{"role":"assistant","content":[{"type":"thinking","thinking":"a","signature":"c2ln"},{"type":"text","text":"a"}]}]}`,
			`{"id":"m1","type":"message","role":"assistant","model":"m","content":[{"type":"thinking","thinking":"a","signature":"c2ln"},{"type":"text","text":"a"}],"stop_reason":"end_turn","usage":{"input_tokens":1,"output_tokens":2}}`,
		},
		{
			"Converse", v1alpha1.AIDialectBedrock, "",
			`{"messages":[{"role":"assistant","content":[{"reasoningContent":{"reasoningText":{"text":"a","signature":"c2ln"}}},{"text":"a"}]}]}`,
			`{"output":{"message":{"role":"assistant","content":[{"reasoningContent":{"reasoningText":{"text":"a","signature":"c2ln"}}},{"text":"a"}]}},"stopReason":"end_turn","usage":{"inputTokens":1,"outputTokens":2,"totalTokens":3}}`,
		},
		{
			"generateContent", v1alpha1.AIDialectGemini, "",
			`{"contents":[{"role":"model","parts":[{"text":"a","thought":true,"thoughtSignature":"c2ln"},{"text":"a"}]}]}`,
			`{"candidates":[{"content":{"role":"model","parts":[{"text":"a","thought":true,"thoughtSignature":"c2ln"},{"text":"a"}]},"finishReason":"STOP","index":0}],"modelVersion":"m"}`,
		},
		{
			"Mistral", v1alpha1.AIDialectMistral, "",
			`{"model":"chat","messages":[{"role":"assistant","content":[{"type":"thinking","thinking":[{"type":"text","text":"a"}],"signature":"c2ln"},{"type":"text","text":"a"}]}]}`,
			`{"id":"c1","object":"chat.completion","created":1,"model":"m","choices":[{"index":0,"message":{"role":"assistant","content":[{"type":"thinking","thinking":[{"type":"text","text":"a"}],"signature":"c2ln"},{"type":"text","text":"a"}]},"finish_reason":"stop"}]}`,
		},
		{
			"InvokeModel", v1alpha1.AIDialectBedrock, "/model/chat/invoke",
			`{"anthropic_version":"bedrock-2023-05-31","max_tokens":5,"messages":[{"role":"user","content":"a"},{"role":"assistant","content":[{"type":"thinking","thinking":"a","signature":"c2ln"},{"type":"text","text":"a"}]}]}`,
			`{"id":"m1","type":"message","role":"assistant","model":"m","content":[{"type":"thinking","thinking":"a","signature":"c2ln"},{"type":"text","text":"a"}],"stop_reason":"end_turn","usage":{"input_tokens":1,"output_tokens":2}}`,
		},
	} {
		x := modelcalltest.New(t, modelcalltest.Request{Dialect: c.dialect, Path: c.path, Body: c.body})
		r, err := x.Call.Request(t.Context(), x)
		if err != nil {
			t.Fatal(err)
		}
		if n := wantSigned(t, c.name+", a request", r.Texts(), x.Format().API); n < 2 {
			t.Errorf("%s: the request has %d texts, want two", c.name, n)
		}
		x.Answer("application/json", c.answers)
		a, err := x.Call.Answer(t.Context(), x)
		if err != nil {
			t.Fatal(err)
		}
		if n := wantSigned(t, c.name+", an answer", a.Texts(), x.Format().API); n < 2 {
			t.Errorf("%s: the answer has %d texts, want two", c.name, n)
		}
	}
	for _, s := range streams() {
		x := modelcalltest.New(t, s.request)
		x.Answer(s.contentType, s.body(t))
		a, err := x.Call.Answer(t.Context(), x)
		if err != nil {
			t.Fatal(err)
		}
		wantSigned(t, s.name+", held", a.Texts(), x.Format().API)

		x = modelcalltest.New(t, s.request)
		x.Stream(t.Context(), t, s.contentType, s.body(t), handler(func(_ context.Context, y filter.Exchange) filter.Result {
			c, err := modelcall.ChunkOf(y)
			if err != nil {
				t.Fatal(err)
			}
			wantSigned(t, s.name+", in pieces", c.Texts(), x.Format().API)
			return filter.Next()
		}))
	}
}

// TestTextInParts: a text that stands in several parts of a message reads as one text. It
// says which piece each part has and names the field of each byte, and it changes part by
// part: what nobody sets stays as the client has written it.
func TestTextInParts(t *testing.T) {
	part := func(text string) string { return `{"type":"text","text":"` + text + `"}` }
	body := func(parts ...string) string {
		return `{"model":"chat","messages":[{"role":"system","content":"alone"},{"role":"user","content":[` + strings.Join(parts, ",") + `]}]}`
	}
	x := modelcalltest.New(t, modelcalltest.Request{Body: body(part(`caf\u00e9 `), part(""), part(`t\u00e9a`), part("b"))})
	r, err := x.Call.Request(t.Context(), x)
	if err != nil {
		t.Fatal(err)
	}
	texts := r.Texts()
	var got []string
	for text := range texts.All() {
		got = append(got, fmt.Sprintf("%s, in parts %v", text.Bytes(), text.InParts()))
		if !text.InParts() {
			text.Set([]byte("one"))
			continue
		}
		for p := range text.Parts() {
			piece := string(text.Bytes()[p.From:p.To])
			got = append(got, fmt.Sprintf("%q", piece))
			if piece == "téa" {
				text.SetPart(p, []byte("two"))
			}
		}
		for n := range len(text.Bytes()) + 2 {
			got = append(got, fmt.Sprintf("%d %s", n, text.Field(n)))
		}
	}
	want := []string{"alone, in parts false", "café téab, in parts true", `"café "`, `""`, `"téa"`, `"b"`}
	for n := range len("café téab") + 2 {
		// The last part is the one of whatever is behind the end.
		at := 3
		switch {
		case n < len("café "):
			at = 0
		case n < len("café téa"):
			at = 2
		}
		want = append(want, fmt.Sprintf("%d messages[1].content[%d].text", n, at))
	}
	if !slices.Equal(got, want) {
		t.Errorf("the texts are\n%s\nwant\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
	if err := texts.Apply(t.Context(), x); err != nil {
		t.Fatal(err)
	}
	if want := strings.Replace(body(part(`caf\u00e9 `), part(""), part("two"), part("b")), "alone", "one", 1); x.Body(t) != want {
		t.Errorf("the body is %s\nwant %s", x.Body(t), want)
	}
}

// TestOnePartIsNotCopied: the text of a message with one part is read where it stands in
// the body, whatever stands beside that message.
func TestOnePartIsNotCopied(t *testing.T) {
	const one = `{"role":"user","content":[{"type":"text","text":"one"}]}`
	x := modelcalltest.New(t, modelcalltest.Request{Body: `{"model":"chat","messages":[` + one + `,` + one + `]}`})
	r, err := x.Call.Request(t.Context(), x)
	if err != nil {
		t.Fatal(err)
	}
	n := 0
	for text := range r.Texts().All() {
		if in := r.Decoded.Raw(r.Decoded.Texts[n].Span); text.InParts() || &text.Bytes()[0] != &in[1] {
			t.Errorf("the text %d is a copy", n)
		}
		n++
	}
	if held := r.Decoded.Cost(); n != 2 || x.Budget.Reserved != held {
		t.Errorf("%d texts take %d bytes, want 2 with the %d of the request", n, x.Budget.Reserved, held)
	}
}

// TestTextSet: the last content of a text counts, and one that is the old again is
// no change.
func TestTextSet(t *testing.T) {
	x := modelcalltest.New(t, modelcalltest.Request{Body: chat})
	r, err := x.Call.Request(t.Context(), x)
	if err != nil {
		t.Fatal(err)
	}
	texts := r.Texts()
	for range 2 {
		for text := range texts.All() {
			text.Set([]byte("one"))
			text.Set([]byte("two"))
			if string(text.Bytes()) != "hello" {
				t.Errorf("Bytes() = %q after Set, want what stands there", text.Bytes())
			}
		}
	}
	if err := texts.Apply(t.Context(), x); err != nil {
		t.Fatal(err)
	}
	if want := strings.Replace(chat, "hello", "two", 1); x.Body(t) != want {
		t.Errorf("the body is %s, want %s", x.Body(t), want)
	}
	if r, err = x.Call.Request(t.Context(), x); err != nil {
		t.Fatal(err)
	}
	texts = r.Texts()
	for text := range texts.All() {
		text.Set([]byte("other"))
		text.Set([]byte("two"))
	}
	if texts.Changed() {
		t.Error("the same content again is a change")
	}
}

// TestUninspected finds each class of input that no detector reads once, with the
// field that a refusal names.
func TestUninspected(t *testing.T) {
	for _, c := range []struct {
		name    string
		dialect v1alpha1.AIDialect
		body    string
		want    []string
	}{
		{"text alone", "", chat, nil},
		{
			"media, twice", "",
			`{"model":"chat","messages":[{"role":"user","content":[{"type":"image_url","image_url":{"url":"data:image/png;base64,AA=="}},{"type":"image_url","image_url":{"url":"data:image/png;base64,AA=="}}]}]}`,
			[]string{"inline-media messages[0].content[0].image_url.url"},
		},
		{
			"a reference, media and a server tool", v1alpha1.AIDialectAnthropic,
			`{"model":"chat","max_tokens":5,"messages":[{"role":"user","content":[
				{"type":"image","source":{"type":"url","url":"https://example.com/a.png"}},
				{"type":"image","source":{"type":"base64","media_type":"image/png","data":"AA=="}}]}],
				"tools":[{"type":"web_search_20250305","name":"web_search"},{"type":"web_fetch_20250910","name":"web_fetch"}]}`,
			[]string{"by-reference messages[0].content[0].source", "inline-media messages[0].content[1].source.data", "server-tools tools[0]"},
		},
		{"token IDs", v1alpha1.AIDialectOpenAI, `{"model":"chat","input":[[1,2,3]]}`, []string{"by-reference input[0]"}},
	} {
		t.Run(c.name, func(t *testing.T) {
			path := ""
			if strings.Contains(c.body, `"input"`) {
				path = "/v1/embeddings"
			}
			x := modelcalltest.New(t, modelcalltest.Request{Dialect: c.dialect, Path: path, Body: c.body})
			r, err := x.Call.Request(t.Context(), x)
			if err != nil {
				t.Fatal(err)
			}
			var got []string
			for u := range r.Uninspected() {
				got = append(got, string(u.Class)+" "+u.Field())
				res, ok := x.Call.Refuse(u.Refusal())
				if !ok || res.Status != http.StatusBadRequest || res.Code != "RZ-AI-002" || !strings.Contains(res.Detail, u.Field()) || !strings.Contains(res.Detail, string(u.Class)) {
					t.Errorf("the refusal is %+v", res)
				}
			}
			if !slices.Equal(got, c.want) {
				t.Errorf("Uninspected() = %q, want %q", got, c.want)
			}
			for range r.Uninspected() {
				break
			}
		})
	}
}

// TestRefuse is the answer to a request for each error about it.
func TestRefuse(t *testing.T) {
	for _, c := range []struct {
		name   string
		err    error
		status int
		code   string
		detail string
		field  string
	}{
		{"a refusal", dialect.Refuse("model", "is missing"), http.StatusBadRequest, "RZ-AI-002", "model is missing", "model"},
		{"a refusal inside of another error", fmt.Errorf("decode: %w", dialect.Refuse("model", "is missing")), http.StatusBadRequest, "RZ-AI-002", "model is missing", "model"},
		{"too many input tokens", estimate.ErrInput, http.StatusBadRequest, "RZ-AI-003", "", ""},
		{"input that nobody can count", estimate.ErrReference, http.StatusBadRequest, "RZ-AI-002", "", ""},
		{"a status that the registry does not give", &modelcall.StatusError{Status: http.StatusBadGateway, Err: errcode.Errorf("RZ-AI-014", "gone")}, http.StatusBadGateway, "RZ-AI-014", "", ""},
		{
			"a status with the field that it is about",
			&modelcall.StatusError{Status: http.StatusNotFound, Err: errcode.Errorf("RZ-AI-001", "no model"), Field: "model", Detail: "model names none of this Route"},
			http.StatusNotFound, "RZ-AI-001", "model names none of this Route", "model",
		},
		{"another error with a code", errcode.Errorf("RZ-AI-001", "no model"), http.StatusNotFound, "RZ-AI-001", "", ""},
		{"too large", fmt.Errorf("decode: %w", jsonval.ErrTooLarge), http.StatusRequestEntityTooLarge, "RZ-RT-003", "", ""},
		{"no room", filter.ErrBudget, 0, "", "", ""},
		{"another error", errors.New("broken"), 0, "", "", ""},
	} {
		t.Run(c.name, func(t *testing.T) {
			x := modelcalltest.New(t, modelcalltest.Request{Body: chat})
			r, ok := x.Call.Refuse(c.err)
			if ok != (c.status != 0) {
				t.Fatalf("Refuse = %+v, %v", r, ok)
			}
			if ok && (r.Status != c.status || r.Code != c.code || r.Detail != c.detail) {
				t.Errorf("Refuse = %d %s %q, want %d %s %q", r.Status, r.Code, r.Detail, c.status, c.code, c.detail)
			}
			var body struct {
				Error struct {
					Param *string `json:"param"`
				} `json:"error"`
			}
			if _, doc := x.Calls.Problem(problem.Problem{Title: "Refused"}); json.Unmarshal(doc, &body) != nil || body.Error.Param != nil && *body.Error.Param != c.field || body.Error.Param == nil && c.field != "" {
				t.Errorf("Problem after the refusal = %s, want the param %q", doc, c.field)
			}
		})
	}
}
