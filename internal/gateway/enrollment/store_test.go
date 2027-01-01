// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package enrollment

import (
	"crypto/ecdsa"
	"crypto/x509"
	"errors"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/ravindu-rev/ruralz/internal/controlstream"
	"github.com/ravindu-rev/ruralz/internal/nodecert"
	"github.com/ravindu-rev/ruralz/internal/nodedir"
	"github.com/ravindu-rev/ruralz/internal/signed"
	"github.com/ravindu-rev/ruralz/internal/testkit/mockcontrol"
	"github.com/ravindu-rev/ruralz/internal/ulid"
)

// TestRenew covers a renewal: due at two thirds of the lifetime, a new key
// pair for the same Node, and refused answers that keep the certificate.
func TestRenew(t *testing.T) {
	r := newRig(t)
	if _, err := r.store.NewRenewal(); !errors.Is(err, ErrNoIdentity) {
		t.Errorf("NewRenewal() before Enrollment = %v, want ErrNoIdentity", err)
	}
	id := r.enroll()
	if want := start().Add(20 * 24 * time.Hour); !id.RenewalAt().Equal(want) {
		t.Errorf("RenewalAt() = %v, want %v, two thirds of 30 days", id.RenewalAt(), want)
	}
	r.clk.Advance(20 * 24 * time.Hour)
	renewal, err := r.store.NewRenewal()
	if err != nil {
		t.Fatal(err)
	}
	self := nodecert.Identity{Cluster: testCluster, NodeID: id.NodeID.String()}
	certify := func(csr []byte, who nodecert.Identity) [][]byte {
		t.Helper()
		chain, err := r.auth.Certify(csr, who)
		if err != nil {
			t.Fatal(err)
		}
		return chain
	}
	otherKey, err := r.store.NewRenewal()
	if err != nil {
		t.Fatal(err)
	}
	for name, chain := range map[string][][]byte{
		"no certificate":  nil,
		"another key":     certify(otherKey.Request, self),
		"another Node":    certify(renewal.Request, nodecert.Identity{Cluster: testCluster, NodeID: ulid.ULID{1}.String()}),
		"another Cluster": certify(renewal.Request, nodecert.Identity{Cluster: "other", NodeID: id.NodeID.String()}),
	} {
		if err := r.store.Renew(renewal, chain); err == nil || r.store.Current() != id {
			t.Errorf("Renew() with %s = %v, want a refusal that keeps the certificate", name, err)
		}
	}
	good := certify(renewal.Request, self)
	if err := r.store.Renew(renewal, good); err != nil {
		t.Fatal(err)
	}
	now := r.store.Current()
	if want := r.clk.Now().Add(mockcontrol.NodeCertificateLife); !now.Expires().Equal(want) || now.key.Equal(id.key) || now.NodeID != id.NodeID {
		t.Errorf("the renewed identity expires %v, want %v, with a new key for the same Node", now.Expires(), want)
	}
	r.restart()
	if got := r.store.Current(); got == nil || !got.Expires().Equal(now.Expires()) {
		t.Error("the renewed certificate was not saved")
	}
	r.clk.Advance(mockcontrol.NodeCertificateLife)
	if err := r.store.Renew(renewal, good); err == nil {
		t.Error("Renew() took an expired certificate")
	}
}

// TestCertificateExpired: an expired certificate is not presented, so
// Ruralz Control answers RZ-CP-003 rather than end the handshake.
func TestCertificateExpired(t *testing.T) {
	r := newRig(t)
	if c, err := r.store.Certificate(); err != nil || len(c.Certificate) != 0 {
		t.Errorf("Certificate() before Enrollment = %v, %v, want an empty one", c, err)
	}
	r.enroll()
	if c, err := r.store.Certificate(); err != nil || len(c.Certificate) != 2 {
		t.Errorf("Certificate() = %v, %v, want the chain", c, err)
	}
	r.clk.Advance(mockcontrol.NodeCertificateLife)
	if c, err := r.store.Certificate(); err != nil || len(c.Certificate) != 0 {
		t.Errorf("Certificate() after expiry = %d certificates, %v, want an empty one", len(c.Certificate), err)
	}
	r.restart()
	if id := r.store.Current(); id == nil || !id.Expired(r.clk.Now()) {
		t.Error("an expired identity does not load; its trust still verifies Last-Known-Good")
	}
}

// TestLoadRepairsNodeID: identity.json names the Node, and the lock holder
// repairs an identity/node-id a crash left behind it.
func TestLoadRepairsNodeID(t *testing.T) {
	r := newRig(t)
	id := r.enroll()
	if err := r.lock.ReplaceNodeID(ulid.ULID{1}); err != nil {
		t.Fatal(err)
	}
	held := r.lock
	r.lock = nil // a successor that waits for the lock
	r.restart()
	if r.store.Current().NodeID != id.NodeID || r.nodeID() == id.NodeID.String() {
		t.Errorf("without the lock the Node is %s and the file %s", r.store.Current().NodeID, r.nodeID())
	}
	r.lock = held
	if err := r.store.Load(); err != nil {
		t.Fatal(err)
	}
	if r.nodeID() != id.NodeID.String() {
		t.Errorf("identity/node-id = %s, want %s", r.nodeID(), id.NodeID)
	}
}

// TestOnlyTheHolderChanges: a process without the data directory lock, a
// successor or one that drains, changes neither the file nor its trust.
func TestOnlyTheHolderChanges(t *testing.T) {
	r := newRig(t)
	id := r.enroll()
	r.auth.Publish(t, nil)
	assignment, record := r.auth.Assign(t, digest("a"), "")
	for name, tc := range map[string]struct {
		lock func() *nodedir.Lock
		want error
	}{
		"a successor":     {lock: func() *nodedir.Lock { return nil }, want: ErrNotHolder},
		"a draining Node": {lock: func() *nodedir.Lock { _ = r.lock.Release(); return r.lock }, want: nodedir.ErrReleased},
	} {
		t.Run(name, func(t *testing.T) {
			r.store.lock = tc.lock
			if err := tryTrust(t, r); !errors.Is(err, tc.want) {
				t.Errorf("AcceptTrust() = %v, want %v", err, tc.want)
			}
			if _, err := r.store.Accept(assignment, record, nil); !errors.Is(err, tc.want) {
				t.Errorf("Accept() = %v, want %v", err, tc.want)
			}
			r.newToken()
			if err := r.enroller.Enroll(t.Context()); !errors.Is(err, tc.want) {
				t.Errorf("Enroll() = %v, want %v", err, tc.want)
			}
			if r.store.Current() != id {
				t.Error("the identity changed")
			}
		})
	}
}

// TestUnsavedIdentity: a full or read-only disk keeps no change from the
// running Node; the change is written with a later heartbeat.
func TestUnsavedIdentity(t *testing.T) {
	r := newRig(t)
	id := r.enroll()
	path := r.dir.Path(nodedir.IdentityFile)
	// A directory in the file's place fails the write for every user, root
	// included.
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(path, "x"), 0o700); err != nil {
		t.Fatal(err)
	}
	r.auth.Publish(t, nil)
	acceptTrust(t, r)
	if r.store.Current().AnchorSetVersion() == id.AnchorSetVersion() {
		t.Error("the Node does not use a trust change it could not save")
	}
	r.store.Flush()
	if _, err := r.dir.ReadFile(nodedir.IdentityFile, maxIdentityBytes); err == nil {
		t.Fatal("the identity was saved over a directory")
	}
	if err := os.RemoveAll(path); err != nil {
		t.Fatal(err)
	}
	r.store.Flush()
	want := r.store.Current().AnchorSetVersion()
	r.restart()
	if got := r.store.Current(); got == nil || got.AnchorSetVersion() != want {
		t.Error("Flush did not save the change")
	}
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	r.store.Flush()
	if _, err := os.Stat(path); err == nil {
		t.Error("Flush wrote an identity that was saved")
	}
}

// TestSignRevocationAck: the answer to a RevocationUpdate verifies with the
// key of the Node's certificate.
func TestSignRevocationAck(t *testing.T) {
	r := newRig(t)
	nonce, err := controlstream.NewNonce()
	if err != nil {
		t.Fatal(err)
	}
	r.enroll()
	id := r.store.Current()
	env, err := id.SignRevocationAck(t.Context(), nonce, 41)
	if err != nil {
		t.Fatal(err)
	}
	cert, err := r.store.Certificate()
	if err != nil {
		t.Fatal(err)
	}
	leaf, err := x509.ParseCertificate(cert.Certificate[0])
	if err != nil {
		t.Fatal(err)
	}
	pub, err := signed.ParsePublicKey(leaf.RawSubjectPublicKeyInfo)
	if err != nil {
		t.Fatal(err)
	}
	if err := signed.Verify(env, pub); err != nil {
		t.Errorf("the answer does not verify with the certificate's key: %v", err)
	}
	if _, err := id.SignRevocationAck(t.Context(), nonce[:3], 1); err == nil {
		t.Error("a nonce of 3 bytes was signed")
	}
}

// TestSignRenewal: the request for the next certificate is proven with the key
// of the certificate that the Node has, over the request's digest and the time.
func TestSignRenewal(t *testing.T) {
	r := newRig(t)
	r.enroll()
	id := r.store.Current()
	p, err := r.store.NewRenewal()
	if err != nil {
		t.Fatal(err)
	}
	env, err := id.SignRenewal(t.Context(), p.Request, r.clk.Now())
	if err != nil {
		t.Fatal(err)
	}
	cert, err := r.store.Certificate()
	if err != nil {
		t.Fatal(err)
	}
	leaf, err := x509.ParseCertificate(cert.Certificate[0])
	if err != nil {
		t.Fatal(err)
	}
	pub, err := signed.ParsePublicKey(leaf.RawSubjectPublicKeyInfo)
	if err != nil {
		t.Fatal(err)
	}
	var got signed.RenewalProof
	want := signed.RenewalProofOf(p.Request, r.clk.Now())
	if err := signed.Open(env, map[string]*ecdsa.PublicKey{env.KeyID: pub}, &got); err != nil || got.CSRDigest != want.CSRDigest || !got.Time.Equal(r.clk.Now()) {
		t.Errorf("the proof is %+v, %v, want %+v", got, err, want)
	}
}

// TestStoreConcurrentUse runs every reader beside every writer.
func TestStoreConcurrentUse(t *testing.T) {
	r := newRig(t)
	r.enroll()
	r.auth.Publish(t, nil)
	assignment, record := r.auth.Assign(t, digest("a"), "")
	promotion := r.auth.Promote(t, digest("a"))
	var wg sync.WaitGroup
	for range 4 {
		wg.Go(func() {
			if _, err := r.store.Accept(assignment, record, &promotion); err != nil {
				t.Error(err)
			}
			if _, _, err := r.store.AcceptPromotion(promotion); err != nil {
				t.Error(err)
			}
			r.store.Flush()
		})
		wg.Go(func() {
			id := r.store.Current()
			_, _ = id.Keys(), id.Retired()
			if _, err := r.store.Certificate(); err != nil {
				t.Error(err)
			}
			_ = r.store.ServerCAs()
		})
	}
	acceptTrust(t, r)
	wg.Wait()
}
