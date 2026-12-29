// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package deployment

import "testing"

// A replica's deployment follows from the address that the Helm chart gives
// it; a replica with another address is of none.
func TestOf(t *testing.T) {
	for address, want := range map[string]Deployment{
		"ruralz-control-0.ruralz-control-peers.gateways.svc:8092":               {namespace: "gateways", release: "ruralz"},
		"edge-control-2.edge-control-peers.gw.svc:8092":                         {namespace: "gw", release: "edge"},
		"a.b-control-peers.c.svc:1":                                             {namespace: "c", release: "b"},
		"control-1.example.com:8092":                                            {},
		"192.0.2.7:8092":                                                        {},
		"[2001:db8::7]:8092":                                                    {},
		"ruralz-control-0.ruralz-control-peers.gateways.svc":                    {},
		"ruralz-control-0.ruralz-control-peers.gateways.svc.cluster.local:8092": {},
		"ruralz-control-0.ruralz-control-api.gateways.svc:8092":                 {},
		"ruralz-control-0.-control-peers.gateways.svc:8092":                     {},
		"ruralz-control-0.ruralz-control-peers..svc:8092":                       {},
		".ruralz-control-peers.gateways.svc:8092":                               {},
		"ruralz-control-peers.gateways.svc:8092":                                {},
		"":                                                                      {},
	} {
		if got, ok := Of(address); got != want || ok != (want != Deployment{}) {
			t.Errorf("Of(%q) = %+v, %t, want %+v", address, got, ok, want)
		}
	}
}

// The Services of a deployment have the names that the chart gives them, and
// each host is the name by which a client inside the cluster calls it.
func TestServices(t *testing.T) {
	d, _ := Of("edge-control-2.edge-control-peers.gw.svc:8092")
	for _, tc := range []struct {
		service    Service
		name, host string
	}{
		{d.API(), "gw/edge-control-api", "edge-control-api.gw.svc"},
		{d.Webhook(), "gw/edge-control-webhook", "edge-control-webhook.gw.svc"},
	} {
		if got := tc.service.String(); got != tc.name {
			t.Errorf("String = %s, want %s", got, tc.name)
		}
		if got := tc.service.Host(); got != tc.host {
			t.Errorf("Host = %s, want %s", got, tc.host)
		}
	}
}
