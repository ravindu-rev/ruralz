// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

// Package mockcontrol is a scripted Ruralz Control for tests of a
// Control-mode Node
// (docs/architecture/04-control-plane-and-gitops.md "Control Stream"). An
// Authority holds the keys and certificates of one deployment and signs as
// its leader and its offline trust root do. A Server serves the Control
// Stream of an Authority on loopback TLS through
// controlstream.NewHandler; the test accepts each stream a Node opens and
// decides every message on it. Methods that take a testing.TB run on the
// test's goroutine.
package mockcontrol

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/json"
	"errors"
	"fmt"
	"math/big"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/ravindu-rev/ruralz/internal/capin"
	"github.com/ravindu-rev/ruralz/internal/clock"
	"github.com/ravindu-rev/ruralz/internal/config/revision"
	"github.com/ravindu-rev/ruralz/internal/controlstream"
	"github.com/ravindu-rev/ruralz/internal/enrolltoken"
	"github.com/ravindu-rev/ruralz/internal/errcode"
	controlv1 "github.com/ravindu-rev/ruralz/internal/gen/proto/ruralz/control/v1"
	"github.com/ravindu-rev/ruralz/internal/nodecert"
	"github.com/ravindu-rev/ruralz/internal/signed"
	"github.com/ravindu-rev/ruralz/internal/ulid"
)

// TokenLife is the lifetime of an Enrollment token
// (docs/architecture/04-control-plane-and-gitops.md "Enrollment and mTLS").
const TokenLife = time.Hour

// NodeCertificateLife is the lifetime of a Node certificate unless a test
// sets another (docs/architecture/04-control-plane-and-gitops.md
// "Certificates and replica join").
const NodeCertificateLife = 30 * 24 * time.Hour

// caLife is how long the CAs are valid on both sides of now.
const caLife = 10 * 365 * 24 * time.Hour

// CA is a certificate authority of a deployment.
type CA struct {
	Certificate *x509.Certificate
	Key         *ecdsa.PrivateKey
}

// Fingerprint returns the CA's fingerprint, as a pin names it.
func (c *CA) Fingerprint() string { return capin.Fingerprint(c.Certificate.Raw) }

// Authority holds the keys and certificates of one deployment. It is safe
// for concurrent use, but for its exported fields, which a test sets
// before a Node dials.
type Authority struct {
	// Cluster and Environment are what an Enrollment answers.
	Cluster, Environment string
	// CertificateLife is the lifetime of the Node certificates it issues.
	CertificateLife time.Duration

	clk clock.Clock

	mu       sync.Mutex
	roots    []*ecdsa.PrivateKey
	links    []signed.Envelope
	signer   *ecdsa.PrivateKey
	set      signed.AnchorSet
	anchor   signed.Envelope
	records  []signed.Envelope
	nodeCA   *CA
	serverCA *CA
	assigned uint64
	promoted uint64
	last     time.Time
	tokens   map[string]*redemption // minted tokens; nil while unspent
	serial   int64
}

// NewAuthority returns a deployment for one Cluster and Environment, with a
// trust root, an online key, both CAs and an anchor set that opens its
// storeEpoch.
func NewAuthority(tb testing.TB, clk clock.Clock, cluster, environment string) *Authority {
	tb.Helper()
	a := &Authority{Cluster: cluster, Environment: environment, CertificateLife: NodeCertificateLife, clk: clk, tokens: map[string]*redemption{}}
	a.roots = []*ecdsa.PrivateKey{NewKey(tb)}
	a.signer = NewKey(tb)
	a.nodeCA = a.NewCA(tb, "Node CA")
	a.serverCA = a.NewCA(tb, "server CA")
	online, err := signed.NewOnlineKey(&a.signer.PublicKey)
	check(tb, err)
	version := a.stamp()
	a.set = signed.AnchorSet{Version: version, StoreEpoch: version, OnlineKeys: []signed.OnlineKey{online}, ServerCAFingerprint: a.serverCA.Fingerprint()}
	a.anchor = a.RootSign(tb, a.set)
	return a
}

// check fails the test on err.
func check(tb testing.TB, err error) {
	tb.Helper()
	if err != nil {
		tb.Fatal(err)
	}
}

// NewKey returns an ECDSA P-256 key.
func NewKey(tb testing.TB) *ecdsa.PrivateKey {
	tb.Helper()
	k, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	check(tb, err)
	return k
}

// KeyID returns the ID of a key.
func KeyID(tb testing.TB, k *ecdsa.PrivateKey) string {
	tb.Helper()
	id, err := signed.KeyID(&k.PublicKey)
	check(tb, err)
	return id
}

// Fingerprint returns the fingerprint a token pins a trust root by.
func Fingerprint(tb testing.TB, k *ecdsa.PrivateKey) string {
	tb.Helper()
	der, err := signed.PublicKeyDER(&k.PublicKey)
	check(tb, err)
	return capin.Fingerprint(der)
}

// Sign signs content with key.
func Sign(tb testing.TB, key *ecdsa.PrivateKey, content any) signed.Envelope {
	tb.Helper()
	env, err := signed.Sign(tb.Context(), signed.KeySigner{Key: key}, content)
	check(tb, err)
	return env
}

// SignPayload returns the signed object of key over payload as it is, valid
// content or not: a test of what a receiver does behind the signature
// check.
func SignPayload(tb testing.TB, key *ecdsa.PrivateKey, payload []byte) signed.Envelope {
	tb.Helper()
	digest := sha256.Sum256(payload)
	sig, err := ecdsa.SignASN1(rand.Reader, key, digest[:])
	check(tb, err)
	return signed.Envelope{Payload: payload, KeyID: KeyID(tb, key), Signature: sig}
}

// NewCA returns a CA named name.
func (a *Authority) NewCA(tb testing.TB, name string) *CA {
	tb.Helper()
	key := NewKey(tb)
	now := a.clk.Now()
	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: name}, IsCA: true, BasicConstraintsValid: true,
		NotBefore: now.Add(-caLife), NotAfter: now.Add(caLife), KeyUsage: x509.KeyUsageCertSign | x509.KeyUsageCRLSign,
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	check(tb, err)
	cert, err := x509.ParseCertificate(der)
	check(tb, err)
	return &CA{Certificate: cert, Key: key}
}

// Issue returns the chain, leaf first, of a certificate c signs.
func (a *Authority) Issue(c *CA, pub *ecdsa.PublicKey, usage x509.ExtKeyUsage, life time.Duration, uris ...*url.URL) ([][]byte, error) {
	a.mu.Lock()
	a.serial++
	serial := a.serial + 1
	a.mu.Unlock()
	now := a.clk.Now()
	der, err := x509.CreateCertificate(rand.Reader, &x509.Certificate{
		SerialNumber: big.NewInt(serial), NotBefore: now, NotAfter: now.Add(life),
		KeyUsage: x509.KeyUsageDigitalSignature, ExtKeyUsage: []x509.ExtKeyUsage{usage}, URIs: uris,
	}, c.Certificate, pub, c.Key)
	if err != nil {
		return nil, err
	}
	return [][]byte{der, c.Certificate.Raw}, nil
}

// stamp returns a time after every one before it: anchor set versions are
// ordered.
func (a *Authority) stamp() signed.Time {
	a.mu.Lock()
	defer a.mu.Unlock()
	now := a.clk.Now().UTC()
	if !now.After(a.last) {
		now = a.last.Add(time.Millisecond)
	}
	a.last = now
	return signed.Time{Time: now}
}

// Root returns trust root n, the pinned one at 0; a negative n counts from
// the newest, -1.
func (a *Authority) Root(n int) *ecdsa.PrivateKey {
	a.mu.Lock()
	defer a.mu.Unlock()
	if n < 0 {
		n += len(a.roots)
	}
	return a.roots[n]
}

// RootSign signs content with the newest trust root.
func (a *Authority) RootSign(tb testing.TB, content any) signed.Envelope {
	tb.Helper()
	return Sign(tb, a.Root(-1), content)
}

// RotateRoot adds a root link to a new trust root. Publish an anchor set
// after it: sets verify against the newest root.
func (a *Authority) RotateRoot(tb testing.TB) signed.Envelope {
	tb.Helper()
	next := NewKey(tb)
	der, err := signed.PublicKeyDER(&next.PublicKey)
	check(tb, err)
	link := a.RootSign(tb, signed.RootLink{Version: a.stamp(), PreviousKeyID: KeyID(tb, a.Root(-1)), RootKey: der})
	a.mu.Lock()
	defer a.mu.Unlock()
	a.roots, a.links = append(a.roots, next), append(a.links, link)
	return link
}

// DropLinks forgets the n oldest roots and the links from them: the
// retained chain then starts later.
func (a *Authority) DropLinks(n int) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.roots, a.links = slices.Clone(a.roots[n:]), slices.Clone(a.links[n:])
}

// Links returns the retained root links.
func (a *Authority) Links() []signed.Envelope {
	a.mu.Lock()
	defer a.mu.Unlock()
	return slices.Clone(a.links)
}

// AnchorSet returns the newest anchor set and its signed form.
func (a *Authority) AnchorSet() (signed.AnchorSet, signed.Envelope) {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.set, a.anchor
}

// Publish makes the next anchor set from the newest: at a higher version,
// changed by edit, signed by the newest root.
func (a *Authority) Publish(tb testing.TB, edit func(set *signed.AnchorSet)) signed.Envelope {
	tb.Helper()
	set, _ := a.AnchorSet()
	set.Version = a.stamp()
	set.OnlineKeys = slices.Clone(set.OnlineKeys)
	set.CompromisedSince = nil
	if edit != nil {
		edit(&set)
	}
	env := a.RootSign(tb, set)
	a.mu.Lock()
	defer a.mu.Unlock()
	if set.OpensEpoch() {
		a.assigned, a.promoted = 0, 0
	}
	a.set, a.anchor = set, env
	return env
}

// AddKey publishes a set that lists a new online key beside the others and
// returns the key; SignWith makes it sign.
func (a *Authority) AddKey(tb testing.TB) *ecdsa.PrivateKey {
	tb.Helper()
	key := NewKey(tb)
	online, err := signed.NewOnlineKey(&key.PublicKey)
	check(tb, err)
	a.Publish(tb, func(set *signed.AnchorSet) { set.OnlineKeys = append(set.OnlineKeys, online) })
	return key
}

// DropKey publishes a set without key, changed further by edit.
func (a *Authority) DropKey(tb testing.TB, key *ecdsa.PrivateKey, edit func(set *signed.AnchorSet)) signed.Envelope {
	tb.Helper()
	id := KeyID(tb, key)
	return a.Publish(tb, func(set *signed.AnchorSet) {
		set.OnlineKeys = slices.DeleteFunc(set.OnlineKeys, func(k signed.OnlineKey) bool { return k.KeyID == id })
		if edit != nil {
			edit(set)
		}
	})
}

// OpenEpoch is an edit of Publish that opens a storeEpoch.
func OpenEpoch(set *signed.AnchorSet) { set.StoreEpoch = set.Version }

// SignWith makes key the online key that signs.
func (a *Authority) SignWith(key *ecdsa.PrivateKey) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.signer = key
}

// Signer returns the online key that signs.
func (a *Authority) Signer() *ecdsa.PrivateKey {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.signer
}

// Retire adds a retirement record of the deployment with a storeEpoch and
// server CA.
func (a *Authority) Retire(tb testing.TB, storeEpoch signed.Time, serverCA string) signed.Envelope {
	tb.Helper()
	env := a.RootSign(tb, signed.RetirementRecord{Version: a.stamp(), RetiredStoreEpoch: storeEpoch, ServerCAFingerprint: serverCA})
	a.mu.Lock()
	defer a.mu.Unlock()
	a.records = append(a.records, env)
	return env
}

// Assignment returns the next assignment of digest d, unsigned.
func (a *Authority) Assignment(d revision.Digest, rolloutID string) signed.Assignment {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.assigned++
	return signed.Assignment{
		Cluster: a.Cluster, Environment: a.Environment, Digest: d.String(), RolloutID: rolloutID,
		StoreEpoch: a.set.StoreEpoch, AssignmentSeq: a.assigned,
	}
}

// Assign signs the next assignment of digest d and its Revision record.
func (a *Authority) Assign(tb testing.TB, d revision.Digest, rolloutID string) (assignment, record signed.Envelope) {
	tb.Helper()
	return Sign(tb, a.Signer(), a.Assignment(d, rolloutID)), a.Record(tb, d)
}

// Record signs the Revision record of digest d.
func (a *Authority) Record(tb testing.TB, d revision.Digest) signed.Envelope {
	tb.Helper()
	key := a.Signer()
	return Sign(tb, key, signed.Revision{Digest: d.String(), Environment: a.Environment, KeyID: KeyID(tb, key), Time: signed.Time{Time: a.clk.Now().UTC()}})
}

// Promote signs the next promotion, of digest d.
func (a *Authority) Promote(tb testing.TB, d revision.Digest) signed.Envelope {
	tb.Helper()
	a.mu.Lock()
	a.promoted++
	p := signed.Promotion{Cluster: a.Cluster, PromotedDigest: d.String(), StoreEpoch: a.set.StoreEpoch, PromotionSeq: a.promoted}
	a.mu.Unlock()
	return Sign(tb, a.Signer(), p)
}

// Token mints a one-time token that pins the oldest retained trust root.
func (a *Authority) Token(tb testing.TB) string {
	tb.Helper()
	return a.TokenFor(tb, a.Root(0))
}

// TokenFor mints a one-time token that pins root.
func (a *Authority) TokenFor(tb testing.TB, root *ecdsa.PrivateKey) string {
	tb.Helper()
	secret := make([]byte, enrolltoken.SecretBytes)
	_, err := rand.Read(secret)
	check(tb, err)
	now := a.clk.Now()
	id, err := ulid.New(now, nil)
	check(tb, err)
	text, err := enrolltoken.Token{
		ID: id.String(), Cluster: a.Cluster, Secret: secret, ServerCA: a.ServerCA().Fingerprint(), TrustRoot: Fingerprint(tb, root), Expires: now.Add(TokenLife),
	}.Encode()
	check(tb, err)
	a.mu.Lock()
	defer a.mu.Unlock()
	a.tokens[text] = nil
	return text
}

// TokenFile mints a token into a file of a new directory and returns its
// path; WriteToken replaces its content.
func (a *Authority) TokenFile(tb testing.TB) string {
	tb.Helper()
	path := filepath.Join(tb.TempDir(), "token")
	WriteToken(tb, path, a.Token(tb))
	return path
}

// WriteToken replaces a token file's content.
func WriteToken(tb testing.TB, path, token string) {
	tb.Helper()
	check(tb, os.WriteFile(path, []byte(token+"\n"), 0o600))
}

// ServerCA returns the CA of the 8091 server certificate.
func (a *Authority) ServerCA() *CA {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.serverCA
}

// NodeCA returns the CA of the Node certificates.
func (a *Authority) NodeCA() *CA {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.nodeCA
}

// SetServerCA replaces the server CA: servers started afterwards present a
// certificate of c, and tokens pin it.
func (a *Authority) SetServerCA(c *CA) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.serverCA = c
}

// redemption is what a token was spent for: the certificate of a Node over
// a key.
type redemption struct {
	nodeID string
	key    *ecdsa.PublicKey
	chain  [][]byte
}

// Enroll answers an EnrollRequest as the leader does: it spends a token
// this Authority minted and signs the request's key into a Node
// certificate, gives the same certificate again to the Node that spent the
// token for the same key, and refuses any other token with RZ-CP-001.
func (a *Authority) Enroll(req *controlv1.EnrollRequest) (*controlv1.EnrollResponse, error) {
	key, err := nodecert.CheckRequest(req.GetCsr())
	if err != nil {
		return nil, err
	}
	a.mu.Lock()
	spent, ok := a.tokens[req.GetToken()]
	a.mu.Unlock()
	switch {
	case !ok || spent != nil && (spent.nodeID != req.GetNodeId() || !key.Equal(spent.key)):
		return nil, errcode.Errorf(controlstream.CodeToken, "the token is not valid")
	case spent != nil:
		return a.respond(spent.chain)
	}
	chain, err := a.Certify(req.GetCsr(), nodecert.Identity{Cluster: a.Cluster, NodeID: req.GetNodeId()})
	if err != nil {
		return nil, err
	}
	a.mu.Lock()
	a.tokens[req.GetToken()] = &redemption{nodeID: req.GetNodeId(), key: key, chain: chain}
	a.mu.Unlock()
	return a.respond(chain)
}

// Answer returns the EnrollResponse of a request whose token was checked.
func (a *Authority) Answer(req *controlv1.EnrollRequest) (*controlv1.EnrollResponse, error) {
	chain, err := a.Certify(req.GetCsr(), nodecert.Identity{Cluster: a.Cluster, NodeID: req.GetNodeId()})
	if err != nil {
		return nil, err
	}
	return a.respond(chain)
}

// respond returns the EnrollResponse that brings a certificate chain.
func (a *Authority) respond(chain [][]byte) (*controlv1.EnrollResponse, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	first, err := signed.PublicKeyDER(&a.roots[0].PublicKey)
	if err != nil {
		return nil, err
	}
	return &controlv1.EnrollResponse{
		Cluster: a.Cluster, Environment: a.Environment, CertificateChain: chain, ServerCa: a.serverCA.Certificate.Raw, TrustRoot: first,
		RootLinks: controlstream.SignedList(a.links), AnchorSet: controlstream.Signed(a.anchor), RetirementRecords: controlstream.SignedList(a.records),
	}, nil
}

// Certify signs a certificate request into the chain of a Node's
// certificate.
func (a *Authority) Certify(csr []byte, id nodecert.Identity) ([][]byte, error) {
	pub, err := nodecert.CheckRequest(csr)
	if err != nil {
		return nil, err
	}
	if err := id.Validate(); err != nil {
		return nil, err
	}
	return a.Issue(a.NodeCA(), pub, x509.ExtKeyUsageClientAuth, a.CertificateLife, id.URI())
}

// Certificate returns the client certificate of a Node of this deployment
// named nodeID, over a key of its own.
func (a *Authority) Certificate(tb testing.TB, nodeID string) *tls.Certificate {
	tb.Helper()
	key := NewKey(tb)
	csr, err := nodecert.Request(key)
	check(tb, err)
	chain, err := a.Certify(csr, nodecert.Identity{Cluster: a.Cluster, NodeID: nodeID})
	check(tb, err)
	return &tls.Certificate{Certificate: chain, PrivateKey: key}
}

// TrustUpdate returns a TrustUpdate of the newest anchor set, the retained
// root links and every retirement record.
func (a *Authority) TrustUpdate(tb testing.TB) *controlv1.TrustUpdate {
	tb.Helper()
	a.mu.Lock()
	defer a.mu.Unlock()
	return &controlv1.TrustUpdate{
		Nonce: Nonce(tb), AnchorSet: controlstream.Signed(a.anchor),
		RootLinks: controlstream.SignedList(a.links), RetirementRecords: controlstream.SignedList(a.records),
	}
}

// Nonce returns a random nonce.
func Nonce(tb testing.TB) []byte {
	tb.Helper()
	n, err := controlstream.NewNonce()
	check(tb, err)
	return n
}

// PluginPolicy is an edit of Publish that sets the Plugin trust policy.
func PluginPolicy(policy string) func(*signed.AnchorSet) {
	return func(set *signed.AnchorSet) { set.PluginTrustPolicy = json.RawMessage(policy) }
}

// ErrTampered reports a payload Tamper could not change.
var ErrTampered = errors.New("mockcontrol: the payload holds no such text")

// Tamper returns env with old replaced by new in its payload, its signature
// kept.
func Tamper(tb testing.TB, env signed.Envelope, old, replacement string) signed.Envelope {
	tb.Helper()
	p := string(env.Payload)
	n := len(p)
	for i := 0; i+len(old) <= n; i++ {
		if p[i:i+len(old)] == old {
			env.Payload = []byte(p[:i] + replacement + p[i+len(old):])
			return env
		}
	}
	tb.Fatal(fmt.Errorf("%w: %q in %s", ErrTampered, old, p))
	return env
}
