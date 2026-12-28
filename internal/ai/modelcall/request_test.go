// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package modelcall_test

import (
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"testing"

	"github.com/ravindu-rev/ruralz/internal/ai/dialect"
	"github.com/ravindu-rev/ruralz/internal/ai/estimate"
	"github.com/ravindu-rev/ruralz/internal/ai/modelcall"
	"github.com/ravindu-rev/ruralz/internal/ai/modelcall/modelcalltest"
	"github.com/ravindu-rev/ruralz/internal/errcode"
	"github.com/ravindu-rev/ruralz/internal/filter"
	"github.com/ravindu-rev/ruralz/internal/jsonval"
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
		body    string
		read    []string
		want    string
	}{
		{
			"the façade", "",
			`{"model":"chat", "messages":[{"role":"system","content":"a secret"},{"role":"user","content":[{"type":"text","text":"caf\u00e9 secret"}]}], "x":1}`,
			[]string{"a secret", "café secret"},
			`{"model":"chat", "messages":[{"role":"system","content":"a [X]"},{"role":"user","content":[{"type":"text","text":"café [X]"}]}], "x":1}`,
		},
		{
			"arguments of a tool call", v1alpha1.AIDialectOpenAI,
			`{"model":"chat","messages":[{"role":"assistant","tool_calls":[{"id":"1","type":"function","function":{"name":"f","arguments":"{\"q\":\"secret\"}"}}]}]}`,
			[]string{"1", "f", `{"q":"secret"}`},
			`{"model":"chat","messages":[{"role":"assistant","tool_calls":[{"id":"1","type":"function","function":{"name":"f","arguments":"{\"q\":\"[X]\"}"}}]}]}`,
		},
		{
			"Messages", v1alpha1.AIDialectAnthropic,
			`{"model":"chat","max_tokens":5,"system":"secret","messages":[{"role":"user","content":"secret two"}]}`,
			[]string{"secret", "secret two"},
			`{"model":"chat","max_tokens":5,"system":"[X]","messages":[{"role":"user","content":"[X] two"}]}`,
		},
		{
			"generateContent", v1alpha1.AIDialectGemini,
			`{"contents":[{"role":"user","parts":[{"text":"secret"}]}]}`,
			[]string{"secret"},
			`{"contents":[{"role":"user","parts":[{"text":"[X]"}]}]}`,
		},
		{
			"Converse, with a document as the result of a tool", v1alpha1.AIDialectBedrock,
			`{"messages":[{"role":"user","content":[{"toolResult":{"toolUseId":"1","content":[{"json":{"k":"secret","n":5}}]}}]}]}`,
			[]string{"k", "secret", "n", "5", "1"},
			`{"messages":[{"role":"user","content":[{"toolResult":{"toolUseId":"1","content":[{"json":{"k":"[X]","n":5}}]}}]}]}`,
		},
		{
			"Ollama", v1alpha1.AIDialectOllama,
			`{"model":"chat","messages":[{"role":"user","content":"secret"}]}`,
			[]string{"secret"},
			`{"model":"chat","messages":[{"role":"user","content":"[X]"}]}`,
		},
	} {
		t.Run(c.name, func(t *testing.T) {
			x := modelcalltest.New(t, modelcalltest.Request{Dialect: c.dialect, Body: c.body, Options: modelcall.Options{Budgeted: true}})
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

// TestRequestTakesMemory: what a request and its changes take is reserved, and
// given back when it is not in use any more.
func TestRequestTakesMemory(t *testing.T) {
	body := `{"model":"chat","messages":[{"role":"user","content":"a \"secret\""}]}`
	x := modelcalltest.New(t, modelcalltest.Request{Body: body})
	r, err := x.Call.Request(t.Context(), x)
	if err != nil {
		t.Fatal(err)
	}
	cost := r.Decoded.Cost()
	if escaped := jsonval.AllocSize(int64(len(`"a \"secret\""`)), false); x.Budget.Reserved != cost+escaped {
		t.Errorf("the request keeps %d bytes, want %d and the %d of its text with escape sequences", x.Budget.Reserved, cost, escaped)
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
		got = append(got, fmt.Sprintf("%s=%s %s name=%v last=%v piece=%v", text.Field(), text.Bytes(), text.Type, text.Name, text.Last, text.Piece))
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
	texts = r.Texts()
	for text := range texts.All() {
		text.Set([]byte("other"))
		text.Set([]byte("hello"))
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
	}{
		{"a refusal", dialect.Refuse("model", "is missing"), http.StatusBadRequest, "RZ-AI-002"},
		{"a refusal inside of another error", fmt.Errorf("decode: %w", dialect.Refuse("model", "is missing")), http.StatusBadRequest, "RZ-AI-002"},
		{"too many input tokens", estimate.ErrInput, http.StatusBadRequest, "RZ-AI-003"},
		{"input that nobody can count", estimate.ErrReference, http.StatusBadRequest, "RZ-AI-002"},
		{"a status that the registry does not give", &modelcall.StatusError{Status: http.StatusBadGateway, Err: errcode.Errorf("RZ-AI-014", "gone")}, http.StatusBadGateway, "RZ-AI-014"},
		{"another error with a code", errcode.Errorf("RZ-AI-001", "no model"), http.StatusNotFound, "RZ-AI-001"},
		{"too large", fmt.Errorf("decode: %w", jsonval.ErrTooLarge), http.StatusRequestEntityTooLarge, "RZ-RT-003"},
		{"no room", filter.ErrBudget, 0, ""},
		{"another error", errors.New("broken"), 0, ""},
	} {
		t.Run(c.name, func(t *testing.T) {
			x := modelcalltest.New(t, modelcalltest.Request{Body: chat})
			r, ok := x.Call.Refuse(c.err)
			if ok != (c.status != 0) {
				t.Fatalf("Refuse = %+v, %v", r, ok)
			}
			if ok && (r.Status != c.status || r.Code != c.code) {
				t.Errorf("Refuse = %d %s, want %d %s", r.Status, r.Code, c.status, c.code)
			}
		})
	}
}
