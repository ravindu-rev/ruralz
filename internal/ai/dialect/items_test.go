// Copyright 2027 Revington
// SPDX-License-Identifier: Apache-2.0

package dialect

import (
	"errors"
	"strings"
	"testing"

	"github.com/ravindu-rev/ruralz/pkg/config/v1alpha1"
)

// TestItemIDs: of the items that a client of the façade holds itself, a provider of dialect
// openai gets the IDs that it has given to this client, and no other. An item without its ID
// says the same, but for reasoning, which only the account that has made it can read.
func TestItemIDs(t *testing.T) {
	const (
		sealed = `{"type":"reasoning","id":"rs_1~tag","summary":[],"encrypted_content":"gAAA"}`
		stored = `{"type":"reasoning","id":"rs_1~tag","summary":[]}`
		gone   = ""
	)
	from := func(account string) []Origin { return []Origin{{Account: account}} }
	mine := func(id string) []Origin { return []Origin{{Account: "mine", ID: id}} }
	for _, c := range []struct {
		name, item string
		origins    []Origin
		want       string
	}{
		{"message of the account", `{"type":"message","id":"msg_1~tag","role":"assistant","content":[]}`, mine("msg_1"), `{"type":"message","id":"msg_1","role":"assistant","content":[]}`},
		{"message of another account", `{"type":"message","id":"msg_1~tag","role":"assistant","content":[]}`, from("other"), `{"type":"message","role":"assistant","content":[]}`},
		{"message of another caller", `{"type":"message","id":"msg_1~tag","role":"assistant","content":[]}`, from(NoAccount), `{"type":"message","role":"assistant","content":[]}`},
		{"message of nobody", `{"type":"message","id":"msg_1","role":"assistant","content":[]}`, from(""), `{"type":"message","role":"assistant","content":[]}`},
		{"message without a type", `{"role":"assistant","id":"msg_1~tag","content":"Hi"}`, mine("msg_1"), `{"role":"assistant","id":"msg_1","content":"Hi"}`},
		{"ID in front", `{ "id" : "msg_1" , "role":"assistant","content":"Hi"}`, from(""), `{ "role":"assistant","content":"Hi"}`},
		{"ID at the end", `{"role":"assistant","content":"Hi" , "id" : "msg_1" }`, from(""), `{"role":"assistant","content":"Hi"  }`},
		{"ID with escapes", `{"role":"assistant","\u0069d":"msg\u005f1~tag","content":"Hi"}`, mine(`msg"1`), `{"role":"assistant","\u0069d":"msg\"1","content":"Hi"}`},
		{"call of a function", `{"type":"function_call","id":"fc_1~tag","call_id":"c","name":"f","arguments":"{}"}`, mine("fc_1"), `{"type":"function_call","id":"fc_1","call_id":"c","name":"f","arguments":"{}"}`},
		{"result of a function", `{"type":"function_call_output","call_id":"c","output":"x","id":"fco_1~tag"}`, from("other"), `{"type":"function_call_output","call_id":"c","output":"x"}`},
		{"call of a custom tool", `{"type":"custom_tool_call","id":"ctc_1~tag","call_id":"c","name":"f","input":"x"}`, mine("ctc_1"), `{"type":"custom_tool_call","id":"ctc_1","call_id":"c","name":"f","input":"x"}`},
		{"result of a custom tool", `{"type":"custom_tool_call_output","id":"ctco_1","call_id":"c","output":"x"}`, from(""), `{"type":"custom_tool_call_output","call_id":"c","output":"x"}`},

		{"reasoning of the account", sealed, mine("rs_1"), `{"type":"reasoning","id":"rs_1","summary":[],"encrypted_content":"gAAA"}`},
		{"reasoning of another account", sealed, from("other"), gone},
		{"reasoning of another caller", sealed, from(NoAccount), gone},
		{"reasoning that no tag names", sealed, from(""), `{"type":"reasoning","summary":[],"encrypted_content":"gAAA"}`},
		{"reasoning in store of the account", stored, mine("rs_1"), `{"type":"reasoning","id":"rs_1","summary":[]}`},
		{"reasoning in store of another account", stored, from("other"), gone},
		{"reasoning in store that no tag names", stored, from(""), gone},
		{"reasoning with a content of null", `{"type":"reasoning","id":"rs_1","summary":[],"encrypted_content":null}`, from(""), gone},
		{"reasoning without an ID", `{"type":"reasoning","summary":[],"encrypted_content":"gAAA"}`, []Origin{}, `{"type":"reasoning","summary":[],"encrypted_content":"gAAA"}`},

		// What a Node has made says nothing to OpenAI, wherever the request goes.
		{"message of a Node", `{"type":"message","id":"msg_ruralz_AAAA_0","role":"assistant","content":[]}`, nil, `{"type":"message","role":"assistant","content":[]}`},
		{"call from a Node", `{"type":"function_call","id":"fc\u005fruralz_AAAA_0","call_id":"c","name":"f","arguments":"{}"}`, []Origin{}, `{"type":"function_call","call_id":"c","name":"f","arguments":"{}"}`},
		{"reasoning that a Node has sealed", `{"type":"reasoning","id":"rs_1","summary":[],"encrypted_content":"ruralz1:tMMMMMMMMTTTTTTTTc2ln"}`, nil, gone},
		{"reasoning that a Node has sealed, with escapes", `{"type":"reasoning","summary":[],"encrypted_content":"\u0072uralz1\u003atMMMMMMMMTTTTTTTTc2ln"}`, []Origin{}, gone},
		{"reasoning of a Node with no more than a summary", `{"type":"reasoning","id":"rs_ruralz_AAAA_0","summary":[{"type":"summary_text","text":"Hm."}]}`, nil, gone},
	} {
		t.Run(c.name, func(t *testing.T) {
			const before, after = `{"model":"m","input":[{"role":"user","content":"Hi"}`, `,{"role":"user","content":"?"}]}`
			body, want := before+", "+c.item+" "+after, before+", "+c.want+" "+after
			if c.want == gone {
				want = before + " " + after
			}
			_, call, err := facadeCall(responsesPath, body, target{v1alpha1.AIDialectOpenAI, "m"}, func(a *Attempt) {
				a.OutputCap, a.Account, a.Origins = nil, "mine", c.origins
			})
			if err != nil {
				t.Fatal(err)
			}
			if got := string(call.Body); got != want {
				t.Errorf("the provider gets\n%s, want\n%s", got, want)
			}
		})
	}
}

// TestItemIDsStay: where nothing tells callers apart, an openai provider gets every ID as the
// client sends it, and the very bytes of the client.
func TestItemIDsStay(t *testing.T) {
	body := `{"model":"m","input":[` + itemText + `,{"type":"reasoning","id":"rs_1","summary":[]}, ` + itemCall + "," + itemDone + `]}`
	c, err := facadeCallOf(responsesPath, body, target{v1alpha1.AIDialectOpenAI, "m"}, func(a *Attempt) { a.OutputCap = nil })
	if err != nil || string(c.Body) != body {
		t.Errorf("the provider gets %s, %v, want %s", c.Body, err, body)
	}
}

// TestNodeKeepsNothing: an ID that a Node has made is refused wherever a request names what
// is in store under it, by the façade with a reason that says so. A native surface gives no
// such ID, and takes it as any other.
func TestNodeKeepsNothing(t *testing.T) {
	for _, c := range []struct{ name, body, field string }{
		{"previous_response_id", `{"model":"m","input":"Hi","previous_response_id":"resp_ruralz_AAAA"}`, "previous_response_id"},
		{"previous_response_id with escapes", `{"model":"m","input":"Hi","previous_response_id":"\u0072esp_\u0072uralz_AAAA"}`, "previous_response_id"},
		{"comparison_response_id", `{"model":"m","input":"Hi","prompt_cache_options":{"comparison_response_id":"resp_ruralz_AAAA"}}`, "prompt_cache_options.comparison_response_id"},
		{"item_reference", `{"model":"m","input":[{"type":"item_reference","id":"msg_ruralz_AAAA_0"}]}`, "input[0].id"},
		{"item_reference without a type", `{"model":"m","input":[{"id":"fc_ruralz_AAAA_0"}]}`, "input[0].id"},
		{"item that OpenAI has made", `{"model":"m","input":[{"type":"web_search_call","id":"rs_ruralz_AAAA_0"}]}`, "input[0].id"},
	} {
		in := Input{Method: "POST", Path: responsesPath, Body: []byte(c.body)}
		_, err := DecodeFacade(in, Options{})
		var refusal *Refusal
		if !errors.As(err, &refusal) || refusal.Field != c.field || !strings.Contains(refusal.Reason, "that this gateway has made") {
			t.Errorf("%s: %v, want a refusal of %s", c.name, err, c.field)
		}
		if r, err := Decode(v1alpha1.AIDialectOpenAI, in, Options{}); err != nil || len(r.StoredIDs) != 1 || len(r.Items) != 0 {
			t.Errorf("%s: the native surface says %v", c.name, err)
		}
	}
}
