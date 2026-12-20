// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package harness

import (
	"context"
	"errors"
	"net/http"
	"testing"
	"time"

	"github.com/ravindu-rev/ruralz/internal/errcode"
	"github.com/ravindu-rev/ruralz/internal/filter"
	"github.com/ravindu-rev/ruralz/internal/phase"
	ht "github.com/ravindu-rev/ruralz/internal/pluginhost/pluginhosttest"
	"github.com/ravindu-rev/ruralz/internal/statestore"
	"github.com/ravindu-rev/ruralz/pkg/config/v1alpha1"
)

// denyGuest answers onRequestHeaders with 403 "denied".
func denyGuest() []byte {
	g := ht.NewGuest("response_send")
	g.Phase("rz_on_request_headers", nil, ht.Check(g.Call("response_send", ht.I32Const(403), g.Str("denied")), 0), ht.I32Const(1))
	return g.Encode()
}

// TestLoadAndCall activates a guest and runs a Phase: a Respond with the
// guest's response; Finish ends the request.
func TestLoadAndCall(t *testing.T) {
	p, err := Load(t.Context(), Options{
		Binary: denyGuest(),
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
	_, err := Load(t.Context(), Options{
		Binary: denyGuest(),
		Spec:   v1alpha1.PluginSpec{ABI: v1alpha1.PluginABIV1, Phases: []v1alpha1.Phase{v1alpha1.PhaseOnResponse}},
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
	clk := NewClock(time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC))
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

// TestRandom: the stream counts up from its seed; Fail makes reads fail.
// TestStateStoreDelay: a delayed blocking call fails with ErrTimeout when
// its context ends first; without a delay it answers.
func TestStateStoreDelay(t *testing.T) {
	clk := NewClock(time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC))
	st := NewStateStore(clk)
	st.Delay(time.Hour)
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	call := &statestore.Call{Kind: statestore.OpPluginGet, Plugin: statestore.PluginState{Key: "k"}}
	st.Read(ctx, nil, []*statestore.Call{call})
	if !call.Done || call.Err != statestore.ErrTimeout {
		t.Errorf("a delayed read past its context = %+v, want ErrTimeout", call)
	}
	st.Delay(0)
	call = &statestore.Call{Kind: statestore.OpPluginGet, Plugin: statestore.PluginState{Key: "k"}}
	st.Read(t.Context(), nil, []*statestore.Call{call})
	if !call.Done || call.Err != nil {
		t.Errorf("an undelayed read = %+v, want an answer", call)
	}
}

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
