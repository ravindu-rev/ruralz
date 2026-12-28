// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package ociclient

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/url"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/ravindu-rev/ruralz/internal/buildinfo"
	"github.com/ravindu-rev/ruralz/internal/cli/command"
	"github.com/ravindu-rev/ruralz/internal/config/revision"
	"github.com/ravindu-rev/ruralz/internal/signing"
	"github.com/ravindu-rev/ruralz/internal/signing/signingtest"
	"github.com/ravindu-rev/ruralz/internal/testkit/ociregistry"
)

// pushedAt is the time the publisher tests push at.
var pushedAt = time.Date(2026, 12, 18, 9, 0, 0, 0, time.UTC)

// exitCode returns the exit code err carries, -1 for another error.
func exitCode(err error) int {
	var ee *command.ExitError
	if !errors.As(err, &ee) {
		return -1
	}
	return ee.Code
}

// policyOf returns a policy trusting key, of mode.
func policyOf(t *testing.T, key *signingtest.Key, mode signing.Mode) signing.Policy {
	t.Helper()
	pk, err := signing.ParsePublicKey(key.PublicKeyPEM(t))
	if err != nil {
		t.Fatal(err)
	}
	return signing.Policy{Mode: mode, Keys: []*signing.PublicKey{pk}}
}

// keySigner returns the signer of --key naming key's unencrypted file.
func keySigner(t *testing.T, key *signingtest.Key) signing.Signer {
	t.Helper()
	fl := SigningFlags{key: write(t, t.TempDir(), "key.pem", string(key.PKCS8PEM(t)))}
	s, err := fl.Signer(env(nil, t.TempDir()), pushedAt, http.DefaultClient)
	if err != nil {
		t.Fatal(err)
	}
	return s
}

// publisher returns a publisher to repository acme/thing of reg, signing
// with key and verifying under trusted.
func publisher(t *testing.T, reg *ociregistry.Server, key, trusted *signingtest.Key) Publisher {
	t.Helper()
	repo, err := signing.NewRepository(signing.Reference{Registry: reg.Host(), Repository: "acme/thing"}, signing.RegistryOptions{RootCAs: reg.RootCAs()})
	if err != nil {
		t.Fatal(err)
	}
	v, err := PushVerifier(policyOf(t, trusted, signing.ModeEnforce), "plugins", "trust.yaml")
	if err != nil {
		t.Fatal(err)
	}
	return Publisher{Repository: repo, Signer: keySigner(t, key), Verifier: v}
}

// thing is the artifact the publisher tests push.
func thing() Artifact {
	return Artifact{
		Type:   "application/vnd.example.thing.v1",
		Config: Blob{MediaType: signing.MediaTypeEmpty, Content: []byte(signing.EmptyConfig)},
		Layers: []Blob{
			{
				MediaType: "application/vnd.example.layer.v1", Content: []byte("layer"),
				Annotations: map[string]string{signing.AnnotationTitle: "thing.bin"},
			},
			{MediaType: "application/vnd.example.extra.v1", Content: []byte("extra")},
		},
		Signed: map[string]string{"example.com/note": "signed"},
	}
}

// TestPublish: the manifest carries the artifact type, the layers in their
// order with their titles and the push time, its signature signs the
// annotations, and the tag is written last, once the signature is there.
func TestPublish(t *testing.T) {
	reg := ociregistry.Start(t, ociregistry.Options{})
	key := signingtest.NewKey(t)
	p := publisher(t, reg, key, key)
	got, err := p.Publish(t.Context(), "v1", thing(), pushedAt)
	if err != nil {
		t.Fatal(err)
	}
	raw, _ := reg.Manifest("acme/thing", got.Manifest.String())
	var m struct {
		ArtifactType string
		Layers       []struct {
			MediaType, Digest string
			Annotations       map[string]string
		}
		Annotations map[string]string
	}
	if err := json.Unmarshal(raw, &m); err != nil || m.ArtifactType != thing().Type || len(m.Layers) != 2 ||
		m.Layers[0].Annotations[signing.AnnotationTitle] != "thing.bin" || m.Annotations[signing.AnnotationCreated] != "2026-12-18T09:00:00Z" {
		t.Errorf("manifest = %s (%v)", raw, err)
	}
	for i, l := range thing().Layers {
		if got := m.Layers[i]; got.MediaType != l.MediaType || got.Digest != revision.Sum(l.Content).String() {
			t.Errorf("layer %d = %+v, want the descriptor of %q", i, got, l.Content)
		}
		if data, err := p.Repository.FetchBlob(t.Context(), l.descriptor(), 64); err != nil || string(data) != string(l.Content) {
			t.Errorf("the blob of layer %d = %q, %v", i, data, err)
		}
	}
	refs := reg.Referrers("acme/thing", got.Manifest.String())
	if len(refs) != 1 || refs[0].Digest != got.Signature.String() || got.Signer != "key "+key.ID(t) {
		t.Errorf("Publish = %+v with referrers %+v", got, refs)
	}
	res, err := p.Verifier.VerifyReferrers(t.Context(), p.Repository, signing.Descriptor{Digest: got.Manifest})
	if err != nil || len(res.Valid) != 1 || res.Valid[0].Annotations["example.com/note"] != "signed" {
		t.Errorf("VerifyReferrers = %+v, %v; want the signed annotation", res, err)
	}
	var puts []string
	for _, r := range reg.Requests() {
		if r.Method == http.MethodPut && strings.Contains(r.Path, "/manifests/") {
			puts = append(puts, r.Path[strings.LastIndex(r.Path, "/")+1:])
		}
	}
	if want := []string{got.Manifest.String(), got.Signature.String(), "v1"}; !reflect.DeepEqual(puts, want) {
		t.Errorf("manifests were put as %q, want %q", puts, want)
	}
}

// failingSigner is a Sigstore service that cannot sign.
type failingSigner struct{}

// Sign fails.
func (failingSigner) Sign(context.Context, []byte) ([]byte, error) { return nil, signing.ErrSign }

// TestPublishUploadsNothing: a signature that cannot be made, or that the
// trust policy does not verify, leaves the registry as it was.
func TestPublishUploadsNothing(t *testing.T) {
	reg := ociregistry.Start(t, ociregistry.Options{})
	key := signingtest.NewKey(t)
	unverified := publisher(t, reg, key, signingtest.NewKey(t))
	unsigned := publisher(t, reg, key, key)
	unsigned.Signer = failingSigner{}
	for _, tc := range []struct {
		name string
		p    Publisher
		want error
	}{
		{"a signature the policy does not verify", unverified, ErrUnverified},
		{"no signature", unsigned, signing.ErrSign},
	} {
		if _, err := tc.p.Publish(t.Context(), "v1", thing(), pushedAt); !errors.Is(err, tc.want) {
			t.Errorf("%s: Publish = %v, want %v", tc.name, err, tc.want)
		}
	}
	if n := len(reg.Requests()); n != 0 {
		t.Errorf("the registry got %d requests, want none", n)
	}
}

// TestParsePushReference: a push names a repository and a tag alone.
func TestParsePushReference(t *testing.T) {
	digest := "@sha256:" + strings.Repeat("a", 64)
	ref, err := ParsePushReference("registry.example:5000/acme/thing:v1")
	if err != nil || ref.Registry != "registry.example:5000" || ref.Repository != "acme/thing" || ref.Tag != "v1" {
		t.Errorf("ParsePushReference = %+v, %v", ref, err)
	}
	for _, bad := range []string{"", "acme", "registry.example/acme/thing", "registry.example/acme/thing" + digest, "registry.example/acme/thing:v1" + digest} {
		var usage *command.UsageError
		if _, err := ParsePushReference(bad); exitCode(err) != command.ExitNoResult || !errors.As(err, &usage) || !strings.Contains(err.Error(), "REFERENCE") {
			t.Errorf("ParsePushReference(%q) = %v, want a usage error naming REFERENCE", bad, err)
		}
	}
}

// TestPushVerifier: a push checks its signature whatever the mode of the
// policy, and refuses a policy that trusts nothing.
func TestPushVerifier(t *testing.T) {
	key := signingtest.NewKey(t)
	for _, mode := range []signing.Mode{signing.ModeEnforce, signing.ModeWarn, signing.ModeOff} {
		if v, err := PushVerifier(policyOf(t, key, mode), "plugins", "trust.yaml"); err != nil || v == nil {
			t.Errorf("PushVerifier under mode %q = %v, %v; want a verifier", mode, v, err)
		}
	}
	_, err := PushVerifier(signing.Policy{}, "revisions", "")
	if exitCode(err) != command.ExitNoResult ||
		!strings.Contains(err.Error(), "name a revisions policy with --trust-policy-file or RURALZ_TRUST_POLICY_FILE") {
		t.Errorf("PushVerifier without trust = %v, want exit 2 naming the policy and its settings", err)
	}
}

// TestPolicies: each member of the trust policy file is the policy of its
// artifacts, with the file's path; no file trusts nothing.
func TestPolicies(t *testing.T) {
	dir := t.TempDir()
	key := signingtest.NewKey(t)
	write(t, dir, "pub.pem", string(key.PublicKeyPEM(t)))
	revisions := write(t, dir, "revisions.yaml", "revisions:\n  keys: [pub.pem]\n")
	plugins := write(t, dir, "plugins.yaml", "plugins:\n  keys: [pub.pem]\n")
	for _, tc := range []struct {
		name                string
		fl                  Flags
		vars                map[string]string
		path                string
		revisions, pluginOK bool
	}{
		{"none", Flags{}, nil, "", false, false},
		{"revisions", Flags{trustFile: revisions}, nil, revisions, true, false},
		{"plugins", Flags{trustFile: plugins}, map[string]string{EnvTrustPolicyFile: revisions}, plugins, false, true},
		{"the setting", Flags{}, map[string]string{EnvTrustPolicyFile: revisions}, revisions, true, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r, path, err := tc.fl.RevisionsPolicy(t.Context(), env(tc.vars, dir))
			if err != nil || path != tc.path || r.Empty() == tc.revisions {
				t.Errorf("RevisionsPolicy = %+v, %q, %v", r, path, err)
			}
			p, path, err := tc.fl.PluginsPolicy(t.Context(), env(tc.vars, dir))
			if err != nil || path != tc.path || p.Empty() == tc.pluginOK {
				t.Errorf("PluginsPolicy = %+v, %q, %v", p, path, err)
			}
		})
	}
	missing := Flags{trustFile: filepath.Join(dir, "none.yaml")}
	if _, _, err := missing.RevisionsPolicy(t.Context(), env(nil, dir)); exitCode(err) != command.ExitNoResult {
		t.Errorf("RevisionsPolicy of a missing file = %v, want exit 2", err)
	}
}

// TestSigner covers the signers of the signing flags: --key's, its
// password in COSIGN_PASSWORD, and the keyless one of --signing-config,
// each refused with exit 2 when it cannot be used, and --signing-config
// beside --key as a usage error.
func TestSigner(t *testing.T) {
	dir := t.TempDir()
	key := signingtest.NewKey(t)
	encrypted := write(t, dir, "cosign.key", string(key.CosignPEM(t, "s3cret")))
	plain := write(t, dir, "key.pem", string(key.PKCS8PEM(t)))
	broken := write(t, dir, "config.json", "{")
	public := write(t, dir, "signing.json", string(signing.PublicGoodSigningConfig()))
	for _, tc := range []struct {
		name string
		fl   SigningFlags
		vars map[string]string
		want string
	}{
		{"an unencrypted key", SigningFlags{key: plain}, nil, ""},
		{"an encrypted key", SigningFlags{key: encrypted}, map[string]string{EnvCosignPassword: "s3cret"}, ""},
		{"an encrypted key without its password", SigningFlags{key: encrypted}, nil, "COSIGN_PASSWORD"},
		{"a missing key", SigningFlags{key: filepath.Join(dir, "none.pem")}, nil, "none.pem"},
		{"keyless", SigningFlags{}, nil, ""},
		{"keyless on a signing configuration", SigningFlags{config: public}, nil, ""},
		{"a missing signing configuration", SigningFlags{config: filepath.Join(dir, "none.json")}, nil, "--signing-config"},
		{"a signing configuration that does not parse", SigningFlags{config: broken}, nil, "signing configuration"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, err := tc.fl.Signer(env(tc.vars, dir), pushedAt, http.DefaultClient)
			if tc.want == "" {
				if err != nil || s == nil {
					t.Errorf("Signer = %v, %v; want a signer", s, err)
				}
				return
			}
			if exitCode(err) != command.ExitNoResult || !strings.Contains(err.Error(), tc.want) {
				t.Errorf("Signer = %v, want exit 2 naming %q", err, tc.want)
			}
		})
	}
	both := SigningFlags{key: plain, config: public}
	var usage *command.UsageError
	if err := both.Check(); !errors.As(err, &usage) {
		t.Errorf("Check of both flags = %v, want a usage error", err)
	}
	if err := (&SigningFlags{key: plain}).Check(); err != nil {
		t.Errorf("Check of --key = %v", err)
	}
}

// TestRegistryOptions: a registry connection carries the credentials and
// the CLI's user agent and goes through the proxy variables, the online
// stage's too, unless the base names a proxy function.
func TestRegistryOptions(t *testing.T) {
	fromEnvironment := reflect.ValueOf(http.ProxyFromEnvironment).Pointer()
	creds := &signing.Credentials{}
	o := RegistryOptions(signing.RegistryOptions{}, creds)
	if o.Credentials != creds || o.UserAgent != "ruralz/"+buildinfo.Get().Version || reflect.ValueOf(o.Proxy).Pointer() != fromEnvironment {
		t.Errorf("RegistryOptions = %+v, want the credentials, the user agent and the proxy variables", o)
	}
	direct := func(*http.Request) (*url.URL, error) { return nil, nil }
	if o := RegistryOptions(signing.RegistryOptions{Proxy: direct}, nil); reflect.ValueOf(o.Proxy).Pointer() == fromEnvironment {
		t.Error("RegistryOptions replaced the base's proxy function")
	}
	fs, err := (&Flags{}).Fetchers(t.Context(), env(nil, t.TempDir()), signing.RegistryOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if p := fs.Policies.(*fetcher).opts.Proxy; p == nil || reflect.ValueOf(p).Pointer() != fromEnvironment {
		t.Error("the online stage's registry connections ignore the proxy variables")
	}
}
