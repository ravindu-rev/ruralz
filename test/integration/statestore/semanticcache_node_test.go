// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

//go:build integration

package statestore

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"net/http"
	"os"
	"path"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ravindu-rev/ruralz/internal/ai"
	"github.com/ravindu-rev/ruralz/internal/statestore"
	"github.com/ravindu-rev/ruralz/internal/statestore/keys"
	"github.com/ravindu-rev/ruralz/internal/statestore/statestoretest/redisserver"
	"github.com/ravindu-rev/ruralz/internal/statestore/statestoretest/respproxy"
	"github.com/ravindu-rev/ruralz/internal/testkit/faultproxy"
	"github.com/ravindu-rev/ruralz/internal/testkit/mockai"
	"github.com/ravindu-rev/ruralz/internal/testkit/promrules"
	"github.com/ravindu-rev/ruralz/internal/testkit/promtext"
	"github.com/ravindu-rev/ruralz/internal/testkit/topology"
	"github.com/ravindu-rev/ruralz/pkg/config/v1alpha1"
)

// The ai.semantic-cache Policy of a Node on real servers
// (docs/architecture/06-ai-llm-gateway.md "Semantic Cache"): one provider embeds the
// questions and another answers them, so a hit is an answer that the second has not been
// asked for. The cases of semantic_test.go call the storage alone.

const (
	// embedding is the provider that embeds, and writing the one that answers.
	embedding = v1alpha1.AIDialectOpenAI
	writing   = v1alpha1.AIDialectAnthropic
	// unsupportedReason is the degraded reason of a server without vector search.
	unsupportedReason = "semantic_cache_unsupported"
)

// cacheEnv is an aiEnv whose Node keeps the answers of its model chat, for the Consumers
// acme and globex. The Route strict has its ai.semantic-cache Policy under failureMode
// closed, and the Route lax under open.
type cacheEnv struct {
	*aiEnv
	// clients are the API keys of the Consumers.
	clients map[string]string
	// asked counts the questions of another.
	asked int
}

// newCacheEnv is newAIEnv with the two Consumers. Its servers have a maxmemory, without
// which none of them would be given an answer to keep.
func newCacheEnv(t *testing.T, o envOptions) *cacheEnv {
	t.Helper()
	e := &cacheEnv{aiEnv: newAIEnv(t, o), clients: map[string]string{}}
	if !o.noStore {
		setMaxMemory(e.env, e.stores["main"])
	}
	for _, name := range []string{"acme", "globex"} {
		e.clients[name] = e.top.Canary()
	}
	return e
}

// docs are the documents of the Routes, whose entries live for ttl and whose questions
// the model embeds.
func (e *cacheEnv) docs(ttl, model string) []string {
	e.t.Helper()
	out := e.serve(aiModel{
		name: "chat", spec: []string{"cache: {semantic: {similarityThreshold: 0.9, ttl: " + ttl + "}}"},
		candidates: []aiCandidate{{writing, "", answering()}},
	})
	out = append(out, apiKeyPolicy(), document("AIProvider", "embedder", "dialect: "+string(embedding),
		"baseUrl: "+e.mocks[embedding].URL(), "credentials: {apiKey: "+secretRef("file:"+keyFile(embedding))+"}"))
	for _, name := range slices.Sorted(maps.Keys(e.clients)) {
		hash := sha256.Sum256([]byte(e.clients[name]))
		out = append(out, document("Consumer", name, "credentials: {apiKeys: [{name: first, hash: \"sha256:"+hex.EncodeToString(hash[:])+"\"}]}"))
	}
	for name, mode := range map[string]string{"strict": "closed", "lax": "open"} {
		out = append(out, aiRoute(name, facade, "apikey", name),
			policy(name, "ai.semantic-cache", "failureMode: "+mode, "config: {embedding: {provider: embedder, model: "+model+", dimensions: 64}}"))
	}
	return out
}

// says has the provider answer every request with text from now on.
func (e *cacheEnv) says(text string) {
	e.t.Helper()
	a := using(ai.Usage{Input: 20, Output: 5})
	a.Text = []string{text, "."}
	if err := e.mocks[writing].SetModel("chat-0", a); err != nil {
		e.t.Fatal(err)
	}
}

// written is how many requests the provider that answers has got.
func (e *cacheEnv) written() int { return e.mocks[writing].Stats().Received }

// embedded is how many requests the provider that embeds has got.
func (e *cacheEnv) embedded() int { return e.mocks[embedding].Stats().Received }

// question is what a Consumer asks the model chat on a Route.
type question struct {
	route, who, text string
	stream           bool
}

// sends sends q to the Node n and returns the response, from any goroutine.
func (e *cacheEnv) sends(n *topology.Node, q question) (response, error) {
	body := fmt.Sprintf(`{"model":"chat","stream":%t,"messages":[{"role":"user","content":%q}]}`, q.stream, q.text)
	return e.sendTo(n, e.client, http.MethodPost, chatPath, []byte(body), aiHeader(q.route, []string{"X-Api-Key", e.clients[q.who]})...)
}

// asks is sends for the goroutine of the test.
func (e *cacheEnv) asks(n *topology.Node, q question) response {
	e.t.Helper()
	r, err := e.sends(n, q)
	if err != nil {
		e.t.Fatal(err)
	}
	return r
}

// tries is asks for a question that may have to wait for something that ends on the Node
// clock, such as the State Store timeout of a lookup without a connection: the clock goes
// on for as long as there is no answer.
func (e *cacheEnv) tries(n *topology.Node, q question) response {
	e.t.Helper()
	var r response
	var err error
	done := make(chan struct{})
	go func() {
		defer close(done)
		r, err = e.sends(n, q)
	}()
	for {
		select {
		case <-done:
			if err != nil {
				e.t.Fatal(err)
			}
			return r
		case <-time.After(10 * pollEvery):
			e.advance(500 * time.Millisecond)
		}
	}
}

// gets has q answered with text, as a document or a whole stream.
func (e *cacheEnv) gets(what string, n *topology.Node, q question, text string) {
	e.t.Helper()
	r := e.asks(n, q)
	expect(e.t, what, r, http.StatusOK, "")
	if got := completion(r); got != text+"." {
		e.t.Errorf("%s: the client gets %q, want %q", what, got, text+".")
	}
	contentType, whole := "application/json", true
	if q.stream {
		contentType, whole = "text/event-stream", strings.HasSuffix(string(r.body), "data: [DONE]\n\n")
	}
	if got := r.header.Get("Content-Type"); got != contentType || !whole {
		e.t.Errorf("%s: the client gets %s that ends with %q, want all of a %s", what, got, r.body[max(0, len(r.body)-100):], contentType)
	}
}

// completion returns the text of a completion of the façade.
func completion(r response) string {
	var b strings.Builder
	for line := range strings.Lines(string(r.body)) {
		var c struct {
			Choices []struct{ Message, Delta struct{ Content string } }
		}
		if json.Unmarshal([]byte(strings.TrimPrefix(line, "data: ")), &c) != nil {
			continue
		}
		for _, choice := range c.Choices {
			b.WriteString(choice.Message.Content + choice.Delta.Content)
		}
	}
	return b.String()
}

// entries returns how many answers dep keeps.
func entries(t *testing.T, dep *redisserver.Deployment) int {
	t.Helper()
	sum := 0
	for _, srv := range dep.Nodes() {
		for _, key := range on(t, srv, "KEYS", keys.PrefixSemantic+"*"+keys.SuffixLedger).Elems {
			n, err := strconv.Atoi(on(t, srv, "HGET", key.Str, keys.LedgerEntries).Str)
			if err != nil {
				t.Fatalf("the ledger %s: %v", key.Str, err)
			}
			sum += n
		}
	}
	return sum
}

// eventually asks q, the Node clock a second further each time, until it is answered: the
// Node learns what a server offers, has an index created and leaves a breaker on its own
// clock.
func (e *cacheEnv) eventually(q question) {
	e.t.Helper()
	e.waitFor("an answer to "+q.text, func() bool {
		if e.tries(e.node, q).status == http.StatusOK {
			return true
		}
		e.advance(time.Second)
		return false
	})
}

// learns asks q in the same way until the cache answers it, whatever keeps the entries.
func (e *cacheEnv) learns(q question) {
	e.t.Helper()
	e.waitFor("the cache to answer "+q.text, func() bool {
		before := e.written()
		if r := e.tries(e.node, q); r.status == http.StatusOK && e.written() == before {
			return true
		}
		e.advance(time.Second)
		return false
	})
}

// remembers asks q in the same way until dep keeps an answer more: on its own clock the
// Node learns also how much memory is left on a server, and stores nothing before that.
func (e *cacheEnv) remembers(q question, dep *redisserver.Deployment) {
	e.t.Helper()
	before := entries(e.t, dep)
	e.waitFor("an answer to "+q.text+" in the State Store", func() bool {
		if entries(e.t, dep) > before {
			return true
		}
		e.advance(time.Second)
		e.tries(e.node, q)
		return false
	})
}

// lookups returns the hits, misses and bypasses that the Node counts for the Route.
func (e *cacheEnv) lookups(route string) (hits, misses, bypasses float64) {
	e.t.Helper()
	set := e.metrics()
	count := func(result string) float64 {
		v, err := set.Value("ruralz_ai_semantic_cache_requests_total", promtext.L("route", route, "result", result))
		if err != nil {
			e.t.Fatal(err)
		}
		return v
	}
	return count("hit"), count("miss"), count("bypass")
}

// skipped returns how many answers of the Route the Node counts as not stored for the
// reason.
func (e *cacheEnv) skipped(route, reason string) float64 {
	e.t.Helper()
	v, err := e.metrics().Value("ruralz_ai_semantic_cache_store_skipped_total", promtext.L("route", route, "reason", reason))
	if err != nil {
		e.t.Fatal(err)
	}
	return v
}

// another returns a question for the Route that nobody has asked yet.
func (e *cacheEnv) another(route string) question {
	e.asked++
	return question{route: route, who: "acme", text: fmt.Sprintf("What does item %d cost?", e.asked)}
}

// runsLow leaves dep little more memory than it uses, and nothing is stored above 70% of
// its maxmemory: it asks on the Route, whose client gets text, until the Node counts an
// answer as not stored for that reason.
func (e *cacheEnv) runsLow(dep *redisserver.Deployment, route, text string) {
	e.t.Helper()
	info, err := dep.Primary().Info(e.t.Context(), "memory")
	if err != nil {
		e.t.Fatal(err)
	}
	used, err := strconv.ParseInt(info["used_memory"], 10, 64)
	if err != nil {
		e.t.Fatal(err)
	}
	onEvery(e.t, dep, "CONFIG", "SET", "maxmemory", strconv.FormatInt(used*6/5, 10))
	e.waitFor("an answer that is not stored for want of memory", func() bool {
		e.gets("a server that is nearly full", e.node, e.another(route), text)
		return e.skipped(route, "memory") > 0
	})
}

// TestSemanticCacheNodeOnEveryKind checks what clients get on each kind of State Store.
// One with vector search, and the memory driver, which searches in the Node, give a
// question that is asked again the answer that it had, as a document and as a stream,
// whichever of the two it was before, and to nobody but the Consumer who asked. One
// without is a State Store that fails: failureMode decides, no question is embedded for
// nothing, and the Node reports semantic_cache_unsupported.
func TestSemanticCacheNodeOnEveryKind(t *testing.T) {
	for _, k := range allKinds() {
		t.Run(string(k), func(t *testing.T) {
			e := newCacheEnv(t, envOptions{kind: k})
			dep := e.stores["main"].Deployment()
			offered, err := dep.VectorSearch(t.Context())
			if err != nil {
				t.Fatal(err)
			}
			e.startAI(1, e.docs("1h", "embed"))
			if !offered {
				e.unsupported()
				return
			}
			e.supported(func(q question) { e.remembers(q, dep) })
		})
	}
	t.Run("memory", func(t *testing.T) {
		e := newCacheEnv(t, envOptions{noStore: true})
		e.startNodes(1, bundle{upstream: e.up.Addr(), docs: e.docs("1h", "embed")}.render(), nil, func(o *topology.NodeOptions) { o.Secrets = e.secrets })
		e.supported(e.learns)
	})
}

// supported checks the Routes of a Node whose State Store offers vector search, once
// remember has had it keep the answer to a question.
func (e *cacheEnv) supported(remember func(q question)) {
	e.t.Helper()
	q := question{route: "strict", who: "acme", text: "Where is my order?"}
	e.says("It is on its way")
	remember(q)
	e.says("I have asked again")
	before := e.written()
	hits, misses, _ := e.lookups("strict")
	for _, stream := range []bool{false, true} {
		q.stream = stream
		e.gets(fmt.Sprintf("a hit, stream %t", stream), e.node, q, "It is on its way")
	}
	if got := e.written() - before; got != 0 {
		e.t.Errorf("two hits have cost %d calls of the provider, want none", got)
	}
	e.gets("another Consumer", e.node, question{route: q.route, who: "globex", text: q.text}, "I have asked again")
	e.gets("another question", e.node, question{route: q.route, who: q.who, text: "What does it cost?"}, "I have asked again")
	if h, m, _ := e.lookups("strict"); h-hits != 2 || m-misses != 2 {
		e.t.Errorf("the Node counts %v hits and %v misses of the four questions, want 2 of each", h-hits, m-misses)
	}
	if e.degraded(unsupportedReason) {
		e.t.Errorf("%s on a State Store with vector search", unsupportedReason)
	}
}

// unsupported checks the Routes of a Node whose State Store offers no vector search.
func (e *cacheEnv) unsupported() {
	e.t.Helper()
	e.waitFor(unsupportedReason, func() bool { return e.degraded(unsupportedReason) })
	e.says("It is on its way")
	written, embedded := e.written(), e.embedded()
	for range 2 {
		e.gets("under failureMode open", e.node, question{route: "lax", who: "acme", text: "Where is my order?"}, "It is on its way")
		expect(e.t, "under failureMode closed", e.asks(e.node, question{route: "strict", who: "acme", text: "Where is my order?"}),
			http.StatusServiceUnavailable, "RZ-STS-005")
	}
	if got := e.written() - written; got != 2 {
		e.t.Errorf("the provider that answers has got %d calls, want those of the Route under open alone", got)
	}
	if got := e.embedded() - embedded; got != 0 {
		e.t.Errorf("%d questions are embedded that no State Store can search for", got)
	}
	for _, route := range []string{"lax", "strict"} {
		if hits, misses, bypasses := e.lookups(route); hits != 0 || misses != 0 || bypasses != 2 {
			e.t.Errorf("the Node counts %v hits, %v misses and %v bypasses of the Route %s, want 2 bypasses", hits, misses, bypasses, route)
		}
	}
}

// TestSemanticCacheNodeFaults checks a State Store that fails under a Node: one that is
// slow, one that is gone, one that comes back without its data and its index, and one
// that is full. The model answers in each case under failureMode open, closed refuses
// with the code of the failure, and once the server is well again so is the cache.
func TestSemanticCacheNodeFaults(t *testing.T) {
	for _, k := range vectorKinds(statestore.TopologyStandalone) {
		t.Run(string(k), func(t *testing.T) {
			e := newCacheEnv(t, envOptions{kind: k})
			next := redisserver.Start(t, k, redisserver.Options{})
			onEvery(t, next, "CONFIG", "SET", "maxmemory", roomy)
			e.startAI(1, e.docs("1h", "embed"))
			proxies, ok := e.node.RESPProxy("main")
			if !ok || len(proxies) != 1 {
				t.Fatalf("the Node reaches its State Store through %d proxies, want 1", len(proxies))
			}
			proxy := proxies[0]
			strict, lax := question{route: "strict", who: "acme", text: "Where is my order?"}, question{route: "lax", who: "acme", text: "Where is my order?"}
			e.says("It is on its way")
			for _, q := range []question{strict, lax} {
				e.remembers(q, e.stores["main"].Deployment())
			}
			e.says("I have asked again")

			// The search is under way when the State Store timeout of the Policy ends, and the
			// connection of the search waits on for the reply.
			search := searchCommand(k)
			if err := proxy.SetReplyDelays(respproxy.ReplyDelay{Command: search, Delay: queueHold}); err != nil {
				t.Fatal(err)
			}
			before := proxy.Snapshot().Count(search)
			var slow [2]response
			var failed [2]error
			var ended sync.WaitGroup
			for i, q := range []question{strict, lax} {
				ended.Go(func() { slow[i], failed[i] = e.sends(e.node, q) })
			}
			waitFor(t, "both searches to be sent", func() bool { return proxy.Snapshot().Count(search)-before == 2 })
			e.advance(statestore.DefaultLimits().SemanticTimeout / 2)
			ended.Wait()
			if err := errors.Join(failed[:]...); err != nil {
				t.Fatal(err)
			}
			expect(t, "a slow search under failureMode closed", slow[0], http.StatusServiceUnavailable, "RZ-STS-001")
			expect(t, "a slow search under failureMode open", slow[1], http.StatusOK, "")
			if got := completion(slow[1]); got != "I have asked again." {
				t.Errorf("a slow search under failureMode open: the client gets %q, want the answer of the provider", got)
			}
			if err := proxy.SetReplyDelays(); err != nil {
				t.Fatal(err)
			}
			for _, q := range []question{strict, lax} {
				e.eventually(q)
				e.gets("a hit once the searches are quick again", e.node, q, "It is on its way")
			}

			if err := proxy.SetMode(faultproxy.Reset{}); err != nil {
				t.Fatal(err)
			}
			// The breaker of the State Store opens, and no question is embedded from then on.
			e.waitFor("the breaker to open", func() bool {
				r := e.tries(e.node, strict)
				if r.status != http.StatusServiceUnavailable || !strings.HasPrefix(r.code, "RZ-STS-") {
					t.Fatalf("a server that is gone, under failureMode closed: %v", r)
				}
				return r.code == "RZ-STS-003"
			})
			embedded := e.embedded()
			e.gets("a server that is gone, under failureMode open", e.node, lax, "I have asked again")
			if got := e.embedded() - embedded; got != 0 {
				t.Errorf("%d questions are embedded while the breaker is open", got)
			}

			// The server that answers next at the address has neither entries nor an index.
			moveTo(t, proxy, next)
			e.says("It has arrived")
			e.remembers(strict, next)
			e.says("I have asked again")
			e.gets("a hit on the server that was empty", e.node, strict, "It has arrived")

			// A server that is full either answers lookups or fails them: Redis does the one
			// and valkey-search the other.
			e.runsLow(next, "strict", "I have asked again")
			onEvery(t, next, "CONFIG", "SET", "maxmemory", "1mb")
			e.gets("a full server, under failureMode open", e.node, e.another("lax"), "I have asked again")
			onEvery(t, next, "CONFIG", "SET", "maxmemory", roomy)
			last := e.another("strict")
			e.remembers(last, next)
			e.says("I have asked once more")
			e.gets("a hit once there is room", e.node, last, "I have asked again")
		})
	}
}

// TestSemanticCacheQueries: a Node whose lookups hit and miss, and whose State Store then
// lacks memory for minutes on end, has data for every query of the shipped dashboards on
// the metrics of the Semantic Cache, and their alert fires
// (docs/architecture/10-observability.md "Grafana dashboard pack" and "Alert rules").
func TestSemanticCacheQueries(t *testing.T) {
	e := newCacheEnv(t, envOptions{kind: redisserver.Redis8})
	dep := e.stores["main"].Deployment()
	e.startAI(1, e.docs("1h", "embed"))
	before := e.metrics()

	q := question{route: "strict", who: "acme", text: "Where is my order?"}
	e.says("It is on its way")
	e.remembers(q, dep)
	e.gets("a hit", e.node, q, "It is on its way")
	e.runsLow(dep, "strict", "It is on its way")
	promrules.Check{
		Node: e.node.Name(), Before: before, After: e.metrics(),
		Covers: func(name string) bool { return strings.HasPrefix(name, "ruralz_ai_semantic_cache_") },
		Alerts: []string{`alertname="RuralzAISemanticCacheMemory"`},
		Rounds: 12, // The alert waits 10 minutes.
	}.Run(t)
}

// TestSemanticCacheNodeExpires checks an entry whose time is over: whoever asks in the
// seconds around that gets a whole answer, the kept one or a new one, and the provider is
// asked again.
func TestSemanticCacheNodeExpires(t *testing.T) {
	for _, k := range vectorKinds(statestore.TopologyStandalone) {
		t.Run(string(k), func(t *testing.T) {
			e := newCacheEnv(t, envOptions{kind: k})
			e.startAI(1, e.docs("2s", "embed"))
			q := question{route: "strict", who: "acme", text: "Where is my order?"}
			e.says("It is on its way")
			e.remembers(q, e.stores["main"].Deployment())
			e.says("It has arrived")
			before, kept := e.written(), 0
			waitFor(t, "a new answer", func() bool {
				q.stream = !q.stream
				r := e.asks(e.node, q)
				expect(t, "a question around the end of an entry", r, http.StatusOK, "")
				switch got := completion(r); got {
				case "It is on its way.":
					kept++
					return false
				case "It has arrived.":
					return true
				default:
					t.Fatalf("a question around the end of an entry gets %q", got)
					return false
				}
			})
			if got := e.written() - before; got != 1 {
				t.Errorf("after %d hits the provider has got %d calls, want one for the new answer", kept, got)
			}
		})
	}
}

// TestSemanticCacheNodeRevision checks a new Revision that embeds with another model: the
// vectors of two models have nothing to do with each other, so it finds none of the
// answers from before, and one that goes back to the first model finds them again.
func TestSemanticCacheNodeRevision(t *testing.T) {
	for _, k := range vectorKinds(statestore.TopologyStandalone) {
		t.Run(string(k), func(t *testing.T) {
			e := newCacheEnv(t, envOptions{kind: k})
			second, first := e.docs("1h", "embed-large"), e.docs("1h", "embed")
			e.startAI(1, first)
			q := question{route: "strict", who: "acme", text: "Where is my order?"}
			e.says("The first model has embedded this")
			e.remembers(q, e.stores["main"].Deployment())

			e.says("The second model has embedded this")
			e.reload(e.aiBundle(second))
			e.remembers(q, e.stores["main"].Deployment())
			e.says("Nobody asks for this")
			before := e.written()
			e.gets("a hit of the second model", e.node, q, "The second model has embedded this")
			if calls := e.mocks[embedding].Calls(); calls[len(calls)-1].Model != "embed-large" {
				t.Errorf("the last question is embedded by %s, want embed-large", calls[len(calls)-1].Model)
			}

			e.reload(e.aiBundle(first))
			e.eventually(q)
			e.gets("a hit of the first model", e.node, q, "The first model has embedded this")
			if got := e.written() - before; got != 0 {
				t.Errorf("the hits of both models have cost %d calls of the provider, want none", got)
			}
		})
	}
}

// TestSemanticCacheNodes checks that the Nodes on one State Store have one cache: what a
// client of the one was answered is a hit on the other.
func TestSemanticCacheNodes(t *testing.T) {
	for _, k := range vectorKinds(statestore.TopologyStandalone) {
		t.Run(string(k), func(t *testing.T) {
			e := newCacheEnv(t, envOptions{kind: k})
			nodes := e.startAI(2, e.docs("1h", "embed"))
			q := question{route: "strict", who: "acme", text: "Where is my order?"}
			e.says("It is on its way")
			e.remembers(q, e.stores["main"].Deployment())
			e.says("I have asked again")
			for _, n := range nodes {
				waitFor(t, n.Name()+" to look answers up", func() bool {
					e.advance(time.Second)
					return e.tries(n, question{route: q.route, who: "globex", text: "Are you there?"}).status == http.StatusOK
				})
				e.gets("a hit of "+n.Name(), n, q, "It is on its way")
			}
		})
	}
}

// The example Bundle (docs/architecture/02-configuration-model.md "Complete annotated
// example Bundle"), whose documents exampleDocs reads.
const exampleDir = "../../../examples/shop-bundle"

// hosted sends requests that name a host of their own, whatever they are sent to.
type hosted struct {
	http.RoundTripper
	host string
}

// RoundTrip implements http.RoundTripper.
func (h hosted) RoundTrip(req *http.Request) (*http.Response, error) {
	req = req.Clone(req.Context())
	req.Host = h.host
	return h.RoundTripper.RoundTrip(req)
}

// exampleDocs returns the documents of the example Bundle that are named "kind/name", with
// each old text replaced by the new one that follows it in replace.
func exampleDocs(t *testing.T, names []string, replace ...string) []string {
	t.Helper()
	fsys, found := os.DirFS(exampleDir), map[string]string{}
	err := fs.WalkDir(fsys, ".", func(p string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() || path.Ext(p) != ".yaml" || strings.HasPrefix(p, "overlays/") {
			return err
		}
		b, err := fs.ReadFile(fsys, p)
		for doc := range strings.SplitSeq(string(b), "---\n") {
			for _, id := range names {
				kind, name, _ := strings.Cut(id, "/")
				_, meta, _ := strings.Cut(doc, "kind: "+kind+"\nmetadata:")
				if strings.HasPrefix(strings.TrimLeft(meta, " \n{"), "name: "+name) {
					found[id] = doc
				}
			}
		}
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	out := make([]string, len(names))
	for i, name := range names {
		if out[i] = found[name]; out[i] == "" {
			t.Fatalf("the example Bundle has no %s", name)
		}
	}
	for pair := range slices.Chunk(replace, 2) {
		n := 0
		for i := range out {
			n += strings.Count(out[i], pair[0])
			out[i] = strings.ReplaceAll(out[i], pair[0], pair[1])
		}
		if n != 1 {
			t.Fatalf("the documents of the example Bundle have %q %d times, want once", pair[0], n)
		}
	}
	return out
}

// TestSemanticCacheExample runs the AI Route of the example Bundle with its two AI
// Policies, as the Bundle says how to combine them: the Gateway sets stateStore.cache. The
// Token Budget lives on the main State Store and the Semantic Cache on the other, and
// neither holds anything of the other's. A hit costs the quota of the Consumer nothing,
// and under chargeHits what the completion cost when it was made.
func TestSemanticCacheExample(t *testing.T) {
	const input, output = 20, 5
	for _, k := range vectorKinds(statestore.TopologyStandalone) {
		for _, charge := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s, chargeHits %t", k, charge), func(t *testing.T) {
				e := newAIEnv(t, envOptions{})
				main, cache := e.stores["main"].Deployment(), e.top.StartStateStore("cache", topology.StateStoreOptions{Kind: k, RESPProxy: true}).Deployment()
				onEvery(t, cache, "CONFIG", "SET", "maxmemory", "1gb")
				docs := exampleDocs(t, []string{
					"Route/support-chat", "Upstream/llm", "AIModel/support-chat", "AIProvider/anthropic-prod", "AIProvider/openai-prod",
					"Consumer/partner-acme", "Policy/apikey-partner", "Policy/token-budget-partner", "Policy/semantic-cache-support",
				},
					// The note on the Bundle: the two together, with stateStore.cache.
					"    - name: token-budget-partner ", "    - name: semantic-cache-support\n    - name: token-budget-partner ",
					// What belongs to the place that the Bundle runs in.
					"baseUrl: https://api.anthropic.com", "baseUrl: "+e.mocks[writing].URL(),
					"dialect: openai\n", "dialect: openai\n  baseUrl: "+e.mocks[embedding].URL()+"\n",
					"sha256:d1bec0f9342e5607570b2636ed0256023b13be7d7d4bb45e1bed3cfee80dc1b6", apiKeyHash,
				)
				if charge {
					for i := range docs {
						docs[i] = strings.Replace(docs[i], "    key: \"consumer.name\"", "    chargeHits: true\n    key: \"consumer.name\"", 1)
					}
				}
				e.startNodes(1, bundle{
					stateStore: redisStore("standalone", urlRef, cacheBlock("standalone", cacheURLRef)...), upstream: e.up.Addr(), docs: docs,
				}.render(), map[string]string{urlRef: "main", cacheURLRef: "cache"}, func(o *topology.NodeOptions) {
					o.Secrets = map[string][]byte{
						"kubernetes:llm-keys#anthropic": e.secrets["file:"+keyFile(writing)], "kubernetes:llm-keys#openai": e.secrets["file:"+keyFile(embedding)],
					}
				})
				if err := e.mocks[writing].SetAnswer(mockai.Generate, mockai.Answer{Text: []string{"It is on its way", "."}, Usage: &ai.Usage{Input: input, Output: output}}); err != nil {
					t.Fatal(err)
				}
				client := &http.Client{Transport: hosted{e.client.Transport, "api.shop.example"}}
				requests := 0
				ask := func(what string, stream bool) {
					t.Helper()
					requests++
					body := fmt.Sprintf(`{"model":"support-chat","stream":%t,"messages":[{"role":"user","content":"Where is my order?"}]}`, stream)
					r, err := e.send(client, http.MethodPost, chatPath, []byte(body), "Content-Type", "application/json", "X-Api-Key", apiKey)
					if err != nil {
						t.Fatal(err)
					}
					expect(t, what, r, http.StatusOK, "")
					if got := completion(r); got != "It is on its way." {
						t.Errorf("%s: the client gets %q", what, got)
					}
				}
				// quota is what the daily tokens of the Consumer have come to, once every
				// request is settled.
				quota := func(what string) (sum int) {
					t.Helper()
					waitFor(t, what+": the settlements", func() bool { return len(stored(t, main, keys.PrefixReservation)) == 0 })
					for key, v := range stored(t, main, keys.PrefixQuota) {
						n, err := strconv.Atoi(v)
						if err != nil {
							t.Fatalf("the counter %s holds %q", key, v)
						}
						sum += n
					}
					return sum
				}
				// The first requests may find that the Node does not know yet what the server
				// offers, so the model answers them and nothing is stored.
				waitFor(t, "an answer in the cache", func() bool {
					ask("a request before the first hit", false)
					e.advance(time.Second)
					return entries(t, cache) > 0
				})
				calls := e.mocks[writing].Stats().Received
				ask("a hit as a document", false)
				ask("a hit as a stream", true)
				if got := e.mocks[writing].Stats().Received - calls; got != 0 {
					t.Errorf("the hits have cost %d calls of the provider, want none", got)
				}
				charged := calls
				if charge {
					charged = requests
				}
				if got := quota("after two hits"); got != charged*(input+output) {
					t.Errorf("the quota holds %d tokens after %d requests with %d answers of the provider, want those of %d", got, requests, calls, charged)
				}
				for _, c := range e.mocks[embedding].Calls() {
					if c.Operation != mockai.Embed || c.Model != "text-embedding-3-small" || !strings.Contains(string(c.Body), `"dimensions":1536`) {
						t.Errorf("the provider that embeds gets %s %s %s", c.Operation, c.Model, c.Body)
					}
				}
				for name, c := range map[string]struct {
					dep     *redisserver.Deployment
					foreign []string
				}{
					"main":  {main, []string{keys.PrefixSemantic}},
					"cache": {cache, []string{keys.PrefixQuota, keys.PrefixBudget, keys.PrefixReservation}},
				} {
					for _, prefix := range c.foreign {
						if found := on(t, c.dep.Primary(), "KEYS", prefix+"*").Elems; len(found) > 0 {
							t.Errorf("the State Store %s holds %v", name, found)
						}
					}
				}
				if e.degraded(unsupportedReason) {
					t.Errorf("%s, although stateStore.cache has vector search", unsupportedReason)
				}
			})
		}
	}
}
