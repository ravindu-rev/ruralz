// Copyright 2027 Revington
// SPDX-License-Identifier: Apache-2.0

package upstream

import (
	"net/http"
	"net/netip"
	"slices"
	"testing"

	"github.com/ravindu-rev/ruralz/internal/filter"
	"github.com/ravindu-rev/ruralz/internal/filter/filtertest"
)

// forwarded are the header fields that tell an Upstream of the client, and the one that an
// intermediary adds.
func forwarded() []string {
	return []string{"X-Forwarded-For", "X-Forwarded-Proto", "X-Forwarded-Host", "Forwarded", "Via"}
}

// TestLegOfAMessage checks what an Upstream hears of the sender of a message
// (docs/architecture/08-security-and-identity.md "IP filtering and GeoIP"). That of an
// event source has none, so a leg leaves out what a Policy of the Route may have written
// under these names and adds nothing. That of a device has its address and the protocol of
// its connection, and no host.
func TestLegOfAMessage(t *testing.T) {
	device := netip.MustParseAddrPort("203.0.113.9:40000")
	message := func(scheme string, src filter.Source) *filtertest.Exchange {
		x := exchange(http.MethodPost, "/devices/meter-7")
		x.SchemeV, x.HostV, x.SourceV = scheme, "", src
		return x
	}
	for _, tt := range []struct {
		name     string
		x        *filtertest.Exchange
		sourced  bool
		trusted  string
		wrote    bool
		forXFF   []string
		forProto []string
		forHost  []string
	}{
		{name: "an event source", x: message("kafka", filter.Source{}), sourced: true},
		{name: "an event source with fields of a Policy", x: message("mqtt", filter.Source{}), sourced: true, wrote: true},
		{name: "a device", x: message("mqtts", filter.Source{IP: device.Addr(), Peer: device}), wrote: true, forXFF: []string{"203.0.113.9"}, forProto: []string{"mqtts"}},
		{name: "a device behind a trusted proxy", x: message("mqtt", filter.Source{IP: device.Addr(), Peer: device}), trusted: "203.0.113.0/24", forXFF: []string{"203.0.113.9"}, forProto: []string{"mqtt"}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			srv := newServer(t, status(http.StatusOK, ""))
			f := newFixture(t)
			in := Input{Upstreams: []Config{{Upstream: newUpstream("orders", srv.addr)}}}
			if tt.trusted != "" {
				in.TrustedProxies = []netip.Prefix{netip.MustParsePrefix(tt.trusted)}
			}
			s, err := f.m.Compile(t.Context(), in)
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = s.Close() })
			s.Activate()
			if tt.wrote {
				tt.x.Hdr.Set("X-Forwarded-For", "198.51.100.1")
				tt.x.Hdr.Set("X-Forwarded-Proto", "http")
				tt.x.Hdr.Set("X-Forwarded-Host", "old.example")
				tt.x.Hdr.Set("Forwarded", "for=198.51.100.1")
			}
			o := outbound(tt.x, nil)
			o.Unforwarded = tt.sourced
			r, err := f.upstream(s, "orders").Leg(t.Context(), o, Target{})
			if err != nil {
				t.Fatalf("Leg: %v", err)
			}
			readAll(t, r)
			got, want := srv.last().Header, map[string][]string{
				"X-Forwarded-For": tt.forXFF, "X-Forwarded-Proto": tt.forProto, "X-Forwarded-Host": tt.forHost,
			}
			for _, name := range forwarded() {
				if !slices.Equal(got[name], want[name]) {
					t.Errorf("the Upstream gets %s %q, want %q", name, got[name], want[name])
				}
			}
		})
	}
}
