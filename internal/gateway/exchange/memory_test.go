// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package exchange

import (
	"context"
	"errors"
	"io"
	"net/http"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"

	"github.com/ravindu-rev/ruralz/internal/cel/celtest"
	"github.com/ravindu-rev/ruralz/internal/expr"
	"github.com/ravindu-rev/ruralz/internal/filter"
	"github.com/ravindu-rev/ruralz/internal/gateway/body"
	"github.com/ravindu-rev/ruralz/internal/gateway/snapshot"
	"github.com/ravindu-rev/ruralz/internal/phase"
	"github.com/ravindu-rev/ruralz/internal/telemetry/emit"
	"github.com/ravindu-rev/ruralz/internal/testkit/allocs"
)

// Tests for the memory of the bodies that an exchange decodes and that Filters
// write: it is reserved before it is taken, at the size that it really has, and
// goes back with the request (docs/architecture/02-configuration-model.md "Body
// buffering and limits").

// place is a message whose body Policies read, decode and write.
type place struct {
	name string
	// open returns the Exchange of a Filter that acts on the message, whose body
	// is text, and end, which ends the request with everything that it holds.
	open func(t *testing.T, f *fixture, limit int64, text string) (x filter.Exchange, end func())
}

// places returns the four messages.
func places() []place {
	begin := func(f *fixture, limit int64, text string, needs snapshot.BodyNeeds) *Request {
		x := f.pool.Get()
		r := serverRequest(http.MethodPost, "/v1/orders", text, jsonHeader())
		st := start("/v1/orders")
		st.Limits = snapshot.Limits{MaxRequestBodyBytes: limit, MaxResponseBodyBytes: limit}
		x.Begin(r, st)
		x.SetRoute(testRoute("orders", needs), nil)
		return x
	}
	policy := testPolicy("p", 0, phase.ClassTransform, phase.ScopeRoute, 0)
	return []place{
		{"request", func(t *testing.T, f *fixture, limit int64, text string) (filter.Exchange, func()) {
			x := begin(f, limit, text, snapshot.BodyNeeds{RequestGate: true})
			if err := x.PrepareBody(t.Context()); err != nil {
				t.Fatal(err)
			}
			x.Enter(policy, phase.OnRequestBody, nil)
			return x.Exchange(), func() { f.pool.Put(x) }
		}},
		{"response", func(_ *testing.T, f *fixture, limit int64, text string) (filter.Exchange, func()) {
			x := begin(f, limit, "", snapshot.BodyNeeds{ResponseGate: true})
			h, b := arrived(text)
			x.SetResponse(&snapshot.UpstreamResponse{Status: http.StatusOK, Header: h, Body: b, Upstream: "orders"})
			x.Enter(policy, phase.OnResponse, nil)
			return x.Exchange(), func() { f.pool.Put(x) }
		}},
		{"leg request", func(t *testing.T, f *fixture, limit int64, text string) (filter.Exchange, func()) {
			x := begin(f, limit, text, snapshot.BodyNeeds{RequestGate: true})
			if err := x.PrepareBody(t.Context()); err != nil {
				t.Fatal(err)
			}
			l := x.Leg("orders", "")
			l.SetLeg(&filter.Leg{Upstream: "orders", Attempt: 1, Request: outRequest(t, x, "")})
			l.Enter(legPolicy(), phase.OnUpstreamRequest, nil)
			return l.Exchange(), func() { l.Release(); f.pool.Put(x) }
		}},
		{"leg response", func(t *testing.T, f *fixture, limit int64, text string) (filter.Exchange, func()) {
			x := begin(f, limit, "", snapshot.BodyNeeds{})
			l := x.Leg("orders", "")
			h, b := arrived(text)
			resp := &http.Response{StatusCode: http.StatusOK, Header: h, Body: b, ContentLength: int64(len(text))}
			l.SetLeg(&filter.Leg{Upstream: "orders", Attempt: 1, Response: resp})
			l.Enter(legPolicy(), phase.OnUpstreamResponseBody, nil)
			return l.Exchange(), func() {
				l.Release()
				if err := resp.Body.Close(); err != nil {
					t.Error(err)
				}
				f.pool.Put(x)
			}
		}},
	}
}

// arrived returns the header section and the body of a response with the JSON
// text.
func arrived(text string) (http.Header, io.ReadCloser) {
	h := jsonHeader()
	h.Set("Content-Length", strconv.Itoa(len(text)))
	return h, &closeBody{Reader: strings.NewReader(text)}
}

// measured returns a fixture over a budget of total bytes that records what is
// reserved, and compares it with the heap in use.
func measured(t *testing.T, total int64) (*fixture, *allocs.Gauge[emit.Stripe]) {
	t.Helper()
	g := &allocs.Gauge[emit.Stripe]{}
	bud := body.NewBudget(total, g)
	dec := &countingDecoder{d: celtest.Compiler(t)}
	return &fixture{pool: NewPool(Deps{Budget: bud, Decoder: dec}), bud: bud, dec: dec}, g
}

// oneMemberObjects returns an array of n objects with one member, the JSON whose
// values take the most memory for each byte of the text.
func oneMemberObjects(n int) string {
	return `[` + strings.Repeat(`{"a":1},`, n-1) + `{"a":1}]`
}

// TestDecodeReservesFirst: a body is decoded, in each place where one is, into
// memory that is reserved before it is taken, so the heap never holds more than the
// budget gave out. Where the budget has no room the decode ends with ErrBudget and
// took no more than there was; whatever ends it, the request leaves nothing behind.
func TestDecodeReservesFirst(t *testing.T) {
	if raceEnabled {
		t.Skip("the race detector changes what allocations take")
	}
	const (
		mib   = 1 << 20
		limit = 4 * mib
		// beside is what a request has beside what is reserved for its body: its
		// header, its views and the state of a leg.
		beside = 4 << 10
	)
	text := oneMemberObjects(32 << 10)
	digits := `[` + strings.Repeat("1,", mib) + `1]`
	tests := []struct {
		name string
		text string
		// total is the budget, a quarter of which gates cannot take.
		total int64
		err   error
		// least is the least that was reserved at the peak, in parts of the text.
		least int64
	}{
		{name: "with room", text: text, total: 64 * mib, least: 46},
		{name: "without room", text: text, total: 8 * mib, err: filter.ErrBudget},
		{name: "with room for the body alone", text: text, total: mib, err: filter.ErrBudget},
		{name: "over the decoded limit", text: digits, total: 64 * mib, err: filter.ErrTooLarge},
		{name: "an error in the last byte", text: text[:len(text)-1] + "}", total: 64 * mib, err: filter.ErrInvalidJSON, least: 46},
	}
	defer runtime.GOMAXPROCS(runtime.GOMAXPROCS(1))
	for _, p := range places() {
		for _, tt := range tests {
			t.Run(p.name+" "+tt.name, func(t *testing.T) {
				f, g := measured(t, tt.total)
				x, end := p.open(t, f, limit, tt.text)
				if _, err := x.Message().Body(t.Context()); err != nil {
					t.Fatal(err)
				}
				raw := f.bud.Used()
				g.Watch()
				v, err := x.Message().Decoded(t.Context())
				if !errors.Is(err, tt.err) || (err == nil) != (tt.err == nil) {
					t.Fatalf("Decoded = %v, want %v", err, tt.err)
				}
				if (v != nil) != (err == nil) {
					t.Errorf("Decoded = %v with %v", v, err)
				}
				if g.Heap.Over > beside {
					t.Errorf("the heap was %d bytes above what was reserved", g.Heap.Over)
				}
				g.Heap = nil
				if room := tt.total * 3 / 4; g.Peak > room {
					t.Errorf("reserved %d bytes, more than the %d there were", g.Peak, room)
				}
				if least := tt.least * int64(len(tt.text)); g.Peak-raw < least {
					t.Errorf("reserved %d bytes at most, want %d or more", g.Peak-raw, least)
				}
				if err != nil && f.bud.Used() != raw {
					t.Errorf("%d bytes stay reserved, want the body's %d", f.bud.Used(), raw)
				}
				runtime.KeepAlive(tt.text)
				end()
				if f.bud.Used() != 0 || g.Reserved != 0 {
					t.Errorf("%d bytes left reserved", f.bud.Used())
				}
			})
		}
	}
}

// TestDecodeOfCanceledRequest: a request whose client left while its body was read
// or decoded leaves nothing reserved.
func TestDecodeOfCanceledRequest(t *testing.T) {
	for _, p := range places() {
		t.Run(p.name, func(t *testing.T) {
			f, g := measured(t, 64<<20)
			x, end := p.open(t, f, 1<<20, oneMemberObjects(1<<10))
			ctx, cancel := context.WithCancel(t.Context())
			cancel()
			if _, err := x.Message().Decoded(ctx); err != nil && !errors.Is(err, context.Canceled) {
				t.Errorf("Decoded = %v", err)
			}
			end()
			if f.bud.Used() != 0 || g.Reserved != 0 {
				t.Errorf("%d bytes left reserved", f.bud.Used())
			}
		})
	}
}

// TestReservedBodyPasses: a body that a Filter wrote into memory it had reserved
// takes that reservation over in each place, and goes with the message: with the
// request, or with the response that streams on after its leg.
func TestReservedBodyPasses(t *testing.T) {
	const size = 5 * body.Increment
	for _, p := range places() {
		t.Run(p.name, func(t *testing.T) {
			f, g := measured(t, 1<<20)
			x, end := p.open(t, f, 1<<20, `{"a":1}`)
			m := x.Message()
			if _, err := m.Body(t.Context()); err != nil {
				t.Fatal(err)
			}
			raw := f.bud.Used()
			if err := x.Reserve(size + 100); err != nil {
				t.Fatal(err)
			}
			b := make([]byte, size)
			g.Peak = 0
			if err := m.SetReservedBody(t.Context(), b, size); err != nil {
				t.Fatal(err)
			}
			if most := raw + size + 2*body.Increment; g.Peak > most {
				t.Errorf("reserved %d bytes at most, want %d: the body counts once", g.Peak, most)
			}
			if got, err := m.Body(t.Context()); err != nil || &got[0] != &b[0] || len(got) != size {
				t.Errorf("Body = %d bytes, %v, want the one that was set", len(got), err)
			}
			x.Release(100)
			// The old body of the client's request stays for the next attempt.
			want := int64(size)
			if p.name == "leg request" {
				want += raw
			}
			if f.bud.Used() != want {
				t.Errorf("%d bytes reserved for a body of %d", f.bud.Used(), want)
			}
			end()
			if f.bud.Used() != 0 {
				t.Errorf("%d bytes left reserved", f.bud.Used())
			}
		})
	}
}

// TestReservedBodyRefused: a message that takes no body leaves the reservation to
// the Filter that made it.
func TestReservedBodyRefused(t *testing.T) {
	f, _ := measured(t, 1<<20)
	x := f.gatedRequest(t, `{"a":1}`, jsonHeader())
	x.Enter(testPolicy("p", 0, phase.ClassTransform, phase.ScopeRoute, 0), phase.OnRequestHeaders, nil)
	v := x.Exchange()
	if err := v.Reserve(100); err != nil {
		t.Fatal(err)
	}
	used := f.bud.Used()
	if err := v.Message().SetReservedBody(context.Background(), make([]byte, 100), 100); !errors.Is(err, filter.ErrNotAvailable) {
		t.Errorf("SetReservedBody = %v, want ErrNotAvailable", err)
	}
	if f.bud.Used() != used || x.acct.Charged() != 100 {
		t.Errorf("%d bytes reserved, %d of them the Filter's; want %d and 100", f.bud.Used(), x.acct.Charged(), used)
	}
	v.Release(100)
	f.pool.Put(x)
	if f.bud.Used() != 0 {
		t.Errorf("%d bytes left reserved", f.bud.Used())
	}
}

// TestAnswerOutlivesItsLeg: what a leg's Filter reserved for a response that it made
// stays with the request when the leg ends, since the response does, and nothing
// else of the leg does. A leg that no Filter answered gives everything back.
func TestAnswerOutlivesItsLeg(t *testing.T) {
	const size = 3 * body.Increment
	for _, tt := range []struct {
		name string
		// do is what the Policies of the leg do beside a reservation of size bytes.
		do   func(t *testing.T, l snapshot.RequestState, p *snapshot.Policy)
		want int64
	}{
		{"answered", func(_ *testing.T, l snapshot.RequestState, p *snapshot.Policy) {
			l.RecordShortCircuit(p, phase.OnUpstreamRequest, http.StatusOK)
		}, size},
		{"answered after another Policy wrote the body and read it", func(t *testing.T, l snapshot.RequestState, p *snapshot.Policy) {
			m := l.Exchange().Message()
			if err := m.SetBody(t.Context(), []byte(oneMemberObjects(20))); err != nil {
				t.Fatal(err)
			}
			if v, err := m.Decoded(t.Context()); v == nil || err != nil {
				t.Fatalf("Decoded = %v, %v", v, err)
			}
			l.RecordShortCircuit(p, phase.OnUpstreamRequest, http.StatusOK)
		}, size},
		{"an answer that went to nobody", func(_ *testing.T, l snapshot.RequestState, p *snapshot.Policy) {
			l.RecordShortCircuit(p, phase.OnUpstreamRequest, http.StatusOK)
			l.DropShortCircuit()
		}, 0},
		{"not answered", func(*testing.T, snapshot.RequestState, *snapshot.Policy) {}, 0},
	} {
		t.Run(tt.name, func(t *testing.T) {
			f, _ := measured(t, 64<<20)
			x := f.gatedRequest(t, `{"a":1}`, jsonHeader())
			raw := f.bud.Used()
			// Two legs at once, as the steps of an aggregate are.
			var wg sync.WaitGroup
			for range 2 {
				p, l := legPolicy(), x.Leg("orders", "s")
				l.SetLeg(&filter.Leg{Upstream: "orders", Attempt: 1, Request: outRequest(t, x, "")})
				l.Enter(p, phase.OnUpstreamRequest, nil)
				if err := l.Exchange().Reserve(size); err != nil {
					t.Fatal(err)
				}
				tt.do(t, l, p)
				wg.Go(l.Release)
			}
			wg.Wait()
			if got := f.bud.Used() - raw; got != 2*tt.want {
				t.Errorf("%d bytes stay reserved after the legs, want %d", got, 2*tt.want)
			}
			f.pool.Put(x)
			if f.bud.Used() != 0 {
				t.Errorf("%d bytes left reserved", f.bud.Used())
			}
		})
	}
}

// TestAnswerAfterItsRequest: a leg that ends after its request was put back leaves
// nothing with the next one.
func TestAnswerAfterItsRequest(t *testing.T) {
	f, _ := measured(t, 1<<20)
	x := f.gatedRequest(t, `{"a":1}`, jsonHeader())
	p, l := legPolicy(), x.Leg("orders", "")
	l.Enter(p, phase.OnUpstreamRequest, nil)
	if err := l.Exchange().Reserve(100); err != nil {
		t.Fatal(err)
	}
	l.RecordShortCircuit(p, phase.OnUpstreamRequest, http.StatusOK)
	f.pool.Put(x)
	l.Release()
	if f.bud.Used() != 0 {
		t.Errorf("%d bytes left reserved", f.bud.Used())
	}
}

// keeper is the decoded request of a protocol that keeps what it has read of a body.
type keeper struct {
	bud *body.Budget
	// held is reserved for that.
	held int64
	// gone names the bodies that were let go of, and used is what was reserved at the
	// last of them.
	gone []string
	used int64
}

// LetGo implements snapshot.Keeper.
func (k *keeper) LetGo(b expr.Budget, response bool) {
	name := "request"
	if response {
		name = "response"
	}
	k.gone, k.used = append(k.gone, name), k.bud.Used()
	b.Release(k.held)
	k.held = 0
}

// TestReplacedBodyIsLetGo: before the bytes of a body go back to the budget, since a
// Policy has replaced it or the whole response, the decoded request of the Route's
// protocol drops what it has read of it and what is reserved for that. The body that
// one attempt sends is no body of the client.
func TestReplacedBodyIsLetGo(t *testing.T) {
	const size, held = 5 * body.Increment, 3 * body.Increment
	set := func(t *testing.T, x filter.Exchange) {
		if err := x.Message().SetBody(t.Context(), []byte("new")); err != nil {
			t.Fatal(err)
		}
	}
	for _, tt := range []struct {
		name string
		ph   phase.Phase
		do   func(t *testing.T, x filter.Exchange)
		gone []string
		// left is what is reserved in the end.
		left int64
	}{
		{"request body", phase.OnRequestBody, set, []string{"request"}, body.Increment},
		{"response body", phase.OnResponse, set, []string{"response"}, body.Increment},
		{"response", phase.OnResponse, func(_ *testing.T, x filter.Exchange) {
			x.ReplaceResponse(&filter.Response{Status: http.StatusBadGateway})
		}, []string{"response"}, 0},
		{"attempt", phase.OnUpstreamRequest, set, nil, size + held + body.Increment},
	} {
		t.Run(tt.name, func(t *testing.T) {
			f, _ := measured(t, 1<<20)
			payload := strings.Repeat("x", size)
			k := &keeper{bud: f.bud, held: held}
			sent := ""
			if tt.ph != phase.OnResponse {
				sent = payload
			}
			rt := testRoute("r", snapshot.BodyNeeds{RequestGate: true, ResponseGate: true})
			x := f.routed(serverRequest(http.MethodPost, "/", sent, nil), rt)
			x.limits.MaxRequestBodyBytes, x.limits.MaxResponseBodyBytes = size, size
			if err := x.PrepareBody(t.Context()); err != nil {
				t.Fatal(err)
			}
			if tt.ph == phase.OnResponse {
				u, _ := upstreamReply(http.StatusOK, payload)
				x.SetResponse(u)
				if err := x.GateResponse(t.Context()); err != nil {
					t.Fatal(err)
				}
			}
			x.SetProtocol(k)
			if err := x.acct.Reserve(held); err != nil {
				t.Fatal(err)
			}
			if tt.ph == phase.OnUpstreamRequest {
				l := x.Leg("orders", "")
				l.SetLeg(&filter.Leg{Upstream: "orders", Attempt: 1, Request: outRequest(t, x, "")})
				l.Enter(legPolicy(), tt.ph, nil)
				tt.do(t, l.Exchange())
				defer l.Release()
			} else {
				x.Enter(testPolicy("p", 0, phase.ClassTransform, phase.ScopeRoute, 0), tt.ph, nil)
				tt.do(t, x.Exchange())
			}
			if !slices.Equal(k.gone, tt.gone) || len(k.gone) > 0 && k.used < size+held {
				t.Errorf("let go of %v with %d bytes reserved, want %v with %d at least", k.gone, k.used, tt.gone, size+held)
			}
			if f.bud.Used() != tt.left {
				t.Errorf("%d bytes stay reserved, want %d", f.bud.Used(), tt.left)
			}
		})
	}
}
