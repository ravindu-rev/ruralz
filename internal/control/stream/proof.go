// Copyright 2027 Revington
// SPDX-License-Identifier: Apache-2.0

package stream

import (
	"bytes"
	"crypto/ecdsa"
	"crypto/x509"
	"errors"
	"fmt"

	"github.com/ravindu-rev/ruralz/internal/controlstore"
	"github.com/ravindu-rev/ruralz/internal/controlstream"
	"github.com/ravindu-rev/ruralz/internal/signed"
	"github.com/ravindu-rev/ruralz/internal/telemetry/catalog"
)

// This file is what a Node signs itself, and how the leader sees that through a
// regional relay (docs/architecture/04-control-plane-and-gitops.md "What the leader
// takes from a relay").

// maxProof bounds the certificate and the signed object that show which revocations a
// Node holds (target), which is several times what they take.
const maxProof = 4 << 10

// ackProof shows that a Node acknowledged a RevocationUpdate: what it signed, and the
// certificate, DER, whose key signed it. A regional relay sends it along with each
// sequence that the leader has no proof of yet.
type ackProof struct {
	Certificate []byte          `json:"certificate"`
	Ack         signed.Envelope `json:"ack"`
}

// fits reports whether the proof is no larger than a report may carry.
func (p *ackProof) fits() bool {
	return len(p.Certificate)+len(p.Ack.Payload)+len(p.Ack.KeyID)+len(p.Ack.Signature) <= maxProof
}

// openWith verifies what a Node signed with the key of its certificate, and reads it
// into content.
func openWith(cert *x509.Certificate, env signed.Envelope, content any) error {
	if !small(env) {
		return fmt.Errorf("%w: it has %d bytes", signed.ErrContent, len(env.Payload)+len(env.Signature))
	}
	pub, ok := cert.PublicKey.(*ecdsa.PublicKey)
	if !ok {
		return signed.ErrKey
	}
	id, err := signed.KeyID(pub)
	if err != nil {
		return err
	}
	return signed.Open(env, map[string]*ecdsa.PublicKey{id: pub}, content)
}

// openAck verifies the signature of an Ack with the key of the Node's certificate, or
// of one that it was issued on this stream, and returns the sequence that it signs,
// and what shows that to the leader.
func (x *session) openAck(m ackMsg) (uint64, *ackProof, error) {
	if m.signature == nil {
		return 0, nil, errors.New("the Ack of a RevocationUpdate has no signature")
	}
	cert := x.peer.Certificate
	if renewed := x.renewals.issued[m.signature.KeyID]; renewed != nil {
		cert = renewed
	}
	var a signed.RevocationAck
	if err := openWith(cert, *m.signature, &a); err != nil {
		return 0, nil, err
	}
	if !bytes.Equal(a.Nonce, m.nonce) {
		return 0, nil, errors.New("the Ack signs another nonce than its own")
	}
	return a.Sequence, &ackProof{Certificate: cert.Raw, Ack: *m.signature}, nil
}

// prove keeps what shows that the Node of a stream acknowledged its revocations, for
// the next report. Only a regional relay has to show it.
func (l *local) prove(s *session, p *ackProof) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if h := l.nodes[s.peer.NodeID]; l.proves && h != nil && h.sess == s && p.fits() {
		h.proof = p
	}
}

// signers returns whose certificates the proofs of a relay's report carry, by their
// place in it: the ones that the Node CA issued and that are valid. The leader takes
// nobody's word for them, as in a renewal.
func (t *term) signers(nodes []nodeReport) map[int]controlstream.Peer {
	out := map[int]controlstream.Peer{}
	for i := range nodes {
		p := nodes[i].Proof
		if p == nil || !p.fits() {
			continue
		}
		if who, err := t.presented(p.Certificate); err == nil && who.NodeID == nodes[i].Status.NodeID {
			out[i] = who
		}
	}
	return out
}

// keepAdmitted leaves of the signers of a report those whose certificates the view
// admits, as it would a stream's: of an enrolled Node that is not revoked, with a
// serial that its record has.
func keepAdmitted(v controlstore.View, signers map[int]controlstream.Peer) {
	for i, who := range signers {
		if _, err := Admit(v, who); err != nil {
			delete(signers, i)
		}
	}
}

// acknowledges takes the sequence that the proof of a Node's status shows, 0 without a
// good one, and drops a proof that is not good.
func (t *term) acknowledges(from controlstore.PeerIdentity, n *nodeReport, signer controlstream.Peer, known bool) {
	if n.Proof == nil {
		return
	}
	var a signed.RevocationAck
	if !known || openWith(signer.Certificate, n.Proof.Ack, &a) != nil || a.Validate() != nil {
		t.drop(from, catalog.FeedDropAck, whyProof)
		return
	}
	n.acked = a.Sequence
}
