// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package cache

import (
	"context"
	"maps"
	"net/http"
	"testing"
	"time"

	"github.com/ravindu-rev/ruralz/internal/filter"
	"github.com/ravindu-rev/ruralz/internal/phase"
)

// TestOlderFieldsLoseTheAge checks that every answer out of the store takes its Age off the
// lifetimes in Surrogate-Control, Edge-Control and X-Accel-Expires, whose caches need not know
// Age, and off no other one. The entry keeps what the Upstream said, so the next answer
// counts from there. The client of a miss gets what the Upstream said.
func TestOlderFieldsLoseTheAge(t *testing.T) {
	const body = "0123456789"
	stored := func(now time.Time) http.Header {
		h := header("max-age=60, stale-while-revalidate=30, stale-if-error=600", now)
		h["Cdn-Cache-Control"] = []string{"max-age=300"}
		h["Surrogate-Control"] = []string{`max-age=60+30, content="ESI/1.0"`}
		h["Edge-Control"] = []string{"cache-maxage=2m, downstream-ttl=1m"}
		h["X-Accel-Expires"] = []string{"90"}
		return h
	}
	// says has the fields that tell somebody how long to keep the answer h.
	says := func(h http.Header) http.Header {
		h = maps.Clone(h)
		maps.DeleteFunc(h, func(name string, _ []string) bool {
			switch name {
			case "Age", "Cache-Control", "Cdn-Cache-Control", "Surrogate-Control", "Edge-Control", "X-Accel-Expires":
				return false
			}
			return true
		})
		return h
	}
	// less has those of an answer of this Age.
	less := func(age, surrogate, edge, accel string) http.Header {
		h := says(stored(t0))
		h["Age"] = []string{age}
		h["Surrogate-Control"] = []string{"max-age=" + surrogate + `, content="ESI/1.0"`}
		h["Edge-Control"] = []string{"cache-maxage=" + edge + ", downstream-ttl=1m"}
		h["X-Accel-Expires"] = []string{accel}
		return h
	}
	for _, tt := range []struct {
		name string
		// method, GET for none, and header are the request's, sent after the time later.
		method string
		header http.Header
		later  time.Duration
		// up is what the Upstream answers where it is asked.
		up     leg
		status int
		want   http.Header
	}{
		{"a hit", "", nil, 10 * time.Second, leg{}, http.StatusOK, less("10", "50+30", "110s", "80")},
		{"a hit of HEAD", http.MethodHead, nil, 10 * time.Second, leg{}, http.StatusOK, less("10", "50+30", "110s", "80")},
		{"a hit at once", "", nil, 0, leg{}, http.StatusOK, less("0", "60+30", "2m", "90")},
		{"a part", "", http.Header{"Range": {"bytes=0-3"}}, 10 * time.Second, leg{}, http.StatusPartialContent, less("10", "50+30", "110s", "80")},
		{"a client that has the answer", "", http.Header{"If-None-Match": {`"v1"`}}, 10 * time.Second, leg{}, http.StatusNotModified, func() http.Header {
			// Its caches of CDN-Cache-Control know Age, so they need no new value.
			h := less("10", "50+30", "110s", "80")
			delete(h, "Cdn-Cache-Control")
			return h
		}()},
		{"a stale hit", "", nil, 70 * time.Second, leg{}, http.StatusOK, less("70", "0+20", "50s", "20")},
		{"the stored answer in place of an error", "", nil, 100 * time.Second, leg{failed: http.StatusBadGateway}, http.StatusOK, less("100", "0+0", "20s", "0")},
		{"an answer that the Upstream confirms", "", http.Header{"Cache-Control": {"no-cache"}}, 100 * time.Second, leg{
			status: http.StatusNotModified, header: http.Header{"Etag": {`"v1"`}, "Date": {date(t0.Add(100 * time.Second))}, "Age": {"5"}},
		}, http.StatusOK, less("5", "55+30", "115s", "85")},
	} {
		t.Run(tt.name, func(t *testing.T) {
			h := newHarness(t)
			miss := h.do(h.get(nil), leg{status: http.StatusOK, header: stored(t0), body: body})
			if got, want := says(miss.header), says(stored(t0)); !equalHeader(got, want) {
				t.Errorf("the miss says %q, want %q", got, want)
			}
			h.clk.Advance(tt.later)
			// The first answer has to leave the entry as it is.
			for range 2 {
				method := tt.method
				if method == "" {
					method = http.MethodGet
				}
				o := h.do(h.request(method, "page=2", tt.header.Clone()), tt.up)
				if !o.cached || o.status != tt.status {
					t.Fatalf("%d (cached %v), want %d out of the store", o.status, o.cached, tt.status)
				}
				if got := says(o.header); !equalHeader(got, tt.want) {
					t.Errorf("the answer says %q, want %q", got, tt.want)
				}
			}
		})
	}

	t.Run("an answer that is shared", func(t *testing.T) {
		h := newHarness(t)
		ctx := context.Background()
		lead := h.get(nil)
		if r := h.f.Handle(ctx, phase.OnRequestHeaders, lead); r.Outcome != filter.Continue {
			t.Fatalf("leader %+v", r)
		}
		x := h.get(nil)
		out := h.follow(x)
		up := stored(t0)
		up["Age"] = []string{"7"}
		var lo outcome
		h.respond(ctx, lead, leg{status: http.StatusOK, header: up, body: body}, &lo)
		h.f.Finish(ctx, lead)
		o := h.finish(x, h.result(out))
		if got, want := says(o.header), less("7", "53+30", "113s", "83"); !o.cached || !equalHeader(got, want) {
			t.Errorf("the answer (cached %v) says %q, want %q", o.cached, got, want)
		}
	})
}
