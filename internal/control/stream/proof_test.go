// Copyright 2027 Revington
// SPDX-License-Identifier: Apache-2.0

package stream

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/x509"
	"crypto/x509/pkix"
	"strings"
	"testing"
	"time"

	"github.com/ravindu-rev/ruralz/internal/clock/clocktest"
	"github.com/ravindu-rev/ruralz/internal/control/fleet"
	"github.com/ravindu-rev/ruralz/internal/control/pki"
	"github.com/ravindu-rev/ruralz/internal/controlstream"
	"github.com/ravindu-rev/ruralz/internal/nodecert"
	"github.com/ravindu-rev/ruralz/internal/signed"
	"github.com/ravindu-rev/ruralz/internal/telemetry/catalog"
)

// signs returns what a Node signs with the key of its certificate.
func (n *scripted) signs(content any) *signed.Envelope {
	n.d.t.Helper()
	env := must(signed.Sign(context.Background(), signed.KeySigner{Key: n.key}, content))(n.d.t)
	return &env
}

// TestRenewalNeedsTheNodesProof: a certificate request proves the next key alone, and
// the certificate is no secret, so a renewal through a regional relay needs the
// signature of the Node, with the key that it has, over the request and a time. A
// proof that is not good is refused from everybody. The Node keeps its identity
// either way, and the record its serials.
func TestRenewalNeedsTheNodesProof(t *testing.T) {
	d := deploy(t, options{relays: [][]string{{prod}}})
	leader, r := d.replicas[0], d.replicas[1]
	next, now := newKey(t), d.clk.Now()
	csr, another := must(nodecert.Request(next))(t), must(nodecert.Request(newKey(t)))(t)
	elsewhere := d.node(prod)
	dropped := 0
	for _, tt := range []struct {
		name  string
		proof func(n *scripted) *signed.Envelope
		// replica and relay are what the answer says through each, empty for a
		// certificate.
		replica, relay string
	}{
		{"none", func(*scripted) *signed.Envelope { return nil }, "", "run ruralzd 0.6.0 or newer, or have the Node renew at an address of Ruralz Control itself"},
		{"the Node's", func(n *scripted) *signed.Envelope { return provenBy(t, n.key, csr, now) }, "", ""},
		{"of another request", func(n *scripted) *signed.Envelope { return provenBy(t, n.key, another, now) }, "another certificate request", "another certificate request"},
		{"by the key that it asks for", func(*scripted) *signed.Envelope { return provenBy(t, next, csr, now) }, "the proof of the RenewRequest", "the proof of the RenewRequest"},
		{"by another Node", func(*scripted) *signed.Envelope { return provenBy(t, elsewhere.key, csr, now) }, "the proof of the RenewRequest", "the proof of the RenewRequest"},
		{"without a time", func(n *scripted) *signed.Envelope {
			return n.signs(map[string]string{"csrDigest": signed.RenewalProofOf(csr, now).CSRDigest})
		}, "and a time", "and a time"},
		{"the answer to a RevocationUpdate", func(n *scripted) *signed.Envelope {
			return n.signs(signed.RevocationAck{Nonce: nonce(), Sequence: 1})
		}, "and a time", "and a time"},
		{"a large one", func(n *scripted) *signed.Envelope {
			return n.signs(map[string]string{"csrDigest": digestText, "time": "2027-01-04T10:00:00Z", "more": strings.Repeat("x", maxProof)})
		}, "bytes", "bytes"},
	} {
		for what, by := range map[*replica]string{leader: tt.replica, r: tt.relay} {
			n := d.node(prod)
			a := what.renews(n, csr, tt.proof(n))
			serials := d.record(n.id.NodeID).Serials
			if by == "" {
				if a.Code != "" || len(a.Chain) != 2 || len(serials) != 2 {
					t.Errorf("%s at %s: %+v, the record holds %v", tt.name, what.id, a.refusal, serials)
				}
				continue
			}
			if what == r {
				dropped++
			}
			if a.Code != controlstream.CodeNoLeader || !strings.Contains(a.Detail, by) || len(a.Chain) != 0 || len(serials) != 1 {
				t.Errorf("%s at %s: %+v, the record holds %v, want %q", tt.name, what.id, a.refusal, serials, by)
			}
		}
	}
	leader.counts(float64(dropped), catalog.ControlFeedDroppedTotal, catalog.FeedDropRenew)
}

// TestRenewalIsAskedOnce: a relay has no renewal answered again that the Node asked for
// before its newest one with the same certificate, whoever passed that on. Each
// answer adds a serial to the Node's record, so a repeated request could push the one
// that the Node uses out.
func TestRenewalIsAskedOnce(t *testing.T) {
	d := deploy(t, options{relays: [][]string{{prod}}})
	leader, r, n := d.replicas[0], d.replicas[1], d.node(prod)
	now, key := d.clk.Now(), newKey(t)
	csr := must(nodecert.Request(key))(t)
	ask := func(at *replica, made time.Time) renewAnswer {
		t.Helper()
		return at.renews(n, csr, provenBy(t, n.key, csr, made))
	}
	steps := []struct {
		name  string
		at    *replica
		made  time.Time
		taken bool
	}{
		{"a first one", r, now, true},
		{"the same", r, now, false},
		{"an older one", r, now.Add(-time.Nanosecond), false},
		{"a newer one", r, now.Add(time.Nanosecond), true},
		{"a newer one at a replica", leader, now.Add(time.Minute), true},
		{"the same at the relay", r, now.Add(time.Minute), false},
		{"one between the two", r, now.Add(time.Second), false},
		{"an older one at a replica", leader, now, true},
		{"the newest again at the relay", r, now.Add(time.Minute), false},
	}
	issued := 1
	var last renewAnswer
	for _, s := range steps {
		a := ask(s.at, s.made)
		if s.taken {
			issued, last = issued+1, a
		}
		if (a.Code == "") != s.taken || !s.taken && a.Code != controlstream.CodeNoLeader || len(d.record(n.id.NodeID).Serials) != issued {
			t.Errorf("%s: %+v, the record holds %d serials, want %d", s.name, a.refusal, len(d.record(n.id.NodeID).Serials), issued)
		}
	}
	// With its next certificate the Node begins anew, also when its clock went back.
	leaf := must(x509.ParseCertificate(last.Chain[0]))(t)
	n.key, n.cert.Leaf = key, leaf
	back := now.Add(-time.Hour)
	if a := ask(r, back); a.Code != "" {
		t.Errorf("the first renewal of the next certificate: %+v", a.refusal)
	}
	if got := d.record(n.id.NodeID); !got.Asked.Equal(back) || got.Serials[0] != leaf.SerialNumber.Text(16) {
		t.Errorf("the record says that the Node asked at %s with %s", got.Asked, got.Serials[0])
	}
	if a := ask(r, back); a.Code != controlstream.CodeNoLeader {
		t.Errorf("the same again: %+v", a.refusal)
	}
}

// TestAskedIsNotRecordedBeforeRelays: a deployment whose Control Store version has no
// relays keeps the record of a Node as the release before writes it.
func TestAskedIsNotRecordedBeforeRelays(t *testing.T) {
	d := deploy(t, options{version: "0.6.0"})
	n := d.node(prod)
	csr := must(nodecert.Request(newKey(t)))(t)
	if a := d.leader.renews(n, csr, provenBy(t, n.key, csr, d.clk.Now())); a.Code != "" {
		t.Fatalf("the renewal: %+v", a.refusal)
	}
	if got := d.record(n.id.NodeID); len(got.Serials) != 2 || !got.Asked.IsZero() {
		t.Errorf("the record is %+v", got)
	}
}

// fedRelay deploys a relay of the Cluster prod with replicas, which share a feed.
func fedRelay(t *testing.T, replicas int) (*deployment, *revocationFeed, *replica) {
	t.Helper()
	f := newFeed()
	d := deploy(t, options{replicas: replicas, relays: [][]string{{prod}}, revocations: f})
	f.d = d
	return d, f, d.replicas[replicas]
}

// holding waits until the leader hears with the next reports that the Node of a
// stream holds a revocation sequence.
func (l *link) holding(seq uint64) {
	d := l.n.d
	d.t.Helper()
	l.sync()
	d.pass(1, l)
	d.hears(l.n, "the acknowledged revocations", func(st fleet.NodeStatus) bool { return st.RevocationSeq == seq })
}

// TestAckThroughARelay: the leader learns from the Node's own signature which
// revocations it holds, also the next leader, and on the Node's next stream.
func TestAckThroughARelay(t *testing.T) {
	d, f, r := fedRelay(t, 2)
	n := d.node(prod)
	l := n.open(r)
	f.revoke(2, 10)
	l.hold(l.revocation())
	l.holding(2)
	f.revoke(1, 10)
	l.hold(l.revocation())
	l.holding(3)
	good := func() {
		t.Helper()
		if got := d.leader.value(catalog.ControlFeedDroppedTotal, catalog.FeedDropAck); got != 0 {
			t.Errorf("%s dropped %v proofs", d.leader.id, got)
		}
	}
	good()

	d.lead(d.replicas[1])
	l.holding(3)

	d.clk.Advance(time.Second)
	next := n.open(r)
	d.hears(n, "the new stream", func(st fleet.NodeStatus) bool { return st.RevocationSeq == 0 })
	next.hold(next.revocation())
	next.holding(3)

	// With the key of the certificate that it renewed on its stream, as a Node signs
	// from then on.
	d.clk.Advance(renewPace)
	key := newKey(t)
	next.askRenewal(key)
	next.renewed(key)
	n.key = key
	f.revoke(1, 10)
	next.hold(next.revocation())
	next.holding(4)
	good()
}

// TestUnprovenAckOfARelay: a relay cannot make up which revocations a Node holds.
// Without a proof that is good, the leader goes by the last one that was.
func TestUnprovenAckOfARelay(t *testing.T) {
	d, f, r := fedRelay(t, 1)
	n, neighbor, revoked := d.node(prod), d.node(prod), d.node(prod)
	l := n.open(r)
	f.revoke(2, 10)
	l.hold(l.revocation())
	l.holding(2)
	ack := func(of *scripted, seq uint64) signed.Envelope {
		return *of.signs(signed.RevocationAck{Nonce: nonce(), Sequence: seq})
	}
	rev, dropped, current := uint64(1000), 0, r.status(n)
	current.LastSeen, current.ConnectedAt = time.Time{}, time.Time{}
	say := func(of *scripted, said uint64, proof *ackProof) uint64 {
		t.Helper()
		rev++
		v := of.connectedAs(func(v *nodeReport) { v.Rev, v.Status.RevocationSeq, v.Proof = rev, said, proof })
		if of == n {
			v.Status, v.Status.RevocationSeq = current, said
		}
		if a := r.reports([]nodeReport{v}, nil); a.Code != "" {
			t.Fatalf("the leader answers %+v", a)
		}
		return d.leader.known(of).RevocationSeq
	}
	if got := say(n, 9, nil); got != 2 {
		t.Errorf("without a proof the Node holds %d", got)
	}
	forged := &x509.Certificate{
		SerialNumber: n.cert.Leaf.SerialNumber, Subject: pkix.Name{CommonName: "node"}, URIs: n.cert.Leaf.URIs,
		NotBefore: d.clk.Now().Add(-time.Minute), NotAfter: d.clk.Now().Add(time.Hour), ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth},
	}
	selfSigned := must(x509.CreateCertificate(rand.Reader, forged, forged, &n.key.PublicKey, n.key))(t)
	stolen := newKey(t)
	unlisted := *n
	unlisted.key = stolen
	for name, p := range map[string]ackProof{
		"signed with another key":                     {Certificate: n.cert.Leaf.Raw, Ack: ack(neighbor, 9)},
		"the word of another Node":                    {Certificate: neighbor.cert.Leaf.Raw, Ack: ack(neighbor, 9)},
		"a certificate that the Node CA never signed": {Certificate: selfSigned, Ack: ack(n, 9)},
		"no certificate":                              {Certificate: []byte("x"), Ack: ack(n, 9)},
		"a certificate that is not on record":         {Certificate: n.issue(stolen).Leaf.Raw, Ack: ack(&unlisted, 9)},
		"the proof of a renewal":                      {Certificate: n.cert.Leaf.Raw, Ack: *provenBy(t, n.key, []byte("csr"), d.clk.Now())},
		"a large one":                                 {Certificate: n.cert.Leaf.Raw, Ack: *n.signs(map[string]any{"nonce": nonce(), "sequence": 9, "more": strings.Repeat("x", maxProof)})},
	} {
		dropped++
		if got := say(n, 9, &p); got != 2 {
			t.Errorf("%s: the Node holds %d", name, got)
		}
		d.leader.counts(float64(dropped), catalog.ControlFeedDroppedTotal, catalog.FeedDropAck)
	}
	good := ackProof{Certificate: n.cert.Leaf.Raw, Ack: ack(n, 5)}
	if got := say(n, 9, &good); got != 5 {
		t.Errorf("with a proof of 5 the Node holds %d", got)
	}
	if got := say(n, 3, nil); got != 3 {
		t.Errorf("a Node that lost entries holds %d", got)
	}
	if got := say(neighbor, 7, &ackProof{Certificate: neighbor.cert.Leaf.Raw, Ack: ack(neighbor, 7)}); got != 7 {
		t.Errorf("the neighbor holds %d", got)
	}
	// Of a Node that was revoked, and with a certificate that ended, nothing counts.
	if _, err := d.leader.s.Revoke(t.Context(), revoked.id.NodeID, auditRevoked); err != nil {
		t.Fatal(err)
	}
	if got := say(revoked, 7, &ackProof{Certificate: revoked.cert.Leaf.Raw, Ack: ack(revoked, 7)}); got != 0 {
		t.Errorf("a revoked Node holds %d", got)
	}
	d.clk.Advance(pki.NodeLifetime + time.Second)
	if got := say(n, 9, &ackProof{Certificate: n.cert.Leaf.Raw, Ack: ack(n, 9)}); got != 5 {
		t.Errorf("with a certificate that ended the Node holds %d", got)
	}
}

// TestProofsAreShownOnce: a regional relay sends the proof of an acknowledgment with
// the next report, again until a leader took it, and to the next leader, but not
// with every status: the leader verifies each one. A replica sends none.
func TestProofsAreShownOnce(t *testing.T) {
	clk := clocktest.New(testStart())
	proofs := func(reports []report) (n int) {
		t.Helper()
		for _, r := range reports {
			for _, v := range decoded[nodeReport](r.Nodes, func(err error) { t.Error(err) }) {
				if v.Proof != nil {
					n++
				}
			}
		}
		return n
	}
	proof := func(size int) *ackProof {
		return &ackProof{Certificate: bytes.Repeat([]byte{1}, size), Ack: signed.Envelope{Payload: []byte("{}"), KeyID: digestText, Signature: []byte("s")}}
	}
	acknowledge := func(l *local, s *session, seq uint64, size int) {
		l.prove(s, proof(size))
		l.update(s, true, func(st *fleet.NodeStatus) { st.RevocationSeq = seq })
	}
	l := newLocal(clk, true)
	s := enter(t, l, nodeOne)
	check := func(name string, want int) {
		t.Helper()
		if got := proofs(drain(t, l, true)); got != want {
			t.Errorf("%s: %d proofs, want %d", name, got, want)
		}
	}
	check("a stream without an acknowledgment", 0)
	acknowledge(l, s, 4, 500)
	if b, _, err := l.collect(false); err != nil || proofs([]report{b.report}) != 1 {
		t.Errorf("the report that reaches no leader has no proof, or %v", err)
	}
	check("the first acknowledgment", 1)
	l.update(s, true, func(st *fleet.NodeStatus) { st.Ready = true })
	l.beat(s, clk.Now(), nil)
	check("another change of the status", 0)
	acknowledge(l, s, 4, 500)
	check("the same sequence again", 0)
	l.resend()
	check("the next leader", 1)
	l.update(s, true, func(st *fleet.NodeStatus) { st.RevocationSeq = 2 })
	check("a Node that lost entries", 0)
	acknowledge(l, s, 5, 500)
	check("a later sequence", 1)
	acknowledge(l, s, 6, maxProof)
	if h := l.nodes[nodeOne]; !h.proof.fits() {
		t.Errorf("a proof with a certificate of %d bytes is kept", len(h.proof.Certificate))
	}
	drain(t, l, true)
	s = enter(t, l, nodeOne)
	check("a new stream", 0)
	acknowledge(l, s, 6, 500)
	check("the acknowledgment on it", 1)

	l = newLocal(clk, false)
	acknowledge(l, enter(t, l, nodeOne), 4, 500)
	check("a replica", 0)
}

// TestAckProofsOfOneReportAtATime: the leader verifies the signatures of a relay's
// reports one report after the other, and those of another relay beside them.
func TestAckProofsOfOneReportAtATime(t *testing.T) {
	d := deploy(t, options{relays: [][]string{{prod}, {prod}}})
	term, first, second := d.leader.s.term.Load(), d.replicas[1], d.replicas[2]
	n := d.node(prod)
	checks := term.checks(first.store.peer())
	checks.Lock()
	done := make(chan reportAnswer, 1)
	go func() { done <- first.reports([]nodeReport{n.connectedAs()}, nil) }()
	waitFor(t, "the report to be on its way", func() bool { return first.store.requests(kindReport) > first.store.answers(kindReport) })
	if a := second.reports([]nodeReport{d.node(prod).connectedAs()}, nil); a.Code != "" {
		t.Errorf("another relay is answered %+v", a)
	}
	if _, ok := d.leader.s.Node(n.id.NodeID); ok {
		t.Error("the report was taken while another one of the relay was verified")
	}
	checks.Unlock()
	if a := <-done; a.Code != "" {
		t.Errorf("the leader answers %+v", a)
	}
	if _, ok := d.leader.s.Node(n.id.NodeID); !ok {
		t.Error("the report was not taken afterwards")
	}
}
