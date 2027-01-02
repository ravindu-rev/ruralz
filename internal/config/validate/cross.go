// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package validate

import (
	"github.com/ravindu-rev/ruralz/internal/config/diag"
	"github.com/ravindu-rev/ruralz/internal/config/hub"
	"github.com/ravindu-rev/ruralz/internal/identity"
	"github.com/ravindu-rev/ruralz/internal/routematch"
	"github.com/ravindu-rev/ruralz/pkg/config/v1alpha1"
)

// checkCredentials runs the static Consumer checks of Security and
// identity ("Basic and mTLS schemas", "Consumers and tiers"):
// RZ-CFG-035 for a basic username or certificate identity declared by two
// Consumers, RZ-CFG-036 for basic iterations out of range, RZ-CFG-005 for
// a jwt binding without subject or claims and for oauthClients without a
// jwt issuer. Each Consumer's lists are indexed once for locations.
func (v *Validator) checkCredentials(b *hub.Bundle, l locator, w *work, out *sink) {
	finders := map[*hub.Resource]*finder{}
	loc := func(r *hub.Resource, p diag.Path) diag.Location {
		f := finders[r]
		if f == nil {
			f = l.newFinder(r, w)
			finders[r] = f
		}
		return f.path(p)
	}
	identity.Check(b, loc, out.add)
}

// matchGroup is the Routes, in canonical order, that share one match key and get what
// they match from one kind of place.
type matchGroup struct {
	// first is the first Route of the group on any place, firstAll the first
	// bound to every listener that it fits (no spec.listeners), -1 when none.
	first, firstAll int
	// byPlace maps the name of a listener or event source to the first Route
	// named on it.
	byPlace map[string]int
}

// matchKey is what the Routes of a matchGroup have in common.
type matchKey struct {
	criteria routematch.Key
	sources  bool
}

// routeBinding is one Route as the match check reads it.
type routeBinding struct {
	r *hub.Resource
	// sources is set for a Route that takes messages from event sources, any
	// other being on listeners.
	sources bool
	// all reports a Route without spec.listeners, bound to every listener that
	// its match fits, which fits holds.
	all  bool
	fits []string
	// places are the listeners or event sources that the Route names and that
	// exist (all of them without a Gateway), in list order.
	places []string
}

// bind returns what the Route r is on, and false for one that is on nothing. What it
// names and the Gateway lacks (RZ-CFG-009) or has for other Routes (RZ-CFG-005) binds
// nothing; without a Gateway every named listener counts.
func (ix *bundleIndex) bind(r *hub.Resource, sp *v1alpha1.RouteSpec, w *work) (routeBinding, bool) {
	b := routeBinding{r: r, fits: ix.requestListeners}
	if sp.Match.Topic != "" {
		b.fits = ix.messages.devices
		b.sources = len(sp.EventSources) > 0
	}
	if b.sources {
		for _, name := range sp.EventSources {
			w.charge(1)
			if _, ok := ix.messages.sources[name]; ok {
				b.places = append(b.places, name)
			}
		}
		return b, len(b.places) > 0
	}
	if len(sp.Listeners) == 0 {
		b.all = true
		return b, ix.gw == nil || len(b.fits) > 0
	}
	for _, name := range sp.Listeners {
		w.charge(1)
		i, ok := ix.listenerSet[name]
		if ix.gw == nil || ok && hub.TakesDevices(ix.gw.Spec.Listeners[i].Protocol) == (sp.Match.Topic != "") {
			b.places = append(b.places, name)
		}
	}
	return b, len(b.places) > 0
}

// via returns the place a Route bound to every listener shares with b, for the
// message: the first that b names, else the first that it fits.
func (b *routeBinding) via() string {
	if len(b.places) > 0 {
		return b.places[0]
	}
	if len(b.fits) > 0 {
		return b.fits[0]
	}
	return ""
}

// checkMatches reports a Route whose match criteria equal those of an
// earlier Route, in canonical order, on a common listener or event source
// (RZ-CFG-023): equality is routematch.MatchKey, and a Route without
// spec.listeners is on every listener that its match fits. Routes whose
// criteria failed an RZ-CFG-005 rule are left out. Each Route is
// reported once, against the earliest Route it collides with.
func (v *Validator) checkMatches(ix *bundleIndex, l locator, w *work, out *sink) {
	var routes []routeBinding
	for i, r := range ix.resources {
		rt, ok := hub.Object[v1alpha1.Route](r)
		if !ok || rt == nil || r.Kind != v1alpha1.KindRoute || ix.badMatch[i] {
			continue
		}
		if b, ok := ix.bind(r, &rt.Spec, w); ok {
			routes = append(routes, b)
		}
	}
	groups := map[matchKey]*matchGroup{}
	matchPath := specPath(diag.Field("match"))
	for i := range routes {
		b := &routes[i]
		rt, _ := hub.Object[v1alpha1.Route](b.r)
		c := routematch.CriteriaOf(&rt.Spec.Match)
		key := matchKey{criteria: routematch.MatchKey(&c), sources: b.sources}
		w.charge(1)
		g := groups[key]
		if g == nil {
			g = &matchGroup{first: -1, firstAll: -1, byPlace: map[string]int{}}
			groups[key] = g
		}
		other, via := -1, ""
		if b.all {
			if g.first >= 0 {
				other, via = g.first, routes[g.first].via()
			}
		} else {
			if g.firstAll >= 0 {
				other, via = g.firstAll, b.places[0]
			}
			for _, name := range b.places {
				if j, ok := g.byPlace[name]; ok && (other < 0 || j < other) {
					other, via = j, name
				}
			}
		}
		if other >= 0 {
			msg := "match criteria are identical to those of Route " + quote(routes[other].r.Name)
			kind := "listener"
			if b.sources {
				kind = "event source"
			}
			if via != "" {
				msg += " on " + kind + " " + quote(via)
			}
			first := l.newFinder(routes[other].r, w).path(matchPath)
			out.add(diag.Diagnostic{
				Code: CodeDuplicateMatch, Severity: diag.SeverityError,
				Location: l.newFinder(b.r, w).path(matchPath), Resource: b.r.ResourceID(), Path: matchPath,
				Message: msg, Hint: "give one of the Routes a distinguishing criterion or other " + kind + "s",
				Related: []diag.Related{{Location: first, Message: "first declared in"}},
			})
		}
		if g.first < 0 {
			g.first = i
		}
		if b.all {
			if g.firstAll < 0 {
				g.firstAll = i
			}
			continue
		}
		for _, name := range b.places {
			if _, ok := g.byPlace[name]; !ok {
				g.byPlace[name] = i
			}
		}
	}
}
