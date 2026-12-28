// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

//go:build integration

package protocol

import (
	"context"
	"fmt"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/ravindu-rev/ruralz/internal/testkit/topology"
)

// unreadDoc is the document of a response whose content cannot be read whole.
const unreadDoc = "docs/architecture/03-data-plane.md#failure-semantics"

const (
	// readLimit is limits.maxResponseBodyBytes of readersBundle, and readStep
	// what the Node reserves for the first bytes of a body that it reads whole.
	readLimit = 64 << 10
	readStep  = 32 << 10
)

// contentReaders returns the Policies of readersBundle, each of which reads the
// response content of its Upstream whole, in its Filter or in its spec.when,
// under either failureMode.
func contentReaders() []string {
	return []string{"filter-closed", "filter-open", "when-closed", "when-open"}
}

// readersBundle renders a Bundle with one Upstream and one Route, under
// /<transport>/<reader>/, for each origin transport that the Node under test
// reaches and each of the contentReaders, which is a Policy of that Upstream.
// The one that reads in its Filter writes "two" for "one", and the one that
// reads in its when marks a response whose member a is "one".
func readersBundle(o *origin) []byte {
	var b strings.Builder
	b.WriteString(`apiVersion: ruralz/v1alpha1
kind: Gateway
metadata:
  name: readers
spec:
  admin:
    port: 9901
  listeners:
    - name: web
      protocol: http
      port: 8080
  limits:
    maxResponseBodyBytes: 64Ki
`)
	for _, mode := range []string{"closed", "open"} {
		fmt.Fprintf(&b, `---
apiVersion: ruralz/v1alpha1
kind: Policy
metadata: {name: filter-%[1]s}
spec:
  type: transform.response
  failureMode: %[1]s
  config:
    replace: [{pattern: one, replacement: two, literal: true}]
---
apiVersion: ruralz/v1alpha1
kind: Policy
metadata: {name: when-%[1]s}
spec:
  type: transform.response
  failureMode: %[1]s
  when: 'response.body.a == "one"'
  config:
    set: [{target: header, name: X-Read, valueExpression: '"1"'}]
`, mode)
	}
	for _, u := range upstreams() {
		if !u.served() {
			continue
		}
		for _, reader := range contentReaders() {
			fmt.Fprintf(&b, `---
apiVersion: ruralz/v1alpha1
kind: Upstream
metadata:
  name: %[1]s-%[2]s
spec:
  protocol: http
  connectTimeout: %[3]s
  endpoints:
    - address: "%[4]s"
  policies:
    - name: %[2]s
  retries:
    attempts: 0%[5]s
---
apiVersion: ruralz/v1alpha1
kind: Route
metadata:
  name: %[1]s-%[2]s
spec:
  match:
    path: {prefix: /%[1]s/%[2]s/}
  timeout: %[6]s
  upstreams:
    - name: %[1]s-%[2]s
`, u, reader, originConnectTimeout, o.addr(u), u.spec(), liveTimeout)
		}
	}
	return []byte(b.String())
}

// TestUnreadResponse checks a response whose content a Policy of its Upstream
// reads whole, in its Filter or in its spec.when, before anything goes out. One
// that comes whole passes, as the Policy leaves it. One that fails before its end
// is the problem document of that failure, whatever the failureMode of the Policy,
// and nothing of it reaches the client: 502 RZ-UP-004 where it breaks off, 502
// RZ-UP-010 past limits.maxResponseBodyBytes and 504 RZ-UP-003 past the Route
// timeout, which runs on the Node clock that the case moves.
func TestUnreadResponse(t *testing.T) {
	t.Parallel()
	top := newTopology(t)
	o := startOrigin(t, top)
	g := startNode(t, top, o, readersBundle(o))
	t.Logf("rule: %s", unreadDoc)
	const open = `{"a":"o`
	// ask makes a request, has the origin answer it with pieces, and returns a
	// function that reads what the client got.
	ask := func(ctx context.Context, t *testing.T, u upstream, reader string, pieces ...piece) func() *response {
		t.Helper()
		id := o.newCase()
		answer := g.ask(ctx, t, h1, request{Target: "/" + u.String() + "/" + reader + "/" + bDocument, Header: withCase(id)})
		for _, p := range pieces {
			if err := o.send(ctx, id, p); err != nil {
				t.Fatal(err)
			}
		}
		return answer
	}
	each := func(t *testing.T, f func(t *testing.T, get func(pieces ...piece) *response, reader string)) {
		for _, u := range upstreams() {
			for _, reader := range contentReaders() {
				t.Run(u.String()+"/"+reader, func(t *testing.T) {
					u.need(t)
					f(t, func(pieces ...piece) *response { return ask(guard(t, exchangeGuard), t, u, reader, pieces...)() }, reader)
				})
			}
		}
	}
	t.Run("whole", func(t *testing.T) {
		each(t, func(t *testing.T, get func(...piece) *response, reader string) {
			r := get(piece{text: open}, piece{text: `ne"}`, end: true})
			wantOK(t, r)
			want, read := `{"a":"two"}`, ""
			if strings.HasPrefix(reader, "when") {
				want, read = `{"a":"one"}`, "1"
			}
			if string(r.Body) != want || r.Header.Get("X-Read") != read {
				t.Errorf("the client got %q with X-Read %q, want %q with %q", r.Body, r.Header.Get("X-Read"), want, read)
			}
		})
	})
	t.Run("broken off", func(t *testing.T) {
		each(t, func(t *testing.T, get func(...piece) *response, _ string) {
			wantProblem(t, get(piece{text: open}, piece{cut: true}), http.StatusBadGateway, "RZ-UP-004")
		})
	})
	t.Run("past the limit", func(t *testing.T) {
		each(t, func(t *testing.T, get func(...piece) *response, _ string) {
			long := piece{text: open + strings.Repeat("x", 2*readLimit) + `"}`, end: true}
			wantProblem(t, get(long), http.StatusBadGateway, "RZ-UP-010")
		})
	})
	t.Run("past the timeout", func(t *testing.T) {
		needsTestClock(t)
		ctx, answers := guard(t, holdWait), map[string]func() *response{}
		for _, u := range upstreams() {
			if !u.served() {
				continue
			}
			for _, reader := range contentReaders() {
				answers[u.String()+"/"+reader] = ask(ctx, t, u, reader, piece{text: open})
			}
		}
		// A Policy reads its response once the budget holds a step for it; before,
		// the timeout would find a request without a response. Each look moves the
		// clock by a second or so, of the hour these requests have.
		for g.metrics(ctx, t).Sum("ruralz_node_buffered_bytes", nil) < float64(len(answers)*readStep) {
			select {
			case <-ctx.Done():
				t.Fatal("no Policy reads the response of its Upstream")
			case <-time.After(topology.PollInterval):
			}
		}
		if err := g.top.Advance(ctx, liveTimeout); err != nil {
			t.Fatal(err)
		}
		for name, answer := range answers {
			t.Run(name, func(t *testing.T) { wantProblem(t, answer(), http.StatusGatewayTimeout, "RZ-UP-003") })
		}
	})
}
