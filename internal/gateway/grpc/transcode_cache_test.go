// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package grpc_test

import (
	"fmt"
	"net/http"
	"slices"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ravindu-rev/ruralz/internal/grpc/transcode"
	"github.com/ravindu-rev/ruralz/internal/testkit/mockgrpc"
	"github.com/ravindu-rev/ruralz/internal/testkit/promtext"
)

// TestCachedRequests: the Response Cache keeps the response of a transcoded GET as any
// other: it serves it to a GET and to a HEAD, in whole, in part or as a 304, asks the
// Upstream again with the call that the saved request is, and drops it once an unsafe
// request to its URI succeeded
// (docs/architecture/09-traffic-management-and-resilience.md "Response caching").
func TestCachedRequests(t *testing.T) {
	var calls atomic.Int64
	var got notes
	s := serve(t, mockgrpc.Unary(func(c *mockgrpc.Call, m []byte) ([]byte, error) {
		n := calls.Add(1)
		got.add(c.Procedure, string(m))
		if err := c.SetHeader(map[string][]string{"cache-control": {"max-age=60, stale-while-revalidate=600"}, "etag": {fmt.Sprintf(`"v%d"`, n)}}); err != nil {
			return nil, err
		}
		if c.Procedure == storeDrop && string(m) == item("ink", 0) {
			return nil, mockgrpc.Status(uint32(transcode.FailedPrecondition), "in use")
		}
		if string(m) == item("none", 0) {
			return nil, mockgrpc.Status(uint32(transcode.NotFound), "no such item")
		}
		return []byte(string(m) + item("", n)), nil
	}))
	n := newNode(t, rest(t, attached("keep", "move"), s.Addr()).with(
		policyDoc("keep", "cache", "{}", ""),
		// The HTTP rules have the path that this writes, and the cache that of the client.
		policyDoc("move", "transform.request", `{set: [{target: path, valueExpression: 'request.path.replace("/things/", "/items/")'}]}`, ""),
	))
	w := n.plain(1)
	get := func(target string, fields http.Header) *answer {
		t.Helper()
		return w.get(t, target, fields)
	}
	// stored asks for target until the Response Cache has the answer, and returns that.
	stored := func(target string) *answer {
		t.Helper()
		var a *answer
		n.eventually("the answer to be stored", func() bool {
			a = get(target, nil)
			return a.cached()
		})
		return a
	}
	want := func(name string, n int64) string { return fmt.Sprintf(`{"name":%q,"count":"%d"}`, name, n) }

	a := stored("/v1/things/pen")
	kept, before := want("pen", calls.Load()), calls.Load()
	if a.status != http.StatusOK || a.body != kept || a.header.Get("Content-Type") != mediaJSON || a.header.Get("Age") == "" {
		t.Errorf("the hit is %+v, want %s", a, kept)
	}
	t.Run("a HEAD", func(t *testing.T) {
		a := w.send(t, http.MethodHead, "/v1/things/pen", nil, http.Header{})
		if !a.cached() || a.status != http.StatusOK || a.body != "" || a.header.Get("Content-Length") != fmt.Sprint(len(kept)) {
			t.Errorf("the answer is %+v, want the header section of the hit", a)
		}
	})
	t.Run("a client that has it", func(t *testing.T) {
		a := get("/v1/things/pen", http.Header{"If-None-Match": {a.header.Get("Etag")}})
		if !a.cached() || a.status != http.StatusNotModified || a.body != "" {
			t.Errorf("the answer is %+v, want a 304", a)
		}
	})
	t.Run("a part", func(t *testing.T) {
		a := get("/v1/things/pen", http.Header{"Range": {"bytes=0-6"}})
		if !a.cached() || a.status != http.StatusPartialContent || a.body != kept[:7] {
			t.Errorf("the answer is %+v, want the first 7 bytes of %s", a, kept)
		}
	})
	if calls.Load() != before {
		t.Errorf("the Upstream had %d calls for what the cache holds", calls.Load()-before)
	}
	t.Run("only from the cache", func(t *testing.T) {
		a := get("/v1/things/cap", http.Header{"Cache-Control": {"only-if-cached"}})
		if a.status != http.StatusGatewayTimeout || a.problem(t).Code != "RZ-RT-018" || calls.Load() != before {
			t.Errorf("the answer is %+v after %d calls, want RZ-RT-018 and none", a, calls.Load()-before)
		}
	})
	t.Run("a status", func(t *testing.T) {
		if a := stored("/v1/things/none"); a.status != http.StatusNotFound || a.body != `{"code":5,"message":"no such item"}` {
			t.Errorf("the hit is %+v, want the status of the call", a)
		}
	})
	t.Run("stale", func(t *testing.T) {
		n.clk.Advance(90 * time.Second)
		got.take()
		before := calls.Load()
		if a := get("/v1/things/pen", nil); !a.cached() || a.body != kept {
			t.Errorf("the stale answer is %+v, want %s", a, kept)
		}
		n.eventually("the answer to be replaced", func() bool {
			return n.metrics().Sum("ruralz_cache_revalidations_total", promtext.L("result", "refreshed")) == 1
		})
		// A Node holds what it reads often for a second.
		n.clk.Advance(time.Second)
		if a := get("/v1/things/pen", nil); !a.cached() || a.body != want("pen", before+1) {
			t.Errorf("the answer after that is %+v, want %s", a, want("pen", before+1))
		}
		if g := got.take(); !slices.Equal(g, []string{storeGet, item("pen", 0)}) {
			t.Errorf("the Upstream got %q, want the call of the saved request once", g)
		}
	})
	t.Run("unsafe requests", func(t *testing.T) {
		stored("/v1/things/ink")
		if a := w.content(t, http.MethodDelete, "/v1/things/ink", "", ""); a.status != http.StatusBadRequest {
			t.Fatalf("the answer is %+v, want 400", a)
		}
		n.clk.Advance(time.Second)
		if a := get("/v1/things/ink", nil); !a.cached() {
			t.Errorf("the answer is %+v after a request that failed, want that of the cache", a)
		}
		if a := w.content(t, http.MethodPut, "/v1/things/ink", mediaJSON, "{}"); a.status != http.StatusOK {
			t.Fatalf("the answer is %+v, want 200", a)
		}
		n.eventually("the answer to be dropped", func() bool {
			n.clk.Advance(time.Second)
			before := calls.Load()
			a := get("/v1/things/ink", nil)
			return !a.cached() && a.body == want("ink", before+1)
		})
	})
}

// TestCoalescedRequests: requests for one URI that miss the Response Cache at once share
// one call, whose response each of them gets.
func TestCoalescedRequests(t *testing.T) {
	const clients = 4
	reply := make(chan struct{})
	s := serve(t, mockgrpc.Unary(func(c *mockgrpc.Call, m []byte) ([]byte, error) {
		<-reply
		if err := c.SetHeader(map[string][]string{"cache-control": {"max-age=60"}}); err != nil {
			return nil, err
		}
		return m, nil
	}))
	n := newNode(t, rest(t, attached("keep"), s.Addr()).with(policyDoc("keep", "cache", "{}", "")))
	w := n.plain(2)
	// A request may come to the cache when the call of the others is over, so whether they
	// share it takes a few tries, each with a URI of its own.
	records := 0
	n.eventually("requests to share a call", func() bool {
		name, before, answers := fmt.Sprint("pen", records), s.Calls(), make(chan *answer, clients)
		for range clients {
			go func() { answers <- w.get(t, "/v1/items/"+name, nil) }()
		}
		n.eventually("the requests to be under way", func() bool { return n.units.InUse() == clients && s.Calls() > before })
		for left := clients; left > 0; {
			select {
			case reply <- struct{}{}:
			case a := <-answers:
				left--
				if a.status != http.StatusOK || a.body != fmt.Sprintf(`{"name":%q}`, name) || a.header.Get("Content-Type") != mediaJSON {
					t.Errorf("an answer is %+v", a)
				}
			}
		}
		results := map[string]int{}
		for _, r := range n.records(records + clients)[records:] {
			results[r.Cache]++
		}
		records += clients
		if calls := s.Calls() - before; calls != results["miss"] || results["miss"]+results["hit"]+results["coalesced"] != clients {
			t.Errorf("the Upstream had %d calls for requests that ended as %v", calls, results)
		}
		return results["coalesced"] == clients-1
	})
}
