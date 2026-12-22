// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package crd

import (
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/ravindu-rev/ruralz/internal/config/diag"
	"github.com/ravindu-rev/ruralz/internal/control/fleet"
	"github.com/ravindu-rev/ruralz/internal/kube"
	"github.com/ravindu-rev/ruralz/pkg/config/v1alpha1"
)

// is reports whether an object's condition begins with want.
func (r *rig) is(k v1alpha1.Kind, name, typ, want string) func() bool {
	return func() bool { return strings.HasPrefix(r.api.condition(k, "shop", name, typ), want) }
}

func TestConditionsFollowTheRollout(t *testing.T) {
	// Each object gets the three conditions once its set was built, and
	// Programmed as the Rollout goes on; a write says the generation it is
	// about, and its time moves with the status alone.
	r := newRig(t, "shop: staging")
	r.environment("staging")
	r.api.put(v1alpha1.KindRoute, "shop", "orders", `{}`, "kubectl")
	r.lead()
	src := r.builds(1)[0].Source
	r.until("the conditions", r.is(v1alpha1.KindRoute, "orders", typeProgrammed, "False RolloutPending"))
	if got, want := r.api.condition(v1alpha1.KindRoute, "shop", "orders", typeAccepted), "True Accepted: "+acceptedText; got != want {
		t.Errorf("Accepted is %q, want %q", got, want)
	}
	if got, want := r.api.condition(v1alpha1.KindRoute, "shop", "orders", typeResolvedRefs), "True ResolvedRefs: "+resolvedText; got != want {
		t.Errorf("ResolvedRefs is %q, want %q", got, want)
	}
	first := r.api.object(v1alpha1.KindRoute, "shop", "orders").Conditions
	r.quiet()
	if writes, tried := r.api.count(); writes != 1 || tried != 1 {
		t.Errorf("%d of %d writes, want one for all three conditions", writes, tried)
	}

	r.rollout("staging-eu", "staging", 1, src, fleet.RolloutPaused)
	r.until("RolloutPaused", r.is(v1alpha1.KindRoute, "orders", typeProgrammed, "False RolloutPaused"))
	paused := r.api.object(v1alpha1.KindRoute, "shop", "orders").Conditions
	r.rollout("staging-eu", "staging", 1, src, fleet.RolloutComplete)
	r.until("Programmed", r.is(v1alpha1.KindRoute, "orders", typeProgrammed, "True Programmed"))
	last := r.api.object(v1alpha1.KindRoute, "shop", "orders").Conditions
	if len(last) != 3 || last[0] != first[0] || last[1] != first[1] {
		t.Errorf("conditions %+v, want the other two as they were: %+v", last, first)
	}
	if !paused[2].Since.Equal(first[2].Since) || !last[2].Since.After(paused[2].Since) || last[2].Generation != 1 {
		t.Errorf("Programmed since %v, %v, then %v at generation %d, want a time that moves with the status", first[2].Since, paused[2].Since, last[2].Since, last[2].Generation)
	}
	r.quiet()
	if writes, tried := r.api.count(); writes != 3 || tried != 3 {
		t.Errorf("%d of %d writes, want 3", writes, tried)
	}

	// What somebody else makes of them is set right.
	r.api.edit(v1alpha1.KindRoute, "shop", "orders", func(o *kube.Object) {
		o.Conditions = slices.Clone(o.Conditions)
		o.Conditions[0].Status = kube.ConditionFalse
	})
	r.until("Accepted again", r.is(v1alpha1.KindRoute, "orders", typeAccepted, "True Accepted"))
}

func TestConditionsAreAboutTheBuiltContent(t *testing.T) {
	// An object that changed since its set was taken keeps its conditions
	// until the next one is built.
	r := newRig(t, "shop: staging")
	r.environment("staging")
	r.api.put(v1alpha1.KindRoute, "shop", "orders", `{}`, "kubectl")
	r.api.put(v1alpha1.KindRoute, "shop", "pay", `{}`, "kubectl")
	r.lead()
	src := r.builds(1)[0].Source
	r.until("the conditions", r.is(v1alpha1.KindRoute, "pay", typeProgrammed, "False RolloutPending"))
	r.api.fail(errDown, v1alpha1.KindUpstream) // no set is taken meanwhile
	r.api.put(v1alpha1.KindRoute, "shop", "orders", `{"n":1}`, "kubectl")
	r.rollout("staging-eu", "staging", 1, src, fleet.RolloutComplete)
	r.until("pay to be Programmed", r.is(v1alpha1.KindRoute, "pay", typeProgrammed, "True Programmed"))
	r.quiet()
	if o := r.api.object(v1alpha1.KindRoute, "shop", "orders"); o.Conditions[2].Status != kube.ConditionFalse || o.Conditions[2].Generation != 1 {
		t.Errorf("the changed object has %+v, want what it had for generation 1", o.Conditions[2])
	}
	r.api.fail(nil)
	r.builds(2)
	r.until("generation 2", func() bool { return r.api.object(v1alpha1.KindRoute, "shop", "orders").Conditions[2].Generation == 2 })
}

func TestConditionsOfABuildThatCannotBeHad(t *testing.T) {
	// While a Revision cannot be built, new objects say so, and the others
	// keep what they have. The log holds the cause, the object does not.
	r := newRig(t, "shop: staging")
	r.environment("staging")
	r.api.put(v1alpha1.KindRoute, "shop", "orders", `{}`, "kubectl")
	r.builder.fail(errDown)
	r.lead()
	r.until("the condition", r.is(v1alpha1.KindRoute, "orders", typeProgrammed, "False RolloutPending: The Revision for Environment staging could not be built yet"))
	if o := r.api.object(v1alpha1.KindRoute, "shop", "orders"); len(o.Conditions) != 1 {
		t.Errorf("conditions %+v, want Programmed alone", o.Conditions)
	}
	r.builder.fail(nil)
	r.until("Accepted", r.is(v1alpha1.KindRoute, "orders", typeAccepted, "True Accepted"))
	r.builder.fail(errDown)
	r.api.put(v1alpha1.KindRoute, "shop", "pay", `{}`, "kubectl")
	r.until("the new object's condition", r.is(v1alpha1.KindRoute, "pay", typeProgrammed, "False RolloutPending: The Revision for Environment staging could not be built yet"))
	if o := r.api.object(v1alpha1.KindRoute, "shop", "orders"); len(o.Conditions) != 3 || o.Conditions[0].Status != kube.ConditionTrue {
		t.Errorf("conditions %+v of the object that was accepted, want it to stay so", o.Conditions)
	}
}

func TestStatusWritesThatFail(t *testing.T) {
	// A write that is refused is logged once and tried again with backoff,
	// one object a kind, while builds go on.
	r := newRig(t, "shop: staging")
	r.environment("staging")
	for i := range 5 {
		r.api.put(v1alpha1.KindRoute, "shop", fmt.Sprintf("r%d", i), `{}`, "kubectl")
	}
	r.api.put(v1alpha1.KindUpstream, "shop", "orders", `{}`, "kubectl")
	var refuse error
	r.api.refuse = func(p place, _ string) error {
		if p.plural == "routes" {
			return refuse
		}
		return nil
	}
	refuse = errors.New("the service account may not write")
	r.lead()
	r.builds(1)
	r.until("the Upstream's conditions", r.is(v1alpha1.KindUpstream, "orders", typeAccepted, "True Accepted"))
	r.until("some more attempts", func() bool { _, tried := r.api.count(); return tried >= 5 })
	r.api.mu.Lock()
	tried := slices.Clone(r.api.tried[:5])
	refuse = nil
	r.api.mu.Unlock()
	// Each pass begins after the object the last one ended at, so one that
	// always fails keeps no other waiting.
	if want := []string{"routes/shop/r0", "upstreams/shop/orders", "routes/shop/r0", "routes/shop/r1", "routes/shop/r2"}; !slices.Equal(tried, want) {
		t.Errorf("tried %v, want %v", tried, want)
	}
	if n := len(r.logs.lines("kubernetes status not written")); n != 1 {
		t.Errorf("%d records of one cause, want 1", n)
	}
	r.api.put(v1alpha1.KindRoute, "shop", "r0", `{"n":1}`, "kubectl")
	r.builds(2)
	r.until("every Route's conditions", func() bool {
		for i := range 5 {
			if !r.is(v1alpha1.KindRoute, fmt.Sprintf("r%d", i), typeAccepted, "True Accepted")() {
				return false
			}
		}
		return true
	})
}

func TestInvalidStatusKeepsNoOtherWaiting(t *testing.T) {
	// A status the API server finds invalid is that object's trouble alone.
	r := newRig(t, "shop: staging")
	r.environment("staging")
	r.api.put(v1alpha1.KindRoute, "shop", "bad", `{}`, "kubectl")
	r.api.put(v1alpha1.KindRoute, "shop", "good", `{}`, "kubectl")
	r.api.refuse = func(_ place, name string) error {
		if name == "bad" {
			return fmt.Errorf("the status of Route bad: %w", kube.ErrInvalid)
		}
		return nil
	}
	r.lead()
	r.builds(1)
	r.until("the other object's conditions", r.is(v1alpha1.KindRoute, "good", typeAccepted, "True Accepted"))
	r.until("the record of the first", func() bool { return len(r.logs.lines("kubernetes status not written")) > 0 })
	r.quiet()
	if n := len(r.logs.lines("kubernetes status not written")); n != 1 {
		t.Errorf("%d records, want 1", n)
	}
}

func TestStatusWriteToAnObjectThatChanged(t *testing.T) {
	// A write whose object changed meanwhile is made again to the object as
	// it is then, and is nothing for the log.
	r := newRig(t, "shop: staging")
	r.environment("staging")
	r.api.put(v1alpha1.KindRoute, "shop", "orders", `{}`, "kubectl")
	left := 2
	r.api.refuse = func(place, string) error {
		if left--; left >= 0 {
			return kube.ErrChanged
		}
		return nil
	}
	r.lead()
	r.builds(1)
	r.until("the conditions", r.is(v1alpha1.KindRoute, "orders", typeAccepted, "True Accepted"))
	if n := len(r.logs.lines("kubernetes status not written")); n != 0 {
		t.Errorf("%d records, want none", n)
	}
	if _, tried := r.api.count(); tried != 3 {
		t.Errorf("%d attempts, want 3", tried)
	}
}

func TestAnswerOfAWriteStandsBeforeItsEvent(t *testing.T) {
	// The object a write returns is the one known from then on: the next
	// write needs its version, and the same conditions are not written
	// twice though the watch event is under way.
	r := newRig(t, "shop: staging")
	r.environment("staging")
	r.api.mute = true
	r.api.put(v1alpha1.KindRoute, "shop", "orders", `{}`, "kubectl")
	r.lead()
	src := r.builds(1)[0].Source
	r.until("the conditions", r.is(v1alpha1.KindRoute, "orders", typeAccepted, "True Accepted"))
	r.rollout("staging-eu", "staging", 1, src, fleet.RolloutComplete)
	r.until("Programmed", r.is(v1alpha1.KindRoute, "orders", typeProgrammed, "True Programmed"))
	r.quiet()
	if writes, tried := r.api.count(); writes != 2 || tried != 2 {
		t.Errorf("%d of %d writes, want 2 of 2", writes, tried)
	}
}

func TestStatusOfManyObjects(t *testing.T) {
	// A pass writes to maxWrites objects at most and the next goes on, a
	// StatusInterval later, with the conditions of that time.
	r := newRig(t, "shop: staging")
	r.environment("staging")
	const n = 2*maxWrites + 10
	for i := range n {
		r.api.put(v1alpha1.KindRoute, "shop", fmt.Sprintf("r%03d", i), `{}`, "kubectl")
	}
	written := func() int { writes, _ := r.api.count(); return writes }
	r.lead()
	r.awaitDue(Window)
	r.clk.Advance(Window)
	// A pass that comes before the build writes nothing, and the next one
	// waits its StatusInterval too.
	for r.awaitDue(StatusInterval); written() == 0; r.awaitDue(StatusInterval) {
		r.clk.Advance(StatusInterval)
	}
	if n := written(); n != maxWrites {
		t.Errorf("%d writes in the first pass, want %d", n, maxWrites)
	}
	r.rollout("staging-eu", "staging", 1, r.builder.called()[0].Source, fleet.RolloutComplete)
	r.until("every object to be Programmed", func() bool {
		for i := range n {
			if !r.is(v1alpha1.KindRoute, fmt.Sprintf("r%03d", i), typeProgrammed, "True Programmed")() {
				return false
			}
		}
		return true
	})
	if got := written(); got != n+maxWrites {
		t.Errorf("%d writes, want %d: those of the first pass twice", got, n+maxWrites)
	}
}

func TestNacksAreLookedForWhileARolloutRuns(t *testing.T) {
	// A NACK is not committed: the conditions ask for it every NackInterval
	// while a Rollout of the set's Revision runs, and not after.
	r := newRig(t, "shop: staging")
	r.environment("staging")
	r.api.put(v1alpha1.KindRoute, "shop", "orders", `{}`, "kubectl")
	r.lead()
	src := r.builds(1)[0].Source
	r.rollout("staging-eu", "staging", 1, src, fleet.RolloutProgressing)
	r.until("the conditions", r.is(v1alpha1.KindRoute, "orders", typeProgrammed, "False RolloutPending"))
	r.live.refuse("staging-eu", "n1", "RZ-CFG-047", revisionOf("staging", src.Ref))
	r.until("NodeNack", r.is(v1alpha1.KindRoute, "orders", typeProgrammed, "False NodeNack"))
	r.rollout("staging-eu", "staging", 1, src, fleet.RolloutRolledBack)
	r.until("RolledBack", r.is(v1alpha1.KindRoute, "orders", typeProgrammed, "False RolledBack"))
	r.clk.Advance(NackInterval)
	r.wait("no timer", func() bool { return r.clk.Pending() == 0 })
}

func TestErrorsReachTheirObjects(t *testing.T) {
	// The diagnostics of a failed build become the conditions of the objects
	// they name, and the change that mends them takes them back.
	r := newRig(t, "shop: staging")
	r.environment("staging")
	r.api.put(v1alpha1.KindRoute, "shop", "orders", `{"upstream":"none"}`, "kubectl")
	r.api.put(v1alpha1.KindUpstream, "shop", "pay", `{}`, "kubectl")
	r.builder.invalid = func(_ string, c Change) diag.List {
		if !strings.Contains(string(c.Files["routes/orders.json"]), "none") {
			return nil
		}
		return diag.List{{Code: "RZ-CFG-009", Severity: diag.SeverityError, Resource: &diag.ResourceID{Kind: "Route", Name: "orders"}, Message: `Upstream "none" not found`}}
	}
	r.lead()
	r.until("RefNotFound", r.is(v1alpha1.KindRoute, "orders", typeResolvedRefs, `False RefNotFound: Environment staging: RZ-CFG-009: Upstream "none" not found`))
	r.until("the other object's conditions", r.is(v1alpha1.KindUpstream, "pay", typeProgrammed, `False RolloutPending: Environment staging keeps its Revision, the objects have errors: Route/orders: RZ-CFG-009`))
	r.clk.Advance(time.Minute)
	r.api.put(v1alpha1.KindRoute, "shop", "orders", `{"upstream":"pay"}`, "kubectl")
	r.until("ResolvedRefs", r.is(v1alpha1.KindRoute, "orders", typeResolvedRefs, "True ResolvedRefs"))
	r.until("nothing in the way", r.is(v1alpha1.KindUpstream, "pay", typeProgrammed, "False RolloutPending: The Rollouts to Environment staging are not complete"))
}
