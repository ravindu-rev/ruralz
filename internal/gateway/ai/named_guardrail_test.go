// Copyright 2027 Revington
// SPDX-License-Identifier: Apache-2.0

package ai

import (
	"fmt"
	"maps"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/ravindu-rev/ruralz/internal/ai/dialect"
	"github.com/ravindu-rev/ruralz/internal/ai/modelcall"
	"github.com/ravindu-rev/ruralz/internal/filter"
	"github.com/ravindu-rev/ruralz/internal/filter/filtertest"
	"github.com/ravindu-rev/ruralz/internal/gateway/ai/credential"
	"github.com/ravindu-rev/ruralz/internal/testkit/mockai"
	"github.com/ravindu-rev/ruralz/pkg/config/v1alpha1"
)

// Tests of the guardrail of Amazon Bedrock that a client of the API of OpenAI names in the
// header of its request (docs/architecture/06-ai-llm-gateway.md "Native passthrough").

// The header fields that name a guardrail, in the form that a Header has.
const (
	guardrailID      = "X-Amzn-Bedrock-Guardrailidentifier"
	guardrailVersion = "X-Amzn-Bedrock-Guardrailversion"
	guardrailTrace   = "X-Amzn-Bedrock-Trace"
)

// guardrailNamed is what the header of a request says of a guardrail, with "" for a field that
// is not there.
type guardrailNamed struct{ id, version, trace string }

// header returns the header in which a client names n.
func (n guardrailNamed) header() http.Header {
	h := http.Header{}
	n.set(h)
	return h
}

// set puts n in the place of what h names, as a Policy does.
func (n guardrailNamed) set(h http.Header) {
	for field, value := range map[string]string{guardrailID: n.id, guardrailVersion: n.version, guardrailTrace: n.trace} {
		if value == "" {
			h.Del(field)
		} else {
			h.Set(field, value)
		}
	}
}

// guarded is what the client of these tests names unless a test says something else.
func guarded() guardrailNamed { return guardrailNamed{"abc123", "7", "ENABLED"} }

// gets checks that the call number n of the provider has the guardrail want where its API
// reads that, and nothing of one anywhere else: one of bedrock in the body of Converse, and any
// other one in the header. The zero value is no guardrail.
func (g *rig) gets(name string, n int, want guardrailNamed) {
	g.t.Helper()
	c := g.call(name, n)
	config, header := "", want.header()
	if g.providers[name].Spec.Dialect == v1alpha1.AIDialectBedrock {
		if !strings.Contains(c.URI, "/converse") {
			g.t.Errorf("%s is called at %s, want Converse", name, c.URI)
		}
		header = http.Header{}
		if want.id != "" {
			config = `{"guardrailIdentifier":"` + want.id + `","guardrailVersion":"` + want.version + `"`
			if want.trace != "" {
				config += `,"trace":"` + strings.ToLower(want.trace) + `"`
			}
			config += "}"
		}
	}
	if got := member(g.t, c.Body, "guardrailConfig"); got != config {
		g.t.Errorf("the call %d of %s has the guardrailConfig %s, want %s", n, name, got, config)
	}
	sent := maps.Clone(c.Header)
	maps.DeleteFunc(sent, func(field string, _ []string) bool { return !strings.HasPrefix(field, "X-Amzn-Bedrock-") })
	if !maps.EqualFunc(sent, header, slices.Equal) {
		g.t.Errorf("the header of the call %d of %s has %v of a guardrail, want %v", n, name, sent, header)
	}
	if c.Problem != "" {
		g.t.Errorf("%s says: %s", name, c.Problem)
	}
}

// guardedSurfaces are those where a client names a guardrail in its header: Chat Completions and
// Responses, of openai and of the façade.
func guardedSurfaces() []surface {
	openai := v1alpha1.AIDialectOpenAI
	out := []surface{{"chat", openai, named("chat").q}, {"responses", openai, named("responses").q}}
	for _, api := range facades() {
		out = append(out, surface{"façade " + api.name, "", api.ask(false, "")})
	}
	return out
}

// candidateAt is the account that a candidate is at: what it speaks, and whether its address is
// one of Amazon Bedrock.
type candidateAt struct {
	dialect v1alpha1.AIDialect
	bedrock bool
}

// open starts the provider name with the account a.
func (a candidateAt) open(g *rig, name string) {
	g.t.Helper()
	var change []func(*v1alpha1.AIProviderSpec)
	if a.bedrock {
		change = append(change, atBedrock)
	}
	g.provider(name, a.dialect, change...)
}

// TestGuardrailOfTheClient: a guardrail that a client of the API of OpenAI names in its header
// reaches an account at Amazon Bedrock, whoever has written the body: one of openai in the same
// fields, and one of bedrock in the body of Converse. Any other candidate is passed over before
// the Node asks for its credential, and where none is left the request is refused by the name of
// the field.
func TestGuardrailOfTheClient(t *testing.T) {
	const (
		detail                     = "header.x-amzn-bedrock-guardrailidentifier names a guardrail, which runs at Amazon Bedrock alone"
		openai, bedrock, anthropic = v1alpha1.AIDialectOpenAI, v1alpha1.AIDialectBedrock, v1alpha1.AIDialectAnthropic
	)
	for _, tc := range []struct {
		name string
		// accounts are those of the candidates acme and second.
		accounts []candidateAt
		// unfit are the candidates that cannot take the request, and served the one that
		// answers it, "" for none.
		unfit  []string
		served string
		// facade says that the candidates go with the façade alone.
		facade bool
	}{
		{"an account at Bedrock", []candidateAt{{openai, true}, {openai, false}}, nil, "acme", false},
		{"another provider in front of it", []candidateAt{{openai, false}, {openai, true}}, []string{"acme"}, "second", false},
		{"no account at Bedrock", []candidateAt{{openai, false}, {openai, false}}, []string{"acme", "second"}, "", false},
		{"Converse", []candidateAt{{bedrock, true}, {openai, true}}, nil, "acme", true},
		{"Converse at an address of the operator", []candidateAt{{bedrock, false}}, nil, "acme", true},
		{"another provider in front of Converse", []candidateAt{{anthropic, false}, {bedrock, false}}, []string{"acme"}, "second", true},
		{"no account at Bedrock, in two dialects", []candidateAt{{anthropic, false}, {openai, false}}, []string{"acme", "second"}, "", true},
	} {
		for _, o := range guardedSurfaces() {
			if tc.facade && o.native != "" {
				continue
			}
			for _, way := range invokeWays() {
				t.Run(tc.name+", "+o.name+", "+way.name, func(t *testing.T) {
					g := newRig(t)
					var h heard
					g.env.Report = &h
					names := []string{"acme", "second"}[:len(tc.accounts)]
					for i, a := range tc.accounts {
						a.open(g, names[i])
					}
					m := g.model("chat", capped(), names...)
					r := g.route(setup{native: o.native, models: []*modelcall.Model{m}})
					var want []string
					for _, c := range m.Candidates {
						if slices.Contains(tc.unfit, c.Name) {
							r.up.Targets[c].Credential = failing{credential.ErrOrigin}
							want = append(want, "unfit "+c.Name)
						}
					}
					q := o.q
					q.header = guarded().header()
					got := way.send(g, r, q)
					if !slices.Equal(h.lines, want) {
						t.Errorf("the Node learns %q, want %q", h.lines, want)
					}
					if tc.served == "" {
						if got.status != http.StatusBadRequest || got.code != "RZ-AI-002" || got.detail != detail || len(got.attempts) != 0 {
							t.Errorf("answered %d %s after %q: %s, want 400 RZ-AI-002: %s", got.status, got.code, got.attempts, got.detail, detail)
						}
						return
					}
					if got.status != http.StatusOK || !slices.Equal(got.attempts, []string{tc.served + " reported"}) {
						t.Fatalf("answered %d %s after %q, want an answer of %s alone: %s", got.status, got.code, got.attempts, tc.served, got.detail)
					}
					g.gets(tc.served, 0, guarded())
				})
			}
		}
	}
	t.Run("a trace without a guardrail", func(t *testing.T) {
		for _, o := range guardedSurfaces() {
			for _, a := range []candidateAt{{openai, true}, {bedrock, false}} {
				if a.dialect == bedrock && o.native != "" {
					continue
				}
				g := newRig(t)
				a.open(g, "acme")
				q := o.q
				q.header = guardrailNamed{trace: "ENABLED"}.header()
				s := g.send(g.route(setup{native: o.native, models: []*modelcall.Model{g.model("chat", capped(), "acme")}}), q)
				if s.status() != http.StatusOK {
					t.Fatalf("%s: answered %d %s", o.name, s.status(), s.code())
				}
				g.gets("acme", 0, guardrailNamed{})
			}
		}
	})
}

// orders returns every order of names.
func orders(names ...string) [][]string {
	if len(names) < 2 {
		return [][]string{names}
	}
	var out [][]string
	for i, first := range names {
		for _, rest := range orders(slices.Delete(slices.Clone(names), i, i+1)...) {
			out = append(out, append([]string{first}, rest...))
		}
	}
	return out
}

// TestGuardrailOfTheClientInEveryOrder: wherever the candidates stand, a request of the façade
// that names a guardrail goes to those that run it, in their order, each with the guardrail where
// its API reads that. The others are passed over on the way, without a call and without their
// credential, in front of a candidate that fails as behind it.
func TestGuardrailOfTheClientInEveryOrder(t *testing.T) {
	accounts := map[string]candidateAt{
		"converse": {v1alpha1.AIDialectBedrock, false}, "runtime": {v1alpha1.AIDialectOpenAI, true},
		"elsewhere": {v1alpha1.AIDialectOpenAI, false}, "messages": {v1alpha1.AIDialectAnthropic, false},
	}
	for _, order := range orders("converse", "runtime", "elsewhere", "messages") {
		for _, api := range facades() {
			t.Run(strings.Join(order, ", ")+", "+api.name, func(t *testing.T) {
				g := newRig(t)
				var h heard
				g.env.Report = &h
				for _, name := range order {
					accounts[name].open(g, name)
				}
				m := g.model("chat", capped(), order...)
				r := g.route(setup{models: []*modelcall.Model{m}, spec: noRetry()})
				// fits are the two that run the guardrail, of which the first one fails.
				var fits, want []string
				for _, c := range m.Candidates {
					switch runs := c.Name == "converse" || c.Name == "runtime"; {
					case !runs:
						r.up.Targets[c].Credential = failing{credential.ErrOrigin}
						if len(fits) < 2 {
							want = append(want, "unfit "+c.Name)
						}
					case len(fits) == 0:
						g.enqueue(c.Name, mockai.Answer{Failure: mockai.RateLimited})
						fits = append(fits, c.Name)
						want = append(want, "failed 1 "+c.Name+" failed")
					default:
						fits = append(fits, c.Name)
						want = append(want, "fallback 1 "+fits[0]+" to 2 "+c.Name)
					}
				}
				q := api.ask(false, "")
				q.header = guarded().header()
				s := g.send(r, q)
				if s.status() != http.StatusOK || !slices.Equal(s.attempts(), []string{fits[0] + " failed", fits[1] + " reported"}) {
					t.Fatalf("answered %d %s after %q: %s", s.status(), s.code(), s.attempts(), s.got.String())
				}
				if !slices.Equal(h.lines, want) {
					t.Errorf("the Node learns %q, want %q", h.lines, want)
				}
				for _, name := range fits {
					g.gets(name, 0, guarded())
				}
				for name := range accounts {
					if n := len(g.mocks[name].Calls()); !slices.Contains(fits, name) && n != 0 {
						t.Errorf("%s, which runs no guardrail, has got %d calls", name, n)
					}
				}
			})
		}
	}
}

// TestGuardrailOfTheClientRefused: a guardrail that is for the operator to choose, or that the
// client does not name in full, is refused by the name of its field before the first candidate,
// in every API and on every way, and no provider hears of the request.
func TestGuardrailOfTheClientRefused(t *testing.T) {
	for _, tc := range []struct {
		name   string
		change func(http.Header)
		detail string
	}{
		{
			"a guardrail of another account",
			func(h http.Header) { h.Set(guardrailID, "arn:aws:bedrock:eu-west-1:111122223333:guardrail/abc") },
			"header.x-amzn-bedrock-guardrailidentifier names an account",
		},
		{
			"two guardrails",
			func(h http.Header) { h.Add(guardrailID, "def456") },
			"header.x-amzn-bedrock-guardrailidentifier is there more than once",
		},
		{
			"a guardrail without its version",
			func(h http.Header) { h.Del(guardrailVersion) },
			"header.x-amzn-bedrock-guardrailversion is missing beside the ID of a guardrail",
		},
		{
			"a version without its guardrail",
			func(h http.Header) { h.Del(guardrailID) },
			"header.x-amzn-bedrock-guardrailidentifier is missing beside the version of a guardrail",
		},
	} {
		for _, o := range guardedSurfaces() {
			for _, way := range invokeWays() {
				t.Run(tc.name+", "+o.name+", "+way.name, func(t *testing.T) {
					g := newRig(t)
					var h heard
					g.env.Report = &h
					first := candidateAt{v1alpha1.AIDialectOpenAI, true}
					if o.native == "" {
						first.dialect = v1alpha1.AIDialectBedrock
					}
					first.open(g, "acme")
					candidateAt{v1alpha1.AIDialectOpenAI, true}.open(g, "second")
					q := o.q
					q.header = guarded().header()
					tc.change(q.header)
					got := way.send(g, g.route(setup{native: o.native, models: []*modelcall.Model{g.model("chat", capped(), "acme", "second")}}), q)
					if got.status != http.StatusBadRequest || got.code != "RZ-AI-002" || !strings.HasPrefix(got.detail, tc.detail) {
						t.Errorf("answered %d %s: %s, want 400 RZ-AI-002: %s", got.status, got.code, got.detail, tc.detail)
					}
					if len(got.attempts) != 0 || len(h.lines) != 0 {
						t.Errorf("the Node has got to a candidate: %q, and learns %q", got.attempts, h.lines)
					}
					for name, m := range g.mocks {
						if n := len(m.Calls()); n != 0 {
							t.Errorf("%s has got %d calls", name, n)
						}
					}
				})
			}
		}
	}
}

// TestTraceThatConverseDoesNotKnow: which words ask for the trace is up to the provider, and the
// Node knows those alone that Converse has too. A candidate of bedrock is passed over for any
// other one, which one of openai at Amazon Bedrock gets as it is.
func TestTraceThatConverseDoesNotKnow(t *testing.T) {
	asked := guardrailNamed{"abc123", "7", "ENABLED_BRIEFLY"}
	for _, api := range facades() {
		for _, way := range invokeWays() {
			t.Run(api.name+", "+way.name, func(t *testing.T) {
				g := newRig(t)
				var h heard
				g.env.Report = &h
				candidateAt{v1alpha1.AIDialectBedrock, true}.open(g, "acme")
				candidateAt{v1alpha1.AIDialectOpenAI, true}.open(g, "second")
				q := api.ask(false, "")
				q.header = asked.header()
				got := way.send(g, g.route(setup{models: []*modelcall.Model{g.model("chat", capped(), "acme", "second")}}), q)
				if got.status != http.StatusOK || !slices.Equal(got.attempts, []string{"second reported"}) || !slices.Equal(h.lines, []string{"unfit acme"}) {
					t.Fatalf("answered %d %s after %q, and the Node learns %q: %s", got.status, got.code, got.attempts, h.lines, got.detail)
				}
				g.gets("second", 0, asked)

				const detail = "header.x-amzn-bedrock-trace has no counterpart in dialect bedrock"
				got = way.send(g, g.route(setup{models: []*modelcall.Model{g.model("chat", capped(), "acme")}}), q)
				if got.status != http.StatusBadRequest || got.code != "RZ-AI-002" || got.detail != detail || len(got.attempts) != 0 {
					t.Errorf("answered %d %s after %q: %s, want 400 RZ-AI-002: %s", got.status, got.code, got.attempts, got.detail, detail)
				}
				if n := len(g.mocks["acme"].Calls()); n != 0 {
					t.Errorf("the provider of bedrock has got %d calls", n)
				}
			})
		}
	}
}

// TestGuardrailOfTheClientIntervenes: an answer of Converse in which the guardrail of the client
// has put its own words ends in both APIs of the façade as the table of reasons says for
// guardrail_intervened. It is an answer, which no other candidate is asked behind, and the trace
// that the client has asked for, which quotes what the model wrote, is not in it.
func TestGuardrailOfTheClientIntervenes(t *testing.T) {
	for _, api := range facades() {
		for _, stream := range []bool{false, true} {
			for _, at := range []mockai.UsageAt{mockai.UsageLast, mockai.UsageNever} {
				t.Run(fmt.Sprintf("%s, streamed %v, usage %q", api.name, stream, at), func(t *testing.T) {
					g := newRig(t)
					candidateAt{v1alpha1.AIDialectBedrock, false}.open(g, "acme")
					candidateAt{v1alpha1.AIDialectOpenAI, true}.open(g, "second")
					g.enqueue("acme", mockai.Answer{Text: []string{"Not here."}, Stop: mockai.StopGuardrail, UsageAt: at})
					spec := capped()
					spec.ContentPolicyFallback = ptr(true)
					q := api.ask(stream, "")
					q.header = guarded().header()
					s := g.send(g.route(setup{models: []*modelcall.Model{g.model("chat", spec, "acme", "second")}}), q)
					settled := "acme reported"
					if at == mockai.UsageNever {
						settled = "acme none_reported"
					}
					if s.status() != http.StatusOK || s.code() != "" || !slices.Equal(s.attempts(), []string{settled}) {
						t.Fatalf("answered %d %s after %v, want the answer of acme, %s", s.status(), s.code(), s.attempts(), settled)
					}
					got := s.got.String()
					if read := api.read(t, got, stream); read.text != "Not here." || read.finish != "content_filter" {
						t.Errorf("the client reads %q, which ends with %q, want the words of the guardrail and content_filter", read.text, read.finish)
					}
					for _, of := range []string{"abc123", "trace", "modelOutput", "ssessment"} {
						if strings.Contains(got, of) {
							t.Errorf("the client reads %s of the trace in\n%s", of, got)
						}
					}
					if a := s.calls.One().Attempts()[0]; a.Stop != dialect.StopGuardrail || a.Reason != "guardrail_intervened" || a.Failure != nil {
						t.Errorf("the attempt ends with %v for %q and the failure %+v, want an answer that the guardrail has ended", a.Stop, a.Reason, a.Failure)
					}
					g.gets("acme", 0, guarded())
				})
			}
		}
	}
}

// TestGuardrailOfAPolicy: a Policy of the Upstream sees the guardrail that the client names, and
// what it makes of that is what a candidate of bedrock runs, for each attempt anew, also where
// only the operator may choose it.
func TestGuardrailOfAPolicy(t *testing.T) {
	const arn = "arn:aws:bedrock:eu-west-1:111122223333:guardrail/def456"
	for _, tc := range []struct {
		name string
		// client is what the client names, and of what the Policy leaves of it for an
		// attempt.
		client guardrailNamed
		of     func(attempt int) guardrailNamed
	}{
		{"one for a client without a guardrail", guardrailNamed{}, func(int) guardrailNamed { return guardrailNamed{arn, "DRAFT", "DISABLED"} }},
		{"another one", guarded(), func(int) guardrailNamed { return guardrailNamed{arn, "DRAFT", "ENABLED_FULL"} }},
		{"no trace", guarded(), func(int) guardrailNamed { return guardrailNamed{"abc123", "7", ""} }},
		{"none", guarded(), func(int) guardrailNamed { return guardrailNamed{} }},
		{"another one for each attempt", guarded(), func(attempt int) guardrailNamed { return guardrailNamed{"abc123", strconv.Itoa(attempt), "ENABLED"} }},
		{"one for the second attempt alone", guarded(), func(attempt int) guardrailNamed {
			if attempt == 1 {
				return guardrailNamed{}
			}
			return guarded()
		}},
	} {
		for _, api := range facades() {
			for _, way := range invokeWays() {
				t.Run(tc.name+", "+api.name+", "+way.name, func(t *testing.T) {
					g := newRig(t)
					candidateAt{v1alpha1.AIDialectBedrock, false}.open(g, "acme")
					g.enqueue("acme", mockai.Answer{Failure: mockai.Broken})
					q := api.ask(false, "")
					q.header = tc.client.header()
					var seen []string
					q.hooks = &hooks{request: func(leg *filter.Leg) *filter.Response {
						seen = append(seen, leg.Request.Header.Get(guardrailID))
						tc.of(leg.Attempt).set(leg.Request.Header)
						return nil
					}}
					got := way.send(g, g.route(setup{models: []*modelcall.Model{g.model("chat", capped(), "acme")}, retryOn: anyFailure}), q)
					if got.status != http.StatusOK || !slices.Equal(got.attempts, []string{"acme failed", "acme reported"}) {
						t.Fatalf("answered %d %s after %q: %s", got.status, got.code, got.attempts, got.detail)
					}
					if want := []string{tc.client.id, tc.client.id}; !slices.Equal(seen, want) {
						t.Errorf("the Policy sees the guardrails %q, want %q", seen, want)
					}
					for i := range 2 {
						g.gets("acme", i, tc.of(i+1))
					}
				})
			}
		}
	}
	t.Run("half of one", func(t *testing.T) {
		g := newRig(t)
		candidateAt{v1alpha1.AIDialectBedrock, false}.open(g, "acme")
		q := facades()[0].ask(false, "")
		q.header = guarded().header()
		q.hooks = &hooks{request: func(leg *filter.Leg) *filter.Response {
			leg.Request.Header.Del(guardrailVersion)
			return nil
		}}
		s := g.send(g.route(setup{models: []*modelcall.Model{g.model("chat", capped(), "acme")}}), q)
		const detail = "header.x-amzn-bedrock-guardrailversion is missing beside the ID of a guardrail"
		if s.status() != http.StatusBadRequest || s.code() != "RZ-AI-002" || s.refused.Detail != detail || len(g.mocks["acme"].Calls()) != 0 {
			t.Errorf("answered %d %s: %s, want 400 RZ-AI-002: %s", s.status(), s.code(), s.got.String(), detail)
		}
	})
	t.Run("behind the surface decoder", func(t *testing.T) {
		for _, api := range facades() {
			g := newRig(t)
			candidateAt{v1alpha1.AIDialectBedrock, false}.open(g, "acme")
			q, want := api.ask(false, ""), guardrailNamed{arn, "3", ""}
			q.header = guarded().header()
			q.forward = func(x *filtertest.Exchange) { want.set(x.Hdr) }
			if s := g.send(g.route(setup{models: []*modelcall.Model{g.model("chat", capped(), "acme")}}), q); s.status() != http.StatusOK {
				t.Fatalf("answered %d %s: %s", s.status(), s.code(), s.got.String())
			}
			g.gets("acme", 0, want)
		}
	})
}

// TestGuardrailOfTheClientRetryAfter: a client whose guardrail only one candidate runs learns
// when that one is back, whatever else the model of the Route has.
func TestGuardrailOfTheClientRetryAfter(t *testing.T) {
	for _, api := range facades() {
		t.Run(api.name, func(t *testing.T) {
			g := newRig(t)
			candidateAt{v1alpha1.AIDialectAnthropic, false}.open(g, "acme")
			candidateAt{v1alpha1.AIDialectBedrock, false}.open(g, "second")
			g.enqueue("second", mockai.Answer{Failure: mockai.RateLimited, Header: http.Header{"Retry-After": {"60"}}})
			r := g.route(setup{models: []*modelcall.Model{g.model("chat", capped(), "acme", "second")}, spec: noRetry()})
			q := api.ask(false, "")
			q.header = guarded().header()
			for _, want := range []string{"503 RZ-AI-005 [60]", "503 RZ-AI-004 [50]"} {
				s := g.send(r, q)
				if s.refused == nil {
					t.Fatalf("answered %d: %s", s.status(), s.got.String())
				}
				if got := fmt.Sprintf("%d %s %s", s.status(), s.code(), s.refused.Header["Retry-After"]); got != want {
					t.Errorf("the client gets %s, want %s", got, want)
				}
				g.clk.Advance(10 * time.Second)
			}
		})
	}
}
