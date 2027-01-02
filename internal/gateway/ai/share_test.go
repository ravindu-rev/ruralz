// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package ai

import (
	"errors"
	"fmt"
	"net/http"
	"strings"
	"testing"
	"testing/iotest"
	"time"

	"github.com/ravindu-rev/ruralz/internal/ai/dialect"
	"github.com/ravindu-rev/ruralz/internal/ai/estimate"
	"github.com/ravindu-rev/ruralz/internal/ai/modelcall"
	"github.com/ravindu-rev/ruralz/internal/ai/price"
	"github.com/ravindu-rev/ruralz/internal/clock/clocktest"
	"github.com/ravindu-rev/ruralz/internal/filter"
	"github.com/ravindu-rev/ruralz/internal/filter/filtertest"
	"github.com/ravindu-rev/ruralz/internal/testkit/allocs"
	"github.com/ravindu-rev/ruralz/internal/testkit/mockai"
	"github.com/ravindu-rev/ruralz/pkg/config/v1alpha1"
)

// Tests for what the ai steps of a composition may use of a Token Budget
// (docs/architecture/06-ai-llm-gateway.md "Several models in one Route").

// costing makes an AIProvider price its model name-model in USD and count so many of
// its own tokens for one of the estimator's.
func costing(name, input, output, ratio string) func(*v1alpha1.AIProviderSpec) {
	return func(s *v1alpha1.AIProviderSpec) {
		s.TokenEstimate = &v1alpha1.TokenEstimate{Ratio: ptr(v1alpha1.Decimal(ratio))}
		s.Pricing = &v1alpha1.Pricing{Currency: "USD", Version: "1", Models: []v1alpha1.ModelPrice{{
			Model: name + "-model", InputPerMillionTokens: v1alpha1.Decimal(input), OutputPerMillionTokens: v1alpha1.Decimal(output),
		}}}
	}
}

// compared returns the ai steps first, whose Upstream has the model quick, and second,
// whose Upstream has deep and wide, on a Route with the Policies of o.
func (g *rig) compared(o Options) *Steps {
	g.t.Helper()
	g.provider("one", v1alpha1.AIDialectOpenAI, costing("one", "1", "4", "1"))
	g.provider("two", v1alpha1.AIDialectAnthropic, costing("two", "3", "15", "1.5"))
	g.provider("three", v1alpha1.AIDialectGemini, costing("three", "2", "20", "1.2"))
	upTo := func(n int64) v1alpha1.AIModelSpec { return limits(v1alpha1.AIModelLimits{MaxOutputTokens: &n}) }
	steps := NewSteps(&g.env, o)
	steps.Add(Step{Name: "first", Path: "/v1/chat/completions", Upstream: &Upstream{Upstream: &modelcall.Upstream{
		Name: "quick", Dialect: v1alpha1.AIDialectOpenAI, Models: []*modelcall.Model{g.model("quick", upTo(40), "one")},
	}}})
	steps.Add(Step{Name: "second", Path: "/v1/chat/completions", Upstream: &Upstream{Upstream: &modelcall.Upstream{
		Name: "deep", Dialect: v1alpha1.AIDialectOpenAI, Models: []*modelcall.Model{g.model("deep", upTo(300), "one", "two"), g.model("wide", upTo(200), "three")},
	}}})
	return steps
}

// sending is the exchange of a request to a composition with the body.
func sending(body string) *filtertest.Exchange {
	return &filtertest.Exchange{MethodV: http.MethodPost, PathV: "/compare", Msg: &filtertest.Message{Raw: []byte(body)}}
}

// TestSharesOfSteps: before any step has a request, each may use what the client's body
// makes for the models of its Upstream: E at their largest ratio, their largest cap, and
// in currency the price of the dearest of their candidates. In E a text counts as the
// estimator counts it and an image as one, and all else in the body by its length. The
// reservation is the sum.
func TestSharesOfSteps(t *testing.T) {
	const url, asked = `"data:image/png;base64,iVBORw0KGgo="`, `"What is in\nthe picture?"`
	chat := `{"messages":[{"role":"user","content":[{"type":"text","text":` + asked + `},{"type":"image_url","image_url":{"url":` + url + `}}]}],"temperature":1}`
	const own = `{"question":"Which bees sting, and why?","tags":["bees",null],"most":12}`
	for _, tt := range []struct {
		name, body string
		// texts and media are what the body holds, and rest is how many bytes are in none of
		// these.
		texts       []string
		media, rest int
	}{
		{"nothing", "", nil, 0, 0},
		{"a chat body with an image", chat, []string{"What is in\nthe picture?"}, 1, len(chat) - len(url) - len(asked)},
		{
			"a body of the client's own", own,
			[]string{"question", "Which bees sting, and why?", "tags", "bees", "12"},
			0,
			len(own) - len(`"question""Which bees sting, and why?""tags""bees"12`),
		},
		{"no object", `["Which bees sting?",null]`, []string{`["Which bees sting?",null]`}, 0, 0},
		{"no JSON", "Which bees sting?", []string{"Which bees sting?"}, 0, 0},
		{"a name twice", `{"question":"a","question":"b"}`, []string{`{"question":"a","question":"b"}`}, 0, 0},
	} {
		t.Run(tt.name, func(t *testing.T) {
			g := newRig(t)
			steps, x := g.compared(Options{Budgeted: true}), sending(tt.body)
			v, refused := steps.Decode(t.Context(), x)
			if refused != nil {
				t.Fatalf("the request is refused with %+v", refused)
			}
			if n := x.Budget.Reserved; n != 0 {
				t.Errorf("%d bytes stay reserved", n)
			}
			calls := v.(*modelcall.Calls)
			want := map[string]modelcall.Share{}
			for name, of := range map[string]struct {
				ratio, output int64
			}{"first": {1_000_000_000, 40}, "second": {1_500_000_000, 300}} {
				in := g.env.Estimator.Input(estimate.InputOptions{Ratio: estimate.Ratio(of.ratio)})
				for _, text := range tt.texts {
					if err := in.Text([]byte(text)); err != nil {
						t.Fatal(err)
					}
				}
				if err := in.Unread(int64(tt.rest)); err != nil {
					t.Fatal(err)
				}
				tokens, err := in.Tokens()
				if err != nil {
					t.Fatal(err)
				}
				want[name] = modelcall.Share{Input: tokens + int64(1500*tt.media), Output: of.output}
			}
			tokens := int64(0)
			for name, w := range want {
				got := calls.Step(name).Share()
				if got.Input != w.Input || got.Output != w.Output || tt.body != "" && got.Input == 0 {
					t.Errorf("the step %s may use %d + %d tokens, want %d + %d", name, got.Input, got.Output, w.Input, w.Output)
				}
				tokens += w.Input + w.Output
			}
			if got := calls.Tokens(); got != tokens {
				t.Errorf("a Token Budget reserves %d tokens, want %d", got, tokens)
			}
			// In billionths of a USD. One candidate of second is dearer for the input, and
			// another for the output.
			first, second := want["first"].Input, want["second"].Input
			nanos := first*1000 + 40*4000 + max(second*3000+300*15000, second*2000+300*20000)
			cost, err := price.ParseCost(fmt.Sprintf("%d.%09d", nanos/1_000_000_000, nanos%1_000_000_000))
			if err != nil {
				t.Fatal(err)
			}
			if got, ok := calls.Cost("USD"); !ok || got.Cmp(cost) != 0 {
				t.Errorf("a Token Budget reserves %s USD (%t), want %s", got, ok, cost)
			}
			if _, ok := calls.Cost("EUR"); ok {
				t.Error("a budget in another currency has a cost to reserve, want none")
			}
		})
	}
}

// TestSharesOfOperations: a step has input to pay for where it sends the body of the
// client, which only one with the method of that does, and output where it may ask a
// model to write. One whose path nobody knows yet, or for whose API the models have to
// tell, counts as the largest of what it may turn out to be. One that asks for no
// operation with a body can call no model, and no Token Budget decides about it.
func TestSharesOfOperations(t *testing.T) {
	const (
		openai, mistral   = v1alpha1.AIDialectOpenAI, v1alpha1.AIDialectMistral
		bedrock           = v1alpha1.AIDialectBedrock
		chatPath, vectors = "/v1/chat/completions", "/v1/embeddings"
		converse, invoke  = "/model/rock/converse", "/model/rock/invoke"
		text              = `{"messages":[{"role":"user","content":"Which bees sting?"}],"input":[1,2,3]}`
	)
	// To mistral the member image_url of a part may be the URL itself, and to openai that
	// is no image but a text.
	image := func(n int) string {
		return `{"messages":[{"role":"user","content":[{"type":"image_url","image_url":"data:image/png;base64,` + strings.Repeat("abcd", n/4) + `"}]}]}`
	}
	// The image of Converse is a block that InvokeModel does not know, and no image but text.
	picture := func(n int) string {
		return `{"messages":[{"role":"user","content":[{"image":{"format":"png","source":{"bytes":"` + strings.Repeat("abcd", n/4) + `"}}}]}]}`
	}
	g := newRig(t)
	g.provider("acme", openai)
	g.provider("mist", mistral)
	g.provider("rock", bedrock)
	of := func(name string) *modelcall.Model { return g.model(name, capped(), name) }
	for _, tt := range []struct {
		name string
		// native are the dialects of the models, and none for the façade.
		native         []v1alpha1.AIDialect
		client, method string
		path, body     string
		// input is that of the step on its own which has the same E, as "<dialect> <path>",
		// and "" for a step without any.
		input  string
		output int64
		// idle is a step that can call no model.
		idle bool
	}{
		{"a chat", nil, "POST", "", chatPath, text, " " + chatPath, 40, false},
		{"a chat with a method of its own", nil, "POST", "POST", chatPath, text, " " + chatPath, 40, false},
		{"a chat that sends nothing of the client", nil, "PUT", "POST", chatPath, text, "", 40, false},
		{"another method", nil, "PUT", "", chatPath, text, "", 0, true},
		{"embeddings", nil, "POST", "", vectors, text, " " + vectors, 0, false},
		{"embeddings that send nothing of the client", nil, "PUT", "POST", vectors, text, "", 0, false},
		{"the model list", nil, "POST", "GET", "/v1/models", text, "", 0, true},
		{"a path of no operation", nil, "POST", "", "/v1/bees", text, "", 0, true},
		{"any path, where a chat counts more", nil, "POST", "", "", text, " " + chatPath, 40, false},
		{"any path, where embeddings count more", nil, "POST", "", "", `{"messages":[1,2,3],"input":"Which bees sting?"}`, " " + vectors, 40, false},
		{"models of two APIs, for a small image", []v1alpha1.AIDialect{openai, mistral}, "POST", "", chatPath, image(4), "mistral " + chatPath, 40, false},
		{"models of two APIs, for a large one", []v1alpha1.AIDialect{openai, mistral}, "POST", "", chatPath, image(40_000), "openai " + chatPath, 40, false},
		{"any path of Bedrock, where Converse counts more", []v1alpha1.AIDialect{bedrock}, "POST", "", "", picture(4), "bedrock " + converse, 40, false},
		{"any path of Bedrock, where InvokeModel counts more", []v1alpha1.AIDialect{bedrock}, "POST", "", "", picture(40_000), "bedrock " + invoke, 40, false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			step := func(native []v1alpha1.AIDialect, method, path string) *Steps {
				up := &modelcall.Upstream{Name: "llm", Surface: v1alpha1.AISurfaceOpenAI, Dialect: openai, Models: []*modelcall.Model{of("acme")}}
				if len(native) != 0 {
					up.Surface, up.Dialect, up.Models = v1alpha1.AISurfaceNative, native[0], nil
					for _, d := range native {
						up.Models = append(up.Models, of(map[v1alpha1.AIDialect]string{openai: "acme", mistral: "mist", bedrock: "rock"}[d]))
					}
				}
				s := NewSteps(&g.env, Options{Budgeted: true})
				s.Add(Step{Name: "ask", Upstream: &Upstream{Upstream: up}, Method: method, Path: path})
				return s
			}
			ask := func(s *Steps, client string) *modelcall.Calls {
				x := sending(tt.body)
				x.MethodV = client
				v, refused := s.Decode(t.Context(), x)
				if refused != nil {
					t.Fatalf("the request is refused with %+v", refused)
				}
				return v.(*modelcall.Calls)
			}
			input := int64(0)
			if d, path, ok := strings.Cut(tt.input, " "); ok {
				var native []v1alpha1.AIDialect
				if d != "" {
					native = []v1alpha1.AIDialect{v1alpha1.AIDialect(d)}
				}
				if input = ask(step(native, "", path), http.MethodPost).Step("ask").Share().Input; input == 0 {
					t.Fatal("the step to compare with has no input")
				}
			}
			calls := ask(step(tt.native, tt.method, tt.path), tt.client)
			if got := calls.Step("ask").Share(); got.Input != input || got.Output != tt.output {
				t.Errorf("the step may use %d + %d tokens, want %d + %d", got.Input, got.Output, input, tt.output)
			}
			if got := calls.ListsModels(); got != tt.idle {
				t.Errorf("the step can call no model: %t, want %t", got, tt.idle)
			}
		})
	}
}

// seeing returns the messages of a chat with a text and a picture that the body only names.
func seeing(text string) string {
	return `"messages":[{"role":"user","content":[{"type":"text","text":"` + text + `"},{"type":"image_url","image_url":{"url":"https://images.example.com/bee.png"}}]}]`
}

// TestSharesOfUnknownSize: nobody knows the size of a part by reference, so with one in the
// body of the client a step may use the largest limits.maxInputTokens among the models of its
// Upstream, and what the texts make of the body where that is more or none has a limit. An
// operation that reads no such part has only text.
func TestSharesOfUnknownSize(t *testing.T) {
	const chatPath, vectors = "/v1/chat/completions", "/v1/embeddings"
	picture, long := "{"+seeing("Which bee is it?")+"}", "{"+seeing(strings.Repeat("Which bee is it?", 50))+"}"
	g := newRig(t)
	g.provider("acme", v1alpha1.AIDialectOpenAI)
	for _, tt := range []struct {
		name string
		// limits are limits.maxInputTokens of the models, 0 for one without.
		limits     []int64
		path, body string
		// want is E, and 0 for what the texts of the body make.
		want int64
	}{
		{"one limit", []int64{5000}, chatPath, picture, 5000},
		{"two limits", []int64{5000, 9000, 700}, chatPath, picture, 9000},
		{"a limit between models without one", []int64{0, 5000, 0}, chatPath, picture, 5000},
		{"no limit", []int64{0, 0}, chatPath, picture, 0},
		{"a limit below what the texts make", []int64{100}, chatPath, long, 0},
		{"no part by reference", []int64{5000}, chatPath, chat(""), 0},
		{"an operation that reads none", []int64{5000}, vectors, picture, 0},
		{"any operation", []int64{5000}, "", picture, 5000},
	} {
		t.Run(tt.name, func(t *testing.T) {
			share := func(limited bool) int64 {
				up := &modelcall.Upstream{Name: "llm", Surface: v1alpha1.AISurfaceOpenAI, Dialect: v1alpha1.AIDialectOpenAI}
				for i, n := range tt.limits {
					l := v1alpha1.AIModelLimits{MaxOutputTokens: ptr(int64(40))}
					if n != 0 && limited {
						l.MaxInputTokens = &n
					}
					up.Models = append(up.Models, g.model(fmt.Sprintf("m%d", i), limits(l), "acme"))
				}
				s := NewSteps(&g.env, Options{Budgeted: true})
				s.Add(Step{Name: "ask", Upstream: &Upstream{Upstream: up}, Path: tt.path})
				return inputOf(t, s, tt.body)
			}
			want := tt.want
			if want == 0 {
				want = share(false)
			}
			if got := share(true); got != want || got == 0 {
				t.Errorf("the step may use %d tokens of input, want %d", got, want)
			}
		})
	}
}

// TestStepsWithReferences: beside a Token Budget a step with a part by reference asks its
// model where that has a limit which is reserved for the step. It is refused for a model
// without one, and where only a Policy has put the part there, in the first attempt or a
// later one, since nobody knew of it when the budget was asked.
func TestStepsWithReferences(t *testing.T) {
	asks := func(model, messages string) string { return `{"model":"` + model + `",` + messages + `}` }
	const none = `"messages":[{"role":"user","content":"Which bee is it?"}]`
	// adding is a Policy that puts the picture in at the attempt n.
	adding := func(n int) *hooks {
		return &hooks{request: func(leg *filter.Leg) *filter.Response {
			if leg.Attempt == n {
				swap(leg.Request, asks("chat", seeing("Which bee is it?")))
			}
			return nil
		}}
	}
	for _, tt := range []struct {
		name    string
		options Options
		body    string
		hooks   *hooks
		// failing says that the first candidate fails.
		failing bool
		status  int
		detail  string
	}{
		{"a model with a limit", Options{Budgeted: true}, asks("chat", seeing("Which bee is it?")), nil, false, 200, ""},
		{"for the second candidate too", Options{Budgeted: true}, asks("chat", seeing("Which bee is it?")), nil, true, 200, ""},
		{"a body that a Policy writes anew", Options{Budgeted: true}, asks("", seeing("Which bee is it?")), adding(1), false, 200, ""},
		{"a model without one", Options{Budgeted: true}, asks("free", seeing("Which bee is it?")), nil, false, 400, "which the model does not set"},
		{"a model without one and no Token Budget", Options{}, asks("free", seeing("Which bee is it?")), nil, false, 200, ""},
		{"a part that a Policy adds", Options{Budgeted: true}, asks("chat", none), adding(1), false, 400, "that a Policy has added"},
		{"a part that a Policy adds without a Token Budget", Options{}, asks("chat", none), adding(1), false, 200, ""},
		{"a part that a Policy adds for the second candidate", Options{Budgeted: true}, asks("chat", none), adding(2), true, 400, "that a Policy has added"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			g := newRig(t)
			g.provider("acme", v1alpha1.AIDialectOpenAI)
			g.provider("second", v1alpha1.AIDialectOpenAI)
			served := "acme"
			if tt.failing {
				served = "second"
				g.enqueue("acme", mockai.Answer{Failure: mockai.Overloaded})
			}
			r := g.route(setup{options: tt.options, spec: noRetry(), models: []*modelcall.Model{
				g.model("chat", limits(v1alpha1.AIModelLimits{MaxInputTokens: ptr(int64(5000)), MaxOutputTokens: ptr(int64(40))}), "acme", "second"),
				g.model("free", capped(), "acme"),
			}})
			s, _ := g.step(r, 1<<20, request{body: tt.body, hooks: tt.hooks})
			if s.status != tt.status || !strings.Contains(s.detail, tt.detail) {
				t.Fatalf("answered %d %s, %q (%v), want %d with %q", s.status, s.problem, s.detail, s.err, tt.status, tt.detail)
			}
			if tt.status == http.StatusOK {
				if body := string(g.call(served, 0).Body); !strings.Contains(body, "bee.png") {
					t.Errorf("the provider has got %s, want the picture in it", body)
				}
				return
			}
			if s.problem != "RZ-AI-002" || !strings.HasPrefix(s.detail, "messages[0].content[1].image_url.url ") {
				t.Errorf("the step is refused with %s, %q, want RZ-AI-002 and the part", s.problem, s.detail)
			}
			if n := len(g.mocks[served].Calls()); n != 0 {
				t.Errorf("the provider %s has got %d calls", served, n)
			}
		})
	}
}

// TestSharesOfStepsWithoutABudget: nothing reads the body of the client where no Token
// Budget reserves for the steps.
func TestSharesOfStepsWithoutABudget(t *testing.T) {
	g := newRig(t)
	x := sending("")
	x.Msg.(*filtertest.Message).Unavailable = true
	v, refused := g.compared(Options{}).Decode(t.Context(), x)
	if calls := v.(*modelcall.Calls); refused != nil || calls.Budgeted() || len(calls.All()) != 2 || calls.Tokens() != 0 {
		t.Errorf("Decode = %+v, %+v, want two calls that reserve nothing", v, refused)
	}
	if v, refused = g.compared(Options{Budgeted: true}).Decode(t.Context(), x); v == nil || refused == nil || refused.Status != http.StatusInternalServerError {
		t.Errorf("a body that nobody can read = %+v, %+v, want a fault of the Node", v, refused)
	}
}

// TestSharesOfStepsAreBounded: to count the body of the client takes the memory of a decode,
// which is given back, and no more than the Node allows for a request.
func TestSharesOfStepsAreBounded(t *testing.T) {
	g := newRig(t)
	steps := g.compared(Options{Budgeted: true})
	const message = `{"role":"user","content":"` + "Which bees sting, and why do the others not? " + `"}`
	messages := `{"messages":[` + strings.Repeat(message+",", 10_000) + message + `]}`
	numbers := `{"question":[1` + strings.Repeat(",1", 1<<17) + `]}`
	for _, tt := range []struct {
		name  string
		body  string
		limit int64
		full  func(n int64) bool
		// request is limits.maxRequestBodyBytes.
		request int64
		status  int
		code    string
	}{
		{"messages take less than eight times the body", messages, 0, func(n int64) bool { return n > int64(len(messages))*8+64<<10 }, 4 << 20, 0, ""},
		{"numbers take more", numbers, 0, nil, 4 << 20, 0, ""},
		{"no room", messages, 1 << 10, nil, 4 << 20, http.StatusServiceUnavailable, "RZ-RT-004"},
		{"no room for more", numbers, 0, func(n int64) bool { return n > int64(len(numbers))*8+64<<10 }, 4 << 20, http.StatusServiceUnavailable, "RZ-RT-004"},
		{"more than the Node allows", numbers, 0, nil, 300 << 10, http.StatusRequestEntityTooLarge, "RZ-RT-003"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			g.env.Limits.RequestBody = tt.request
			x := sending(tt.body)
			x.Budget.Limit = tt.limit
			most := int64(0)
			x.Budget.Full = func(n int64) bool {
				if tt.full != nil && tt.full(n) {
					return true
				}
				most = max(most, n)
				return false
			}
			_, refused := steps.Decode(t.Context(), x)
			if status, code := answered(refused); status != tt.status || code != tt.code {
				t.Errorf("the request is refused with %d %s, want %d %s", status, code, tt.status, tt.code)
			}
			// The count comes on top of what the decode holds.
			if allowed := filter.DecodedLimitFactor*tt.request + estimate.MaxBytes; most > allowed {
				t.Errorf("%d bytes are reserved at once, and a request may take %d", most, allowed)
			}
			if n := x.Budget.Reserved; n != 0 {
				t.Errorf("%d bytes stay reserved", n)
			}
		})
	}
}

// slow is a clock of a slow Node: each look at it takes 100 µs, and so does the encoding of
// each KiB of a text.
type slow struct{ *clocktest.Fake }

// Now implements clock.Clock.
func (c slow) Now() time.Time {
	c.Advance(100 * time.Microsecond)
	return c.Fake.Now()
}

// Since implements clock.Clock.
func (c slow) Since(t time.Time) time.Duration { return c.Now().Sub(t) }

// TestSharesOfLongTexts: the samples of a text that is too long to encode whole reach its end
// on a slow Node too, for a request and for the share of a step that sends the body of the
// client. Each request has other samples, and none is let through without random bytes for
// their places.
func TestSharesOfLongTexts(t *testing.T) {
	s := sized(t, askings()[0])
	estimator, err := estimate.New(slow{clocktest.New(epoch())})
	if err != nil {
		t.Fatal(err)
	}
	s.env.Estimator, s.env.Random = estimator, &counting{}
	// The end of the text has four times as many tokens for a KiB as its beginning.
	const front, back = 600, 300
	body := `{"model":"chat","messages":[{"role":"user","content":"` + strings.Repeat(" the", front<<8) + strings.Repeat("1 2 3 4 ", back<<7) + `"}]}`
	want := int64(front<<8+back<<10) * 3 / 2
	seen := map[int64]bool{}
	for range 5 {
		read, ok := readOf(t, s, "/v1/chat/completions", body)
		if !ok {
			t.Fatal("the decoder of the step refuses the body")
		}
		seen[read] = true
		for of, n := range map[string]int64{"request": read, "share": inputOf(t, s, body)} {
			if n < want*9/10 || n > want*11/10 {
				t.Errorf("the %s has %d tokens, want about %d", of, n, want)
			}
		}
	}
	if len(seen) == 1 {
		t.Error("five requests have the same samples")
	}

	s.env.Random = iotest.ErrReader(errors.New("no random bytes"))
	x := sending(body)
	_, refused := s.Decode(t.Context(), x)
	if status, _ := answered(refused); status != http.StatusInternalServerError || x.Budget.Reserved != 0 {
		t.Errorf("without random bytes the composition is refused with %+v, and %d bytes stay reserved", refused, x.Budget.Reserved)
	}
	call := modelcall.New(modelcall.Options{Limits: s.env.Limits}).Add("ask", s.steps[0].Upstream.Upstream)
	d := decoder{env: s.env, up: s.steps[0].Upstream, o: s.o, memory: x}
	_, err = d.decode(call, dialect.Input{Method: http.MethodPost, Path: "/v1/chat/completions", Body: []byte(body)})
	if status, _ := answered(refusal(call, err)); err == nil || status != http.StatusInternalServerError || x.Budget.Reserved != 0 {
		t.Errorf("without random bytes the request is refused with %d (%v), and %d bytes stay reserved", status, err, x.Budget.Reserved)
	}
}

// TestInputsReserveFirst: whatever the body of the client is made of, what it takes to count
// it as the input of a step is reserved before it is there, and goes back.
func TestInputsReserveFirst(t *testing.T) {
	g := newRig(t)
	g.env.Limits.RequestBody = 4 << 20
	steps := g.compared(Options{Budgeted: true})
	draft := steps.steps[0].drafts[0]
	const text = "Which bees sting, and why do the others not? "
	message := func(content string) string { return `{"role":"user","content":` + content + `}` }
	var works []allocs.Work
	for name, body := range map[string]string{
		"messages":               `{"messages":[` + strings.Repeat(message(`"`+text+`"`)+",", 5000) + message(`"a"`) + `]}`,
		"a text with escapes":    `{"messages":[` + message(`"`+strings.Repeat(`a\n\"b\"`, 20_000)+`"`) + `]}`,
		"a long text":            `{"messages":[` + message(`"`+strings.Repeat(text, 5000)+`"`) + `]}`,
		"numbers":                `{"question":[1` + strings.Repeat(",1", 1<<16) + `]}`,
		"token IDs":              `{"input":[1` + strings.Repeat(",1", 1<<16) + `]}`,
		"members":                `{"question":{"a":[` + strings.Repeat(`{"b":"c"},`, 10_000) + `{}]}}`,
		"no JSON":                strings.Repeat(text, 5000),
		"an end that is no JSON": `{"messages":[` + strings.Repeat(message(`"`+text+`"`)+",", 5000),
	} {
		sent := []byte(body)
		works = append(works, allocs.Work{Name: name, Do: func(b *allocs.Ledger) (any, int64, error) {
			in, err := steps.inputs(b, sent, draft)
			return in, 0, err
		}})
	}
	allocs.CheckRefusals(t, works...)
	allocs.CheckFirst(t, works...)
}

// TestStepsKeepToTheirShare: beside a Token Budget a step caps the output of its model
// at the limit of that and at what is reserved for the step, whatever its request says.
func TestStepsKeepToTheirShare(t *testing.T) {
	for _, tt := range []struct{ name, model, more, want string }{
		{"no cap of the client", "quick", "", `"max_completion_tokens":40`},
		{"a smaller one", "quick", `"max_tokens":7`, `"max_completion_tokens":7`},
		{"a larger one", "quick", `"max_completion_tokens":9000`, `"max_completion_tokens":40`},
		{"a larger one for another model", "wide", `"max_completion_tokens":9000`, `"max_completion_tokens":200`},
		{"a model without a limit", "free", "", `"max_completion_tokens":200`},
	} {
		t.Run(tt.name, func(t *testing.T) {
			g := newRig(t)
			g.provider("acme", v1alpha1.AIDialectOpenAI)
			r := g.route(setup{options: Options{Budgeted: true}, models: []*modelcall.Model{
				g.model("quick", capped(), "acme"), g.model("wide", limits(v1alpha1.AIModelLimits{MaxOutputTokens: ptr(int64(200))}), "acme"), g.model("free", v1alpha1.AIModelSpec{}, "acme"),
			}})
			s, _ := g.step(r, 1<<20, request{body: strings.Replace(chat(tt.more), `"chat"`, `"`+tt.model+`"`, 1)})
			if s.status != http.StatusOK {
				t.Fatalf("answered %d %s (%v): %s", s.status, s.problem, s.err, s.got)
			}
			if body := string(g.call("acme", 0).Body); !strings.Contains(body, tt.want) {
				t.Errorf("the provider has got %s, want one with %s", body, tt.want)
			}
			if got := s.calls.Step("ask").Share().Output; got != 200 {
				t.Errorf("the step may use %d tokens of output, want the 200 of the largest limit", got)
			}
		})
	}
}

// answered returns the status and the code of a refusal, and nothing of none.
func answered(r *filter.Response) (status int, code string) {
	if r == nil {
		return 0, ""
	}
	return r.Status, r.Code
}
