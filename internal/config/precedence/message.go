// Copyright 2027 Revington
// SPDX-License-Identifier: Apache-2.0

package precedence

import (
	"fmt"

	"github.com/ravindu-rev/ruralz/internal/config/diag"
	"github.com/ravindu-rev/ruralz/internal/config/hub"
	"github.com/ravindu-rev/ruralz/internal/phase"
	"github.com/ravindu-rev/ruralz/pkg/config/v1alpha1"
)

// The chain of a Route with match.topic, which takes messages instead of
// requests (docs/architecture/07-multi-protocol.md "Routes of an event source"
// and "MQTT listeners"). Nobody gets the answer to a message, so the Phases
// that change it are not in the chain, and a Policy that does nothing else is
// a finding. A message of an event source comes from no client, so a Policy that
// needs its credential, Consumer or address is one too. The device of any other
// message has signed in with its connection, so the Policy that decided on that
// is not in the chain, and a Policy that would sign in once more is a finding.
// Only what has decided is left out: a Policy of a type that signs no device in
// stays in every chain that has it, whatever names it.

// authSlot is the slot of the Policies that sign in the client of a request.
const authSlot = "auth"

// responsePhases are the client Phases that change an answer.
func responsePhases() phase.Set { return phase.Of(phase.OnResponse, phase.OnChunk) }

// messageRoute says what the chain of a Route with match.topic depends on.
type messageRoute struct {
	// consumes is set for a Route that takes messages from event sources, and not
	// from the connections of devices.
	consumes bool
	// signIn is the Policy by which the device of every message of the Route has
	// signed in, which mqtt.authentication of each of its listeners names, or "" when
	// they name several or none, and for a Route that consumes.
	signIn string
}

// indexSignIns records the Policy that signs in the devices of each listener of g, and
// the one that signs in those of them all.
func (s *state) indexSignIns(w *worker, g *v1alpha1.Gateway) {
	for i := range g.Spec.Listeners {
		w.charge(siteListener, 1)
		l := &g.Spec.Listeners[i]
		if !hub.TakesDevices(l.Protocol) {
			continue
		}
		name := ""
		if l.MQTT != nil && s.signsIn(l.MQTT.Authentication) {
			name = l.MQTT.Authentication
		}
		switch {
		case s.signIns == nil:
			s.signIns, s.signIn = map[string]string{}, name
		case s.signIn != name:
			s.signIn = ""
		default:
		}
		s.signIns[l.Name] = name
	}
}

// signsIn reports whether name is a Policy by which a listener can sign devices in
// (hub.SignsIn). Anything else that mqtt.authentication names is a finding of stage H, and
// has decided on nothing. A name longer than that of any Policy is not looked up.
func (s *state) signsIn(name string) bool {
	if len(name) > maxRefBytes {
		return false
	}
	res, _ := s.b.Get(hub.ID{Kind: v1alpha1.KindPolicy, Name: name})
	p, ok := object[v1alpha1.Policy](res)
	return ok && hub.SignsIn(p.Spec.Type)
}

// messageRoute returns what the chain of rt depends on when it takes messages, and nil
// for any other Route. A listener that takes no messages, or that the Gateway does not
// have, is a finding of stage H and says nothing here.
func (s *state) messageRoute(w *worker, rt *v1alpha1.Route) *messageRoute {
	switch {
	case rt.Spec.Match.Topic == "":
		return nil
	case len(rt.Spec.EventSources) > 0:
		return &messageRoute{consumes: true}
	case len(rt.Spec.Listeners) == 0:
		return &messageRoute{signIn: s.signIn}
	}
	m, found := &messageRoute{}, false
	for _, l := range rt.Spec.Listeners {
		w.charge(siteSignIn, 1)
		name, ok := s.signIns[l]
		switch {
		case !ok:
		case !found:
			m.signIn, found = name, true
		case name != m.signIn:
			m.signIn = ""
			return m
		default:
		}
	}
	return m
}

// unfit says what the client-leg entry it needs that no message of the Route has, as the
// rest of the message that policyText begins, or "". Every ai.* type but ai.mcp reads the
// requests of a protocol that no such Route serves, which is a finding of its own.
func (m *messageRoute) unfit(it *attached) string {
	e := &it.entry
	switch {
	case e.Type == v1alpha1.PolicyTypeAIMCP:
		return "answers MCP clients, and no message comes from one"
	case e.Type == v1alpha1.PolicyTypeCORS:
		return "answers browsers, and no message comes from one"
	case e.Type == v1alpha1.PolicyTypeCache:
		return "needs a response to cache, and nobody gets the answer to a message"
	case e.Slot == authSlot && m.consumes:
		return "needs the credential of a client, which no message of an event source has"
	case e.Slot == authSlot && m.signIn != "":
		return fmt.Sprintf("needs a credential in the request, and the device of a message has signed in by Policy %q when it connected", m.signIn)
	case e.Slot == authSlot:
		return "needs a credential in the request, and a device signs in when it connects, by no Policy that all listeners of the Route name"
	case e.Type == v1alpha1.PolicyTypeQuota && m.consumes:
		return "needs the Consumer of a request, which no message of an event source has"
	case (e.Type == v1alpha1.PolicyTypeAuthzIP || e.Type == v1alpha1.PolicyTypeAuthzGeoIP) && m.consumes:
		return "needs the address of a client, which no message of an event source has"
	case !e.Phases.Empty() && e.Phases&^responsePhases() == 0:
		return "runs for responses alone, and nobody gets the answer to a message"
	default:
		return ""
	}
}

// anyUnfit reports whether some Route with match.topic cannot run the client-leg entry it.
func anyUnfit(it *attached) bool {
	consumes, devices := messageRoute{consumes: true}, messageRoute{}
	return consumes.unfit(it) != "" || devices.unfit(it) != ""
}

// checkMessageRoute is checkProtocol for a Route that takes messages: m says from where,
// v what it serves, entries are its own Policies that stay in the chain, and fate the
// Gateway's that do not.
func (s *state) checkMessageRoute(w *worker, res *hub.Resource, m *messageRoute, v served, entries []attached, fate map[int]removal) {
	for i := range entries {
		w.charge(siteFitKept, 1)
		it := &entries[i]
		msg := m.unfit(it)
		if msg != "" {
			msg = policyText(&it.entry) + " " + msg
		}
		if p := it.fit.protocol; p != "" && it.entry.Type != v1alpha1.PolicyTypeAIMCP && v.lacks(p) {
			msg = lacking(&it.entry, p)
		}
		if msg != "" && w.admits(it.entry.Ref, CodeProtocol) {
			w.offer(diag.Diagnostic{
				Code: CodeProtocol, Severity: diag.SeverityError, Location: it.entry.Ref, Resource: res.ResourceID(),
				Path: entryPath(fieldPolicies, it.entry.Policy), Message: msg,
			})
		}
	}
	in := inherited{s: s, w: w, res: res}
	for _, j := range s.gatewayTopic {
		w.charge(siteFitMessage, 1)
		if _, gone := fate[j]; gone {
			continue
		}
		it := &s.gateway.items[j]
		if msg := m.unfit(it); msg != "" {
			in.offer(it, CodeProtocol, policyText(&it.entry)+" "+msg, "")
		}
	}
}
