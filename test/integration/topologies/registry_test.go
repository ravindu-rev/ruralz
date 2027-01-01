// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

//go:build integration && linux

package topologies_test

import (
	"encoding/base64"
	"encoding/json"
	"fmt"
	"testing"

	"github.com/ravindu-rev/ruralz/internal/pluginhost/pluginhosttest"
	"github.com/ravindu-rev/ruralz/internal/signing"
	"github.com/ravindu-rev/ruralz/internal/signing/signingtest"
	"github.com/ravindu-rev/ruralz/internal/testkit/faultproxy"
	"github.com/ravindu-rev/ruralz/internal/testkit/ociregistry"
	"github.com/ravindu-rev/ruralz/internal/testkit/pluginartifact"
	"github.com/ravindu-rev/ruralz/internal/testkit/topology"
)

// registry is an OCI registry that needs a password, and what a client of
// it is configured with.
type registry struct {
	*ociregistry.Server
	// front is where its clients reach it.
	front *faultproxy.Proxy
	// authFile holds the credentials in the container credential file
	// format.
	authFile string
	// publisher signs the Plugins it holds.
	publisher *signingtest.Key
}

// registryPort is the port of a registry.
const registryPort = 5000

// newRegistry starts a registry in network n, which only n reaches and whose
// CA every process started after it trusts.
func newRegistry(t *testing.T, r *rig, n *topology.Network) *registry {
	t.Helper()
	password := r.Canary()
	s := ociregistry.Start(t, ociregistry.Options{Auth: ociregistry.AuthBasic, Users: map[string]string{"ruralz": password}, Address: n.Addr()})
	if err := r.TrustCA(s.CA().CertPEM); err != nil {
		t.Fatal(err)
	}
	front, err := n.StartBalancer(registryPort, s.Host())
	if err != nil {
		t.Fatal(err)
	}
	basic := base64.StdEncoding.EncodeToString([]byte("ruralz:" + password))
	r.Secret("the registry's credentials", basic)
	auth, err := json.Marshal(map[string]any{"auths": map[string]any{front.Addr(): map[string]string{"auth": basic}}})
	if err != nil {
		t.Fatal(err)
	}
	return &registry{
		Server: s, front: front, publisher: signingtest.NewKey(t),
		authFile: r.file(t, "registry/"+front.Addr()+".json", auth),
	}
}

// Host returns the host and port in a reference to what the registry holds.
func (g *registry) Host() string { return g.front.Addr() }

// settings is the process configuration of a deployment that relays the
// Plugins of the registry, and has its Nodes trust their publisher.
func (g *registry) settings(t *testing.T) string {
	t.Helper()
	keys, err := json.Marshal([]string{string(g.publisher.PublicKeyPEM(t))})
	if err != nil {
		t.Fatal(err)
	}
	return fmt.Sprintf("%spluginTrustPolicy:\n  keys: %s\n", g.reached(), keys)
}

// reached is the part of the settings with which a replica or a regional relay
// fetches from the registry.
func (g *registry) reached() string {
	return fmt.Sprintf("registries:\n  - host: %s\n    credentialsFile: %s\n", g.Host(), g.authFile)
}

// The Plugin of the blocked Route: where it lies in a registry, and what it
// answers, with status 403.
const (
	pluginRepository = "acme/block"
	blockedBody      = "blocked by a Plugin"
)

// plugin publishes a Plugin, signed by its publisher, and returns its image.
func (g *registry) plugin(t *testing.T) string {
	t.Helper()
	guest := pluginhosttest.NewGuest("response_send")
	guest.Phase("rz_on_request_headers", nil,
		pluginhosttest.Check(guest.Call("response_send", pluginhosttest.I32Const(403), guest.Str(blockedBody)), 0), pluginhosttest.I32Const(1))
	creds, err := signing.ReadCredentialFile(g.authFile)
	if err != nil {
		t.Fatal(err)
	}
	repo, err := signing.NewRepository(signing.Reference{Registry: g.Host(), Repository: pluginRepository}, signing.RegistryOptions{RootCAs: g.RootCAs(), Credentials: creds})
	if err != nil {
		t.Fatal(err)
	}
	d := pluginartifact.Push(t.Context(), t, repo, guest.Encode(), pluginartifact.Options{Sign: g.publisher})
	return fmt.Sprintf("%s/%s:1.0.0@%s", g.Host(), pluginRepository, d.Digest)
}
