// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package ai

import (
	"context"
	"errors"
	"io"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"testing"
	"testing/iotest"
	"time"

	"github.com/ravindu-rev/ruralz/internal/ai/modelcall"
	"github.com/ravindu-rev/ruralz/internal/errcode"
	"github.com/ravindu-rev/ruralz/internal/expr"
	"github.com/ravindu-rev/ruralz/internal/filter"
	"github.com/ravindu-rev/ruralz/internal/filter/filtertest"
	"github.com/ravindu-rev/ruralz/internal/gateway/snapshot"
	"github.com/ravindu-rev/ruralz/internal/gateway/upstream"
	"github.com/ravindu-rev/ruralz/internal/routematch"
	"github.com/ravindu-rev/ruralz/internal/telemetry/emit"
	"github.com/ravindu-rev/ruralz/internal/testkit/mockai"
	"github.com/ravindu-rev/ruralz/pkg/config/v1alpha1"
)

// stepped is what has become of the step of a composition that calls an ai Upstream.
type stepped struct {
	x      *filtertest.Exchange
	calls  *modelcall.Calls
	status int
	header http.Header
	got    string
	// problem is the code of a refusal, or that of the error of the step, and detail
	// what the refusal says.
	problem, detail string
	err             error
	// attempts are those of the record that the onLog Policies read, as
	// "<candidate> <settlement>".
	attempts []string
}

// clientBody says that a step sends the body of the client along. The Forwarder reads
// that from the exchange.
type clientBody struct{ snapshot.RequestBody }

// step runs the step ask of a composition, which calls the Upstream of r at the target
// that q has with an answer of at most most bytes, for a client that has sent what else is
// in q. Like the composition engine it reads the answer whole and closes it, before the
// onLog Policies run, and asks for nothing else where the step has panicked.
func (g *rig) step(r *Route, most int64, q request) (s *stepped, fault any) {
	g.t.Helper()
	if q.method == "" {
		q.method = http.MethodPost
	}
	if q.path == "" {
		q.path = "/v1/chat/completions"
	}
	if q.header == nil {
		q.header = http.Header{}
	}
	if q.body != "" && q.header["Content-Type"] == nil {
		q.header["Content-Type"] = []string{"application/json"}
	}
	s = &stepped{x: &filtertest.Exchange{
		ID: "request-1", MethodV: http.MethodPost, PathV: "/digest", Hdr: q.header, SchemeV: "https", HostV: "api.example.com",
		Msg:   &filtertest.Message{Hdr: q.header, Raw: []byte(q.body), PathV: "/digest"},
		VarsV: &expr.Vars{Request: &expr.Request{Method: http.MethodPost, Path: "/digest"}, Region: g.env.Region},
	}}
	if q.principal != "" {
		s.x.Ident = &filter.Identity{Principal: q.principal}
	}
	ctx, end := context.WithCancel(g.t.Context())
	defer end()
	ctx, span := g.spans.StartServer(ctx, &emit.Decision{}, http.MethodPost, emit.ServerAttrs{})
	defer func() { span.End(http.StatusOK, "", "") }()
	steps := NewSteps(&g.env, r.o)
	steps.Add(Step{Name: "ask", Upstream: r.up, Method: q.method, Path: q.path})
	v, refused := steps.Decode(ctx, s.x)
	if refused != nil {
		g.t.Fatalf("Decode refuses the request with %+v, before the step runs", refused)
	}
	s.x.ProtocolV, s.calls = v, v.(*modelcall.Calls)
	g.calls = append(g.calls, s.calls)
	o := &snapshot.Outbound{X: s.x, Deadline: g.clk.Now().Add(time.Minute)}
	if q.body != "" {
		o.Body = clientBody{}
	}
	if q.hooks != nil {
		o.Hooks = q.hooks
	}
	defer func() { fault = recover() }()
	u, err := steps.Leg(ctx, o, upstream.Target{Step: "ask", Method: q.method, Path: q.path, RawQuery: q.query, MaxBodyBytes: most})
	left := told{calls: s.calls, path: q.path}
	switch {
	case err != nil:
		s.err = err
		s.problem, _ = errcode.CodeOf(err)
	case u.Generated != nil:
		s.status, s.header, s.problem, s.detail, left.generated = u.Generated.Status, u.Generated.Header, u.Generated.Code, u.Generated.Detail, true
	default:
		s.status, s.header = u.Status, u.Header
		read := q.read
		if read == nil {
			read = io.ReadAll
		}
		b, err := read(u.Body)
		if s.got = string(b); err != nil {
			g.t.Errorf("reading the answer: %v", err)
		}
		_ = u.Body.Close()
		left.got, left.endpoint = s.got, u.Endpoint
	}
	if q.read == nil {
		g.told(span, left)
	}
	for _, record := range s.calls.Records() {
		for _, a := range record.Attempts {
			s.attempts = append(s.attempts, a.Candidate+" "+string(a.Settlement))
		}
	}
	return s, nil
}

// noRetry leaves one attempt for each candidate.
func noRetry() v1alpha1.UpstreamSpec {
	return v1alpha1.UpstreamSpec{Retries: &v1alpha1.Retries{Attempts: ptr(int32(0))}}
}

// TestStepPolicies: the Policies of the Upstream get the request of a step before it has
// a candidate, and the surface decoder reads what they leave. The first candidate gets
// that without another run of them, and for the next one they run again on the request of
// the client. What they add goes to the provider, and a parameter of the client that they
// take away is no part of the call.
func TestStepPolicies(t *testing.T) {
	const completions, responses, generate = "/v1/chat/completions", "/v1/responses", "/v1beta/models/chat:generateContent"
	contents := request{path: generate, body: `{"contents":[{"parts":[{"text":"Say hello."}]}]}`}
	asked := func(q request, query string) request {
		q.query = query
		return q
	}
	query := func(query string) func(*http.Request) {
		return func(q *http.Request) { q.URL.RawQuery = query }
	}
	body := func(b string) func(*http.Request) {
		return func(q *http.Request) { q.Body, q.ContentLength = io.NopCloser(strings.NewReader(b)), int64(len(b)) }
	}
	for _, tt := range []struct {
		name   string
		q      request
		change func(*http.Request)
		// uri is that of the provider acme, field its X-Team, and sent is in its body.
		uri, field, sent string
	}{
		{"nothing", request{body: chat("")}, func(*http.Request) {}, completions, "", "Say hello."},
		{"a field", request{body: chat("")}, func(q *http.Request) { q.Header.Set("X-Team", "blue") }, completions, "blue", "Say hello."},
		{"a parameter that stays", asked(contents, "alt=json"), func(*http.Request) {}, "/v1beta/models/acme-model:generateContent?alt=json", "", "Say hello."},
		{"a parameter more", contents, query("alt=json"), "/v1beta/models/acme-model:generateContent?alt=json", "", "Say hello."},
		{"a parameter less", asked(contents, "topic=bees"), query(""), "/v1beta/models/acme-model:generateContent", "", "Say hello."},
		{"another parameter", asked(contents, "topic=bees&alt=json"), query("alt=json"), "/v1beta/models/acme-model:generateContent?alt=json", "", "Say hello."},
		{"a parameter with another value", asked(contents, "alt=json"), query("alt=sse"), "/v1beta/models/acme-model:generateContent?alt=sse", "", "Say hello."},
		{"another path", request{path: "/ask", body: chat("")}, func(q *http.Request) { routematch.SetRequestPath(q.URL, completions) }, completions, "", "Say hello."},
		{"another body", request{body: `{"topic":"bees"}`}, body(strings.Replace(chat(""), "Say hello.", "About bees.", 1)), completions, "", "About bees."},
		{"a body where the client has none", request{}, body(chat("")), completions, "", "Say hello."},
		{"nothing of Responses", respond(""), func(*http.Request) {}, responses, "", "Say hello."},
		{"the path of Responses", request{path: "/ask", body: respond("").body}, func(q *http.Request) { routematch.SetRequestPath(q.URL, responses) }, responses, "", "Say hello."},
		{"another body of Responses", respond(""), body(strings.Replace(respond("").body, "Say hello.", "About bees.", 1)), responses, "", "About bees."},
	} {
		t.Run(tt.name, func(t *testing.T) {
			g := newRig(t)
			of := setup{spec: noRetry()}
			d := v1alpha1.AIDialectOpenAI
			if tt.q.path == generate {
				d, of.native = v1alpha1.AIDialectGemini, v1alpha1.AIDialectGemini
			}
			g.provider("acme", d)
			g.provider("second", d)
			g.enqueue("acme", mockai.Answer{Failure: mockai.Overloaded})
			of.models = []*modelcall.Model{g.model("chat", capped(), "acme", "second")}
			h := &hooks{request: func(leg *filter.Leg) *filter.Response {
				tt.change(leg.Request)
				return nil
			}}
			tt.q.hooks, tt.q.header = h, http.Header{"X-Api-Key": {clientKey}, "Accept": {"application/json"}}
			s, _ := g.step(g.route(of), 1<<20, tt.q)
			if s.status != http.StatusOK || !strings.Contains(s.got, "Hello") || !slices.Equal(s.attempts, []string{"acme failed", "second reported"}) {
				t.Fatalf("answered %d %s (%v): %s after %q", s.status, s.problem, s.err, s.got, s.attempts)
			}
			for _, name := range []string{"acme", "second"} {
				uri := strings.Replace(tt.uri, "acme", name, 1)
				if c := g.call(name, 0); c.URI != uri || c.Header.Get("X-Team") != tt.field || !strings.Contains(string(c.Body), tt.sent) || c.Header.Get("X-Api-Key") != "" {
					t.Errorf("%s has got %s with the header %v and %s, want %s with %q and %s", name, c.URI, c.Header, c.Body, uri, tt.field, tt.sent)
				}
			}
			if len(h.legs) != 2 || h.begun != 1 || h.ended != 1 {
				t.Fatalf("the Policies ran %d times in %d legs, of which %d have ended, want twice in one", len(h.legs), h.begun, h.ended)
			}
			path, address := tt.q.path, []string{"", strings.TrimPrefix(strings.TrimSuffix(g.mocks["second"].URL(), "/"), "https://")}
			if path == "" {
				path = completions
			}
			for i, leg := range h.legs {
				q := leg.Request
				if leg.Upstream != "llm" || leg.Step != "ask" || leg.Attempt != i+1 || leg.Endpoint != address[i] || leg.MaxBodyBytes != 1<<20 {
					t.Errorf("the attempt %d is %+v, want the step at %q", i+1, leg, address[i])
				}
				if q.Method != http.MethodPost || q.URL.Path != path || q.URL.RawQuery != tt.q.query || q.Header.Get("X-Team") != "" || q.Header.Get("X-Api-Key") != "" || q.Header.Get("Accept") != "application/json" {
					t.Errorf("the Policies get %s %s with %v for the attempt %d, want the request of the client", q.Method, q.URL, q.Header, i+1)
				}
			}
			if f, ok := s.calls.Step("ask").Format(); ok || s.x.VarsV.AI != nil {
				t.Errorf("the step leaves the format %+v and the variables %+v to the request, want none", f, s.x.VarsV.AI)
			}
		})
	}
}

// TestStepBetas: before a step has a candidate its Policies see each beta that some
// candidate may get. The one that is asked gets those alone that its AIProvider allows,
// and what the Policies have added.
func TestStepBetas(t *testing.T) {
	g := newRig(t)
	allow := func(betas ...string) func(*v1alpha1.AIProviderSpec) {
		return func(s *v1alpha1.AIProviderSpec) { s.AllowedBetas = betas }
	}
	g.provider("acme", v1alpha1.AIDialectAnthropic, allow("a-1", "c-1"))
	g.provider("second", v1alpha1.AIDialectAnthropic, allow("b-1", "c-1"))
	g.enqueue("acme", mockai.Answer{Failure: mockai.Overloaded})
	r := g.route(setup{native: v1alpha1.AIDialectAnthropic, models: []*modelcall.Model{g.model("chat", capped(), "acme", "second")}, spec: noRetry()})
	var seen []string
	h := &hooks{request: func(leg *filter.Leg) *filter.Response {
		betas := strings.Join(leg.Request.Header["Anthropic-Beta"], ",")
		seen = append(seen, betas)
		leg.Request.Header["Anthropic-Beta"] = []string{betas + ",own-1"}
		return nil
	}}
	s, _ := g.step(r, 1<<20, request{
		path: "/v1/messages", hooks: h, body: `{"model":"chat","max_tokens":9,"messages":[{"role":"user","content":"Say hello."}]}`,
		header: http.Header{"Anthropic-Version": {"2023-06-01"}, "Anthropic-Beta": {"a-1, b-1", "x-1"}},
	})
	if s.status != http.StatusOK {
		t.Fatalf("answered %d %s (%v): %s", s.status, s.problem, s.err, s.got)
	}
	if len(seen) != 2 || !slices.Equal(listOf(seen[:1]), []string{"a-1", "b-1"}) || !slices.Equal(listOf(seen[1:]), []string{"b-1"}) {
		t.Errorf("the Policies see the betas %q, want those of both and then those of the second", seen)
	}
	for name, want := range map[string][]string{"acme": {"a-1", "own-1"}, "second": {"b-1", "own-1"}} {
		if got := listOf(g.call(name, 0).Header["Anthropic-Beta"]); !slices.Equal(got, want) {
			t.Errorf("%s gets the betas %q, want %q", name, got, want)
		}
	}
}

// TestStepWithoutACall: what ends a step before a provider hears of it. The answer of a
// Policy takes the place of the model's, a body that a Policy writes has the limits of a
// client's, and nothing of the request stays behind.
func TestStepWithoutACall(t *testing.T) {
	body := func(r io.Reader, n int64) func(*rig, *filter.Leg) *filter.Response {
		return func(_ *rig, leg *filter.Leg) *filter.Response {
			leg.Request.Body, leg.Request.ContentLength = io.NopCloser(r), n
			return nil
		}
	}
	for _, tt := range []struct {
		name   string
		policy func(*rig, *filter.Leg) *filter.Response
		status int
		code   string
	}{
		{"a Policy answers", func(*rig, *filter.Leg) *filter.Response {
			return &filter.Response{Status: http.StatusForbidden, Code: "RZ-RT-012"}
		}, 403, "RZ-RT-012"},
		{"a body over the limit", body(strings.NewReader(strings.Repeat(" ", 1<<20+1)), 1<<20+1), 413, "RZ-RT-003"},
		{"a body of unknown length over the limit", body(strings.NewReader(strings.Repeat(" ", 1<<20+1)), -1), 413, "RZ-RT-003"},
		{"a body that breaks off", body(iotest.ErrReader(errors.New("broken")), -1), 500, "RZ-RT-025"},
		{"a body that is no request", body(strings.NewReader(`{"model":"chat","messages":7}`), -1), 400, "RZ-AI-002"},
		{"no memory for the body", func(g *rig, leg *filter.Leg) *filter.Response {
			leg.Request.Body, leg.Request.ContentLength = io.NopCloser(strings.NewReader(chat(""))), int64(len(chat("")))
			g.budget.SetTotal(0)
			return nil
		}, 503, "RZ-RT-004"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			g := newRig(t)
			g.provider("acme", v1alpha1.AIDialectOpenAI)
			r := g.route(setup{models: []*modelcall.Model{g.model("chat", capped(), "acme")}})
			h := &hooks{request: func(leg *filter.Leg) *filter.Response { return tt.policy(g, leg) }}
			s, _ := g.step(r, 1<<20, request{hooks: h, body: chat("")})
			if s.status != tt.status || s.problem != tt.code || len(s.attempts) != 0 || len(g.mocks["acme"].Calls()) != 0 {
				t.Errorf("answered %d %s (%v) after %q, want %d %s without an attempt", s.status, s.problem, s.err, s.attempts, tt.status, tt.code)
			}
			if h.begun != 1 || h.ended != 1 || len(h.legs) != 1 {
				t.Errorf("%d legs began and %d ended after %d runs of the Policies, want one each", h.begun, h.ended, len(h.legs))
			}
		})
	}
}

// TestStepAnswerIsWhole: the answer of a step is one document that the Node has whole,
// with its length, in the API of every surface, and that may be as long as the
// maxBodyBytes of the step. One that is a byte longer fails the step like that of any
// Upstream, and no other candidate is asked.
func TestStepAnswerIsWhole(t *testing.T) {
	type surface struct {
		name    string
		dialect v1alpha1.AIDialect
		native  v1alpha1.AIDialect
		q       request
	}
	surfaces := []surface{{"list of openai", v1alpha1.AIDialectOpenAI, v1alpha1.AIDialectOpenAI, request{method: http.MethodGet, path: "/v1/models"}}}
	for _, op := range operations() {
		if !op.stream {
			surfaces = append(surfaces, surface{op.name, op.dialect, op.dialect, op.q})
		}
	}
	for _, d := range dialects() {
		for _, api := range facades() {
			surfaces = append(surfaces, surface{"façade " + api.name + " of " + string(d), d, "", api.ask(false, "")})
		}
	}
	for _, tt := range surfaces {
		t.Run(tt.name, func(t *testing.T) {
			g := newRig(t)
			g.provider("acme", tt.dialect)
			second := g.provider("second", tt.dialect)
			r := g.route(setup{native: tt.native, models: []*modelcall.Model{g.model("chat", capped(), "acme", "second")}, spec: noRetry()})
			s, _ := g.step(r, 1<<20, tt.q)
			most := len(s.got)
			if s.status != http.StatusOK || most == 0 || !strings.HasPrefix(s.header.Get("Content-Type"), "application/json") || s.header.Get("Content-Length") != strconv.Itoa(most) {
				t.Fatalf("answered %d %s (%v) with %v: %s", s.status, s.problem, s.err, s.header, s.got)
			}
			if tt.native != "" {
				if s, _ = g.step(r, int64(most), tt.q); s.status != http.StatusOK || len(s.got) != most {
					t.Errorf("an answer of the largest size is %d %s (%v) with %d bytes, want all %d", s.status, s.problem, s.err, len(s.got), most)
				}
			}
			if s, _ = g.step(r, int64(most)-1, tt.q); s.problem != "RZ-RT-015" || s.err == nil && s.status != http.StatusBadGateway {
				t.Errorf("a longer answer is %d %s (%v), want 502 RZ-RT-015", s.status, s.problem, s.err)
			}
			if len(s.attempts) != 1 || len(second.Calls()) != 0 {
				t.Errorf("the attempts are %q, want one alone", s.attempts)
			}
		})
	}
}

// TestAFaultOfAStepGivesEverythingBack: a panic of a Policy of the Upstream, in each of
// its Phases, or wherever the Node looks at its clock or reads the answer costs the
// request alone, as one of an AI Route does. The composition engine answers for it, and
// has nothing that it could close.
func TestAFaultOfAStepGivesEverythingBack(t *testing.T) {
	ask := request{body: chat("")}
	for _, tt := range []struct {
		name string
		// dialect is that of the providers, and q the request of the client.
		dialect v1alpha1.AIDialect
		native  bool
		q       request
		// policies are what panics at each place, beside the clock.
		policies func(here func()) *hooks
	}{
		{"the façade", v1alpha1.AIDialectOpenAI, false, ask, nil},
		{"the façade, translated into Responses", v1alpha1.AIDialectAnthropic, false, respond(""), nil},
		{"native", v1alpha1.AIDialectOpenAI, true, ask, nil},
		{"Policies", v1alpha1.AIDialectOpenAI, false, ask, func(here func()) *hooks {
			return &hooks{
				request: func(leg *filter.Leg) *filter.Response {
					here()
					b := strings.Replace(chat(""), "hello", "goodbye", 1)
					leg.Request.Body, leg.Request.ContentLength = io.NopCloser(strings.NewReader(b)), int64(len(b))
					return nil
				},
				headers: func(*filter.Leg) (bool, *filter.Response) {
					here()
					return false, nil
				},
				body: func(leg *filter.Leg) *filter.Response {
					here()
					b, err := io.ReadAll(leg.Response.Body)
					if err != nil {
						return refusing()
					}
					leg.Response.Body = io.NopCloser(strings.NewReader(string(b)))
					return nil
				},
			}
		}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			g, f := newRig(t), &faults{}
			g.env.Clock = faultyClock{g.clk, f}
			g.provider("acme", tt.dialect)
			g.provider("second", tt.dialect)
			if err := g.mocks["acme"].SetAnswer(mockai.Generate, mockai.Answer{Failure: mockai.Overloaded}); err != nil {
				t.Fatal(err)
			}
			of := setup{models: []*modelcall.Model{g.model("chat", capped(), "acme", "second")}, spec: noRetry()}
			// A slot that a fault keeps leaves none for the next request.
			of.spec.CircuitBreaker = &v1alpha1.CircuitBreaker{MaxConnections: ptr(int32(1)), MaxPendingRequests: ptr(int32(0))}
			if tt.native {
				of.native = tt.dialect
			}
			r := g.route(of)
			tap(r, f.here)
			for n := 1; ; n++ {
				q := tt.q
				if f.left = n; tt.policies != nil {
					q.hooks = tt.policies(f.here)
				}
				s, fault := g.step(r, 1<<20, q)
				if used, open := g.budget.Used(), g.spans.open(); used != 0 || len(open) != 0 {
					t.Fatalf("a fault at the place %d leaves %d bytes reserved and the spans of the attempts %v open", n, used, open)
				}
				if h := q.hooks; h != nil && h.begun != h.ended {
					t.Fatalf("a fault at the place %d leaves %d of %d legs open", n, h.begun-h.ended, h.begun)
				}
				if fault != nil {
					continue
				}
				if s.status != http.StatusOK || n < 5 {
					t.Errorf("behind %d faults the step answers %d %s (%v): are the slots taken?", n-1, s.status, s.problem, s.err)
				}
				return
			}
		})
	}
}
