// Copyright 2027 Revington
// SPDX-License-Identifier: Apache-2.0

package dialect

import (
	"bytes"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"testing"

	"github.com/ravindu-rev/ruralz/internal/jsonval"
	"github.com/ravindu-rev/ruralz/internal/testkit/aiclient"
	"github.com/ravindu-rev/ruralz/pkg/config/v1alpha1"
)

// thoughtOf returns a reasoning item with the encrypted content data.
func thoughtOf(data string) string {
	return `{"type":"reasoning","id":"rs_1","summary":[{"type":"summary_text","text":"Hm."}],"encrypted_content":"` + data + `"}`
}

// askedItems are the blocks of asked for the Responses API.
func askedItems() []blocks {
	const (
		said = `{"model":"m","input":[`
		call = `{"type":"function_call","id":"fc_1","call_id":"c","name":"f","arguments":"{\"a\":[1]}"}`
		done = `{"type":"function_call_output","call_id":"c","output":"x"}`
		ends = `],` + twoTools + `}`
	)
	// What every candidate of a dialect has made, for a conversation that it is not.
	gemini, claude := targetOf(v1alpha1.AIDialectGemini), targetOf(v1alpha1.AIDialectAnthropic)
	part := seal{kind: sealPart, maker: makerOf("", gemini.dialect, gemini.model)}
	red := seal{kind: sealRedacted, maker: makerOf("", claude.dialect, claude.model), trail: sealName([]byte("AAAAAAAA"))}
	return []blocks{
		{name: "items", path: responsesPath, before: said, block: userHi, after: `]}`},
		{name: "items of two speakers", path: responsesPath, before: said, block: userHi + `,` + itemText, after: `]}`},
		{name: "items of nothing", path: responsesPath, before: said + userHi + ",", block: `{"role":"user","content":[]}`, after: `]}`},
		{name: "items with instructions", path: responsesPath, before: said + userHi + ",", block: `{"role":"system","content":"Be kind."}`, after: `]}`},
		{name: "texts of an item", path: responsesPath, before: said + `{"role":"user","content":[`, block: `{"type":"input_text","text":"Hi","cache_control":{"type":"ephemeral"}}`, after: `]}]}`},
		{name: "images of an item", path: responsesPath, before: said + `{"role":"user","content":[`, block: `{"type":"input_image","image_url":"data:image/png;base64,aa"}`, after: `]}]}`},
		{name: "files of an item", path: responsesPath, before: said + `{"role":"user","content":[{"type":"input_text","text":"Hi"},`, block: `{"type":"input_file","file_data":"data:text/plain;base64,aGk="}`, after: `]}]}`},
		{name: "items of calls", path: responsesPath, before: said + userHi + ",", block: call, after: ends},
		{name: "items of calls and results", path: responsesPath, before: said + userHi + ",", block: call + "," + done, after: ends},
		{name: "texts of the result of a call", path: responsesPath, before: said + userHi + "," + call + `,{"type":"function_call_output","call_id":"c","output":[`, block: `{"type":"input_text","text":"x"}`, after: `]}` + ends},
		{name: "reasoning of OpenAI", path: responsesPath, before: said + userHi + ",", block: thoughtOf("gAAA"), after: `]}`},
		{name: "reasoning of Gemini", path: responsesPath, before: said + userHi + ",", block: thoughtOf(string(part.head(nil)) + "c2ln"), after: `]}`},
		{name: "reasoning of Claude", path: responsesPath, before: said + userHi + ",", block: thoughtOf(string(red.head(nil))+"c2ln") + `,` + itemText, after: `]}`},
		{name: "summaries of reasoning", path: responsesPath, before: said + `{"type":"reasoning","id":"rs_1","encrypted_content":"x","summary":[`, block: `{"type":"summary_text","text":"Hm."}`, after: `]},` + userHi + `]}`},
		{name: "functions", path: responsesPath, before: said + userHi + `],"tools":[`, block: function, after: `]}`},
		{name: "allowed functions", path: responsesPath, before: said + userHi + `],` + twoTools + `,"tool_choice":{"type":"allowed_tools","mode":"auto","tools":[`, block: `{"type":"function","name":"f"}`, after: `]}}`},
		{name: "includes", path: responsesPath, before: said + userHi + `],"include":[`, block: `"reasoning.encrypted_content"`, after: `]}`},
		{name: "schema of an answer", path: responsesPath, before: said + userHi + `],"text":{"format":{"type":"json_schema","name":"n","description":"d","schema":{"oneOf":[`, block: `{"type":"string"}`, after: `]}}}}`},
	}
}

// heavyItems are requests to the Responses API that are nothing but what a translation
// takes most memory for.
func heavyItems(n int) []wish {
	many := func(s string) string { return strings.Repeat(s+",", n-1) + s }
	return []wish{
		{"digits in the metadata", `"metadata":{"a":[` + many("1") + `]}`, ""},
		{"functions of no name", `"tools":[` + many(`{"type":"function","name":""}`) + `]`, ""},
		{"items of nothing", "", many(`{"role":"user"}`) + "," + userHi},
		{"items with an ID", "", many(`{"role":"user","id":"a"}`) + "," + userHi},
		{"items with an ID of the façade", "", many(`{"role":"user","id":"rs_ruralz_"}`) + "," + userHi},
		{"short texts", "", shows(many(`{"type":"input_text","text":"a"}`))},
		{"calls and results of nothing", "", userHi + "," + many(`{"type":"function_call","call_id":"a","name":""},{"type":"function_call_output","call_id":"a"}`)},
		{"thoughts", "", userHi + "," + many(`{"type":"reasoning","encrypted_content":"x"}`)},
		{"thoughts of nothing", "", many(`{"type":"reasoning"}`) + "," + userHi},
		{"thoughts that are withheld", "", userHi + "," + many(`{"type":"reasoning","id":"","encrypted_content":"x"}`)},
		{"allowed functions", twoTools + `,"tool_choice":{"type":"allowed_tools","mode":"auto","tools":[` + many(`{"type":"function","name":"f"}`) + `]}`, ""},
		{"includes", `"include":[` + many(`"reasoning.encrypted_content"`) + `]`, ""},
		{"names in the arguments of a call", "", userHi + `,{"type":"function_call","call_id":"c","name":"f","arguments":"{` + strings.TrimSuffix(numbered(n, func(i string) string { return `\"` + i + `\":1,` }), ",") + `}"}`},
	}
}

// TestItemsAreLinear: twice the items with an ID cost at most twice the work to read, and
// to take out of the body again, for every kind of item that the façade tells apart.
func TestItemsAreLinear(t *testing.T) {
	const n = 1000
	for name, item := range map[string]string{
		"messages":             `{"role":"user","id":"msg_1","content":"Hi"}`,
		"messages of a Node":   `{"role":"user","id":"msg_ruralz_1","content":"Hi"}`,
		"reasoning":            thoughtOf("gAAA"),
		"reasoning of a Node":  thoughtOf(sealMark + "x"),
		"reasoning in store":   `{"type":"reasoning","id":"rs_1","summary":[]}`,
		"reasoning and a text": thoughtOf("gAAA") + "," + itemText,
	} {
		t.Run(name, func(t *testing.T) {
			work := func(n int) (read int64, looked int) {
				body := `{"model":"m","input":[` + strings.Repeat(item+",", n) + userHi + `]}`
				d, err := newDecoder(Endpoint{Dialect: v1alpha1.AIDialectOpenAI, API: APIResponses, Operation: OpGenerate}, true, Input{Body: []byte(body)}, Options{})
				if err != nil {
					t.Fatal(err)
				}
				r, err := d.request()
				if err != nil {
					t.Fatal(err)
				}
				if got := len(r.Items) + len(r.foreign); got != n*(1+strings.Count(item, `,{"type":"message"`)) {
					t.Fatalf("%d items with an ID, want %d", got, n)
				}
				a := Attempt{Provider: &v1alpha1.AIProviderSpec{}, Model: "m", Account: "mine"}
				for i := range r.Items {
					a.Origins = append(a.Origins, []Origin{{Account: "mine", ID: "x"}, {Account: "other"}, {}}[i%3])
				}
				e := newEditor(r.Body, r.top, 0, 0)
				if err = r.edit(e, a); err != nil {
					t.Fatal(err)
				}
				out, err := e.bytes(0, nil)
				if err != nil || !strictJSON(string(out)) {
					t.Fatalf("the edited body: %v, %.300s", err, out)
				}
				return d.x.Visits(), e.looked
			}
			read, looked := work(n)
			if readTwice, lookedTwice := work(2 * n); readTwice > 2*read || lookedTwice > 2*looked+10 {
				t.Errorf("%d items take %d steps to read and %d bytes to edit, and twice as many %d and %d", n, read, looked, readTwice, lookedTwice)
			}
		})
	}
}

// TestEchoOverAnEvent: every event of a stream with the whole answer repeats the request, so
// one that leaves no room for the answer is refused before the provider has any work with it,
// and before the Node has any memory for it. A document has no such bound, nor has OpenAI,
// which repeats the request itself.
func TestEchoOverAnEvent(t *testing.T) {
	long := `,"instructions":"` + strings.Repeat("Be brief. ", 400) + `"`
	for _, to := range targets() {
		call := func(body string, change func(a *Attempt)) (*Call, error) {
			_, c, err := facadeCall(responsesPath, body, to, change)
			return c, err
		}
		stream := strings.Replace(weather(asStream), `,"instructions":"Be brief."`, long, 1)
		c, err := call(stream, nil)
		if err != nil {
			t.Fatal(err)
		}
		fits := int64(len(c.Echo) + echoRoom)
		for _, most := range []int64{0, fits, fits + 1, 1 << 20} {
			again, err := call(stream, func(a *Attempt) { a.MaxEvent = most })
			if err != nil || !bytes.Equal(again.Echo, c.Echo) {
				t.Errorf("%s: with %d bytes for an event: %v", to.dialect, most, err)
				continue
			}
			if most != fits || to.dialect == v1alpha1.AIDialectOpenAI {
				continue
			}
			// The first events have room for it, whatever the provider calls its model.
			events, tr := []*Event(nil), NewTranslator(again.Format, again.Format.Framing(""), TranslatorOptions{
				ID: Endpoint{API: APIResponses}.AnswerID([16]byte{}), Created: options().Created, Echo: again.Echo, MaxEvent: most,
			})
			p := passage{budget: &budget{}, t: tr, e: new(Event)}
			tr.model, tr.tier = strings.Repeat("m", maxWord), strings.Repeat("t", maxWord)
			p.opening()
			if events, err = p.result(); err != nil || len(events) != 2 {
				t.Errorf("%s: with %d bytes for an event the client gets %d, %v", to.dialect, most, len(events), err)
			}
		}
		for _, most := range []int64{fits - 1, echoRoom, 1} {
			asked := int64(0)
			again, err := call(stream, func(a *Attempt) {
				a.MaxEvent, a.Memory = most, func(n int64) error { asked += n; return nil }
			})
			if to.dialect == v1alpha1.AIDialectOpenAI {
				if err != nil || again.Echo != nil {
					t.Errorf("openai: with %d bytes for an event: %v", most, err)
				}
				continue
			}
			var refusal *Refusal
			if !errors.As(err, &refusal) || refusal.Field != "stream" {
				t.Errorf("%s: with %d bytes for an event: %v", to.dialect, most, err)
			}
			if body := jsonval.AllocSize(int64(len(c.Body)), false); asked != body {
				t.Errorf("%s: with %d bytes for an event the refused request takes %d bytes, want %d", to.dialect, most, asked, body)
			}
			if _, err = call(strings.Replace(stream, asStream, "", 1), func(a *Attempt) { a.MaxEvent = most }); err != nil {
				t.Errorf("%s: with %d bytes for an event, a document: %v", to.dialect, most, err)
			}
		}
		if to.dialect == v1alpha1.AIDialectOpenAI {
			continue
		}
		// Too little memory for it says nothing about the request.
		_, err = call(stream, func(a *Attempt) { a.MaxBody, a.MaxEvent = int64(len(c.Echo))-1, 1<<20 })
		var size *SizeError
		if !errors.As(err, &size) || size.Limit != int64(len(c.Echo))-1 {
			t.Errorf("%s: with %d bytes for an echo of %d: %v", to.dialect, len(c.Echo)-1, len(c.Echo), err)
		}
	}
}

// TestReasoningMakesNoCopies: reasoning that goes back to its provider takes the memory of
// the body that it is in and no more, however long it is and however it is spelled.
func TestReasoningMakesNoCopies(t *testing.T) {
	for _, d := range thinkers() {
		r := conversed(t, d)
		last := map[string]any{}
		for _, v := range aiclient.List(r, "input") {
			if item, ok := v.(map[string]any); ok && item["type"] == "reasoning" && item["encrypted_content"] != nil {
				last = item
			}
		}
		// What stands behind the head is no part of any name in one.
		last["encrypted_content"] = aiclient.String(last, "encrypted_content") + strings.Repeat("LONG", 1<<20)
		body := strings.Replace(r.body(t), "LONG", `\u004cONG`, 1000)
		q, err := DecodeFacade(Input{Method: http.MethodPost, Path: responsesPath, Body: []byte(body)}, Options{})
		if err != nil {
			t.Fatal(err)
		}
		if q.CallCost() > int64(len(body)/10) {
			t.Errorf("%s: CallCost of %d bytes = %d, more than a tenth", d, len(body), q.CallCost())
		}
		to, limit := targetOf(d), int64(1000)
		a := Attempt{Provider: &v1alpha1.AIProviderSpec{Dialect: d}, Model: to.model, OutputCap: &limit}
		var c *Call
		took := allocated(func() { c, err = q.Call(http.Header{}, a) })
		if err != nil {
			t.Fatal(err)
		}
		if n := bytes.Count(c.Body, []byte("ONG")); n != 1<<20 {
			t.Errorf("%s: %d of the pieces reach the provider, want all %d", d, n, 1<<20)
		}
		if bound := q.CallCost() + int64(len(c.Body)+len(c.Echo)); took > bound {
			t.Errorf("%s: a body of %d bytes takes %d, over the bound of %d", d, len(c.Body), took, bound)
		}
	}
}

// TestCallCostOfTwoTexts: a body and what the answer repeats of the request take whole pages
// each, and CallCost has room for the rest of both, which is the most where each of them has
// but one byte on its last page.
func TestCallCostOfTwoTexts(t *testing.T) {
	const page = 8 << 10
	for _, to := range targets()[1:] {
		said, repeated := 5*page, 5*page
		call := func() (*Request, *Call) {
			a := wish{fields: `"metadata":{"a":"` + strings.Repeat("b", repeated) + `"}`, input: `{"role":"user","content":"` + strings.Repeat("c", said) + `"}`}
			r, c, err := facadeCall(responsesPath, a.body(), to, nil)
			if err != nil {
				t.Fatal(err)
			}
			return r, c
		}
		// What the user says stands in the body alone, and mistral gets the metadata too.
		_, c := call()
		repeated += page - len(c.Echo)%page + 1
		_, c = call()
		said += page - len(c.Body)%page + 1
		r, c := call()
		if len(c.Echo)%page != 1 || len(c.Body)%page != 1 {
			t.Fatalf("%s: a body of %d bytes and an echo of %d, want one on the last page of each", to.dialect, len(c.Body), len(c.Echo))
		}
		limit := int64(1000)
		checkCost(t, "two texts", r, Attempt{Provider: &v1alpha1.AIProviderSpec{Dialect: to.dialect}, Model: to.model, OutputCap: &limit})
	}
}

// TestEchoLimit: what the answer repeats of a request may be longer than what the provider
// gets of it, and has the same limit.
func TestEchoLimit(t *testing.T) {
	// The dialect has no use for the metadata, and the answer repeats it.
	body := wish{fields: `"metadata":{"a":"` + strings.Repeat("b", 2000) + `"}`}.body()
	for _, to := range targets()[1:] {
		free, err := facadeCallOf(responsesPath, body, to, nil)
		if err != nil {
			t.Fatal(err)
		}
		if to.dialect != v1alpha1.AIDialectMistral && len(free.Body) > 1000 {
			t.Errorf("%s: the provider gets %s", to.dialect, free.Body)
		}
		for _, limit := range []int{len(free.Echo), len(free.Echo) - 1} {
			c, err := facadeCallOf(responsesPath, body, to, func(a *Attempt) { a.MaxBody = int64(limit) })
			if passes := limit == len(free.Echo) || to.dialect == v1alpha1.AIDialectMistral && len(free.Body) <= limit && limit >= len(free.Echo); passes != (err == nil) || passes != (c != nil) {
				t.Errorf("%s: an echo of %d bytes with a limit of %d: %v", to.dialect, len(free.Echo), limit, err)
			}
		}
	}
}

// TestFacadeItemsOfDialects names the types of items that only OpenAI has, each of which
// every other dialect refuses by that name, and by none that the client has made up.
func TestFacadeItemsOfDialects(t *testing.T) {
	for _, types := range []struct{ list, field, form string }{
		{responsesItemTypes, "input[1]", `"input":[` + userHi + `,{"type":"%s","id":"x_1"}]`},
		{responsesToolTypes, "tools[0]", `"input":"Hi","tools":[{"type":"%s","name":"f"}]`},
		{responsesPartTypes, "input[0].content[0]", `"input":[{"role":"system","content":[{"type":"%s"}]}]`},
	} {
		for _, typ := range append(strings.Fields(types.list), "invented by the client") {
			body := `{"model":"assistant",` + fmt.Sprintf(types.form, typ) + `}`
			for _, to := range targets()[1:] {
				_, err := facadeCallOf(responsesPath, body, to, nil)
				want := "RZ-AI-002: " + types.field + " is of type " + typ + ", which has no counterpart in dialect " + string(to.dialect)
				if strings.HasPrefix(typ, "invented") {
					want = "RZ-AI-002: " + types.field + " has no counterpart in dialect " + string(to.dialect)
				}
				if err == nil || err.Error() != want {
					t.Errorf("%s: %v, want %s", to.dialect, err, want)
				}
			}
		}
	}
}
