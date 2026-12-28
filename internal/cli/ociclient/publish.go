// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package ociclient

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"os"
	"time"

	"github.com/ravindu-rev/ruralz/internal/cli/command"
	"github.com/ravindu-rev/ruralz/internal/config/revision"
	"github.com/ravindu-rev/ruralz/internal/signing"
)

// EnvCosignPassword holds the password of --key's encrypted key file.
const EnvCosignPassword = "COSIGN_PASSWORD"

// SigningFlags are the signing flags of a command that publishes a signed
// artifact, ruralz plugin push and ruralz bundle push --oci.
type SigningFlags struct {
	key    string
	config string
}

// Bind binds --key and --signing-config.
func (fl *SigningFlags) Bind(f *command.Flags) {
	f.String(&fl.key, "key", "PATH", "",
		"Sign with this key: cosign's encrypted key file, its password in COSIGN_PASSWORD, or an unencrypted PKCS #8 ECDSA P-256 key (default: keyless)", command.CompleteFile)
	f.String(&fl.config, "signing-config", "PATH", "",
		"The Sigstore signing configuration keyless signing uses (default: Sigstore's public-good instance)", command.CompleteFile)
}

// Check refuses --signing-config beside --key, which signs without a
// Sigstore service.
func (fl *SigningFlags) Check() error {
	if fl.key != "" && fl.config != "" {
		return command.Usagef("--signing-config configures keyless signing; --key signs with a key")
	}
	return nil
}

// Signer returns the key signer of --key, its password in COSIGN_PASSWORD,
// else the keyless signer on the services of --signing-config valid at
// now, else on those of Sigstore's public-good instance, with the ambient
// OIDC token (signing.AmbientToken), calling them through client. A key or
// configuration that cannot be used exits 2.
func (fl *SigningFlags) Signer(env Env, now time.Time, client *http.Client) (signing.Signer, error) {
	if fl.key != "" {
		pw, set := env.lookup()(EnvCosignPassword)
		s, err := signing.LoadKeySigner(fl.key, []byte(pw), set)
		if err != nil {
			return nil, command.NoResult(err)
		}
		return s, nil
	}
	data := signing.PublicGoodSigningConfig()
	if fl.config != "" {
		var err error
		if data, err = os.ReadFile(fl.config); err != nil {
			return nil, command.NoResultf("--signing-config: %w", err)
		}
	}
	svc, err := signing.ParseSigningConfig(data, now)
	if err != nil {
		return nil, command.NoResult(err)
	}
	return signing.NewKeylessSigner(svc, signing.AmbientToken(env.lookup(), client), client), nil
}

// Blob is the content of an artifact's config or layer.
type Blob struct {
	// MediaType is its media type.
	MediaType string
	// Content is its bytes.
	Content []byte
	// Annotations are the annotations of its descriptor.
	Annotations map[string]string
}

// descriptor returns the blob's descriptor.
func (b Blob) descriptor() signing.Descriptor {
	return signing.Descriptor{MediaType: b.MediaType, Digest: revision.Sum(b.Content), Size: int64(len(b.Content)), Annotations: b.Annotations}
}

// Artifact is an OCI artifact a command publishes: an image manifest of
// its type over a config and its layers.
type Artifact struct {
	// Type is the artifact type.
	Type string
	// Config is the manifest's config.
	Config Blob
	// Layers are its layers, at least one, in manifest order.
	Layers []Blob
	// Signed are the annotations its signature signs beside the manifest
	// digest, such as an OCI Revision's (signing.RevisionAnnotations).
	Signed map[string]string
}

// Published is an artifact Publish published.
type Published struct {
	// Manifest is its manifest's digest.
	Manifest revision.Digest
	// Signature is the digest of the referrer that carries its signature.
	Signature revision.Digest
	// Signer names who signed it (signing.Signature.Signer).
	Signer string
}

// ErrUnverified reports a signature that does not verify under the trust
// policy of the command: nothing was uploaded.
var ErrUnverified = errors.New("the signature does not verify under the trust policy, so nothing was uploaded")

// Publisher signs artifacts and publishes them to one repository.
type Publisher struct {
	// Repository receives the artifact.
	Repository *signing.Repository
	// Signer signs it.
	Signer signing.Signer
	// Verifier checks the signature before anything is uploaded.
	Verifier *signing.SigstoreVerifier
}

// Publish signs a, created at now, verifies the signature as a Node does
// (ErrUnverified) and then uploads the blobs, the manifest by digest, the
// signature as its referrer, and last tag, so tag never names an artifact
// whose signature a Node polling it cannot find yet. The manifest carries
// now as its creation time, which makes each push a new manifest.
func (p Publisher) Publish(ctx context.Context, tag string, a Artifact, now time.Time) (Published, error) {
	layers := make([]signing.Descriptor, len(a.Layers))
	for i, l := range a.Layers {
		layers[i] = l.descriptor()
	}
	manifest, err := signing.ArtifactManifest(a.Type, a.Config.descriptor(), layers,
		map[string]string{signing.AnnotationCreated: now.UTC().Format(time.RFC3339)})
	if err != nil {
		return Published{}, err
	}
	md := signing.Descriptor{MediaType: signing.MediaTypeImageManifest, Digest: revision.Sum(manifest), Size: int64(len(manifest)), ArtifactType: a.Type}
	statement, err := signing.SignatureStatement(md.Digest, a.Signed)
	if err != nil {
		return Published{}, err
	}
	bundle, err := p.Signer.Sign(ctx, statement)
	if err != nil {
		return Published{}, err
	}
	sig, err := p.Verifier.VerifyBundle(bundle, md.Digest)
	if err != nil {
		return Published{}, fmt.Errorf("%w: %w", ErrUnverified, err)
	}
	for _, b := range append([]Blob{a.Config}, a.Layers...) {
		if _, err := p.Repository.PushBlob(ctx, b.MediaType, b.Content); err != nil {
			return Published{}, err
		}
	}
	if _, err := p.Repository.PushManifest(ctx, md.MediaType, manifest, ""); err != nil {
		return Published{}, err
	}
	referrer, err := signing.PushSignature(ctx, p.Repository, md, bundle, now)
	if err != nil {
		return Published{}, fmt.Errorf("the artifact %s is uploaded without its signature and no tag names it: %w", md.Digest, err)
	}
	if _, err := p.Repository.PushManifest(ctx, md.MediaType, manifest, tag); err != nil {
		return Published{}, fmt.Errorf("the artifact %s is uploaded and signed, but the tag %s does not name it: %w", md.Digest, tag, err)
	}
	return Published{Manifest: md.Digest, Signature: referrer.Digest, Signer: sig.Signer}, nil
}

// ParsePushReference parses REFERENCE, what a push publishes to: a
// repository and a tag without a digest, which push prints. Any other form
// is a usage error.
func ParsePushReference(s string) (signing.Reference, error) {
	ref, err := signing.ParseReference(s)
	if err != nil {
		return signing.Reference{}, command.Usagef("REFERENCE: %v", err)
	}
	if ref.Tag == "" || !ref.Digest.IsZero() {
		return signing.Reference{}, command.Usagef("REFERENCE must name a repository and a tag, without a digest: push prints the digest")
	}
	return ref, nil
}
