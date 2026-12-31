// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package registry

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/ravindu-rev/ruralz/internal/clock/clocktest"
	"github.com/ravindu-rev/ruralz/internal/config/hub"
	"github.com/ravindu-rev/ruralz/internal/config/revision"
	"github.com/ravindu-rev/ruralz/internal/control/config"
	"github.com/ravindu-rev/ruralz/internal/errcode"
	"github.com/ravindu-rev/ruralz/internal/signing"
	"github.com/ravindu-rev/ruralz/internal/signing/signingtest"
	"github.com/ravindu-rev/ruralz/internal/testkit/ociregistry"
	"github.com/ravindu-rev/ruralz/internal/testkit/pluginartifact"
)

// credentials writes a credential file holding user and pass for host.
func credentials(t *testing.T, host, user, pass string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "config.json")
	auth := base64.StdEncoding.EncodeToString([]byte(user + ":" + pass))
	if err := os.WriteFile(path, []byte(`{"auths":{"`+host+`":{"auth":"`+auth+`"}}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

// trustPolicy is a pluginTrustPolicy that trusts k.
func trustPolicy(t *testing.T, k *signingtest.Key) json.RawMessage {
	t.Helper()
	raw, err := json.Marshal(map[string]any{"keys": []string{string(k.PublicKeyPEM(t))}})
	if err != nil {
		t.Fatal(err)
	}
	return raw
}

// settings are what a Client reads, which a test changes as a reload or a
// new anchor set does.
type settings struct {
	registries []config.Registry
	policy     json.RawMessage
}

// client returns a Client over s and the certificates of reg.
func (s *settings) client(reg *ociregistry.Server) *Client {
	o := Options{
		Registries:  func() []config.Registry { return s.registries },
		TrustPolicy: func() ([]byte, error) { return s.policy, nil },
		Clock:       clocktest.New(time.Unix(1_800_000_000, 0)),
	}
	if reg != nil {
		o.RootCAs = reg.RootCAs()
	}
	return New(o)
}

// open returns the repository of s a test pushes to, past the client.
func open(t *testing.T, s *ociregistry.Server, repository string) *signing.Repository {
	t.Helper()
	repo, err := signing.NewRepository(signing.Reference{Registry: s.Host(), Repository: repository}, signing.RegistryOptions{RootCAs: s.RootCAs()})
	if err != nil {
		t.Fatal(err)
	}
	return repo
}

// TestRepository opens a repository only for a host of registries[],
// matched without regard to case and with its port, and follows the
// configuration: an entry a reload adds opens, one it removes no longer
// does.
func TestRepository(t *testing.T) {
	set := &settings{registries: []config.Registry{{Host: "ghcr.io"}, {Host: "Registry.Example:5000"}}}
	c := set.client(nil)
	for registry, ok := range map[string]bool{
		"ghcr.io": true, "GHCR.io": true, "registry.example:5000": true,
		"registry.example": false, "ghcr.io:443": false, "docker.io": false, "": false, "ghcr.io.evil.example": false,
	} {
		repo, err := c.Repository(registry, "acme/plugin")
		switch {
		case ok && (err != nil || repo.Reference().Registry != strings.ToLower(registry) || repo.Reference().Repository != "acme/plugin"):
			t.Errorf("Repository(%q) = %v", registry, err)
		case !ok && !errors.Is(err, ErrNotAllowed):
			t.Errorf("Repository(%q) = %v, want ErrNotAllowed", registry, err)
		}
	}
	set.registries = []config.Registry{{Host: "docker.io"}}
	if _, err := c.Repository("docker.io", "library/x"); err != nil {
		t.Errorf("after a reload that lists docker.io: %v", err)
	}
	if _, err := c.Repository("ghcr.io", "acme/plugin"); !errors.Is(err, ErrNotAllowed) {
		t.Errorf("after a reload that drops ghcr.io: %v, want ErrNotAllowed", err)
	}
	if _, err := c.Repository("docker.io", "UPPER"); err == nil || errors.Is(err, ErrNotAllowed) {
		t.Errorf("an invalid repository name: %v", err)
	}
}

// TestCredentials sends a registry the credentials of its own entry, read
// again for each repository, and never those of another entry.
func TestCredentials(t *testing.T) {
	s := ociregistry.Start(t, ociregistry.Options{Auth: ociregistry.AuthBasic, Users: map[string]string{"ci": "s3cret"}})
	path := credentials(t, s.Host(), "ci", "s3cret")
	set := &settings{registries: []config.Registry{{Host: s.Host(), CredentialsFile: path}}}
	c := set.client(s)
	resolve := func() error {
		repo, err := c.Repository(s.Host(), "acme/plugin")
		if err != nil {
			return err
		}
		_, err = repo.Resolve(t.Context(), "none")
		return err
	}
	if err := resolve(); !errors.Is(err, signing.ErrNotFound) {
		t.Errorf("with its credentials: %v, want the registry's 404", err)
	}
	// Another entry's file holds a credential for this registry too: this
	// registry still gets only its own entry's, here none.
	set.registries = []config.Registry{{Host: s.Host()}, {Host: "other.example", CredentialsFile: path}}
	if err := resolve(); !errors.Is(err, signing.ErrDenied) {
		t.Errorf("without credentials of its own: %v, want ErrDenied", err)
	}
	set.registries = []config.Registry{{Host: s.Host(), CredentialsFile: path}}
	if err := os.WriteFile(path, []byte("{"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := resolve(); err == nil || !strings.Contains(err.Error(), "the credentials of registry") {
		t.Errorf("an unreadable credential file: %v", err)
	}
}

// TestRedirectHosts follows a registry to the blob store its entry names,
// however the address spells the port, without the entry's credentials. A
// store that no entry names, or only another registry's, is not asked, and
// the error says which setting names it.
func TestRedirectHosts(t *testing.T) {
	ctx := t.Context()
	s := ociregistry.Start(t, ociregistry.Options{Auth: ociregistry.AuthBasic, Users: map[string]string{"ci": "s3cret"}})
	store := ociregistry.Start(t, ociregistry.Options{})
	path := credentials(t, s.Host(), "ci", "s3cret")
	creds, err := signing.ReadCredentialFile(path)
	if err != nil {
		t.Fatal(err)
	}
	repo, err := signing.NewRepository(signing.Reference{Registry: s.Host(), Repository: "acme/plugins"}, signing.RegistryOptions{Credentials: creds, RootCAs: s.RootCAs()})
	if err != nil {
		t.Fatal(err)
	}
	k := signingtest.NewKey(t)
	ref := s.Host() + "/acme/plugins@" + pluginartifact.Push(ctx, t, repo, []byte("bin"), pluginartifact.Options{Sign: k}).Digest.String()
	store.Mirror(s, "acme/plugins")
	s.Intercept(func(w http.ResponseWriter, r *http.Request) bool {
		if !strings.Contains(r.URL.Path, "/blobs/") || r.Header.Get("Authorization") == "" {
			return false
		}
		http.Redirect(w, r, store.URL()+r.URL.Path+"?signature=s1gned", http.StatusTemporaryRedirect) //nolint:gosec // G710: the test registry redirects to the test's own store.
		return true
	})
	set := &settings{policy: trustPolicy(t, k)}
	c := set.client(s)
	c.o.RootCAs.AppendCertsFromPEM(store.CA().CertPEM)

	for _, hosts := range [][]string{nil, {"other.example"}} {
		set.registries = []config.Registry{
			{Host: s.Host(), CredentialsFile: path, RedirectHosts: hosts}, {Host: "registry.example", RedirectHosts: []string{store.Host()}},
		}
		_, err := c.Plugins().Fetch(ctx, ref)
		if !errors.Is(err, signing.ErrRedirect) || !strings.Contains(err.Error(), "to "+store.Host()+": redirectHosts[] of registries[] entry "+s.Host()+" does not name it") {
			t.Errorf("redirectHosts %v: Fetch = %v, want ErrRedirect that names the setting", hosts, err)
		}
	}
	if n := len(store.Requests()); n != 0 {
		t.Errorf("a store no entry names got %d requests", n)
	}
	set.registries = []config.Registry{{Host: s.Host(), CredentialsFile: path, RedirectHosts: []string{"other.example", store.Host()}}}
	if got, err := c.Plugins().Fetch(ctx, ref); err != nil || string(got) != "bin" {
		t.Errorf("Fetch through the store its entry names = %q, %v", got, err)
	}
	asked := store.Requests()
	if len(asked) == 0 {
		t.Error("the store was never asked")
	}
	for _, r := range asked {
		if r.Authorization != "" {
			t.Errorf("%s %s reached the store with the registry's credential", r.Method, r.Path)
		}
	}
	for host, named := range map[string]string{"blobs.example:443": "Blobs.Example", "BLOBS.example": "blobs.example:443", "blobs.example:8443": "blobs.example:8443"} {
		if err := redirect(config.Registry{RedirectHosts: []string{named}}, host); err != nil {
			t.Errorf("a redirect to %s with %s named: %v", host, named, err)
		}
	}
	for _, host := range []string{"blobs.example:8443", "x.blobs.example", "blobs.example.evil.example"} {
		if err := redirect(config.Registry{RedirectHosts: []string{"blobs.example"}}, host); err == nil {
			t.Errorf("a redirect to %s is followed though only blobs.example is named", host)
		}
	}
}

// TestNoOtherHost follows no redirect to a host nobody named and asks a token
// service on another host only when registries[] lists that host.
func TestNoOtherHost(t *testing.T) {
	s := ociregistry.Start(t, ociregistry.Options{})
	set := &settings{registries: []config.Registry{{Host: s.Host()}}}
	repo, err := set.client(s).Repository(s.Host(), "acme/plugin")
	if err != nil {
		t.Fatal(err)
	}
	s.Intercept(func(w http.ResponseWriter, r *http.Request) bool {
		http.Redirect(w, r, "https://store.example/object", http.StatusTemporaryRedirect)
		return true
	})
	if _, err := repo.Resolve(t.Context(), "v1"); !errors.Is(err, signing.ErrRedirect) {
		t.Errorf("a redirect: %v, want ErrRedirect", err)
	}
	s.Intercept(func(w http.ResponseWriter, _ *http.Request) bool {
		w.Header().Set("WWW-Authenticate", `Bearer realm="https://203.0.113.7/token",service="s"`)
		w.WriteHeader(http.StatusUnauthorized)
		return true
	})
	if _, err := repo.Resolve(t.Context(), "v1"); !errors.Is(err, signing.ErrHostRefused) {
		t.Errorf("a token service on another host: %v, want ErrHostRefused", err)
	}
}

// TestPlugins fetches a signed Plugin artifact and codes every failure the
// online stage reports: a registry outside registries[], another layout, an
// image not pinned by digest and an invalid trust policy RZ-CFG-028, an
// unsigned one RZ-CFG-033, a binary past the limit RZ-CFG-048; a registry
// that does not answer carries no code, and mode off verifies nothing.
func TestPlugins(t *testing.T) {
	s := ociregistry.Start(t, ociregistry.Options{})
	ctx := t.Context()
	repo := open(t, s, "acme/plugins")
	k := signingtest.NewKey(t)
	trusted := trustPolicy(t, k)
	set := &settings{registries: []config.Registry{{Host: s.Host()}}, policy: trusted}
	c := set.client(s)
	ref := func(d signing.Descriptor) string { return s.Host() + "/acme/plugins@" + d.Digest.String() }
	bin := []byte("\x00asm\x01\x00\x00\x00")
	signed := ref(pluginartifact.Push(ctx, t, repo, bin, pluginartifact.Options{Sign: k}))
	unsigned := ref(pluginartifact.Push(ctx, t, repo, []byte("u"), pluginartifact.Options{}))
	if got, err := c.Plugins().Fetch(ctx, signed); err != nil || string(got) != string(bin) {
		t.Fatalf("Fetch = %q, %v", got, err)
	}
	digest := "@sha256:" + strings.Repeat("a", 64)
	for name, tt := range map[string]struct {
		policy json.RawMessage
		ref    string
		code   string
	}{
		"unsigned":                    {trusted, unsigned, hub.CodePluginSignature},
		"another layout":              {trusted, ref(pluginartifact.Push(ctx, t, repo, []byte("l"), pluginartifact.Options{Sign: k, LayerMediaType: "application/octet-stream"})), hub.CodePluginArtifact},
		"too large":                   {trusted, ref(pluginartifact.Push(ctx, t, repo, []byte("big"), pluginartifact.Options{Sign: k, LayerSize: hub.MaxPluginBytes + 1})), hub.CodePluginStructure},
		"not pinned":                  {trusted, s.Host() + "/acme/plugins:latest", hub.CodePluginArtifact},
		"malformed":                   {trusted, "no registry", hub.CodePluginArtifact},
		"a registry not listed":       {trusted, "registry.example/acme/plugins" + digest, hub.CodePluginArtifact},
		"no trust policy":             {nil, signed, hub.CodePluginSignature},
		"an unusable trust policy":    {json.RawMessage(`{"keys":["x"]}`), signed, hub.CodePluginArtifact},
		"a repository it cannot open": {trusted, s.Host() + "/acme/none" + digest, ""},
	} {
		set.policy = tt.policy
		_, err := c.Plugins().Fetch(ctx, tt.ref)
		if code, _ := errcode.CodeOf(err); err == nil || code != tt.code {
			t.Errorf("%s: Fetch = %v, want code %q", name, err, tt.code)
		}
	}
	set.policy = json.RawMessage(`{"mode":"off"}`)
	if got, err := c.Plugins().Fetch(ctx, unsigned); err != nil || string(got) != "u" {
		t.Errorf("an unsigned artifact under mode off = %q, %v", got, err)
	}
}

// TestSignatures remembers who signed each artifact as its last fetch found
// it, why nobody trusted did under mode warn, and nothing under mode off,
// for a bounded number of artifacts.
func TestSignatures(t *testing.T) {
	s := ociregistry.Start(t, ociregistry.Options{})
	ctx := t.Context()
	repo := open(t, s, "acme/plugins")
	k := signingtest.NewKey(t)
	set := &settings{registries: []config.Registry{{Host: strings.ToUpper(s.Host())}}, policy: trustPolicy(t, k)}
	c := set.client(s)
	push := func(bin string, sign *signingtest.Key) string {
		return s.Host() + "/acme/plugins@" + pluginartifact.Push(ctx, t, repo, []byte(bin), pluginartifact.Options{Sign: sign}).Digest.String()
	}
	fetch := func(ref string) {
		t.Helper()
		if _, err := c.Plugins().Fetch(ctx, ref); err != nil {
			t.Fatal(err)
		}
	}
	signed, unsigned := push("a", k), push("b", nil)
	if _, ok := c.Signatures(signed); ok {
		t.Error("an artifact never fetched has signatures")
	}
	fetch(strings.Replace(signed, "@", ":v1@", 1))
	got, ok := c.Signatures(signed)
	if !ok || len(got.Signers) != 1 || !strings.HasPrefix(got.Signers[0], "key sha256:") || got.Unverified != "" {
		t.Errorf("a signed artifact = %+v, %t", got, ok)
	}
	policy := set.policy
	set.policy = append(json.RawMessage(`{"mode":"warn",`), policy[1:]...)
	fetch(unsigned)
	if got, ok := c.Signatures(unsigned); !ok || len(got.Signers) != 0 || !strings.Contains(got.Unverified, "no Sigstore bundle referrer") {
		t.Errorf("an unsigned artifact under mode warn = %+v, %t", got, ok)
	}
	set.policy = json.RawMessage(`{"mode":"off"}`)
	fetch(signed)
	if got, ok := c.Signatures(signed); ok {
		t.Errorf("an artifact fetched under mode off = %+v", got)
	}
	for i := range remembered {
		c.remember(signing.Reference{Registry: "GHCR.io", Repository: "acme/p" + strconv.Itoa(i)}, &Signatures{Signers: []string{"x"}})
	}
	if _, ok := c.Signatures(unsigned); ok || len(c.signatures) != remembered || len(c.order) != remembered {
		t.Errorf("%d artifacts are remembered in an order of %d, the oldest %t", len(c.signatures), len(c.order), ok)
	}
}

// TestPolicies fetches a signed policy artifact's layers and codes a
// registry outside registries[] and an unsigned artifact RZ-CFG-054.
func TestPolicies(t *testing.T) {
	s := ociregistry.Start(t, ociregistry.Options{})
	ctx := t.Context()
	k := signingtest.NewKey(t)
	set := &settings{registries: []config.Registry{{Host: s.Host()}}, policy: trustPolicy(t, k)}
	c := set.client(s)
	layers, err := c.Policies().Fetch(ctx, pushPolicy(ctx, t, s, k, "permit(principal, action, resource);"))
	if err != nil || len(layers) != 1 || layers[0].Title != "p.cedar" || layers[0].MediaType != hub.MediaTypeCedar {
		t.Fatalf("Fetch = %+v, %v", layers, err)
	}
	for name, ref := range map[string]string{
		"unsigned":              pushPolicy(ctx, t, s, nil, "forbid(principal, action, resource);"),
		"a registry not listed": "registry.example/acme/policies@sha256:" + strings.Repeat("a", 64),
		"not pinned":            s.Host() + "/acme/policies:latest",
	} {
		_, err := c.Policies().Fetch(ctx, ref)
		if code, _ := errcode.CodeOf(err); code != hub.CodeEngineArtifact {
			t.Errorf("%s: Fetch = %v, want RZ-CFG-054", name, err)
		}
	}
}

// TestPinned fetches the one layer of a signed image whatever its types say,
// remembers who signed it, and codes every lasting failure RZ-CFG-063: a
// registry outside registries[], an image not pinned by digest, one with
// another number of layers and one whose signature does not pass. A layer of
// another digest is RZ-CFG-027, one of more bytes than the source limit leaves
// RZ-CFG-001, and a registry that does not answer carries no code.
func TestPinned(t *testing.T) {
	s := ociregistry.Start(t, ociregistry.Options{})
	ctx := t.Context()
	k := signingtest.NewKey(t)
	trusted := trustPolicy(t, k)
	set := &settings{registries: []config.Registry{{Host: s.Host()}}, policy: trusted}
	c := set.client(s)
	image := func(sign *signingtest.Key, layers ...string) string {
		return pushImage(ctx, t, s, "acme/descriptors", sign, "application/x-descriptors", "application/x-protobuf", layers...)
	}
	const content = "\x0a\x01descriptors"
	const limit = int64(len(content))
	signed := image(k, content)
	if got, err := c.Pinned().Fetch(ctx, signed, limit); err != nil || string(got) != content {
		t.Fatalf("Fetch = %q, %v", got, err)
	}
	if got, ok := c.Signatures(signed); !ok || len(got.Signers) != 1 {
		t.Errorf("the signatures of a pinned image = %+v, %t", got, ok)
	}
	unsigned, digest := image(nil, "u"), "@sha256:"+strings.Repeat("a", 64)
	for name, tt := range map[string]struct {
		policy json.RawMessage
		ref    string
		code   string
	}{
		"unsigned":                    {trusted, unsigned, hub.CodePinnedContent},
		"two layers":                  {trusted, image(k, "a", "b"), hub.CodePinnedContent},
		"not pinned":                  {trusted, s.Host() + "/acme/descriptors:latest", hub.CodePinnedContent},
		"malformed":                   {trusted, "no registry", hub.CodePinnedContent},
		"a registry not listed":       {trusted, "registry.example/acme/descriptors" + digest, hub.CodePinnedContent},
		"no trust policy":             {nil, signed, hub.CodePinnedContent},
		"an unusable trust policy":    {json.RawMessage(`{"keys":["x"]}`), signed, hub.CodePinnedContent},
		"a repository it cannot open": {trusted, s.Host() + "/acme/none" + digest, ""},
		"one byte past the limit":     {trusted, image(k, content+"s"), hub.CodePinnedLimit},
	} {
		set.policy = tt.policy
		_, err := c.Pinned().Fetch(ctx, tt.ref, limit)
		if code, _ := errcode.CodeOf(err); err == nil || code != tt.code {
			t.Errorf("%s: Fetch = %v, want code %q", name, err, tt.code)
		}
	}
	set.policy = json.RawMessage(`{"mode":"off"}`)
	if got, err := c.Pinned().Fetch(ctx, unsigned, limit); err != nil || string(got) != "u" {
		t.Errorf("an unsigned image under mode off = %q, %v", got, err)
	}
	tampered := image(k, "written")
	s.Tamper(revision.Sum([]byte("written")).String(), []byte("altered"))
	if _, err := c.Pinned().Fetch(ctx, tampered, limit); err == nil || !strings.Contains(err.Error(), hub.CodePinnedDigest) {
		t.Errorf("a layer of other bytes: Fetch = %v, want RZ-CFG-027", err)
	}
}

// pushPolicy pushes a policy artifact of one Cedar file, signed with sign
// when set, and returns its reference.
func pushPolicy(ctx context.Context, t *testing.T, s *ociregistry.Server, sign *signingtest.Key, policy string) string {
	t.Helper()
	return pushImage(ctx, t, s, "acme/policies", sign, hub.ArtifactTypePolicy, hub.MediaTypeCedar, policy)
}

// pushImage pushes an image of the given types, whose layers are titled
// p.cedar, signed with sign when set, and returns its reference.
func pushImage(ctx context.Context, t *testing.T, s *ociregistry.Server, repository string, sign *signingtest.Key, artifactType, mediaType string, layers ...string) string {
	t.Helper()
	repo := open(t, s, repository)
	cfg, err := repo.PushBlob(ctx, signing.MediaTypeEmpty, []byte("{}"))
	if err != nil {
		t.Fatal(err)
	}
	pushed := make([]any, len(layers))
	for i, data := range layers {
		l, err := repo.PushBlob(ctx, mediaType, []byte(data))
		if err != nil {
			t.Fatal(err)
		}
		pushed[i] = map[string]any{
			"mediaType": l.MediaType, "digest": l.Digest.String(), "size": l.Size,
			"annotations": map[string]string{signing.AnnotationTitle: "p.cedar"},
		}
	}
	raw, err := json.Marshal(map[string]any{
		"schemaVersion": 2, "mediaType": signing.MediaTypeImageManifest, "artifactType": artifactType,
		"config": map[string]any{"mediaType": cfg.MediaType, "digest": cfg.Digest.String(), "size": cfg.Size},
		"layers": pushed,
	})
	if err != nil {
		t.Fatal(err)
	}
	md, err := repo.PushManifest(ctx, signing.MediaTypeImageManifest, raw, "")
	if err != nil {
		t.Fatal(err)
	}
	if sign != nil {
		st, err := signing.SignatureStatement(md.Digest, nil)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := signing.PushSignature(ctx, repo, md, sign.Sign(t, st, nil), time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)); err != nil {
			t.Fatal(err)
		}
	}
	return s.Host() + "/" + repository + "@" + md.Digest.String()
}
