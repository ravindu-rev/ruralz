// Copyright 2027 Revington
// SPDX-License-Identifier: Apache-2.0

package ai

import (
	"net/http"
	"slices"
	"strings"
	"testing"

	"github.com/ravindu-rev/ruralz/internal/ai/modelcall"
	"github.com/ravindu-rev/ruralz/internal/gateway/ai/credential"
	"github.com/ravindu-rev/ruralz/pkg/config/v1alpha1"
)

// TestGuardrailOfTheClient: a guardrail that a client of the API of OpenAI names in its header
// reaches an account at Amazon Bedrock, whoever has written the body. Any other candidate is
// passed over before the Node asks for its credential, and where none is left the request is
// refused by the name of the field
// (docs/architecture/06-ai-llm-gateway.md "Native passthrough").
func TestGuardrailOfTheClient(t *testing.T) {
	const detail = "header.x-amzn-bedrock-guardrailidentifier names a guardrail, which runs at Amazon Bedrock alone"
	guardrail := http.Header{"X-Amzn-Bedrock-Guardrailidentifier": {"abc123"}, "X-Amzn-Bedrock-Guardrailversion": {"7"}, "X-Amzn-Bedrock-Trace": {"ENABLED"}}
	openai := v1alpha1.AIDialectOpenAI
	type account struct {
		dialect v1alpha1.AIDialect
		bedrock bool
	}
	type question struct {
		name   string
		native v1alpha1.AIDialect
		q      request
	}
	questions := []question{{"chat", openai, named("chat").q}, {"responses", openai, named("responses").q}}
	for _, api := range facades() {
		questions = append(questions, question{"the façade, " + api.name, "", api.ask(false, "")})
	}
	for _, tc := range []struct {
		name string
		// accounts are those of the candidates acme and second.
		accounts []account
		// unfit are the candidates that cannot take the request, and served the one that
		// answers it, "" for none.
		unfit  []string
		served string
		// facade says that the candidates go with the façade alone.
		facade bool
	}{
		{"an account at Bedrock", []account{{openai, true}, {openai, false}}, nil, "acme", false},
		{"another provider in front of it", []account{{openai, false}, {openai, true}}, []string{"acme"}, "second", false},
		{"no account at Bedrock", []account{{openai, false}, {openai, false}}, []string{"acme", "second"}, "", false},
		{"Converse, which has it in the body", []account{{v1alpha1.AIDialectBedrock, true}}, []string{"acme"}, "", true},
	} {
		for _, o := range questions {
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
						var change []func(*v1alpha1.AIProviderSpec)
						if a.bedrock {
							change = append(change, atBedrock)
						}
						g.provider(names[i], a.dialect, change...)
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
					q.header = guardrail.Clone()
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
					for field, value := range guardrail {
						if sent := g.call(tc.served, 0).Header[field]; !slices.Equal(sent, value) {
							t.Errorf("the provider gets %s: %q, want %q", field, sent, value)
						}
					}
				})
			}
		}
	}
	t.Run("a trace without a guardrail", func(t *testing.T) {
		g := newRig(t)
		g.provider("acme", openai)
		q := named("chat").q
		q.header = http.Header{"X-Amzn-Bedrock-Trace": {"ENABLED"}}
		s := g.send(g.route(setup{native: openai, models: []*modelcall.Model{g.model("chat", capped(), "acme")}}), q)
		if s.status() != http.StatusOK {
			t.Fatalf("answered %d %s", s.status(), s.code())
		}
		for field, values := range g.call("acme", 0).Header {
			if strings.HasPrefix(field, "X-Amzn-Bedrock-") {
				t.Errorf("the provider gets %s: %q", field, values)
			}
		}
	})
}
