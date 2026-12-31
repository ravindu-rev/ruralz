// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package ociclient

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/ravindu-rev/ruralz/internal/cli/command"
	"github.com/ravindu-rev/ruralz/internal/config/hub"
	"github.com/ravindu-rev/ruralz/internal/config/revision"
	"github.com/ravindu-rev/ruralz/internal/errcode"
	"github.com/ravindu-rev/ruralz/internal/signing"
	"github.com/ravindu-rev/ruralz/internal/signing/signingtest"
	"github.com/ravindu-rev/ruralz/internal/testkit/ociregistry"
	"github.com/ravindu-rev/ruralz/internal/testkit/pluginartifact"
)

// env is a test environment: variables and a home directory.
func env(vars map[string]string, home string) Env {
	return Env{
		LookupEnv: func(k string) (string, bool) { v, ok := vars[k]; return v, ok },
		Home:      func() (string, error) { return home, nil },
	}
}

// write writes data to a file in dir and returns its path.
func write(t *testing.T, dir, name, data string) string {
	t.Helper()
	p := filepath.Join(dir, name)
	if err := os.WriteFile(p, []byte(data), 0o600); err != nil {
		t.Fatal(err)
	}
	return p
}

// TestFetchersSettings covers the flags and their defaults: a
// missing standard credential file is anonymous, a missing
// --registry-auth-file or trust policy file exits 2, and the trust policy
// comes from --trust-policy-file, else RURALZ_TRUST_POLICY_FILE.
func TestFetchersSettings(t *testing.T) {
	dir := t.TempDir()
	k := signingtest.NewKey(t)
	write(t, dir, "plugins.pem", string(k.PublicKeyPEM(t)))
	trust := write(t, dir, "trust.yaml", "plugins:\n  keys: [plugins.pem]\n")
	creds := write(t, dir, "config.json", `{"auths": {"registry.example": {"auth": "dXNlcjpwYXNz"}}}`)
	home := t.TempDir()
	for _, tt := range []struct {
		name string
		fl   Flags
		vars map[string]string
		ok   bool
		hasV bool
	}{
		{"defaults", Flags{}, nil, true, true},
		{"standard file", Flags{}, map[string]string{"DOCKER_CONFIG": dir}, true, true},
		{"auth file", Flags{authFile: creds}, nil, true, true},
		{"missing auth file", Flags{authFile: filepath.Join(dir, "none.json")}, nil, false, false},
		{"trust policy flag", Flags{trustFile: trust}, nil, true, true},
		{"trust policy setting", Flags{}, map[string]string{EnvTrustPolicyFile: trust}, true, true},
		{"missing trust policy", Flags{trustFile: filepath.Join(dir, "none.yaml")}, nil, false, false},
		{"plugins off", Flags{trustFile: write(t, dir, "off.yaml", "plugins: {mode: off}\n")}, nil, true, false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			fs, err := tt.fl.Fetchers(t.Context(), env(tt.vars, home), signing.RegistryOptions{})
			if !tt.ok {
				var ee *command.ExitError
				if !errors.As(err, &ee) || ee.Code != command.ExitNoResult {
					t.Fatalf("Fetchers = %v, want exit 2", err)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			f := fs.Policies.(*fetcher)
			if (f.verifier != nil) != tt.hasV {
				t.Errorf("verifier %v, want one: %v", f.verifier, tt.hasV)
			}
			if pf, ok := fs.Plugins.(pluginFetcher); !ok || pf.f != f {
				t.Errorf("Plugins = %#v, want the same fetcher", fs.Plugins)
			}
			if pf, ok := fs.Pinned.(pinnedFetcher); !ok || pf.f != f {
				t.Errorf("Pinned = %#v, want the same fetcher", fs.Pinned)
			}
		})
	}
}

// TestFetch covers the online stage's fetch: a signed policy artifact's
// layers, and RZ-CFG-054 for an unsigned one or a reference not pinned by
// digest.
func TestFetch(t *testing.T) {
	s := ociregistry.Start(t, ociregistry.Options{})
	ctx := t.Context()
	repo, err := signing.NewRepository(signing.Reference{Registry: s.Host(), Repository: "acme/policies"}, signing.RegistryOptions{RootCAs: s.RootCAs()})
	if err != nil {
		t.Fatal(err)
	}
	push := func(sign *signingtest.Key, policy string) string {
		cfg, err := repo.PushBlob(ctx, signing.MediaTypeEmpty, []byte("{}"))
		if err != nil {
			t.Fatal(err)
		}
		l, err := repo.PushBlob(ctx, hub.MediaTypeCedar, []byte(policy))
		if err != nil {
			t.Fatal(err)
		}
		raw, err := json.Marshal(map[string]any{
			"schemaVersion": 2, "mediaType": signing.MediaTypeImageManifest, "artifactType": hub.ArtifactTypePolicy,
			"config": map[string]any{"mediaType": cfg.MediaType, "digest": cfg.Digest.String(), "size": cfg.Size},
			"layers": []any{map[string]any{
				"mediaType": l.MediaType, "digest": l.Digest.String(), "size": l.Size,
				"annotations": map[string]string{signing.AnnotationTitle: "p.cedar"},
			}},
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
		return s.Host() + "/acme/policies@" + md.Digest.String()
	}
	k := signingtest.NewKey(t)
	pk, err := signing.ParsePublicKey(k.PublicKeyPEM(t))
	if err != nil {
		t.Fatal(err)
	}
	v, err := signing.NewSigstoreVerifier(signing.Policy{Keys: []*signing.PublicKey{pk}})
	if err != nil {
		t.Fatal(err)
	}
	f := &fetcher{verifier: v, opts: signing.RegistryOptions{RootCAs: s.RootCAs()}}
	layers, err := f.Fetch(ctx, push(k, "permit(principal, action, resource);"))
	if err != nil || len(layers) != 1 || layers[0].Title != "p.cedar" || layers[0].MediaType != hub.MediaTypeCedar {
		t.Fatalf("Fetch = %+v, %v", layers, err)
	}
	for name, ref := range map[string]string{
		"unsigned":   push(nil, "forbid(principal, action, resource);"),
		"not pinned": s.Host() + "/acme/policies:latest",
		"malformed":  "no registry",
	} {
		_, err := f.Fetch(ctx, ref)
		if code, _ := errcode.CodeOf(err); code != hub.CodeEngineArtifact {
			t.Errorf("%s: Fetch = %v, want RZ-CFG-054", name, err)
		}
	}
	// A repository the registry does not hold is its answer, not a
	// deterministic failure.
	_, err = f.Fetch(ctx, s.Host()+"/acme/none@sha256:"+strings.Repeat("a", 64))
	if err == nil {
		t.Fatal("a missing artifact served")
	}
	if _, coded := errcode.CodeOf(err); coded {
		t.Errorf("a registry answer is coded: %v", err)
	}
}

// TestFetchPlugin covers the online stage's Plugin fetch: a signed
// artifact's guest binary; RZ-CFG-033 for an unsigned one, RZ-CFG-028 for
// another layout, content of another digest or an image not pinned by
// digest, RZ-CFG-048 for a binary past the size limit, which is refused
// before it is fetched; and no code for a registry that does not answer.
func TestFetchPlugin(t *testing.T) {
	s := ociregistry.Start(t, ociregistry.Options{})
	ctx := t.Context()
	repo, err := signing.NewRepository(signing.Reference{Registry: s.Host(), Repository: "acme/plugins"}, signing.RegistryOptions{RootCAs: s.RootCAs()})
	if err != nil {
		t.Fatal(err)
	}
	k := signingtest.NewKey(t)
	pk, err := signing.ParsePublicKey(k.PublicKeyPEM(t))
	if err != nil {
		t.Fatal(err)
	}
	v, err := signing.NewSigstoreVerifier(signing.Policy{Keys: []*signing.PublicKey{pk}})
	if err != nil {
		t.Fatal(err)
	}
	f := pluginFetcher{&fetcher{verifier: v, opts: signing.RegistryOptions{RootCAs: s.RootCAs()}}}
	ref := func(d signing.Descriptor) string { return s.Host() + "/acme/plugins@" + d.Digest.String() }
	bin := []byte("\x00asm\x01\x00\x00\x00")
	got, err := f.Fetch(ctx, ref(pluginartifact.Push(ctx, t, repo, bin, pluginartifact.Options{Sign: k})))
	if err != nil || string(got) != string(bin) {
		t.Fatalf("Fetch = %q, %v", got, err)
	}
	for name, tt := range map[string]struct {
		ref  string
		code string
	}{
		"unsigned":       {ref(pluginartifact.Push(ctx, t, repo, []byte("u"), pluginartifact.Options{})), hub.CodePluginSignature},
		"another layout": {ref(pluginartifact.Push(ctx, t, repo, []byte("l"), pluginartifact.Options{Sign: k, LayerMediaType: "application/octet-stream"})), hub.CodePluginArtifact},
		"too large":      {ref(pluginartifact.Push(ctx, t, repo, []byte("big"), pluginartifact.Options{Sign: k, LayerSize: hub.MaxPluginBytes + 1})), hub.CodePluginStructure},
		"not pinned":     {s.Host() + "/acme/plugins:latest", hub.CodePluginArtifact},
		"malformed":      {"no registry", hub.CodePluginArtifact},
	} {
		_, err := f.Fetch(ctx, tt.ref)
		if code, _ := errcode.CodeOf(err); code != tt.code {
			t.Errorf("%s: Fetch = %v, want %s", name, err, tt.code)
		}
	}
	_, err = f.Fetch(ctx, s.Host()+"/acme/none@sha256:"+strings.Repeat("a", 64))
	if _, coded := errcode.CodeOf(err); err == nil || coded {
		t.Errorf("a missing artifact: %v, want an uncoded registry answer", err)
	}
}

// TestFetchPinned covers the online stage's fetch of a pinned image: the one
// layer of a signed image whatever its types say; RZ-CFG-063 for an unsigned
// one, another number of layers, a reference not pinned by digest and one
// that does not parse; RZ-CFG-027 for bytes of another digest; RZ-CFG-001 for
// more bytes than the source limit leaves; no signature asked for without a
// verifier (mode off); and no code for a registry that does not answer.
func TestFetchPinned(t *testing.T) {
	s := ociregistry.Start(t, ociregistry.Options{})
	ctx := t.Context()
	repo, err := signing.NewRepository(signing.Reference{Registry: s.Host(), Repository: "acme/schemas"}, signing.RegistryOptions{RootCAs: s.RootCAs()})
	if err != nil {
		t.Fatal(err)
	}
	k := signingtest.NewKey(t)
	v, err := signing.NewSigstoreVerifier(policyOf(t, k, signing.ModeEnforce))
	if err != nil {
		t.Fatal(err)
	}
	f := pinnedFetcher{&fetcher{verifier: v, opts: signing.RegistryOptions{RootCAs: s.RootCAs()}}}
	push := func(content string, sign *signingtest.Key) string {
		return s.Host() + "/acme/schemas@" + pluginartifact.Push(ctx, t, repo, []byte(content), pluginartifact.Options{
			Sign: sign, ArtifactType: "application/vnd.example.schema.v1", ConfigMediaType: signing.MediaTypeEmpty, LayerMediaType: "text/plain",
		}).Digest.String()
	}
	signed, unsigned := push("type Query", k), push("type Mutation", nil)
	const limit = int64(len("type Mutation"))
	if got, err := f.Fetch(ctx, signed, limit); err != nil || string(got) != "type Query" {
		t.Fatalf("Fetch = %q, %v", got, err)
	}
	two, err := signing.ArtifactManifest("application/vnd.example.schema.v1", Blob{MediaType: signing.MediaTypeEmpty, Content: []byte(signing.EmptyConfig)}.descriptor(),
		[]signing.Descriptor{Blob{MediaType: "text/plain", Content: []byte("a")}.descriptor(), Blob{MediaType: "text/plain", Content: []byte("b")}.descriptor()}, nil)
	if err != nil {
		t.Fatal(err)
	}
	layers, err := repo.PushManifest(ctx, signing.MediaTypeImageManifest, two, "")
	if err != nil {
		t.Fatal(err)
	}
	tampered := push("written", k)
	s.Tamper(revision.Sum([]byte("written")).String(), []byte("altered"))
	for name, tt := range map[string]struct{ ref, code string }{
		"unsigned":                  {unsigned, hub.CodePinnedContent},
		"two layers":                {s.Host() + "/acme/schemas@" + layers.Digest.String(), hub.CodePinnedContent},
		"not pinned":                {s.Host() + "/acme/schemas:latest", hub.CodePinnedContent},
		"malformed":                 {"no registry", hub.CodePinnedContent},
		"bytes of another digest":   {tampered, hub.CodePinnedDigest},
		"one byte past the limit":   {push("type Mutations", k), hub.CodePinnedLimit},
		"an image it does not hold": {s.Host() + "/acme/none@sha256:" + strings.Repeat("a", 64), ""},
	} {
		if _, err := f.Fetch(ctx, tt.ref, limit); err == nil {
			t.Errorf("%s: the image served", name)
		} else if code, _ := errcode.CodeOf(err); code != tt.code {
			t.Errorf("%s: Fetch = %v, want code %q", name, err, tt.code)
		}
	}
	f.f.verifier = nil
	if got, err := f.Fetch(ctx, unsigned, limit); err != nil || string(got) != "type Mutation" {
		t.Errorf("an unsigned image without a verifier = %q, %v", got, err)
	}
}
