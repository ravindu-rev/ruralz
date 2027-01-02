// Copyright 2027 Revington
// SPDX-License-Identifier: Apache-2.0

//go:build integration

package statestore

import (
	"context"
	"fmt"
	"maps"
	"net/http"
	"syscall"
	"testing"
	"time"

	"github.com/ravindu-rev/ruralz/internal/testkit/faultproxy"
	"github.com/ravindu-rev/ruralz/internal/testkit/topology"
	"github.com/ravindu-rev/ruralz/pkg/config/v1alpha1"
)

// The Quota patterns of several Regions
// (docs/architecture/11-scalability-and-distributed-state.md "Regional versus global
// quotas") through built Nodes: the Regions eu and us each have one Cell, which is two
// Nodes on a State Store of their own, and a Bundle of their own, as the Revision of its
// Environment is. Both know the same Consumers by the same API keys.

// globexKey is the API key of the tenant of the Home Region cases.
const globexKey = "rz-statestore-suite-key-of-tenant-globex-0123"

// orderPath is a path of the Route of partner-acme.
const orderPath = "/partner/v1/orders/4711"

// nodeCell is a Region of the Node cases.
type nodeCell struct {
	e *env
	// store is the name of its State Store.
	store string
	nodes []*topology.Node
	// turn counts the requests that the Nodes took in turn.
	turn int
}

// region starts the Region on the State Store store, whose Nodes read its URL from the
// one reference that both Bundles have.
func (e *env) region(store string, bundle []byte, extra ...func(*topology.NodeOptions)) *nodeCell {
	e.t.Helper()
	return &nodeCell{e: e, store: store, nodes: e.startNodes(2, bundle, map[string]string{urlRef: store}, extra...)}
}

// next returns the Node that takes the next request.
func (c *nodeCell) next() *topology.Node {
	c.turn++
	return c.nodes[c.turn%len(c.nodes)]
}

// get asks the Node n for path by the hostname host, or by its address for "", with an
// API key. It is safe on any goroutine.
func (c *nodeCell) get(n *topology.Node, host, path, key string) (response, error) {
	ctx, cancel := context.WithTimeout(c.e.t.Context(), requestTimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, n.URL("web")+path, http.NoBody)
	if err != nil {
		return response{}, err
	}
	req.Host = host
	req.Header.Set("X-Api-Key", key)
	return roundTrip(c.e.client, req)
}

// ask is get for the Node whose turn it is.
func (c *nodeCell) ask(host, path, key string) response {
	c.e.t.Helper()
	r, err := c.get(c.next(), host, path, key)
	if err != nil {
		c.e.t.Fatal(err)
	}
	return r
}

// admits sends n requests to the Nodes in turn and returns how many the Region admits.
// It refuses the others with 429 RZ-RL-003.
func (c *nodeCell) admits(n int, host, path, key string) int {
	c.e.t.Helper()
	admitted := 0
	for range n {
		if r := c.ask(host, path, key); r.status == http.StatusOK {
			admitted++
		} else {
			expect(c.e.t, "a request beyond the Quota", r, http.StatusTooManyRequests, "RZ-RL-003")
		}
	}
	return admitted
}

// wave sends every Node each orders of partner-acme at once and returns how many of all
// the Region admits. It refuses the others with 429 RZ-RL-003.
func (c *nodeCell) wave(each int) int {
	c.e.t.Helper()
	type answer struct {
		response
		err error
	}
	answers := make(chan answer, each*len(c.nodes))
	for _, n := range c.nodes {
		for range each {
			go func() {
				r, err := c.get(n, "", orderPath, apiKey)
				answers <- answer{r, err}
			}()
		}
	}
	admitted := 0
	for range cap(answers) {
		switch a := <-answers; {
		case a.err != nil:
			c.e.t.Fatal(a.err)
		case a.status == http.StatusOK:
			admitted++
		default:
			expect(c.e.t, "an order beyond the share", a.response, http.StatusTooManyRequests, "RZ-RL-003")
		}
	}
	return admitted
}

// counts waits until the State Store of the Region has counted want for the Consumer: a
// refund and a settlement follow the response.
func (c *nodeCell) counts(what, consumer string, want tallies) {
	c.e.t.Helper()
	c.e.waitFor(fmt.Sprintf("%s: %v in the State Store %s", what, want, c.store), func() bool {
		return maps.Equal(tally(c.e.t, c.e.stores[c.store].Deployment(), tagOf(consumer)), want)
	})
}

// rolls has both Nodes serve bundle, one after the other, as a Rollout does.
func (c *nodeCell) rolls(bundle []byte) {
	c.e.t.Helper()
	for _, n := range c.nodes {
		c.e.node = n
		c.e.reload(bundle)
	}
}

// goes takes the State Store away from both Nodes, or brings it back and waits until each
// of them gets answers from it again. The Route /probe tells that, which has a Rate Limit
// with failureMode closed and no Quota.
func (c *nodeCell) goes(away bool) {
	c.e.t.Helper()
	var mode faultproxy.Mode = faultproxy.Pass{}
	if away {
		mode = faultproxy.Reset{}
	}
	for _, n := range c.nodes {
		proxies, ok := n.StateStoreProxy(c.store)
		if !ok {
			c.e.t.Fatalf("%s has no State Store %s", n.Name(), c.store)
		}
		for _, p := range proxies {
			if err := p.SetMode(mode); err != nil {
				c.e.t.Fatal(err)
			}
		}
		if away {
			continue
		}
		// As many answers as close a breaker that has opened.
		for answers := 0; answers < 3; answers++ {
			c.e.waitFor(n.Name()+" to reach the State Store", func() bool {
				c.e.advance(time.Second)
				r, err := c.e.sendTo(n, c.e.client, http.MethodGet, "/probe", nil, "x-client", "probe")
				return err == nil && r.status == http.StatusOK
			})
		}
	}
}

// lost ends the Nodes of the Region as a failure of the Region does.
func (c *nodeCell) lost() {
	c.e.t.Helper()
	for _, n := range c.nodes {
		if err := n.Signal(c.e.t.Context(), syscall.SIGKILL); err != nil {
			c.e.t.Fatal(err)
		}
		<-n.Process().Done()
	}
}

// customer returns a Consumer with the API key key and quotas.
func customer(name, key string, quotas ...string) string {
	spec := []string{"credentials: {apiKeys: [{name: primary, hash: " + keyHash(key) + "}]}", "quotas:"}
	for _, q := range quotas {
		spec = append(spec, "  - "+q)
	}
	return document("Consumer", name, spec...)
}

// requestsPer returns the quota daily-requests with limit in window.
func requestsPer(window string, limit int) string {
	return fmt.Sprintf("{name: %s, unit: requests, limit: %d, window: %s}", dailyRequests, limit, window)
}

// partnerDocs returns what the Bundle of every Region here has: partner-acme with quotas,
// and the Route of its orders with the Policy quota-partner-daily.
func partnerDocs(quotas ...string) []string {
	return []string{
		apiKeyPolicy(), policy("quota-partner-daily", "quota", "config: {consumerQuota: "+dailyRequests+"}"),
		customer("partner-acme", apiKey, quotas...),
		route("partner-orders", "/partner/", "apikey", "quota-partner-daily"),
	}
}

// bundleOf returns the Bundle of docs.
func (e *env) bundleOf(docs []string) []byte {
	return bundle{stateStore: redisStore(topologyName(e.kind), urlRef), upstream: e.up.Addr(), docs: docs}.render()
}

// TestRegionNodesShares holds the Divided pattern for orders that arrive at every Node at
// once, and "A share that changes": within the window a part of one share moves to the
// other Region, lowered here before it is raised there. Each Region admits its share to the
// unit, before and after, whatever denials its Nodes hold, and the Upstream gets the
// allowance of both together and nothing more.
func TestRegionNodesShares(t *testing.T) {
	const allowance = 20
	e := newEnv(t, envOptions{stores: []string{"other"}})
	window := quotaWindow(time.Now())
	share := func(limit int) []byte { return e.bundleOf(partnerDocs(requestsPer(window, limit))) }
	eu, us := e.region("main", share(12)), e.region("other", share(allowance-12))
	// each is what every Node of a Region is asked for, and admitted what the Region admits
	// of it.
	orders := func(what string, each, admitted [2]int, counted [2]int64) {
		t.Helper()
		if got := [2]int{eu.wave(each[0]), us.wave(each[1])}; got != admitted {
			t.Errorf("%s: the Regions admit %v orders, want %v", what, got, admitted)
		}
		for i, c := range []*nodeCell{eu, us} {
			c.counts(what, "partner-acme", tallies{countedRequests: counted[i]})
		}
	}
	orders("one Region within its share, the other beyond", [2]int{3, 10}, [2]int{6, 8}, [2]int64{6, 8})
	eu.rolls(share(9))
	us.rolls(share(allowance - 9))
	orders("with a part of the share moved", [2]int{10, 10}, [2]int{3, 3}, [2]int64{9, 11})
	if got := e.up.Stats().Requests; got != allowance {
		t.Errorf("the Upstream got %d orders, want the allowance of %d", got, allowance)
	}
}

// TestRegionNodesPatterns holds a pattern for each quota of one Consumer: its requests are
// divided between the Regions, while its tokens stay Regional. So both Regions allow all
// of its tokens, and each its share of the requests, whether they are orders or
// completions. A completion that is refused for its tokens takes no part of the share. Once
// a Region is lost, what it had left goes to nobody: the clients that move get what the
// share of the survivor has left.
func TestRegionNodesPatterns(t *testing.T) {
	const (
		model, completions = "chat", 3
		// tokens leave room for three completions, and none for a fourth.
		tokens = (completions-1)*usedTokens + askTokens
		// Both shares have units left after the completions.
		euShare, usShare = completions + 2, completions + 1
	)
	e := newAIEnv(t, envOptions{stores: []string{"other"}})
	window := quotaWindow(time.Now())
	served := e.serve(aiModel{name: model, candidates: []aiCandidate{{v1alpha1.AIDialectOpenAI, "", answering()}}})
	start := func(store string, share int) *nodeCell {
		docs := partnerDocs(requestsPer(window, share), fmt.Sprintf("{name: daily-tokens, unit: tokens, limit: %d, window: %s}", tokens, window))
		docs = append(docs, policy("token-budget-partner", "ai.token-budget", "config: {consumerQuota: daily-tokens}"),
			aiRoute("support-chat", facade, "apikey", "quota-partner-daily", "token-budget-partner"))
		return e.region(store, e.aiBundle(append(docs, served...)), func(o *topology.NodeOptions) { o.Secrets = e.secrets })
	}
	eu, us := start("main", euShare), start("other", usShare)
	for _, c := range []*nodeCell{eu, us} {
		complete := func(status int, code string, counted int) {
			t.Helper()
			r, err := e.sendTo(c.next(), e.client, http.MethodPost, chatPath, chat(model, ""), aiHeader("support-chat", []string{"X-Api-Key", apiKey})...)
			if err != nil {
				t.Fatal(err)
			}
			expect(t, "a completion in the Region of "+c.store, r, status, code)
			c.counts("a completion has ended", "partner-acme", tallies{countedRequests: int64(counted), "rz:qt:daily-tokens": int64(counted * usedTokens)})
		}
		for i := range completions {
			complete(http.StatusOK, "", i+1)
		}
		complete(http.StatusTooManyRequests, "RZ-AI-006", completions)
	}

	us.lost()
	if got, want := eu.admits(10, "", orderPath, apiKey), euShare-completions; got != want {
		t.Errorf("the survivor admits %d orders, want the %d that its share has left", got, want)
	}
	all := int64(completions * usedTokens)
	eu.counts("in the survivor", "partner-acme", tallies{countedRequests: euShare, "rz:qt:daily-tokens": all})
	us.counts("in the lost Region", "partner-acme", tallies{countedRequests: completions, "rz:qt:daily-tokens": all})
}

// TestRegionNodesStateStoreAway holds "A lost State Store": a Region whose State Store is
// away answers each order by the failureMode of its Policy, served and unmetered under
// open, 503 with the code of the failure under closed, and the other Region admits its own
// share meanwhile. With the State Store the count is back, without what passed unmetered;
// one that comes back without its data admits the whole share again.
func TestRegionNodesStateStoreAway(t *testing.T) {
	const euShare, usShare = 6, 4
	// The Policy of orderPath has the failureMode that a quota has by default, open.
	const strictPath = "/strict/orders/4711"
	e := newEnv(t, envOptions{stores: []string{"other"}})
	window := quotaWindow(time.Now())
	start := func(store string, share int) *nodeCell {
		return e.region(store, e.bundleOf(append(partnerDocs(requestsPer(window, share)),
			policy("quota-strict", "quota", "failureMode: closed", "config: {consumerQuota: "+dailyRequests+"}"), route("strict", "/strict/", "apikey", "quota-strict"),
			rateLimit("probe", 100_000, "1m", "", "closed"), route("probe", "/probe", "probe"))))
	}
	eu, us := start("main", euShare), start("other", usShare)
	admits := func(what string, c *nodeCell, path string, n, want int, counted int64) {
		t.Helper()
		if got := c.admits(n, "", path, apiKey); got != want {
			t.Errorf("%s: %d of %d orders admitted, want %d", what, got, n, want)
		}
		c.counts(what, "partner-acme", tallies{countedRequests: counted})
	}
	away := func(counted int64) {
		t.Helper()
		eu.goes(true)
		for range 2 * len(eu.nodes) {
			expect(t, "an order under failureMode open", eu.ask("", orderPath, apiKey), http.StatusOK, "")
			expect(t, "an order under failureMode closed", eu.ask("", strictPath, apiKey), http.StatusServiceUnavailable, "RZ-STS-002")
		}
		eu.counts("while the State Store is away", "partner-acme", tallies{countedRequests: counted})
	}

	admits("before the failure", eu, orderPath, 3, 3, 3)
	away(3)
	admits("the other Region", us, orderPath, 2*usShare, usShare, usShare)
	eu.goes(false)
	admits("back with its data", eu, strictPath, 1, 1, 4)
	away(4)
	if _, err := e.stores["main"].Deployment().Primary().Do(t.Context(), "FLUSHALL"); err != nil {
		t.Fatal(err)
	}
	eu.goes(false)
	admits("back without its data", eu, orderPath, 2*euShare, euShare, euShare)
	us.counts("the other Region at the end", "partner-acme", tallies{countedRequests: usShare})
}

// TestRegionNodesHome holds the Home Region pattern and "A tenant in the wrong Region". A
// tenant that only the Revision of its home Region has spends its limit there, to the unit,
// and nothing anywhere else: a mistake in DNS that takes it to another Region by its own
// hostname finds no Route for it, nor a Consumer for its key on another Route, and no State
// Store there counts it. Under one Revision for both Regions it is admitted there instead,
// up to another limit, and the same holds for a tenant that moves within a window.
func TestRegionNodesHome(t *testing.T) {
	const limit, host, path = 3, "globex.shop.example", "/orders/4711"
	e := newEnv(t, envOptions{stores: []string{"other"}})
	window := quotaWindow(time.Now())
	base := e.bundleOf(partnerDocs(requestsPer(window, 100)))
	home := e.bundleOf(append(partnerDocs(requestsPer(window, 100)), customer("tenant-globex", globexKey, requestsPer(window, limit)),
		document("Route", "tenant-globex", "match: {hosts: ["+host+"], path: {prefix: /}}", "policies: [{name: apikey}, {name: quota-partner-daily}]", "upstreams: [{name: backend}]")))
	eu, us := e.region("main", home), e.region("other", base)
	spends := func(what string, c *nodeCell) {
		t.Helper()
		if got := c.admits(2*limit, host, path, globexKey); got != limit {
			t.Errorf("%s: %d requests admitted, want the limit of %d", what, got, limit)
		}
		c.counts(what, "tenant-globex", tallies{countedRequests: limit})
	}
	// strange checks that the Nodes of the Region know nothing of the tenant.
	strange := func(what string, c *nodeCell) {
		t.Helper()
		for range c.nodes {
			expect(t, what+", by its hostname", c.ask(host, path, globexKey), http.StatusNotFound, "RZ-RT-001")
			expect(t, what+", on another Route", c.ask("", orderPath, globexKey), http.StatusUnauthorized, "RZ-AUTH-002")
		}
	}

	spends("the home Region", eu)
	strange("the tenant in the wrong Region", us)
	us.counts("the tenant in the wrong Region", "tenant-globex", tallies{})

	us.rolls(home)
	spends("one Revision for both Regions", us)
	eu.rolls(base)
	strange("the tenant that has moved", eu)
	eu.counts("the tenant that has moved", "tenant-globex", tallies{countedRequests: limit})
	if got := e.up.Stats().Requests; got != 2*limit {
		t.Errorf("the Upstream got %d requests, want %d", got, 2*limit)
	}
}
