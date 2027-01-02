// Copyright 2027 Revington
// SPDX-License-Identifier: Apache-2.0

// Package relaycert names a regional relay of Ruralz Control and its Clusters in
// the server certificate of its port 8091
// (docs/architecture/04-control-plane-and-gitops.md "The regional relay"): the
// URI SANs urn:ruralz:relay:<server ID> and, for each Cluster that the relay
// serves, urn:ruralz:cluster:<name>. Ruralz Control issues certificates by it,
// and a Node takes no relay whose certificate does not name its own Cluster. A
// replica serves every Cluster, so its certificate has none of these names.
package relaycert

import (
	"crypto/x509"
	"errors"
	"fmt"
	"net/url"
	"slices"
	"strings"
)

// The names begin so, after the scheme urn.
const (
	scheme        = "urn"
	relayPrefix   = "ruralz:relay:"
	clusterPrefix = "ruralz:cluster:"
)

// ErrCluster reports the certificate of a relay that does not serve a Cluster.
var ErrCluster = errors.New("the relay does not serve this Cluster")

// Relay is the relay that a server certificate names.
type Relay struct {
	ServerID string
	Clusters []string
}

// URIs returns the URI SANs of the relay's certificate.
func (r Relay) URIs() []*url.URL {
	out := []*url.URL{{Scheme: scheme, Opaque: relayPrefix + r.ServerID}}
	for _, c := range r.Clusters {
		out = append(out, &url.URL{Scheme: scheme, Opaque: clusterPrefix + c})
	}
	return out
}

// Of returns the relay that a server certificate names, and false for the
// certificate of a replica. One that has a part of the names of a relay is a
// relay's.
func Of(cert *x509.Certificate) (r Relay, ok bool) {
	for _, u := range cert.URIs {
		if u.Scheme != scheme {
			continue
		}
		if id, is := strings.CutPrefix(u.Opaque, relayPrefix); is {
			r.ServerID, ok = id, true
		}
		if c, is := strings.CutPrefix(u.Opaque, clusterPrefix); is {
			r.Clusters, ok = append(r.Clusters, c), true
		}
	}
	return r, ok
}

// Check returns ErrCluster for the certificate of a relay that does not name
// cluster, and nil for any other. No relay serves a Node that does not know its
// Cluster, whose cluster is "".
func Check(cert *x509.Certificate, cluster string) error {
	r, ok := Of(cert)
	if !ok || cluster != "" && slices.Contains(r.Clusters, cluster) {
		return nil
	}
	return fmt.Errorf("%w: the certificate of relay %s names %q, and not %q", ErrCluster, r.ServerID, r.Clusters, cluster)
}
