// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package signing

import (
	"crypto/sha256"
	"encoding/hex"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/ravindu-rev/ruralz/internal/config/revision"
)

// The keyless half of the cosign interoperability check
// (docs/adr/0017-artifact-signing.md "Confirmation"): cosign 3.1.3 signed
// the ruralzd 0.1.0 image index keyless in the release workflow, with the
// workflow's GitHub Actions identity, and wrote the signature as an OCI
// referrer. The referrer manifests and bundles under testdata/cosign are
// those bytes, read from ghcr.io/ravindu-rev/ruralzd, beside the
// provenance attestation the release attached the same way, and the
// public-good Sigstore trusted root. Verification reads nothing else, so
// it runs with no network.
const (
	// releaseIndex is the digest of the signed image index.
	releaseIndex = "sha256:5116993ef946fa6779b4802750960ef484cecac15cf1ed7e64afd479fb7467ed"
	// releaseIssuer and releaseSubject are the identity that signed it.
	releaseIssuer  = "https://token.actions.githubusercontent.com"
	releaseSubject = "https://github.com/ravindu-rev/ruralz/.github/workflows/release-build.yml@refs/heads/main"
)

// mustDigest parses a wire-form digest.
func mustDigest(t *testing.T, s string) revision.Digest {
	t.Helper()
	d, err := ParseDigest(s)
	if err != nil {
		t.Fatal(err)
	}
	return d
}

// cosignFixture reads testdata/cosign/name.
func cosignFixture(t *testing.T, name string) []byte {
	t.Helper()
	b, err := os.ReadFile(filepath.Join("testdata", "cosign", name)) //nolint:gosec // G304: a fixture under testdata.
	if err != nil {
		t.Fatal(err)
	}
	return b
}

// releaseVerifier returns a verifier trusting the release identity, or
// the given one, under the public-good trusted root.
func releaseVerifier(t *testing.T, ids ...Identity) *SigstoreVerifier {
	t.Helper()
	tr, err := ParseTrustedRoot(cosignFixture(t, "trusted_root.json"))
	if err != nil {
		t.Fatal(err)
	}
	if len(ids) == 0 {
		ids = []Identity{{Issuer: releaseIssuer, Subject: releaseSubject}}
	}
	v, err := NewSigstoreVerifier(Policy{Identities: ids, Root: tr})
	if err != nil {
		t.Fatal(err)
	}
	return v
}

// TestCosignReleaseReferrer checks that the referrer cosign 3.1.3 wrote is
// one a Node reads: its manifest names the index as subject and holds one
// Sigstore bundle, the bundle's bytes hash to the layer's digest, and the
// keyless bundle verifies offline, its DSSE statement of cosign's signing
// predicate type naming the index digest.
func TestCosignReleaseReferrer(t *testing.T) {
	subject := mustDigest(t, releaseIndex)
	refBytes := cosignFixture(t, "release-signature-referrer.json")
	layer, reason := bundleLayer(refBytes, Descriptor{Digest: subject})
	if reason != "" {
		t.Fatalf("bundleLayer = %q", reason)
	}
	bundle := cosignFixture(t, "release-signature-bundle.json")
	sum := sha256.Sum256(bundle)
	if got := "sha256:" + hex.EncodeToString(sum[:]); got != layer.Digest.String() {
		t.Fatalf("bundle digest %s, layer names %s", got, layer.Digest)
	}
	if layer.Size != int64(len(bundle)) {
		t.Fatalf("bundle size %d, layer names %d", len(bundle), layer.Size)
	}
	sig, err := releaseVerifier(t).VerifyBundle(bundle, subject)
	if err != nil {
		t.Fatalf("VerifyBundle = %v", err)
	}
	if want := releaseIssuer + " " + releaseSubject; sig.Signer != want {
		t.Errorf("Signer = %q, want %q", sig.Signer, want)
	}
	if len(sig.Timestamps) == 0 {
		t.Error("no verified timestamp")
	}
	if sig.Annotations == nil {
		t.Error("Annotations = nil, want the statement subject's (empty) annotations")
	}
}

// TestCosignReleaseReferrerRefusals checks what the same bytes must not
// verify as: another identity, an identity pattern that does not match
// the whole subject, another subject digest, and the provenance
// attestation, validly signed but of another predicate type, so it signs
// nothing.
func TestCosignReleaseReferrerRefusals(t *testing.T) {
	subject := mustDigest(t, releaseIndex)
	bundle := cosignFixture(t, "release-signature-bundle.json")
	tests := []struct {
		name    string
		ids     []Identity
		bundle  []byte
		subject string
		want    string
	}{
		{
			name:    "another workflow",
			ids:     []Identity{{Issuer: releaseIssuer, Subject: "https://github.com/ravindu-rev/ruralz/.github/workflows/pr.yml@refs/heads/main"}},
			bundle:  bundle,
			subject: releaseIndex,
			want:    "keyless signature",
		},
		{
			name:    "a pattern matching only part of the subject",
			ids:     []Identity{{Issuer: releaseIssuer, SubjectPattern: `https://github\.com/ravindu-rev/ruralz/`}},
			bundle:  bundle,
			subject: releaseIndex,
			want:    "keyless signature",
		},
		{
			name:    "another subject digest",
			bundle:  bundle,
			subject: "sha256:058ec6dd96ba2995e11cbabe74b9de6ff0e63b9e0d3b9648fda1b92950612b22",
			want:    "keyless signature",
		},
		{
			name:    "a provenance attestation",
			bundle:  cosignFixture(t, "release-provenance-bundle.json"),
			subject: releaseIndex,
			want:    "is not a signature's",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, err := releaseVerifier(t, tt.ids...).VerifyBundle(tt.bundle, mustDigest(t, tt.subject))
			if err == nil || !strings.Contains(err.Error(), tt.want) {
				t.Fatalf("VerifyBundle = %v, want an error containing %q", err, tt.want)
			}
		})
	}
	// The pattern form verifies once it matches the whole subject.
	ids := []Identity{{Issuer: releaseIssuer, SubjectPattern: `https://github\.com/ravindu-rev/ruralz/\.github/workflows/release-build\.yml@refs/heads/.+`}}
	if _, err := releaseVerifier(t, ids...).VerifyBundle(bundle, subject); err != nil {
		t.Fatalf("a whole-subject pattern: %v", err)
	}
	// The attestation's referrer is a referrer a verifier lists: only its
	// statement keeps it from counting.
	if _, reason := bundleLayer(cosignFixture(t, "release-provenance-referrer.json"), Descriptor{Digest: subject}); reason != "" {
		t.Fatalf("bundleLayer(provenance) = %q", reason)
	}
}
