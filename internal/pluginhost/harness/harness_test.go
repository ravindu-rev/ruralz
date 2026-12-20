// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package harness

import (
	"context"
	"errors"
	"net/http"
	"testing"
	"time"

	"github.com/ravindu-rev/ruralz/internal/clock/clocktest"
	"github.com/ravindu-rev/ruralz/internal/errcode"
	"github.com/ravindu-rev/ruralz/internal/filter"
	"github.com/ravindu-rev/ruralz/internal/phase"
	"github.com/ravindu-rev/ruralz/internal/pluginhost"
	ht "github.com/ravindu-rev/ruralz/internal/pluginhost/pluginhosttest"
	"github.com/ravindu-rev/ruralz/internal/statestore"
	"github.com/ravindu-rev/ruralz/pkg/config/v1alpha1"
)

// fakeClock returns a harness Clock at the tests' start on a manually
// advanced base, so no limit fires unless the test advances the base.
func fakeClock() (*Clock, *clocktest.Fake) {
	start := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
	base := clocktest.New(start)
	return NewClock(start, base), base
}

// loopGuest loops forever in onRequestHeaders.
func loopGuest() []byte {
	g := ht.NewGuest()
	g.Phase("rz_on_request_headers", nil, ht.Loop(ht.BlockEmpty), ht.Br(0), ht.End(), ht.I32Const(0))
	return g.Encode()
}

// stateGuest answers 503 when its state_get of "hits" fails, else
// continues.
func stateGuest() []byte {
	g := ht.NewGuest("state_get", "response_send")
	g.Phase("rz_on_request_headers", nil,
		g.Call("state_get", g.Str("hits"), ht.I32Const(int32(ht.Scratch)), ht.I32Const(int32(ht.ScratchLen))),
		ht.I32Const(-5), ht.Op(ht.OpI32Eq), ht.If(ht.BlockEmpty),
		g.Call("response_send", ht.I32Const(503), g.Str("store down")), ht.Op(ht.OpDrop), ht.I32Const(1), ht.Op(ht.OpReturn),
		ht.End(),
		ht.I32Const(0))
	return g.Encode()
}

// callAsync makes one onRequestHeaders call on p in a goroutine.
func callAsync(t *testing.T, p *Plugin) <-chan Result {
	t.Helper()
	done := make(chan Result, 1)
	go func() {
		x := p.NewRequest(Request{})
		defer x.Finish(context.Background())
		r, err := x.Call(t.Context(), phase.OnRequestHeaders)
		if err != nil {
			r.Err = err
		}
		done <- r
	}()
	return done
}

// denyGuest answers onRequestHeaders with 403 "denied".
func denyGuest() []byte {
	g := ht.NewGuest("response_send")
	g.Phase("rz_on_request_headers", nil, ht.Check(g.Call("response_send", ht.I32Const(403), g.Str("denied")), 0), ht.I32Const(1))
	return g.Encode()
}

// TestLoadAndCall activates a guest and runs a Phase: a Respond with the
// guest's response; Finish ends the request.
func TestLoadAndCall(t *testing.T) {
	clk, _ := fakeClock()
	p, err := Load(t.Context(), Options{
		Binary: denyGuest(), Clock: clk,
		Spec: v1alpha1.PluginSpec{
			ABI: v1alpha1.PluginABIV1, Phases: []v1alpha1.Phase{v1alpha1.PhaseOnRequestHeaders},
			Capabilities: []v1alpha1.Capability{v1alpha1.CapabilityResponseSend},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer p.Close()
	x := p.NewRequest(Request{Header: http.Header{"X-A": {"b"}}})
	r, err := x.Call(t.Context(), phase.OnRequestHeaders)
	if err != nil {
		t.Fatal(err)
	}
	if r.Outcome != filter.Respond || r.Response == nil || r.Response.Status != 403 || string(r.Response.Body) != "denied" {
		t.Errorf("Call = %+v", r.Result)
	}
	x.Finish(t.Context())
	if _, err := x.Call(t.Context(), phase.OnRequestHeaders); !errors.Is(err, errNoRequest) {
		t.Errorf("a call after Finish = %v", err)
	}
}

// TestLoadRefusals: an activation refusal carries its code, as a Node's.
func TestLoadRefusals(t *testing.T) {
	clk, _ := fakeClock()
	_, err := Load(t.Context(), Options{
		Binary: denyGuest(), Clock: clk,
		Spec: v1alpha1.PluginSpec{ABI: v1alpha1.PluginABIV1, Phases: []v1alpha1.Phase{v1alpha1.PhaseOnResponse}},
	})
	if code, _ := errcode.CodeOf(err); code != "RZ-CFG-028" {
		t.Errorf("a Phase mismatch = %v, want RZ-CFG-028", err)
	}
	if _, err := Load(t.Context(), Options{}); err == nil {
		t.Error("Load without a binary succeeded")
	}
}

// TestStateStore: increments create their key with its ttl on the
// harness clock, reads see the decimal text, and injected failures fail
// the next calls in order.
func TestStateStore(t *testing.T) {
	clk, _ := fakeClock()
	s := NewStateStore(clk)
	incr := &statestore.Call{Kind: statestore.OpPluginIncr, Plugin: statestore.PluginState{Key: "k", Delta: 2, TTL: time.Second}}
	s.Consume(t.Context(), nil, []*statestore.Call{incr})
	get := &statestore.Call{Kind: statestore.OpPluginGet, Plugin: statestore.PluginState{Key: "k"}}
	s.Read(t.Context(), nil, []*statestore.Call{get})
	if incr.Plugin.N != 2 || !get.Plugin.Found || string(get.Plugin.Value) != "2" {
		t.Fatalf("incr %+v get %+v", incr.Plugin, get.Plugin)
	}
	clk.Set(clk.Now().Add(time.Second))
	if _, ok := s.Value("k"); ok {
		t.Error("the key outlived its ttl")
	}
	s.FailNext(statestore.ErrTimeout)
	failed := &statestore.Call{Kind: statestore.OpPluginGet, Plugin: statestore.PluginState{Key: "k"}}
	s.Read(t.Context(), nil, []*statestore.Call{failed})
	if failed.Err != statestore.ErrTimeout {
		t.Errorf("the injected failure = %v", failed.Err)
	}
	s.Enqueue(0, &statestore.Write{Kind: statestore.OpPluginIncr, Plugin: statestore.PluginState{Key: "w", Delta: 5}})
	if v, ok := s.Value("w"); !ok || v != 5 || s.Writes != 1 {
		t.Errorf("a post-commit increment = %d %v after %d writes", v, ok, s.Writes)
	}
}

// TestStateStoreDelay: a delayed blocking call answers once the base
// passes the delay; one whose State Store timeout is shorter fails with
// ErrTimeout at that timeout; one whose context ends first fails alike;
// without a delay it answers at once.
func TestStateStoreDelay(t *testing.T) {
	clk, base := fakeClock()
	st := NewStateStore(clk)
	read := func(timeout time.Duration) <-chan *statestore.Call {
		done := make(chan *statestore.Call, 1)
		go func() {
			c := &statestore.Call{Kind: statestore.OpPluginGet, Timeout: timeout, Plugin: statestore.PluginState{Key: "k"}}
			st.Read(t.Context(), nil, []*statestore.Call{c})
			done <- c
		}()
		return done
	}
	advance := func(d time.Duration) {
		t.Helper()
		at := base.Now().Add(d)
		if err := base.BlockUntilDue(t.Context(), at); err != nil {
			t.Fatal(err)
		}
		base.Set(at)
	}

	st.Delay(10 * time.Millisecond)
	done := read(50 * time.Millisecond)
	advance(10 * time.Millisecond)
	if c := <-done; !c.Done || c.Err != nil {
		t.Errorf("a read slower than its delay = %+v, want an answer", c)
	}
	st.Delay(80 * time.Millisecond)
	done = read(50 * time.Millisecond)
	advance(50 * time.Millisecond)
	if c := <-done; !c.Done || c.Err != statestore.ErrTimeout {
		t.Errorf("a read past its State Store timeout = %+v, want ErrTimeout", c)
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	c := &statestore.Call{Kind: statestore.OpPluginGet, Plugin: statestore.PluginState{Key: "k"}}
	st.Read(ctx, nil, []*statestore.Call{c})
	if !c.Done || c.Err != statestore.ErrTimeout {
		t.Errorf("a delayed read past its context = %+v, want ErrTimeout", c)
	}
	st.Delay(0)
	c = &statestore.Call{Kind: statestore.OpPluginGet, Plugin: statestore.PluginState{Key: "k"}}
	st.Read(t.Context(), nil, []*statestore.Call{c})
	if !c.Done || c.Err != nil {
		t.Errorf("an undelayed read = %+v, want an answer", c)
	}
}

// TestClockMovesWithItsBase: the guest time starts where NewClock puts it,
// moves with the base, jumps with Set while the base stays, and a timer at
// a guest time fires when the base reaches it.
func TestClockMovesWithItsBase(t *testing.T) {
	clk, base := fakeClock()
	start := clk.Now()
	base.Advance(time.Second)
	if got := clk.Now(); !got.Equal(start.Add(time.Second)) {
		t.Errorf("Now after the base moved 1s = %v, want %v", got, start.Add(time.Second))
	}
	guest := time.Date(2030, 1, 1, 0, 0, 0, 0, time.UTC)
	clk.Set(guest)
	if got := clk.Now(); !got.Equal(guest) || !base.Now().Equal(start.Add(time.Second)) {
		t.Errorf("after Set, Now = %v and the base %v", got, base.Now())
	}
	fired := make(chan struct{})
	clk.AfterFuncAt(guest.Add(time.Minute), func() { close(fired) })
	base.Advance(time.Minute - time.Nanosecond)
	select {
	case <-fired:
		t.Fatal("the timer fired before the guest time reached it")
	default:
	}
	base.Advance(time.Nanosecond)
	<-fired
	if d := clk.Since(guest); d != time.Minute {
		t.Errorf("Since = %v, want 1m", d)
	}
}

// TestLimitsRunOnTheBaseClock: a guest looping forever fails with
// RZ-PLG-002 once the base passes the default limits.timeout, and a State
// Store call slower than the Gateway's default State Store timeout fails
// at that timeout, as on a Node.
func TestLimitsRunOnTheBaseClock(t *testing.T) {
	clk, base := fakeClock()
	p, err := Load(t.Context(), Options{
		Binary: loopGuest(), Clock: clk,
		Spec: v1alpha1.PluginSpec{ABI: v1alpha1.PluginABIV1, Phases: []v1alpha1.Phase{v1alpha1.PhaseOnRequestHeaders}},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer p.Close()
	done := callAsync(t, p)
	at := base.Now().Add(pluginhost.DefaultTimeout)
	if err := base.BlockUntilDue(t.Context(), at); err != nil {
		t.Fatal(err)
	}
	base.Set(at)
	if r := <-done; r.Outcome != filter.CannotDecide || r.Code != pluginhost.CodeDeadline {
		t.Errorf("the looping call = %+v, want %s", r, pluginhost.CodeDeadline)
	}

	st := NewStateStore(clk)
	st.Delay(statestore.DefaultTimeout + time.Millisecond)
	sp, err := Load(t.Context(), Options{
		Binary: stateGuest(), Clock: clk, State: st,
		Spec: v1alpha1.PluginSpec{
			ABI: v1alpha1.PluginABIV1, Phases: []v1alpha1.Phase{v1alpha1.PhaseOnRequestHeaders},
			Capabilities: []v1alpha1.Capability{v1alpha1.CapabilityStateRead, v1alpha1.CapabilityResponseSend},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer sp.Close()
	done = callAsync(t, sp)
	at = base.Now().Add(statestore.DefaultTimeout)
	if err := base.BlockUntilDue(t.Context(), at); err != nil {
		t.Fatal(err)
	}
	base.Set(at)
	if r := <-done; r.Outcome != filter.Respond || r.Response == nil || r.Response.Status != 503 {
		t.Errorf("the call past the State Store timeout = %+v, want the guest's 503", r)
	}
}

// TestRandom: the stream counts up from its seed; Fail makes reads fail.
func TestRandom(t *testing.T) {
	r := NewRandom(7)
	b := make([]byte, 3)
	if _, err := r.Read(b); err != nil || b[0] != 7 || b[2] != 9 {
		t.Fatalf("Read = %v, %v", b, err)
	}
	r.Fail(errors.New("down"))
	if _, err := r.Read(b); err == nil {
		t.Error("a failed source read")
	}
}
