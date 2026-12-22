// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package nodecert

import (
	"bytes"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"errors"
	"net/url"
	"testing"
)

const testNode = "01J9ZK3M7Q8R2T4V6X8Y0A1B2C"

func TestIdentityRoundTrips(t *testing.T) {
	want := Identity{Cluster: "prod-eu-west", NodeID: testNode}
	if got := want.URI().String(); got != "urn:ruralz:node:prod-eu-west:"+testNode {
		t.Errorf("URI = %q", got)
	}
	got, err := Of(&x509.Certificate{URIs: []*url.URL{want.URI()}})
	if err != nil || got != want {
		t.Errorf("Of = %+v, %v, want %+v", got, err, want)
	}
}

func TestOfRefusesOtherCertificates(t *testing.T) {
	uri := func(s string) *url.URL {
		u, err := url.Parse(s)
		if err != nil {
			t.Fatal(err)
		}
		return u
	}
	node := Identity{Cluster: "prod", NodeID: testNode}.URI()
	cases := []struct {
		name string
		uris []*url.URL
	}{
		{"no URI", nil},
		{"two URIs", []*url.URL{node, node}},
		{"a replica", []*url.URL{uri("urn:ruralz:replica:" + testNode)}},
		{"another scheme", []*url.URL{uri("spiffe://ruralz/node/prod/" + testNode)}},
		{"no node.id", []*url.URL{uri("urn:ruralz:node:prod")}},
		{"a malformed node.id", []*url.URL{uri("urn:ruralz:node:prod:one")}},
		{"an empty Cluster", []*url.URL{uri("urn:ruralz:node::" + testNode)}},
		{"a Cluster that is no resource name", []*url.URL{uri("urn:ruralz:node:Prod_1:" + testNode)}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if got, err := Of(&x509.Certificate{URIs: c.uris}); !errors.Is(err, ErrIdentity) {
				t.Errorf("Of = %+v, %v, want ErrIdentity", got, err)
			}
		})
	}
}

func TestRequestKeepsItsKey(t *testing.T) {
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	der, err := Request(key)
	if err != nil {
		t.Fatal(err)
	}
	pub, err := CheckRequest(der)
	if err != nil || !pub.Equal(&key.PublicKey) {
		t.Errorf("CheckRequest = %v, %v, want the request's key", pub, err)
	}
}

func TestCheckRequestRefusals(t *testing.T) {
	p384, err := ecdsa.GenerateKey(elliptic.P384(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	other, err := Request(p384)
	if err != nil {
		t.Fatal(err)
	}
	p256, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	good, err := Request(p256)
	if err != nil {
		t.Fatal(err)
	}
	forged := bytes.Clone(good)
	forged[len(forged)-1] ^= 1
	for name, der := range map[string][]byte{"garbage": []byte("csr"), "a P-384 key": other, "a changed signature": forged} {
		t.Run(name, func(t *testing.T) {
			if _, err := CheckRequest(der); err == nil {
				t.Error("CheckRequest succeeded")
			}
		})
	}
}
