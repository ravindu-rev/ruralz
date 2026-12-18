// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

// Package artifact is the Node's OCI artifact store for the policy
// artifacts of authz.opa and authz.cedar Policies
// (docs/architecture/08-security-and-identity.md "OPA and Cedar schemas"):
// it fetches each by digest from the registry its reference names, with
// the Node's registry credentials and through the egress guard, verifies
// it under the Plugin trust policy (signing.PullArtifact), and keeps it in
// the disposable cache ${RURALZ_DATA_DIR}/cache/oci/sha256/
// (docs/architecture/03-data-plane.md "Process model and state"). A cached
// artifact is verified again whenever it is read, every blob against its
// digest and its Sigstore bundles under the trust policy in force, so a
// restarted Node boots Last-Known-Good while the registry is down, and a
// cache entry that fails any check is fetched again. After each
// activation Retain drops the entries the active Revision does not name.
package artifact

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"

	"github.com/ravindu-rev/ruralz/internal/config/hub"
	"github.com/ravindu-rev/ruralz/internal/config/revision"
	"github.com/ravindu-rev/ruralz/internal/errcode"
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
	// Verifier checks signatures under the Plugin trust policy; nil when
	// its mode is off, which the caller raises plugin_signature_off for.
	Verifier *signing.SigstoreVerifier
	// Registry reaches each artifact's registry: credentials, roots, the
	// egress-guarded dialer, user agent, proxy and clock.
	Registry signing.RegistryOptions
	// Logger records cache misses, write failures and signatures that do
	// not pass under ModeWarn; nil discards them.
	Logger *slog.Logger
}

// Store fetches, verifies and caches policy artifacts. It implements
// hub.PolicyArtifacts and is safe for concurrent use.
type Store struct {
	cfg Config
	dir string
	log *slog.Logger
	// mu serializes Retain against the cache writes of Fetch.
	mu sync.RWMutex
}

var _ hub.PolicyArtifacts = (*Store)(nil)

// New returns a Store over cfg.
func New(cfg Config) (*Store, error) {
	if cfg.DataDir == "" {
		return nil, fmt.Errorf("%w: DataDir is required", ErrConfig)
	}
	s := &Store{cfg: cfg, dir: filepath.Join(cfg.DataDir, filepath.FromSlash(CacheDir), "sha256"), log: cfg.Logger}
	if s.log == nil {
		s.log = slog.New(slog.DiscardHandler)
	}
	return s, nil
}

// Fetch returns the layers of the policy artifact ref names, in manifest
// order: from the cache when its entry verifies, else pulled from the
// registry and cached. A reference that is not pinned by digest, and every
// deterministic failure of the pull, is RZ-CFG-054; a registry that cannot
// answer carries no code (hub.PolicyArtifacts).
func (s *Store) Fetch(ctx context.Context, ref string) ([]hub.PolicyLayer, error) {
	r, err := signing.ParseReference(ref)
	if err != nil {
		return nil, errcode.Wrap(hub.CodeEngineArtifact, err)
	}
	if r.Digest.IsZero() {
		return nil, errcode.Wrap(hub.CodeEngineArtifact, fmt.Errorf("%s is not pinned by digest", ref))
	}
	if layers, ok := s.read(r.Digest); ok {
		return layers, nil
	}
	repo, err := signing.NewRepository(r, s.cfg.Registry)
	if err != nil {
		return nil, errcode.Wrap(hub.CodeEngineArtifact, err)
	}
	pulled, err := signing.PullArtifact(ctx, repo, signing.Descriptor{MediaType: signing.MediaTypeImageManifest, Digest: r.Digest},
		signing.ArtifactOptions{ArtifactType: hub.ArtifactTypePolicy, Code: hub.CodeEngineArtifact, Verifier: s.cfg.Verifier})
	if err != nil {
		return nil, err
	}
	if pulled.Unverified != nil {
		s.log.WarnContext(ctx, "policy artifact signature does not pass; the Plugin trust policy's mode warn lets it through",
			"artifact", ref, catalog.KeyError, pulled.Unverified.Error())
	}
	s.write(ctx, pulled)
	out := make([]hub.PolicyLayer, len(pulled.Layers))
	for i, l := range pulled.Layers {
		out[i] = hub.PolicyLayer{MediaType: l.MediaType, Title: l.Title, Data: l.Data}
	}
	return out, nil
}

// read returns the cached artifact of manifest d when every blob hashes to
// its digest and, under a Verifier of mode enforce, a cached bundle still
// verifies; false is a miss.
func (s *Store) read(d revision.Digest) ([]hub.PolicyLayer, bool) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	raw, ok := s.blob(d, signing.MaxArtifactBytes)
	if !ok {
		return nil, false
	}
	descs, err := signing.ParseArtifact(raw, hub.ArtifactTypePolicy)
	if err != nil {
		return nil, false
	}
	if v := s.cfg.Verifier; v != nil && v.Mode() == signing.ModeEnforce && !s.verified(v, d) {
		return nil, false
	}
	out := make([]hub.PolicyLayer, 0, len(descs))
	var total int64
	for _, l := range descs {
		total += l.Size
		if total > signing.MaxArtifactBytes {
			return nil, false
		}
		data, ok := s.blob(l.Digest, l.Size)
		if !ok || int64(len(data)) != l.Size {
			return nil, false
		}
		out = append(out, hub.PolicyLayer{MediaType: l.MediaType, Title: l.Title, Data: data})
	}
	return out, true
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

// blob reads the cached blob of digest d, at most limit bytes, and reports
// whether it is there and hashes to d.
func (s *Store) blob(d revision.Digest, limit int64) ([]byte, bool) {
	f, err := os.Open(s.path(d))
	if err != nil {
		return nil, false
	}
	defer func() { _ = f.Close() }()
	info, err := f.Stat()
	if err != nil || !info.Mode().IsRegular() || info.Size() > limit {
		return nil, false
	}
	data := make([]byte, info.Size())
	if _, err := io.ReadFull(f, data); err != nil {
		return nil, false
	}
	if revision.Sum(data) != d {
		return nil, false
	}
	return data, true
}

// write caches pulled: its layers and verified bundles, then its manifest
// and its signature list, so a reader never meets a manifest whose blobs
// are missing. A failed write only costs a fetch later.
func (s *Store) write(ctx context.Context, p *signing.PulledArtifact) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	if err := os.MkdirAll(s.dir, 0o700); err != nil {
		s.log.WarnContext(ctx, "policy artifact cache unwritable", catalog.KeyError, err.Error())
		return
	}
	for _, l := range p.Layers {
		if err := s.put(l.Digest, l.Data); err != nil {
			s.log.WarnContext(ctx, "policy artifact cache write failed", catalog.KeyError, err.Error())
			return
		}
	}
	var list strings.Builder
	for _, sig := range p.Signatures {
		if len(sig.Bundle) == 0 {
			continue
		}
		bd := revision.Sum(sig.Bundle)
		if err := s.put(bd, sig.Bundle); err != nil {
			s.log.WarnContext(ctx, "policy artifact cache write failed", catalog.KeyError, err.Error())
			return
		}
		list.WriteString(bd.String())
		list.WriteByte('\n')
	}
	if err := s.put(p.Manifest.Digest, p.Raw); err != nil {
		s.log.WarnContext(ctx, "policy artifact cache write failed", catalog.KeyError, err.Error())
		return
	}
	if err := s.replace(s.path(p.Manifest.Digest)+signaturesSuffix, []byte(list.String())); err != nil {
		s.log.WarnContext(ctx, "policy artifact cache write failed", catalog.KeyError, err.Error())
	}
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

// Retain drops every cache entry no reference of refs keeps: the
// manifests refs name, their layers, signature lists and bundles stay,
// everything else is removed. The activation calls it with the policy
// artifacts of the Revision it published, so the cache holds what the
// active Revision, which file mode keeps as Last-Known-Good, needs.
// Failures are logged; the cache is disposable.
func (s *Store) Retain(ctx context.Context, refs []string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	keep := map[string]bool{}
	for _, ref := range refs {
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
		if descs, err := signing.ParseArtifact(raw, hub.ArtifactTypePolicy); err == nil {
			for _, l := range descs {
				keep[s.name(l.Digest)] = true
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
	entries, err := os.ReadDir(s.dir)
	if err != nil {
		if !errors.Is(err, fs.ErrNotExist) {
			s.log.WarnContext(ctx, "policy artifact cache unreadable", catalog.KeyError, err.Error())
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
			s.log.WarnContext(ctx, "policy artifact cache entry not removed", "entry", n, catalog.KeyError, err.Error())
		}
	}
}

// name returns the cache file name of the blob of digest d.
func (s *Store) name(d revision.Digest) string { return strings.TrimPrefix(d.String(), "sha256:") }
