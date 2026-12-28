// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package isolation

import (
	"bytes"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"errors"
	"io"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/ravindu-rev/ruralz/internal/ai/dialect"
	"github.com/ravindu-rev/ruralz/internal/errcode"
	"github.com/ravindu-rev/ruralz/internal/testkit/allocs"
	"github.com/ravindu-rev/ruralz/pkg/config/v1alpha1"
)

// testKey is a key as openssl rand -hex 32 writes one.
const testKey = "000102030405060708090a0b0c0d0e0f101112131415161718191a1b1c1d1e1f"

func newKeeper(tb testing.TB, key string) *Keeper {
	tb.Helper()
	k, err := NewKeeper([]byte(key))
	if err != nil {
		tb.Fatal(err)
	}
	return k
}

// TestCacheKey: the key of a principal is the same on every Node and after
// every release, and no other principal and no other key of a client gives it.
func TestCacheKey(t *testing.T) {
	sum := sha256.Sum256([]byte("\x00\x00\x00\x00\x00\x00\x00\x08acme-corpsession 7"))
	if got, want := CacheKey("acme-cor", "psession 7"), base64.RawURLEncoding.EncodeToString(sum[:]); got != want {
		t.Errorf("CacheKey = %q, want %q", got, want)
	}
	seen := map[string]string{}
	for _, c := range [][2]string{
		{"acme", ""}, {"acme", "a"}, {"acmea", ""}, {"", "acmea"}, {"", ""}, {"ACME", ""}, {"jwt:https://idp.example#acme", ""}, {"acme", "\x00"},
	} {
		key := CacheKey(c[0], c[1])
		if len(key) != 43 || strings.Trim(key, "ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz0123456789-_") != "" {
			t.Errorf("CacheKey(%q, %q) = %q", c[0], c[1], key)
		}
		if other, ok := seen[key]; ok {
			t.Errorf("CacheKey(%q, %q) is that of %s", c[0], c[1], other)
		}
		seen[key] = strings.Join(c[:], " and ")
	}

	// The key of a client can be as long as its body. All of it counts, and
	// none of it is copied.
	long := strings.Repeat("0123456789", 1<<18)
	sum = sha256.Sum256([]byte("\x00\x00\x00\x00\x00\x00\x00\x04acme" + long))
	var key string
	took := allocs.Bytes(func() { key = CacheKey("acme", long) })
	if want := base64.RawURLEncoding.EncodeToString(sum[:]); key != want || took > 4<<10 {
		t.Errorf("CacheKey of a key of %d bytes = %q, want %q, and takes %d bytes", len(long), key, want, took)
	}
}

// TestRandomCacheKey: the key of a request without a principal is 32 random
// bytes, and a source that has fewer gives none.
func TestRandomCacheKey(t *testing.T) {
	key, err := RandomCacheKey(bytes.NewReader(bytes.Repeat([]byte{0xff}, 32)))
	if want := strings.Repeat("_", 42) + "8"; err != nil || key != want {
		t.Errorf("RandomCacheKey = %q, %v, want %q", key, err, want)
	}
	if key, err := RandomCacheKey(strings.NewReader("short")); !errors.Is(err, io.ErrUnexpectedEOF) || key != "" {
		t.Errorf("RandomCacheKey of 5 bytes = %q, %v", key, err)
	}
}

// TestNewKeeper: a Keeper takes a key of 32 bytes or more, and no key is one
// that tags nothing.
func TestNewKeeper(t *testing.T) {
	if k, err := NewKeeper(nil); k != nil || err != nil {
		t.Errorf("without a key: %v, %v", k, err)
	}
	if k, err := NewKeeper(make([]byte, MinKeyBytes-1)); k != nil || !errors.Is(err, ErrShortKey) {
		t.Errorf("a short key: %v, %v, want %v", k, err, ErrShortKey)
	}
	key := bytes.Repeat([]byte("k"), MinKeyBytes)
	k, err := NewKeeper(key)
	if err != nil {
		t.Fatal(err)
	}
	before := k.Tagger("acme", "openai-prod")("resp_1")
	clear(key)
	if after := k.Tagger("acme", "openai-prod")("resp_1"); after != before {
		t.Error("the Keeper uses the key of its caller, who has cleared it")
	}
}

// TestTag: a tag is ~ and the first 16 bytes of the HMAC over the principal,
// the provider and the ID under a label of its own. Every Node of a release
// has to agree on it, so the bytes are written out here.
func TestTag(t *testing.T) {
	k := newKeeper(t, testKey)
	mac := hmac.New(sha256.New, []byte(testKey))
	mac.Write([]byte("ruralz-ai-stored-id-1" + "\x00\x00\x00\x00\x00\x00\x00\x04acme" + "\x00\x00\x00\x00\x00\x00\x00\x0bopenai-prod" + "resp_1"))
	want := "~" + base64.RawURLEncoding.EncodeToString(mac.Sum(nil)[:16])
	if got := k.Tagger("acme", "openai-prod")("resp_1"); got != want || len(got) != 23 {
		t.Errorf("the tag is %q, want %q", got, want)
	}

	seen := map[string]string{}
	for _, c := range []struct{ key, principal, provider, id string }{
		{testKey, "acme", "openai-prod", "resp_1"},
		{testKey, "acme", "openai-prod", "resp_2"},
		{testKey, "acme", "openai-eu", "resp_1"},
		{testKey, "globex", "openai-prod", "resp_1"},
		{testKey, "acmeopenai", "-prod", "resp_1"},
		{testKey, "acme", "openai-prodresp", "_1"},
		{strings.Repeat("k", 32), "acme", "openai-prod", "resp_1"},
	} {
		tag := newKeeper(t, c.key).Tagger(c.principal, c.provider)(c.id)
		if other, ok := seen[tag]; ok {
			t.Errorf("%+v has the tag of %s", c, other)
		}
		seen[tag] = c.principal + " " + c.provider + " " + c.id
	}

	// The IDs of one answer come one after another, and again.
	tagger := k.Tagger("acme", "openai-prod")
	for _, id := range []string{"resp_1", "resp_1", "fc_1", "resp_1", ""} {
		if got, want := tagger(id), k.Tagger("acme", "openai-prod")(id); got != want {
			t.Errorf("the tag of %q is %q, want %q", id, got, want)
		}
	}
}

// TestNoTagger: without a key or a principal IDs pass as they are.
func TestNoTagger(t *testing.T) {
	var none *Keeper
	if none.Tagger("acme", "openai-prod") != nil {
		t.Error("a Keeper without a key tags")
	}
	if newKeeper(t, testKey).Tagger("", "openai-prod") != nil {
		t.Error("the IDs of a request without a principal get tags")
	}
}

// decode returns the Request of a Responses body.
func decode(tb testing.TB, body string) *dialect.Request {
	tb.Helper()
	r, err := dialect.Decode(v1alpha1.AIDialectOpenAI, dialect.Input{Method: "POST", Path: "/v1/responses", Body: []byte(body)}, dialect.Options{})
	if err != nil {
		tb.Fatal(err)
	}
	return r
}

// TestResolve: a request may name the stored state whose IDs the Node gave
// this caller, all of it of one provider, and nothing else.
func TestResolve(t *testing.T) {
	k := newKeeper(t, testKey)
	candidates := []string{"openai-prod", "openai-eu"}
	prod, eu := k.Tagger("acme", "openai-prod"), k.Tagger("acme", "openai-eu")
	other, gone := k.Tagger("globex", "openai-prod"), k.Tagger("acme", "openai-gone")
	rotated := newKeeper(t, strings.Repeat("k", 32)).Tagger("acme", "openai-prod")
	longest := strings.Repeat("a", dialect.MaxIDBytes)
	var none *Keeper
	for _, c := range []struct {
		name      string
		keeper    *Keeper
		principal string
		body      string
		provider  string
		ids       []string
		field     string
		reason    string
	}{
		{"no stored state", k, "acme", `{"model":"m","input":"a"}`, "", nil, "", ""},
		{"no stored state, no key", none, "", `{"model":"m","input":"a"}`, "", nil, "", ""},
		{"one ID", k, "acme", `{"model":"m","input":"a","previous_response_id":"resp_1` + prod("resp_1") + `"}`, "openai-prod", []string{"resp_1"}, "", ""},
		{"one of the second provider", k, "acme", `{"model":"m","input":"a","previous_response_id":"resp_1` + eu("resp_1") + `"}`, "openai-eu", []string{"resp_1"}, "", ""},
		{
			"several", k, "acme",
			`{"model":"m","previous_response_id":"resp_1` + prod("resp_1") + `","input":[{"type":"item_reference","id":"rs_1` + prod("rs_1") + `"}],` +
				`"tools":[{"type":"code_interpreter","container":"cntr_1` + prod("cntr_1") + `"}]}`,
			"openai-prod",
			[]string{"resp_1", "rs_1", "cntr_1"},
			"", "",
		},
		{"an ID with a separator in it", k, "acme", `{"model":"m","input":"a","previous_response_id":"resp~1` + prod("resp~1") + `"}`, "openai-prod", []string{"resp~1"}, "", ""},
		{"escaped", k, "acme", `{"model":"m","input":"a","previous_response_id":"resp\u005f1` + strings.Replace(prod("resp_1"), "~", `\u007e`, 1) + `"}`, "openai-prod", []string{"resp_1"}, "", ""},

		{"no tag", k, "acme", `{"model":"m","input":"a","previous_response_id":"resp_1"}`, "", nil, "previous_response_id", reasonForeign},
		{"the tag of another caller", k, "acme", `{"model":"m","input":"a","previous_response_id":"resp_1` + other("resp_1") + `"}`, "", nil, "previous_response_id", reasonForeign},
		{"the tag of another ID", k, "acme", `{"model":"m","input":"a","previous_response_id":"resp_1` + prod("resp_2") + `"}`, "", nil, "previous_response_id", reasonForeign},
		{"the tag of a provider that is no candidate", k, "acme", `{"model":"m","input":"a","previous_response_id":"resp_1` + gone("resp_1") + `"}`, "", nil, "previous_response_id", reasonForeign},
		{"the tag of another key", k, "acme", `{"model":"m","input":"a","previous_response_id":"resp_1` + rotated("resp_1") + `"}`, "", nil, "previous_response_id", reasonForeign},
		{"a tag in another case", k, "acme", `{"model":"m","input":"a","previous_response_id":"resp_1` + strings.ToLower(prod("resp_1")) + `"}`, "", nil, "previous_response_id", reasonForeign},
		{"a tag alone", k, "acme", `{"model":"m","input":"a","previous_response_id":"` + prod("") + `"}`, "", nil, "previous_response_id", reasonForeign},
		{"a tag cut short", k, "acme", `{"model":"m","input":"a","previous_response_id":"resp_1` + prod("resp_1")[:22] + `"}`, "", nil, "previous_response_id", reasonForeign},
		{"two tags", k, "acme", `{"model":"m","input":"a","previous_response_id":"resp_1` + prod("resp_1") + prod("resp_1") + `"}`, "", nil, "previous_response_id", reasonForeign},
		{"an empty ID", k, "acme", `{"model":"m","input":"a","previous_response_id":""}`, "", nil, "previous_response_id", reasonForeign},
		{
			"two providers", k, "acme",
			`{"model":"m","previous_response_id":"resp_1` + prod("resp_1") + `","input":[{"type":"item_reference","id":"rs_1` + eu("rs_1") + `"}]}`,
			"", nil, "input[0].id", reasonMixed,
		},
		{
			"one good and one bad", k, "acme",
			`{"model":"m","previous_response_id":"resp_1` + prod("resp_1") + `","input":[{"type":"item_reference","id":"rs_1"}]}`,
			"", nil, "input[0].id", reasonForeign,
		},
		{
			"an ID that no answer has", k, "acme",
			`{"model":"m","previous_response_id":"resp_1` + prod("resp_1") + `","input":[{"role":"user","content":[{"type":"input_file","file_id":"file_1` + prod("file_1") + `"}]}]}`,
			"", nil, "input[0].content[0].file_id", reasonUnknown,
		},
		{"the longest ID", k, "acme", `{"model":"m","input":"a","previous_response_id":"` + longest + prod(longest) + `"}`, "openai-prod", []string{longest}, "", ""},
		{"an ID that is longer", k, "acme", `{"model":"m","input":"a","previous_response_id":"a` + longest + prod("a"+longest) + `"}`, "", nil, "previous_response_id", reasonForeign},
		{"no principal", k, "", `{"model":"m","input":"a","previous_response_id":"resp_1` + prod("resp_1") + `"}`, "", nil, "previous_response_id", reasonNobody},
		{"no key", none, "acme", `{"model":"m","input":"a","previous_response_id":"resp_1` + prod("resp_1") + `"}`, "", nil, "previous_response_id", reasonNoKey},
	} {
		t.Run(c.name, func(t *testing.T) {
			r := decode(t, c.body)
			provider, ids, err := c.keeper.Resolve(c.principal, candidates, r)
			if provider != c.provider || !slices.Equal(ids, c.ids) {
				t.Errorf("Resolve = %q, %q, want %q, %q", provider, ids, c.provider, c.ids)
			}
			if holder, refused := c.keeper.Holder(c.principal, candidates, r); holder != provider || !reflect.DeepEqual(refused, err) {
				t.Errorf("Holder = %q, %v, and Resolve has %q, %v", holder, refused, provider, err)
			}
			if c.reason == "" {
				if err != nil {
					t.Errorf("Resolve fails with %v", err)
				}
				return
			}
			var refusal *dialect.Refusal
			if !errors.As(err, &refusal) || refusal.Field != c.field || refusal.Reason != c.reason {
				t.Fatalf("Resolve fails with %v, want %s %s", err, c.field, c.reason)
			}
			if code, ok := errcode.CodeOf(err); !ok || code != "RZ-AI-002" {
				t.Errorf("the code is %q", code)
			}
			if strings.Contains(err.Error(), "resp_1") || strings.Contains(err.Error(), "~") {
				t.Errorf("the refusal quotes the request: %v", err)
			}
		})
	}
}

// TestResolveTakesLittle: the check of many IDs takes no memory for each but the
// ID that it returns, and one that is too long for a tag is not even read.
func TestResolveTakesLittle(t *testing.T) {
	k := newKeeper(t, testKey)
	providers := []string{"other", "prod"}
	tag := k.Tagger("acme", "prod")
	const n = 20_000
	var items []string
	for i := range n {
		id := "rs_" + strings.Repeat("a", i%100)
		items = append(items, `{"type":"item_reference","id":"`+id+tag(id)+`"}`)
	}
	long := strings.Repeat("a", 4<<20)
	for _, c := range []struct {
		name, body string
		ids        int
	}{
		{"many IDs", `{"model":"m","input":[` + strings.Join(items, ",") + `]}`, n},
		{"a long ID", `{"model":"m","input":"a","previous_response_id":"` + long + tag(long) + `"}`, 0},
	} {
		r := decode(t, c.body)
		var ids []string
		var err error
		took := allocs.Bytes(func() { _, ids, err = k.Resolve("acme", providers, r) })
		if len(ids) != c.ids || (err == nil) != (c.ids > 0) {
			t.Errorf("%s: Resolve = %d IDs, %v, want %d", c.name, len(ids), err, c.ids)
		}
		bound := uint64(len(providers)*4<<10 + 8<<10)
		if took > 16*n+bound {
			t.Errorf("%s: Resolve takes %d bytes, over %d", c.name, took, 16*n+bound)
		}
		if took = allocs.Bytes(func() { _, err = k.Holder("acme", providers, r) }); took > bound || (err == nil) != (c.ids > 0) {
			t.Errorf("%s: Holder takes %d bytes, over %d, and ends with %v", c.name, took, bound, err)
		}
	}
}

// TestRoundTrip: the ID that a caller reads in an answer of an API, whole,
// scanned or streamed, is the one that it sends back, and the provider gets
// the ID that it gave. In the hands of another caller the same ID is refused.
func TestRoundTrip(t *testing.T) {
	k := newKeeper(t, testKey)
	for _, c := range []struct {
		name    string
		dialect v1alpha1.AIDialect
		path    string
		// ask is a request without stored state, answer the answer to it, and
		// event the same in a stream. Of these id is the ID.
		ask, answer, event, id string
		// next is the request that names the ID, which ID stands for.
		next string
	}{
		{
			"a Response", v1alpha1.AIDialectOpenAI, "/v1/responses",
			`{"model":"m","input":"a"}`,
			`{"id":"resp_7","status":"completed","output":[]}`,
			"data: {\"type\":\"response.created\",\"response\":{\"id\":\"resp_7\"}}\n\n", "resp_7",
			`{"model":"m","input":"b", "previous_response_id":"ID"}`,
		},
		{
			"an output item", v1alpha1.AIDialectOpenAI, "/v1/responses",
			`{"model":"m","input":"a"}`,
			`{"output":[{"type":"reasoning","id":"rs_7"}]}`,
			"data: {\"type\":\"response.output_item.done\",\"output_index\":0,\"item\":{\"type\":\"reasoning\",\"id\":\"rs_7\"}}\n\n", "rs_7",
			`{"model":"m","input":[{"type":"item_reference","id":"ID"}]}`,
		},
		{
			"a container of OpenAI", v1alpha1.AIDialectOpenAI, "/v1/responses",
			`{"model":"m","input":"a"}`,
			`{"output":[{"type":"code_interpreter_call","container_id":"cntr_7"}]}`,
			"data: {\"type\":\"response.output_item.done\",\"output_index\":0,\"item\":{\"type\":\"code_interpreter_call\",\"container_id\":\"cntr_7\"}}\n\n", "cntr_7",
			`{"model":"m","input":"b","tools":[{"type":"code_interpreter","container":"ID"}]}`,
		},
		{
			"the audio of an answer", v1alpha1.AIDialectOpenAI, "/v1/chat/completions",
			`{"model":"m","messages":[{"role":"user","content":"a"}]}`,
			`{"choices":[{"message":{"audio":{"id":"audio_7"}}}]}`,
			"data: {\"choices\":[{\"index\":0,\"delta\":{\"audio\":{\"id\":\"audio_7\"}}}]}\n\n", "audio_7",
			`{"model":"m","messages":[{"role":"assistant","audio":{"id":"ID"}},{"role":"user","content":"b"}]}`,
		},
		{
			"a container of Anthropic", v1alpha1.AIDialectAnthropic, "/v1/messages",
			`{"model":"m","max_tokens":9,"messages":[{"role":"user","content":"a"}]}`,
			`{"container":{"id":"container_7"}}`,
			"event: message_delta\ndata: {\"type\":\"message_delta\",\"delta\":{\"container\":{\"id\":\"container_7\"}}}\n\n", "container_7",
			`{"model":"m","max_tokens":9,"container":"ID","messages":[{"role":"user","content":"b"}]}`,
		},
	} {
		t.Run(c.name, func(t *testing.T) {
			read := func(body string) *dialect.Request {
				r, err := dialect.Decode(c.dialect, dialect.Input{Method: "POST", Path: c.path, Body: []byte(body)}, dialect.Options{})
				if err != nil {
					t.Fatal(err)
				}
				return r
			}
			format := read(c.ask).Format()
			o := dialect.AnswerOptions{Tag: k.Tagger("acme", "prod")}
			tagged := c.id + k.Tagger("acme", "prod")(c.id)

			e, err := dialect.NewReader(format, dialect.FramingNone, o).Read([]byte(c.answer))
			if err != nil {
				t.Fatal(err)
			}
			whole, err := e.Bytes()
			if want := strings.Replace(c.answer, c.id, tagged, 1); err != nil || string(whole) != want {
				t.Errorf("the client reads %s, %v, want %s", whole, err, want)
			}
			if got := dialect.NewScanner(format, o).Feed([]byte(c.answer)); !bytes.Equal(got, whole) {
				t.Errorf("a Scanner sends %s, want %s", got, whole)
			}
			format.Stream = true
			if e, err = dialect.NewReader(format, dialect.FramingSSE, o).Read([]byte(c.event)); err != nil {
				t.Fatal(err)
			}
			if got, err := e.Bytes(); err != nil || string(got) != strings.Replace(c.event, c.id, tagged, 1) {
				t.Errorf("the client reads the event %s, %v", got, err)
			}

			body := strings.Replace(c.next, "ID", tagged, 1)
			r := read(body)
			provider, ids, err := k.Resolve("acme", []string{"other", "prod"}, r)
			if err != nil || provider != "prod" {
				t.Fatalf("Resolve = %q, %v", provider, err)
			}
			call, err := r.Call(nil, dialect.Attempt{Provider: &v1alpha1.AIProviderSpec{Dialect: c.dialect}, Model: "m", StoredIDs: ids})
			if want := strings.Replace(c.next, "ID", c.id, 1); err != nil || string(call.Body) != want {
				t.Errorf("the provider reads %s, %v, want %s", call.Body, err, want)
			}
			if _, _, err := k.Resolve("globex", []string{"other", "prod"}, read(body)); err == nil {
				t.Error("another caller uses the ID")
			}
		})
	}
}

// BenchmarkResolve is a request with the output items of a long conversation.
func BenchmarkResolve(b *testing.B) {
	k := newKeeper(b, testKey)
	tag := k.Tagger("acme", "prod")
	items := make([]string, 1000)
	for i := range items {
		id := "rs_" + strings.Repeat("a", i%50)
		items[i] = `{"type":"item_reference","id":"` + id + tag(id) + `"}`
	}
	r := decode(b, `{"model":"m","input":[`+strings.Join(items, ",")+`]}`)
	b.ReportAllocs()
	for b.Loop() {
		if _, _, err := k.Resolve("acme", []string{"other", "prod"}, r); err != nil {
			b.Fatal(err)
		}
	}
}
