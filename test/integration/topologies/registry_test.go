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
	"github.com/ravindu-rev/ruralz/internal/testkit/ociregistry"
	"github.com/ravindu-rev/ruralz/internal/testkit/pluginartifact"
)

// registry is an OCI registry that needs a password, and what a client of
// it is configured with.
type registry struct {
	*ociregistry.Server
	// authFile holds the credentials in the container credential file
	// format.
	authFile string
	// publisher signs the Plugins it holds.
	publisher *signingtest.Key
}

// newRegistry starts a registry at the harness's address addr, whose CA
// every process started after it trusts.
func newRegistry(t *testing.T, r *rig, addr string) *registry {
	t.Helper()
	password := r.Canary()
	s := ociregistry.Start(t, ociregistry.Options{Auth: ociregistry.AuthBasic, Users: map[string]string{"ruralz": password}, Address: addr})
	if err := r.TrustCA(s.CA().CertPEM); err != nil {
		t.Fatal(err)
	}
	basic := base64.StdEncoding.EncodeToString([]byte("ruralz:" + password))
	r.Secret("the registry's credentials", basic)
	auth, err := json.Marshal(map[string]any{"auths": map[string]any{s.Host(): map[string]string{"auth": basic}}})
	if err != nil {
		t.Fatal(err)
	}
	return &registry{
		Server: s, publisher: signingtest.NewKey(t),
		authFile: r.file(t, "registry/"+s.Host()+".json", auth),
	}
}

// settings is the process configuration of a deployment that relays the
// Plugins of the registry, and has its Nodes trust their publisher.
func (g *registry) settings(t *testing.T) string {
	t.Helper()
	keys, err := json.Marshal([]string{string(g.publisher.PublicKeyPEM(t))})
	if err != nil {
		t.Fatal(err)
	}
	return fmt.Sprintf("registries:\n  - host: %s\n    credentialsFile: %s\npluginTrustPolicy:\n  keys: %s\n", g.Host(), g.authFile, keys)
}

// blockedBody is what the Plugin of the blocked Route answers, with status
// 403.
const blockedBody = "blocked by a Plugin"

// plugin publishes a Plugin, signed by its publisher, and returns its image.
func (g *registry) plugin(t *testing.T) string {
	t.Helper()
	guest := pluginhosttest.NewGuest("response_send")
	guest.Phase("rz_on_request_headers", nil,
		pluginhosttest.Check(guest.Call("response_send", pluginhosttest.I32Const(403), guest.Str(blockedBody)), 0), pluginhosttest.I32Const(1))
	const name = "acme/block"
	creds, err := signing.ReadCredentialFile(g.authFile)
	if err != nil {
		t.Fatal(err)
	}
	repo, err := signing.NewRepository(signing.Reference{Registry: g.Host(), Repository: name}, signing.RegistryOptions{RootCAs: g.RootCAs(), Credentials: creds})
	if err != nil {
		t.Fatal(err)
	}
	d := pluginartifact.Push(t.Context(), t, repo, guest.Encode(), pluginartifact.Options{Sign: g.publisher})
	return fmt.Sprintf("%s/%s:1.0.0@%s", g.Host(), name, d.Digest)
}
