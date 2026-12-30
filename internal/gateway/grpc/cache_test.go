// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package grpc_test

import (
	"encoding/base64"
	"fmt"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"connectrpc.com/connect"

	"github.com/ravindu-rev/ruralz/internal/testkit/mockgrpc"
	"github.com/ravindu-rev/ruralz/internal/testkit/promtext"
)

// getPath returns the target of a Connect GET of the method at path with msg in
// codec.
func getPath(path, codec, msg string) string {
	q := url.Values{"connect": {"v1"}, "encoding": {codec}, "base64": {"1"}, "message": {base64.RawURLEncoding.EncodeToString([]byte(msg))}}
	return path + "?" + q.Encode()
}

// cached reports whether the Response Cache gave a, or says that it stands for the
// answer that the client has.
func (a *answer) cached() bool { return strings.HasPrefix(a.header.Get("Cache-Status"), "ruralz;hit") }

// stored waits until the Response Cache has the answer that a client got for target, and
// returns it as the cache gives it. No request reaches the Upstream meanwhile, whose
// answer to it would take the place of the first.
func (w wire) stored(tb testing.TB, target string) *answer {
	tb.Helper()
	var a *answer
	eventually(tb, "the answer to be stored", func() bool {
		a = w.get(tb, target, http.Header{"Cache-Control": {"only-if-cached"}})
		return a.cached()
	})
	return a
}

// TestCachedCalls: the Response Cache serves the calls that arrive as a Connect GET,
// whose target holds the message, in the codec of each client, and no other call.
// It asks the Upstream again with the message of the call
// (docs/architecture/07-multi-protocol.md "Policies on calls").
func TestCachedCalls(t *testing.T) {
	var calls atomic.Int64
	var got notes
	s := serve(t, mockgrpc.Unary(func(c *mockgrpc.Call, m []byte) ([]byte, error) {
		n := calls.Add(1)
		got.add(string(m))
		if err := c.SetHeader(map[string][]string{"cache-control": {"max-age=60, stale-while-revalidate=600"}, "etag": {`"v1"`}}); err != nil {
			return nil, err
		}
		c.SetTrailer(map[string][]string{"spent": {"3"}})
		return []byte(item(string(m[2:]), n)), nil
	}))
	b := cart(t, "", s.Addr())
	b.docs[1] = routeDoc("cart", "Get", "shop", attached("keep"))
	n := newNode(t, b.with(policyDoc("keep", "cache", "{}", "")))
	w := n.plain(2)
	get := func(codec, msg string, fields http.Header) *answer {
		t.Helper()
		return w.get(t, getPath(cartGet, codec, msg), fields)
	}
	pen := item("pen", 0)

	kept := item("pen", 1)
	if a := get("proto", pen, nil); a.status != http.StatusOK || a.cached() || a.body != kept || a.header.Get("Content-Type") != "application/proto" || a.header.Get("Etag") != `"v1"` {
		t.Fatalf("the answer is %+v, want %q of the Upstream", a, kept)
	}
	if a := w.stored(t, getPath(cartGet, "proto", pen)); a.status != http.StatusOK || a.body != kept || a.header.Get("Content-Type") != "application/proto" || a.header.Get("Etag") != `"v1"` {
		t.Fatalf("the hit is %+v, want %q", a, kept)
	}
	before := calls.Load()
	if a := get("proto", pen, nil); !a.cached() || a.body != kept || a.header.Get("Age") == "" || calls.Load() != before {
		t.Errorf("the second hit is %+v after %d calls of the Upstream, want %q and none", a, calls.Load()-before, kept)
	}

	t.Run("JSON", func(t *testing.T) {
		get("json", `{"name":"ink"}`, nil)
		a := w.stored(t, getPath(cartGet, "json", `{"name":"ink"}`))
		if want := fmt.Sprintf(`{"name":"ink","count":"%d"}`, calls.Load()); a.body != want || a.header.Get("Content-Type") != "application/json" {
			t.Errorf("the hit is %+v, want %s", a, want)
		}
		if a := get("proto", pen, nil); !a.cached() || a.body != kept {
			t.Errorf("the hit in the other codec is %+v, want %q", a, kept)
		}
	})
	t.Run("client validation", func(t *testing.T) {
		if a := get("proto", pen, http.Header{"If-None-Match": {`"v1"`}}); a.status != http.StatusNotModified || a.body != "" || !a.cached() {
			t.Errorf("the answer to a client that has the message is %+v, want 304", a)
		}
		if r := n.lastRecord(); r.Status != 0 || r.Cache != "hit" {
			t.Errorf("the access record has the status %d and the cache result %q, want that of a success", r.Status, r.Cache)
		}
		spans := n.tracer.Spans("server")
		if _, status, _ := spans[len(spans)-1].Done(); status != http.StatusNotModified || rpcOf(spans[len(spans)-1])[2] != "OK" {
			t.Errorf("the server span has the HTTP status %d and that of the call %q", status, rpcOf(spans[len(spans)-1])[2])
		}
	})
	t.Run("only from the cache", func(t *testing.T) {
		before := calls.Load()
		a := get("proto", item("cap", 0), http.Header{"Cache-Control": {"only-if-cached"}})
		code, message, _ := a.ended(t, connectRPC, true)
		if code != connect.CodeDeadlineExceeded || message != titled("RZ-RT-018") || a.status != http.StatusGatewayTimeout || calls.Load() != before {
			t.Errorf("the call ended with %d %v %q, want 504 and %s", a.status, code, message, titled("RZ-RT-018"))
		}
	})
	t.Run("other calls", func(t *testing.T) {
		got.take()
		for _, p := range every() {
			before := calls.Load()
			r := w.client(p).call(within(t), cartGet, unaryKind, nil, pen)
			if want := item("pen", before+1); r.err != nil || !slices.Equal(r.msgs, []string{want}) || r.header.Get("Cache-Status") != "" {
				t.Errorf("a POST in %s ended with %v, want %q of the Upstream", p, r, want)
			}
		}
	})
	t.Run("stale", func(t *testing.T) {
		n.clk.Advance(90 * time.Second)
		got.take()
		before := calls.Load()
		if a := get("proto", pen, nil); !a.cached() || a.body != kept {
			t.Errorf("the stale answer is %+v, want %q", a, kept)
		}
		// The Node asks the Upstream again by itself. It holds what it reads often
		// for a second.
		n.eventually("the answer to be replaced", func() bool {
			return n.metrics().Sum("ruralz_cache_revalidations_total", promtext.L("result", "refreshed")) == 1
		})
		n.clk.Advance(time.Second)
		if a := get("proto", pen, nil); !a.cached() || a.body != item("pen", before+1) {
			t.Errorf("the answer after that is %+v, want %q", a, item("pen", before+1))
		}
		if g := got.take(); !slices.Equal(g, []string{pen}) {
			t.Errorf("the Upstream got %q, want the message of the call once", g)
		}
	})
}

// TestCachedCallPolicies: the response Policies of a Route read and change the
// message of a stored answer in its JSON form, as they do that of the Upstream.
func TestCachedCallPolicies(t *testing.T) {
	s := serve(t, mockgrpc.Unary(func(c *mockgrpc.Call, m []byte) ([]byte, error) {
		if err := c.SetHeader(map[string][]string{"cache-control": {"max-age=60"}}); err != nil {
			return nil, err
		}
		return m, nil
	}))
	b := cart(t, "", s.Addr())
	b.docs[1] = routeDoc("cart", "Get", "shop", attached("keep", "change"))
	n := newNode(t, b.with(
		policyDoc("keep", "cache", "{}", ""),
		policyDoc("change", "transform.response", `{set: [{target: body, name: tags, valueExpression: '[response.body.name + "s"]'}]}`, ""),
	))
	pen := item("pen", 2)
	want := map[string]string{
		"proto": pen + "\x22\x04pens",
		"json":  `{"name":"pen","count":"2","tags":["pens"]}`,
	}
	for _, codec := range []string{"proto", "json"} {
		msg := pen
		if codec == "json" {
			msg = `{"name":"pen","count":"2"}`
		}
		n.eventually("the answer to be stored", func() bool {
			a := n.plain(2).send(t, http.MethodGet, getPath(cartGet, codec, msg), nil, http.Header{})
			if a.body != want[codec] || a.header.Get("Content-Type") != "application/"+codec {
				t.Fatalf("the answer is %+v, want %q", a, want[codec])
			}
			return a.cached()
		})
	}
}
