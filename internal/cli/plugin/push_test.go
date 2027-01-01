// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package plugin

import (
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/ravindu-rev/ruralz/internal/cli/command"
	"github.com/ravindu-rev/ruralz/internal/config/hub"
	"github.com/ravindu-rev/ruralz/internal/config/revision"
	"github.com/ravindu-rev/ruralz/internal/signing"
	"github.com/ravindu-rev/ruralz/internal/signing/signingtest"
	"github.com/ravindu-rev/ruralz/internal/testkit/ociregistry"
)

// signingKey is a P-256 key written as the forms push and trust policies
// read: an unencrypted PKCS #8 key file, cosign's encrypted key file, and
// a trust policy trusting its public key.
type signingKey struct {
	keyFile, encryptedFile, trustFile, id string
}

// newSigningKey writes the key's files.
func newSigningKey(t *testing.T) signingKey {
	t.Helper()
	key := signingtest.NewKey(t)
	dir := t.TempDir()
	k := signingKey{keyFile: filepath.Join(dir, "key.pem"), encryptedFile: filepath.Join(dir, "cosign.key"), trustFile: filepath.Join(dir, "trust.yaml"), id: key.ID(t)}
	for path, b := range map[string][]byte{
		k.keyFile:                     key.PKCS8PEM(t),
		k.encryptedFile:               key.CosignPEM(t, "s3cret"),
		filepath.Join(dir, "pub.pem"): key.PublicKeyPEM(t),
		k.trustFile:                   []byte("plugins:\n  keys: [pub.pem]\n"),
	} {
		if err := os.WriteFile(path, b, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	return k
}

// puts counts the registry's PUT requests.
func puts(reg *ociregistry.Server) int {
	n := 0
	for _, r := range reg.Requests() {
		if r.Method == http.MethodPut {
			n++
		}
	}
	return n
}

// TestPushAndInspect publishes a signed Plugin artifact and reads it back,
// by tag and by digest, its signature verifying under the policy trusting
// the key and not under another.
func TestPushAndInspect(t *testing.T) {
	reg := ociregistry.Start(t, ociregistry.Options{})
	o := Options{Compile: compileTo(headerGuest()), Registry: signing.RegistryOptions{RootCAs: reg.RootCAs()}}
	dir := writeProject(t, project("[onRequestHeaders]", "[request.headers.write, log.write]")+"configSchema:\n  type: object\n", nil)
	if err := os.WriteFile(filepath.Join(dir, "Cargo.lock"), []byte("version = 4\n\n[[package]]\nname = \"ruralz-pdk\"\nversion = \"1.0.0\"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	k := newSigningKey(t)
	ref := reg.Host() + "/acme/demo:1.0.0"
	r := execute(t, o, nil, "plugin", "push", ref, dir, "--key", k.keyFile, "--trust-policy-file", k.trustFile)
	if r.code != command.ExitOK || !strings.HasPrefix(r.stdout, ref+"@sha256:") {
		t.Fatalf("push = %d %q %q", r.code, r.stdout, r.stderr)
	}
	pinned := strings.TrimSpace(r.stdout)
	digest := pinned[strings.LastIndex(pinned, "@")+1:]
	if _, ok := reg.Manifest("acme/demo", digest); !ok {
		t.Fatalf("the registry holds no manifest %s", digest)
	}
	if refs := reg.Referrers("acme/demo", digest); len(refs) != 1 {
		t.Fatalf("the manifest has %d signature referrers, want 1", len(refs))
	}

	for _, target := range []string{ref, reg.Host() + "/acme/demo@" + digest} {
		r := execute(t, o, nil, "plugin", "inspect", target, "--trust-policy-file", k.trustFile)
		if r.code != command.ExitOK || r.stderr != "" {
			t.Fatalf("inspect %s = %d %q", target, r.code, r.stderr)
		}
		for _, want := range []string{
			"reference     " + reg.Host() + "/acme/demo@" + digest + "\n", "abi           ruralz.plugin.v1\n",
			"phases        onRequestHeaders\n", "capabilities  request.headers.write, log.write\n", "pdkVersion    1.0.0\n",
			"configSchema  {\"type\":\"object\"}\n", "signatures    1\n", "\n  key      sha256:", "  " + k.id + "  verified\n",
		} {
			if !strings.Contains(r.stdout, want) {
				t.Errorf("inspect %s lacks %q:\n%s", target, want, r.stdout)
			}
		}
	}
	r = execute(t, o, nil, "plugin", "inspect", ref, "--trust-policy-file", newSigningKey(t).trustFile, "--output", "json")
	var got struct {
		Digest     string
		Signatures []signatureInfo
	}
	if err := json.Unmarshal([]byte(r.stdout), &got); err != nil || got.Digest != digest || len(got.Signatures) != 1 ||
		got.Signatures[0].Key != k.id || got.Signatures[0].Verified || got.Signatures[0].Error == "" {
		t.Errorf("inspect under another key's policy = %q (%v)", r.stdout, err)
	}

	t.Run("a signature the trust policy does not verify uploads nothing", func(t *testing.T) {
		before := puts(reg)
		r := execute(t, o, nil, "plugin", "push", reg.Host()+"/acme/demo:1.0.1", dir, "--key", k.keyFile, "--trust-policy-file", newSigningKey(t).trustFile)
		if r.code != command.ExitNegative || !strings.Contains(r.stderr, "does not verify") || puts(reg) != before {
			t.Errorf("push = %d %q with %d uploads, want 1 and none", r.code, r.stderr, puts(reg)-before)
		}
	})
	t.Run("cosign's encrypted key file", func(t *testing.T) {
		args := []string{"plugin", "push", reg.Host() + "/acme/demo:1.0.2", dir, "--key", k.encryptedFile, "--trust-policy-file", k.trustFile}
		if r := execute(t, o, nil, args...); r.code != command.ExitNoResult || !strings.Contains(r.stderr, "COSIGN_PASSWORD") {
			t.Errorf("push without COSIGN_PASSWORD = %d %q, want 2", r.code, r.stderr)
		}
		if r := execute(t, o, []string{"COSIGN_PASSWORD=s3cret"}, args...); r.code != command.ExitOK {
			t.Errorf("push with COSIGN_PASSWORD = %d %q", r.code, r.stderr)
		}
	})
	for _, tc := range []struct {
		name string
		args []string
		env  []string
		want string
	}{
		{name: "no trust policy", args: []string{reg.Host() + "/acme/demo:2", dir, "--key", k.keyFile}, want: "no trust policy can verify"},
		{name: "a digest in REFERENCE", args: []string{ref + "@" + digest, dir, "--key", k.keyFile, "--trust-policy-file", k.trustFile}, want: "without a digest"},
		{name: "a key and a signing configuration", args: []string{ref, dir, "--key", k.keyFile, "--signing-config", "x.json", "--trust-policy-file", k.trustFile}, want: "--signing-config"},
		{name: "keyless without an OIDC token", args: []string{reg.Host() + "/acme/demo:3", dir, "--trust-policy-file", k.trustFile}, want: "no OIDC token"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if r := execute(t, o, tc.env, append([]string{"plugin", "push"}, tc.args...)...); r.code != command.ExitNoResult || !strings.Contains(r.stderr, tc.want) {
				t.Errorf("push = %d %q, want 2 naming %q", r.code, r.stderr, tc.want)
			}
		})
	}
}

// TestInspectPrintsArtifactTextPrintable: text an artifact chose, an
// escape sequence and a carriage return in its ArtifactConfig, prints as
// U+FFFD in the text form and its warnings, so it cannot rewrite the
// terminal's lines; --output json carries it as read.
func TestInspectPrintsArtifactTextPrintable(t *testing.T) {
	reg := ociregistry.Start(t, ociregistry.Options{})
	ref := pushArtifact(t, reg, headerGuest(), `{"abi":"ruralz.plugin.v1\u001b[2K","phases":["onRequestHeaders\r\u001b[1A"],"capabilities":["request.headers.write","log.write"],"pdkVersion":"1.0.0\r  verified"}`)
	o := Options{Registry: signing.RegistryOptions{RootCAs: reg.RootCAs()}}
	r := execute(t, o, nil, "plugin", "inspect", ref, "--trust-policy-file", newSigningKey(t).trustFile)
	if r.code != command.ExitOK {
		t.Fatalf("inspect = %d %q", r.code, r.stderr)
	}
	if strings.ContainsAny(r.stdout+r.stderr, "\x1b\r") {
		t.Errorf("inspect printed a control character:\n%q\n%q", r.stdout, r.stderr)
	}
	for _, want := range []string{"abi           ruralz.plugin.v1\ufffd[2K\n", "pdkVersion    1.0.0\ufffd  verified\n"} {
		if !strings.Contains(r.stdout, want) {
			t.Errorf("inspect lacks %q:\n%s", want, r.stdout)
		}
	}
	if !strings.Contains(r.stderr, "the ArtifactConfig lists the Phases [onRequestHeaders\ufffd\ufffd[1A]") {
		t.Errorf("the Phases warning = %q", r.stderr)
	}
	r = execute(t, o, nil, "plugin", "inspect", ref, "--trust-policy-file", newSigningKey(t).trustFile, "--output", "json")
	var got struct{ ABI, PDKVersion string }
	if err := json.Unmarshal([]byte(r.stdout), &got); err != nil || got.ABI != "ruralz.plugin.v1\x1b[2K" || got.PDKVersion != "1.0.0\r  verified" {
		t.Errorf("inspect --output json = %q (%v)", r.stdout, err)
	}
}

// pushArtifact uploads module as a Plugin artifact with the ArtifactConfig cfg, whoever
// has made it, and returns its reference, acme/evil:1.
func pushArtifact(t *testing.T, reg *ociregistry.Server, module []byte, cfg string) string {
	t.Helper()
	repo, err := signing.NewRepository(signing.Reference{Registry: reg.Host(), Repository: "acme/evil"}, signing.RegistryOptions{RootCAs: reg.RootCAs()})
	if err != nil {
		t.Fatal(err)
	}
	cfgDesc := signing.Descriptor{MediaType: hub.MediaTypePluginConfig, Digest: revision.Sum([]byte(cfg)), Size: int64(len(cfg))}
	layerDesc := signing.Descriptor{MediaType: hub.MediaTypeWasm, Digest: revision.Sum(module), Size: int64(len(module)), Annotations: map[string]string{signing.AnnotationTitle: "evil.wasm"}}
	manifest, err := signing.ArtifactManifest(hub.ArtifactTypePlugin, cfgDesc, []signing.Descriptor{layerDesc}, nil)
	if err != nil {
		t.Fatal(err)
	}
	for _, blob := range []struct {
		mediaType string
		b         []byte
	}{{hub.MediaTypePluginConfig, []byte(cfg)}, {hub.MediaTypeWasm, module}} {
		if _, err := repo.PushBlob(t.Context(), blob.mediaType, blob.b); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := repo.PushManifest(t.Context(), signing.MediaTypeImageManifest, manifest, "1"); err != nil {
		t.Fatal(err)
	}
	return reg.Host() + "/acme/evil:1"
}
