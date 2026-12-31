// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

//go:build integration && linux

package control_test

import (
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/ravindu-rev/ruralz/internal/cli/command"
	"github.com/ravindu-rev/ruralz/internal/config/revision"
	"github.com/ravindu-rev/ruralz/internal/control/audit"
	"github.com/ravindu-rev/ruralz/internal/gateway/artifact"
	controlv1 "github.com/ravindu-rev/ruralz/internal/gen/proto/ruralz/control/v1"
	"github.com/ravindu-rev/ruralz/internal/grpc/descriptor/descriptortest"
	"github.com/ravindu-rev/ruralz/internal/milestone"
	"github.com/ravindu-rev/ruralz/internal/signing"
	"github.com/ravindu-rev/ruralz/internal/telemetry/catalog"
	"github.com/ravindu-rev/ruralz/internal/testkit/pluginartifact"
)

// pinnedFile is the path of the pinned file below the Bundle root, stock names
// the descriptor set in the pinned image, and codePinned is the code of pinned
// content that cannot be verified.
const (
	pinnedFile = "pb/cart.pb"
	stock      = "stock"
	codePinned = "RZ-CFG-063"
)

// TestPinnedContent takes a Bundle that pins a file and a signed image
// (docs/architecture/02-configuration-model.md "Content pinned by digest") by
// every way there is from its source to a Node of a Cluster: a commit, and
// ruralz bundle push of the Bundle and of what ruralz bundle render makes of
// it. The Control Store, the relay and the Node's artifact cache carry the
// content, a backup brings it back, and an OCI registry holds the same
// Revision with its file for file-mode Nodes.
func TestPinnedContent(t *testing.T) {
	s := newSite(t)
	preview := milestone.Preview()
	s.serving = &preview
	reg := newRegistry(t)
	s.registryCAs = reg.RootCAs()
	keys, err := json.Marshal([]string{string(reg.signer.PublicKeyPEM(t))})
	if err != nil {
		t.Fatal(err)
	}
	public, private := recipient(t)
	more := fmt.Sprintf("registries: [{host: %q}]\npluginTrustPolicy: {mode: enforce, keys: %s}\nbackup: {recipientFiles: [%s]}\n%s", reg.Host(), keys, public, escrowed(t))
	d := s.bringUp(t, "pinned", more, binding{directory: "bundles/pins", environment: "pins"})
	p := &pinning{c: d.newCluster("pins", ""), dev: d.editor(t), reg: reg, image: reg.pinned(t, stock)}
	steps := []struct {
		name string
		run  func(*testing.T)
	}{
		{"from a commit through the relay", p.committed},
		{"a push", p.pushed},
		{"a push whose file changed after its pin was written", p.stale},
		{"an image whose signature is gone", p.unsigned},
		{"a push of the rendered Bundle", p.rendered},
		{"to an OCI registry and back", p.published},
		{"a restart without a replica", p.detached},
		{"back from a backup", func(t *testing.T) { p.restored(t, private) }},
	}
	for _, step := range steps {
		if !t.Run(step.name, step.run) {
			return // each step goes on with what the one before left
		}
	}
	for agent, n := range reg.callers() {
		if !strings.HasPrefix(agent, "ruralz-control/") && !strings.HasPrefix(agent, "ruralz/") {
			t.Errorf("the registry got %d requests of %q, want requests of replicas and of the ruralz CLI alone", n, agent)
		}
	}
}

// pinned pushes a signed image that holds the descriptor set name, and returns
// what pins it.
func (r *registry) pinned(t *testing.T, name string) string {
	t.Helper()
	return r.hold(t, name, []byte(descriptortest.Named(name)), pluginartifact.Options{
		ArtifactType: "application/vnd.acme.descriptors", ConfigMediaType: signing.MediaTypeEmpty, LayerMediaType: "application/x-protobuf",
	})
}

// pinning is the Cluster whose Bundle pins content, who pushes that Bundle, and
// the image it pins.
type pinning struct {
	c     *cluster
	dev   *person
	reg   *registry
	image string
	// digest is the Revision the Cluster runs, and cart names the descriptor
	// set in the file it pins.
	digest, cart string
}

// files returns the files of the Bundle whose pinned file holds the set cart.
// Two Upstreams pin the file, and a third one the image.
func (p *pinning) files(cart string) map[string]string {
	set := descriptortest.Named(cart)
	pin := fmt.Sprintf("{file: %s, digest: %q}", pinnedFile, revision.Sum([]byte(set)))
	upstream := func(name, descriptors string) string {
		return fmt.Sprintf(`apiVersion: ruralz/v1alpha1
kind: Upstream
metadata: {name: %s}
spec: {protocol: grpc, endpoints: [{address: "127.0.0.1:9"}], grpc: {descriptors: %s}}
`, name, descriptors)
	}
	return map[string]string{
		"ruralz.yaml": p.c.d.bundle(upstream("cart", pin), upstream("cart-next", pin), upstream("stock", fmt.Sprintf("{image: %q}", p.image))),
		pinnedFile:    set,
	}
}

// directory writes the Bundle whose pinned file holds cart to a directory.
func (p *pinning) directory(t *testing.T, cart string) string {
	t.Helper()
	dir := t.TempDir()
	for name, content := range p.files(cart) {
		file := filepath.Join(dir, filepath.FromSlash(name))
		if err := os.MkdirAll(filepath.Dir(file), 0o750); err != nil {
			t.Fatal(err)
		}
		writeFile(t, file, content)
	}
	return dir
}

// runs waits until every Node of the Cluster runs the Revision digest, whose
// pinned file holds cart, and checks that each keeps what it pins in its
// artifact cache, by digest.
func (p *pinning) runs(t *testing.T, digest, cart string) {
	t.Helper()
	p.digest, p.cart = digest, cart
	p.c.reaches(t, digest, "complete")
	for _, n := range p.c.nodes {
		p.c.d.clk.until(t, "Node "+n.name+" to keep the Revision", 0, func() bool { return n.lastKnownGood() == digest })
		p.kept(t, n)
	}
	if !serve(p.c.nodes, "r1") {
		t.Error("a Node does not serve the Revision")
	}
}

// kept checks the artifact cache of a Node.
func (p *pinning) kept(t *testing.T, n *node) {
	t.Helper()
	for _, name := range []string{p.cart, stock} {
		want := descriptortest.Named(name)
		file := filepath.Join(n.dir, filepath.FromSlash(artifact.CacheDir), "sha256", revision.Sum([]byte(want)).Hex())
		if b, err := os.ReadFile(file); err != nil || string(b) != want { //nolint:gosec // G304: a file of the test's own Node.
			t.Errorf("the artifact cache of Node %s holds %q, %v, want %q", n.name, b, err, want)
		}
	}
}

// flags returns the flags of a bundle command that renders for the Environment
// as Ruralz Control defines it.
func (p *pinning) flags(t *testing.T) []string {
	t.Helper()
	return append([]string{"--env", p.c.environment}, p.dev.as(t)...)
}

// sent runs ruralz bundle push of source and returns the digest it printed,
// which is the one that ruralz bundle build prints offline.
func (p *pinning) sent(t *testing.T, source string) string {
	t.Helper()
	line := func(verb string, more ...string) string {
		return p.c.d.must(t, nil, nil, slices.Concat([]string{"bundle", verb, source}, p.flags(t), more)...)
	}
	built, pushed := line("build", "--offline"), line("push")
	fields := strings.Fields(pushed)
	if pushed != built || len(fields) != 2 {
		t.Fatalf("ruralz bundle push printed %q, and ruralz bundle build %q; want one line for both", pushed, built)
	}
	return fields[1]
}

// committed: a commit brings the file, the registry the image. A Node gets
// both through the relay of the replica that holds its stream, and the next
// Node of that replica gets them while the registry is away.
func (p *pinning) committed(t *testing.T) {
	c, d := p.c, p.c.d
	c.variables["RELEASE"] = "r1"
	files := map[string]string{}
	for name, content := range p.files("cart one") {
		files["bundles/pins/"+name] = content
	}
	digest := c.publish(t, "Pin content", files)
	c.reaches(t, digest, "complete")
	r := d.replicas[1]
	start := func(what string) {
		n := c.newNode(t)
		n.pin(r)
		n.start(t)
		d.clk.until(t, what, 0, n.ready)
		p.runs(t, digest, "cart one")
	}
	start("the Node to run the Revision")
	d.clk.fresh()
	fetched := r.relay(catalog.ControlRelayFetchesTotal, "fetched")
	if served := r.relay(catalog.ControlRelayRequestsTotal, "served"); served == 0 || fetched == 0 {
		t.Errorf("the relay of %s served %v requests on %v fetches, want those of the pinned content", r.name, served, fetched)
	}

	p.reg.answer(http.StatusServiceUnavailable)
	defer p.reg.answer(0)
	start("the next Node to run the Revision while the registry is away")
	d.clk.fresh()
	if more := r.relay(catalog.ControlRelayFetchesTotal, "fetched"); more != fetched {
		t.Errorf("%s of %s went from %v to %v, want the cache to answer", catalog.ControlRelayFetchesTotal, r.name, fetched, more)
	}
}

// pushed: ruralz bundle push sends the file with the Bundle, and the Nodes
// that ran the Revision before fetch the new file alone.
func (p *pinning) pushed(t *testing.T) {
	p.runs(t, p.sent(t, p.directory(t, "cart two")), "cart two")
}

// stale: a Bundle whose pinned file changed after its pin was written is no
// Revision: the push names the pin and exits 1, and the Cluster stays on what
// it runs.
func (p *pinning) stale(t *testing.T) {
	dir := p.directory(t, "cart three")
	writeFile(t, filepath.Join(dir, filepath.FromSlash(pinnedFile)), "cart eerht")
	code, stdout, stderr := p.c.d.ruralz(t, nil, nil, append([]string{"bundle", "push", dir}, p.flags(t)...)...)
	if code != command.ExitNegative || stdout != "" || !strings.Contains(stderr, "RZ-CFG-027 Upstream/cart spec.grpc.descriptors") {
		t.Errorf("ruralz bundle push = %d, %q, %q, want exit %d with RZ-CFG-027 at the pin", code, stdout, stderr, command.ExitNegative)
	}
	p.runs(t, p.digest, p.cart)
}

// unsigned: a Node refuses for good a Revision that pins an image whose
// signature the registry lost once the Revision was built. The leader finds the
// same, so the Cluster goes back to the Revision before, and the audit log holds
// that a signature failed, which the code of pinned content does not say.
func (p *pinning) unsigned(t *testing.T) {
	d, signed := p.c.d, p.image
	p.image = p.reg.pinned(t, "unsigned")
	defer func() { p.image = signed }()
	mark := d.tap.mark()
	end := p.reg.loseOn(d, "Upstream")
	defer end()
	digest := p.sent(t, p.directory(t, p.cart))
	if r := p.c.reaches(t, digest, "rolled-back"); r.Code != codePinned || r.Previous != p.digest {
		t.Errorf("the Rollout reads %+v, want it rolled back to %s for %s", r, p.digest, codePinned)
	}
	nacks := d.tap.since(mark, isNack)
	for _, m := range nacks {
		if n := m.up.GetNack(); n.GetCode() != codePinned || n.GetClass() != controlv1.NackClass_NACK_CLASS_DETERMINISTIC || !n.GetSignatureFailed() {
			t.Errorf("a Node answered %s, want a deterministic %s of a failed signature", m, codePinned)
		}
	}
	if len(nacks) == 0 || !serve(p.c.nodes, "r1") {
		t.Errorf("%d Nodes refused the Revision, want one at least and the Revision before served", len(nacks))
	}
	d.clk.until(t, "the audit log to hold the failed signature", 0, func() bool {
		return slices.ContainsFunc(d.audited(t, audit.ActionSignatureFailed), func(e audit.Entry) bool {
			return strings.Contains(e.Target, "Cluster "+p.c.name+": ") && strings.Contains(e.Target, codePinned) && slices.Equal(e.Digests, []string{digest})
		})
	})
}

// audited returns the entries of an action in the audit log, newest first.
func (d *deployment) audited(t *testing.T, action string) []audit.Entry {
	t.Helper()
	var v struct {
		Entries []struct {
			Entry audit.Entry `json:"entry"`
		} `json:"entries"`
	}
	d.staff.root.call(t, http.MethodGet, "/api/v1/audit?action="+action, nil, &v)
	out := make([]audit.Entry, len(v.Entries))
	for i, e := range v.Entries {
		out[i] = e.Entry
	}
	return out
}

// rendered: what ruralz bundle render makes of the Bundle is one file, which
// finds the pinned file at its path beside itself. It is the Revision that the
// directory is.
func (p *pinning) rendered(t *testing.T) {
	source, out := p.directory(t, "cart three"), t.TempDir()
	one := filepath.Join(out, "rendered.yaml")
	p.c.d.must(t, nil, nil, slices.Concat([]string{"bundle", "render", source}, p.flags(t), []string{"--output-file", one})...)
	if err := os.Mkdir(filepath.Join(out, "pb"), 0o750); err != nil {
		t.Fatal(err)
	}
	writeFile(t, filepath.Join(out, filepath.FromSlash(pinnedFile)), descriptortest.Named("cart three"))
	digest := p.sent(t, one)
	if again := p.sent(t, source); again != digest {
		t.Errorf("the rendered Bundle is the Revision %s, and its source %s", digest, again)
	}
	p.runs(t, digest, "cart three")
}

// published: ruralz bundle push --oci publishes the Revision the Cluster runs
// with a layer for its file. The Revision that ruralz bundle diff pulls and
// verifies has no difference to the one Ruralz Control recorded.
func (p *pinning) published(t *testing.T) {
	d, dir := p.c.d, t.TempDir()
	key, trust := filepath.Join(dir, "release.key"), filepath.Join(dir, "trust.yaml")
	writeFile(t, key, string(p.reg.signer.PKCS8PEM(t)))
	writeFile(t, filepath.Join(dir, "release.pub"), string(p.reg.signer.PublicKeyPEM(t)))
	writeFile(t, trust, "revisions: {keys: [release.pub]}\nplugins: {keys: [release.pub]}\n")
	// The CLI reads the credentials of the registry from a directory of its own.
	environment := []string{"DOCKER_CONFIG=" + dir}
	repository := p.reg.Host() + "/acme/config"
	flags := append(p.flags(t), "--trust-policy-file", trust)
	reference := d.must(t, nil, environment, slices.Concat([]string{"bundle", "push", p.directory(t, p.cart), "--oci", repository + ":pins", "--key", key}, flags)...)
	_, manifest, ok := strings.Cut(strings.TrimSpace(reference), "@")
	if !ok {
		t.Fatalf("ruralz bundle push --oci printed %q", reference)
	}
	code, stdout, stderr := d.ruralz(t, nil, environment, slices.Concat([]string{"bundle", "diff", p.digest, "oci://" + repository + "@" + manifest}, flags)...)
	if code != command.ExitOK || stderr != "" {
		t.Errorf("ruralz bundle diff of the recorded and the published Revision = %d, %q, %q, want no difference", code, stdout, stderr)
	}
}

// detached: a Node that restarts while it finds no replica activates its
// Last-Known-Good with the content of its artifact cache.
func (p *pinning) detached(t *testing.T) {
	n := p.c.nodes[0]
	n.leave()
	n.stop(t)
	n.start(t)
	n.s.clk.until(t, "the Node to run its Last-Known-Good", 0, func() bool { return n.ready() && n.degraded("detached") })
	if !serve([]*node{n}, "r1") {
		t.Error("the Node does not serve its Last-Known-Good")
	}
	p.kept(t, n)
	n.back(p.c.d)
	n.s.clk.until(t, "the Node to be attached", 0, func() bool { return !n.degraded("detached") })
}

// restored: the backup of a deployment holds the file with the Revision that
// pins it. The deployment restored from it, whose relays start with an empty
// cache, gives it to a Node it never saw.
func (p *pinning) restored(t *testing.T, backupKey string) {
	first := p.c.d
	backup, list := first.backup(t), first.revocationList(t)
	first.lose()
	second := first.restore(t, "restored", first, backupKey, backup, list)
	p.c.d = second
	for _, n := range p.c.nodes {
		n.back(second)
	}
	second.clk.until(t, "the restored deployment to adopt what the Nodes run", 0, func() bool {
		v := second.store(t)
		return v.Hold != nil && slices.ContainsFunc(v.Hold.Clusters, func(a adoption) bool { return a.Cluster == p.c.name && a.Adopted == p.digest })
	})
	root := second.staff.root
	second.must(t, root, nil, append([]string{"control", "confirm"}, root.as(t)...)...)
	n := p.c.newNode(t)
	n.start(t)
	second.clk.until(t, "a new Node to run the Revision", 0, n.ready)
	p.runs(t, p.digest, p.cart)
}
