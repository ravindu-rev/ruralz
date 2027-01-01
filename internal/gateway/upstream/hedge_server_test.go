// Copyright 2027 Revington
// SPDX-License-Identifier: Apache-2.0

package upstream

import (
	"fmt"
	"io"
	"net/http"
	"slices"
	"testing"
	"time"

	"github.com/ravindu-rev/ruralz/internal/gateway/snapshot"
	"github.com/ravindu-rev/ruralz/internal/gateway/upstream/health"
	"github.com/ravindu-rev/ruralz/internal/telemetry/emit"
	"github.com/ravindu-rev/ruralz/internal/testkit/mockgrpc"
	"github.com/ravindu-rev/ruralz/pkg/config/v1alpha1"
)

// Tests of hedging (docs/architecture/09-traffic-management-and-resilience.md
// "Hedging") with servers on the loopback interface.

// rivals are two servers that hold the attempts of a leg until the test has one of them
// answer.
type rivals struct {
	// came gets each server that has an attempt, and left each whose attempt ended
	// before it answered.
	came, left chan int
	// answer is closed for the server that is to answer, and rest for the last part of
	// its answer.
	answer [2]chan struct{}
	rest   chan struct{}
}

func newRivals() *rivals {
	return &rivals{came: make(chan int, 4), left: make(chan int, 4), answer: [2]chan struct{}{make(chan struct{}), make(chan struct{})}, rest: make(chan struct{})}
}

// serve is the handler of server i.
func (v *rivals) serve(i int) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		v.came <- i
		select {
		case <-v.answer[i]:
			_, _ = io.WriteString(w, "one ")
			_ = http.NewResponseController(w).Flush()
			<-v.rest
			_, _ = io.WriteString(w, "two")
		case <-r.Context().Done():
			v.left <- i
		}
	}
}

// call is the one of a gRPC server.
func (v *rivals) call(i int) mockgrpc.Handler {
	return func(c *mockgrpc.Call) error {
		if _, err := c.Recv(); err != nil {
			return err
		}
		v.came <- i
		select {
		case <-v.answer[i]:
			return c.Send([]byte("order 42"))
		case <-c.Context().Done():
			v.left <- i
			return c.Context().Err()
		}
	}
}

// of returns the next server on ch.
func (v *rivals) of(t *testing.T, what string, ch <-chan int) int {
	t.Helper()
	select {
	case i := <-ch:
		return i
	case <-time.After(10 * time.Second):
		t.Fatalf("timed out waiting for %s", what)
		return 0
	}
}

// run runs the leg of o, whose hedge wins when hedge says so, and returns what it came
// to. The other server sees the end of its request before the answer is complete.
func (v *rivals) run(t *testing.T, f *fixture, up *Upstream, o *snapshot.Outbound, hedge bool) *snapshot.UpstreamResponse {
	t.Helper()
	leg := goLeg(t.Context(), up, o)
	winner := v.of(t, "the first attempt", v.came)
	f.clk.Advance(hedgeAfter)
	loser := v.of(t, "the hedge", v.came)
	if hedge {
		winner, loser = loser, winner
	}
	close(v.answer[winner])
	if got := v.of(t, "the end of the attempt that lost", v.left); got != loser {
		t.Errorf("the request at server %d ended, want the one at %d, which lost", got, loser)
	}
	close(v.rest)
	res := await(t, leg)
	if res.err != nil {
		t.Fatalf("Leg: %v", res.err)
	}
	return res.r
}

// TestHedgeCancelsLoser checks with real servers, under every version and for a call,
// that the server of the attempt that lost sees its request canceled at once, and that
// the connection of the loser serves later requests where it can.
func TestHedgeCancelsLoser(t *testing.T) {
	check := func(t *testing.T, f *fixture, met *metrics, r *snapshot.UpstreamResponse, hedge bool, body string, idle int64) {
		t.Helper()
		if got := readAll(t, r); got != body || r.Attempts != 2 {
			t.Errorf("the leg got %q after %d attempts, want %q after 2", got, r.Attempts, body)
		}
		f.m.hedges.wait()
		met.waitConnections(t, 0, idle)
		won, lost := met.hedges[emit.HedgeWon].get(), met.hedges[emit.HedgeLost].get()
		if a := met.attempts.list(); !slices.Equal(a, []string{"200"}) || won+lost != 1 || (won == 1) != hedge {
			t.Errorf("attempts %v, hedges won %d and lost %d, want the winner alone, and one hedge", a, won, lost)
		}
	}
	for _, hedge := range []bool{false, true} {
		name := "the first attempt wins"
		if hedge {
			name = "the hedge wins"
		}
		t.Run(name, func(t *testing.T) {
			eachVersion(t, nil, func(t *testing.T, v version) {
				ca, both := newCA(t), newRivals()
				one, two := newEndpoint(t, v, both.serve(0), endpointOptions{ca: ca}), newEndpoint(t, v, both.serve(1), endpointOptions{ca: ca})
				f, met := newFixture(t), newMetrics()
				u := one.upstream()
				u.Spec.Endpoints = append(u.Spec.Endpoints, v1alpha1.Endpoint{Address: two.addr})
				u.Spec.Retries = &v1alpha1.Retries{HedgeDelay: dur(hedgeAfter)}
				up := f.upstream(f.compile(one.secrets(), Config{Upstream: u, Metrics: met.m}), "orders")
				idle := int64(1)
				if multiplexed(v) {
					// The loser's stream is reset, and its connection stays.
					idle = 2
				}
				check(t, f, met, both.run(t, f, up, get(nil), hedge), hedge, "one two", idle)
			})
			t.Run("grpc", func(t *testing.T) {
				both := newRivals()
				u := grpcUpstream(grpcServer(t, mockgrpc.Config{}, both.call(0)).Addr(), grpcServer(t, mockgrpc.Config{}, both.call(1)).Addr())
				u.Spec.Retries = &v1alpha1.Retries{HedgeDelay: dur(hedgeAfter)}
				f, met := newFixture(t), newMetrics()
				c := Config{Upstream: u, Metrics: met.m}
				described(procedure)(&c)
				up := f.upstream(f.compile(nil, c), "orders")
				check(t, f, met, both.run(t, f, up, unaryCall(t, "id=42", nil), hedge), hedge, "order 42", 2)
			})
		})
	}
}

// TestHedgeOfCallHeaders checks a unary call whose response headers come before its
// message. Its attempt lasts to the end of the call, but a hedge that is not out by then
// stays, since the server works on the call. The Endpoint of a hedge is alive with the
// headers too.
func TestHedgeOfCallHeaders(t *testing.T) {
	// talk has server i send its headers when headers is closed, and its message when
	// release is.
	type talk struct{ came, headers, release chan struct{} }
	start := func(t *testing.T) (*fixture, *Upstream, [2]talk) {
		t.Helper()
		var talks [2]talk
		var hs [2]mockgrpc.Handler
		for i := range talks {
			talks[i] = talk{make(chan struct{}, 1), make(chan struct{}), make(chan struct{})}
			hs[i] = func(c *mockgrpc.Call) error {
				talks[i].came <- struct{}{}
				select {
				case <-talks[i].headers:
				case <-c.Context().Done():
					return c.Context().Err()
				}
				if err := c.SendHeader(); err != nil {
					return err
				}
				<-talks[i].release
				return c.Send(fmt.Appendf(nil, "order %d", i))
			}
		}
		srvs := grpcServers(t, hs[0], hs[1])
		u := grpcUpstream(srvs[0].Addr(), srvs[1].Addr())
		u.Spec.Retries = &v1alpha1.Retries{HedgeDelay: dur(hedgeAfter)}
		f, c := newFixture(t), Config{Upstream: u}
		described(procedure)(&c)
		return f, f.upstream(f.compile(nil, c), "orders"), talks
	}
	call := func(t *testing.T) *snapshot.Outbound { return unaryCall(t, "id=42", nil) }
	t.Run("of the first attempt", func(t *testing.T) {
		f, up, talks := start(t)
		d := &duel{fixture: f, up: up}
		ls, leg := d.watched(t.Context(), call(t))
		signaled(t, "the first attempt", talks[0].came)
		close(talks[0].headers)
		waitFor(t, "the response headers", func() bool {
			ls.hedge.mu.Lock()
			defer ls.hedge.mu.Unlock()
			return ls.hedge.ctx == nil
		})
		f.clk.Advance(10 * hedgeAfter)
		f.m.hedges.wait()
		close(talks[0].release)
		if res := await(t, leg); res.err != nil || res.r.Attempts != 1 || readAll(t, res.r) != "order 0" {
			t.Errorf("Leg = %+v, %v, want the message of the first attempt, without a hedge", res.r, res.err)
		}
		if len(talks[1].came) != 0 {
			t.Error("the other server got the call")
		}
	})
	t.Run("of the hedge", func(t *testing.T) {
		f, up, talks := start(t)
		leg := goLeg(t.Context(), up, call(t))
		signaled(t, "the first attempt", talks[0].came)
		f.clk.Advance(hedgeAfter)
		signaled(t, "the hedge", talks[1].came)
		f.clk.Advance(health.DefaultStallTimeout)
		stalled := func(i int) bool { return up.rt.tracker.Status(f.clk.Now())[i].Stalled == 1 }
		if !stalled(0) || !stalled(1) {
			t.Fatal("the attempts are not stalled without response headers for stallTimeout")
		}
		close(talks[1].headers)
		waitFor(t, "the response headers of the hedge", func() bool { return !stalled(1) })
		if !stalled(0) {
			t.Error("the headers of the hedge ended the stall of the first attempt")
		}
		close(talks[1].release)
		if res := await(t, leg); res.err != nil || res.r.Attempts != 2 || readAll(t, res.r) != "order 1" {
			t.Errorf("Leg = %+v, %v, want the message of the hedge", res.r, res.err)
		}
		if st := up.rt.tracker.Status(f.clk.Now())[0]; st.Stalled != 0 || st.Suspect || st.ConsecutiveErrors != 0 {
			t.Errorf("the Endpoint of the first attempt is %+v, want no trace of the attempt that lost", st)
		}
	})
}
