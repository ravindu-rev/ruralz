// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package handler

import (
	"context"
	"net/http"
	"sync"
	"testing"
	"time"

	"github.com/ravindu-rev/ruralz/internal/filter"
	"github.com/ravindu-rev/ruralz/internal/gateway/handler/handlertest"
	"github.com/ravindu-rev/ruralz/internal/gateway/retire"
	"github.com/ravindu-rev/ruralz/internal/gateway/snapshot"
	"github.com/ravindu-rev/ruralz/internal/goroutine/goroutinetest"
)

// Tests for what a request leaves to the goodbye of its Upstream
// (docs/architecture/07-multi-protocol.md "The leg to a grpc Upstream").

// goodbye is a snapshot.Goodbye that ends when a test says so, or when it is cut.
type goodbye struct {
	once sync.Once
	over chan struct{}
	cut  chan struct{}
}

func newGoodbye() *goodbye { return &goodbye{over: make(chan struct{}), cut: make(chan struct{})} }

func (g *goodbye) Done() <-chan struct{} { return g.over }

func (g *goodbye) Cut() {
	g.once.Do(func() {
		close(g.cut)
		close(g.over)
	})
}

func (g *goodbye) end() { g.once.Do(func() { close(g.over) }) }

// wasCut reports whether the goodbye was cut short.
func (g *goodbye) wasCut() bool {
	select {
	case <-g.cut:
		return true
	default:
		return false
	}
}

// parting serves a session, if long says so, and leaves g behind.
func parting(t *testing.T, g snapshot.Goodbye, long bool) handlertest.ServerFunc {
	return func(ctx context.Context, c snapshot.Call) {
		if long {
			if err := c.LongLived(snapshot.LongLived{Stays: true}); err != nil {
				t.Errorf("LongLived: %v", err)
			}
		}
		c.Refuse(ctx, &filter.Response{Status: http.StatusNoContent})
		c.Answer(ctx)
		c.Outlast(g)
	}
}

// holds fails the test unless the Node counts that many units, long-lived ones among
// them, and pins of s.
func (k *kit) holds(s *snapshot.Snapshot, units, long, pinned int64) {
	k.t.Helper()
	if u, l, p := k.units.InUse(), k.units.LongLived(), pins(s); u != units || l != long || p != pinned {
		k.t.Errorf("%d units, %d of them long-lived, and %d pins, want %d, %d and %d", u, l, p, units, long, pinned)
	}
}

// released waits until nothing of the requests on s is held any more.
func (k *kit) released(s *snapshot.Snapshot) {
	k.t.Helper()
	within(k.t, "the end of the goodbye to give everything back", func() bool { return k.units.InUse() == 0 && pins(s) == 0 })
	k.holds(s, 0, 0, 0)
}

// within waits until cond holds.
func within(t *testing.T, what string, cond func() bool) {
	t.Helper()
	for end := time.Now().Add(10 * time.Second); !cond(); time.Sleep(time.Millisecond) {
		if time.Now().After(end) {
			t.Errorf("waited in vain for %s", what)
			return
		}
	}
}

// TestOutlast: a request that is over for its client leaves its in-flight unit, its
// place in the share of long-lived operations and a pin to the goodbye of its Upstream,
// until that ends. The requests that follow, on the same state of the pool, are counted
// for themselves.
func TestOutlast(t *testing.T) {
	for name, long := range map[string]bool{"a request": false, "a long-lived operation": true} {
		t.Run(name, func(t *testing.T) {
			k := newKit(t)
			g := newGoodbye()
			s := k.publish(handlertest.Spec{Routes: []handlertest.Route{
				sessionRoute(parting(t, g, long)),
				at("plain", 0, ok()),
			}})
			share := int64(0)
			if long {
				share = 1
			}
			if res := k.get("/pkg.Service/Method"); res.Code != http.StatusNoContent {
				t.Fatalf("status = %d, want 204", res.Code)
			}
			if len(k.alog.Records()) != 1 {
				t.Error("the request is not over for the access log")
			}
			k.holds(s, 1, share, 1)
			for range 3 {
				if res := k.get("/plain"); res.Code != http.StatusOK {
					t.Fatalf("status = %d, want 200", res.Code)
				}
				k.holds(s, 1, share, 1)
			}
			g.end()
			k.released(s)
			if g.wasCut() {
				t.Error("the goodbye was cut")
			}
		})
	}
}

// faultyGoodbye is a goodbye whose end cannot be waited for.
type faultyGoodbye struct{ *goodbye }

func (faultyGoodbye) Done() <-chan struct{} {
	goroutinetest.Panic()
	return nil
}

// TestOutlastFault: a panic behind the end of a request is logged like one of the
// request, and everything comes back.
func TestOutlastFault(t *testing.T) {
	k := newKit(t)
	s := k.publish(handlertest.Spec{Routes: []handlertest.Route{sessionRoute(parting(t, faultyGoodbye{newGoodbye()}, true))}})
	if res := k.get("/"); res.Code != http.StatusNoContent {
		t.Fatalf("status = %d, want 204", res.Code)
	}
	k.released(s)
	within(t, "the line of the fault", func() bool { return k.logs.has("request handling panic recovered") })
	if !k.logs.has(goroutinetest.Place) || !k.logs.has("listener="+handlertest.ListenerName) || k.logs.has(goroutinetest.Value) {
		t.Error("the log has not the stack of the goroutine and the listener, or it has the text of the panic")
	}
}

// TestOutlastOver: a goodbye that has ended by the time that the request leaves it
// behind holds nothing.
func TestOutlastOver(t *testing.T) {
	k := newKit(t)
	g := newGoodbye()
	g.end()
	s := k.publish(handlertest.Spec{Routes: []handlertest.Route{sessionRoute(parting(t, g, true))}})
	k.get("/")
	k.released(s)
}

// TestOutlastIsCut: the end of the grace period and the Drain deadline cut the goodbye,
// whether they come while it goes on or before the request leaves it behind, and
// everything it holds goes back.
func TestOutlastIsCut(t *testing.T) {
	for name, end := range map[string]func(k *kit){
		"the Drain deadline": func(k *kit) { k.ended(k.t.Context()) },
		"the end of the grace period": func(k *kit) {
			// Each of the snapshots behind it is in use, so the first one is one too many.
			for range retire.DefaultK + 1 {
				s := k.publish(handlertest.Spec{Routes: []handlertest.Route{at("plain", 0, ok())}})
				rec := &snapshot.PinnedRequest{Cancel: func() {}}
				k.holder.Pin(0, rec)
				k.t.Cleanup(func() { k.holder.Unpin(s, 0, rec) })
			}
			k.clk.Advance(retire.DefaultGrace)
		},
	} {
		for _, late := range []bool{false, true} {
			when := ", while it goes on"
			if late {
				when = ", before it is left behind"
			}
			t.Run(name+when, func(t *testing.T) {
				k := newKit(t)
				ctx, cancel := context.WithCancel(context.Background())
				retired := make(chan struct{})
				go func() {
					defer close(retired)
					_ = k.holder.Run(ctx)
				}()
				defer func() {
					cancel()
					<-retired
				}()
				g := newGoodbye()
				s := k.publish(handlertest.Spec{Routes: []handlertest.Route{sessionRoute(func(ctx context.Context, c snapshot.Call) {
					if late {
						end(k)
						within(t, "the request to be ended", func() bool { return c.Ended() != "" })
					}
					parting(t, g, false)(ctx, c)
				})}})
				k.get("/")
				if !late {
					k.holds(s, 1, 0, 1)
					end(k)
				}
				select {
				case <-g.cut:
				case <-time.After(10 * time.Second):
					t.Fatal("the goodbye goes on")
				}
				k.released(s)
			})
		}
	}
}

// TestOutlastInternal: an internal request leaves its own unit and a pin of its own to
// the goodbye, which may outlast the client's request that it was made for.
func TestOutlastInternal(t *testing.T) {
	k := newKit(t)
	g := newGoodbye()
	d := &dispatcher{reqs: []filter.InternalRequest{get("orders", "/orders")}}
	tool := toolRoute("orders", "/orders", nil)
	served := callRoute(parting(t, g, true))
	tool.Protocol, tool.Calls = served.Protocol, served.Calls
	s := k.publish(handlertest.Spec{Routes: []handlertest.Route{callerRoute(d, anyone("orders")), tool}})
	k.call()
	if r := d.one(t); r.Status != http.StatusNoContent {
		t.Errorf("the internal request got %d, want 204", r.Status)
	}
	k.holds(s, 1, 1, 1)
	g.end()
	k.released(s)
}
