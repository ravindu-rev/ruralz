// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package control

import (
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/ravindu-rev/ruralz/internal/config/pinned"
	"github.com/ravindu-rev/ruralz/internal/config/revision"
	"github.com/ravindu-rev/ruralz/internal/control/fleet"
	"github.com/ravindu-rev/ruralz/internal/controlstore"
	"github.com/ravindu-rev/ruralz/internal/grpc/descriptor/descriptortest"
	"github.com/ravindu-rev/ruralz/internal/relayref"
	"github.com/ravindu-rev/ruralz/internal/signing"
	"github.com/ravindu-rev/ruralz/internal/signing/signingtest"
	"github.com/ravindu-rev/ruralz/internal/testkit/gitserver"
	"github.com/ravindu-rev/ruralz/internal/testkit/ociregistry"
	"github.com/ravindu-rev/ruralz/internal/testkit/pluginartifact"
)

// pulls opens a repository of a replica's Plugin pull relay as a Node does.
func (g *gateway) pulls(n *node, repository string) *signing.Repository {
	g.t.Helper()
	transport := g.client(n).Transport()
	g.t.Cleanup(transport.CloseIdleConnections)
	repo, err := signing.NewRepository(signing.Reference{Registry: n.r.lns[PortStream].Addr().String(), Repository: repository}, signing.RegistryOptions{Transport: transport})
	if err != nil {
		g.t.Fatal(err)
	}
	return repo
}

// TestPinnedContentFromGitToANode follows what a commit pins from the Git
// repository to an enrolled Node: the leader reads a file beside the Bundle
// and fetches an image from the registry, records the Revision with both,
// and its relay hands them out for the pins the Revision's content names. The
// leader's Rollout engine compiles the Revision with the same content.
func TestPinnedContentFromGitToANode(t *testing.T) {
	cart, stock := descriptortest.Named("cart"), descriptortest.Named("stock")
	key := signingtest.NewKey(t)
	reg := ociregistry.Start(t, ociregistry.Options{})
	repo, err := signing.NewRepository(signing.Reference{Registry: reg.Host(), Repository: "acme/stock"}, signing.RegistryOptions{RootCAs: reg.RootCAs()})
	if err != nil {
		t.Fatal(err)
	}
	image := reg.Host() + "/acme/stock@" + pluginartifact.Push(t.Context(), t, repo, []byte(stock), pluginartifact.Options{
		Sign: key, ArtifactType: "application/vnd.acme.descriptors", ConfigMediaType: signing.MediaTypeEmpty, LayerMediaType: "application/x-protobuf",
	}).Digest.String()
	policy, err := json.Marshal(map[string]any{"keys": []string{string(key.PublicKeyPEM(t))}})
	if err != nil {
		t.Fatal(err)
	}
	upstream := func(name, pin string) string {
		return "---\napiVersion: ruralz/v1beta1\nkind: Upstream\nmetadata: {name: " + name + "}\n" +
			"spec: {protocol: grpc, endpoints: [{address: \"" + name + ":9090\"}], grpc: {descriptors: {" + pin + "}}}\n"
	}
	remote := gitserver.Start(t, gitserver.Options{User: "ci", Token: "t0ken"})
	first := remote.Create("shop").Commit(t, "main", gitserver.Commit{Files: gitserver.Text(map[string]string{
		"control/environments.yaml": strings.Replace(gitEnvironments, "prod-1", shop, 1),
		"bundle/ruralz.yaml": gitBundle + upstream("cart", `file: grpc/cart.pb, digest: "`+revision.Sum([]byte(cart)).String()+`"`) +
			upstream("stock", `image: "`+image+`"`),
		"bundle/grpc/cart.pb": cart,
	}), Message: "Open the shop"})

	h := newHarness(t)
	h.registryCAs = reg.RootCAs()
	n := h.trustedServe("registries: [{host: \"" + reg.Host() + "\"}]\npluginTrustPolicy: " + string(policy) + "\n" +
		"git: {url: \"" + remote.URL("shop") + "\", credentialsFile: " + remote.CredentialsFile(t) + ", caFile: " + remote.CAFile(t) + "}\n")
	b := h.bootstrap(t, n)
	built := n.built(t, first, func() { h.walk(time.Second) })
	if !built.Succeeded() {
		t.Fatalf("the commit gave %+v", built)
	}
	var rec controlstore.RevisionRecord
	if err := n.r.store.View(func(v controlstore.View) { rec, _ = v.Revision("prod", built.Digest) }); err != nil {
		t.Fatal(err)
	}
	meta, err := fleet.MetaOf(rec)
	if want := []controlstore.Digest{controlstore.Sum([]byte(cart))}; err != nil || !slices.Equal(rec.Pinned, want) || !slices.Equal(meta.Artifacts, []string{image}) {
		t.Errorf("the Revision is recorded with the files %v and artifacts %v, %v", rec.Pinned, meta.Artifacts, err)
	}
	o, err := n.r.store.Content(t.Context(), built.Digest)
	if err != nil {
		t.Fatal(err)
	}
	compiler, err := n.r.rolloutCompiler()
	if err != nil {
		t.Fatal(err)
	}
	if codes, err := compiler.Codes(t.Context(), built.Digest, o.Data); err != nil || len(codes) != 0 {
		t.Errorf("the Rollout engine compiles the Revision with %q, %v", codes, err)
	}

	g := h.enrolled(t, n, b.c.mint(bearer(b.adminToken)))
	pins, err := pinned.InContent(o.Data)
	if err != nil || len(pins.Files) != 1 || !slices.Equal(pins.Images, []string{image}) {
		t.Fatalf("the content pins %+v, %v", pins, err)
	}
	files := g.pulls(n, relayref.Pinned)
	if got, err := files.FetchBlob(t.Context(), signing.Descriptor{Digest: pins.Files[0].Digest}, signing.MaxArtifactBytes); err != nil || string(got) != cart {
		t.Errorf("the Node pulled the pinned file as %q, %v", got, err)
	}
	if got, err := files.FetchBlob(t.Context(), signing.Descriptor{Digest: revision.Sum(o.Data)}, signing.MaxArtifactBytes); !errors.Is(err, signing.ErrNotFound) {
		t.Errorf("the Node pulled the Revision itself as a pinned file: %q, %v", got, err)
	}
	ref, err := signing.ParseReference(image)
	if err != nil {
		t.Fatal(err)
	}
	name, err := relayref.Repository(ref.Registry, ref.Repository)
	if err != nil {
		t.Fatal(err)
	}
	trusted, err := signing.ParsePublicKey(key.PublicKeyPEM(t))
	if err != nil {
		t.Fatal(err)
	}
	verifier, err := signing.NewSigstoreVerifier(signing.Policy{Keys: []*signing.PublicKey{trusted}})
	if err != nil {
		t.Fatal(err)
	}
	p, err := signing.PullArtifact(t.Context(), g.pulls(n, name), signing.Descriptor{Digest: ref.Digest}, signing.PinnedImageOptions(verifier, signing.MaxArtifactBytes))
	if err != nil || string(p.Layers[0].Data) != stock {
		t.Errorf("the Node pulled the pinned image as %+v, %v", p, err)
	}
}
