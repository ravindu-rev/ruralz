// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

//go:build integration

package protocol

import (
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/ravindu-rev/ruralz/internal/testkit/topology"
)

// pagesBundle renders a Bundle whose Route pages has a cache Policy.
func pagesBundle(o *origin) []byte {
	return []byte(string(smallBundle(&smallListener{http3: servesHTTP3()}, smallUpstream{name: "plain", address: o.addr(upH1)})) +
		document("Policy", "cache", `
  type: cache
  config: {}`) +
		document("Route", "pages", `
  match:
    path: {prefix: /pages/}
  upstreams:
    - name: plain
  policies: [{name: cache}]`))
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
	g := startNode(t, top, o, pagesBundle(o))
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
