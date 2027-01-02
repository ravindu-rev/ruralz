// Copyright 2027 Revington
// SPDX-License-Identifier: Apache-2.0

package validate

import (
	"slices"
	"strings"

	"github.com/ravindu-rev/ruralz/internal/brokermsg"
	"github.com/ravindu-rev/ruralz/internal/config/diag"
	"github.com/ravindu-rev/ruralz/internal/config/hub"
	"github.com/ravindu-rev/ruralz/internal/routematch"
	"github.com/ravindu-rev/ruralz/pkg/config/v1alpha1"
)

// messageIndex is what the rules on Routes that take messages read about the
// Gateway (docs/architecture/07-multi-protocol.md "Topic ingress" and "MQTT
// listeners"). Without a Gateway it is empty.
type messageIndex struct {
	// sources maps each event source to the protocol of its broker Upstream, or to
	// "" where that is none, a finding of its own.
	sources     map[string]v1alpha1.UpstreamProtocol
	sourceNames *nameSet
	// devices are the listeners that take messages, in list order.
	devices []string
}

// indexMessages builds the messageIndex of ix, whose Upstreams and listeners are
// indexed.
func indexMessages(ix *bundleIndex, w *work) messageIndex {
	m := messageIndex{sources: map[string]v1alpha1.UpstreamProtocol{}}
	if ix.gw == nil {
		return m
	}
	for _, name := range ix.listeners {
		w.charge(1)
		if hub.TakesDevices(ix.gw.Spec.Listeners[ix.listenerSet[name]].Protocol) {
			m.devices = append(m.devices, name)
		}
	}
	names := make([]string, 0, len(ix.gw.Spec.EventSources))
	for i := range ix.gw.Spec.EventSources {
		w.charge(1)
		s := &ix.gw.Spec.EventSources[i]
		if _, dup := m.sources[s.Name]; dup {
			continue
		}
		m.sources[s.Name] = ""
		names = append(names, s.Name)
		if r, ok := ix.lookup(v1alpha1.KindUpstream, s.Upstream); ok {
			if up, ok := hub.Object[v1alpha1.Upstream](r); ok && up != nil && brokermsg.IsBroker(up.Spec.Protocol) {
				m.sources[s.Name] = up.Spec.Protocol
			}
		}
	}
	m.sourceNames = newNameSet(names)
	return m
}

// takesMessages reports whether the Route of sp takes messages instead of HTTP
// requests: it has a match.topic, be it an empty one, which topic reports.
func (u *unit) takesMessages(sp *v1alpha1.RouteSpec) bool {
	return sp.Match.Topic != "" || u.f.node(specPath(diag.Field("match"), diag.Field("topic"))) != nil
}

// places checks where the requests of a Route come from
// (docs/architecture/07-multi-protocol.md "Validation rules"). The listeners and the
// event sources that it names are those of the Gateway (RZ-CFG-009). A Route that
// takes messages has listeners of devices or event sources, never both, and any other
// Route has neither; and there is one that it can be on, since a Node would ignore a
// Route on none (RZ-CFG-005).
func (u *unit) places(sp *v1alpha1.RouteSpec, messages bool) {
	listeners, sources := specPath(diag.Field("listeners")), specPath(diag.Field("eventSources"))
	consumes := len(sp.EventSources) > 0
	switch {
	case consumes && !messages:
		u.report(CodeSchema, sources, "eventSources gives a Route messages, which match.topic matches, and this Route has no match.topic", "", nil)
	case consumes && len(sp.Listeners) > 0:
		u.report(CodeSchema, listeners, "a message comes from an event source or from a listener, and this Route sets eventSources and listeners",
			"remove one of the two: the messages of brokers and those of devices have a Route each", nil)
	}
	if u.ix.gw == nil {
		return
	}
	m := &u.ix.messages
	for _, name := range sp.Listeners {
		u.w.charge(1)
		at := listeners.Append(diag.Item(name))
		i, ok := u.ix.listenerSet[name]
		if !ok {
			hint := u.ix.listenerNames.hint(name)
			if _, source := m.sources[name]; source {
				hint = quote(name) + " is an event source, which eventSources names"
			}
			u.report(CodeReference, at, "Gateway listener "+quote(name)+" not found", hint, nil)
			continue
		}
		p := u.ix.gw.Spec.Listeners[i].Protocol
		switch takes := hub.TakesDevices(p); {
		case takes == messages || messages && consumes:
		case takes:
			u.report(CodeSchema, at, "listener "+quote(name)+" has protocol "+string(p)+", which takes the messages of devices, and this Route has no match.topic", "", nil)
		default:
			u.report(CodeSchema, at, "listener "+quote(name)+" has protocol "+string(p)+", and a Route with match.topic takes messages, which come over mqtt and mqtts listeners",
				"name the event sources of a broker in eventSources", nil)
		}
	}
	for _, name := range sp.EventSources {
		u.w.charge(1)
		if _, ok := m.sources[name]; ok {
			continue
		}
		hint := m.sourceNames.hint(name)
		if _, listener := u.ix.listenerSet[name]; listener {
			hint = quote(name) + " is a listener, which listeners names"
		}
		u.report(CodeReference, sources.Append(diag.Item(name)), "Gateway event source "+quote(name)+" not found", hint, nil)
	}
	switch {
	case consumes || len(sp.Listeners) > 0:
	case messages && len(m.devices) == 0:
		u.report(CodeSchema, sources, "no message reaches this Route: it names no event source, and the Gateway has no mqtt or mqtts listener",
			"name the event sources that it takes its messages from in eventSources", nil)
	case !messages && len(u.ix.requestListeners) == 0 && (len(m.devices) > 0 || u.ix.topicsOnly):
		why := "every listener of the Gateway takes the messages of devices"
		if u.ix.topicsOnly {
			why = "the Gateway has no listener"
		}
		u.report(CodeSchema, listeners, "no request reaches this Route: "+why+", and this Route has no match.topic", "add an http or https listener", nil)
	}
}

// topic checks match.topic and the criteria beside it
// (docs/architecture/07-multi-protocol.md "Routes of an event source"), each
// RZ-CFG-005: only headers and when stand beside it, its event sources share one
// separator between levels, and its text has the form by which the Router compares
// levels and takes at least one topic that the protocol of its messages can have. A
// Route whose separator is not known, as that of an event source that the Gateway does
// not have, takes no part in the check for identical criteria.
func (u *unit) topic(sp *v1alpha1.RouteSpec) {
	match := specPath(diag.Field("match"))
	c := routematch.CriteriaOf(&sp.Match)
	for _, f := range routematch.BesideTopic(&c) {
		u.report(CodeSchema, match.Append(diag.Field(f)), "match."+f+" reads what an HTTP request has, and match.topic takes messages, which have a topic and headers",
			"beside match.topic only headers and when can stand", nil)
	}
	protocols, ok := u.messageProtocols(sp)
	if !ok {
		u.ix.badMatch[u.idx] = true
		return
	}
	at := match.Append(diag.Field("topic"))
	t, err := routematch.ParseTopic(sp.Match.Topic, routematch.LevelSeparator(protocols[0]))
	if err != nil {
		hint := ""
		if strings.ContainsAny(sp.Match.Topic, "{}") {
			hint = "a topic of protocol " + string(protocols[0]) + " has " + separatorText(protocols[0]) + " between its levels"
		}
		u.report(CodeSchema, at, causeText(err, sp.Match.Topic), hint, nil)
		return
	}
	for _, p := range protocols {
		err := brokermsg.CheckTopic(p, t.Shortest())
		if err == nil {
			continue
		}
		hint := ""
		if strings.ContainsAny(sp.Match.Topic, "*>+#") {
			hint = "write {name} for one level and {name...} for all that are left"
		}
		u.report(CodeSchema, at, "topic "+quote(sp.Match.Topic)+" takes no message of protocol "+string(p)+": "+err.Error(), hint, nil)
		return
	}
}

// messageProtocols returns the protocols of the messages that a Route with match.topic
// takes, each once and at least one: those of its event sources, or mqtt for devices. It
// is false when none of them is known, or when the levels of their topics have different
// separators, which it reports (RZ-CFG-005).
func (u *unit) messageProtocols(sp *v1alpha1.RouteSpec) ([]v1alpha1.UpstreamProtocol, bool) {
	if len(sp.EventSources) == 0 {
		return []v1alpha1.UpstreamProtocol{v1alpha1.UpstreamProtocolMQTT}, true
	}
	var (
		out   []v1alpha1.UpstreamProtocol
		first string
	)
	for _, name := range sp.EventSources {
		u.w.charge(1)
		p := u.ix.messages.sources[name]
		switch {
		case p == "" || slices.Contains(out, p):
		case len(out) == 0:
			out, first = append(out, p), name
		case routematch.LevelSeparator(p) != routematch.LevelSeparator(out[0]):
			u.report(CodeSchema, specPath(diag.Field("eventSources"), diag.Item(name)),
				"event source "+quote(name)+" has protocol "+string(p)+", whose topics have "+separatorText(p)+" between their levels, and event source "+
					quote(first)+" has protocol "+string(out[0])+", whose topics have "+separatorText(out[0]),
				"match the messages of each with a Route of its own", nil)
			return nil, false
		default:
			out = append(out, p)
		}
	}
	return out, len(out) > 0
}

// separatorText returns the separator between the levels of a topic of protocol p in
// quotes.
func separatorText(p v1alpha1.UpstreamProtocol) string {
	return quote(string(rune(routematch.LevelSeparator(p))))
}

// unanswered reports the fields of a Route with match.topic that answer a client, which
// a message has none of (docs/architecture/07-multi-protocol.md "Validation rules"),
// RZ-CFG-005.
func (u *unit) unanswered(sp *v1alpha1.RouteSpec) {
	if sp.Redirect != nil {
		u.report(CodeSchema, specPath(diag.Field("redirect")), "redirect sends a client elsewhere, and the messages that match.topic takes have no client", "", nil)
	}
	if sp.GraphQL != nil {
		u.report(CodeSchema, specPath(diag.Field("graphql")), "graphql answers a client with the result of an operation, and the messages that match.topic takes have no client", "", nil)
	}
}

// messageUpstream reports whether a message can go on to an Upstream of protocol p: as
// an HTTP request or as a message again. The others serve calls, operations and sessions,
// which a message has no contract for.
func messageUpstream(p v1alpha1.UpstreamProtocol) bool {
	return p == v1alpha1.UpstreamProtocolHTTP || brokermsg.IsBroker(p)
}
