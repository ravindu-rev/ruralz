// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package signing

import (
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"maps"

	"github.com/sigstore/sigstore-go/pkg/bundle"
	"github.com/sigstore/sigstore-go/pkg/fulcio/certificate"
)

// BundleInfo is who a Sigstore bundle says signed, read without verifying
// it, as ruralz plugin inspect shows each signature beside whether it
// verifies.
type BundleInfo struct {
	// Keyless reports a certificate-based signature; else it is by key.
	Keyless bool
	// Issuer and Subject are a keyless signature's OIDC issuer and
	// certificate identity.
	Issuer, Subject string
	// Key is a key-based signature's key ID, sha256:<64 hex> of its DER
	// public key, as PublicKey.ID names it; empty when the bundle gives no
	// hint.
	Key string
}

// DescribeBundle reads data, a Sigstore bundle's JSON, and returns who it
// says signed. Nothing is verified; VerifyBundle decides whether to trust
// it.
func DescribeBundle(data []byte) (BundleInfo, error) {
	var b bundle.Bundle
	if err := b.UnmarshalJSON(data); err != nil {
		return BundleInfo{}, fmt.Errorf("not a Sigstore bundle: %w", err)
	}
	vc, err := b.VerificationContent()
	if err != nil {
		return BundleInfo{}, fmt.Errorf("bundle verification material: %w", err)
	}
	if cert := vc.Certificate(); cert != nil {
		s, err := certificate.SummarizeCertificate(cert)
		if err != nil {
			return BundleInfo{}, fmt.Errorf("bundle certificate: %w", err)
		}
		return BundleInfo{Keyless: true, Issuer: s.Issuer, Subject: s.SubjectAlternativeName}, nil
	}
	if pk := vc.PublicKey(); pk != nil {
		info := BundleInfo{}
		if raw, err := base64.StdEncoding.DecodeString(pk.Hint()); err == nil && len(raw) == 32 {
			info.Key = digestPrefix + hex.EncodeToString(raw)
		}
		return info, nil
	}
	return BundleInfo{}, errors.New("the bundle holds neither a certificate nor a public key")
}

// ArtifactManifest returns the OCI image manifest of an artifact of
// artifactType: config and the layers, in order, with annotations. Its
// digest names the artifact, which a signature statement signs.
func ArtifactManifest(artifactType string, config Descriptor, layers []Descriptor, annotations map[string]string) ([]byte, error) {
	m := referrerManifest{
		SchemaVersion: 2, MediaType: MediaTypeImageManifest, ArtifactType: artifactType,
		Config: jsonDescriptor(config), Annotations: maps.Clone(annotations),
	}
	for _, l := range layers {
		m.Layers = append(m.Layers, jsonDescriptor(l))
	}
	b, err := json.Marshal(m)
	if err != nil {
		return nil, fmt.Errorf("signing: encode the artifact manifest: %w", err)
	}
	return b, nil
}
