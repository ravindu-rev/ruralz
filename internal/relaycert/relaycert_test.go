// Copyright 2027 Revington
// SPDX-License-Identifier: Apache-2.0

package relaycert

import (
	"crypto/x509"
	"errors"
	"net/url"
	"slices"
	"testing"
)

const testRelay = "01J9ZK3M7Q8R2T4V6X8Y0A1B2C"

// named returns a certificate with URI SANs.
func named(t *testing.T, uris ...string) *x509.Certificate {
	t.Helper()
	c := &x509.Certificate{}
	for _, s := range uris {
		u, err := url.Parse(s)
		if err != nil {
			t.Fatal(err)
		}
		c.URIs = append(c.URIs, u)
	}
	return c
}

// TestNames writes the names of a relay and reads them back.
func TestNames(t *testing.T) {
	want := Relay{ServerID: testRelay, Clusters: []string{"prod-eu-west", "prod.us"}}
	var names []string
	for _, u := range want.URIs() {
		names = append(names, u.String())
	}
	if expected := []string{"urn:ruralz:relay:" + testRelay, "urn:ruralz:cluster:prod-eu-west", "urn:ruralz:cluster:prod.us"}; !slices.Equal(names, expected) {
		t.Errorf("URIs = %q, want %q", names, expected)
	}
	got, ok := Of(named(t, names...))
	if !ok || got.ServerID != want.ServerID || !slices.Equal(got.Clusters, want.Clusters) {
		t.Errorf("Of = %+v, %t, want %+v", got, ok, want)
	}
}

// TestCheck: a relay is good for the Clusters that its certificate names, and a
// replica for every one.
func TestCheck(t *testing.T) {
	relay := "urn:ruralz:relay:" + testRelay
	for name, tc := range map[string]struct {
		uris []string
		good bool
	}{
		"a replica":                         {nil, true},
		"a name that is not Ruralz's":       {[]string{"spiffe://example/ns/control"}, true},
		"a relay of no Cluster":             {[]string{relay}, false},
		"a relay of another Cluster":        {[]string{relay, "urn:ruralz:cluster:us"}, false},
		"a relay of this Cluster":           {[]string{relay, "urn:ruralz:cluster:eu"}, true},
		"a relay of several Clusters":       {[]string{relay, "urn:ruralz:cluster:us", "urn:ruralz:cluster:eu"}, true},
		"a Cluster whose name begins alike": {[]string{relay, "urn:ruralz:cluster:eu-west"}, false},
		"a Cluster of another scheme":       {[]string{relay, "uri:ruralz:cluster:eu"}, false},
		"a Cluster and no relay":            {[]string{"urn:ruralz:cluster:us"}, false},
	} {
		if err := Check(named(t, tc.uris...), "eu"); (err == nil) != tc.good || !tc.good && !errors.Is(err, ErrCluster) {
			t.Errorf("%s: Check = %v, want good %t", name, err, tc.good)
		}
	}
	if err := Check(named(t, relay, "urn:ruralz:cluster:eu", "urn:ruralz:cluster:"), ""); !errors.Is(err, ErrCluster) {
		t.Errorf("Check for a Node that does not know its Cluster = %v, want ErrCluster", err)
	}
}
