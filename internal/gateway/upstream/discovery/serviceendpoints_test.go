// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package discovery

import (
	"net/netip"
	"slices"
	"strings"
	"testing"

	"github.com/ravindu-rev/ruralz/internal/kube"
)

// ep returns an Endpoint of an EndpointSlice; its state is any of "ready",
// "unready", "terminating" (still serving) and "gone" (terminating, not
// serving), and target the object behind it.
func ep(addr, state, target string) kube.SliceEndpoint {
	return kube.SliceEndpoint{
		Addr: netip.MustParseAddr(addr), Target: target,
		Serving:     state == "ready" || state == "terminating",
		Terminating: state == "terminating" || state == "gone",
	}
}

// slice returns an EndpointSlice whose Endpoints listen on port 8080, named
// http.
func slice(name string, eps ...kube.SliceEndpoint) kube.EndpointSlice {
	return kube.EndpointSlice{Name: name, Ports: []kube.SlicePort{{Name: "http", Port: 8080}}, Endpoints: eps}
}

// withPorts replaces the ports of s.
func withPorts(s kube.EndpointSlice, ports ...kube.SlicePort) kube.EndpointSlice {
	s.Ports = ports
	return s
}

func TestServiceEndpoints(t *testing.T) {
	// The Endpoints a Service gives: serving and not terminating, or the
	// terminating ones when no other serves; on the named or numeric port;
	// each once, whatever the number of EndpointSlices and address families
	// that list it.
	http := &KubernetesSpec{Service: "orders", PortName: "http"}
	num := &KubernetesSpec{Service: "orders", Port: 8080}
	for _, tc := range []struct {
		name   string
		spec   *KubernetesSpec
		slices []kube.EndpointSlice
		want   []string // "identity addresses"
		reason string
	}{
		{"serving Endpoints", http, []kube.EndpointSlice{
			slice("a", ep("10.0.0.2", "ready", ""), ep("10.0.0.1", "ready", ""), ep("10.0.0.3", "unready", "")),
		}, []string{"10.0.0.1:8080 10.0.0.1:8080", "10.0.0.2:8080 10.0.0.2:8080"}, ""},
		{"terminating ones are left out while another serves", http, []kube.EndpointSlice{
			slice("a", ep("10.0.0.1", "terminating", ""), ep("10.0.0.2", "ready", "")),
		}, []string{"10.0.0.2:8080 10.0.0.2:8080"}, ""},
		{"terminating ones that serve are used when no other does", http, []kube.EndpointSlice{
			slice("a", ep("10.0.0.1", "terminating", ""), ep("10.0.0.2", "gone", ""), ep("10.0.0.3", "unready", "")),
		}, []string{"10.0.0.1:8080 10.0.0.1:8080"}, ""},
		{"no Endpoint serves", http, []kube.EndpointSlice{
			slice("a", ep("10.0.0.2", "gone", ""), ep("10.0.0.3", "unready", "")),
		}, nil, "no Endpoint of Service shop/orders is serving"},
		{"an empty EndpointSlice", http, []kube.EndpointSlice{withPorts(slice("a"))}, nil, "Service shop/orders has no Endpoint"},
		{"the EndpointSlices of one Service are merged", http, []kube.EndpointSlice{
			slice("a", ep("10.0.0.2", "ready", "")), slice("b", ep("10.0.0.1", "ready", "")),
		}, []string{"10.0.0.1:8080 10.0.0.1:8080", "10.0.0.2:8080 10.0.0.2:8080"}, ""},
		{"an Endpoint in two EndpointSlices takes the worse condition", http, []kube.EndpointSlice{
			slice("a", ep("10.0.0.1", "ready", "p1"), ep("10.0.0.2", "ready", "p2"), ep("10.0.0.3", "ready", "p3")),
			slice("b", ep("10.0.0.1", "ready", "p1"), ep("10.0.0.2", "terminating", "p2"), ep("10.0.0.3", "unready", "p3")),
		}, []string{"10.0.0.1:8080 10.0.0.1:8080"}, ""},
		{"the two families of one Pod are one Endpoint, IPv4 first", http, []kube.EndpointSlice{
			slice("v6", ep("fd00::1", "ready", "p1"), ep("fd00::2", "ready", "p2")),
			slice("v4", ep("10.0.0.1", "ready", "p1")),
		}, []string{"10.0.0.1:8080 10.0.0.1:8080,[fd00::1]:8080", "[fd00::2]:8080 [fd00::2]:8080"}, ""},
		{"the worse condition of the two families counts", http, []kube.EndpointSlice{
			slice("v4", ep("10.0.0.1", "ready", "p1"), ep("10.0.0.2", "ready", "p2")),
			slice("v6", ep("fd00::1", "unready", "p1"), ep("fd00::2", "ready", "p2")),
		}, []string{"10.0.0.2:8080 10.0.0.2:8080,[fd00::2]:8080"}, ""},
		{"addresses of one family are not one Endpoint", http, []kube.EndpointSlice{
			slice("a", ep("10.0.0.1", "ready", "vm"), ep("10.0.0.2", "ready", "vm")),
			slice("b", ep("fd00::1", "ready", "vm")),
		}, []string{"10.0.0.1:8080 10.0.0.1:8080", "10.0.0.2:8080 10.0.0.2:8080", "[fd00::1]:8080 [fd00::1]:8080"}, ""},
		{"addresses without a target are not one Endpoint", http, []kube.EndpointSlice{
			slice("a", ep("10.0.0.1", "ready", "")), slice("b", ep("fd00::1", "ready", "")),
		}, []string{"10.0.0.1:8080 10.0.0.1:8080", "[fd00::1]:8080 [fd00::1]:8080"}, ""},
		{"a named port has the number of each EndpointSlice", http, []kube.EndpointSlice{
			slice("a", ep("10.0.0.1", "ready", "")),
			withPorts(slice("b", ep("10.0.0.2", "ready", "")), kube.SlicePort{Name: "admin", Port: 8080}, kube.SlicePort{Name: "http", Port: 9090}),
		}, []string{"10.0.0.1:8080 10.0.0.1:8080", "10.0.0.2:9090 10.0.0.2:9090"}, ""},
		{"a numeric port is one the Endpoints listen on", num, []kube.EndpointSlice{
			withPorts(slice("a", ep("10.0.0.1", "ready", "")), kube.SlicePort{Name: "admin", Port: 9090}, kube.SlicePort{Name: "http", Port: 8080}),
			withPorts(slice("b", ep("10.0.0.2", "ready", "")), kube.SlicePort{Name: "http", Port: 9090}),
		}, []string{"10.0.0.1:8080 10.0.0.1:8080"}, ""},
		{"an EndpointSlice for every port has a numeric one", num, []kube.EndpointSlice{
			withPorts(slice("a", ep("10.0.0.1", "ready", "")), kube.SlicePort{}),
		}, []string{"10.0.0.1:8080 10.0.0.1:8080"}, ""},
		{"a named port without a number cannot be dialed", http, []kube.EndpointSlice{
			withPorts(slice("a", ep("10.0.0.1", "ready", "")), kube.SlicePort{Name: "http"}),
		}, nil, "no Endpoint of Service shop/orders listens on TCP port http"},
		{"no EndpointSlice has the port", &KubernetesSpec{Service: "orders", Port: 80}, []kube.EndpointSlice{
			slice("a", ep("10.0.0.1", "ready", "")),
		}, nil, "no Endpoint of Service shop/orders listens on TCP port 80"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			eps, err := serviceEndpoints(tc.slices, false, tc.spec, serviceName{"shop", "orders"}, "orders.shop.svc")
			var got []string
			for _, e := range normalize(eps) {
				var addrs []string
				for _, a := range e.Addrs {
					addrs = append(addrs, a.String())
				}
				got = append(got, e.Identity+" "+strings.Join(addrs, ","))
				if e.Weight != 1 || e.Host != "orders.shop.svc" || e.Port != e.Addrs[0].Port() {
					t.Errorf("Endpoint %+v; want weight 1, host orders.shop.svc and its address's port", e)
				}
			}
			if !slices.Equal(got, tc.want) {
				t.Errorf("Endpoints = %q, want %q", got, tc.want)
			}
			switch {
			case tc.reason == "" && err != nil:
				t.Errorf("reason %q, want none", err)
			case tc.reason != "" && (err == nil || !strings.Contains(err.Error(), tc.reason)):
				t.Errorf("reason %v, want %q", err, tc.reason)
			}
		})
	}
	t.Run("a Service with more than is kept", func(t *testing.T) {
		eps, err := serviceEndpoints([]kube.EndpointSlice{slice("a", ep("10.0.0.1", "ready", ""))}, true, http, serviceName{"shop", "orders"}, "")
		if len(eps) != 1 || err == nil || !strings.Contains(err.Error(), "more than 10000 Endpoints") {
			t.Errorf("serviceEndpoints = %v, %v; want the Endpoint kept and the bound named", eps, err)
		}
	})
}
