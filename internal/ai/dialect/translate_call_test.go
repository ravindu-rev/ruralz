// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package dialect

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/ravindu-rev/ruralz/pkg/config/v1alpha1"
)

// describeCall returns everything of a call as a text, its body indented.
func describeCall(t *testing.T, c *Call) string {
	t.Helper()
	var out bytes.Buffer
	fmt.Fprintf(&out, "%s %s", c.Method, c.Path)
	if c.Query != "" {
		out.WriteString("?" + c.Query)
	}
	out.WriteByte('\n')
	for _, name := range slices.Sorted(maps.Keys(c.Header)) {
		for _, v := range c.Header[name] {
			fmt.Fprintf(&out, "%s: %s\n", name, v)
		}
	}
	if c.DroppedMarkers > 0 {
		fmt.Fprintf(&out, "(%d markers dropped)\n", c.DroppedMarkers)
	}
	show := func(text []byte) {
		if err := json.Indent(&out, text, "", "  "); err != nil {
			t.Fatal(err)
		}
		out.WriteByte('\n')
	}
	if c.Body != nil {
		show(c.Body)
	}
	if c.Echo != nil {
		out.WriteString("(the answer repeats)\n")
		show(echoOf(c))
	}
	return out.String()
}

// TestTranslatedCalls sends whole requests to every dialect and compares all of
// each call with a golden file: path, query, header fields and body, and what the
// answer repeats of the request. Of the client's header fields only the betas that
// the operator allows go on.
func TestTranslatedCalls(t *testing.T) {
	header := http.Header{
		"Authorization":  {"Bearer client"},
		"Anthropic-Beta": {"context-1m-2025-08-07, files-api-2025-04-14"},
		"User-Agent":     {"client/1.0"},
		"X-Trace":        {"7"},
	}
	limit := int64(500)
	for name, path := range map[string]string{
		"conversation": chatPath, "structured": chatPath, "functions": chatPath, "agent": responsesPath,
	} {
		t.Run(name, func(t *testing.T) {
			in := Input{Method: "POST", Path: path, Body: readTestdata(t, "facade", name+".json")}
			r, err := DecodeFacade(in, Options{})
			if err != nil {
				t.Fatal(err)
			}
			var out strings.Builder
			for _, to := range targets() {
				a := Attempt{
					Provider:  &v1alpha1.AIProviderSpec{Dialect: to.dialect, AllowedBetas: []string{"context-1m-2025-08-07"}},
					Model:     to.model,
					OutputCap: r.CapOutput(&limit),
				}
				fmt.Fprintf(&out, "== %s\n", to.dialect)
				c, err := r.Call(header, a)
				var refusal *Refusal
				if errors.As(err, &refusal) {
					fmt.Fprintf(&out, "%v\n\n", err)
					continue
				} else if err != nil {
					t.Fatal(err)
				}
				out.WriteString(describeCall(t, c) + "\n")
			}
			golden(t, []byte(out.String()), "facade", name+".calls.txt")
		})
	}
}

// TestModelListCalls: the façade asks every provider that lists its models for
// as many of them as it lists at once.
func TestModelListCalls(t *testing.T) {
	want := map[v1alpha1.AIDialect]string{
		v1alpha1.AIDialectOpenAI:    "GET /v1/models\n",
		v1alpha1.AIDialectAnthropic: "GET /v1/models?limit=1000\nAccept: application/json\nAnthropic-Version: 2023-06-01\n",
		v1alpha1.AIDialectGemini:    "GET /v1beta/models?pageSize=1000\nAccept: application/json\n",
		v1alpha1.AIDialectBedrock:   "RZ-AI-002: path asks for the models, which dialect bedrock does not list",
		v1alpha1.AIDialectMistral:   "GET /v1/models\nAccept: application/json\n",
		v1alpha1.AIDialectOllama:    "GET /v1/models\nAccept: application/json\n",
	}
	for _, to := range targets() {
		_, c, err := facadeCall("/v1/models", "", to, nil)
		got := ""
		if err != nil {
			got = err.Error()
		} else {
			got = describeCall(t, c)
		}
		if got != want[to.dialect] {
			t.Errorf("%s: %q, want %q", to.dialect, got, want[to.dialect])
		}
	}
}

// TestAppendModels: the Node lists the models that it offers in the format of
// OpenAI.
func TestAppendModels(t *testing.T) {
	at := time.Unix(1_700_000_000, 0)
	got, err := AppendModels([]byte("x"), []string{"assistant", `a "b"`}, at)
	want := `x{"object":"list","data":[{"id":"assistant","object":"model","created":1700000000,"owned_by":"ruralz"},` +
		`{"id":"a \"b\"","object":"model","created":1700000000,"owned_by":"ruralz"}]}`
	if err != nil || string(got) != want {
		t.Errorf("AppendModels = %s, %v, want %s", got, err, want)
	}
	if got, err = AppendModels(nil, nil, at); err != nil || string(got) != `{"object":"list","data":[]}` {
		t.Errorf("AppendModels of nothing = %s, %v", got, err)
	}
	if _, err = AppendModels(nil, []string{"\xff"}, at); err == nil {
		t.Error("a name that is no UTF-8 passes")
	}
}

// TestEmbeddingsCall: the Node asks for the vectors of its own texts in the
// format of every dialect, and no provider may embed the start of a text for all of
// it.
func TestEmbeddingsCall(t *testing.T) {
	for _, to := range targets() {
		a := Attempt{Provider: &v1alpha1.AIProviderSpec{Dialect: to.dialect}, Model: "embed-7"}
		c, err := EmbeddingsCall(a, []string{"Hi", `say "x"`}, 256)
		want := map[v1alpha1.AIDialect]string{
			v1alpha1.AIDialectOpenAI:  `/v1/embeddings {"model":"embed-7","input":["Hi","say \"x\""],"dimensions":256}`,
			v1alpha1.AIDialectGemini:  `/v1beta/models/embed-7:batchEmbedContents {"requests":[{"model":"models/embed-7","content":{"parts":[{"text":"Hi"}]},"embedContentConfig":{"autoTruncate":false,"outputDimensionality":256}},{"model":"models/embed-7","content":{"parts":[{"text":"say \"x\""}]},"embedContentConfig":{"autoTruncate":false,"outputDimensionality":256}}]}`,
			v1alpha1.AIDialectMistral: `/v1/embeddings {"model":"embed-7","input":["Hi","say \"x\""],"encoding_format":"float","output_dimension":256}`,
			v1alpha1.AIDialectOllama:  `/api/embed {"model":"embed-7","input":["Hi","say \"x\""],"truncate":false,"dimensions":256}`,
		}[to.dialect]
		var refusal *Refusal
		if want == "" {
			if !errors.As(err, &refusal) {
				t.Errorf("%s: %v, want a refusal", to.dialect, err)
			}
			continue
		}
		if err != nil {
			t.Errorf("%s: %v", to.dialect, err)
		} else if got := c.Path + " " + string(c.Body); got != want {
			t.Errorf("%s: %s\nwant %s", to.dialect, got, want)
		}
		if c, err = EmbeddingsCall(a, []string{"Hi"}, 0); err != nil || strings.Contains(strings.ToLower(string(c.Body)), "dimension") {
			t.Errorf("%s: %v and the dimensions of the model are asked for", to.dialect, err)
		}
		if to.dialect == v1alpha1.AIDialectGemini {
			// Only the answer for one text says what it has used.
			want := `/v1beta/models/embed-7:embedContent {"model":"models/embed-7","content":{"parts":[{"text":"Hi"}]},"embedContentConfig":{"autoTruncate":false}}`
			if got := c.Path + " " + string(c.Body); got != want {
				t.Errorf("%s: for one text %s\nwant %s", to.dialect, got, want)
			}
		}
		a.MaxBody = 20
		var size *SizeError
		if _, err = EmbeddingsCall(a, []string{"Hi"}, 0); !errors.As(err, &size) {
			t.Errorf("%s: with a limit of 20 bytes: %v", to.dialect, err)
		}
	}
}

// TestPromptCacheKeys: the key that keeps callers apart goes to the dialects
// that have a field for it, in place of the client's.
func TestPromptCacheKeys(t *testing.T) {
	const mine = `"prompt_cache_key":"k-1"`
	for _, to := range targets() {
		for _, r := range []struct{ path, body string }{
			{chatPath, cell{}.body()},
			{chatPath, cell{fields: mine}.body()},
			{responsesPath, wish{}.body()},
			{responsesPath, wish{fields: mine}.body()},
		} {
			_, c, err := facadeCall(r.path, r.body, to, func(a *Attempt) { a.PromptCacheKey = "of-the-caller" })
			if err != nil {
				t.Fatal(err)
			}
			takes := to.dialect == v1alpha1.AIDialectOpenAI || to.dialect == v1alpha1.AIDialectMistral
			if got := strings.Contains(string(c.Body), `"prompt_cache_key":"of-the-caller"`); got != takes || strings.Contains(string(c.Body), "k-1") {
				t.Errorf("%s: %s", to.dialect, c.Body)
			}
			// What the answer repeats is the key of the client.
			if strings.Contains(string(c.Echo), "of-the-caller") || c.Echo != nil && strings.Contains(r.body, mine) != strings.Contains(string(c.Echo), mine) {
				t.Errorf("%s: the answer says %s", to.dialect, c.Echo)
			}
		}
	}
}

// TestMarkersOfTheFacade: explicit markers reach the models that have them, and
// no others. The number of lost ones is counted, unless the configuration of
// the model switches markers off.
func TestMarkersOfTheFacade(t *testing.T) {
	const top = `"cache_control":{"type":"ephemeral"}`
	bodies := map[string]string{
		chatPath:      cell{"", top, user(`{"type":"text","text":"Hi","cache_control":{"type":"ephemeral","ttl":"1h"}}`)}.body(),
		responsesPath: wish{"", top, shows(`{"type":"input_text","text":"Hi","cache_control":{"type":"ephemeral","ttl":"1h"}}`)}.body(),
	}
	for _, c := range []struct {
		target
		off     bool
		sent    int
		dropped int
	}{
		{targets()[0], false, 0, 2},
		{targets()[0], true, 0, 0},
		{targets()[1], false, 2, 0},
		{targets()[1], true, 0, 0},
		{targets()[2], false, 0, 2},
		{targets()[2], true, 0, 0},
		{targets()[3], false, 2, 0},
		{targets()[3], true, 0, 0},
		{target{v1alpha1.AIDialectBedrock, "amazon.nova-pro-v1:0"}, false, 0, 2},
		{targets()[4], false, 0, 2},
		{targets()[5], false, 0, 2},
	} {
		for path, body := range bodies {
			_, call, err := facadeCall(path, body, c.target, func(a *Attempt) { a.DisablePromptCache = c.off })
			if err != nil {
				t.Fatal(err)
			}
			sent := strings.Count(string(call.Body), "cache_control") + strings.Count(string(call.Body), "cachePoint")
			if sent != c.sent || call.DroppedMarkers != c.dropped {
				t.Errorf("%s, switched off %v, %s: %d markers sent and %d dropped, want %d and %d: %s", c.model, c.off, path, sent, call.DroppedMarkers, c.sent, c.dropped, call.Body)
			}
		}
	}
}

// TestThoughtSignatures: from Gemini 3 on the first call of every step in the
// turn at hand has a thought signature, a stand-in where the client has none.
// Steps of earlier turns, further calls and older models need none.
func TestThoughtSignatures(t *testing.T) {
	const (
		two = `{"role":"assistant","tool_calls":[{"id":"c1","type":"function","function":{"name":"f"}},{"id":"c2","type":"function","function":{"name":"f"}}]},` +
			`{"role":"tool","tool_call_id":"c1","content":"1"},{"role":"tool","tool_call_id":"c2","content":"2"}`
		signed = `{"role":"assistant","tool_calls":[{"id":"c3","type":"function","function":{"name":"f"},"extra_content":{"google":{"thought_signature":"c2ln"}}}]},` +
			`{"role":"tool","tool_call_id":"c3","content":"3"}`
	)
	body := cell{fields: tools, messages: saysHi + "," + two + "," + saysHi + "," + two + "," + signed + "," + two}.body()
	for model, want := range map[string][]string{
		"gemini-3.5-flash": {"", "", noSignature, "", "c2ln", noSignature, ""},
		"gemini-2.5-flash": {"", "", "", "", "c2ln", "", ""},
		"gemini-1.5-pro":   {"", "", "", "", "c2ln", "", ""},
		"tuned-model-7":    {"", "", noSignature, "", "c2ln", noSignature, ""},
	} {
		_, c, err := facadeCall("/v1/chat/completions", body, target{v1alpha1.AIDialectGemini, model}, nil)
		if err != nil {
			t.Fatal(err)
		}
		var sent struct {
			Contents []struct {
				Parts []struct {
					FunctionCall     *struct{}
					ThoughtSignature string
				}
			}
		}
		if err = json.Unmarshal(c.Body, &sent); err != nil {
			t.Fatal(err)
		}
		var got []string
		for _, content := range sent.Contents {
			for _, p := range content.Parts {
				if p.FunctionCall != nil {
					got = append(got, p.ThoughtSignature)
				}
			}
		}
		if !slices.Equal(got, want) {
			t.Errorf("%s: %q, want %q", model, got, want)
		}
	}
}

// TestCallIDs: the ID of a call that a dialect does not take gives way to
// another one, the same for the call and its result and in every later request
// of the conversation, and other IDs to other ones. One that it takes stays.
func TestCallIDs(t *testing.T) {
	long := strings.Repeat("x", 65)
	for _, c := range []struct {
		dialect v1alpha1.AIDialect
		id      string
		stays   bool
	}{
		{v1alpha1.AIDialectAnthropic, "toolu_01-a", true},
		{v1alpha1.AIDialectAnthropic, long[:64], true},
		{v1alpha1.AIDialectAnthropic, long, false},
		{v1alpha1.AIDialectAnthropic, "functions.f:0", false},
		{v1alpha1.AIDialectAnthropic, "", false},
		{v1alpha1.AIDialectBedrock, "tooluse_7", true},
		{v1alpha1.AIDialectBedrock, "a b", false},
		{v1alpha1.AIDialectGemini, "functions.f:0", true},
		{v1alpha1.AIDialectMistral, "D681PevKs", true},
		{v1alpha1.AIDialectMistral, "D681Pev-s", false},
		{v1alpha1.AIDialectMistral, "call_1", false},
		{v1alpha1.AIDialectOllama, "functions.f:0", true},
	} {
		f := &form{to: Endpoint{Dialect: c.dialect}}
		fit := func(id string) string { return string(f.fit([]byte(id))) }
		got := fit(c.id)
		if (got == c.id) != c.stays || got != fit(c.id) || got != fit(got) {
			t.Errorf("%s takes %q as %q, and that as %q", c.dialect, c.id, got, fit(got))
		}
		if !c.stays && got == fit(c.id+"0") {
			t.Errorf("%s: another ID than %q becomes %q as well", c.dialect, c.id, got)
		}
		if c.id == "" {
			continue
		}
		// An ID is what it reads as, however the client spells it.
		spelled := fmt.Sprintf(`\u%04x`, c.id[0]) + c.id[1:]
		if again := fit(spelled); c.stays && again != spelled || !c.stays && again != got {
			t.Errorf("%s takes %s as %q, and %q as %q", c.dialect, spelled, again, c.id, got)
		}
	}
	const (
		call = `{"role":"assistant","tool_calls":[{"id":"a.b","type":"function","function":{"name":"f"}}]},{"role":"tool","tool_call_id":"a.b","content":"1"}`
		item = `{"type":"function_call","call_id":"a.b","name":"f","arguments":""},{"type":"function_call_output","call_id":"a.b","output":"1"}`
	)
	for path, bodies := range map[string][2]string{
		chatPath:      {cell{fields: tools, messages: saysHi + "," + call}.body(), cell{fields: tools, messages: saysHi + "," + call + "," + saysHi}.body()},
		responsesPath: {wish{fields: twoTools, input: userHi + "," + item}.body(), wish{fields: twoTools, input: userHi + "," + item + "," + userHi}.body()},
	} {
		for _, to := range targets()[1:] {
			short, err := facadeCallOf(path, bodies[0], to, nil)
			if err != nil {
				t.Fatal(err)
			}
			long, err := facadeCallOf(path, bodies[1], to, nil)
			if err != nil {
				t.Fatal(err)
			}
			id := (&form{to: Endpoint{Dialect: to.dialect}}).fit([]byte("a.b"))
			if n := bytes.Count(short.Body, id); n != 2 || bytes.Count(long.Body, id) != 2 {
				t.Errorf("%s, %s: %q is there %d times in %s\nand %s", to.dialect, path, id, n, short.Body, long.Body)
			}
		}
	}
}
