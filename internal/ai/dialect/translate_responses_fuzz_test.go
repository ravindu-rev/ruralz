// Copyright 2027 Revington
// SPDX-License-Identifier: Apache-2.0

package dialect

import (
	"bytes"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/ravindu-rev/ruralz/internal/jsonval"
	"github.com/ravindu-rev/ruralz/pkg/config/v1alpha1"
)

// storedItems are the requests of stored in the words of the Responses API.
func storedItems() []wish {
	var out []wish
	for _, c := range stored() {
		input := strings.ReplaceAll(c.messages, `{"type":"text",`, `{"type":"input_text",`)
		for chat, responses := range map[string]string{
			`{"type":"image_url","image_url":{"url":`: `{"type":"input_image","image_url":`,
			`{"type":"file","file":{`:                 `{"type":"input_file",`,
		} {
			if strings.Contains(input, chat) {
				input = strings.ReplaceAll(strings.ReplaceAll(input, chat, responses), `"}}`, `"}`)
			}
		}
		out = append(out, wish{c.name, c.fields, input})
	}
	return out
}

// grownItems are requests to the Responses API that a careless translation makes much
// larger: one long value beside many small ones that repeat it.
func grownItems() []wish {
	name := strings.Repeat("f", 2000)
	call := `{"type":"function_call","call_id":"c","name":"` + name + `","arguments":"{}"}`
	thought := func(id, data string) string {
		return `{"type":"reasoning","id":"` + id + `","encrypted_content":"` + data + `"}`
	}
	return []wish{
		{"second result of a call", "", userHi + "," + itemCall + "," + itemDone + "," + itemDone},
		{"many results of a call", "", userHi + "," + call + strings.Repeat(`,{"type":"function_call_output","call_id":"c"}`, 100)},
		{"ID used again in a later turn", "", userHi + "," + itemCall + "," + itemDone + "," + itemCall + "," + itemDone},
		{"many calls of a long ID", "", userHi + strings.Repeat(`,{"type":"function_call","call_id":"`+name+`","name":"f","arguments":""},{"type":"function_call_output","call_id":"`+name+`","output":""}`, 20)},
		{"many tools", `"tools":[` + strings.Repeat(`{"type":"function","name":"f"},`, 50) + `{"type":"function","name":"g"}]`, ""},
		{"plain text of control characters as a file", "", shows(`{"type":"input_file","file_data":"data:text/plain;base64,` + strings.Repeat("AQEB", 50) + `"},{"type":"input_text","text":"x"}`)},
		{"schema of escapes", `"text":{"format":{"type":"json_schema","name":"a","schema":{` + strings.Repeat(`"\\\"":"\\",`, 50) + `"type":"object"}}}`, ""},
		{"reasoning that is withheld", "", userHi + strings.Repeat(","+thought("a", "x"), 100) + "," + userHi},
		{"reasoning with a long ID", "", userHi + "," + thought(name, "x") + "," + userHi},
		{"space everywhere", "\n\"metadata\" : { \"a\" : \"b\" } , \"tools\" : [ { \"type\" : \"function\" , \"name\" : \"f\" , \"parameters\" : { \"a\" : [ 1 , 2 ] } } ]", ""},
	}
}

// echoed are the members of a response that repeat its request.
const echoed = "access_programs background instructions max_output_tokens max_tool_calls metadata parallel_tool_calls " +
	"previous_response_id prompt_cache_key reasoning safety_identifier store temperature text tool_choice tools " +
	"top_logprobs top_p truncation user"

// FuzzTranslateResponses is FuzzTranslate for the Responses API. What the answer repeats of
// the request is the same whatever provider it goes to, in members that a response has, and
// in no more than one line. OpenAI gets the ID of an item only where it has given that ID
// itself.
func FuzzTranslateResponses(f *testing.F) {
	seeds := []string{
		string(readTestdata(f, "requests", "facade-responses.json")), string(readTestdata(f, "facade", "agent.json")),
		string(readTestdata(f, "requests", "openai-responses.json")),
	}
	for _, a := range slices.Concat(wishes(), storedItems(), grownItems()) {
		seeds = append(seeds, a.body())
	}
	for _, d := range thinkers() {
		seeds = append(seeds, conversed(f, d).body(f))
	}
	for i := range routes() {
		for _, body := range seeds {
			f.Add(uint8(i), []byte(body))
		}
	}
	all := routes()
	f.Fuzz(func(t *testing.T, which uint8, body []byte) {
		to := all[int(which)%len(all)]
		r, c := checkCall(t, responsesPath, to, body)
		if c == nil {
			return
		}
		if to.dialect == v1alpha1.AIDialectOpenAI {
			if c.Echo != nil {
				t.Errorf("an answer of the provider repeats %s", c.Echo)
			}
			for first := range 4 {
				checkOrigins(t, r, first)
			}
			return
		}
		x, err := jsonval.NewIndex(echoOf(c), jsonval.IndexOptions{MaxDepth: jsonval.MaxDepthLimit})
		if err != nil || bytes.ContainsAny(c.Echo, "\r\n") {
			t.Fatalf("no answer can repeat %s: %v", c.Echo, err)
		}
		var names []string
		for k := range x.Members(0) {
			names = append(names, x.Text(k))
		}
		if said := strings.TrimSuffix(strings.Join(names, " "), " input_transformations"); said != echoed {
			t.Errorf("the answer repeats %s, want %s", said, echoed)
		}
	})
}

// checkOrigins sends r, a request to the façade for an openai provider, with items that are
// of its own account, of another one, of nobody and of someone unknown, in turn from the
// one that first says. It checks what of them the provider gets.
func checkOrigins(t *testing.T, r *Request, first int) {
	t.Helper()
	from := []Origin{{Account: "mine"}, {Account: "other"}, {Account: NoAccount}, {}}
	openai := &v1alpha1.AIProviderSpec{Dialect: v1alpha1.AIDialectOpenAI}
	a := Attempt{Provider: openai, Model: r.Model, Account: "mine", Origins: []Origin{}}
	want := map[string]int{}
	for i, item := range r.Items {
		o := from[(i+first)%len(from)]
		if o.Account == "mine" {
			o.ID = fmt.Sprintf("%.10s_own_%d", item.ID, i)
			want[o.ID]++
		}
		a.Origins = append(a.Origins, o)
	}
	c, err := r.Call(nil, a)
	if err != nil {
		t.Fatal(err)
	}
	got, err := Decode(v1alpha1.AIDialectOpenAI, Input{Method: "POST", Path: responsesPath, Body: c.Body}, Options{})
	if err != nil {
		t.Fatalf("the provider's own surface refuses the body: %v\n%s", err, c.Body)
	}
	for _, id := range r.StoredIDs {
		want[id.ID]++
	}
	for _, id := range got.StoredIDs {
		if want[id.ID]--; want[id.ID] < 0 {
			t.Errorf("the provider gets the ID %q of %v: %s", id.ID, a.Origins, c.Body)
		}
	}
	for id, n := range want {
		if n > 0 {
			t.Errorf("the provider does not get the ID %q of %v: %s", id, a.Origins, c.Body)
		}
	}
	a.Origins = append(a.Origins, Origin{})
	if _, err = r.Call(nil, a); !errors.Is(err, errStoredIDs) {
		t.Errorf("with an origin too many: %v, want %v", err, errStoredIDs)
	}
}

// TestResponsesSourcesAsInChat: the Responses API has the sources of an image, a file and a
// sound in other words than Chat Completions, and every dialect takes and refuses the same
// ones of them for the same reason.
func TestResponsesSourcesAsInChat(t *testing.T) {
	chat, responses := stored(), storedItems()
	sent := 0
	for i := range chat {
		for _, to := range targets()[1:] {
			a, errA := facadeCallOf(chatPath, chat[i].body(), to, nil)
			b, errB := facadeCallOf(responsesPath, responses[i].body(), to, nil)
			var one, other *Refusal
			switch {
			case errA == nil && errB == nil:
				if sent++; !bytes.Equal(a.Body, b.Body) {
					t.Errorf("%s, %s: the provider gets\n%s from a client of Chat Completions, and\n%s from one of Responses", chat[i].name, to.dialect, a.Body, b.Body)
				}
			case !errors.As(errA, &one) || !errors.As(errB, &other) || one.Reason != other.Reason && to.dialect != v1alpha1.AIDialectAnthropic:
				t.Errorf("%s, %s: a client of Chat Completions gets %v, and one of Responses %v", chat[i].name, to.dialect, errA, errB)
			}
		}
	}
	if sent < 20 {
		t.Errorf("%d requests pass", sent)
	}
}
