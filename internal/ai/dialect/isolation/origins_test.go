// Copyright 2027 Revington
// SPDX-License-Identifier: Apache-2.0

package isolation

import (
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/ravindu-rev/ruralz/internal/ai/dialect"
	"github.com/ravindu-rev/ruralz/internal/testkit/allocs"
	"github.com/ravindu-rev/ruralz/pkg/config/v1alpha1"
)

// decodeFacade returns the Request of a Responses body to the façade.
func decodeFacade(tb testing.TB, body string) *dialect.Request {
	tb.Helper()
	r, err := dialect.DecodeFacade(dialect.Input{Method: "POST", Path: "/v1/responses", Body: []byte(body)}, dialect.Options{})
	if err != nil {
		tb.Fatal(err)
	}
	return r
}

// TestOrigins: the tag of an item says which provider has given it to this caller. One with
// the tag of somebody else is of no account, and one without a tag may be of any: neither is
// a reason to refuse the request, for an item has in itself all that it stands for.
func TestOrigins(t *testing.T) {
	k := newKeeper(t, testKey)
	candidates := []string{"openai-prod", "openai-eu"}
	prod, eu := k.Tagger("acme", "openai-prod"), k.Tagger("acme", "openai-eu")
	other, gone := k.Tagger("globex", "openai-prod"), k.Tagger("acme", "openai-gone")
	rotated := newKeeper(t, strings.Repeat("k", 32)).Tagger("acme", "openai-prod")
	longest := strings.Repeat("a", dialect.MaxIDBytes)
	var none *Keeper
	from := func(account, id string) dialect.Origin { return dialect.Origin{Account: account, ID: id} }
	foreign := dialect.Origin{Account: dialect.NoAccount}
	for _, c := range []struct {
		name      string
		keeper    *Keeper
		principal string
		ids       []string
		want      []dialect.Origin
	}{
		{"no item", k, "acme", nil, nil},
		{"no item, no key", none, "", nil, nil},
		{"one item", k, "acme", []string{"msg_1" + prod("msg_1")}, []dialect.Origin{from("openai-prod", "msg_1")}},
		{
			"items of both providers and of none", k, "acme",
			[]string{"msg_1" + eu("msg_1"), "msg_2", "msg_3" + prod("msg_3"), "msg_4" + eu("msg_4"), "msg_5" + gone("msg_5"), "msg_6" + eu("msg_6")},
			[]dialect.Origin{from("openai-eu", "msg_1"), {}, from("openai-prod", "msg_3"), from("openai-eu", "msg_4"), foreign, from("openai-eu", "msg_6")},
		},
		{"an ID with a separator in it", k, "acme", []string{"msg~1" + prod("msg~1")}, []dialect.Origin{from("openai-prod", "msg~1")}},
		{"escaped", k, "acme", []string{`msg\u005f1` + strings.Replace(prod("msg_1"), "~", `\u007e`, 1)}, []dialect.Origin{from("openai-prod", "msg_1")}},
		{"the tag of another caller", k, "acme", []string{"msg_1" + other("msg_1")}, []dialect.Origin{foreign}},
		{"the tag of another ID", k, "acme", []string{"msg_1" + prod("msg_2")}, []dialect.Origin{foreign}},
		{"the tag of another key", k, "acme", []string{"msg_1" + rotated("msg_1")}, []dialect.Origin{foreign}},
		{"two tags", k, "acme", []string{"msg_1" + prod("msg_1") + prod("msg_1")}, []dialect.Origin{foreign}},
		{"a tag cut short", k, "acme", []string{"msg_1" + prod("msg_1")[:22]}, []dialect.Origin{{}}},
		{"a tag alone", k, "acme", []string{prod("")}, []dialect.Origin{{}}},
		{"the longest ID", k, "acme", []string{longest + prod(longest)}, []dialect.Origin{from("openai-prod", longest)}},
		{"an ID that is longer", k, "acme", []string{"a" + longest + prod("a"+longest)}, []dialect.Origin{{}}},
		// Nobody can have got a tag here, so one that looks like it is of another Node.
		{"no principal", k, "", []string{"msg_1" + prod("msg_1"), "msg_2"}, []dialect.Origin{foreign, {}}},
		{"no key", none, "acme", []string{"msg_1" + prod("msg_1"), "msg_2"}, []dialect.Origin{foreign, {}}},
	} {
		items := []string{`{"role":"user","content":"a"}`}
		for _, id := range c.ids {
			items = append(items, `{"type":"message","role":"assistant","id":"`+id+`","content":"b"}`)
		}
		r := decodeFacade(t, `{"model":"m","input":[`+strings.Join(items, ",")+`]}`)
		got := c.keeper.Origins(c.principal, candidates, r)
		if !slices.Equal(got, c.want) || (got == nil) != (c.want == nil) {
			t.Errorf("%s: Origins = %+v, want %+v", c.name, got, c.want)
		}
		// What the client holds itself never says which provider has to answer.
		if provider, ids, err := c.keeper.Resolve(c.principal, candidates, r); provider != "" || ids != nil || err != nil {
			t.Errorf("%s: Resolve = %q, %q, %v", c.name, provider, ids, err)
		}
	}
}

// TestOriginsTakeLittle: the check of many items takes no memory for each but the Origin that
// it returns, and an ID that is too long for a tag is not even read.
func TestOriginsTakeLittle(t *testing.T) {
	k := newKeeper(t, testKey)
	providers := []string{"other", "prod"}
	tag, foreign := k.Tagger("acme", "prod"), k.Tagger("globex", "prod")
	const n = 20_000
	var many []string
	for i := range n {
		id := "msg_" + strings.Repeat("a", i%100)
		if i%3 == 0 {
			id += foreign(id)
		} else {
			id += tag(id)
		}
		many = append(many, `{"role":"assistant","id":"`+id+`","content":"a"}`)
	}
	long := strings.Repeat("a", 4<<20)
	for name, items := range map[string][]string{
		"many items": many,
		"a long ID":  {`{"role":"assistant","id":"` + long + tag(long) + `","content":"a"}`},
	} {
		r := decodeFacade(t, `{"model":"m","input":[`+strings.Join(items, ",")+`]}`)
		var origins []dialect.Origin
		took := allocs.Bytes(func() { origins = k.Origins("acme", providers, r) })
		if len(origins) != len(items) {
			t.Errorf("%s: %d origins, want %d", name, len(origins), len(items))
		}
		if bound := uint64(32*len(items) + len(providers)*4<<10 + 8<<10); took > bound {
			t.Errorf("%s: Origins takes %d bytes, over %d", name, took, bound)
		}
	}
}

// TestConversationGoesOn: a client of the Responses API on the façade that holds its
// conversation itself sends back each item that an openai provider has given it. That
// provider gets its own IDs and its reasoning again. Another one gets the same conversation
// without both, and so does the same one in the hands of another caller, who has no part in
// what the account keeps.
func TestConversationGoesOn(t *testing.T) {
	k := newKeeper(t, testKey)
	const (
		rs   = `{"type":"reasoning","id":"rs_7%[1]s","summary":[],"encrypted_content":"gAAA"}`
		msg  = `{"type":"message","id":"msg_7%[2]s","role":"assistant","status":"completed","content":[{"type":"output_text","text":"b","annotations":[]}]}`
		call = `{"type":"function_call","id":"fc_7%[3]s","call_id":"call_7","name":"f","arguments":"{}","status":"completed"}`
		ask  = `{"role":"user","content":"a"}`
		done = `{"type":"function_call_output","call_id":"call_7","output":"c"}`
	)
	providers := []string{"prod", "eu"}
	first := decodeFacade(t, `{"model":"m","input":[`+ask+`]}`)
	attempt := func(provider string, origins []dialect.Origin) dialect.Attempt {
		return dialect.Attempt{
			Provider: &v1alpha1.AIProviderSpec{Dialect: v1alpha1.AIDialectOpenAI}, Model: "m", Account: provider, Origins: origins,
		}
	}
	made, err := first.Call(nil, attempt("prod", nil))
	if err != nil {
		t.Fatal(err)
	}
	// What the client gets of the answer, whose IDs have the tags of the account.
	answer := func(a ...any) string { return fmt.Sprintf(`[`+rs+`,`+msg+`,`+call+`]`, a...) }
	o := dialect.AnswerOptions{Tag: k.Tagger("acme", "prod")}
	e, err := dialect.NewReader(made.Format, dialect.FramingNone, o).Read([]byte(`{"output":` + answer("", "", "") + `}`))
	if err != nil {
		t.Fatal(err)
	}
	got, err := e.Bytes()
	output := answer(o.Tag("rs_7"), o.Tag("msg_7"), o.Tag("fc_7"))
	if err != nil || string(got) != `{"output":`+output+`}` {
		t.Fatalf("the client reads %s, %v", got, err)
	}

	next := `{"model":"m","input":[` + ask + `,` + strings.Trim(output, "[]") + `,` + done + `]}`
	own := `{"model":"m","input":[` + ask + `,` + strings.Trim(answer("", "", ""), "[]") + `,` + done + `]}`
	// Without its ID each says the same, and without the reasoning the rest still holds.
	bare := `{"model":"m","input":[` + ask + `,` + strings.Replace(msg, `"id":"msg_7%[2]s",`, "", 1) + `,` +
		strings.Replace(call, `"id":"fc_7%[3]s",`, "", 1) + `,` + done + `]}`
	for _, c := range []struct{ name, principal, provider, want string }{
		{"the same account", "acme", "prod", own},
		{"another account", "acme", "eu", bare},
		{"another caller", "globex", "prod", bare},
		{"nobody", "", "prod", bare},
	} {
		r := decodeFacade(t, next)
		if provider, err := k.Holder(c.principal, providers, r); provider != "" || err != nil {
			t.Errorf("%s: the request is for %q alone, %v", c.name, provider, err)
		}
		call, err := r.Call(nil, attempt(c.provider, k.Origins(c.principal, providers, r)))
		if err != nil || string(call.Body) != c.want {
			t.Errorf("%s: the provider reads\n%s, %v, want\n%s", c.name, call.Body, err, c.want)
		}
	}
}
