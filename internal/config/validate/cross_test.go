// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package validate

import (
	"fmt"
	"math/rand/v2"
	"slices"
	"strings"
	"testing"

	"github.com/ravindu-rev/ruralz/internal/config/diag"
	"github.com/ravindu-rev/ruralz/internal/config/hub"
	"github.com/ravindu-rev/ruralz/internal/routematch"
	"github.com/ravindu-rev/ruralz/pkg/config/v1alpha1"
)

// typedResource returns a hub resource without a tree whose start is line
// in file f.yaml, so a finding's line names the resource.
func typedResource(k v1alpha1.Kind, name string, obj any, line int) *hub.Resource {
	return &hub.Resource{
		ID: hub.ID{Kind: k, Name: name}, Object: obj,
		Source: hub.Source{File: "f.yaml", Start: diag.Location{File: "f.yaml", Line: line, Column: 1}},
	}
}

// effectivePlaces is the oracle's set of what a Route is on: the event sources
// that a Route with a topic names and the Gateway has, or the listeners that take
// what it matches, messages for a topic and requests for any other, which are
// those it names, or all of them without a list. Without a Gateway every named
// listener counts, and a Route without a list is on "every listener" (all).
func effectivePlaces(rt *v1alpha1.Route, gw *v1alpha1.Gateway) (set []string, all bool) {
	messages := rt.Spec.Match.Topic != ""
	if messages && len(rt.Spec.EventSources) > 0 {
		for _, name := range rt.Spec.EventSources {
			if gw != nil && slices.ContainsFunc(gw.Spec.EventSources, func(s v1alpha1.EventSource) bool { return s.Name == name }) {
				set = append(set, "event source "+name)
			}
		}
		return set, false
	}
	if gw == nil {
		for _, name := range rt.Spec.Listeners {
			set = append(set, "listener "+name)
		}
		return set, len(rt.Spec.Listeners) == 0
	}
	for _, l := range gw.Spec.Listeners {
		if (l.Protocol == "mqtt" || l.Protocol == "mqtts") == messages && (len(rt.Spec.Listeners) == 0 || slices.Contains(rt.Spec.Listeners, l.Name)) {
			set = append(set, "listener "+l.Name)
		}
	}
	return set, false
}

// TestCheckMatchesMatchesOracle: on generated Bundles, with and without a
// Gateway, checkMatches reports exactly the Routes the quadratic
// definition reports (equal routematch.MatchKey, a common listener that takes
// what they match or a common event source), each against the earliest such Route,
// in one linear pass.
func TestCheckMatchesMatchesOracle(t *testing.T) {
	rng := rand.New(rand.NewPCG(3, 4)) //nolint:gosec // G404: a fixed seed makes the generated Bundles the same on every run.
	matches := []v1alpha1.RouteMatch{
		{Path: &v1alpha1.PathMatch{Prefix: "/a"}},
		{Path: &v1alpha1.PathMatch{Prefix: "/a/./"}, Methods: nil},
		{Hosts: []string{"x.example"}, Path: &v1alpha1.PathMatch{Prefix: "/a"}},
		{Hosts: []string{"X.Example."}, Path: &v1alpha1.PathMatch{Prefix: "/a"}},
		{Methods: []string{"GET"}},
		{Topic: "a/{b}"},
		{Topic: "a/{c}"},
		{Topic: "a/{c...}"},
	}
	// A name that a listener and an event source have is two places.
	names, sources := []string{"a", "b", "c", "zz"}, []string{"a", "s", "zz"}
	protocols := []v1alpha1.ListenerProtocol{"http", "https", "mqtt", "mqtts"}
	some := func(from []string) (out []string) {
		for _, n := range from {
			if rng.IntN(3) == 0 {
				out = append(out, n)
			}
		}
		return out
	}
	v := newValidator(t, nil)
	reported := map[string]int{}
	for round := range 800 {
		var (
			gw *v1alpha1.Gateway
			rs []*hub.Resource
		)
		if round%2 == 0 {
			gw = &v1alpha1.Gateway{}
			for _, l := range names[:3] {
				gw.Spec.Listeners = append(gw.Spec.Listeners, v1alpha1.Listener{Name: l, Protocol: protocols[rng.IntN(len(protocols))], Port: 1})
			}
			for _, s := range sources[:2] {
				gw.Spec.EventSources = append(gw.Spec.EventSources, v1alpha1.EventSource{Name: s, Upstream: "broker"})
			}
			rs = append(rs, typedResource(v1alpha1.KindGateway, "edge", gw, 1000))
		}
		n := 1 + rng.IntN(10)
		routes := make([]*v1alpha1.Route, n)
		for i := range n {
			rt := &v1alpha1.Route{Spec: v1alpha1.RouteSpec{Match: matches[rng.IntN(len(matches))]}}
			rt.Spec.Listeners = some(names)
			rt.Spec.EventSources = some(sources)
			routes[i] = rt
			rs = append(rs, typedResource(v1alpha1.KindRoute, fmt.Sprintf("r%02d", i), rt, i+1))
		}
		b := hub.NewBundle(rs)
		w := &work{}
		ix := v.index(t.Context(), b, nil, w)
		k := newKeeper(1 << 20)
		v.checkMatches(ix, locator{}, w, &sink{k: k})
		got := make([]int, n)
		for i := range got {
			got[i] = -1
		}
		for _, d := range k.list() {
			got[d.Line-1] = d.Related[0].Line - 1
			for _, kind := range []string{"event source", "listener"} {
				if strings.Contains(d.Message, " on "+kind+" ") {
					reported[kind]++
				}
			}
		}
		want := make([]int, n)
		for i := range n {
			want[i] = -1
			ci := routematch.CriteriaOf(&routes[i].Spec.Match)
			si, alli := effectivePlaces(routes[i], gw)
			if !alli && len(si) == 0 {
				continue
			}
			for j := range i {
				cj := routematch.CriteriaOf(&routes[j].Spec.Match)
				if routematch.MatchKey(&ci) != routematch.MatchKey(&cj) {
					continue
				}
				sj, allj := effectivePlaces(routes[j], gw)
				shared := alli && (allj || len(sj) > 0) || allj && len(si) > 0
				for _, l := range si {
					shared = shared || slices.Contains(sj, l)
				}
				if shared {
					want[i] = j
					break
				}
			}
		}
		if !slices.Equal(got, want) {
			t.Fatalf("round %d (Gateway %v): checkMatches reports %v, the oracle %v", round, gw != nil, got, want)
		}
	}
	if reported["event source"] == 0 || reported["listener"] == 0 {
		t.Fatalf("findings by kind of place = %v: the generator tests only a part", reported)
	}
}
