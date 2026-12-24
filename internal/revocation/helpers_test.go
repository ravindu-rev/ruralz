// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package revocation

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/json"
	"math/big"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/ravindu-rev/ruralz/internal/signed"
	"github.com/ravindu-rev/ruralz/internal/telemetry/catalog"
)

// testCluster is the Cluster the tests' Nodes belong to.
const testCluster = "eu-1"

// testSigner signs a Cluster's feed as Ruralz Control does.
type testSigner struct {
	t       testing.TB
	key     *ecdsa.PrivateKey
	id      string
	cluster string
	epoch   time.Time
}

// newSigner returns a signer of testCluster's feed with a key of its own.
func newSigner(t testing.TB) *testSigner {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	id, err := signed.KeyID(&key.PublicKey)
	if err != nil {
		t.Fatal(err)
	}
	return &testSigner{t: t, key: key, id: id, cluster: testCluster, epoch: t0().Add(-24 * time.Hour)}
}

// inEpoch returns the signer after a restore opened the storeEpoch at.
func (s *testSigner) inEpoch(at time.Time) *testSigner {
	c := *s
	c.epoch = at
	return &c
}

// of returns the signer for another Cluster's feed.
func (s *testSigner) of(cluster string) *testSigner {
	c := *s
	c.cluster = cluster
	return &c
}

// sign signs any content.
func (s *testSigner) sign(v any) signed.Envelope {
	s.t.Helper()
	env, err := signed.Sign(s.t.Context(), signed.KeySigner{Key: s.key}, v)
	if err != nil {
		s.t.Fatal(err)
	}
	return env
}

// raw signs an entry whose item is any JSON.
func (s *testSigner) raw(seq uint64, item string) signed.Envelope {
	s.t.Helper()
	return s.sign(signed.RevocationEntry{Cluster: s.cluster, StoreEpoch: signed.Time{Time: s.epoch}, Sequence: seq, Item: json.RawMessage(item)})
}

// entry signs the entry of an item.
func (s *testSigner) entry(seq uint64, i Item) signed.Envelope {
	s.t.Helper()
	b, err := json.Marshal(i)
	if err != nil {
		s.t.Fatal(err)
	}
	return s.raw(seq, string(b))
}

// mark signs a high-water mark.
func (s *testSigner) mark(seq uint64, at time.Time) signed.Envelope {
	s.t.Helper()
	return s.sign(signed.HighWaterMark{Sequence: seq, Cluster: s.cluster, StoreEpoch: signed.Time{Time: s.epoch}, IssueTime: signed.Time{Time: at}})
}

// keysOfSigners returns the anchor set's keys with those signers.
func keysOfSigners(signers ...*testSigner) map[string]*ecdsa.PublicKey {
	keys := map[string]*ecdsa.PublicKey{}
	for _, s := range signers {
		keys[s.id] = &s.key.PublicKey
	}
	return keys
}

// testCA is a certificate authority.
type testCA struct {
	cert *x509.Certificate
	key  *ecdsa.PrivateKey
}

// newCA returns an authority with a common name.
func newCA(t testing.TB, name string) testCA {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: name},
		NotBefore: t0().Add(-time.Hour), NotAfter: t0().Add(24 * time.Hour), IsCA: true, BasicConstraintsValid: true,
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	cert, err := x509.ParseCertificate(der)
	if err != nil {
		t.Fatal(err)
	}
	return testCA{cert: cert, key: key}
}

// status records degraded states.
type status struct {
	mu  sync.Mutex
	on  map[catalog.Reason]bool
	log []string
}

// SetDegraded records r.
func (s *status) SetDegraded(r catalog.Reason, source string, on bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.on == nil {
		s.on = map[catalog.Reason]bool{}
	}
	s.on[r] = on
	state := " cleared"
	if on {
		state = " raised"
	}
	s.log = append(s.log, r.String()+" by "+source+state)
}

// SetCleartextHops is not used by a list.
func (s *status) SetCleartextHops(catalog.Hop, int) {}

// raised reports whether r is raised.
func (s *status) raised(r catalog.Reason) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.on[r]
}

// changes returns the changes so far, and forgets them.
func (s *status) changes() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := slices.Clone(s.log)
	s.log = nil
	return out
}
