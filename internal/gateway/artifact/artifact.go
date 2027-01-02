// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

// Package artifact is the Node's OCI artifact store for Plugin artifacts
// (docs/architecture/05-wasm-plugin-system.md "OCI artifact"), the policy
// artifacts of authz.opa and authz.cedar Policies
// (docs/architecture/08-security-and-identity.md "OPA and Cedar schemas")
// and the content that Revisions pin by digest
// (docs/architecture/02-configuration-model.md "Content pinned by digest"):
// it fetches each by digest, in file mode from the registry its reference
// names, with the Node's registry credentials and through the egress
// guard, and in Control mode through Ruralz Control's Plugin pull relay
// (docs/architecture/04-control-plane-and-gitops.md "Plugin pull relay"),
// verifies it under the Plugin trust policy (signing.PullArtifact), and
// keeps it in the disposable cache ${RURALZ_DATA_DIR}/cache/oci/sha256/
// (docs/architecture/03-data-plane.md "Durable and shared state"). A cached
// artifact is verified again whenever it is read, every blob against its
// digest and its Sigstore bundles under the trust policy in force, so a
// restarted Node boots Last-Known-Good while the registry is down, and a
// cache entry that fails any check is fetched again. A pinned file has no
// manifest and no signature of its own: the cache holds its bytes as one
// blob, which the signed Revision names (Pinned). After each activation
// Retain drops the entries that neither the active Revision nor the
// Revisions a restart boots name.
package artifact

import (
	"bytes"
	"cmp"
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/ravindu-rev/ruralz/internal/config/hub"
	"github.com/ravindu-rev/ruralz/internal/config/pinned"
	"github.com/ravindu-rev/ruralz/internal/config/revision"
	"github.com/ravindu-rev/ruralz/internal/egress"
	"github.com/ravindu-rev/ruralz/internal/errcode"
	"github.com/ravindu-rev/ruralz/internal/relayref"
	"github.com/ravindu-rev/ruralz/internal/signing"
	"github.com/ravindu-rev/ruralz/internal/telemetry/catalog"
)

// CacheDir is the cache's directory under the data directory; blobs live
// in its sha256/ subdirectory, each named by its digest's hex.
const CacheDir = "cache/oci"

// signaturesSuffix names, beside a manifest's blob, the list of the
// digests of its Sigstore bundles that verified.
const signaturesSuffix = ".signatures"

// ErrConfig reports a Config New cannot build a Store from.
var ErrConfig = errors.New("artifact: invalid config")

// Config configures a Store.
type Config struct {
	// DataDir is ${RURALZ_DATA_DIR}; the cache lives under CacheDir in it.
	// Required.
	DataDir string
	// Verifier checks signatures under the Plugin trust policy in force
	// until SetVerifier or Distrust; nil when its mode is off, which the
	// caller raises plugin_signature_off for.
	Verifier *signing.SigstoreVerifier
	// Registry reaches each artifact's registry: credentials, roots, the
	// egress-guarded dialer, user agent, proxy and clock.
	Registry signing.RegistryOptions
	// Relay, when set, is where every artifact is pulled from instead of
	// its own registry, as a Control-mode Node does; Registry then gives
	// only the user agent and the clock.
	Relay *Relay
	// Kept returns the references Retain keeps besides the active
	// Revision's: the artifacts of the Revisions a restart boots; nil
	// keeps no others.
	Kept func() []string
	// Logger records cache misses, write failures and signatures that do
	// not pass under ModeWarn; nil discards them.
	Logger *slog.Logger
}

// Relay is Ruralz Control's Plugin pull relay: a read-only OCI
// distribution API that serves each artifact under the repository
// relayref.Repository names, to enrolled Nodes only.
type Relay struct {
	// Address returns the HOST:PORT of RURALZ_CONFIG that the Node uses
	// now, which each pull asks for. Required.
	Address func() string
	// Transport returns a transport to any address of RURALZ_CONFIG that
	// presents the Node's certificate and pins Ruralz Control's server CA.
	// Each pull takes one and closes its connections, so none outlives for
	// long the identity it was opened with. Required.
	Transport func() *http.Transport
}

// trust is a Plugin trust policy in force: its verifier, nil when its mode
// is off, or why no artifact is trusted.
type trust struct {
	verifier *signing.SigstoreVerifier
	err      error
}

// relayIdleTimeout closes a relay connection a pull left behind busy, one
// that ended with a response unread, which the pull itself closes otherwise.
const relayIdleTimeout = 10 * time.Second

// maxPassed bounds how many digests a Store remembers as passed: far above
// the artifacts of the Revisions a Node holds, and past it they are only
// verified again.
const maxPassed = 4096

// kind is one kind of artifact the cache holds: its manifest layout, the
// codes of its deterministic failures and the bound of its layers.
type kind struct {
	name       string
	layout     signing.ArtifactLayout
	code       string
	sigCode    string
	sizeCode   string
	digestCode string
	maxBytes   int64
}

// kinds are the kinds of artifact, whose manifests Retain reads.
func kinds() []kind {
	return []kind{policyKind(), pluginKind(), pinnedKind(signing.MaxArtifactBytes)}
}

// policyKind is the policy artifact of authz.opa and authz.cedar: any
// layers over the OCI empty config, every failure RZ-CFG-054.
func policyKind() kind {
	return kind{
		name: "policy", layout: signing.ArtifactLayout{ArtifactType: hub.ArtifactTypePolicy},
		code: hub.CodeEngineArtifact, maxBytes: signing.MaxArtifactBytes,
	}
}

// pluginKind is the Plugin artifact: one guest binary of at most
// hub.MaxPluginBytes over the Plugin config; a layout of another kind or
// a digest mismatch is RZ-CFG-028, a signature RZ-CFG-033 and a larger
// binary RZ-CFG-048.
func pluginKind() kind {
	return kind{
		name: "Plugin",
		layout: signing.ArtifactLayout{
			ArtifactType: hub.ArtifactTypePlugin, ConfigMediaType: hub.MediaTypePluginConfig,
			LayerMediaType: hub.MediaTypeWasm, Layers: 1,
		},
		code: hub.CodePluginArtifact, sigCode: hub.CodePluginSignature, sizeCode: hub.CodePluginStructure,
		maxBytes: hub.MaxPluginBytes,
	}
}

// Store fetches, verifies and caches Plugin and policy artifacts and pinned
// content. It implements hub.PolicyArtifacts, Plugins its pluginhost.Source
// and Pinned its side of pinned content; it is safe for concurrent use.
type Store struct {
	cfg Config
	dir string
	log *slog.Logger
	// trust is the Plugin trust policy in force, never nil.
	trust atomic.Pointer[trust]
	// mu serializes Retain against the cache writes of Fetch.
	mu sync.RWMutex
	// passed holds, by digest, the trust policy each artifact passed last,
	// so an artifact is verified once per policy however many Policies of
	// an activation use it.
	passedMu sync.Mutex
	passed   map[revision.Digest]*trust
}

var _ hub.PolicyArtifacts = (*Store)(nil)

// New returns a Store over cfg.
func New(cfg Config) (*Store, error) {
	if cfg.DataDir == "" {
		return nil, fmt.Errorf("%w: DataDir is required", ErrConfig)
	}
	if r := cfg.Relay; r != nil && (r.Address == nil || r.Transport == nil) {
		return nil, fmt.Errorf("%w: a Relay needs its Address and Transport", ErrConfig)
	}
	s := &Store{
		cfg: cfg, dir: filepath.Join(cfg.DataDir, filepath.FromSlash(CacheDir), "sha256"), log: cfg.Logger,
		passed: map[revision.Digest]*trust{},
	}
	if s.log == nil {
		s.log = slog.New(slog.DiscardHandler)
	}
	s.SetVerifier(cfg.Verifier)
	return s, nil
}

// SetVerifier puts another Plugin trust policy in force, as every anchor
// set a Control-mode Node accepts does: v checks each artifact from the
// next activation on, those already loaded included (Plugins.Trusted); nil
// checks none, for a policy whose mode is off.
func (s *Store) SetVerifier(v *signing.SigstoreVerifier) { s.trust.Store(&trust{verifier: v}) }

// Distrust refuses every artifact, with cause, until SetVerifier: the
// Plugin trust policy to follow is one this Node cannot use, so no signature
// passes.
func (s *Store) Distrust(cause error) {
	s.trust.Store(&trust{err: errcode.Wrap(signing.CodeSignature, cause)})
}

// pass records that the artifact of digest d passed t.
func (s *Store) pass(d revision.Digest, t *trust) {
	s.passedMu.Lock()
	defer s.passedMu.Unlock()
	if len(s.passed) >= maxPassed {
		clear(s.passed)
	}
	s.passed[d] = t
}

// passes reports whether the artifact of digest d passed the Plugin trust
// policy in force.
func (s *Store) passes(d revision.Digest) bool {
	s.passedMu.Lock()
	defer s.passedMu.Unlock()
	t := s.passed[d]
	return t != nil && t == s.trust.Load()
}

// Fetch returns the layers of the policy artifact ref names, in manifest
// order: from the cache when its entry verifies, else pulled from the
// registry and cached. A reference that is not pinned by digest, a registry
// that the egress guard keeps the Node from asking, and every deterministic
// failure of the pull, is RZ-CFG-054; a registry that cannot answer carries no
// code (hub.PolicyArtifacts).
func (s *Store) Fetch(ctx context.Context, ref string) ([]hub.PolicyLayer, error) {
	layers, err := s.pull(ctx, ref, revision.Digest{}, policyKind())
	if err != nil {
		return nil, err
	}
	out := make([]hub.PolicyLayer, len(layers))
	for i, l := range layers {
		out[i] = hub.PolicyLayer{MediaType: l.MediaType, Title: l.Title, Data: l.Data}
	}
	return out, nil
}

// Plugins returns the Node's Plugin artifact source on s.
func (s *Store) Plugins() Plugins { return Plugins{s: s} }

// Plugins is the pluginhost.Source of a Store: Plugin artifacts fetched,
// verified and cached as policy artifacts are, by the @sha256 digest of
// Plugin.spec.image (docs/architecture/05-wasm-plugin-system.md "Hot-swap
// lifecycle", steps 1 and 2).
type Plugins struct{ s *Store }

// Fetch returns the guest binary of the Plugin artifact image names, whose
// digest must be d: from the cache when its entry verifies, else pulled
// from the registry and cached. A digest other than d, a layout of
// another kind, content of another digest or a registry that the egress guard
// keeps the Node from asking is RZ-CFG-028, a signature that does not pass
// RZ-CFG-033 and a binary past hub.MaxPluginBytes RZ-CFG-048; a registry that
// cannot answer carries no code, which the Plugin host treats as transient.
func (p Plugins) Fetch(ctx context.Context, image string, d revision.Digest) ([]byte, error) {
	layers, err := p.s.pull(ctx, image, d, pluginKind())
	if err != nil {
		return nil, err
	}
	return layers[0].Data, nil
}

// Trusted implements pluginhost.Truster: nil when the Plugin artifact
// image names, whose digest is d, passes the Plugin trust policy in force,
// else what Fetch answers. The Plugin host asks before it uses a Plugin it
// already loaded again, maybe under an earlier policy.
func (p Plugins) Trusted(ctx context.Context, image string, d revision.Digest) error {
	if p.s.passes(d) {
		return nil
	}
	_, err := p.s.pull(ctx, image, d, pluginKind())
	return err
}

// repository returns the repository the artifact r names is pulled from,
// its own registry's or the relay's, and the function that ends the pull.
func (s *Store) repository(r signing.Reference) (*signing.Repository, func(), error) {
	if s.cfg.Relay == nil {
		repo, err := signing.NewRepository(r, s.cfg.Registry)
		return repo, func() {}, err
	}
	name, err := relayref.Repository(r.Registry, r.Repository)
	if err != nil {
		return nil, nil, err
	}
	return s.relay(name)
}

// relay returns the relay's repository name and the function that ends the
// pull.
func (s *Store) relay(name string) (*signing.Repository, func(), error) {
	t := s.cfg.Relay.Transport()
	t.IdleConnTimeout = relayIdleTimeout
	repo, err := signing.NewRepository(signing.Reference{Registry: s.cfg.Relay.Address(), Repository: name},
		signing.RegistryOptions{Transport: t, UserAgent: s.cfg.Registry.UserAgent, Clock: s.cfg.Registry.Clock})
	if err != nil {
		return nil, nil, err
	}
	return repo, t.CloseIdleConnections, nil
}

// pull returns the layers of the artifact of kind k that ref names, from
// the cache, its registry or the relay; want, when set, is the digest ref
// must pin. An artifact the cache does not take costs only a pull later.
func (s *Store) pull(ctx context.Context, ref string, want revision.Digest, k kind) ([]signing.ArtifactLayer, error) {
	layers, unwritten, err := s.load(ctx, ref, want, k)
	if unwritten != nil {
		s.log.WarnContext(ctx, "artifact cache write failed", "artifact", ref, catalog.KeyError, unwritten.Error())
	}
	return layers, err
}

// load is pull, and unwritten is why the cache does not hold an artifact it
// pulled.
func (s *Store) load(ctx context.Context, ref string, want revision.Digest, k kind) (layers []signing.ArtifactLayer, unwritten, err error) {
	r, err := signing.ParseReference(ref)
	if err != nil {
		return nil, nil, errcode.Wrap(k.code, err)
	}
	switch {
	case r.Digest.IsZero():
		return nil, nil, errcode.Wrap(k.code, fmt.Errorf("%s is not pinned by digest", ref))
	case !want.IsZero() && r.Digest != want:
		return nil, nil, errcode.Wrap(k.code, fmt.Errorf("%s pins %s, not %s", ref, r.Digest, want))
	}
	t := s.trust.Load()
	if t.err != nil {
		return nil, nil, errcode.Wrap(cmp.Or(k.sigCode, k.code), fmt.Errorf("%s: %w", ref, t.err))
	}
	if layers, err = s.read(t.verifier, r.Digest, k); err == nil {
		s.pass(r.Digest, t)
		return layers, nil, nil
	}
	if !errors.Is(err, errMiss) {
		return nil, nil, err
	}
	repo, end, err := s.repository(r)
	if err != nil {
		return nil, nil, errcode.Wrap(k.code, err)
	}
	defer end()
	pulled, err := signing.PullArtifact(ctx, repo, signing.Descriptor{MediaType: signing.MediaTypeImageManifest, Digest: r.Digest},
		signing.ArtifactOptions{
			ArtifactLayout: k.layout, Code: k.code, SignatureCode: k.sigCode, SizeCode: k.sizeCode, DigestCode: k.digestCode,
			Verifier: t.verifier, MaxBytes: cmp.Or(k.maxBytes, -1),
		})
	if err != nil {
		_, coded := errcode.CodeOf(err)
		switch {
		case coded:
		case errors.Is(err, egress.ErrDenied):
			// The Node may not ask the registry, so asking again changes nothing.
			err = errcode.Wrap(k.code, err)
		case s.cfg.Relay != nil:
			err = throughRelay(err)
		}
		return nil, nil, err
	}
	if pulled.Unverified != nil {
		s.log.WarnContext(ctx, "artifact signature does not pass; the Plugin trust policy's mode warn lets it through",
			"kind", k.name, "artifact", ref, catalog.KeyError, pulled.Unverified.Error())
	}
	unwritten = s.write(pulled)
	s.pass(r.Digest, t)
	return pulled.Layers, unwritten, nil
}

// throughRelay says that err is of the relay, for one that carries no code.
func throughRelay(err error) error {
	return fmt.Errorf("through Ruralz Control's Plugin pull relay: %w", err)
}

// errMiss reports an artifact that the cache does not hold, or not as it was
// pulled.
var errMiss = errors.New("artifact: not in the cache")

// read returns the cached artifact of kind k whose manifest is d when
// every blob hashes to its digest and, under a verifier v of mode enforce,
// a cached bundle still verifies, else errMiss. The digest covers the sizes of
// the layers too, so layers past the bound of k are the error of the pull,
// without one.
func (s *Store) read(v *signing.SigstoreVerifier, d revision.Digest, k kind) ([]signing.ArtifactLayer, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	raw, ok := s.blob(d, signing.MaxArtifactBytes)
	if !ok {
		return nil, errMiss
	}
	descs, err := signing.ParseArtifact(raw, k.layout)
	if err != nil {
		return nil, errMiss
	}
	if v != nil && v.Mode() == signing.ModeEnforce && !s.verified(v, d) {
		return nil, errMiss
	}
	// Each stated size is held against what the layers before it leave: a sum
	// of them could pass the range of an int64.
	left := k.maxBytes
	for _, l := range descs {
		if l.Size > left {
			return nil, errcode.Wrap(cmp.Or(k.sizeCode, k.code), fmt.Errorf("%w: the artifact's layers hold more than %d bytes", signing.ErrTooLarge, k.maxBytes))
		}
		left -= l.Size
	}
	out := make([]signing.ArtifactLayer, 0, len(descs))
	for _, l := range descs {
		data, ok := s.blob(l.Digest, l.Size)
		if !ok || int64(len(data)) != l.Size {
			return nil, errMiss
		}
		out = append(out, signing.ArtifactLayer{MediaType: l.MediaType, Title: l.Title, Digest: l.Digest, Data: data})
	}
	return out, nil
}

// verified reports whether a bundle cached for manifest d verifies under
// v.
func (s *Store) verified(v *signing.SigstoreVerifier, d revision.Digest) bool {
	list, err := os.ReadFile(s.path(d) + signaturesSuffix)
	if err != nil {
		return false
	}
	for _, line := range strings.Split(string(list), "\n") {
		bd, err := revision.Parse(strings.TrimSpace(line))
		if err != nil {
			continue
		}
		data, ok := s.blob(bd, signing.MaxSignatureBytes)
		if !ok {
			continue
		}
		if _, err := v.VerifyBundle(data, d); err == nil {
			return true
		}
	}
	return false
}

// Errors of a cached blob that is there and is not what its digest names.
var (
	errBlobOther = errors.New("the artifact cache holds other bytes")
	errBlobKind  = errors.New("the artifact cache holds no regular file")
	errBlobLarge = errors.New("the blob passes the limit")
)

// blob reads the cached blob of digest d, at most limit bytes, and reports
// whether it is there and hashes to d.
func (s *Store) blob(d revision.Digest, limit int64) ([]byte, bool) {
	data, err := s.cached(d, limit)
	return data, err == nil
}

// cached reads the cached blob of digest d and holds its bytes against d. A
// blob that hashes to d and has more than limit bytes is errBlobLarge, which
// it tells without holding the blob in memory.
func (s *Store) cached(d revision.Digest, limit int64) ([]byte, error) {
	info, err := os.Lstat(s.path(d))
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() {
		return nil, errBlobKind
	}
	f, err := os.Open(s.path(d))
	if err != nil {
		return nil, err
	}
	defer func() { _ = f.Close() }()
	if info, err = f.Stat(); err != nil {
		return nil, err
	}
	want := d.Bytes()
	if info.Size() > limit {
		h := sha256.New()
		if _, err := io.Copy(h, f); err != nil {
			return nil, err
		}
		if !bytes.Equal(h.Sum(nil), want[:]) {
			return nil, errBlobOther
		}
		return nil, errBlobLarge
	}
	data := make([]byte, info.Size())
	if _, err := io.ReadFull(f, data); err != nil {
		return nil, err
	}
	if revision.Sum(data) != d {
		return nil, errBlobOther
	}
	return data, nil
}

// write caches pulled: its layers and verified bundles, then its manifest
// and its signature list, so a reader never meets a manifest whose blobs
// are missing.
func (s *Store) write(p *signing.PulledArtifact) error {
	s.mu.RLock()
	defer s.mu.RUnlock()
	if err := os.MkdirAll(s.dir, 0o700); err != nil {
		return err
	}
	for _, l := range p.Layers {
		if err := s.put(l.Digest, l.Data); err != nil {
			return err
		}
	}
	var list strings.Builder
	for _, sig := range p.Signatures {
		if len(sig.Bundle) == 0 {
			continue
		}
		bd := revision.Sum(sig.Bundle)
		if err := s.put(bd, sig.Bundle); err != nil {
			return err
		}
		list.WriteString(bd.String())
		list.WriteByte('\n')
	}
	if err := s.put(p.Manifest.Digest, p.Raw); err != nil {
		return err
	}
	return s.replace(s.path(p.Manifest.Digest)+signaturesSuffix, []byte(list.String()))
}

// put writes data as the blob of digest d unless it is there.
func (s *Store) put(d revision.Digest, data []byte) error {
	if _, ok := s.blob(d, int64(len(data))); ok {
		return nil
	}
	return s.replace(s.path(d), data)
}

// replace writes data to path atomically: a temporary file in the cache,
// synced, then renamed over path.
func (s *Store) replace(path string, data []byte) error {
	f, err := os.CreateTemp(s.dir, ".tmp-*")
	if err != nil {
		return err
	}
	tmp := f.Name()
	_, werr := f.Write(data)
	serr := f.Sync()
	cerr := f.Close()
	if err := errors.Join(werr, serr, cerr); err != nil {
		_ = os.Remove(tmp)
		return err
	}
	if err := os.Rename(tmp, path); err != nil {
		_ = os.Remove(tmp)
		return err
	}
	return nil
}

// path returns the cache path of the blob of digest d.
func (s *Store) path(d revision.Digest) string {
	return filepath.Join(s.dir, strings.TrimPrefix(d.String(), "sha256:"))
}

// Keep makes the cache hold everything that a restart needs of a Revision
// beside its canonical form (docs/architecture/03-data-plane.md "Activation"):
// the files of pins with their content, each unless it is there, and the images
// of pins, the Plugin artifacts and the policy artifacts of these references,
// each pulled again when the cache lost a part of it or never took it. It
// returns the first error.
func (s *Store) Keep(ctx context.Context, pins pinned.Pins, plugins, policies []string) error {
	for _, f := range pins.Files {
		if _, ok := s.blob(f.Digest, int64(len(f.Data))); ok {
			continue
		}
		if revision.Sum(f.Data) != f.Digest {
			return fmt.Errorf("artifact: keep the pinned file %q: its bytes do not hash to %s", f.Path, f.Digest)
		}
		if err := s.keep(f.Digest, f.Data); err != nil {
			return fmt.Errorf("artifact: keep the pinned file %q: %w", f.Path, err)
		}
	}
	for _, of := range []struct {
		what string
		kind kind
		refs []string
	}{
		{"pinned image", pinnedKind(signing.MaxArtifactBytes), pins.Images},
		{"Plugin artifact", pluginKind(), plugins},
		{"policy artifact", policyKind(), policies},
	} {
		for _, ref := range of.refs {
			_, unwritten, err := s.load(ctx, ref, revision.Digest{}, of.kind)
			if err := errors.Join(err, unwritten); err != nil {
				return fmt.Errorf("artifact: keep the %s %s: %w", of.what, ref, err)
			}
		}
	}
	return nil
}

// Retain drops every cache entry no reference of refs or Config.Kept
// keeps: the manifests they name, their layers, signature lists and
// bundles stay, everything else is removed. The digest of a pinned file is a
// reference too, to one blob. The activation calls it with the Plugin
// images, policy artifacts and pinned content of the Revision it published;
// Config.Kept adds those of the Revisions a restart boots meanwhile, so
// neither a crash before the new Revision is written as Last-Known-Good
// nor, in Control mode, a Last-Known-Good older than the active Revision
// needs a pull. Failures are logged; the cache is disposable.
func (s *Store) Retain(ctx context.Context, refs []string) {
	if s.cfg.Kept != nil {
		refs = append(slices.Clone(refs), s.cfg.Kept()...)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	keep := map[string]bool{}
	for _, ref := range refs {
		if d, err := revision.Parse(ref); err == nil {
			keep[s.name(d)] = true
			continue
		}
		r, err := signing.ParseReference(ref)
		if err != nil || r.Digest.IsZero() {
			continue
		}
		m := s.name(r.Digest)
		keep[m], keep[m+signaturesSuffix] = true, true
		raw, ok := s.blob(r.Digest, signing.MaxArtifactBytes)
		if !ok {
			continue
		}
		for _, k := range kinds() {
			if descs, err := signing.ParseArtifact(raw, k.layout); err == nil {
				for _, l := range descs {
					keep[s.name(l.Digest)] = true
				}
			}
		}
		if list, err := os.ReadFile(s.path(r.Digest) + signaturesSuffix); err == nil {
			for _, line := range strings.Split(string(list), "\n") {
				if bd, err := revision.Parse(strings.TrimSpace(line)); err == nil {
					keep[s.name(bd)] = true
				}
			}
		}
	}
	s.passedMu.Lock()
	for d := range s.passed {
		if !keep[s.name(d)] {
			delete(s.passed, d)
		}
	}
	s.passedMu.Unlock()
	entries, err := os.ReadDir(s.dir)
	if err != nil {
		if !errors.Is(err, fs.ErrNotExist) {
			s.log.WarnContext(ctx, "artifact cache unreadable", catalog.KeyError, err.Error())
		}
		return
	}
	names := make([]string, 0, len(entries))
	for _, e := range entries {
		names = append(names, e.Name())
	}
	slices.Sort(names)
	for _, n := range names {
		if keep[n] {
			continue
		}
		if err := os.Remove(filepath.Join(s.dir, n)); err != nil && !errors.Is(err, fs.ErrNotExist) {
			s.log.WarnContext(ctx, "artifact cache entry not removed", "entry", n, catalog.KeyError, err.Error())
		}
	}
}

// name returns the cache file name of the blob of digest d.
func (s *Store) name(d revision.Digest) string { return strings.TrimPrefix(d.String(), "sha256:") }
