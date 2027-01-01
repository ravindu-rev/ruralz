// Copyright 2027 Revington
// SPDX-License-Identifier: Apache-2.0

package grpc_test

import (
	"context"
	"io"
	"net/http"
	"testing"
	"time"

	"github.com/ravindu-rev/ruralz/internal/testkit/mockgrpc"
)

// hedgeAfter is the hedgeDelay of the Upstreams of these tests, and hedged the field of
// an Upstream that sets it.
const (
	hedgeAfter = 80 * time.Millisecond
	hedged     = "  retries: {attempts: 1, hedgeDelay: 80ms}\n"
)

// TestHedgedCalls: a call that the first Endpoint is slow to answer goes to a second one
// when the descriptor of its method lets it run twice. The HTTP method of the request
// that became the call, or that the call becomes, says nothing about that
// (docs/architecture/09-traffic-management-and-resilience.md "Hedging").
func TestHedgedCalls(t *testing.T) {
	for _, l := range leveledCalls() {
		t.Run(l.name, func(t *testing.T) {
			// A server holds what it gets until release. came has each attempt.
			came, release := make(chan string, 4), make(chan struct{})
			released := func(ctx context.Context, sent string) bool {
				came <- sent
				select {
				case <-release:
					return true
				case <-ctx.Done():
					return false
				}
			}
			var addresses []string
			for range 2 {
				if l.api {
					addresses = append(addresses, api(t, func(w http.ResponseWriter, r *http.Request) {
						b, _ := io.ReadAll(r.Body)
						if released(r.Context(), r.Method+" "+r.RequestURI+" "+string(b)) {
							w.Header().Set("Content-Type", mediaJSON)
							_, _ = io.WriteString(w, penReplied)
						}
					}))
					continue
				}
				addresses = append(addresses, serve(t, func(c *mockgrpc.Call) error {
					m, err := c.Recv()
					if err != nil {
						return err
					}
					if !released(c.Context(), c.Procedure+" "+string(m)) {
						return c.Context().Err()
					}
					return c.Send([]byte(item("pen", 7)))
				}).Addr())
			}
			n := l.node(t, hedged, addresses...)
			done := make(chan string, 1)
			go func() { done <- l.do(t, n) }()
			next := func(what string) {
				t.Helper()
				select {
				case got := <-came:
					if got != l.sent {
						t.Errorf("%s sent %q, want %q", what, got, l.sent)
					}
				case <-time.After(patience):
					t.Fatalf("waited %v for %s", patience, what)
				}
			}
			next("the first attempt")
			n.clk.Advance(hedgeAfter)
			attempts := 1
			if l.hedged {
				attempts = 2
				next("the hedge")
			}
			close(release)
			if got := <-done; got != l.want {
				t.Errorf("the client got %q, want %q", got, l.want)
			}
			if r := n.lastRecord(); r.Attempts != attempts {
				t.Errorf("the access record has %d attempts, want %d", r.Attempts, attempts)
			}
			if len(came) != 0 {
				t.Errorf("an Endpoint got %q too", <-came)
			}
		})
	}
}
