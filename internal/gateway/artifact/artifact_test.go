// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package artifact

import (
	"context"
	"encoding/json"
	"errors"
	"math"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ravindu-rev/ruralz/internal/config/hub"
	"github.com/ravindu-rev/ruralz/internal/config/pinned"
	"github.com/ravindu-rev/ruralz/internal/config/revision"
	"github.com/ravindu-rev/ruralz/internal/egress"
	"github.com/ravindu-rev/ruralz/internal/errcode"
	"github.com/ravindu-rev/ruralz/internal/signing"
	"github.com/ravindu-rev/ruralz/internal/signing/signingtest"
	"github.com/ravindu-rev/ruralz/internal/testkit/allocs"
	"github.com/ravindu-rev/ruralz/internal/testkit/ociregistry"
	"github.com/ravindu-rev/ruralz/internal/testkit/pluginartifact"
)

// emptyConfig is the OCI empty config.
const emptyConfig = "{}"

// created is the signatures' creation time.
var created = time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)

// registry is an in-process registry holding policy artifacts, and a way
// to make it stop answering.
type registry struct {
	s    *ociregistry.Server
	repo *signing.Repository
	down atomic.Bool
}

// newRegistry starts a registry whose repository is acme/policies.
func newRegistry(t *testing.T) *registry {
	t.Helper()
	g := &registry{s: ociregistry.Start(t, ociregistry.Options{})}
	g.s.Intercept(func(w http.ResponseWriter, _ *http.Request) bool {
		if g.down.Load() {
			w.WriteHeader(http.StatusServiceUnavailable)
			return true
		}
		return false
	})
	r, err := signing.NewRepository(signing.Reference{Registry: g.s.Host(), Repository: "acme/policies"}, g.options())
	if err != nil {
		t.Fatal(err)
	}
	g.repo = r
	return g
}

// options are the registry options a store reaches it with.
func (g *registry) options() signing.RegistryOptions {
	return signing.RegistryOptions{RootCAs: g.s.RootCAs()}
}

// push pushes a policy artifact of artifactType with layers, each a
// media type, title and content, signed by k unless k is nil, and returns
// its pinned reference.
func (g *registry) push(t *testing.T, artifactType string, k *signingtest.Key, layers ...[3]string) string {
	t.Helper()
	ctx := t.Context()
	cfg, err := g.repo.PushBlob(ctx, signing.MediaTypeEmpty, []byte(emptyConfig))
	if err != nil {
		t.Fatal(err)
	}
	type desc struct {
		MediaType   string            `json:"mediaType"`
		Digest      string            `json:"digest"`
		Size        int64             `json:"size"`
		Annotations map[string]string `json:"annotations,omitempty"`
	}
	m := struct {
		SchemaVersion int    `json:"schemaVersion"`
		MediaType     string `json:"mediaType"`
		ArtifactType  string `json:"artifactType"`
		Config        desc   `json:"config"`
		Layers        []desc `json:"layers"`
	}{2, signing.MediaTypeImageManifest, artifactType, desc{MediaType: cfg.MediaType, Digest: cfg.Digest.String(), Size: cfg.Size}, nil}
	for _, l := range layers {
		d, err := g.repo.PushBlob(ctx, l[0], []byte(l[2]))
		if err != nil {
			t.Fatal(err)
		}
		m.Layers = append(m.Layers, desc{MediaType: l[0], Digest: d.Digest.String(), Size: d.Size, Annotations: map[string]string{signing.AnnotationTitle: l[1]}})
	}
	raw, err := json.Marshal(m)
	if err != nil {
		t.Fatal(err)
	}
	md, err := g.repo.PushManifest(ctx, signing.MediaTypeImageManifest, raw, "")
	if err != nil {
		t.Fatal(err)
	}
	if k != nil {
		st, err := signing.SignatureStatement(md.Digest, nil)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := signing.PushSignature(ctx, g.repo, md, k.Sign(t, st, nil), created); err != nil {
			t.Fatal(err)
		}
	}
	return g.s.Host() + "/acme/policies@" + md.Digest.String()
}

// verifier trusts k.
func verifier(t *testing.T, k *signingtest.Key) *signing.SigstoreVerifier {
	t.Helper()
	pk, err := signing.ParsePublicKey(k.PublicKeyPEM(t))
	if err != nil {
		t.Fatal(err)
	}
	v, err := signing.NewSigstoreVerifier(signing.Policy{Keys: []*signing.PublicKey{pk}})
	if err != nil {
		t.Fatal(err)
	}
	return v
}

// newStore returns a store over dir.
func newStore(t *testing.T, dir string, v *signing.SigstoreVerifier, g *registry) *Store {
	t.Helper()
	s, err := New(Config{DataDir: dir, Verifier: v, Registry: g.options()})
	if err != nil {
		t.Fatal(err)
	}
	return s
}

// rego is a Rego module layer.
func rego(title, src string) [3]string { return [3]string{hub.MediaTypeRego, title, src} }

// TestFetchCaches covers a fetch: the layers in order, cached so a
// restarted store reads them while the registry is down, verified again
// on every read.
func TestFetchCaches(t *testing.T) {
	g := newRegistry(t)
	k := signingtest.NewKey(t)
	ref := g.push(t, hub.ArtifactTypePolicy, k, rego("a.rego", "package a"), [3]string{hub.MediaTypePolicyData, "data.json", `{"x": 1}`})
	dir := t.TempDir()
	layers, err := newStore(t, dir, verifier(t, k), g).Fetch(t.Context(), ref)
	if err != nil {
		t.Fatal(err)
	}
	if len(layers) != 2 || layers[0].Title != "a.rego" || string(layers[0].Data) != "package a" || layers[1].MediaType != hub.MediaTypePolicyData {
		t.Fatalf("layers %+v", layers)
	}
	g.down.Store(true)
	again, err := newStore(t, dir, verifier(t, k), g).Fetch(t.Context(), ref)
	if err != nil || len(again) != 2 || string(again[1].Data) != `{"x": 1}` {
		t.Fatalf("Fetch from the cache with the registry down = %+v, %v", again, err)
	}
	// Another trust policy does not trust the cached bundles: a miss,
	// and the registry is down.
	if _, err := newStore(t, dir, verifier(t, signingtest.NewKey(t)), g).Fetch(t.Context(), ref); err == nil {
		t.Error("a cached artifact verified under another trust policy")
	}
	// A tampered blob is a miss too.
	for _, l := range layers {
		if l.Title == "a.rego" {
			p := filepath.Join(dir, filepath.FromSlash(CacheDir), "sha256", strings.TrimPrefix(digestOf(l.Data), "sha256:"))
			if err := os.WriteFile(p, []byte("package b"), 0o600); err != nil {
				t.Fatal(err)
			}
		}
	}
	if _, err := newStore(t, dir, verifier(t, k), g).Fetch(t.Context(), ref); err == nil {
		t.Error("a tampered cache entry served")
	}
	g.down.Store(false)
	if l, err := newStore(t, dir, verifier(t, k), g).Fetch(t.Context(), ref); err != nil || string(l[0].Data) != "package a" {
		t.Errorf("refetch after the tamper = %+v, %v", l, err)
	}
}

// TestStatedSizes holds the sizes that the layers of a policy artifact state
// against the limit of 64 MiB together, also when their sum passes the range
// of an int64: the Node fetches none of the layers, RZ-CFG-054, and of such an
// entry of its cache it reads none that the limit has no room for.
func TestStatedSizes(t *testing.T) {
	g := newRegistry(t)
	dir := t.TempDir()
	s := newStore(t, dir, nil, g)
	large := strings.Repeat("#", 1<<20)
	ref := g.push(t, hub.ArtifactTypePolicy, nil, rego("a.rego", "package a"), rego("b.rego", large))
	if _, err := s.Fetch(t.Context(), ref); err != nil {
		t.Fatal(err)
	}
	_, digest, _ := strings.Cut(ref, "@")
	raw, ok := g.s.Manifest("acme/policies", digest)
	if !ok {
		t.Fatal("the registry does not hold the manifest it took")
	}
	was, stated := `"size":1048576`, `"size":`+strconv.FormatInt(math.MaxInt64, 10)
	if strings.Count(string(raw), was) != 1 {
		t.Fatalf("the manifest %s does not state the size of its second layer once", raw)
	}
	raw = []byte(strings.Replace(string(raw), was, stated, 1))
	if _, err := g.s.PutManifest("acme/policies", "", signing.MediaTypeImageManifest, raw); err != nil {
		t.Fatal(err)
	}
	restated := revision.Sum(raw)
	before := len(g.s.Requests())
	if _, err := s.Fetch(t.Context(), g.s.Host()+"/acme/policies@"+restated.String()); !errors.Is(err, signing.ErrTooLarge) {
		t.Errorf("Fetch = %v, want ErrTooLarge", err)
	} else if code, _ := errcode.CodeOf(err); code != hub.CodeEngineArtifact {
		t.Errorf("code %q, want RZ-CFG-054", code)
	}
	for _, q := range g.s.Requests()[before:] {
		if strings.Contains(q.Path, "/blobs/") {
			t.Errorf("the Node asked for %s", q.Path)
		}
	}
	// The two layers are in the cache, from the first artifact.
	if err := s.put(restated, raw); err != nil {
		t.Fatal(err)
	}
	var err error
	if n := allocs.Bytes(func() { _, err = s.read(nil, restated, policyKind()) }); !errors.Is(err, signing.ErrTooLarge) || n >= uint64(len(large)) {
		t.Errorf("read = %v with %d bytes allocated, want ErrTooLarge before it reads the layer of %d bytes", err, n, len(large))
	}
}

// digestOf is the digest of data.
func digestOf(data []byte) string { return revision.Sum(data).String() }

// TestFetchRefusals covers the refusals: an unsigned artifact, another
// artifact type and a reference not pinned by digest are RZ-CFG-054, and the
// first alone says that a signature failed; a registry that does not answer
// carries no code.
func TestFetchRefusals(t *testing.T) {
	g := newRegistry(t)
	k := signingtest.NewKey(t)
	s := newStore(t, t.TempDir(), verifier(t, k), g)
	unsigned := g.push(t, hub.ArtifactTypePolicy, nil, rego("a.rego", "package a"))
	other := g.push(t, "application/vnd.ruralz.plugin.v1", k, rego("a.rego", "package a"))
	for name, ref := range map[string]string{
		"unsigned":           unsigned,
		"another type":       other,
		"not pinned":         g.s.Host() + "/acme/policies:latest",
		"not a reference":    "not a reference",
		"registry with path": "https://" + g.s.Host() + "/acme@sha256:" + strings.Repeat("a", 64),
	} {
		_, err := s.Fetch(t.Context(), ref)
		if code, _ := errcode.CodeOf(err); code != hub.CodeEngineArtifact {
			t.Errorf("%s: Fetch = %v, want RZ-CFG-054", name, err)
		}
		if got := hub.SignatureFailed(err); got != (name == "unsigned") {
			t.Errorf("%s: SignatureFailed(%v) = %v", name, err, got)
		}
	}
	signed := g.push(t, hub.ArtifactTypePolicy, k, rego("b.rego", "package b"))
	g.down.Store(true)
	_, err := s.Fetch(t.Context(), signed)
	if err == nil {
		t.Fatal("Fetch with the registry down succeeded")
	}
	if _, coded := errcode.CodeOf(err); coded {
		t.Errorf("a registry that does not answer is coded: %v", err)
	}
	// Without a Verifier, signatures are not checked.
	g.down.Store(false)
	if _, err := newStore(t, t.TempDir(), nil, g).Fetch(t.Context(), unsigned); err != nil {
		t.Errorf("Fetch without verification: %v", err)
	}
}

// TestFetchRefusedByTheEgressGuard covers a registry that the egress guard
// keeps the Node from asking, and a blob store it keeps the Node from following
// the registry to: a lasting failure of every kind of artifact, with the kind's
// code, while a registry that the guard admits and that does not answer carries
// none (docs/architecture/05-wasm-plugin-system.md "OCI artifact").
func TestFetchRefusedByTheEgressGuard(t *testing.T) {
	g := newRegistry(t)
	k := signingtest.NewKey(t)
	policy := g.push(t, hub.ArtifactTypePolicy, k, rego("a.rego", "package a"))
	plugin, d := g.pushPlugin(t, []byte("guest"), k, pluginartifact.Options{})
	image, _ := g.pushPlugin(t, []byte("descriptors"), k, imageOptions())
	kinds := []struct {
		name, code string
		fetch      func(ctx context.Context, s *Store) error
	}{
		{"a policy artifact", hub.CodeEngineArtifact, func(ctx context.Context, s *Store) error {
			_, err := s.Fetch(ctx, policy)
			return err
		}},
		{"a Plugin", hub.CodePluginArtifact, func(ctx context.Context, s *Store) error {
			_, err := s.Plugins().Fetch(ctx, plugin, d)
			return err
		}},
		{"a loaded Plugin under another trust policy", hub.CodePluginArtifact, func(ctx context.Context, s *Store) error {
			return s.Plugins().Trusted(ctx, plugin, d)
		}},
		{"a pinned image", hub.CodePinnedContent, func(ctx context.Context, s *Store) error {
			_, err := s.Pinned().Fetch(ctx, image, noLimit)
			return err
		}},
		{"a pinned image to keep", hub.CodePinnedContent, func(ctx context.Context, s *Store) error {
			return s.Keep(ctx, pinned.Pins{Images: []string{image}}, nil, nil)
		}},
		{"a Plugin to keep", hub.CodePluginArtifact, func(ctx context.Context, s *Store) error {
			return s.Keep(ctx, pinned.Pins{}, []string{plugin}, nil)
		}},
		{"a policy artifact to keep", hub.CodeEngineArtifact, func(ctx context.Context, s *Store) error {
			return s.Keep(ctx, pinned.Pins{}, nil, []string{policy})
		}},
	}
	for _, tt := range []struct {
		name, allow string
		answer      func(w http.ResponseWriter, r *http.Request) bool
		refused     bool
	}{
		{name: "the registry refused", allow: "", refused: true},
		{name: "its blob store refused", allow: "127.0.0.1", refused: true, answer: func(w http.ResponseWriter, r *http.Request) bool {
			http.Redirect(w, r, "https://127.0.0.2/store"+r.URL.Path, http.StatusTemporaryRedirect) //nolint:gosec // G710: the test registry redirects to an address that is refused.
			return true
		}},
		{name: "the registry admitted and down", allow: "127.0.0.1", answer: func(w http.ResponseWriter, _ *http.Request) bool {
			w.WriteHeader(http.StatusServiceUnavailable)
			return true
		}},
	} {
		for _, kind := range kinds {
			t.Run(tt.name+"/"+kind.name, func(t *testing.T) {
				var asked atomic.Int32
				g.s.Intercept(func(w http.ResponseWriter, r *http.Request) bool {
					asked.Add(1)
					return tt.answer != nil && tt.answer(w, r)
				})
				guard, err := egress.ParseAllow(tt.allow)
				if err != nil {
					t.Fatal(err)
				}
				o := g.options()
				o.DialContext = guard.DialFunc(egress.DefaultDialTimeout)
				s, err := New(Config{DataDir: t.TempDir(), Verifier: verifier(t, k), Registry: o})
				if err != nil {
					t.Fatal(err)
				}
				err = kind.fetch(t.Context(), s)
				want := ""
				if tt.refused {
					want = kind.code
				}
				if !codeIs(err, want) || errors.Is(err, egress.ErrDenied) != tt.refused {
					t.Errorf("fetch = %v, want code %q", err, want)
				}
				if none := tt.allow == ""; none != (asked.Load() == 0) {
					t.Errorf("the registry was asked %d times", asked.Load())
				}
			})
		}
	}
}

// TestRetain checks that Retain keeps the named artifacts' entries and
// drops the rest.
func TestRetain(t *testing.T) {
	g := newRegistry(t)
	k := signingtest.NewKey(t)
	a := g.push(t, hub.ArtifactTypePolicy, k, rego("a.rego", "package a"))
	b := g.push(t, hub.ArtifactTypePolicy, k, rego("b.rego", "package b"))
	dir := t.TempDir()
	s := newStore(t, dir, verifier(t, k), g)
	for _, ref := range []string{a, b} {
		if _, err := s.Fetch(t.Context(), ref); err != nil {
			t.Fatal(err)
		}
	}
	cache := filepath.Join(dir, filepath.FromSlash(CacheDir), "sha256")
	before := entries(t, cache)
	s.Retain(context.Background(), []string{a})
	after := entries(t, cache)
	if len(after) >= len(before) || len(after) == 0 {
		t.Fatalf("entries %d before, %d after", len(before), len(after))
	}
	g.down.Store(true)
	if _, err := s.Fetch(t.Context(), a); err != nil {
		t.Errorf("the retained artifact is gone: %v", err)
	}
	if _, err := s.Fetch(t.Context(), b); err == nil {
		t.Error("the dropped artifact is still cached")
	}
	s.Retain(context.Background(), nil)
	if left := entries(t, cache); len(left) != 0 {
		t.Errorf("entries %v left after retaining nothing", left)
	}
	if _, err := New(Config{}); !errors.Is(err, ErrConfig) {
		t.Errorf("New without DataDir = %v", err)
	}
}

// entries lists dir.
func entries(t *testing.T, dir string) []string {
	t.Helper()
	es, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	var out []string
	for _, e := range es {
		out = append(out, e.Name())
	}
	slices.Sort(out)
	return out
}

// pushPlugin pushes bin as a Plugin artifact, signed by k unless k is
// nil, and returns its pinned reference and digest.
func (g *registry) pushPlugin(t *testing.T, bin []byte, k *signingtest.Key, o pluginartifact.Options) (string, revision.Digest) {
	t.Helper()
	o.Sign = k
	md := pluginartifact.Push(t.Context(), t, g.repo, bin, o)
	return g.s.Host() + "/acme/policies@" + md.Digest.String(), md.Digest
}

// TestPluginFetch covers the Plugin source: the guest binary, cached so a
// restarted store reads it while the registry is down; a reference
// pinning another digest than the Plugin host asks, another layout and a
// signature that does not pass refused with their codes; warn passing an
// unsigned artifact, which a later enforce store refetches instead of
// trusting the cache.
func TestPluginFetch(t *testing.T) {
	g := newRegistry(t)
	k := signingtest.NewKey(t)
	bin := []byte("\x00asm\x01\x00\x00\x00guest")
	ref, d := g.pushPlugin(t, bin, k, pluginartifact.Options{})
	dir := t.TempDir()
	src := newStore(t, dir, verifier(t, k), g).Plugins()
	got, err := src.Fetch(t.Context(), ref, d)
	if err != nil || string(got) != string(bin) {
		t.Fatalf("Fetch = %q, %v", got, err)
	}
	g.down.Store(true)
	if got, err := newStore(t, dir, verifier(t, k), g).Plugins().Fetch(t.Context(), ref, d); err != nil || string(got) != string(bin) {
		t.Errorf("cached Fetch while the registry is down = %q, %v", got, err)
	}
	g.down.Store(false)
	other, _ := g.pushPlugin(t, []byte("other"), k, pluginartifact.Options{})
	layout, ld := g.pushPlugin(t, []byte("layout"), k, pluginartifact.Options{ConfigMediaType: signing.MediaTypeEmpty})
	unsigned, ud := g.pushPlugin(t, []byte("unsigned"), nil, pluginartifact.Options{})
	for name, tt := range map[string]struct {
		ref  string
		d    revision.Digest
		code string
	}{
		"another digest": {other, d, hub.CodePluginArtifact},
		"another layout": {layout, ld, hub.CodePluginArtifact},
		"unsigned":       {unsigned, ud, hub.CodePluginSignature},
		"a policy":       {g.push(t, hub.ArtifactTypePolicy, k, rego("a.rego", "package a")), revision.Digest{}, hub.CodePluginArtifact},
	} {
		dd := tt.d
		if dd.IsZero() {
			r, err := signing.ParseReference(tt.ref)
			if err != nil {
				t.Fatal(err)
			}
			dd = r.Digest
		}
		_, err := src.Fetch(t.Context(), tt.ref, dd)
		if code, _ := errcode.CodeOf(err); code != tt.code || hub.SignatureFailed(err) != (name == "unsigned") {
			t.Errorf("%s: Fetch = %v, want %s, and a failed signature of the unsigned one alone", name, err, tt.code)
		}
	}
	warnDir := t.TempDir()
	warn, err := signing.NewSigstoreVerifier(signing.Policy{Mode: signing.ModeWarn})
	if err != nil {
		t.Fatal(err)
	}
	if got, err := newStore(t, warnDir, warn, g).Plugins().Fetch(t.Context(), unsigned, ud); err != nil || string(got) != "unsigned" {
		t.Errorf("warn Fetch = %q, %v", got, err)
	}
	if _, err := newStore(t, warnDir, verifier(t, k), g).Plugins().Fetch(t.Context(), unsigned, ud); err == nil {
		t.Error("an enforce store trusted an unsigned cache entry")
	}
}

// TestRetainKeepsPlugins: Retain keeps a retained Plugin artifact's
// layer, signature list and bundles beside the manifest.
func TestRetainKeepsPlugins(t *testing.T) {
	g := newRegistry(t)
	k := signingtest.NewKey(t)
	ref, d := g.pushPlugin(t, []byte("guest"), k, pluginartifact.Options{})
	dir := t.TempDir()
	s := newStore(t, dir, verifier(t, k), g)
	if _, err := s.Plugins().Fetch(t.Context(), ref, d); err != nil {
		t.Fatal(err)
	}
	cache := filepath.Join(dir, filepath.FromSlash(CacheDir), "sha256")
	before := entries(t, cache)
	s.Retain(context.Background(), []string{ref})
	if after := entries(t, cache); !slices.Equal(after, before) {
		t.Errorf("Retain dropped %v of %v", after, before)
	}
	g.down.Store(true)
	if _, err := s.Plugins().Fetch(t.Context(), ref, d); err != nil {
		t.Errorf("the retained Plugin is gone: %v", err)
	}
}
