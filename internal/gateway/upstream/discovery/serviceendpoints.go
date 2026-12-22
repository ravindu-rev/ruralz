// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package discovery

import (
	"fmt"
	"net/netip"

	"github.com/ravindu-rev/ruralz/internal/kube"
)

// serviceMember is one address of a Service on the port a source asks for.
type serviceMember struct {
	addrs       []netip.AddrPort
	target      string
	serving     bool
	terminating bool
}

// usable reports whether m takes traffic: it serves and does not shut
// down, or shuts down while no other does.
func (m *serviceMember) usable(terminating bool) bool {
	return m.serving && m.terminating == terminating
}

// worsen makes m's condition the worse of its own and another copy's.
func (m *serviceMember) worsen(serving, terminating bool) {
	m.serving = m.serving && serving
	m.terminating = m.terminating || terminating
}

// serviceEndpoints returns the Endpoints that k's Service gives on k's port
// (docs/architecture/09-traffic-management-and-resilience.md "Service
// discovery"): those that serve and are not terminating or, when there is
// none, the terminating ones that still serve; each of weight 1, as an
// EndpointSlice carries no weight, and named host. An Endpoint listed in
// two EndpointSlices, as while it moves between them, is one, in the worse
// of its two conditions, and so are the IPv4 and IPv6 addresses of one Pod,
// tried in that order. The error says why there is none, or that the
// Service has more than are kept (more).
func serviceEndpoints(s []kube.EndpointSlice, more bool, k *KubernetesSpec, name serviceName, host string) ([]Endpoint, error) {
	members, listed, offered := serviceMembers(s, k)
	members = pairFamilies(members)
	out := usableEndpoints(members, false, host)
	if len(out) == 0 {
		out = usableEndpoints(members, true, host)
	}
	switch {
	case len(out) > 0 && more:
		return out, fmt.Errorf("discovery: Service %s has more than %d Endpoints or %d EndpointSlices; the first by EndpointSlice name are used",
			name, kube.MaxServiceEndpoints, kube.MaxServiceSlices)
	case len(out) > 0:
		return out, nil
	case !listed:
		return nil, fmt.Errorf("discovery: Service %s has no Endpoint", name)
	case !offered:
		return nil, fmt.Errorf("discovery: no Endpoint of Service %s listens on TCP port %s", name, k.port())
	default:
		return nil, fmt.Errorf("discovery: no Endpoint of Service %s is serving", name)
	}
}

// serviceMembers returns each address the EndpointSlices list on k's port
// once; listed reports that they list any Endpoint, and offered that one
// has the port.
func serviceMembers(s []kube.EndpointSlice, k *KubernetesSpec) (members []*serviceMember, listed, offered bool) {
	at := map[netip.AddrPort]*serviceMember{}
	for i := range s {
		listed = listed || len(s[i].Endpoints) > 0
		port, ok := k.portIn(s[i].Ports)
		if !ok {
			continue
		}
		for _, e := range s[i].Endpoints {
			offered = true
			ap := netip.AddrPortFrom(e.Addr, port)
			if m := at[ap]; m != nil {
				m.worsen(e.Serving, e.Terminating)
				continue
			}
			m := &serviceMember{addrs: []netip.AddrPort{ap}, target: e.Target, serving: e.Serving, terminating: e.Terminating}
			at[ap] = m
			members = append(members, m)
		}
	}
	return members, listed, offered
}

// portIn returns the number k's port has in an EndpointSlice: that of the
// port it names, or its own when the EndpointSlice lists it or stands for
// every port.
func (k *KubernetesSpec) portIn(ports []kube.SlicePort) (uint16, bool) {
	for _, p := range ports {
		switch {
		case k.PortName != "":
			if p.Name == k.PortName && p.Port != 0 {
				return p.Port, true
			}
		case p.Port == k.Port || p.Port == 0:
			return k.Port, true
		}
	}
	return 0, false
}

// pairFamilies joins the IPv4 and the IPv6 address of one object on one
// port, which Kubernetes lists in an EndpointSlice for each family. An
// object with two addresses of a family, which no Pod has, keeps them
// apart.
func pairFamilies(members []*serviceMember) []*serviceMember {
	type key struct {
		target string
		port   uint16
	}
	type family struct{ v4, v6 []*serviceMember }
	groups := map[key]*family{}
	for _, m := range members {
		if m.target == "" {
			continue
		}
		k := key{m.target, m.addrs[0].Port()}
		g := groups[k]
		if g == nil {
			g = &family{}
			groups[k] = g
		}
		if m.addrs[0].Addr().Is4() {
			g.v4 = append(g.v4, m)
		} else {
			g.v6 = append(g.v6, m)
		}
	}
	joined := map[*serviceMember]bool{}
	for _, g := range groups {
		if len(g.v4) != 1 || len(g.v6) != 1 {
			continue
		}
		m, other := g.v4[0], g.v6[0]
		m.addrs = append(m.addrs, other.addrs...)
		m.worsen(other.serving, other.terminating)
		joined[other] = true
	}
	out := members[:0]
	for _, m := range members {
		if !joined[m] {
			out = append(out, m)
		}
	}
	return out
}

// usableEndpoints returns the Endpoints of the members that are usable,
// among the terminating ones or the others.
func usableEndpoints(members []*serviceMember, terminating bool, host string) []Endpoint {
	var out []Endpoint
	for _, m := range members {
		if !m.usable(terminating) {
			continue
		}
		first := m.addrs[0]
		out = append(out, Endpoint{Identity: first.String(), Host: host, Port: first.Port(), Addrs: m.addrs, Weight: 1})
	}
	return out
}
