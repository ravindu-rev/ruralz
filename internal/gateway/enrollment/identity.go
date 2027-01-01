// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package enrollment

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"time"

	"github.com/ravindu-rev/ruralz/internal/capin"
	"github.com/ravindu-rev/ruralz/internal/nodecert"
	"github.com/ravindu-rev/ruralz/internal/signed"
	"github.com/ravindu-rev/ruralz/internal/ulid"
)

// Format is the format marker of identity.json.
const Format = "ruralz.identity.v1"

// Bounds of an identity (targets).
const (
	// maxIdentityBytes bounds a read of identity.json.
	maxIdentityBytes = 8 << 20
	// maxChain bounds a certificate chain.
	maxChain = 8
	// maxRoots bounds the trust root chain.
	maxRoots = 256
	// maxFormerKeys bounds the removed online keys kept to verify older
	// Revisions; the oldest are dropped.
	maxFormerKeys = 32
	// maxRetired bounds the retirement records kept; the oldest are
	// dropped.
	maxRetired = 32
)

// Mark is the highest assignment or promotion a Node accepted: its pair
// and the digest it named.
type Mark struct {
	StoreEpoch signed.Time `json:"storeEpoch"`
	Sequence   uint64      `json:"sequence"`
	Digest     string      `json:"digest"`
}

// FormerKey is an online key an accepted anchor set removed: Revisions the
// Node accepted from it still boot, but for those accepted after
// CompromisedSince, the one of the set that removed it.
type FormerKey struct {
	signed.OnlineKey
	CompromisedSince *signed.Time `json:"compromisedSince,omitempty"`
}

// Identity is a Control-mode Node's identity and trust. It is immutable:
// every change makes a new one.
type Identity struct {
	// NodeID is the node.id Ruralz Control enrolled.
	NodeID ulid.ULID
	// Cluster and Environment are those of the EnrollResponse, which every
	// delivery must name.
	Cluster, Environment string

	key       *ecdsa.PrivateKey
	chain     [][]byte // DER, leaf first
	leaf      *x509.Certificate
	serverCA  []byte // DER of the CA anchor names, empty when the Node does not hold it
	roots     signed.RootChain
	anchorEnv signed.Envelope
	anchor    signed.AnchorSet
	keys      map[string]*ecdsa.PublicKey // the accepted set's online keys
	former    []FormerKey
	retired   []Retirement
	assigned  *Mark
	promoted  *Mark
	// credential is the SHA-256 of the credential that bought the identity.
	credential [sha256.Size]byte
}

// Retirement is a retirement record: the deployment it names is refused.
type Retirement struct {
	// Signed is the record as it arrived, which Hello presents.
	Signed signed.Envelope
	// Record is its content.
	Record signed.RetirementRecord
}

// file is the JSON of identity.json. Readers ignore unknown members.
type file struct {
	Format            string            `json:"format"`
	NodeID            string            `json:"nodeId"`
	Cluster           string            `json:"cluster"`
	Environment       string            `json:"environment"`
	PrivateKey        []byte            `json:"privateKey"`
	CertificateChain  [][]byte          `json:"certificateChain"`
	ServerCA          []byte            `json:"serverCa,omitempty"`
	Roots             []signed.Root     `json:"roots"`
	AnchorSet         signed.Envelope   `json:"anchorSet"`
	FormerKeys        []FormerKey       `json:"formerKeys,omitempty"`
	RetirementRecords []signed.Envelope `json:"retirementRecords,omitempty"`
	Assignment        *Mark             `json:"assignment,omitempty"`
	Promotion         *Mark             `json:"promotion,omitempty"`
	CredentialHash    []byte            `json:"credentialHash,omitempty"`
}

// ErrInvalid reports an identity.json that holds no usable identity.
var ErrInvalid = errors.New("enrollment: invalid identity file")

// encode returns identity.json.
func (i *Identity) encode() ([]byte, error) {
	key, err := x509.MarshalPKCS8PrivateKey(i.key)
	if err != nil {
		return nil, fmt.Errorf("enrollment: encode the private key: %w", err)
	}
	f := file{
		Format: Format, NodeID: i.NodeID.String(), Cluster: i.Cluster, Environment: i.Environment,
		PrivateKey: key, CertificateChain: i.chain, ServerCA: i.serverCA, Roots: i.roots.Roots, AnchorSet: i.anchorEnv,
		FormerKeys: i.former, Assignment: i.assigned, Promotion: i.promoted, CredentialHash: i.credential[:],
	}
	for _, r := range i.retired {
		f.RetirementRecords = append(f.RetirementRecords, r.Signed)
	}
	b, err := json.Marshal(f) //nolint:gosec // G117: the identity file is where the Node keeps its key.
	if err != nil {
		return nil, fmt.Errorf("enrollment: encode the identity: %w", err)
	}
	return append(b, '\n'), nil
}

// decode reads identity.json. Everything it holds is verified again: the
// certificate names the Node, Cluster and key, and the anchor set and the
// retirement records verify against the root of the chain that signed
// them, so a damaged file counts as no identity. That root need not be the
// newest: a retirement record may bring a root whose anchor set the Node
// refuses.
func decode(b []byte) (*Identity, error) {
	var f file
	if err := json.Unmarshal(b, &f); err != nil {
		return nil, fmt.Errorf("%w: it is not JSON", ErrInvalid)
	}
	if f.Format != Format {
		return nil, fmt.Errorf("%w: its format is %q, not %s", ErrInvalid, f.Format, Format)
	}
	id, err := ulid.Parse(f.NodeID)
	if err != nil {
		return nil, fmt.Errorf("%w: nodeId: %w", ErrInvalid, err)
	}
	parsed, err := x509.ParsePKCS8PrivateKey(f.PrivateKey)
	if err != nil {
		return nil, fmt.Errorf("%w: its private key does not parse", ErrInvalid)
	}
	key, ok := parsed.(*ecdsa.PrivateKey)
	if !ok || key.Curve != elliptic.P256() {
		return nil, fmt.Errorf("%w: its private key is not an ECDSA P-256 key", ErrInvalid)
	}
	i := &Identity{
		NodeID: id, Cluster: f.Cluster, Environment: f.Environment, key: key, chain: f.CertificateChain, serverCA: f.ServerCA,
		former: f.FormerKeys, assigned: f.Assignment, promoted: f.Promotion,
	}
	copy(i.credential[:], f.CredentialHash)
	if i.leaf, err = checkChain(f.CertificateChain, key, nodecert.Identity{Cluster: f.Cluster, NodeID: id.String()}); err != nil {
		return nil, fmt.Errorf("%w: %w", ErrInvalid, err)
	}
	if f.Environment == "" {
		return nil, fmt.Errorf("%w: it names no Environment", ErrInvalid)
	}
	i.roots = signed.RootChain{Roots: f.Roots}
	signer, err := chainTo(i.roots, f.AnchorSet.KeyID)
	if err != nil {
		return nil, fmt.Errorf("%w: its anchor set: %w", ErrInvalid, err)
	}
	if i.anchor, err = signer.OpenAnchorSet(f.AnchorSet); err != nil {
		return nil, fmt.Errorf("%w: its anchor set: %w", ErrInvalid, err)
	}
	i.anchorEnv = f.AnchorSet
	if i.keys, err = i.anchor.Keys(); err != nil {
		return nil, fmt.Errorf("%w: its anchor set: %w", ErrInvalid, err)
	}
	if len(f.ServerCA) > 0 && capin.Fingerprint(f.ServerCA) != i.anchor.ServerCAFingerprint {
		return nil, fmt.Errorf("%w: its server CA is not the one its anchor set names", ErrInvalid)
	}
	for _, m := range []*Mark{f.Assignment, f.Promotion} {
		if m != nil && (m.StoreEpoch.IsZero() || m.Sequence == 0 || !signed.IsDigest(m.Digest)) {
			return nil, fmt.Errorf("%w: an accepted sequence is incomplete", ErrInvalid)
		}
	}
	for _, k := range f.FormerKeys {
		if _, err := k.Key(); err != nil {
			return nil, fmt.Errorf("%w: a removed key: %w", ErrInvalid, err)
		}
	}
	for _, env := range f.RetirementRecords {
		r, err := openRetirement(i.roots, env)
		if err != nil {
			return nil, fmt.Errorf("%w: a retirement record: %w", ErrInvalid, err)
		}
		i.retired = append(i.retired, Retirement{Signed: env, Record: r})
	}
	return i, nil
}

// checkChain checks a Node certificate chain, leaf first: the leaf names
// want and holds key's public half.
func checkChain(chain [][]byte, key *ecdsa.PrivateKey, want nodecert.Identity) (*x509.Certificate, error) {
	if len(chain) == 0 || len(chain) > maxChain {
		return nil, fmt.Errorf("a certificate chain of %d certificates", len(chain))
	}
	var leaf *x509.Certificate
	for n, der := range chain {
		c, err := x509.ParseCertificate(der)
		if err != nil {
			return nil, fmt.Errorf("certificate %d of the chain: %w", n, err)
		}
		if n == 0 {
			leaf = c
		}
	}
	if pub, ok := leaf.PublicKey.(*ecdsa.PublicKey); !ok || !pub.Equal(&key.PublicKey) {
		return nil, errors.New("the certificate is for another key")
	}
	got, err := nodecert.Of(leaf)
	if err != nil {
		return nil, err
	}
	if got != want {
		return nil, fmt.Errorf("the certificate names %s, not %s", got.URI(), want.URI())
	}
	return leaf, nil
}

// rootAt returns the position in roots of the root a signed object names,
// -1 when the chain does not hold it.
func rootAt(roots signed.RootChain, keyID string) int {
	return slices.IndexFunc(roots.Roots, func(r signed.Root) bool { return r.KeyID == keyID })
}

// chainTo returns the chain up to the root a signed object names: the
// newest root of the time it was signed.
func chainTo(roots signed.RootChain, keyID string) (signed.RootChain, error) {
	n := rootAt(roots, keyID)
	if n < 0 {
		return signed.RootChain{}, fmt.Errorf("%w: root %s is not in the chain", signed.ErrSignature, keyID)
	}
	return signed.RootChain{Roots: roots.Roots[:n+1]}, nil
}

// openRetirement verifies a retirement record against the root of the
// chain that signed it.
func openRetirement(roots signed.RootChain, env signed.Envelope) (signed.RetirementRecord, error) {
	signer, err := chainTo(roots, env.KeyID)
	if err != nil {
		return signed.RetirementRecord{}, err
	}
	return signer.OpenRetirementRecord(env)
}

// clone returns a copy to change; the slices and maps it holds are never
// changed in place.
func (i *Identity) clone() *Identity {
	c := *i
	return &c
}

// Certificate returns the Node's client certificate.
func (i *Identity) Certificate() *tls.Certificate {
	return &tls.Certificate{Certificate: i.chain, PrivateKey: i.key, Leaf: i.leaf}
}

// Expired reports whether the client certificate is expired at now: the
// Node then enrolls again, and still boots its Last-Known-Good.
func (i *Identity) Expired(now time.Time) bool { return !now.Before(i.leaf.NotAfter) }

// Expires returns when the client certificate expires.
func (i *Identity) Expires() time.Time { return i.leaf.NotAfter }

// RenewalAt returns when the client certificate is renewed: at two thirds
// of its lifetime (target).
func (i *Identity) RenewalAt() time.Time {
	return i.leaf.NotBefore.Add(i.leaf.NotAfter.Sub(i.leaf.NotBefore) / 3 * 2)
}

// ServerCA returns the fingerprint of the 8091 server CA a dial trusts:
// the accepted anchor set's alone, so a set naming another CA ends the
// trust in the one before it at once, as after the theft of its key.
func (i *Identity) ServerCA() string { return i.anchor.ServerCAFingerprint }

// AnchorSet returns the accepted anchor set.
func (i *Identity) AnchorSet() signed.AnchorSet { return i.anchor }

// AnchorSetVersion returns the accepted anchor set's version as Unix
// nanoseconds.
func (i *Identity) AnchorSetVersion() uint64 {
	n, _ := i.anchor.Version.Nanos() // decode and accept validated it
	return n
}

// Keys returns the online keys of the accepted anchor set by ID.
func (i *Identity) Keys() map[string]*ecdsa.PublicKey { return i.keys }

// Assigned returns the highest assignment accepted, nil before one.
func (i *Identity) Assigned() *Mark { return i.assigned }

// Promoted returns the highest promotion accepted, nil before one.
func (i *Identity) Promoted() *Mark { return i.promoted }

// Retired returns the retirement records the Node holds, oldest first.
func (i *Identity) Retired() []Retirement { return slices.Clone(i.retired) }

// Refuses reports whether a retirement record names the deployment of an
// 8091 server CA at a storeEpoch.
func (i *Identity) Refuses(storeEpoch signed.Time, serverCA string) bool {
	return slices.ContainsFunc(i.retired, func(r Retirement) bool {
		return r.Record.RetiredStoreEpoch.Equal(storeEpoch.Time) && r.Record.ServerCAFingerprint == serverCA
	})
}

// SignRevocationAck signs a Node's answer to a RevocationUpdate with the
// enrollment key: the update's nonce and the sequence of its high-water
// mark. The answer goes with the key of the certificate its stream
// presented, which is the one Ruralz Control knows the stream by, also once
// the certificate was renewed on it.
func (i *Identity) SignRevocationAck(ctx context.Context, nonce []byte, sequence uint64) (signed.Envelope, error) {
	ack := signed.RevocationAck{Nonce: nonce, Sequence: sequence}
	if err := ack.Validate(); err != nil {
		return signed.Envelope{}, fmt.Errorf("enrollment: %w", err)
	}
	env, err := signed.Sign(ctx, signed.KeySigner{Key: i.key}, ack)
	if err != nil {
		return signed.Envelope{}, fmt.Errorf("enrollment: %w", err)
	}
	return env, nil
}

// SignRenewal signs the certificate request, DER, that a Node makes at a time
// for its next certificate, with the enrollment key: the request proves the
// next key alone. It goes with the key of the certificate its stream
// presented, as an answer to a RevocationUpdate does.
func (i *Identity) SignRenewal(ctx context.Context, csr []byte, at time.Time) (signed.Envelope, error) {
	env, err := signed.Sign(ctx, signed.KeySigner{Key: i.key}, signed.RenewalProofOf(csr, at))
	if err != nil {
		return signed.Envelope{}, fmt.Errorf("enrollment: %w", err)
	}
	return env, nil
}
