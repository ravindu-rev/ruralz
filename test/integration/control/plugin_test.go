// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

//go:build integration && linux

package control_test

import (
	"encoding/json"
	"fmt"
	"io"
	"maps"
	"net/http"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"google.golang.org/protobuf/proto"

	controlv1 "github.com/ravindu-rev/ruralz/internal/gen/proto/ruralz/control/v1"
	"github.com/ravindu-rev/ruralz/internal/pluginhost/pluginhosttest"
	"github.com/ravindu-rev/ruralz/internal/signing"
	"github.com/ravindu-rev/ruralz/internal/signing/signingtest"
	"github.com/ravindu-rev/ruralz/internal/telemetry/catalog"
	"github.com/ravindu-rev/ruralz/internal/testkit/ociregistry"
	"github.com/ravindu-rev/ruralz/internal/testkit/pluginartifact"
	"github.com/ravindu-rev/ruralz/internal/testkit/promtext"
)

// codeArtifact is the code of a Plugin artifact a Node does not get, and
// codeRejected of a config that the Plugin's rz_configure rejects.
const (
	codeArtifact = "RZ-CFG-028"
	codeRejected = "RZ-CFG-051"
)

// TestPlugins takes Revisions with a Plugin to the Nodes, which pull it
// through a replica's relay on 8091 (docs/architecture/04-control-plane-and-gitops.md
// "Plugin pull relay"), and follows what a Node's NACK does to a Rollout
// when it cannot run one (there, "Delivery and acknowledgment" and "Rollout
// plan, batches and gates").
func TestPlugins(t *testing.T) {
	s := newSite(t)
	reg := newRegistry(t)
	s.registryCAs = reg.RootCAs()
	keys, err := json.Marshal([]string{string(reg.signer.PublicKeyPEM(t))})
	if err != nil {
		t.Fatal(err)
	}
	more := fmt.Sprintf("registries: [{host: %q}]\npluginTrustPolicy: {mode: enforce, keys: %s}", reg.Host(), keys)
	names := []string{"relayed", "expired", "vanished", "outage"}
	bundles, files := []binding{}, map[string]string{}
	for _, name := range names {
		bundles = append(bundles, binding{directory: "bundles/" + name, environment: name})
		files["bundles/"+name+"/ruralz.yaml"] = s.bundle()
	}
	d := s.bringUp(t, "plugins", more, bundles...)
	s.commit(t, files, "Add the Bundles")
	t.Run("through the relay", func(t *testing.T) { relayed(t, d, reg) })
	t.Run("a NACK that reproduces", func(t *testing.T) { expired(t, d, reg) })
	t.Run("a NACK that passes", func(t *testing.T) { registryOutage(t, d, reg) })
	t.Run("a NACK that lasts", func(t *testing.T) { vanished(t, d, reg) })
}

// registry is an OCI registry of signed artifacts that no Node is to reach:
// it notes who asks.
type registry struct {
	*ociregistry.Server
	signer *signingtest.Key

	mu sync.Mutex
	// status answers every request when it is not 0, unsigned is set while the
	// registry has lost its signatures, and agents counts the requests of each
	// User-Agent.
	status   int
	unsigned bool
	agents   map[string]int
}

// newRegistry starts an empty registry.
func newRegistry(t *testing.T) *registry {
	t.Helper()
	return &registry{Server: ociregistry.Start(t, ociregistry.Options{}), signer: signingtest.NewKey(t), agents: map[string]int{}}
}

// push pushes a signed Plugin that answers every request with 403 and a
// text, and returns the image that names it. Its rz_configure rejects every
// config once the clock passed until, which is zero for never. From then on
// the registry counts who asks.
func (r *registry) push(t *testing.T, text string, until time.Time) string {
	t.Helper()
	g := pluginhosttest.NewGuest("response_send", "clock_now")
	if !until.IsZero() {
		now := pluginhosttest.Addr(pluginhosttest.Scratch)
		g.Configure(pluginhosttest.Check(g.Call("clock_now", now), 0),
			now, pluginhosttest.I64Load(0), pluginhosttest.I64Const(until.UnixNano()), pluginhosttest.Op(pluginhosttest.OpI64GtS))
	}
	g.Phase("rz_on_request_headers", nil,
		pluginhosttest.Check(g.Call("response_send", pluginhosttest.I32Const(http.StatusForbidden), g.Str(text)), 0), pluginhosttest.I32Const(1))
	return r.hold(t, text, g.Encode(), pluginartifact.Options{})
}

// hold pushes data, signed, as the artifact that o describes to a repository
// named after name, and returns the image that names it. The registry counts
// who asks from then on.
func (r *registry) hold(t *testing.T, name string, data []byte, o pluginartifact.Options) string {
	t.Helper()
	r.Intercept(nil)
	defer r.Intercept(r.intercept)
	repository := "acme/" + name
	repo, err := signing.NewRepository(signing.Reference{Registry: r.Host(), Repository: repository}, signing.RegistryOptions{RootCAs: r.RootCAs()})
	if err != nil {
		t.Fatal(err)
	}
	o.Sign = r.signer
	return r.Host() + "/" + repository + ":1.0.0@" + pluginartifact.Push(t.Context(), t, repo, data, o).Digest.String()
}

// intercept notes who asks, and answers when the registry is to fail or has
// lost its signatures.
func (r *registry) intercept(w http.ResponseWriter, req *http.Request) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.agents[req.UserAgent()]++
	switch {
	case r.status != 0:
		w.WriteHeader(r.status)
	case r.unsigned && strings.Contains(req.URL.Path, "/referrers/"):
		w.Header().Set("Content-Type", "application/vnd.oci.image.index.v1+json")
		_, _ = io.WriteString(w, `{"schemaVersion":2,"mediaType":"application/vnd.oci.image.index.v1+json","manifests":[]}`)
	default:
		return false
	}
	return true
}

// answer has the registry answer every request with a status, 0 for what
// it holds.
func (r *registry) answer(status int) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.status = status
}

// lose has the registry answer that no artifact has a signature, or no longer.
func (r *registry) lose(signatures bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.unsigned = signatures
}

// callers returns how many requests each User-Agent sent.
func (r *registry) callers() map[string]int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return maps.Clone(r.agents)
}

// addPlugin publishes the suite's Bundle with a Route /denied that runs the
// Plugin of an image, and returns the digest of the Revision.
func (c *cluster) addPlugin(t *testing.T, image, release string) string {
	t.Helper()
	c.variables["RELEASE"] = release
	return c.publish(t, "Run a Plugin in "+c.name, map[string]string{"bundles/" + c.name + "/ruralz.yaml": c.d.bundle(fmt.Sprintf(`apiVersion: ruralz/v1alpha1
kind: Plugin
metadata: {name: deny}
spec: {image: %q, abi: ruralz.plugin.v1, phases: [onRequestHeaders], capabilities: [clock.read, response.send]}
`, image), `apiVersion: ruralz/v1alpha1
kind: Policy
metadata: {name: deny}
spec: {type: plugin, plugin: deny, filterClass: authz, failureMode: closed, config: {}}
`, `apiVersion: ruralz/v1alpha1
kind: Route
metadata: {name: denied}
spec: {match: {path: {prefix: /denied}}, upstreams: [{name: orders}], policies: [{name: deny}]}
`)})
}

// denies reports whether every Node answers /denied with the Plugin's 403
// and its text.
func denies(nodes []*node, text string) bool {
	return !slices.ContainsFunc(nodes, func(n *node) bool {
		r := n.request("/denied")
		return r.status != http.StatusForbidden || r.body != text
	})
}

// relay reads one of a replica's relay counters by its result.
func (r *replica) relay(name, result string) float64 {
	return r.metrics().Sum(name, promtext.L("result", result))
}

// relayed: a Plugin of the Bundle reaches a Node through the relay of the
// replica that holds its stream and never from the registry, which hears
// from replicas alone; while the registry is away, the next Node of that
// replica gets it from the replica's cache.
func relayed(t *testing.T, d *deployment, reg *registry) {
	c := d.newCluster("relayed", "")
	digest := c.addPlugin(t, reg.push(t, "relayed", time.Time{}), "r1")
	c.reaches(t, digest, "complete")
	r := d.replicas[1]
	first := c.newNode(t)
	first.pin(r)
	first.start(t)
	d.clk.until(t, "the Node to run the Plugin", 0, func() bool { return first.ready() && denies(c.nodes, "relayed") })
	if !serve(c.nodes, "r1") {
		t.Error("the Node does not serve the Route without the Plugin")
	}
	d.clk.fresh()
	served, fetched := r.relay(catalog.ControlRelayRequestsTotal, "served"), r.relay(catalog.ControlRelayFetchesTotal, "fetched")
	if served == 0 || fetched == 0 {
		t.Errorf("the relay of %s served %v requests on %v fetches, want the Plugin's", r.name, served, fetched)
	}

	reg.answer(http.StatusServiceUnavailable)
	defer reg.answer(0)
	second := c.newNode(t)
	second.pin(r)
	second.start(t)
	d.clk.until(t, "the next Node to run the Plugin while the registry is away", 0, func() bool { return second.ready() && denies(c.nodes, "relayed") })
	d.clk.fresh()
	if more := r.relay(catalog.ControlRelayRequestsTotal, "served"); more <= served {
		t.Errorf("%s of %s stayed at %v while a Node pulled the Plugin", catalog.ControlRelayRequestsTotal, r.name, more)
	}
	if more := r.relay(catalog.ControlRelayFetchesTotal, "fetched"); more != fetched {
		t.Errorf("%s of %s went from %v to %v, want the cache to answer", catalog.ControlRelayFetchesTotal, r.name, fetched, more)
	}
	for agent, n := range reg.callers() {
		if !strings.HasPrefix(agent, "ruralz-control/") {
			t.Errorf("the registry got %d requests of %q, want requests of replicas alone", n, agent)
		}
	}
	c.stop(t)
}

// once calls do when the first message that adds or changes a resource of a kind
// goes to a Node, before the Node has it, until inject(nil).
func (x *tap) once(kind string, do func()) {
	first := sync.Once{}
	x.inject(func(m message) ([]proto.Message, bool) {
		if slices.ContainsFunc(m.down.GetDelta().GetOps(), func(op *controlv1.DeltaOp) bool { return op.GetKind() == kind && len(op.GetReplace()) > 0 }) {
			first.Do(do)
		}
		return nil, false
	})
}

// failOn has the registry answer with a status from the moment the first
// message with a Plugin goes to a Node, once the Revision was built, and
// returns what ends that.
func (r *registry) failOn(d *deployment, status int) (end func()) {
	d.tap.once("Plugin", func() { r.answer(status) })
	return func() {
		d.tap.inject(nil)
		r.answer(0)
	}
}

// loseOn has the registry lose its signatures from the moment the first
// message with a resource of a kind goes to a Node, once the Revision was
// built, and returns what ends that.
func (r *registry) loseOn(d *deployment, kind string) (end func()) {
	d.tap.once(kind, func() { r.lose(true) })
	return func() {
		d.tap.inject(nil)
		r.lose(false)
	}
}

// expired: a Node refuses for good a Revision it cannot activate, here one
// whose Plugin rejects its config from a moment on that passes while the
// canary set bakes. The leader compiles the Revision, fails with the same
// code, stops the Rollout, delivers the Revision before to the Nodes that
// left it, and shows the code; the Nodes of the batches after are never sent
// the Revision, and no request fails.
func expired(t *testing.T, d *deployment, reg *registry) {
	c := d.newCluster("expired", "{strategy: canary, canary: {percent: 30, bake: 1m}}")
	first := c.release(t, "r1")
	c.reaches(t, first, "complete")
	c.start(t, 3)
	l := d.load(t, gateRate, c.nodes...)
	defer l.stop()
	mark := d.tap.mark()
	second := c.addPlugin(t, reg.push(t, "expired", d.clk.Now().Add(time.Minute)), "r2")
	r := c.reaches(t, second, "rolled-back")
	if r.Code != codeRejected || r.Previous != first || r.Dispatched != 2 {
		t.Errorf("the Rollout reads %+v, want it rolled back to %s for %s of the batch after its canary set", r, first, codeRejected)
	}
	l.stop()
	d.clk.fresh()
	acked, refused := c.answered(t, mark, second)
	if len(acked) != 1 || len(refused) != 1 || slices.Equal(acked, refused) {
		t.Errorf("%v took the Revision and %v refused it, want one Node of three each", acked, refused)
	}
	for _, m := range d.tap.since(mark, isNack) {
		if nack := m.up.GetNack(); nack.GetCode() != codeRejected || nack.GetClass() != controlv1.NackClass_NACK_CLASS_DETERMINISTIC {
			t.Errorf("a Node answered %s, want a deterministic %s", m, codeRejected)
		}
	}
	c.returned(t, first, "r1")
	for _, n := range c.nodes {
		want := 0.0
		if slices.Contains(refused, n.id()) {
			want = 1
		}
		if got := n.metrics().Sum(catalog.ConfigActivationsTotal, promtext.L("result", "rejected", "code", codeRejected)); got != want {
			t.Errorf("%s of Node %s = %v rejected with %s, want %v", catalog.ConfigActivationsTotal, n.name, got, codeRejected, want)
		}
		if bad := l.refused(n); bad != 0 {
			t.Errorf("Node %s failed %d requests: %v", n.name, bad, l.of(n))
		}
	}
	if got := d.counter(catalog.ControlNacksTotal, promtext.L("cluster", c.name, "kind", "deterministic", "code", codeRejected)); got != 1 {
		t.Errorf("%s = %v deterministic %s, want 1", catalog.ControlNacksTotal, got, codeRejected)
	}
	if got := d.counter(catalog.ControlRolloutsTotal, promtext.L("cluster", c.name, "state", "rolled-back")); got != 1 {
		t.Errorf("%s = %v rolled back, want 1", catalog.ControlRolloutsTotal, got)
	}
	c.stop(t)
}

// answered returns the Nodes that acknowledged a Revision since a mark, and
// those that refused it.
func (c *cluster) answered(t *testing.T, mark int, digest string) (acked, refused []string) {
	t.Helper()
	for _, n := range c.nodes {
		answers := c.d.tap.since(mark, of(n.id(), isAnswer))
		if slices.ContainsFunc(answers, func(m message) bool { return m.up.GetAck().GetDigest() == digest }) {
			acked = append(acked, n.id())
		}
		if slices.ContainsFunc(answers, func(m message) bool { return m.up.GetNack().GetDigest() == digest }) {
			refused = append(refused, n.id())
		}
	}
	return acked, refused
}

// returned checks that every Node of the Cluster runs, and is assigned, the
// Revision before the one with the Plugin.
func (c *cluster) returned(t *testing.T, digest, release string) {
	t.Helper()
	for _, n := range c.nodes {
		if !n.ready() || n.request("/denied").status != http.StatusNotFound || !serve([]*node{n}, release) {
			t.Errorf("Node %s does not serve the Revision before", n.name)
		}
		if v := c.d.view(t, n.id()); v.Status.ActiveDigest != digest || v.Status.Owed.Digest != digest {
			t.Errorf("Node %s runs %s and is owed %s, want %s", n.name, v.Status.ActiveDigest, v.Status.Owed.Digest, digest)
		}
	}
}

// vanished: a Node whose replica cannot get a Plugin any more, as the
// registry no longer holds it, is sent the Revision again and again, for the
// replica may get it yet. Once that went on for 4 minutes the Node lags, so
// a canary set without another Node failed, and the Cluster stays on the
// Revision before.
func vanished(t *testing.T, d *deployment, reg *registry) {
	c := d.newCluster("vanished", "{strategy: canary, canary: {percent: 50}}")
	first := c.release(t, "r1")
	c.reaches(t, first, "complete")
	c.start(t, 2)
	image := reg.push(t, "vanished", time.Time{})
	mark := d.tap.mark()
	end := reg.failOn(d, http.StatusNotFound)
	defer end()
	second := c.addPlugin(t, image, "r2")
	r := c.reaches(t, second, "rolled-back")
	if took := r.UpdatedAt.Sub(r.StartedAt); r.Code != codeArtifact || !strings.Contains(r.Reason, " refused the Revision with "+codeArtifact) || r.Previous != first || r.Dispatched != 1 || took < 4*time.Minute {
		t.Errorf("the Rollout reads %+v, want it rolled back to %s for %s once its canary set lagged for 4m", r, first, codeArtifact)
	}
	acked, refused := c.answered(t, mark, second)
	if len(acked) != 0 || len(refused) != 1 {
		t.Errorf("%v took the Revision and %v refused it, want one Node to refuse it", acked, refused)
	}
	nacks := d.tap.since(mark, isNack)
	for _, m := range nacks {
		if nack := m.up.GetNack(); nack.GetCode() != codeArtifact || nack.GetClass() != controlv1.NackClass_NACK_CLASS_TRANSIENT {
			t.Errorf("a Node answered %s, want a transient %s", m, codeArtifact)
		}
	}
	c.returned(t, first, "r1")
	for kind, want := range map[string]int{"transient": len(nacks), "deterministic": 0} {
		if got := d.counter(catalog.ControlNacksTotal, promtext.L("cluster", c.name, "kind", kind)); got != float64(want) {
			t.Errorf("%s = %v %s, want %d", catalog.ControlNacksTotal, got, kind, want)
		}
	}
	c.stop(t)
}

// registryOutage: a Node that cannot get a Plugin because the registry does
// not answer refuses the Revision for now, and is sent it until it can: the
// Rollout waits and completes, and nothing is reverted.
func registryOutage(t *testing.T, d *deployment, reg *registry) {
	c := d.newCluster("outage", "")
	c.reaches(t, c.release(t, "r1"), "complete")
	n := c.start(t, 1)[0]
	image := reg.push(t, "outage", time.Time{})
	mark := d.tap.mark()
	end := reg.failOn(d, http.StatusServiceUnavailable)
	defer end()
	digest := c.addPlugin(t, image, "r2")
	nacks := func() []message { return d.tap.since(mark, of(n.id(), isNack)) }
	d.clk.until(t, "the Node to refuse the Revision twice", 0, func() bool { return len(nacks()) >= 2 })
	if r := c.rollouts(t)[0]; r.State != "progressing" || !serve(c.nodes, "r1") {
		t.Errorf("the Rollout is %s while the registry is away, want progressing with the Revision before served", r.State)
	}
	end()
	if r := c.reaches(t, digest, "complete"); r.Code != "" || r.Revert != nil {
		t.Errorf("the Rollout reads %+v, want it complete without a revert", r)
	}
	if !denies(c.nodes, "outage") || !serve(c.nodes, "r2") {
		t.Error("the Node does not run the Plugin once the registry is back")
	}
	for _, m := range nacks() {
		if nack := m.up.GetNack(); nack.GetClass() != controlv1.NackClass_NACK_CLASS_TRANSIENT || nack.GetDigest() != digest {
			t.Errorf("the Node answered %s, want a transient refusal of %s", m, digest)
		}
	}
	if got := d.counter(catalog.ControlNacksTotal, promtext.L("cluster", c.name, "kind", "transient")); got != float64(len(nacks())) {
		t.Errorf("%s = %v transient, want %d", catalog.ControlNacksTotal, got, len(nacks()))
	}
	if got := d.counter(catalog.ControlNacksTotal, promtext.L("cluster", c.name, "kind", "deterministic")); got != 0 {
		t.Errorf("%s = %v deterministic, want 0", catalog.ControlNacksTotal, got)
	}
	c.stop(t)
}
