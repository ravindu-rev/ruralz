// Copyright 2027 Revington
// SPDX-License-Identifier: Apache-2.0

package executor

import (
	"context"
	"slices"
	"testing"

	"github.com/ravindu-rev/ruralz/internal/filter"
	"github.com/ravindu-rev/ruralz/internal/gateway/snapshot"
	"github.com/ravindu-rev/ruralz/internal/phase"
)

// withdrawFilter is a finishFilter that gives something back.
type withdrawFilter struct {
	finishFilter
	boom bool
}

func (f *withdrawFilter) Withdraw(context.Context, filter.Exchange) {
	f.ev.add(f.name + ".withdraw")
	if f.st != nil && (f.st.cur == nil || f.st.cur.Name != f.name) {
		f.t.Errorf("%s: Withdraw without Enter", f.name)
	}
	if f.boom {
		panic("withdraw exploded")
	}
}

// TestWithdraw checks an attempt of a message that leaves no trace: each Policy that ran
// gives back what it took, then each gets its Finish, in request order. None runs in
// onLog or invalidates anything, also not with a Log that comes after it, and a panic
// in one of them keeps nothing from the others.
func TestWithdraw(t *testing.T) {
	h := newHarness(t)
	fin := func(name string) finishFilter { return finishFilter{*h.filter(name, nil)} }
	on := []phase.Phase{phase.OnRequestHeaders, phase.OnLog}
	plugin := fin("plugin")
	ch := chain([]*snapshot.Policy{
		policy(spec{name: "limit", class: phase.ClassAdmission, phases: on, f: &withdrawFilter{finishFilter: fin("limit"), boom: true}}),
		policy(spec{name: "budget", class: phase.ClassAdmission, phases: on, f: &withdrawFilter{finishFilter: fin("budget")}}),
		policy(spec{name: "skipped", class: phase.ClassAdmission, phases: on, when: &constProgram{ok: false}, f: &withdrawFilter{finishFilter: fin("skipped")}}),
		policy(spec{name: "cache", class: phase.ClassCache, phases: on, f: newCacheFilter(h, nil)}),
		policy(spec{name: "audit", class: phase.ClassTransform, phases: []phase.Phase{phase.OnLog}, f: &withdrawFilter{finishFilter: fin("audit")}}),
		policy(spec{name: "plugin", class: phase.ClassCustom, phases: on, f: &plugin}),
		policy(spec{name: "up", class: phase.ClassCustom, scope: phase.ScopeUpstream, phases: on, f: &withdrawFilter{finishFilter: fin("up")}}),
	}, nil)
	r := h.e.Begin(h.st, ch, nil)
	defer r.Release()
	ctx := context.Background()
	if resp := r.Request(ctx, phase.OnRequestHeaders); resp != nil {
		t.Fatalf("onRequestHeaders = %s", got(resp))
	}
	before := len(h.ev.list())
	r.Withdraw(ctx)
	want := []string{"limit.withdraw", "budget.withdraw", "limit.finish", "budget.finish", "plugin.finish"}
	if evs := h.ev.list()[before:]; !slices.Equal(evs, want) {
		t.Errorf("Withdraw ran %v, want %v", evs, want)
	}
	before = len(h.ev.list())
	r.Withdraw(ctx)
	r.Log(ctx)
	if evs := h.ev.list()[before:]; len(evs) != 0 {
		t.Errorf("after Withdraw came %v, want nothing", evs)
	}
}

// TestWithdrawWithoutChain checks a Route without Policies.
func TestWithdrawWithoutChain(t *testing.T) {
	h := newHarness(t)
	r := h.e.Begin(h.st, nil, nil)
	defer r.Release()
	r.Withdraw(context.Background())
	if evs := h.ev.list(); len(evs) != 0 {
		t.Errorf("events %v without a Policy", evs)
	}
}

// TestLogWithdrawsNothing checks that a request which ends in Log keeps what its
// Policies took.
func TestLogWithdrawsNothing(t *testing.T) {
	h := newHarness(t)
	f := &withdrawFilter{finishFilter: finishFilter{*h.filter("limit", nil)}}
	h.fullRun(chain([]*snapshot.Policy{policy(spec{name: "limit", class: phase.ClassAdmission, phases: []phase.Phase{phase.OnRequestHeaders}, f: f})}, nil))
	if evs := h.ev.list(); slices.Contains(evs, "limit.withdraw") || !slices.Contains(evs, "limit.finish") {
		t.Errorf("events %v, want a Finish and no Withdraw", evs)
	}
}
