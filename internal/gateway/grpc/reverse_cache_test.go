// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package grpc_test

import (
	"fmt"
	"io"
	"net/http"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"connectrpc.com/connect"

	"github.com/ravindu-rev/ruralz/internal/testkit/promtext"
)

// TestReverseCache: the Response Cache keeps the reply that a response of the API is to a
// Connect GET, for as long as the API says, and asks the API with the request that the
// saved call becomes. A 304 is the API's word that the reply still holds
// (docs/architecture/09-traffic-management-and-resilience.md "Response caching").
func TestReverseCache(t *testing.T) {
	var asked atomic.Int64
	var down atomic.Bool
	var got notes
	n := newNode(t, calls(t, attached("keep"), api(t, func(w http.ResponseWriter, r *http.Request) {
		k := asked.Add(1)
		got.add(r.Method + " " + r.RequestURI + " " + r.Header.Get("If-None-Match"))
		name := strings.TrimPrefix(r.URL.Path, "/v1/items/")
		h := w.Header()
		// The clock of the API is not that of the Node.
		h["Date"] = nil
		h.Set("Etag", `"v1"`)
		h.Set("Cache-Control", map[string]string{"pen": "max-age=60, stale-while-revalidate=600", "cap": "max-age=60, stale-if-error=600"}[name])
		switch {
		case name == "none":
			h.Set("Cache-Control", "max-age=60")
			answers(http.StatusNotFound, http.Header{"Content-Type": {mediaJSON}}, `{"code":5,"message":"no such item"}`)(w, r)
		case down.Load():
			w.WriteHeader(http.StatusBadGateway)
		case r.Header.Get("If-None-Match") == `"v1"`:
			w.WriteHeader(http.StatusNotModified)
		default:
			answers(http.StatusOK, http.Header{"Content-Type": {mediaJSON}}, fmt.Sprintf(`{"name":%q,"count":%d}`, name, k))(w, r)
		}
	})).with(policyDoc("keep", "cache", "{}", "")))
	w := n.plain(1)
	get := func(codec, msg string, fields http.Header) *answer {
		t.Helper()
		return w.get(t, getPath(storeGet, codec, msg), fields)
	}
	// stored asks for the item until the Response Cache has the answer, and returns that.
	stored := func(codec, msg string) *answer {
		t.Helper()
		var a *answer
		n.eventually("the answer to be stored", func() bool {
			a = get(codec, msg, nil)
			return a.cached()
		})
		return a
	}
	pen := item("pen", 0)

	kept := stored("proto", pen)
	if want := item("pen", asked.Load()); kept.status != http.StatusOK || kept.body != want || kept.header.Get("Content-Type") != "application/proto" || kept.header.Get("Age") == "" {
		t.Errorf("the hit is %+v, want %q", kept, want)
	}
	t.Run("JSON", func(t *testing.T) {
		a := stored("json", `{"name":"pen"}`)
		if want := fmt.Sprintf(`{"name":"pen","count":"%d"}`, asked.Load()); a.body != want || a.header.Get("Content-Type") != mediaJSON {
			t.Errorf("the hit is %+v, want %s", a, want)
		}
		if a := get("proto", pen, nil); !a.cached() || a.body != kept.body {
			t.Errorf("the hit in the other codec is %+v, want %q", a, kept.body)
		}
	})
	t.Run("a client that has it", func(t *testing.T) {
		before := asked.Load()
		a := get("proto", pen, http.Header{"If-None-Match": {`"v1"`}})
		if a.status != http.StatusNotModified || a.body != "" || !a.cached() || asked.Load() != before {
			t.Errorf("the answer is %+v after %d requests of the API, want a 304 of the cache", a, asked.Load()-before)
		}
	})
	t.Run("a status", func(t *testing.T) {
		code, message, _ := stored("proto", item("none", 0)).ended(t, connectRPC, true)
		if code != connect.CodeNotFound || message != "no such item" {
			t.Errorf("the hit ends the call with %v %q, want NOT_FOUND", code, message)
		}
	})
	t.Run("other calls", func(t *testing.T) {
		for _, p := range every() {
			before := asked.Load()
			r := n.plain(2).client(p).call(within(t), storeGet, unaryKind, nil, pen)
			if want := item("pen", before+1); r.err != nil || !slices.Equal(r.msgs, []string{want}) {
				t.Errorf("a POST in %s ended with %v, want %q of the API", p, r, want)
			}
		}
	})
	t.Run("stale", func(t *testing.T) {
		n.clk.Advance(90 * time.Second)
		got.take()
		if a := get("proto", pen, nil); !a.cached() || a.body != kept.body || a.header.Get("Age") != "90" {
			t.Errorf("the stale answer is %+v, want %q", a, kept.body)
		}
		n.eventually("the answer to be refreshed", func() bool {
			return n.metrics().Sum("ruralz_cache_revalidations_total", promtext.L("result", "refreshed")) == 1
		})
		// A Node holds what it reads often for a second.
		n.clk.Advance(time.Second)
		if a := get("proto", pen, nil); !a.cached() || a.body != kept.body || a.header.Get("Age") != "1" {
			t.Errorf("the answer after that is %+v, want %q with an age of a second", a, kept.body)
		}
		if g, want := got.take(), []string{`GET /v1/items/pen "v1"`}; !slices.Equal(g, want) {
			t.Errorf("the API got %q, want %q", g, want)
		}
	})
	t.Run("a client that wants it checked", func(t *testing.T) {
		got.take()
		if a := get("proto", pen, http.Header{"Cache-Control": {"no-cache"}}); a.status != http.StatusOK || a.body != kept.body {
			t.Errorf("the answer is %+v, want %q", a, kept.body)
		}
		if g, want := got.take(), []string{`GET /v1/items/pen "v1"`}; !slices.Equal(g, want) {
			t.Errorf("the API got %q, want %q", g, want)
		}
		if r := n.lastRecord(); r.Status != 0 || r.Code != "" {
			t.Errorf("the access record has the status %d and the code %q", r.Status, r.Code)
		}
	})
	t.Run("in place of an error", func(t *testing.T) {
		a := stored("proto", item("cap", 0))
		down.Store(true)
		defer down.Store(false)
		n.clk.Advance(90 * time.Second)
		if b := get("proto", item("cap", 0), nil); b.status != http.StatusOK || b.body != a.body {
			t.Errorf("the answer while the API is down is %+v, want %q", b, a.body)
		}
	})
	if used := n.budget.Used(); used != 0 {
		t.Errorf("%d bytes are charged after the calls", used)
	}
}

// TestReverseConditions: a Connect GET may ask for a reply that differs from the one that
// its client has. The API gets the condition, and its 304 is the answer. A condition of
// any other call says nothing, since the API's answer to it is not what the client has.
func TestReverseConditions(t *testing.T) {
	n := newNode(t, calls(t, "", api(t, func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		if r.Header.Get("If-None-Match") == `"v1"` || r.Header.Get("If-Modified-Since") != "" {
			w.Header().Set("Etag", `"v1"`)
			w.WriteHeader(http.StatusNotModified)
			return
		}
		answers(http.StatusOK, http.Header{"Content-Type": {mediaJSON}}, `{"name":"ink"}`)(w, r)
	})))
	since := http.Header{"If-Modified-Since": {"Mon, 01 Jun 2026 11:00:00 GMT"}}
	for _, w := range []wire{n.plain(1), n.plain(2), n.secure(3)} {
		for _, h := range []http.Header{{"If-None-Match": {`"v1"`}}, since} {
			for _, codec := range []string{"proto", "json"} {
				msg := map[string]string{"proto": item("pen", 0), "json": `{"name":"pen"}`}[codec]
				a := w.get(t, getPath(storeGet, codec, msg), h)
				if a.status != http.StatusNotModified || a.body != "" || a.header.Get("Etag") != `"v1"` || a.header.Get("Grpc-Status") != "" {
					t.Errorf("the answer over %s to %v is %+v, want a 304", w.name, h, a)
				}
				if r := n.lastRecord(); r.Status != 0 || r.Code != "" {
					t.Errorf("the access record has the status %d and the code %q, want that of a success", r.Status, r.Code)
				}
			}
		}
	}
	for _, p := range n.pairs() {
		if r := p.w.client(p.p).call(within(t), storeGet, unaryKind, http.Header{"If-None-Match": {`"v1"`}}, item("pen", 0)); r.code != connect.CodeUnknown || r.message != answered(http.StatusNotModified) {
			t.Errorf("the call in %s ended with %v, want UNKNOWN %q", p, r, answered(http.StatusNotModified))
		}
	}
}
