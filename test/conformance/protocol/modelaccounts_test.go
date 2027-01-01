// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

//go:build integration

package protocol

import (
	"encoding/json"
	"net/http"
	"regexp"
	"strings"
	"testing"

	"github.com/ravindu-rev/ruralz/internal/testkit/mockai"
	"github.com/ravindu-rev/ruralz/internal/testkit/topology"
	"github.com/ravindu-rev/ruralz/pkg/config/v1alpha1"
)

// taggedID is a stored ID as a caller behind an auth-class Policy gets it: that of the
// provider, and behind it the tag of the Node.
var taggedID = regexp.MustCompile(`^([^~]+)~[A-Za-z0-9_-]{22}$`)

// caseSharedAccount runs the cases of callers on one account on both surfaces.
func caseSharedAccount(t *testing.T, n *dialectNode) {
	for _, surface := range []string{string(v1alpha1.AIDialectOpenAI), facadeName} {
		t.Run(surface, func(t *testing.T) { sharedAccount(t, n, surface) })
	}
}

// sharedAccount checks that the Consumers of one account of openai cannot reach what the
// others have left there: each has a key of its own in the Prompt Cache, and an answer that
// the provider stores can only be named by the one who got it. Where no Policy tells the
// callers apart, keys and IDs pass as they are. The hosts of the Routes start with surface.
func sharedAccount(t *testing.T, n *dialectNode, surface string) {
	t.Helper()
	const openai = v1alpha1.AIDialectOpenAI
	// ask sends a request of the Responses API with the members more: as the Consumer who,
	// or on the Route without a Policy where that is nobody.
	ask := func(t *testing.T, p proto, who, more string) *response {
		t.Helper()
		r := request{
			Method: http.MethodPost, Target: "/v1/responses", Host: surface + modelsHost, Header: [][2]string{{"Content-Type", "application/json"}},
			Body: []byte(`{"model":"openai","input":"Say hello."` + more + `}`),
		}
		if who != "" {
			r.Host, r.Header = surface+callersHost, append(r.Header, [2]string{"X-Api-Key", n.keys[who]})
		}
		return n.do(t, p, r)
	}
	// member returns the text of the member name of the JSON object b.
	member := func(t *testing.T, b []byte, name string) string {
		t.Helper()
		var all map[string]any
		if err := json.Unmarshal(b, &all); err != nil {
			t.Fatalf("%v in %s", err, b)
		}
		text, _ := all[name].(string)
		return text
	}
	t.Run("the key of the Prompt Cache", func(t *testing.T) {
		eachProto(t, servedProtos(), func(t *testing.T, p proto) {
			key := func(who, more string) string {
				if r := ask(t, p, who, more); r.Status != http.StatusOK {
					t.Fatalf("response %v, want 200", r)
				}
				return member(t, n.called(t, openai).Body, "prompt_cache_key")
			}
			seen := map[string]string{}
			for _, who := range []string{"ann", "bob"} {
				for _, more := range []string{"", `,"prompt_cache_key":"mine"`, `,"prompt_cache_key":"other"`} {
					got := key(who, more)
					if len(got) != 43 || strings.ContainsAny(got, "+/=") {
						t.Errorf("%s with %q has the key %q, want 43 characters of base64url", who, more, got)
					}
					if other, ok := seen[got]; ok {
						t.Errorf("%s with %q has the key of %s", who, more, other)
					}
					seen[got] = who + " with " + more
					if again := key(who, more); again != got {
						t.Errorf("%s with %q has the key %q and then %q", who, more, got, again)
					}
				}
			}
			if got := key("", `,"prompt_cache_key":"mine"`); got != "mine" {
				t.Errorf("a caller that no Policy knows has the key %q, want its own", got)
			}
		})
	})
	t.Run("a stored answer", func(t *testing.T) {
		eachProto(t, servedProtos(), func(t *testing.T, p proto) {
			first := ask(t, p, "ann", "")
			id := member(t, first.Body, "id")
			tagged := taggedID.FindStringSubmatch(id)
			if first.Status != http.StatusOK || tagged == nil {
				t.Fatalf("response %v, want an answer whose ID %q has a tag", first, id)
			}
			next := ask(t, p, "ann", `,"previous_response_id":"`+id+`"`)
			if got := member(t, n.called(t, openai).Body, "previous_response_id"); next.Status != http.StatusOK || got != tagged[1] {
				t.Errorf("response %v, and the provider reads the ID %q, want %q", next, got, tagged[1])
			}
			if got := member(t, next.Body, "previous_response_id"); got != id {
				t.Errorf("the caller reads its ID back as %q, want %q", got, id)
			}
			before := n.count(openai)
			for who, asked := range map[string]string{"bob": id, "ann": tagged[1]} {
				wantProblem(t, ask(t, p, who, `,"previous_response_id":"`+asked+`"`), http.StatusBadRequest, "RZ-AI-002")
			}
			if got := n.count(openai) - before; got != 0 {
				t.Errorf("the provider has got %d calls that name the answer of somebody else", got)
			}

			open := ask(t, p, "", "")
			id = member(t, open.Body, "id")
			if next = ask(t, p, "", `,"previous_response_id":"`+id+`"`); strings.Contains(id, "~") || next.Status != http.StatusOK || member(t, n.called(t, openai).Body, "previous_response_id") != id {
				t.Errorf("a caller that no Policy knows gets the ID %q and then %v, want the ID of the provider and an answer", id, next)
			}
		})
	})
	t.Run("a caller without a key", func(t *testing.T) {
		before := n.count(openai)
		r := n.do(t, h2c, request{Method: http.MethodPost, Target: "/v1/responses", Host: surface + callersHost, Header: [][2]string{{"Content-Type", "application/json"}}, Body: []byte(`{"model":"openai","input":"Say hello."}`)})
		if r.Status != http.StatusUnauthorized || n.count(openai) != before {
			t.Errorf("response %v after %d calls, want 401 and none", r, n.count(openai)-before)
		}
	})
}

// TestModelResidency checks the way from the Region of a Node, its RURALZ_REGION, to the
// answer of an AIModel that lists the Regions which may process its data: a Node in one of
// them serves it, and any other, and one without a Region, refuses it with RZ-AI-015 before
// the provider learns of the request. A model without a list is served everywhere.
func TestModelResidency(t *testing.T) {
	t.Parallel()
	node.NeedServed(t, agentTraffic())
	t.Logf("rule: %s", residencyDoc)
	top := newTopology(t)
	trusted, err := top.ServerTLS()
	if err != nil {
		t.Fatal(err)
	}
	mock, err := mockai.Start(t.Context(), mockai.Config{Dialect: v1alpha1.AIDialectOllama, TLS: trusted})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = mock.Close() })
	candidates := "\n  strategy: fallback\n  candidates:\n    - {name: only, provider: llama, model: llama}"
	bundle := document("Gateway", "residency", `
  admin:
    port: 9901
  listeners:
    - name: web
      protocol: http
      port: 8080`) +
		document("AIProvider", "llama", "\n  dialect: ollama\n  baseUrl: "+mock.URL()+"\n  region: eu") +
		document("AIModel", "kept", candidates+"\n  allowedRegions: [eu, eu-central-1]") +
		document("AIModel", "free", candidates) +
		document("Upstream", "llm", "\n  protocol: ai\n  ai:\n    models: [{name: kept}, {name: free}]") +
		document("Route", "chat", "\n  match:\n    path: {prefix: /}\n  upstreams:\n    - name: llm")
	for _, c := range []struct {
		name   string
		env    []string
		served bool
	}{
		{"a Region of the list", []string{"RURALZ_REGION=eu-central-1"}, true},
		{"another Region", []string{"RURALZ_REGION=us-east-1"}, false},
		{"a Region that begins like one of the list", []string{"RURALZ_REGION=eu-central-1a"}, false},
		{"no Region", nil, false},
	} {
		t.Run(c.name, func(t *testing.T) {
			nodes, err := top.AddNodes(t.Context(), 1, topology.NodeOptions{Bundle: []byte(bundle), Env: c.env})
			if err != nil {
				t.Fatal(err)
			}
			g := &gateway{top: top, node: nodes[0]}
			for _, model := range []string{"kept", "free"} {
				before, trace := mock.Stats().Received, newTraceID(t)
				r := g.do(t, h2c, chatRequest(model, "", [2]string{"Traceparent", "00-" + trace + "-00f067aa0ba902b7-01"}))
				calls := mock.Stats().Received - before
				if c.served || model == "free" {
					if got := readChat(t, r, false); got.text == "" || calls != 1 {
						t.Errorf("%s: the client reads %+v after %d calls, want an answer after one", model, got, calls)
					}
					continue
				}
				wantProblem(t, r, http.StatusForbidden, "RZ-AI-015")
				wantAPIError(t, string(v1alpha1.AIDialectOpenAI), r.Body, http.StatusForbidden, "RZ-AI-015", "")
				if calls != 0 {
					t.Errorf("%s: the provider has got %d calls", model, calls)
				}
				if rec := g.record(t, trace); rec["code"] != "RZ-AI-015" || rec["status"] != float64(http.StatusForbidden) {
					t.Errorf("access record %v, want 403 RZ-AI-015", rec)
				}
			}
		})
	}
}
