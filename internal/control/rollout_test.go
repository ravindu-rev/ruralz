// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package control

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"testing/fstest"
	"time"

	"github.com/ravindu-rev/ruralz/internal/cel"
	"github.com/ravindu-rev/ruralz/internal/clock/clocktest"
	"github.com/ravindu-rev/ruralz/internal/config/loader"
	"github.com/ravindu-rev/ruralz/internal/config/pipeline"
	"github.com/ravindu-rev/ruralz/internal/config/subst"
	"github.com/ravindu-rev/ruralz/internal/control/access"
	"github.com/ravindu-rev/ruralz/internal/control/audit"
	"github.com/ravindu-rev/ruralz/internal/control/config"
	"github.com/ravindu-rev/ruralz/internal/control/fleet"
	"github.com/ravindu-rev/ruralz/internal/control/join"
	"github.com/ravindu-rev/ruralz/internal/control/registry"
	"github.com/ravindu-rev/ruralz/internal/control/replicadir"
	"github.com/ravindu-rev/ruralz/internal/control/rollout"
	"github.com/ravindu-rev/ruralz/internal/controlstore"
	"github.com/ravindu-rev/ruralz/internal/controlstore/raft"
	"github.com/ravindu-rev/ruralz/internal/errcode"
	"github.com/ravindu-rev/ruralz/internal/filter/builtin/checks"
	"github.com/ravindu-rev/ruralz/internal/pluginhost/pluginhosttest"
	"github.com/ravindu-rev/ruralz/internal/signed"
	"github.com/ravindu-rev/ruralz/internal/signing"
	"github.com/ravindu-rev/ruralz/internal/signing/signingtest"
	"github.com/ravindu-rev/ruralz/internal/telemetry/catalog"
	"github.com/ravindu-rev/ruralz/internal/testkit/ociregistry"
	"github.com/ravindu-rev/ruralz/internal/testkit/otlpsink"
	pkiTest "github.com/ravindu-rev/ruralz/internal/testkit/pki"
	"github.com/ravindu-rev/ruralz/internal/testkit/pluginartifact"
	"github.com/ravindu-rev/ruralz/internal/ulid"
	"github.com/ravindu-rev/ruralz/pkg/config/v1alpha1"
)

// trustedServe starts a first replica with a trust root and accepts the
// anchor set that lists its online key, so that it signs.
func (h *harness) trustedServe(extra string) *node {
	h.t.Helper()
	root, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		h.t.Fatal(err)
	}
	der, err := x509.MarshalPKIXPublicKey(&root.PublicKey)
	if err != nil {
		h.t.Fatal(err)
	}
	file := filepath.Join(h.t.TempDir(), "root.pem")
	if err := os.WriteFile(file, pem.EncodeToMemory(&pem.Block{Type: "PUBLIC KEY", Bytes: der}), 0o600); err != nil {
		h.t.Fatal(err)
	}
	n := h.firstServe("trust:\n  rootKeyFile: " + file + "\n" + extra)
	var online []signed.OnlineKey
	waitFor(h.t, "an online key", func() bool {
		online, _, err = n.r.keys.OnlineKeys()
		return err == nil && len(online) == 1
	})
	fingerprint, ok := n.r.serverCAFingerprint()
	if !ok {
		h.t.Fatal("the server CA has no fingerprint")
	}
	now := signed.Time{Time: h.clk.Now().UTC()}
	set, err := signed.Sign(h.t.Context(), signed.KeySigner{Key: root}, signed.AnchorSet{
		Version: now, StoreEpoch: now, OnlineKeys: online, ServerCAFingerprint: fingerprint,
	})
	if err != nil {
		h.t.Fatal(err)
	}
	if _, err := n.r.keys.AcceptAnchorSet(h.t.Context(), set, nil); err != nil {
		h.t.Fatal(err)
	}
	return n
}

// propose commits records another part of Ruralz Control would.
func (n *node) propose(content []controlstore.Object, ops ...controlstore.Op) {
	n.h.t.Helper()
	if _, err := n.r.store.Propose(n.h.t.Context(), controlstore.Proposal{Content: content, Ops: ops}); err != nil {
		n.h.t.Fatal(err)
	}
}

// record returns the op that writes a record.
func (n *node) record(bucket, key string, rec any) controlstore.Op {
	n.h.t.Helper()
	op, err := fleet.Put(bucket, key, rec, controlstore.Cond{})
	if err != nil {
		n.h.t.Fatal(err)
	}
	return op
}

// build defines Environment prod with Cluster eu, records a Revision of it
// with its build, and returns the Revision's digest.
func (n *node) build(content string) controlstore.Digest {
	n.h.t.Helper()
	o := controlstore.Object{Kind: controlstore.KindRevision, Format: "ruralz.canonical.v1", Data: []byte(content)}
	d := o.Digest()
	now := n.h.clk.Now().UTC()
	id, err := ulid.New(now, rand.Reader)
	if err != nil {
		n.h.t.Fatal(err)
	}
	source := fleet.Source{Kind: fleet.SourceGit, Name: "https://git.example/config", Ref: "a1", Time: now}
	meta, err := json.Marshal(fleet.RevisionMeta{Source: source, Levels: map[string]uint32{"ruralz/v1alpha1": 1}})
	if err != nil {
		n.h.t.Fatal(err)
	}
	n.propose(
		[]controlstore.Object{o},
		n.record(fleet.BucketEnvironments, "prod", fleet.Environment{Name: "prod"}),
		n.record(fleet.BucketClusters, "eu", fleet.Cluster{Name: "eu", Spec: v1alpha1.ClusterSpec{Environment: "prod"}}),
		controlstore.RecordRevision{Revision: controlstore.RevisionRecord{Environment: "prod", Digest: d, Meta: meta}},
		n.record(fleet.BucketBuilds, fleet.Key("prod", id.String()), fleet.Build{ID: id.String(), Environment: "prod", Source: source, Digest: d, At: now}),
	)
	return d
}

// rollouts returns the Rollouts of Cluster eu.
func (n *node) rollouts() []fleet.Rollout {
	n.h.t.Helper()
	var out []fleet.Rollout
	var err error
	if viewErr := n.r.store.View(func(v controlstore.View) { out, err = fleet.Rollouts(v, "eu") }); viewErr != nil || err != nil {
		n.h.t.Fatal(viewErr, err)
	}
	return out
}

// TestRolloutCompilerFetchesArtifacts: a NACK about a Plugin artifact
// reproduces when the artifact that registries[] serves fails the same
// check, not when it passes, and cannot be told while the registry does not
// answer.
func TestRolloutCompilerFetchesArtifacts(t *testing.T) {
	reg := ociregistry.Start(t, ociregistry.Options{})
	repo, err := signing.NewRepository(signing.Reference{Registry: reg.Host(), Repository: "acme/deny"}, signing.RegistryOptions{RootCAs: reg.RootCAs()})
	if err != nil {
		t.Fatal(err)
	}
	key := signingtest.NewKey(t)
	policy, err := json.Marshal(map[string]any{"keys": []string{string(key.PublicKeyPEM(t))}})
	if err != nil {
		t.Fatal(err)
	}
	clk := clocktest.New(testStart)
	r := &replica{clk: clk}
	r.sources.registries = registry.New(registry.Options{
		Registries:  func() []config.Registry { return []config.Registry{{Host: reg.Host()}} },
		TrustPolicy: func() ([]byte, error) { return policy, nil },
		RootCAs:     reg.RootCAs(), Clock: clk,
	})
	compiler, err := r.rolloutCompiler()
	if err != nil {
		t.Fatal(err)
	}
	c, err := cel.New()
	if err != nil {
		t.Fatal(err)
	}
	offline, err := pipeline.New(pipeline.Options{Checks: checks.Table(), ConfigSchemas: checks.ConfigSchemas(), Engines: checks.Engines(), CEL: c})
	if err != nil {
		t.Fatal(err)
	}
	push := func(bin []byte, sign *signingtest.Key) string {
		t.Helper()
		return reg.Host() + "/acme/deny@" + pluginartifact.Push(t.Context(), t, repo, bin, pluginartifact.Options{Sign: sign}).Digest.String()
	}
	codes := func(image string) ([]string, error) {
		t.Helper()
		bundle := gitBundle + "---\napiVersion: ruralz/v1alpha1\nkind: Plugin\nmetadata: {name: deny}\nspec: {image: \"" + image + "\", abi: ruralz.plugin.v1, phases: [onRequestHeaders], capabilities: [response.send]}\n" +
			"---\napiVersion: ruralz/v1alpha1\nkind: Policy\nmetadata: {name: deny}\nspec: {type: plugin, plugin: deny, filterClass: authz, failureMode: closed, config: {}}\n"
		res, err := offline.Run(t.Context(), pipeline.Request{
			Source:    loader.Source{FS: fstest.MapFS{"ruralz.yaml": {Data: []byte(bundle)}}, Path: "."},
			Variables: subst.Environ([]string{"ORDERS_ADDR=orders:80"}),
		})
		if err != nil || res.Validated == nil {
			t.Fatalf("the Revision does not build: %v, %v", res, err)
		}
		rev := res.Validated.Revision
		d, err := controlstore.ParseDigest(rev.Digest.String())
		if err != nil {
			t.Fatal(err)
		}
		return compiler.Codes(t.Context(), d, rev.Content)
	}
	g := pluginhosttest.NewGuest("response_send")
	g.Phase("rz_on_request_headers", nil, pluginhosttest.Check(g.Call("response_send", pluginhosttest.I32Const(403), g.Str("denied")), 0), pluginhosttest.I32Const(1))
	passes := push(g.Encode(), key)
	for _, tt := range []struct {
		name, image string
		want        []string
	}{
		{"a Plugin that passes", passes, nil},
		{"one no trusted key signed", push(append(g.Encode(), 0, 1, 0), nil), []string{"RZ-CFG-033"}},
		{"one that is no module", push([]byte("no module"), key), []string{"RZ-CFG-047"}},
	} {
		if got, err := codes(tt.image); err != nil || !slices.Equal(got, tt.want) {
			t.Errorf("%s: codes %q, %v, want %q", tt.name, got, err, tt.want)
		}
	}
	reg.Intercept(func(w http.ResponseWriter, _ *http.Request) bool {
		w.WriteHeader(http.StatusServiceUnavailable)
		return true
	})
	if got, err := codes(passes); err == nil {
		t.Errorf("while the registry does not answer: codes %q, want an error", got)
	}
}

// TestRolloutsKeepTheKeysOfTheRevocationFeeds: the engine, which retires
// the online keys nothing committed needs, asks the revocation feeds too,
// whose marks the active key signed.
func TestRolloutsKeepTheKeysOfTheRevocationFeeds(t *testing.T) {
	h := newHarness(t)
	b, _ := h.revocable(t)
	signer, err := b.n.r.keys.Signer()
	if err != nil {
		t.Fatal(err)
	}
	active, err := signed.KeyID(signer.Public())
	if err != nil {
		t.Fatal(err)
	}
	o, err := b.n.r.rolloutOptions()
	if err != nil {
		t.Fatal(err)
	}
	if other := "sha256:" + strings.Repeat("0", 64); o.Signs == nil || !o.Signs(active) || o.Signs(other) {
		t.Errorf("the feeds do not keep the key %s that signs them, or keep %s", active, other)
	}
}

// TestRolloutsRunOnTheLeader: the leader promotes a build, rolls its
// Revision out, audits it, exports what came of it and answers what only a
// leader knows, and goes on after a restart.
func TestRolloutsRunOnTheLeader(t *testing.T) {
	h := newHarness(t)
	n := h.trustedServe("metrics:\n  prometheus:\n    url: https://metrics.example:9090\n    caFile: /etc/metrics/ca.pem\n    tokenFile: /etc/metrics/token\n")
	if got, want := n.r.prometheus(), (rollout.Prometheus{URL: "https://metrics.example:9090", CAFile: "/etc/metrics/ca.pem", TokenFile: "/etc/metrics/token"}); got != want {
		t.Errorf("the external gates query %+v, want %+v", got, want)
	}
	d := n.build("content a")
	waitFor(t, "the Rollout to complete", func() bool {
		h.clk.Advance(time.Second)
		rs := n.rollouts()
		return len(rs) == 1 && rs[0].State == fleet.RolloutComplete
	})
	r := n.rollouts()[0]
	if r.Digest != d || r.Environment != "prod" {
		t.Errorf("the Rollout is %+v", r)
	}
	if !n.hasAudit(audit.ActionRolloutChanged, d.String()) {
		t.Error("the Rollout is not audited")
	}
	waitFor(t, "the Rollout metrics", func() bool {
		h.clk.Advance(5 * time.Second)
		_, body := n.admin(t, "/metrics", true)
		return strings.Contains(body, `ruralz_control_rollouts_total{cluster="eu",state="complete"} 1`) &&
			strings.Contains(body, `ruralz_control_rollouts_total{cluster="eu",state="failed"} 0`) &&
			strings.Contains(body, `ruralz_control_rollout_state_info{cluster="eu",state="complete"} 1`)
	})
	if p, err := n.r.rollouts.Progress(t.Context(), r.ID); err != nil || p.Rollout.ID != r.ID {
		t.Errorf("Progress = %+v, %v", p, err)
	}

	n.stop()
	delete(n.env, EnvAdvertise)
	n.start()
	waitFor(t, "the restarted leader's engine", func() bool {
		_, err := n.r.rollouts.Drift(t.Context())
		return err == nil
	})
	by := rollout.Operator{User: "omar", Who: access.Who{Actor: audit.Actor{Kind: "user", Name: "omar"}, Role: access.RoleOperator}}
	_, err := n.r.rollouts.StartRollout(t.Context(), "eu", d, by)
	if code, _ := errcode.CodeOf(err); code != rollout.CodeTransition {
		t.Errorf("a Rollout of what the Cluster serves = %v, want RZ-CP-008", err)
	}
	if n := len(n.rollouts()); n != 1 {
		t.Errorf("%d Rollouts after the restart, want 1", n)
	}
}

// TestRolloutBatchesAreTraced: a replica that exports traces sends the span
// of each batch of a Rollout to its collector, and no span is named
// ruralz.*, as those of a Node's requests are.
func TestRolloutBatchesAreTraced(t *testing.T) {
	ca, err := pkiTest.NewCA(pkiTest.CAOptions{})
	if err != nil {
		t.Fatal(err)
	}
	leaf, err := ca.Server("127.0.0.1")
	if err != nil {
		t.Fatal(err)
	}
	serverTLS, err := leaf.ServerTLS(nil)
	if err != nil {
		t.Fatal(err)
	}
	sink, err := otlpsink.Start(t.Context(), otlpsink.Config{TLS: serverTLS})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = sink.Close() })
	caFile := filepath.Join(t.TempDir(), "collector-ca.crt")
	if err := os.WriteFile(caFile, ca.CertPEM, 0o600); err != nil {
		t.Fatal(err)
	}
	h := newHarness(t)
	n := h.trustedServe("telemetry:\n  otlp:\n    endpoint: https://" + sink.Addr() + "\n    caFile: " + caFile + "\n")
	n.build("content a")
	waitFor(t, "the span of the only batch", func() bool {
		h.clk.Advance(time.Second)
		return len(sink.Spans()) > 0
	})
	r := n.rollouts()[0]
	id, err := ulid.Parse(r.ID)
	if err != nil {
		t.Fatal(err)
	}
	spans := sink.Spans()
	if len(spans) != 1 {
		t.Errorf("%d spans, want 1", len(spans))
	}
	for _, s := range spans {
		if s.Name() != catalog.SpanRolloutBatch || strings.HasPrefix(s.Name(), "ruralz.") {
			t.Errorf("the span is named %q", s.Name())
		}
		if s.TraceID() != hex.EncodeToString(id[:]) || s.AttrString(catalog.AttrRollout) != r.ID || s.AttrString(catalog.AttrOutcome) != "passed" {
			t.Errorf("the span is of trace %s, rollout %s, outcome %s, want it of rollout %s", s.TraceID(), s.AttrString(catalog.AttrRollout), s.AttrString(catalog.AttrOutcome), r.ID)
		}
	}
}

// oneNode is a Control Stream with one Node.
type oneNode struct{ of fleet.NodeStatus }

func (l oneNode) Node(id string) (fleet.NodeStatus, bool) { return l.of, id == l.of.NodeID }

func (l oneNode) Nodes(cluster string) []fleet.NodeStatus {
	if cluster != "" && cluster != l.of.Cluster {
		return nil
	}
	return []fleet.NodeStatus{l.of}
}

func (oneNode) Steady() time.Time { return testStart.Add(-time.Hour) }

func (oneNode) Changed() <-chan struct{} { return nil }

// TestRolloutsSeeNodesAndReplicas: the engine sees the Nodes of the
// replica's Control Stream, and judges their binary versions by the newest
// replica's.
func TestRolloutsSeeNodesAndReplicas(t *testing.T) {
	h := newHarness(t)
	h.binary = "0.2.0"
	n1 := h.trustedServe("")
	n1.build("content a")
	waitFor(t, "the leader's own report", func() bool {
		return n1.r.newestBinary() == controlstore.Version{Major: 0, Minor: 2}
	})

	tok, err := n1.r.joiner.Mint(t.Context(), join.MintOptions{Peer: n1.advertise()})
	if err != nil {
		t.Fatal(err)
	}
	h.binary = "0.3.0"
	n2 := h.newNode("")
	if _, err := (join.Client{Clock: h.clk}).JoinDir(t.Context(), replicadir.Dir{Root: n2.dir}, tok.String(), "", n2.advertise()); err != nil {
		t.Fatal(err)
	}
	n2.start()
	waitFor(t, "the newer replica's report", func() bool {
		h.clk.Advance(raft.ReportInterval)
		return n1.r.newestBinary() == controlstore.Version{Major: 0, Minor: 3}
	})

	// The engine that leads keeps the view it was built with; another one
	// shows what the service hands an engine.
	n1.r.live = oneNode{fleet.NodeStatus{NodeID: "node-1", Cluster: "eu", Connected: true, BinaryVersion: "0.1.0"}}
	if _, err := n1.r.rolloutService(); err != nil {
		t.Fatal(err)
	}
	term := n1.r.rollouts.Begin()
	defer term.End()
	drift, err := n1.r.rollouts.Drift(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if !slices.ContainsFunc(drift, func(d rollout.Drift) bool {
		return d.Kind == rollout.DriftBinary && d.NodeID == "node-1" && strings.HasSuffix(d.Detail, "than Ruralz Control's 0.3")
	}) {
		t.Errorf("the Drift is %+v, want that Node node-1 is more than one minor version behind the newest replica", drift)
	}
}
