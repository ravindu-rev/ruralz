// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

//go:build integration && linux

package cel

import (
	"net/http"
	"strings"
	"testing"

	"github.com/ravindu-rev/ruralz/internal/milestone"
	"github.com/ravindu-rev/ruralz/internal/testkit/mockai"
	"github.com/ravindu-rev/ruralz/internal/testkit/topology"
	"github.com/ravindu-rev/ruralz/pkg/config/v1alpha1"
)

// aiRoutes is what a ruralzd has to serve for the places of AI Routes.
func aiRoutes() milestone.Item { return milestone.Item{Milestone: 3, Track: milestone.AI} }

// aiKeyFile holds the API key of the provider.
const aiKeyFile = "/etc/ruralz/ai/provider.key"

// startProvider starts the AI provider of the AI Routes and returns its URL and the
// secrets of a Node that calls it: the model named first answers "from first" and the
// one named second "from second".
func startProvider(t *testing.T, top *topology.Topology) (url string, secrets map[string][]byte) {
	t.Helper()
	trusted, err := top.ServerTLS()
	if err != nil {
		t.Fatal(err)
	}
	key := top.Canary()
	mock, err := mockai.Start(t.Context(), mockai.Config{Dialect: v1alpha1.AIDialectOpenAI, TLS: trusted, Credentials: mockai.Credentials{APIKey: key}})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = mock.Close() })
	for _, model := range []string{"first", "second"} {
		if err := mock.SetModel(model, mockai.Answer{Text: []string{"from " + model}}); err != nil {
			t.Fatal(err)
		}
	}
	return mock.URL(), map[string][]byte{"file:" + aiKeyFile: []byte(key)}
}

// aiDocs are the AI Routes over the provider at url: that of the AIModel guarded, whose
// first candidate has the expression for its when, and one with a Token Budget for each
// failureMode. The header field x-place names the Route.
func aiDocs(url string) string {
	var b strings.Builder
	b.WriteString(doc("AIProvider", "provider", "  dialect: openai\n  baseUrl: "+url+"\n"+
		"  credentials:\n    apiKey:\n      secretRef:\n        provider: file\n        name: "+aiKeyFile+"\n"))
	b.WriteString(doc("AIModel", "guarded", "  strategy: fallback\n  limits:\n    maxOutputTokens: 100\n  candidates:\n"+
		"    - name: first\n      provider: provider\n      model: first\n      when: "+quoted(boolExpr(celPrefix))+"\n"+
		"    - name: second\n      provider: provider\n      model: second\n"))
	b.WriteString(doc("Upstream", "u-ai", "  protocol: ai\n  ai:\n    surface: openai\n    models:\n      - name: guarded\n"))
	route := func(name, policies string) string {
		return doc("Route", name, "  match:\n    path:\n      prefix: /v1/\n    headers:\n      - name: x-place\n        exact: "+name+"\n"+
			"  upstreams:\n    - name: u-ai\n"+policies)
	}
	b.WriteString(route("candidate-when", ""))
	for _, m := range modes() {
		name := "tb-key-" + m
		b.WriteString(policyDoc(name, "ai.token-budget", m, "", "    key: "+quoted(stringExpr())+"\n    limits:\n      - tokens: 1000000\n        window: 1h\n"))
		b.WriteString(route(name, "  policies:\n    - name: "+name+"\n"))
	}
	return b.String()
}

// aiPlaces are the places of AI Routes with their variants.
func aiPlaces() []place {
	at := func(name, route string, normal, failed func(t *testing.T, a answer)) place {
		return place{
			name: name, path: "/v1/chat/completions", method: http.MethodPost,
			body:  `{"model":"guarded","messages":[{"role":"user","content":"Say hello."}]}`,
			extra: http.Header{"X-Place": {route}}, contrast: true, normal: normal, failed: failed, needs: []milestone.Item{aiRoutes()},
		}
	}
	// A runtime error skips the candidate: the next one answers.
	when := at("AIModel.spec.candidates[].when", "candidate-when", ok(nil, "from first"), ok(nil, "from second"))
	when.signal = upstreamCEL("u-ai", "when")
	ps := []place{when}
	for _, m := range modes() {
		name := "tb-key-" + m
		// Under open the request goes on unmetered.
		failed := ok(nil, "")
		if m == "closed" {
			failed = is(http.StatusServiceUnavailable, "RZ-AI-014", nil, "")
		}
		key := at("ai.token-budget config.key/"+m, name, ok(nil, ""), failed)
		key.signal, key.policy, key.message = failures(name), name, executorRecord
		ps = append(ps, key)
	}
	return ps
}
