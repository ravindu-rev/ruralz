// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package relay

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ravindu-rev/ruralz/internal/clock/clocktest"
	"github.com/ravindu-rev/ruralz/internal/config/hub"
	"github.com/ravindu-rev/ruralz/internal/config/revision"
	"github.com/ravindu-rev/ruralz/internal/control/fleet"
	"github.com/ravindu-rev/ruralz/internal/controlstore"
	"github.com/ravindu-rev/ruralz/internal/controlstream"
	"github.com/ravindu-rev/ruralz/internal/nodecert"
	"github.com/ravindu-rev/ruralz/internal/relayref"
	"github.com/ravindu-rev/ruralz/internal/signing"
	"github.com/ravindu-rev/ruralz/internal/signing/signingtest"
	"github.com/ravindu-rev/ruralz/internal/telemetry/aggregate"
	"github.com/ravindu-rev/ruralz/internal/telemetry/catalog"
	"github.com/ravindu-rev/ruralz/internal/telemetry/emit"
	"github.com/ravindu-rev/ruralz/internal/testkit/ociregistry"
	"github.com/ravindu-rev/ruralz/internal/testkit/pki"
	"github.com/ravindu-rev/ruralz/internal/testkit/pluginartifact"
)

// repository is the upstream repository of every test artifact.
const repository = "acme/geo"

// nodeID is the enrolled Node's.
const nodeID = "01JZ0000000000000000000000"

func startTime() time.Time { return time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC) }

// store is a Control Store machine that takes the store's own ops too, as
// the leader's retention commits them, with a content store.
type store struct {
	t     *testing.T
	m     *controlstore.Machine
	mu    sync.Mutex
	index uint64
	// objects is the content store.
	objects map[controlstore.Digest]string
	// reading, when set, runs at every read of the content store, whose
	// error it returns.
	reading func(ctx context.Context) error
}

func newStore(t *testing.T) *store {
	t.Helper()
	v := controlstore.Version{Minor: 2}
	s := &store{t: t, m: controlstore.NewMachine(v), objects: map[controlstore.Digest]string{}}
	s.apply(controlstore.InitVersion{Version: v})
	return s
}

// apply commits ops as one entry.
func (s *store) apply(ops ...controlstore.Op) {
	s.t.Helper()
	s.mu.Lock()
	defer s.mu.Unlock()
	data, err := controlstore.EncodeCommand(controlstore.Command{Version: controlstore.Version{Minor: 2}, At: startTime(), Ops: ops})
	if err != nil {
		s.t.Fatal(err)
	}
	s.index++
	res, err := s.m.Apply(s.index, data)
	if err != nil || res.Rejected != nil {
		s.t.Fatalf("apply: %v, rejected: %v", err, res.Rejected)
	}
}

// View runs fn on the state.
func (s *store) View(fn func(controlstore.View)) error { s.m.View(fn); return nil }

// Changed is closed once the next entry applies.
func (s *store) Changed() <-chan struct{} { return s.m.Changed() }

// Content returns an object of the content store.
func (s *store) Content(ctx context.Context, d controlstore.Digest) (controlstore.Object, error) {
	s.mu.Lock()
	data, ok := s.objects[d]
	reading := s.reading
	s.mu.Unlock()
	if reading != nil {
		if err := reading(ctx); err != nil {
			return controlstore.Object{}, err
		}
	}
	if !ok {
		return controlstore.Object{}, fmt.Errorf("%w: no peer holds %s", controlstore.ErrNotFound, d)
	}
	return controlstore.Object{Kind: controlstore.KindPinned, Data: []byte(data)}, nil
}

// onRead makes fn run at every read of the content store.
func (s *store) onRead(fn func(ctx context.Context) error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.reading = fn
}

// pin puts files into the content store and records the one Revision of
// environment, which pins them.
func (s *store) pin(environment string, files ...string) controlstore.Digest {
	s.t.Helper()
	d := controlstore.Sum([]byte(environment + "/one"))
	rec := controlstore.RevisionRecord{Environment: environment, Digest: d, Meta: []byte("{}"), RecordedAt: startTime()}
	s.mu.Lock()
	for _, f := range files {
		s.objects[controlstore.Sum([]byte(f))] = f
		rec.Pinned = append(rec.Pinned, controlstore.Sum([]byte(f)))
	}
	s.mu.Unlock()
	slices.SortFunc(rec.Pinned, func(a, b controlstore.Digest) int { return slices.Compare(a[:], b[:]) })
	s.apply(controlstore.RecordRevision{Revision: rec})
	return d
}

// record records a Revision of environment, named by label, whose artifacts
// are refs.
func (s *store) record(environment, label string, refs ...string) controlstore.Digest {
	s.t.Helper()
	d := controlstore.Sum([]byte(environment + "/" + label))
	meta, err := json.Marshal(fleet.RevisionMeta{Artifacts: refs})
	if err != nil {
		s.t.Fatal(err)
	}
	s.apply(controlstore.RecordRevision{Revision: controlstore.RevisionRecord{Environment: environment, Digest: d, Meta: meta, RecordedAt: startTime()}})
	return d
}

// retire records enough Revisions without artifacts for d to be past the
// ones an Environment keeps, then deletes it as the leader's retention
// does.
func (s *store) retire(environment string, d controlstore.Digest) {
	s.t.Helper()
	for i := range controlstore.RevisionsKept {
		s.record(environment, fmt.Sprintf("later %s %d", d, i))
	}
	s.apply(controlstore.DeleteRevision{Environment: environment, Digest: d})
}

// meter is a replica's metric registry, which refuses what the catalog does
// not hold, whose counts a test can read.
type meter struct {
	*aggregate.Registry
	mu     sync.Mutex
	counts map[string]*count
	gauges map[string]func() int64
}

// count is a counter a test can read.
type count struct{ n atomic.Int64 }

// Add counts n.
func (c *count) Add(_ emit.Stripe, n uint64) { c.n.Add(int64(n)) } //nolint:gosec // G115: a test's small count.

// Counter returns the counter of one label set the catalog holds.
func (m *meter) Counter(name string, values ...string) (emit.Counter, error) {
	if _, err := m.Registry.Counter(name, values...); err != nil {
		return nil, err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	c := &count{}
	m.counts[strings.Join(append([]string{name}, values...), " ")] = c
	return c, nil
}

// GaugeFunc records the gauge of one label set the catalog holds.
func (m *meter) GaugeFunc(name string, values []string, f func() int64) error {
	if err := m.Registry.GaugeFunc(name, values, f); err != nil {
		return err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	m.gauges[strings.Join(append([]string{name}, values...), " ")] = f
	return nil
}

// values returns every series that is not zero.
func (m *meter) values() map[string]int64 {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := map[string]int64{}
	for name, c := range m.counts {
		if n := c.n.Load(); n != 0 {
			out[name] = n
		}
	}
	for name, f := range m.gauges {
		if n := f(); n != 0 {
			out[name] = n
		}
	}
	return out
}

// harness is a relay between an in-process registry and a Node.
type harness struct {
	t        *testing.T
	clk      *clocktest.Fake
	store    *store
	upstream *ociregistry.Server
	push     *signing.Repository
	key      *signingtest.Key
	dir      string
	meter    *meter
	relay    *Relay

	// environment is the Environment of the asking Node's Cluster,
	// revoked why it is refused, nil for an enrolled Node, and unserving why
	// the replica would keep no stream of a Node, nil while it would.
	environment        atomic.Pointer[string]
	revoked, unserving atomic.Pointer[error]
	// allowed reports whether the allowlist holds the registry.
	allowed atomic.Bool
	// down makes the registry answer 503.
	down atomic.Bool
}

func newHarness(t *testing.T) *harness {
	t.Helper()
	h := &harness{
		t: t, clk: clocktest.New(startTime()), store: newStore(t), upstream: ociregistry.Start(t, ociregistry.Options{}),
		key: signingtest.NewKey(t), dir: t.TempDir(),
	}
	h.allowed.Store(true)
	h.in("prod")
	h.answer(nil)
	push, err := signing.NewRepository(signing.Reference{Registry: h.upstream.Host(), Repository: repository}, signing.RegistryOptions{RootCAs: h.upstream.RootCAs()})
	if err != nil {
		t.Fatal(err)
	}
	h.push = push
	h.relay = h.start()
	return h
}

// in places the asking Node in a Cluster of environment.
func (h *harness) in(environment string) { h.environment.Store(&environment) }

// answer makes the registry answer through fn while it is up; fn returns
// whether it did.
func (h *harness) answer(fn func(w http.ResponseWriter, req *http.Request) bool) {
	h.upstream.Intercept(func(w http.ResponseWriter, req *http.Request) bool {
		if h.down.Load() {
			w.WriteHeader(http.StatusServiceUnavailable)
			return true
		}
		return fn != nil && fn(w, req)
	})
}

// start returns a relay over the harness's cache directory: another
// replica's process, or the same one started again.
func (h *harness) start() *Relay {
	h.t.Helper()
	reg, err := aggregate.New(aggregate.Options{Clock: h.clk, Stripes: 1, Families: catalog.ControlFamilies()})
	if err != nil {
		h.t.Fatal(err)
	}
	h.meter = &meter{Registry: reg, counts: map[string]*count{}, gauges: map[string]func() int64{}}
	r, err := New(Options{
		Store: h.store, Dir: h.dir, Meter: h.meter, Clock: h.clk,
		Admit: func(_ controlstore.View, p controlstream.Peer) (fleet.Node, error) {
			if err := h.revoked.Load(); err != nil {
				return fleet.Node{}, *err
			}
			return fleet.Node{ID: p.NodeID, Cluster: p.Cluster, Environment: *h.environment.Load()}, nil
		},
		Serving: func() error {
			if err := h.unserving.Load(); err != nil {
				return *err
			}
			return nil
		},
		Registry: func(registry, repository string) (*signing.Repository, error) {
			if !h.allowed.Load() {
				return nil, fmt.Errorf("%s is not in registries[]", registry)
			}
			return signing.NewRepository(signing.Reference{Registry: registry, Repository: repository},
				signing.RegistryOptions{RootCAs: h.upstream.RootCAs(), Clock: h.clk})
		},
	})
	if err != nil {
		h.t.Fatal(err)
	}
	h.t.Cleanup(r.stop)
	return r
}

// plugin pushes a Plugin artifact holding bin, signed by the harness's
// key when sign is true, and returns its reference as a Revision names it.
func (h *harness) plugin(bin string, sign bool) string {
	h.t.Helper()
	var o pluginartifact.Options
	if sign {
		o.Sign = h.key
	}
	d := pluginartifact.Push(h.t.Context(), h.t, h.push, []byte(bin), o)
	return h.upstream.Host() + "/" + repository + "@" + d.Digest.String()
}

// sign attaches another signature to the artifact ref.
func (h *harness) sign(ref string) {
	h.t.Helper()
	d := digestOf(h.t, ref)
	raw, ok := h.upstream.Manifest(repository, d.String())
	if !ok {
		h.t.Fatalf("no manifest %s", d)
	}
	st, err := signing.SignatureStatement(d, nil)
	if err != nil {
		h.t.Fatal(err)
	}
	subject := signing.Descriptor{MediaType: signing.MediaTypeImageManifest, Digest: d, Size: int64(len(raw))}
	if _, err := signing.PushSignature(h.t.Context(), h.push, subject, h.key.Sign(h.t, st, nil), startTime()); err != nil {
		h.t.Fatal(err)
	}
}

// digestOf returns the digest ref pins.
func digestOf(t *testing.T, ref string) revision.Digest {
	t.Helper()
	r, err := signing.ParseReference(ref)
	if err != nil {
		t.Fatal(err)
	}
	return r.Digest
}

// layerOf returns the digest of the one layer of the artifact ref.
func (h *harness) layerOf(ref string) revision.Digest {
	h.t.Helper()
	raw, ok := h.upstream.Manifest(repository, digestOf(h.t, ref).String())
	if !ok {
		h.t.Fatalf("no manifest of %s", ref)
	}
	m, err := signing.ParseManifest(raw)
	if err != nil || len(m.Blobs) != 2 {
		h.t.Fatalf("manifest of %s: %+v, %v", ref, m, err)
	}
	return m.Blobs[1].Digest
}

// signaturesOf returns the digests of the signature manifests of ref and
// of the bundle each carries.
func (h *harness) signaturesOf(ref string) (manifests, bundles []revision.Digest) {
	h.t.Helper()
	for _, s := range h.upstream.Referrers(repository, digestOf(h.t, ref).String()) {
		d, err := revision.Parse(s.Digest)
		if err != nil {
			h.t.Fatal(err)
		}
		raw, _ := h.upstream.Manifest(repository, s.Digest)
		m, err := signing.ParseManifest(raw)
		if err != nil || len(m.Blobs) != 2 {
			h.t.Fatalf("signature %s: %+v, %v", d, m, err)
		}
		manifests, bundles = append(manifests, d), append(bundles, m.Blobs[1].Digest)
	}
	return manifests, bundles
}

// asked counts the requests the registry received whose path holds part.
func (h *harness) asked(part string) int {
	n := 0
	for _, r := range h.upstream.Requests() {
		if r.Method == http.MethodGet && strings.Contains(r.Path, part) {
			n++
		}
	}
	return n
}

// certificate returns a Node certificate as a verified connection shows it.
func certificate(t *testing.T) *x509.Certificate {
	t.Helper()
	ca, err := pki.NewCA(pki.CAOptions{})
	if err != nil {
		t.Fatal(err)
	}
	leaf, err := ca.Client("", nodecert.Identity{Cluster: "eu", NodeID: nodeID}.URI().String())
	if err != nil {
		t.Fatal(err)
	}
	c, err := leaf.TLSCertificate()
	if err != nil {
		t.Fatal(err)
	}
	cert, err := x509.ParseCertificate(c.Certificate[0])
	if err != nil {
		t.Fatal(err)
	}
	return cert
}

// answered is what a relay answered.
type answered struct {
	StatusCode int
	Header     http.Header
	body       string
}

// do sends one request to r with a Node certificate and returns the
// answer.
func do(t *testing.T, r *Relay, method, path string, header ...string) answered {
	t.Helper()
	req := httptest.NewRequestWithContext(t.Context(), method, path, nil)
	req.TLS = &tls.ConnectionState{VerifiedChains: [][]*x509.Certificate{{certificate(t)}}}
	for i := 0; i+1 < len(header); i += 2 {
		req.Header.Set(header[i], header[i+1])
	}
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)
	resp := w.Result()
	defer func() { _ = resp.Body.Close() }()
	b, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Error(err)
	}
	return answered{StatusCode: resp.StatusCode, Header: resp.Header, body: string(b)}
}

// path is the relay's path of an object of the test repository.
func (h *harness) path(kind string, d revision.Digest) string {
	h.t.Helper()
	name, err := relayref.Repository(h.upstream.Host(), repository)
	if err != nil {
		h.t.Fatal(err)
	}
	return Prefix + name + "/" + kind + "/" + d.String()
}

// node serves r over TLS and returns the repository a Node pulls ref
// through: the client every registry pull uses.
func (h *harness) node(r *Relay, ref string) *signing.Repository {
	h.t.Helper()
	parsed, err := signing.ParseReference(ref)
	if err != nil {
		h.t.Fatal(err)
	}
	name, err := relayref.Repository(parsed.Registry, parsed.Repository)
	if err != nil {
		h.t.Fatal(err)
	}
	return h.client(r, name)
}

// client serves r over TLS and returns its repository name as a Node opens
// it.
func (h *harness) client(r *Relay, name string) *signing.Repository {
	h.t.Helper()
	ca, err := pki.NewCA(pki.CAOptions{})
	if err != nil {
		h.t.Fatal(err)
	}
	leaf, err := ca.Server("127.0.0.1")
	if err != nil {
		h.t.Fatal(err)
	}
	cert, err := leaf.TLSCertificate()
	if err != nil {
		h.t.Fatal(err)
	}
	chains := [][]*x509.Certificate{{certificate(h.t)}}
	srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		req.TLS.VerifiedChains = chains
		r.ServeHTTP(w, req)
	}))
	srv.TLS = &tls.Config{Certificates: []tls.Certificate{cert}, MinVersion: tls.VersionTLS13}
	srv.EnableHTTP2 = true
	srv.StartTLS()
	h.t.Cleanup(srv.Close)
	repo, err := signing.NewRepository(signing.Reference{Registry: strings.TrimPrefix(srv.URL, "https://"), Repository: name},
		signing.RegistryOptions{RootCAs: ca.Pool()})
	if err != nil {
		h.t.Fatal(err)
	}
	return repo
}

// pull pulls the Plugin artifact ref through repo as a Node does, its
// signature checked against the harness's key.
func (h *harness) pull(repo *signing.Repository, ref string) (string, error) {
	h.t.Helper()
	pk, err := signing.ParsePublicKey(h.key.PublicKeyPEM(h.t))
	if err != nil {
		h.t.Fatal(err)
	}
	v, err := signing.NewSigstoreVerifier(signing.Policy{Keys: []*signing.PublicKey{pk}})
	if err != nil {
		h.t.Fatal(err)
	}
	p, err := signing.PullArtifact(h.t.Context(), repo, signing.Descriptor{Digest: digestOf(h.t, ref)}, signing.ArtifactOptions{
		ArtifactLayout: signing.ArtifactLayout{
			ArtifactType: hub.ArtifactTypePlugin, ConfigMediaType: hub.MediaTypePluginConfig, LayerMediaType: hub.MediaTypeWasm, Layers: 1,
		},
		Code: signing.CodeArtifact, SignatureCode: signing.CodeSignature, Verifier: v,
	})
	if err != nil {
		return "", err
	}
	return string(p.Layers[0].Data), nil
}
