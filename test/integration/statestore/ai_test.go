// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

//go:build integration

package statestore

import (
	"bytes"
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/http"
	"slices"
	"strings"
	"testing"

	"github.com/ravindu-rev/ruralz/internal/ai"
	"github.com/ravindu-rev/ruralz/internal/milestone"
	"github.com/ravindu-rev/ruralz/internal/testkit/mockai"
	"github.com/ravindu-rev/ruralz/internal/testkit/topology"
	"github.com/ravindu-rev/ruralz/pkg/config/v1alpha1"
)

// The AI Routes of the Node cases: the Upstream llm is the façade over every AIModel
// of a test, and llm-native the native surface over those whose candidates share a
// dialect.
const (
	facade = "llm"
	native = "llm-native"
)

// tryTimeout is the perTryTimeout of both, on the Node clock.
const tryTimeout = "10s"

// aiModel is an AIModel of the Node cases. The candidate number i of the model m asks
// for the model m-i.
type aiModel struct {
	name string
	// limits are the members of its limits, a maxOutputTokens of askOutput where it is
	// "", and spec further lines of its spec.
	limits     string
	spec       []string
	candidates []aiCandidate
}

// aiCandidate is a candidate of an aiModel.
type aiCandidate struct {
	// dialect is that of its AIProvider, which has the same name.
	dialect v1alpha1.AIDialect
	// more are further fields, such as "when: ...".
	more   string
	answer mockai.Answer
}

// at returns the model that the candidate i asks its provider for.
func (m aiModel) at(i int) string { return fmt.Sprintf("%s-%d", m.name, i) }

// answering returns an answer that used usedInput and usedOutput tokens, which costs
// usedSpend.
func answering() mockai.Answer { return using(ai.Usage{Input: usedInput, Output: usedOutput}) }

// using returns an answer that used u.
func using(u ai.Usage) mockai.Answer {
	return mockai.Answer{Text: []string{"Hello", " there."}, Usage: &u}
}

// aiEnv is an env with an AI provider for each dialect that its cases use.
type aiEnv struct {
	*env
	mocks   map[v1alpha1.AIDialect]*mockai.Server
	secrets map[string][]byte
}

// newAIEnv is newEnv with the AI providers, for a Node that serves AI Routes.
func newAIEnv(t *testing.T, o envOptions) *aiEnv {
	t.Helper()
	ruralzd(t).NeedServed(t, milestone.Item{Milestone: 3, Track: milestone.AI})
	e := &aiEnv{env: newEnv(t, o), mocks: map[v1alpha1.AIDialect]*mockai.Server{}, secrets: map[string][]byte{}}
	trusted, err := e.top.ServerTLS()
	if err != nil {
		t.Fatal(err)
	}
	for _, d := range []v1alpha1.AIDialect{v1alpha1.AIDialectOpenAI, v1alpha1.AIDialectAnthropic, v1alpha1.AIDialectGemini} {
		key := e.top.Canary()
		mock, err := mockai.Start(t.Context(), mockai.Config{Dialect: d, TLS: trusted, Credentials: mockai.Credentials{APIKey: key}})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = mock.Close() })
		e.mocks[d], e.secrets["file:"+keyFile(d)] = mock, []byte(key)
	}
	return e
}

// keyFile is where the Bundle has the API key of the provider d.
func keyFile(d v1alpha1.AIDialect) string { return "/etc/ruralz/ai/" + string(d) + ".key" }

// serve has the providers give the answers of models and returns the documents that
// serve them: an AIProvider for each dialect, which prices every model that asks it at
// 2.50 USD per million input tokens, 0.25 for cached ones and 10.00 for output, the
// AIModels, and the two Upstreams.
func (e *aiEnv) serve(models ...aiModel) []string {
	e.t.Helper()
	var docs, names, alike []string
	prices := map[v1alpha1.AIDialect]string{}
	for _, m := range models {
		limits := cmp.Or(m.limits, fmt.Sprintf("maxOutputTokens: %d", askOutput))
		spec := append([]string{"strategy: fallback", "limits: {" + limits + "}"}, m.spec...)
		spec = append(spec, "candidates:")
		dialects := map[v1alpha1.AIDialect]bool{}
		for i, c := range m.candidates {
			if err := e.mocks[c.dialect].SetModel(m.at(i), c.answer); err != nil {
				e.t.Fatal(err)
			}
			line := fmt.Sprintf("  - {name: c%d, provider: %s, model: %s", i, c.dialect, m.at(i))
			if c.more != "" {
				line += ", " + c.more
			}
			spec = append(spec, line+"}")
			dialects[c.dialect] = true
			prices[c.dialect] += "\n      - {model: " + m.at(i) + `, inputPerMillionTokens: "2.50", cachedInputPerMillionTokens: "0.25", outputPerMillionTokens: "10.00"}`
		}
		docs = append(docs, document("AIModel", m.name, spec...))
		names = append(names, "{name: "+m.name+"}")
		if len(dialects) == 1 {
			alike = append(alike, "{name: "+m.name+"}")
		}
	}
	for _, d := range slices.Sorted(maps.Keys(prices)) {
		docs = append(docs, document("AIProvider", string(d), "dialect: "+string(d), "baseUrl: "+e.mocks[d].URL(), "region: eu",
			"credentials: {apiKey: "+secretRef("file:"+keyFile(d))+"}",
			"pricing:", "  currency: USD", `  version: "2026-12"`, "  models:"+prices[d]))
	}
	for surface, up := range map[string][]string{"openai": {facade, strings.Join(names, ", ")}, "native": {native, strings.Join(alike, ", ")}} {
		if up[1] != "" {
			docs = append(docs, document("Upstream", up[0], "protocol: ai", "ai: {surface: "+surface+", models: ["+up[1]+"]}", "retries: {attempts: 0, perTryTimeout: "+tryTimeout+"}"))
		}
	}
	return docs
}

// document returns a document of kind whose spec has the lines given.
func document(kind, name string, spec ...string) string {
	return "apiVersion: ruralz/v1alpha1\nkind: " + kind + "\nmetadata:\n  name: " + name + "\nspec:\n  " + strings.Join(spec, "\n  ") + "\n"
}

// aiRoute returns the Route name to the Upstream up, for the requests whose header
// field X-Route has its name.
func aiRoute(name, up string, policies ...string) string {
	spec := []string{"match:", "  path: {prefix: /}", "  headers: [{name: x-route, exact: " + name + "}]", "upstreams: [{name: " + up + "}]", "policies:"}
	for _, p := range policies {
		spec = append(spec, "  - name: "+p)
	}
	return document("Route", name, spec...)
}

// tokenLimits is the config of a Token Budget with a counter of tokens for each value
// of the header field, which limits it to limit in window.
func tokenLimits(field string, limit int, window string) string {
	return fmt.Sprintf(`config: {key: 'request.headers["%s"]', limits: [{tokens: %d, window: %s}]}`, field, limit, window)
}

// startAI starts n Nodes with the environment env on docs and the State Store main.
func (e *aiEnv) startAI(n int, docs []string, env ...string) []*topology.Node {
	e.t.Helper()
	return e.startNodes(n, e.aiBundle(docs), mainURLs(), func(o *topology.NodeOptions) { o.Secrets, o.Env = e.secrets, env })
}

// aiBundle returns the Bundle of docs. Its Node holds an answer of 64 KiB at most.
func (e *aiEnv) aiBundle(docs []string) []byte {
	return bundle{
		stateStore: redisStore(topologyName(e.kind), urlRef) + "  limits: {maxResponseBodyBytes: 64Ki}\n", upstream: e.up.Addr(), docs: docs,
	}.render()
}

// chatPath is the endpoint of the façade that most cases ask.
const chatPath = "/v1/chat/completions"

// prompt is a text of n tokens, as the estimator of the Node counts them.
func prompt(n int) string { return strings.TrimSpace(strings.Repeat("hello ", n)) }

// chat returns the body of a completion of model with a prompt of askInput tokens and
// the members more.
func chat(model, more string) []byte {
	return []byte(`{"model":"` + model + `","messages":[{"role":"user","content":"` + prompt(askInput) + `"}]` + more + `}`)
}

// streamed is the member that asks for a stream.
const streamed = `,"stream":true`

// aiHeader are the header pairs of a request for the Route route, with more.
func aiHeader(route string, more []string) []string {
	return append([]string{"Content-Type", "application/json", "X-Route", route}, more...)
}

// post sends body to the Route route with the header pairs.
func (e *aiEnv) post(route, path string, body []byte, header ...string) response {
	e.t.Helper()
	return e.do(http.MethodPost, path, body, aiHeader(route, header)...)
}

// request returns the request that post sends, for the Node n.
func (e *aiEnv) request(ctx context.Context, n *topology.Node, route, path string, body []byte, header ...string) *http.Request {
	e.t.Helper()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, n.URL("web")+path, bytes.NewReader(body))
	if err != nil {
		e.t.Fatal(err)
	}
	for pair := range slices.Chunk(aiHeader(route, header), 2) {
		req.Header.Set(pair[0], pair[1])
	}
	return req
}

// calls returns how many calls the providers got so far.
func (e *aiEnv) calls() int {
	n := 0
	for _, m := range e.mocks {
		n += m.Stats().Received
	}
	return n
}

// aiStream is a request of which the client has read the start.
type aiStream struct {
	body io.Reader
	// leave closes the connection.
	leave context.CancelFunc
	got   []byte
	end   error
}

// open is post for a stream of the Node n, which the client reads until text has come.
func (e *aiEnv) open(n *topology.Node, route, path string, body []byte, text string, header ...string) *aiStream {
	e.t.Helper()
	ctx, cancel := context.WithTimeout(e.t.Context(), requestTimeout)
	e.t.Cleanup(cancel)
	resp, err := e.client.Do(e.request(ctx, n, route, path, body, header...))
	if err != nil {
		e.t.Fatal(err)
	}
	e.t.Cleanup(func() { _ = resp.Body.Close() })
	s := &aiStream{body: resp.Body, leave: cancel}
	for !bytes.Contains(s.got, []byte(text)) {
		if s.read(); s.end != nil {
			e.t.Fatalf("a stream of %s with status %d ends with %v before %q: %s", route, resp.StatusCode, s.end, text, s.got)
		}
	}
	return s
}

// read takes what arrives next.
func (s *aiStream) read() {
	buf := make([]byte, 32<<10)
	n, err := s.body.Read(buf)
	s.got, s.end = append(s.got, buf[:n]...), err
}

// rest reads the stream to its end and returns all that came of it. A stream that is
// cut off has an error for its end.
func (s *aiStream) rest() (string, error) {
	for s.end == nil {
		s.read()
	}
	if errors.Is(s.end, io.EOF) {
		return string(s.got), nil
	}
	return string(s.got), s.end
}
