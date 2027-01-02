// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package ai

import (
	"cmp"
	"net/http"
	"strconv"
	"strings"
	"testing"

	"github.com/ravindu-rev/ruralz/internal/ai/dialect"
	"github.com/ravindu-rev/ruralz/internal/ai/modelcall"
	"github.com/ravindu-rev/ruralz/internal/ai/modelcall/modelcalltest"
	"github.com/ravindu-rev/ruralz/internal/jsonval"
	"github.com/ravindu-rev/ruralz/pkg/config/v1alpha1"
)

// Tests that no body of a client makes the share of a step too small
// (docs/architecture/06-ai-llm-gateway.md "Several models in one Route").

// asking is a step that asks one surface for one operation with a body.
type asking struct {
	name string
	// native is the dialect of the surface, and "" for the façade.
	native v1alpha1.AIDialect
	path   string
	// bodies are requests that a step can make, each with a value of the client's own at
	// <json>, or with its JSON text in the string at <text>: in the input or the answer of a
	// tool, in a schema, or in a member that the API does not know.
	bodies []string
	// reference is a request with a part by reference, and "" for an operation that takes
	// none.
	reference string
}

// askings are the operations with a body of every surface.
func askings() []asking {
	const (
		chatPath = "/v1/chat/completions"
		hi       = `"messages":[{"role":"user","content":"Hi"}]`
		tool     = `"tools":[{"type":"function","function":{"name":"f","parameters":<json>}}]`
		url      = `"https://images.example.com/bee.png"`
		seen     = `{"model":"chat","messages":[{"role":"user","content":[{"type":"text","text":"Hi"},{"type":"image_url","image_url":{"url":` + url + `}}]}]}`
		file     = `{"parts":[{"text":"Hi"},{"fileData":{"mimeType":"application/pdf","fileUri":"gs://bees/a.pdf"}}]}`
		claude   = `"anthropic_version":"bedrock-2023-05-31","max_tokens":9,`
	)
	chats := []string{
		`{"model":"chat",` + hi + `,` + tool + `}`,
		`{"model":"chat",` + hi + `,"metadata":<json>}`,
		`{"model":"chat",` + hi + `,"response_format":{"type":"json_schema","json_schema":{"name":"n","schema":<json>}}}`,
		`{"model":"chat","messages":[{"role":"user","content":"Hi","own":<json>}]}`,
		`{"model":"chat","messages":[{"role":"assistant","tool_calls":[{"id":"c","type":"function","function":{"name":"f","arguments":<text>}}]}]}`,
		`{"model":"chat","messages":[{"role":"tool","tool_call_id":"c","content":<text>}]}`,
	}
	vectors := []string{`{"model":"chat","input":"Hi","own":<json>}`, `{"model":"chat","input":[<text>,"Hi"]}`}
	return []asking{
		{"chat", v1alpha1.AIDialectOpenAI, chatPath, chats, seen},
		{"embeddings", v1alpha1.AIDialectOpenAI, "/v1/embeddings", vectors, ""},
		{"responses", v1alpha1.AIDialectOpenAI, "/v1/responses", []string{
			`{"model":"chat","input":[{"type":"function_call","call_id":"c","name":"f","arguments":<text>}]}`,
			`{"model":"chat","input":[{"type":"function_call_output","call_id":"c","output":<text>}]}`,
			`{"model":"chat","input":[{"role":"user","content":"Hi","own":<json>}]}`,
			`{"model":"chat","input":"Hi","tools":[{"type":"function","name":"f","parameters":<json>}]}`,
			`{"model":"chat","input":"Hi","text":{"format":{"type":"json_schema","name":"n","schema":<json>}}}`,
			`{"model":"chat","input":"Hi","metadata":<json>}`,
		}, `{"model":"chat","input":"Hi","previous_response_id":"resp_1"}`},
		{"messages", v1alpha1.AIDialectAnthropic, "/v1/messages", []string{
			`{"model":"chat","max_tokens":9,"messages":[{"role":"assistant","content":[{"type":"tool_use","id":"t","name":"f","input":<json>}]}]}`,
			`{"model":"chat","max_tokens":9,"messages":[{"role":"user","content":[{"type":"tool_result","tool_use_id":"t","content":<text>}]}]}`,
			`{"model":"chat","max_tokens":9,` + hi + `,"tools":[{"name":"f","input_schema":<json>}]}`,
			`{"model":"chat","max_tokens":9,` + hi + `,"metadata":<json>}`,
		}, `{"model":"chat","max_tokens":9,"messages":[{"role":"user","content":[{"type":"image","source":{"type":"url","url":` + url + `}}]}]}`},
		{"generateContent", v1alpha1.AIDialectGemini, "/v1beta/models/chat:generateContent", []string{
			`{"contents":[{"role":"model","parts":[{"functionCall":{"name":"f","args":<json>}}]}]}`,
			`{"contents":[{"role":"user","parts":[{"functionResponse":{"name":"f","response":<json>}}]}]}`,
			`{"contents":[{"parts":[{"text":"Hi"}]}],"tools":[{"functionDeclarations":[{"name":"f","parameters":<json>}]}]}`,
			`{"contents":[{"parts":[{"text":"Hi"}]}],"generationConfig":{"responseSchema":<json>}}`,
			`{"contents":[{"parts":[{"text":"Hi"}]}],"labels":<json>}`,
		}, `{"contents":[` + file + `]}`},
		{"embedContent", v1alpha1.AIDialectGemini, "/v1beta/models/chat:embedContent", []string{`{"content":{"parts":[{"text":"Hi"}]},"own":<json>}`}, `{"content":` + file + `}`},
		{"converse", v1alpha1.AIDialectBedrock, "/model/chat/converse", []string{
			`{"messages":[{"role":"assistant","content":[{"toolUse":{"toolUseId":"t","name":"f","input":<json>}}]}]}`,
			`{"messages":[{"role":"user","content":[{"toolResult":{"toolUseId":"t","content":[{"json":<json>}]}}]}]}`,
			`{"messages":[{"role":"user","content":[{"text":"Hi"}]}],"toolConfig":{"tools":[{"toolSpec":{"name":"f","inputSchema":{"json":<json>}}}]}}`,
			`{"messages":[{"role":"user","content":[{"text":"Hi"}]}],"requestMetadata":<json>}`,
		}, `{"messages":[{"role":"user","content":[{"document":{"format":"pdf","name":"a","source":{"s3Location":{"uri":"s3://bees/a.pdf"}}}}]}]}`},
		{"chat of mistral", v1alpha1.AIDialectMistral, chatPath, append(chats,
			`{"model":"chat","messages":[{"role":"assistant","tool_calls":[{"id":"c","type":"function","function":{"name":"f","arguments":<json>}}]}]}`), seen},
		{"embeddings of mistral", v1alpha1.AIDialectMistral, "/v1/embeddings", vectors, ""},
		{"chat of ollama", v1alpha1.AIDialectOllama, "/api/chat", []string{
			`{"model":"chat","stream":false,"messages":[{"role":"assistant","tool_calls":[{"function":{"name":"f","arguments":<json>}}]}]}`,
			`{"model":"chat","stream":false,` + hi + `,` + tool + `}`,
			`{"model":"chat","stream":false,` + hi + `,"format":<json>}`,
			`{"model":"chat","stream":false,` + hi + `,"options":{"own":<json>}}`,
		}, ""},
		{"embed of ollama", v1alpha1.AIDialectOllama, "/api/embed", vectors, ""},
		{"chat of the façade", "", chatPath, chats, seen},
		{"embeddings of the façade", "", "/v1/embeddings", vectors, ""},
		{"invoke", v1alpha1.AIDialectBedrock, "/model/chat/invoke", []string{
			`{` + claude + `"messages":[{"role":"assistant","content":[{"type":"tool_use","id":"t","name":"f","input":<json>}]}]}`,
			`{` + claude + `"messages":[{"role":"user","content":[{"type":"tool_result","tool_use_id":"t","content":<text>}]}]}`,
			`{` + claude + hi + `,"tools":[{"name":"f","input_schema":<json>}]}`,
			`{` + claude + hi + `,"metadata":<json>}`,
		}, `{` + claude + `"messages":[{"role":"user","content":[{"type":"document","source":{"type":"url","url":"https://files.example.com/bees.pdf"}}]}]}`},
	}
}

// owns are values of a client's own, as long as n says, that look like the media of some
// API, or hold next to nothing but numbers, literals and punctuation.
func owns(n int) map[string]string {
	letters := strings.Repeat("abcdefgh", n/8)
	list := func(of string) string { return `[` + strings.Repeat(of+`,`, n/(len(of)+1)) + of + `]` }
	return map[string]string{
		"an image of Chat Completions": `{"type":"image_url","image_url":{"url":"data:image/png;base64,` + letters + `"}}`,
		"sound of Chat Completions":    `{"type":"input_audio","input_audio":{"data":"` + letters + `","format":"wav"}}`,
		"the bare name of a sound":     `{"input_audio":"` + letters + `"}`,
		"a file of Chat Completions":   `{"type":"file","file":{"filename":"a.pdf","file_data":"data:application/pdf;base64,` + letters + `"}}`,
		"an image of Responses":        `{"type":"input_image","image_url":"data:image/png;base64,` + letters + `"}`,
		"an image of Messages":         `{"type":"image","source":{"type":"base64","media_type":"image/png","data":"` + letters + `"}}`,
		"the bare source of an image":  `{"source":{"type":"base64","data":"` + letters + `"}}`,
		"an image of Gemini":           `{"inlineData":{"mimeType":"image/png","data":"` + letters + `"}}`,
		"an image of Converse":         `{"image":{"format":"png","source":{"bytes":"` + letters + `"}}}`,
		"an image of Ollama":           `{"images":["` + letters + `"]}`,
		"token IDs":                    `{"input":` + list("15339") + `}`,
		"literals":                     list("null,true,false"),
		"long numbers":                 list(strings.Repeat("8", max(n/50, 1))),
		"empty lists and objects":      list("[[],{}]"),
	}
}

// fill puts the value v into a body of an asking.
func fill(body, v string) string {
	return strings.NewReplacer("<json>", v, "<text>", strconv.Quote(v)).Replace(body)
}

// constant is a source of random bytes that are all the same, so every estimate of a test
// has its samples at the same places.
type constant byte

// Read implements io.Reader.
func (c constant) Read(b []byte) (int, error) {
	for i := range b {
		b[i] = byte(c)
	}
	return len(b), nil
}

// inputLimit is limits.maxInputTokens of the model of sized, which none of its texts exceeds.
const inputLimit = 10_000_000

// sized returns the one step ask of a Route with a Token Budget, which asks for a in the
// body of its client. The provider of its model, chat, counts one and a half tokens for one
// of the estimator.
func sized(tb testing.TB, a asking) *Steps {
	tb.Helper()
	estimator, err := newEstimator()
	if err != nil {
		tb.Fatal(err)
	}
	p := modelcalltest.Provider(tb, "acme", v1alpha1.AIProviderSpec{
		Dialect: cmp.Or(a.native, v1alpha1.AIDialectAnthropic), TokenEstimate: &v1alpha1.TokenEstimate{Ratio: ptr(v1alpha1.Decimal("1.5"))},
	})
	spec := limits(v1alpha1.AIModelLimits{MaxInputTokens: ptr(int64(inputLimit)), MaxOutputTokens: ptr(int64(40))})
	spec.Candidates = []v1alpha1.AIModelCandidate{{Name: "acme", Provider: "acme", Model: "acme-model"}}
	up := &modelcall.Upstream{
		Name: "llm", Surface: v1alpha1.AISurfaceOpenAI, Dialect: v1alpha1.AIDialectOpenAI, Models: []*modelcall.Model{modelcalltest.Model(tb, "chat", spec, []*modelcall.Provider{p})},
	}
	if a.native != "" {
		up.Surface, up.Dialect = v1alpha1.AISurfaceNative, a.native
	}
	s := NewSteps(&Env{Estimator: estimator, Random: constant(1), Limits: modelcalltest.Limits()}, Options{Budgeted: true})
	s.Add(Step{Name: "ask", Upstream: &Upstream{Upstream: up}, Path: a.path})
	return s
}

// inputOf returns E of the step of sized for a client that has sent the body: what a Token
// Budget reserves before the step runs.
func inputOf(t *testing.T, s *Steps, body string) int64 {
	t.Helper()
	x := sending(body)
	v, refused := s.Decode(t.Context(), x)
	if refused != nil {
		t.Fatalf("the request is refused with %+v", refused)
	}
	if n := x.Budget.Reserved; n != 0 {
		t.Errorf("%d bytes stay reserved", n)
	}
	return v.(*modelcall.Calls).Step("ask").Share().Input
}

// readOf returns E of a request of the step with the body, as its own decoder and estimator
// count it, and false where they refuse that, whatever is reserved.
func readOf(t *testing.T, s *Steps, path, body string) (int64, bool) {
	t.Helper()
	x := sending("")
	d := decoder{env: s.env, up: s.steps[0].Upstream, o: s.o, memory: x, step: true}
	call := modelcall.New(modelcall.Options{Limits: s.env.Limits, Budgeted: true, Composition: true}).Add("ask", d.up.Upstream)
	call.Reserve(d.up.Share(inputLimit))
	if _, err := d.decode(call, dialect.Input{Method: http.MethodPost, Path: path, Body: []byte(body)}); err != nil {
		return 0, false
	}
	n, estimated := call.Input()
	if !estimated {
		t.Fatal("the step has no estimate")
	}
	return n, true
}

// asSet returns body as a transform.request writes it that sets its model to the one of
// sized and asks for no stream, and "" for a body that is no JSON object. An API that has
// the model in the path takes neither member.
func asSet(t *testing.T, a asking, body string) string {
	t.Helper()
	v, _, err := jsonval.Decode([]byte(body), jsonval.Options{})
	o, ok := v.(*jsonval.Object)
	if err != nil || !ok {
		return ""
	}
	if !strings.Contains(a.path, "/chat:") && !strings.HasPrefix(a.path, "/model/") {
		o.Set("model", "chat")
		o.Set("stream", false)
	}
	e := jsonval.Encoder{Options: jsonval.EncodeOptions{Order: jsonval.OrderInsertion}}
	out, err := e.Append(nil, o)
	if err != nil {
		t.Fatal(err)
	}
	return string(out)
}

// TestSharesHideNothing: what a client writes where an API takes any JSON counts for the
// reservation as it does for the decoder of the step at the least, however much it looks
// like the media of some API, and numbers, literals and punctuation do not come for next to
// nothing.
func TestSharesHideNothing(t *testing.T) {
	for _, a := range askings() {
		t.Run(a.name, func(t *testing.T) {
			s := sized(t, a)
			for _, of := range a.bodies {
				for name, v := range owns(40_000) {
					body := fill(of, v)
					reserved := inputOf(t, s, body)
					for form, sent := range map[string]string{"as it is": body, "with a model": asSet(t, a, body)} {
						switch read, ok := readOf(t, s, a.path, sent); {
						case !ok:
							t.Errorf("%s in %s, %s: the decoder refuses the body", name, of, form)
						case reserved < read:
							t.Errorf("%s in %s, %s: %d tokens are reserved, and the decoder of the step counts %d", name, of, form, reserved, read)
						}
					}
					if reserved < int64(len(body)/4) {
						t.Errorf("%s in %s: %d tokens are reserved for %d bytes", name, of, reserved, len(body))
					}
				}
			}
		})
	}
}

// TestSharesOfReferences: every operation that takes input by reference is refused none that
// the client has sent: the step may use the limit of its model, which is what its own decoder
// counts for such a request.
func TestSharesOfReferences(t *testing.T) {
	for _, a := range askings() {
		if a.reference == "" {
			continue
		}
		t.Run(a.name, func(t *testing.T) {
			s := sized(t, a)
			if got := inputOf(t, s, a.reference); got != inputLimit {
				t.Errorf("%d tokens are reserved for %s, want the limit of %d", got, a.reference, inputLimit)
			}
			for form, sent := range map[string]string{"as it is": a.reference, "with a model": asSet(t, a, a.reference)} {
				if read, ok := readOf(t, s, a.path, sent); !ok || read != inputLimit {
					t.Errorf("%s: the decoder of the step counts %d tokens (%t), want %d", form, read, ok, inputLimit)
				}
			}
		})
	}
}

// TestSharesOfBothForms: a Policy that sets one member of the body writes all of it anew,
// without space between the values, so more of a tool's definition may be encoded whole than
// of the one that the client has sent, and count more than its samples do. The larger count
// is reserved.
func TestSharesOfBothForms(t *testing.T) {
	const encoded, line = 256 << 10, 1000
	a := askings()[0]
	s := sized(t, a)
	tool := func(numbers, description string) string {
		return fill(a.bodies[0], `{"enum":[`+numbers+`1],"description":"`+description+`"}`)
	}
	for name, tt := range map[string]struct {
		body string
		// more is the form that counts more.
		more string
	}{
		// A line of spaces is a few tokens. Of the description each byte is one in the second
		// half, but none of these counts where the lines take the place of what is encoded whole,
		// for the sample is one of the first half.
		"a text behind much space": {
			tool(strings.Repeat("1,"+strings.Repeat(" ", line), encoded/line), strings.Repeat(" the", 2<<10)+strings.Repeat("1a", 4<<10)), "with a model",
		},
		"space that counts": {tool(strings.Repeat("1, ", encoded/8), "f"), "as it is"},
	} {
		t.Run(name, func(t *testing.T) {
			read := map[string]int64{}
			for form, sent := range map[string]string{"as it is": tt.body, "with a model": asSet(t, a, tt.body)} {
				n, ok := readOf(t, s, a.path, sent)
				if !ok {
					t.Fatalf("%s: the decoder refuses the body", form)
				}
				read[form] = n
			}
			for form, n := range read {
				if form != tt.more && n >= read[tt.more] {
					t.Errorf("the body counts %d tokens %s, and %d %s: want less", n, form, read[tt.more], tt.more)
				}
			}
			if reserved := inputOf(t, s, tt.body); reserved < read[tt.more] {
				t.Errorf("%d tokens are reserved, and the decoder of the step counts %d %s", reserved, read[tt.more], tt.more)
			}
		})
	}
}

// FuzzShares: for the body of any client, and for any operation, what is reserved for a
// step is never less than what its own decoder and estimator count, whether it sends the
// body as it is or as a transform.request leaves it that has set the model.
func FuzzShares(f *testing.F) {
	all := askings()
	steps := make([]*Steps, len(all))
	for i, a := range all {
		steps[i] = sized(f, a)
		for _, of := range a.bodies {
			for _, v := range owns(60) {
				f.Add(uint8(i), fill(of, v))
			}
			f.Add(uint8(i), fill(of, `{ "\u0061" : [ 1 , [ ] , "\/" ] }`))
		}
		for _, body := range []string{a.reference, "", "[]", `"a"`, "bees", "{}", `{"model":{"a":[null]}}`, `{"stream":true,"n":2,"input":["a",[1],2]}`} {
			f.Add(uint8(i), body)
		}
	}
	f.Fuzz(func(t *testing.T, which uint8, body string) {
		a, s := all[int(which)%len(all)], steps[int(which)%len(all)]
		reserved := inputOf(t, s, body)
		for _, sent := range []string{body, asSet(t, a, body)} {
			if read, ok := readOf(t, s, a.path, sent); ok && read > reserved {
				t.Fatalf("%d tokens are reserved, and the decoder of the step counts %d in %s", reserved, read, sent)
			}
		}
	})
}
