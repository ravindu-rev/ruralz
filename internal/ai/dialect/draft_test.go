// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package dialect

import (
	"bytes"
	"errors"
	"fmt"
	"iter"
	"regexp"
	"slices"
	"strings"
	"testing"

	"github.com/ravindu-rev/ruralz/internal/jsonval"
	"github.com/ravindu-rev/ruralz/pkg/config/v1alpha1"
)

// Tests for what a body counts as before a step of a composition has made its request
// of it (docs/architecture/06-ai-llm-gateway.md "Several models in one Route").

// draft returns the one operation of the fixture.
func (f fixture) draft(tb testing.TB) Draft {
	tb.Helper()
	of := Drafts(f.dialect, f.facade, f.path)
	if len(of) != 1 {
		tb.Fatalf("the path %s is of the operations %+v, want one", f.path, of)
	}
	return of[0]
}

// tally is what a body counts as: each of its texts, and the parts of a size of their
// own.
type tally struct {
	texts         []string
	media, tokens int64
}

// counted returns what the parts of r count as, with the texts of pieces.
func counted(pieces iter.Seq2[[]byte, bool], r *Request) tally {
	var out tally
	text := ""
	for piece, end := range pieces {
		if text += string(piece); end {
			out.texts, text = append(out.texts, text), ""
		}
	}
	if text != "" {
		out.texts = append(out.texts, text+" (without an end)")
	}
	for _, p := range r.Parts {
		switch p.Kind {
		case KindMedia:
			out.media++
		case KindTokens:
			out.tokens += p.Tokens
		default:
		}
	}
	return out
}

func (c tally) String() string {
	return fmt.Sprintf("%q, %d media, %d tokens", c.texts, c.media, c.tokens)
}

// asSet returns body as a transform.request writes it that sets its model, or leaves it
// alone for nil, and false for a body that is no JSON object.
func asSet(tb testing.TB, body []byte, model any) ([]byte, bool) {
	tb.Helper()
	v, _, err := jsonval.Decode(body, jsonval.Options{})
	o, ok := v.(*jsonval.Object)
	if err != nil || !ok {
		return nil, false
	}
	if model != nil {
		o.Set("model", model)
	}
	e := jsonval.Encoder{Options: jsonval.EncodeOptions{Order: jsonval.OrderInsertion}}
	out, err := e.Append(nil, o)
	if err != nil {
		tb.Fatal(err)
	}
	return out, true
}

// TestDrafts: the path of a step says which operation its body is for, one that nobody
// knows leaves all of the dialect, and one of no operation with a body leaves none.
func TestDrafts(t *testing.T) {
	const (
		openai    = v1alpha1.AIDialectOpenAI
		anthropic = v1alpha1.AIDialectAnthropic
		gemini    = v1alpha1.AIDialectGemini
		bedrock   = v1alpha1.AIDialectBedrock
		mistral   = v1alpha1.AIDialectMistral
		ollama    = v1alpha1.AIDialectOllama
	)
	for _, c := range []struct {
		dialect v1alpha1.AIDialect
		facade  bool
		path    string
		want    string
	}{
		{openai, false, "", "Chat Completions generate, Chat Completions embed, Responses generate"},
		{openai, true, "", "Chat Completions generate, Chat Completions embed, Responses generate"},
		{mistral, false, "", "Chat Completions generate, Chat Completions embed"},
		{anthropic, false, "", "Anthropic Messages generate"},
		{gemini, false, "", "Gemini generate, Gemini embed"},
		{bedrock, false, "", "Bedrock Converse generate, Bedrock InvokeModel generate"},
		{ollama, false, "", "Ollama generate, Ollama embed"},
		{"", false, "", ""},

		{openai, false, chatPath, "Chat Completions generate"},
		{openai, false, embedPath, "Chat Completions embed"},
		{openai, false, responsesPath, "Responses generate"},
		{openai, true, chatPath, "Chat Completions generate"},
		{openai, true, embedPath, "Chat Completions embed"},
		{openai, true, responsesPath, "Responses generate"},
		{mistral, false, chatPath, "Chat Completions generate"},
		{mistral, false, responsesPath, ""},
		{anthropic, false, messagesPath, "Anthropic Messages generate"},
		{gemini, false, geminiPath, "Gemini generate"},
		{gemini, false, "/v1/models/m:streamGenerateContent", "Gemini generate"},
		{gemini, false, "/v1/models/a%2Fb%3AembedContent", "Gemini embed"},
		{bedrock, false, conversePath, "Bedrock Converse generate"},
		{bedrock, false, "/model/arn%3Aaws/converse-stream", "Bedrock Converse generate"},
		{bedrock, false, invokePath, "Bedrock InvokeModel generate"},
		{bedrock, false, "/model/arn%3Aaws/invoke-with-response-stream", "Bedrock InvokeModel generate"},
		{ollama, false, ollamaPath, "Ollama generate"},
		{ollama, false, ollamaEmbed, "Ollama embed"},

		{openai, false, "/v1/models", ""},
		{anthropic, false, chatPath, ""},
		{gemini, false, "/v1beta/models/m:countTokens", ""},
		{ollama, false, "/compare", ""},
	} {
		t.Run(fmt.Sprintf("%s %t %s", c.dialect, c.facade, c.path), func(t *testing.T) {
			var got []string
			for _, d := range Drafts(c.dialect, c.facade, c.path) {
				if d.endpoint.Dialect != c.dialect || d.facade != c.facade || d.Generates() != (d.endpoint.Operation == OpGenerate) {
					t.Errorf("the draft %+v is of another surface", d)
				}
				got = append(got, d.endpoint.API.String()+" "+d.endpoint.Operation.String())
			}
			if strings.Join(got, ", ") != c.want {
				t.Errorf("the operations are %q, want %q", got, c.want)
			}
		})
	}
}

// TestDraftReadsARequest: a draft finds in the request of every operation what the
// decoder finds in it, with the model of the client and without one.
func TestDraftReadsARequest(t *testing.T) {
	model := regexp.MustCompile(`"model" ?: *"(models/)?(assistant|vectors)"`)
	for _, f := range fixtures() {
		t.Run(f.name, func(t *testing.T) {
			sent := f.body(t)
			if f.dialect != v1alpha1.AIDialectBedrock && len(model.FindAll(sent, -1)) != 1 {
				t.Fatal("the fixture does not name one model")
			}
			r, err := f.decode(sent)
			if err != nil {
				t.Fatal(err)
			}
			want := counted(r.Pieces(), r)
			if len(want.texts)+int(want.media+want.tokens) == 0 {
				t.Fatal("the fixture holds nothing that counts")
			}
			for name, body := range map[string][]byte{
				"as it is":        sent,
				"without a model": model.ReplaceAll(sent, []byte(`"model":null`)),
			} {
				d, err := f.draft(t).Decode(body, Options{})
				if err != nil {
					t.Fatalf("%s: %v", name, err)
				}
				if got := counted(d.Pieces(), d); got.String() != want.String() {
					t.Errorf("%s: a draft finds\n%s\nand the decoder\n%s", name, got, want)
				}
				if d.Rest() <= 0 || d.Rest() >= int64(len(body)) {
					t.Errorf("%s: %d of %d bytes are left", name, d.Rest(), len(body))
				}
			}
		})
	}
}

// TestDraftTakesWhatATransformMends: what the decoder refuses is no fault of a draft, for
// a transform may set it before the step sends the body. No part of it is left out. Only
// what no transform can read is refused: a body that is not strict JSON, or no object.
func TestDraftTakesWhatATransformMends(t *testing.T) {
	refusedToo := []string{
		"no JSON", "no object", "two documents", "invalid UTF-8", "nesting past 64", "a name twice", "a name twice, once escaped",
		"a name twice in an unknown field",
	}
	for _, c := range refusals() {
		t.Run(c.name, func(t *testing.T) {
			f := fixture{dialect: c.dialect, path: c.path}
			r, err := f.draft(t).Decode([]byte(c.body), Options{})
			if slices.Contains(refusedToo, c.name) {
				checkRefusal(t, err, "")
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			checkRest(t, &r.Content)
		})
	}
	for name, c := range map[string]struct {
		fixture
		body, want string
	}{
		"messages that are no list": {
			fixture{dialect: v1alpha1.AIDialectOpenAI, path: chatPath}, `{"messages":{"role":"user","content":"Hi","n":[7,null]}}`, `["role" "user" "content" "Hi" "n" "7"], 0 media, 0 tokens`,
		},
		"a name in another case": {
			fixture{dialect: v1alpha1.AIDialectAnthropic, path: messagesPath}, `{"System":"Be brief."}`, `["System" "Be brief."], 0 media, 0 tokens`,
		},
		"a model of another kind": {
			fixture{dialect: v1alpha1.AIDialectOpenAI, path: chatPath}, `{"model":{"a":"b"},"messages":[{"content":"Hi"}]}`, `["Hi"], 0 media, 0 tokens`,
		},
		"both names of a field": {
			fixture{dialect: v1alpha1.AIDialectGemini, path: geminiPath}, `{"systemInstruction":{"parts":{"text":"a"}},"system_instruction":{"parts":{"text":"b"}}}`, `["a" "b"], 0 media, 0 tokens`,
		},
		"another model than that of the path": {
			fixture{dialect: v1alpha1.AIDialectGemini, path: geminiPath}, `{"model":"models/other","contents":{"parts":{"text":"a"}}}`, `["a"], 0 media, 0 tokens`,
		},
		"two members of an object that takes one": {
			fixture{dialect: v1alpha1.AIDialectBedrock, path: conversePath}, `{"messages":[{"content":[{"text":"a","image":{"source":{"bytes":"aaaa"}}}]}]}`, `["a" "source" "bytes" "aaaa"], 0 media, 0 tokens`,
		},
		"tokens that are none": {
			fixture{dialect: v1alpha1.AIDialectOpenAI, path: embedPath}, `{"input":[[1,"x"],{"a":2},3]}`, `["x"], 0 media, 3 tokens`,
		},
	} {
		t.Run(name, func(t *testing.T) {
			if _, err := c.decode([]byte(c.body)); err == nil {
				t.Fatal("the decoder takes the body")
			}
			r, err := c.draft(t).Decode([]byte(c.body), Options{})
			if err != nil {
				t.Fatal(err)
			}
			if got := counted(r.Pieces(), r).String(); got != c.want {
				t.Errorf("the body counts as %s, want %s", got, c.want)
			}
			checkRest(t, &r.Content)
		})
	}
}

// TestDraftIsBounded: a draft takes the memory of a decode, within its bound.
func TestDraftIsBounded(t *testing.T) {
	d := fixture{dialect: v1alpha1.AIDialectOpenAI, path: chatPath}.draft(t)
	body := []byte(`{"messages":[` + strings.Repeat(`{"role":"user","content":"Hi"},`, 5000) + `null]}`)
	r, cost, err := decodeCounted(t, d.endpoint, false, bytes.Replace(body, []byte(`null]`), []byte(`{}],"model":"m"`), 1))
	if err != nil {
		t.Fatal(err)
	}
	if len(r.Parts) != 5000 {
		t.Fatalf("the body has %d parts, want 5000", len(r.Parts))
	}
	if _, err := d.Decode(body, Options{MaxCost: cost}); err != nil {
		t.Errorf("with a bound of what a decode takes: %v", err)
	}
	if _, err := d.Decode(body, Options{MaxCost: cost / 2}); !errors.Is(err, jsonval.ErrTooLarge) {
		t.Errorf("with half of that: %v, want %v", err, jsonval.ErrTooLarge)
	}
}

// checkRest checks that Rest is the size of all bytes of the body that are in no text of
// Pieces, no medium and no list of token IDs.
func checkRest(t *testing.T, c *Content) {
	t.Helper()
	left := len(c.Body)
	seen := make([]bool, len(c.Body))
	see := func(s Span) {
		for i := s.Start; i < s.End; i++ {
			if !seen[i] {
				seen[i] = true
				left--
			}
		}
	}
	for i, p := range c.Parts {
		switch {
		case p.Repeat || p.Kind == KindReference:
		case p.Kind == KindOther:
			for _, text := range c.Texts {
				if int(text.Part) == i {
					see(text.Span)
				}
			}
		case p.Kind == KindTokens:
			if _, _, err := jsonval.Decode(c.Raw(p.Value), jsonval.Options{MaxDepth: 1}); err == nil && !bytes.Contains(c.Raw(p.Value), []byte(`"`)) {
				see(p.Value)
			}
		case p.Kind == KindMedia:
			see(p.Value)
		default:
			see(p.Value)
			see(p.Name)
		}
	}
	if rest := c.Rest(); rest != int64(left) {
		t.Fatalf("Rest = %d of %d bytes, want %d", rest, len(c.Body), left)
	}
}

// TestRest: what a body holds beside its texts, its media and its token IDs is left:
// numbers and literals among the arguments of a tool are text like the rest of these,
// and those of a member that the API does not know are not.
func TestRest(t *testing.T) {
	const (
		openai    = v1alpha1.AIDialectOpenAI
		anthropic = v1alpha1.AIDialectAnthropic
	)
	for _, c := range []struct {
		name    string
		dialect v1alpha1.AIDialect
		path    string
		body    string
		// of are the values and the names that count.
		of []string
	}{
		{"nothing", openai, chatPath, `{}`, nil},
		{"settings", openai, chatPath, `{ "model" : "m", "stream": true, "max_tokens" :16, "temperature":0.5 }`, nil},
		{"a message", openai, chatPath, `{"messages":[{"role":"user","content":"Hi \u0041"}]}`, []string{`"Hi \u0041"`}},
		{"an unknown member", openai, chatPath, `{"metadata":{"a":[null,true,-1.5,[],{}],"b":"c"}}`, []string{`"metadata"`, `"a"`, `-1.5`, `"b"`, `"c"`}},
		{"the input of a tool", anthropic, messagesPath, `{"messages":[{"role":"assistant","content":[{"type":"tool_use","id":"t","name":"f","input": {"a": [null, 1]} }]}]}`, []string{`"f"`, `{"a": [null, 1]}`}},
		{"a tool", anthropic, messagesPath, `{"tools":[{"name":"f","input_schema":{"type":"object"}}]}`, []string{`{"name":"f","input_schema":{"type":"object"}}`}},
		{
			"results of one tool", openai, chatPath, `{"messages":[{"role":"tool","name":"f","tool_call_id":"c","content":[{"type":"text","text":"a"},{"type":"text","text":"b"}]}]}`, []string{`"f"`, `"a"`, `"b"`},
		},
		{"an image", openai, chatPath, `{"messages":[{"role":"user","content":[{"type":"image_url","image_url":{"url":"data:,x"}}]}]}`, []string{`"data:,x"`}},
		{"an image by reference", openai, chatPath, `{"messages":[{"role":"user","content":[{"type":"image_url","image_url":{"url":"https://a.test/b"}}]}]}`, nil},
		{"token IDs", openai, embedPath, `{"input":[[15339, 1917],[30]]}`, []string{`[15339, 1917]`, `[30]`}},
		{"a list of token IDs", openai, embedPath, `{"input":[15339, 1917]}`, []string{`[15339, 1917]`}},
		{"token IDs beside texts", openai, embedPath, `{"input":["a", 15339, [30], 1917]}`, []string{`"a"`, `[30]`}},
		{"probabilities, which repeat a text", openai, responsesPath, `{"input":[{"role":"assistant","content":[{"type":"output_text","text":"ab","logprobs":[{"token":"a b"}]}]}]}`, []string{`"ab"`}},
	} {
		t.Run(c.name, func(t *testing.T) {
			r, err := fixture{dialect: c.dialect, path: c.path}.draft(t).Decode([]byte(c.body), Options{})
			if err != nil {
				t.Fatal(err)
			}
			want := len(c.body)
			for _, s := range c.of {
				if !strings.Contains(c.body, s) {
					t.Fatalf("the body has no %s", s)
				}
				want -= len(s)
			}
			if got := r.Rest(); got != int64(want) {
				t.Errorf("Rest = %d, want %d", got, want)
			}
			checkRest(t, &r.Content)
		})
	}
}

// TestSize: the size of the text that counts as input is that of its strings in the body, and
// media, token IDs and settings are no part of it.
func TestSize(t *testing.T) {
	for _, c := range []struct {
		name, path, body string
		// of are the strings and the numbers that count.
		of []string
	}{
		{"nothing", chatPath, `{"model":"m","temperature":1}`, nil},
		{
			"a chat", chatPath,
			`{"messages":[{"role":"user","content":[{"type":"text","text":"Hi \u0041"},{"type":"image_url","image_url":{"url":"data:,xxxxxxxx"}}]},` +
				`{"role":"tool","name":"f","tool_call_id":"c","content":"ab"}],"metadata":{"a":[1,"b",null]}}`,
			[]string{`"Hi \u0041"`, `"f"`, `"ab"`, `"metadata"`, `"a"`, `1`, `"b"`},
		},
		{"a tool", chatPath, `{"tools":[{"type":"function","function":{"name":"f","parameters":{"type": "object"}}}]}`, []string{`{"type":"function","function":{"name":"f","parameters":{"type": "object"}}}`}},
		{"embeddings", embedPath, `{"input":["ab",[15339,1917],"c"]}`, []string{`"ab"`, `"c"`}},
	} {
		t.Run(c.name, func(t *testing.T) {
			r, err := fixture{dialect: v1alpha1.AIDialectOpenAI, path: c.path}.draft(t).Decode([]byte(c.body), Options{})
			if err != nil {
				t.Fatal(err)
			}
			if got, want := r.Size(), int64(len(strings.Join(c.of, ""))); got != want {
				t.Errorf("Size = %d, want %d", got, want)
			}
		})
	}
}

// TestForms: a value that counts as it is written counts in the form of a transform too,
// where that is another one.
func TestForms(t *testing.T) {
	tool := func(definition string) string { return `{ "tools": [ ` + definition + ` ], "system": "a\u0062" }` }
	long := strings.Repeat("x", pieceBytes+1)
	for _, c := range []struct {
		name, body string
		// want is the definition in the second form, and "" where there is none.
		want string
	}{
		{"no value of this kind", `{ "system": "\u0061" }`, ""},
		{"compact", tool(`{"name":"f\n","strict":true,"input_schema":{"a":[1,-2.50,null,{},[]]}}`), ""},
		{"with space", tool(`{ "name" : "f", "input_schema" : { "a" : [ 1 , [ ] , { } , true ] } }`), `{"name":"f","input_schema":{"a":[1,[],{},true]}}`},
		{"with escapes", tool(`{"name":"\u0066\/\u000a\u0001\"\\\ud83d\ude00\u00e9"}`), `{"name":"f/\n\u0001\"\\😀é"}`},
		{"with a long string", tool(`{"name": "` + long + `","description":"\u0061` + long + `"}`), `{"name":"` + long + `","description":"a` + long + `"}`},
		{"with many values", tool(`{"name":"f","input_schema":[` + strings.Repeat(`1, `, pieceBytes) + `1]}`), `{"name":"f","input_schema":[` + strings.Repeat(`1,`, pieceBytes) + `1]}`},
	} {
		t.Run(c.name, func(t *testing.T) {
			r, err := fixture{dialect: v1alpha1.AIDialectAnthropic, path: messagesPath}.draft(t).Decode([]byte(c.body), Options{})
			if err != nil {
				t.Fatal(err)
			}
			forms := r.Forms()
			if first, want := counted(forms[0], r), counted(r.Pieces(), r); first.String() != want.String() {
				t.Errorf("the first form is %.200s, want %.200s", first, want)
			}
			if len(forms) != 1 && c.want == "" || len(forms) != 2 && c.want != "" {
				t.Fatalf("the body has %d forms", len(forms))
			}
			if c.want == "" {
				return
			}
			for piece := range forms[1] {
				if len(piece) > len(long)+len(`""`) {
					t.Errorf("a piece has %d bytes", len(piece))
				}
			}
			if got, want := counted(forms[1], r), (tally{texts: []string{c.want, "ab"}}); got.String() != want.String() {
				t.Errorf("the second form is %.300s, want %.300s", got, want)
			}
			for range forms[1] {
				// A caller may stop at any piece.
				break
			}
		})
	}
}

// TestFormsTakeLittle: the second form of a body takes a few KiB, however long the
// values are that are written anew.
func TestFormsTakeLittle(t *testing.T) {
	for name, value := range map[string]string{
		"a long string":        `"` + strings.Repeat(`a\u0062\n`, 1<<17) + `"`,
		"many escaped strings": `[` + strings.Repeat(`"\u0061", `, 1<<17) + `1]`,
		"many values":          `[` + strings.Repeat(`1, `, 1<<18) + `1]`,
		"many small tools":     `1},` + strings.Repeat(`{"name": "\u0061"},`, 1<<16) + `{"name":1`,
	} {
		t.Run(name, func(t *testing.T) {
			r, err := fixture{dialect: v1alpha1.AIDialectAnthropic, path: messagesPath}.draft(t).Decode([]byte(`{"tools":[{ "input_schema":`+value+`}]}`), Options{})
			if err != nil {
				t.Fatal(err)
			}
			size := 0
			if took := allocated(func() {
				for _, pieces := range r.Forms() {
					for piece := range pieces {
						size += len(piece)
					}
				}
			}); took > 5*pieceBytes {
				t.Errorf("the forms take %d bytes", took)
			}
			if size < len(value) {
				t.Errorf("the forms have %d bytes, and one value %d", size, len(value))
			}
		})
	}
}

// FuzzDraft: whatever a client sends, a draft of every operation finds in it what the
// decoder finds once a transform has set the model, in one of its forms, and every byte
// of the body either counts there or is left.
func FuzzDraft(f *testing.F) {
	all := fixtures()
	for i, fx := range all {
		f.Add(uint8(i), fx.body(f))
		for _, body := range nested()[fx.name] {
			f.Add(uint8(i), []byte(body))
		}
	}
	for i, fx := range all {
		for _, c := range refusals() {
			if c.dialect == fx.dialect && c.path == fx.path {
				f.Add(uint8(i), []byte(c.body))
			}
		}
	}
	for _, body := range []string{`{"input":["a",1,[2],"b"]}`, `{"a": [ null, [ ], "\u000a" ]}`, `[]`, `"a"`, `1`, `{`, "", " "} {
		f.Add(uint8(1), []byte(body))
	}
	f.Fuzz(func(t *testing.T, which uint8, body []byte) {
		fx := all[int(which)%len(all)]
		r, err := fx.draft(t).Decode(body, Options{})
		// The path has the model of an API that knows no such member, or that takes no other
		// one there.
		var model any = "assistant"
		if strings.Contains(fx.path, "/models/") || strings.Contains(fx.path, "/model/") {
			model = nil
		}
		set, object := asSet(t, body, model)
		if err != nil {
			var refusal *Refusal
			if object || !errors.As(err, &refusal) {
				t.Fatalf("a draft of the body, an object: %t, fails with %v", object, err)
			}
			return
		}
		if !object {
			t.Fatal("a draft takes a body that is no object")
		}
		checkContent(t, &r.Content)
		checkRest(t, &r.Content)
		forms := r.Forms()
		if sent, err := fx.decode(body); err == nil {
			if got, want := counted(forms[0], r), counted(sent.Pieces(), sent); got.String() != want.String() {
				t.Fatalf("a draft finds\n%s\nand the decoder\n%s", got, want)
			}
		}
		if mended, err := fx.decode(set); err == nil {
			if got, want := counted(forms[len(forms)-1], r), counted(mended.Pieces(), mended); got.String() != want.String() {
				t.Fatalf("a draft finds\n%s\nand the decoder, with a model,\n%s", got, want)
			}
		}
		for i, pieces := range forms {
			size := 0
			for piece := range pieces {
				size += len(piece)
			}
			if int64(size) > r.Size() {
				t.Fatalf("the form %d has %d bytes, and Size says %d", i, size, r.Size())
			}
		}
	})
}
