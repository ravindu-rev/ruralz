// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package backup

import (
	"bytes"
	"context"
	"crypto/ecdh"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"encoding/binary"
	"encoding/json"
	"encoding/pem"
	"io"
	"log/slog"
	"net"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/ravindu-rev/ruralz/internal/clock/clocktest"
	"github.com/ravindu-rev/ruralz/internal/control/keys"
	"github.com/ravindu-rev/ruralz/internal/control/pki"
	"github.com/ravindu-rev/ruralz/internal/controlstore"
	"github.com/ravindu-rev/ruralz/internal/controlstore/controlstoretest"
	"github.com/ravindu-rev/ruralz/internal/controlstore/peernet"
	"github.com/ravindu-rev/ruralz/internal/controlstore/raft"
	"github.com/ravindu-rev/ruralz/internal/errcode"
	"github.com/ravindu-rev/ruralz/internal/signed"
	testpki "github.com/ravindu-rev/ruralz/internal/testkit/pki"
)

// testStart is the start of these tests' clock.
var testStart = time.Date(2027, 1, 4, 10, 0, 0, 0, time.UTC)

// waitBound bounds every wait on raft, which elects on the real clock.
const waitBound = 30 * time.Second

// replicaID is the server ID of the backed-up deployment's replica.
const replicaID = "01KE5A3P00000000000000000A"

// rig is a deployment to back up: a Control Store with its trust root,
// online key and CAs, and two backup recipients, one of each KEM.
type rig struct {
	clk          *clocktest.Fake
	store        Store
	kek          *keys.KEK
	root         *ecdsa.PrivateKey
	keys         *keys.Custodian
	ca           *pki.Authority
	x25519, p256 Key
	recipients   []Recipient
	svc          *Service
}

// newRig sets a deployment up on store, its first anchor set accepted.
func newRig(t *testing.T, clk *clocktest.Fake, store Store) *rig {
	t.Helper()
	r := newBareRig(t, clk, store)
	r.accept(t, nil)
	return r
}

// newBareRig sets a deployment up on store before any anchor set: its
// CAs, trust root and online key.
func newBareRig(t *testing.T, clk *clocktest.Fake, store Store) *rig {
	t.Helper()
	r := &rig{clk: clk, store: store, kek: newKEK(t), root: newECKey(t)}
	var err error
	if r.keys, err = keys.New(keys.Options{Store: store, KEK: r.kek, ServerCA: func() (string, bool) { return r.serverCA(t), true }, Clock: clk}); err != nil {
		t.Fatal(err)
	}
	r.ca = pki.New(store, r.keys, clk, replicaID)
	if err := r.ca.Bootstrap(t.Context(), nil); err != nil {
		t.Fatal(err)
	}
	if err := r.keys.PinRoot(t.Context(), &r.root.PublicKey, nil); err != nil {
		t.Fatal(err)
	}
	if _, err := r.keys.EnsureOnlineKey(t.Context(), nil); err != nil {
		t.Fatal(err)
	}
	var x, p Recipient
	x, r.x25519 = newRecipient(t, KEMX25519)
	p, r.p256 = newRecipient(t, KEMP256)
	r.recipients = []Recipient{x, p}
	r.svc = r.service(nil)
	return r
}

// service returns a Service on the rig's store, its options changed by
// edit.
func (r *rig) service(edit func(*ServiceOptions)) *Service {
	o := ServiceOptions{Store: r.store, Signer: r.keys.Signer, Recipients: func() ([]Recipient, error) { return r.recipients, nil }, Clock: r.clk}
	if edit != nil {
		edit(&o)
	}
	return NewService(o)
}

// serverCA returns the deployment's server CA fingerprint.
func (r *rig) serverCA(t *testing.T) string {
	t.Helper()
	ca, err := r.ca.CA(pki.KindServer)
	if err != nil {
		t.Fatal(err)
	}
	return pki.Fingerprint(ca)
}

// accept has the root sign the deployment's next anchor set, changed by
// edit, a second later than the last, and the deployment accept it.
func (r *rig) accept(t *testing.T, edit func(*signed.UnsignedAnchorSet)) {
	t.Helper()
	tr, err := r.keys.Trust()
	if err != nil {
		t.Fatal(err)
	}
	next, ok := tr.NextAnchorSet(nil)
	if !ok {
		t.Fatal("the deployment holds no online key to list")
	}
	if edit != nil {
		edit(&next)
	}
	if _, err := r.keys.AcceptAnchorSet(t.Context(), r.signSet(t, r.root, next), nil); err != nil {
		t.Fatal(err)
	}
}

// signSet signs an anchor set as ruralz trust sign does: at the clock's
// time, a second after the last call, opening a storeEpoch when it names
// none.
func (r *rig) signSet(t *testing.T, root *ecdsa.PrivateKey, u signed.UnsignedAnchorSet) signed.Envelope {
	t.Helper()
	r.clk.Advance(time.Second)
	set := signed.AnchorSet{
		Version: signed.Time{Time: r.clk.Now()}, StoreEpoch: signed.Time{Time: r.clk.Now()}, OnlineKeys: u.OnlineKeys,
		ServerCAFingerprint: u.ServerCAFingerprint, PluginTrustPolicy: u.PluginTrustPolicy, CompromisedSince: u.CompromisedSince,
	}
	if u.Version != nil {
		set.Version = *u.Version
	}
	if u.StoreEpoch != nil {
		set.StoreEpoch = *u.StoreEpoch
	}
	return sign(t, root, set)
}

// signRetirement signs a retirement record as ruralz trust sign does.
func (r *rig) signRetirement(t *testing.T, root *ecdsa.PrivateKey, u signed.UnsignedRetirementRecord) signed.Envelope {
	t.Helper()
	return sign(t, root, signed.RetirementRecord{Version: signed.Time{Time: r.clk.Now()}, RetiredStoreEpoch: *u.RetiredStoreEpoch, ServerCAFingerprint: u.ServerCAFingerprint})
}

// online returns the deployment's active online key's signer.
func (r *rig) online(t *testing.T) signed.Signer {
	t.Helper()
	s, err := r.keys.Signer()
	if err != nil {
		t.Fatal(err)
	}
	return s
}

// put commits records of values v in buckets, keyed "k".
func (r *rig) put(t *testing.T, buckets ...string) {
	t.Helper()
	var ops []controlstore.Op
	for _, b := range buckets {
		ops = append(ops, controlstore.Put{Bucket: b, Key: "k", Value: []byte(`"v"`)})
	}
	r.propose(t, controlstore.Proposal{Ops: ops})
}

// propose commits a proposal.
func (r *rig) propose(t *testing.T, p controlstore.Proposal) {
	t.Helper()
	if _, err := r.store.Propose(t.Context(), p); err != nil {
		t.Fatal(err)
	}
}

// view runs fn on the committed state.
func (r *rig) view(t *testing.T, fn func(controlstore.View)) {
	t.Helper()
	if err := r.store.View(fn); err != nil {
		t.Fatal(err)
	}
}

// take takes a backup and returns its file and result.
func (r *rig) take(t *testing.T) ([]byte, Result) {
	t.Helper()
	p, err := r.svc.Open()
	if err != nil {
		t.Fatal(err)
	}
	defer p.Close()
	var buf bytes.Buffer
	res, err := p.Stream(t.Context(), &buf, "user alice", auditBackup)
	if err != nil {
		t.Fatal(err)
	}
	return buf.Bytes(), res
}

// auditBackup is the audit entry of a test's backup.
func auditBackup(rec Record) ([]byte, error) { return []byte(`{"backup":"` + rec.ID + `"}`), nil }

// memStore is an in-memory Control Store whose backups show its state and
// stream fixed bytes.
type memStore struct {
	*controlstoretest.Store
	stream []byte
	// openErr fails OpenBackup, and writeErr WriteTo after the stream.
	openErr, writeErr error
	// closed counts the sources closed.
	closed int
}

// OpenBackup returns a source over the store as it is.
func (m *memStore) OpenBackup() (controlstore.BackupSource, error) {
	if m.openErr != nil {
		return nil, m.openErr
	}
	return memSource{m}, nil
}

// memSource is memStore's backup source.
type memSource struct{ m *memStore }

func (s memSource) Info() controlstore.BackupInfo {
	info := controlstore.BackupInfo{Version: controlstoretest.StoreVersion(), BinaryVersion: "0.2.0"}
	s.View(func(v controlstore.View) { info.Index = v.Index() })
	return info
}

func (s memSource) View(fn func(controlstore.View)) { _ = s.m.View(fn) }

func (s memSource) WriteTo(_ context.Context, w io.Writer) error {
	if _, err := w.Write(s.m.stream); err != nil {
		return controlstore.Errorf(controlstore.ErrBackup, "backup: %w", err)
	}
	return s.m.writeErr
}

func (s memSource) Close() { s.m.closed++ }

// newMemRig returns a deployment on an in-memory store, whose backups
// stream size bytes.
func newMemRig(t *testing.T, size int) (*rig, *memStore) {
	t.Helper()
	r, m := newBareMemRig(t, size)
	r.accept(t, nil)
	return r, m
}

// newBareMemRig is newMemRig before any anchor set.
func newBareMemRig(t *testing.T, size int) (*rig, *memStore) {
	t.Helper()
	clk := clocktest.New(testStart)
	m := &memStore{Store: controlstoretest.New(clk), stream: pattern(size)}
	return newBareRig(t, clk, m), m
}

// newRaftRig returns a deployment on a one-replica Raft Control Store,
// whose backups restore.
func newRaftRig(t *testing.T) *rig {
	t.Helper()
	clk := clocktest.New(testStart)
	nb, na := time.Date(2000, 1, 1, 0, 0, 0, 0, time.UTC), time.Date(2100, 1, 1, 0, 0, 0, 0, time.UTC)
	ca, err := testpki.NewCA(testpki.CAOptions{CommonName: "Ruralz Test Peer CA", NotBefore: nb, NotAfter: na})
	if err != nil {
		t.Fatal(err)
	}
	leaf, err := ca.Issue(testpki.LeafOptions{CommonName: "peer", IPAddresses: []net.IP{net.IPv4(127, 0, 0, 1)}, URIs: []string{pki.PeerURI(replicaID).String()}, NotBefore: nb, NotAfter: na})
	if err != nil {
		t.Fatal(err)
	}
	cert, err := leaf.TLSCertificate()
	if err != nil {
		t.Fatal(err)
	}
	ln := listen(t)
	store := openRaft(t, raft.Config{
		DataDir: filepath.Join(t.TempDir(), "replica"), ServerID: replicaID, Address: ln.Addr().String(), Listener: ln,
		TLS: peernet.StaticTLS{Cert: cert, Pool: ca.Pool()}, Bootstrap: true, Clock: clk,
	})
	return newRig(t, clk, store)
}

// openRaft opens a Raft Control Store with fast timing and waits until it
// leads.
func openRaft(t *testing.T, cfg raft.Config) *raft.Store {
	t.Helper()
	cfg.BinaryVersion, cfg.Logger = "0.2.0", slog.New(slog.DiscardHandler)
	cfg.HeartbeatTimeout, cfg.ElectionTimeout, cfg.LeaderLeaseTimeout = 100*time.Millisecond, 100*time.Millisecond, 100*time.Millisecond
	cfg.CommitTimeout = 5 * time.Millisecond
	s, err := raft.Open(cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), waitBound)
		defer cancel()
		if err := s.Shutdown(ctx); err != nil {
			t.Errorf("Shutdown = %v", err)
		}
	})
	ctx, cancel := context.WithTimeout(t.Context(), waitBound)
	defer cancel()
	if _, err := s.AwaitLeadership(ctx); err != nil {
		t.Fatal(err)
	}
	return s
}

// listen binds a loopback listener.
func listen(t *testing.T) net.Listener {
	t.Helper()
	ln, err := (&net.ListenConfig{}).Listen(t.Context(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	return ln
}

// credential returns a TLS certificate of a chain and its key.
func credential(chain []*x509.Certificate, key *ecdsa.PrivateKey) tls.Certificate {
	out := tls.Certificate{PrivateKey: key, Leaf: chain[0]}
	for _, c := range chain {
		out.Certificate = append(out.Certificate, c.Raw)
	}
	return out
}

// newKEK returns a key-encryption key of random bytes.
func newKEK(t *testing.T) *keys.KEK {
	t.Helper()
	b := make([]byte, keys.KEKSize)
	if _, err := rand.Read(b); err != nil {
		t.Fatal(err)
	}
	k, err := keys.NewKEK(b)
	if err != nil {
		t.Fatal(err)
	}
	return k
}

// newECKey returns a P-256 key.
func newECKey(t *testing.T) *ecdsa.PrivateKey {
	t.Helper()
	k, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	return k
}

// newRecipient returns a new key pair of a KEM through its PEM forms.
func newRecipient(t *testing.T, kem uint16) (Recipient, Key) {
	t.Helper()
	var priv, pub any
	if kem == KEMX25519 {
		k, err := ecdh.X25519().GenerateKey(rand.Reader)
		if err != nil {
			t.Fatal(err)
		}
		priv, pub = k, k.PublicKey()
	} else {
		k := newECKey(t)
		priv, pub = k, &k.PublicKey
	}
	r, err := ParseRecipient(publicPEM(t, pub))
	if err != nil {
		t.Fatal(err)
	}
	k, err := ParseKey(privatePEM(t, priv))
	if err != nil {
		t.Fatal(err)
	}
	return r, k
}

// publicPEM returns a key's PEM PUBLIC KEY.
func publicPEM(t *testing.T, pub any) []byte {
	t.Helper()
	der, err := x509.MarshalPKIXPublicKey(pub)
	if err != nil {
		t.Fatal(err)
	}
	return pem.EncodeToMemory(&pem.Block{Type: "PUBLIC KEY", Bytes: der})
}

// privatePEM returns a key's PEM PRIVATE KEY.
func privatePEM(t *testing.T, priv any) []byte {
	t.Helper()
	der, err := x509.MarshalPKCS8PrivateKey(priv)
	if err != nil {
		t.Fatal(err)
	}
	return pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: der})
}

// sign signs content with a key.
func sign(t *testing.T, key *ecdsa.PrivateKey, content any) signed.Envelope {
	t.Helper()
	env, err := signed.Sign(t.Context(), signed.KeySigner{Key: key}, content)
	if err != nil {
		t.Fatal(err)
	}
	return env
}

// pattern returns n bytes, byte i being i modulo 251.
func pattern(n int) []byte {
	b := make([]byte, n)
	for i := range b {
		b[i] = byte(i % 251)
	}
	return b
}

// parts are a backup file taken apart by its documented layout: the magic
// line with the header, its length included; every chunk frame; and the
// trailer's JSON without its length.
type parts struct {
	head    []byte
	frames  [][]byte
	trailer []byte
}

// split takes a backup file apart.
func split(t *testing.T, file []byte) parts {
	t.Helper()
	length := func(b []byte) int { return int(binary.BigEndian.Uint32(b)) }
	start := len("ruralz.backup.v1\n") + 4
	end := start + length(file[start-4:])
	p := parts{head: bytes.Clone(file[:end])}
	for rest := file[end:]; ; {
		n := 5 + length(rest[1:])
		p.frames = append(p.frames, bytes.Clone(rest[:n]))
		last := rest[0] == 1
		if rest = rest[n:]; last {
			if length(rest) != len(rest)-4 {
				t.Fatalf("a trailer of %d bytes, %d left", length(rest), len(rest)-4)
			}
			p.trailer = bytes.Clone(rest[4:])
			return p
		}
	}
}

// join puts the file together again.
func (p parts) join() []byte {
	out := bytes.Join(append([][]byte{p.head}, p.frames...), nil)
	return append(binary.BigEndian.AppendUint32(out, uint32(len(p.trailer))), p.trailer...) //nolint:gosec // G115: a test's trailer is small.
}

// editHeader changes the header's members, its length kept right.
func (p *parts) editHeader(t *testing.T, edit func(*Header)) {
	t.Helper()
	var h Header
	start := len(magic) + 4
	if err := json.Unmarshal(p.head[start:], &h); err != nil {
		t.Fatal(err)
	}
	edit(&h)
	p.head = rawHeader(t, h)
}

// rawHeader returns a header's bytes without checking its members.
func rawHeader(t *testing.T, h Header) []byte {
	t.Helper()
	js, err := signed.Canonical(h)
	if err != nil {
		t.Fatal(err)
	}
	return append(binary.BigEndian.AppendUint32([]byte(magic), uint32(len(js))), js...) //nolint:gosec // G115: a test's header is small.
}

// setManifest replaces the trailer with a Signed manifest.
func (p *parts) setManifest(t *testing.T, env signed.Envelope) {
	t.Helper()
	b, err := json.Marshal(env)
	if err != nil {
		t.Fatal(err)
	}
	p.trailer = b
}

// manifest returns the trailer's manifest.
func (p *parts) manifest(t *testing.T) signed.BackupManifest {
	t.Helper()
	env, err := signed.ParseEnvelope(p.trailer)
	if err != nil {
		t.Fatal(err)
	}
	var m signed.BackupManifest
	if err := json.Unmarshal(env.Payload, &m); err != nil {
		t.Fatal(err)
	}
	return m
}

// refused reports whether err holds want, or is nil when want is "".
func refused(err error, want string) bool {
	if want == "" {
		return err == nil
	}
	return err != nil && strings.Contains(err.Error(), want)
}

// code returns err's RZ code when the message names a code exactly once.
func code(err error) string {
	c, _ := errcode.CodeOf(err)
	if c == "" || strings.Count(err.Error(), c) != 1 {
		return ""
	}
	return c
}
