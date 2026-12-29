// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

//go:build integration

package protocol

import (
	"fmt"
	"maps"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/ravindu-rev/ruralz/internal/filter/cache/revalidate"
	"github.com/ravindu-rev/ruralz/internal/testkit/topology"
)

// pagesBundle renders a Bundle whose Route pages has a cache Policy and two Upstreams, of
// which takes gets every request.
func pagesBundle(o *origin, takes upstream) []byte {
	weights := map[upstream]int{takes: 1}
	return []byte(string(smallBundle(&smallListener{http3: servesHTTP3()},
		smallUpstream{name: upH1.String(), address: o.addr(upH1)},
		smallUpstream{name: upH1TLS.String(), address: o.addr(upH1TLS), tls: true})) +
		document("Policy", "cache", `
  type: cache
  config: {}`) +
		document("Route", "pages", fmt.Sprintf(`
  match:
    path: {prefix: /pages/}
  upstreams:
    - {name: %s, weight: %d}
    - {name: %s, weight: %d}
  policies: [{name: cache}]`, upH1, weights[upH1], upH1TLS, weights[upH1TLS])))
}

// TestResponseCacheAge checks what an answer out of the Response Cache tells the caches that
// go by a field older than CDN-Cache-Control, on every client protocol. These need not know
// Age, so what the origin said is shorter by it: in a hit, a part of it, a 304 and a stale
// answer. The client of a miss gets what the origin said.
func TestResponseCacheAge(t *testing.T) {
	t.Parallel()
	needsTestClock(t)
	top := newTopology(t)
	o := startOrigin(t, top)
	g := startNode(t, top, o, pagesBundle(o, upH1))
	t.Logf("rule: %s", responseCacheDoc)
	eachProto(t, servedProtos(), func(t *testing.T, p proto) {
		id := g.origin.newCase()
		g.origin.answers(id, object(http.Header{
			"Cache-Control": {"public, max-age=60, stale-while-revalidate=3600"}, "Cdn-Cache-Control": {"max-age=300"}, "Etag": {`"v1"`},
			"Edge-Control": {"cache-maxage=1d, downstream-ttl=1h"}, "Surrogate-Control": {`max-age=60+30, content="ESI/1.0"`}, "X-Accel-Expires": {"90"},
		}, `{"page":1}`))
		ask := func(header ...[2]string) *response {
			return g.do(t, p, request{Target: "/pages/" + id, Header: withCase(id, header...)})
		}
		check := func(what string, r *response, status int, age, edge, surrogate, accel string) {
			t.Helper()
			if r.Status != status {
				t.Errorf("%s: %v, want %d", what, r, status)
			}
			for _, f := range [][2]string{
				{"Age", age},
				{"Cache-Control", "public, max-age=60, stale-while-revalidate=3600"},
				{"Edge-Control", "cache-maxage=" + edge + ", downstream-ttl=1h"},
				{"Surrogate-Control", "max-age=" + surrogate + `, content="ESI/1.0"`},
				{"X-Accel-Expires", accel},
			} {
				var want []string
				if f[1] != "" {
					want = []string{f[1]}
				}
				if got := r.Header.Values(f[0]); !slices.Equal(got, want) {
					t.Errorf("%s: %s %q, want %q", what, f[0], got, want)
				}
			}
			if got := r.Header.Get("Cdn-Cache-Control"); status != http.StatusNotModified && got != "max-age=300" {
				t.Errorf("%s: CDN-Cache-Control %q, whose caches know Age, want what the origin said", what, got)
			}
		}
		check("a miss", ask(), http.StatusOK, "", "1d", "60+30", "90")
		ctx := guard(t, holdWait)
		for !strings.HasPrefix(ask().Header.Get("Cache-Status"), "ruralz;hit") {
			select {
			case <-ctx.Done():
				t.Fatal("the cache never has the answer")
			case <-time.After(topology.PollInterval):
			}
		}
		if err := g.top.Advance(ctx, 10*time.Second); err != nil {
			t.Fatal(err)
		}
		check("a hit", ask(), http.StatusOK, "10", "86390s", "50+30", "80")
		check("a part", ask([2]string{"Range", "bytes=0-3"}), http.StatusPartialContent, "10", "86390s", "50+30", "80")
		check("a client that has the answer", ask([2]string{"If-None-Match", `"v1"`}), http.StatusNotModified, "10", "86390s", "50+30", "80")
		if err := g.top.Advance(ctx, time.Minute); err != nil {
			t.Fatal(err)
		}
		check("a stale answer", ask(), http.StatusOK, "70", "86330s", "0+20", "20")
	})
}

// TestResponseCacheUpstreams checks the validators of a stored answer on a Route with two
// Upstreams, whose answers have the same entity tag: they go to the Upstream that gave the
// answer, whose 304 keeps it, and to no other one, which sends its own answer whole. For
// each round there is a new answer, so a 304 for the wrong one shows. A Hot Reload moves
// the requests to the other Upstream, as a switch from blue to green does, and the Node
// asks for a stale answer again where it came from.
func TestResponseCacheUpstreams(t *testing.T) {
	t.Parallel()
	needsTestClock(t)
	top := newTopology(t)
	o := startOrigin(t, top)
	takes := upH1
	g := startNode(t, top, o, pagesBundle(o, takes))
	t.Logf("rule: %s", responseCacheDoc)
	const tag = `"v1"`
	id := g.origin.newCase()
	answer := cached{g: g, id: id, target: "/pages/split"}
	page := func(version int) string { return fmt.Sprintf(`{"page":%d}`, version) }
	g.origin.answers(id, versioned(tag, page(0)))
	answer.fresh(t)
	for i, r := range []struct {
		name string
		// takes is the Upstream that the requests go to, and stale says that the Node
		// asks for the stale answer by itself. Else the client has it ask at once.
		takes upstream
		stale bool
		// asked has the If-None-Match that each Upstream gets, and version is that of the
		// answer that the client has in the end.
		asked   map[upstream]string
		version int
	}{
		{"the Upstream that gave the answer", upH1, false, map[upstream]string{upH1: tag}, 0},
		{"another Upstream", upH1TLS, false, map[upstream]string{upH1TLS: ""}, 2},
		{"the Upstream that has given one since", upH1TLS, false, map[upstream]string{upH1TLS: tag}, 2},
		{"a stale answer of the Upstream that gets no request any more", upH1, true, map[upstream]string{upH1TLS: tag}, 2},
		{"the first Upstream again", upH1, false, map[upstream]string{upH1: ""}, 5},
	} {
		if r.takes != takes {
			takes = r.takes
			g.reload(t, pagesBundle(o, takes))
		}
		// The lease of the last store or revalidation keeps the next store out, also in the
		// millisecond in which it ends.
		if err := g.top.Advance(guard(t, exchangeGuard), revalidate.Deadline+time.Millisecond); err != nil {
			t.Fatal(err)
		}
		g.origin.answers(id, versioned(tag, page(i+1)))
		seen := len(g.origin.requests(id))
		var body string
		if r.stale {
			body = answer.replayed(t)
		} else {
			body, _, _ = answer.ask(t, [2]string{"Cache-Control", "no-cache"})
		}
		got := map[upstream]string{}
		for _, s := range g.origin.requests(id)[seen:] {
			got[s.Upstream] = s.Header.Get("If-None-Match")
		}
		if body != page(r.version) || !maps.Equal(got, r.asked) {
			t.Fatalf("%s: the client has %s and the Upstreams get %q, want %s and %q", r.name, body, got, page(r.version), r.asked)
		}
		answer.fresh(t, body)
	}
}
