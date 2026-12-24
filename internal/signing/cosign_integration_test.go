// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

//go:build integration

package signing

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"testing"

	"github.com/ravindu-rev/ruralz/internal/errcode"
	"github.com/ravindu-rev/ruralz/internal/signing/signingtest"
	"github.com/ravindu-rev/ruralz/internal/testkit/ociregistry"
)

// TestCosignInterop is the live half of the cosign interoperability check
// (docs/adr/0017-artifact-signing.md "Confirmation"; the keyless half is
// TestCosignReleaseReferrer): the pinned cosign, which make integration
// installs into bin/, signs an OCI Revision pushed to the registry
// container with a key, writing a new-format Sigstore bundle as a
// referrer through the referrers tag schema, since the container has no
// referrers API. A Node's verifier then reads the referrer with every
// connection but the registry's refused, binds the signed Environment and
// sequence, and refuses the signature under another key.
func TestCosignInterop(t *testing.T) {
	cosign, err := exec.LookPath("cosign")
	if err != nil {
		t.Skip("cosign is not installed (make integration installs the pinned release into bin/)")
	}
	c := ociregistry.StartContainer(t)
	ctx := t.Context()
	dir := t.TempDir()

	// cosign reaches the registry over TLS with the container's CA and
	// its Basic credentials, from a configuration of its own.
	ca := filepath.Join(dir, "ca.pem")
	if err := c.WriteCA(ca); err != nil {
		t.Fatal(err)
	}
	dockerDir := filepath.Join(dir, "docker")
	if err := os.MkdirAll(dockerDir, 0o700); err != nil {
		t.Fatal(err)
	}
	auth := base64.StdEncoding.EncodeToString([]byte(ociregistry.ContainerUser + ":" + ociregistry.ContainerPassword))
	cfg, err := json.Marshal(map[string]any{"auths": map[string]any{c.Host(): map[string]string{"auth": auth}}})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dockerDir, "config.json"), cfg, 0o600); err != nil {
		t.Fatal(err)
	}
	env := append(os.Environ(),
		"DOCKER_CONFIG="+dockerDir, "SSL_CERT_FILE="+ca, "HOME="+dir, "COSIGN_PASSWORD=interop", "TUF_ROOT="+filepath.Join(dir, "tuf"))
	run := func(args ...string) {
		t.Helper()
		cmd := exec.CommandContext(ctx, cosign, args...) //nolint:gosec // G204: the pinned cosign make integration installs, with the test's own arguments.
		cmd.Env, cmd.Dir = env, dir
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("cosign %v: %v\n%s", args, err, out)
		}
	}
	run("generate-key-pair", "--output-key-prefix", filepath.Join(dir, "cosign"))
	pubPEM, err := os.ReadFile(filepath.Join(dir, "cosign.pub")) //nolint:gosec // G304: the key cosign wrote into the test's directory.
	if err != nil {
		t.Fatal(err)
	}
	pub, err := ParsePublicKey(pubPEM)
	if err != nil {
		t.Fatalf("ParsePublicKey(cosign.pub) = %v", err)
	}

	// The verifier's connections reach the registry and nothing else.
	allowed := c.Host()
	deny := func(ctx context.Context, network, address string) (net.Conn, error) {
		if address != allowed {
			return nil, fmt.Errorf("egress denied to %s", address)
		}
		var d net.Dialer
		return d.DialContext(ctx, network, address)
	}
	creds := credsFor(t, c.Host(), Credential{Username: ociregistry.ContainerUser, Password: ociregistry.ContainerPassword})
	r, err := NewRepository(Reference{Registry: c.Host(), Repository: "acme/interop"}, RegistryOptions{Credentials: creds, RootCAs: c.RootCAs(), DialContext: deny})
	if err != nil {
		t.Fatal(err)
	}
	md, _ := artifact(ctx, t, r, "prod", []byte(`{"revision":"interop"}`))
	run("sign", "--yes", "--key", filepath.Join(dir, "cosign.key"),
		"--use-signing-config=false", "--tlog-upload=false",
		"-a", AnnotationEnvironment+"=prod", "-a", AnnotationSequence+"=7",
		c.Host()+"/acme/interop@"+md.Digest.String())

	v, err := NewSigstoreVerifier(Policy{Keys: []*PublicKey{pub}})
	if err != nil {
		t.Fatal(err)
	}
	res, err := v.VerifyReferrers(ctx, r, md)
	if err != nil {
		t.Fatalf("VerifyReferrers = %v (failures %v)", err, res.Failures)
	}
	if len(res.Valid) != 1 || res.Valid[0].Signer != "key "+pub.ID() {
		t.Fatalf("Valid = %+v, want one signature by key %s", res.Valid, pub.ID())
	}
	b, err := BindRevision(res.Valid, "prod", Mark{}, md.Digest)
	if err != nil {
		t.Fatalf("BindRevision = %v (annotations %v)", err, res.Valid[0].Annotations)
	}
	if b.Sequence != 7 {
		t.Errorf("Sequence = %d, want 7", b.Sequence)
	}

	// Under another key the same referrer signs nothing.
	other, err := ParsePublicKey(signingtest.NewKey(t).PublicKeyPEM(t))
	if err != nil {
		t.Fatal(err)
	}
	ov, err := NewSigstoreVerifier(Policy{Keys: []*PublicKey{other}})
	if err != nil {
		t.Fatal(err)
	}
	_, err = ov.VerifyReferrers(ctx, r, md)
	if code, _ := errcode.CodeOf(err); !errors.Is(err, ErrUnsigned) || code != CodeSignature {
		t.Fatalf("VerifyReferrers under another key = %v, want RZ-CFG-033 ErrUnsigned", err)
	}
}
