// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package control

import (
	"encoding/json"
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/ravindu-rev/ruralz/internal/config/canonical"
	"github.com/ravindu-rev/ruralz/internal/config/hub"
	"github.com/ravindu-rev/ruralz/internal/control/fleet"
	"github.com/ravindu-rev/ruralz/internal/controlstore"
	"github.com/ravindu-rev/ruralz/internal/relayref"
	"github.com/ravindu-rev/ruralz/internal/signing"
	"github.com/ravindu-rev/ruralz/internal/signing/signingtest"
	"github.com/ravindu-rev/ruralz/internal/testkit/ociregistry"
	"github.com/ravindu-rev/ruralz/internal/testkit/pluginartifact"
)

// pull pulls the Plugin artifact ref names from a replica's Plugin pull
// relay as a Node does: over 8091 with the Node's certificate and the pin of
// the server CA, the signature checked with key.
func (g *gateway) pull(n *node, ref string, key *signing.PublicKey) (string, error) {
	g.t.Helper()
	r, err := signing.ParseReference(ref)
	if err != nil {
		g.t.Fatal(err)
	}
	name, err := relayref.Repository(r.Registry, r.Repository)
	if err != nil {
		g.t.Fatal(err)
	}
	transport := g.client(n).Transport()
	defer transport.CloseIdleConnections()
	repo, err := signing.NewRepository(signing.Reference{Registry: n.r.lns[PortStream].Addr().String(), Repository: name}, signing.RegistryOptions{Transport: transport})
	if err != nil {
		g.t.Fatal(err)
	}
	verifier, err := signing.NewSigstoreVerifier(signing.Policy{Keys: []*signing.PublicKey{key}})
	if err != nil {
		g.t.Fatal(err)
	}
	p, err := signing.PullArtifact(g.t.Context(), repo, signing.Descriptor{Digest: r.Digest}, signing.ArtifactOptions{
		ArtifactLayout: signing.ArtifactLayout{
			ArtifactType: hub.ArtifactTypePlugin, ConfigMediaType: hub.MediaTypePluginConfig, LayerMediaType: hub.MediaTypeWasm, Layers: 1,
		},
		Code: signing.CodeArtifact, SignatureCode: signing.CodeSignature, Verifier: verifier,
	})
	if err != nil {
		return "", err
	}
	return string(p.Layers[0].Data), nil
}

// TestPluginPullRelay: an enrolled Node pulls the signed Plugin a Revision
// of its Environment names from a replica on 8091, though the replica alone
// holds the credentials of the registry, which redirects each blob to the
// store that its entry names. The replica's cache serves it while the
// registry is away, after a restart too. The artifacts of another
// Environment, a client without a certificate and a revoked Node get
// nothing.
func TestPluginPullRelay(t *testing.T) {
	reg := ociregistry.Start(t, ociregistry.Options{Auth: ociregistry.AuthBasic, Users: map[string]string{"relay": "s3cret"}})
	auth, err := json.Marshal(map[string]any{"auths": map[string]any{reg.Host(): map[string]string{"username": "relay", "password": "s3cret"}}})
	if err != nil {
		t.Fatal(err)
	}
	file := filepath.Join(t.TempDir(), "registry.json")
	if err := os.WriteFile(file, auth, 0o600); err != nil {
		t.Fatal(err)
	}
	creds, err := signing.ReadCredentialFile(file)
	if err != nil {
		t.Fatal(err)
	}
	repo, err := signing.NewRepository(signing.Reference{Registry: reg.Host(), Repository: "acme/geo"}, signing.RegistryOptions{Credentials: creds, RootCAs: reg.RootCAs()})
	if err != nil {
		t.Fatal(err)
	}
	signer := signingtest.NewKey(t)
	key, err := signing.ParsePublicKey(signer.PublicKeyPEM(t))
	if err != nil {
		t.Fatal(err)
	}
	push := func(bin string) string {
		t.Helper()
		return reg.Host() + "/acme/geo@" + pluginartifact.Push(t.Context(), t, repo, []byte(bin), pluginartifact.Options{Sign: signer}).Digest.String()
	}
	geo, staged := push("geo"), push("staged geo")

	store := ociregistry.Start(t, ociregistry.Options{})
	store.Mirror(reg, "acme/geo")
	reg.Intercept(func(w http.ResponseWriter, r *http.Request) bool {
		if !strings.Contains(r.URL.Path, "/blobs/") || r.Header.Get("Authorization") == "" {
			return false
		}
		http.Redirect(w, r, store.URL()+r.URL.Path, http.StatusTemporaryRedirect) //nolint:gosec // G710: the test registry redirects to the test's own store.
		return true
	})

	h := newHarness(t)
	h.registryCAs = reg.RootCAs()
	h.registryCAs.AppendCertsFromPEM(store.CA().CertPEM)
	n := h.firstServe("registries: [{host: \"" + reg.Host() + "\", credentialsFile: " + file + ", redirectHosts: [\"" + store.Host() + "\"]}]\n")
	b := h.bootstrap(t, n)
	n.defineShop(t)
	n.openEpoch(t)
	for environment, ref := range map[string]string{production: geo, "staging": staged} {
		meta, err := json.Marshal(fleet.RevisionMeta{Artifacts: []string{ref}})
		if err != nil {
			t.Fatal(err)
		}
		o := controlstore.Object{Kind: controlstore.KindRevision, Format: canonical.Format, Data: []byte(environment)}
		n.commit(t, controlstore.Proposal{Content: []controlstore.Object{o}, Ops: []controlstore.Op{controlstore.RecordRevision{
			Revision: controlstore.RevisionRecord{Environment: environment, Digest: o.Digest(), Meta: meta, RecordedAt: h.clk.Now()},
		}}})
	}
	g := h.enrolled(t, n, b.c.mint(bearer(b.adminToken)))
	expect := func(when string) {
		t.Helper()
		if got, err := g.pull(n, geo, key); err != nil || got != "geo" {
			t.Errorf("%s: the Node pulled %q, %v", when, got, err)
		}
	}
	expect("with the registry up")
	if len(store.Requests()) == 0 {
		t.Error("the replica fetched no blob from the store")
	}
	reg.Intercept(func(w http.ResponseWriter, _ *http.Request) bool {
		w.WriteHeader(http.StatusServiceUnavailable)
		return true
	})
	expect("with the registry away")
	n.stop()
	n.start()
	waitFor(t, "the restarted replica to lead", n.leads)
	expect("after a restart")
	h.clk.Advance(time.Second)
	if _, metrics := n.admin(t, "/metrics", true); !strings.Contains(metrics, `ruralz_control_relay_requests_total{`) {
		t.Error("/metrics lacks the relay's requests")
	}

	if got, err := g.pull(n, staged, key); !errors.Is(err, signing.ErrNotFound) {
		t.Errorf("an artifact of another Environment: %q, %v, want ErrNotFound", got, err)
	}
	stranger := *g
	stranger.cert = nil
	if got, err := stranger.pull(n, geo, key); !errors.Is(err, signing.ErrDenied) {
		t.Errorf("a client without a certificate: %q, %v, want ErrDenied", got, err)
	}
	if rep := n.client(t).call(http.MethodPost, "/api/v1/nodes/"+g.id+"/revoke", nil, bearer(b.adminToken)); rep.status != http.StatusOK {
		t.Fatalf("revoke = %d %s", rep.status, rep.body)
	}
	if got, err := g.pull(n, geo, key); !errors.Is(err, signing.ErrDenied) {
		t.Errorf("a revoked Node: %q, %v, want ErrDenied", got, err)
	}
}

// TestNodeAsksWhetherAReplicaServes: an enrolled Node learns from a replica on
// 8091 whether that would keep a Control Stream of it, which one that stops
// would not.
func TestNodeAsksWhetherAReplicaServes(t *testing.T) {
	h := newHarness(t)
	n := h.firstServe("")
	b := h.bootstrap(t, n)
	n.defineShop(t)
	n.openEpoch(t)
	g := h.enrolled(t, n, b.c.mint(bearer(b.adminToken)))
	if err := g.client(n).Serves(t.Context()); err != nil {
		t.Errorf("a replica that serves answers %v", err)
	}
	n.r.drainServices()
	if err := g.client(n).Serves(t.Context()); err == nil || !strings.Contains(err.Error(), "503") {
		t.Errorf("a replica that stops answers %v, want 503", err)
	}
}
