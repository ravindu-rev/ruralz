// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package stream

import (
	"context"
	"crypto/ecdsa"
	"crypto/x509"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"time"

	"github.com/ravindu-rev/ruralz/internal/control/access"
	"github.com/ravindu-rev/ruralz/internal/control/audit"
	"github.com/ravindu-rev/ruralz/internal/control/fleet"
	"github.com/ravindu-rev/ruralz/internal/control/pki"
	"github.com/ravindu-rev/ruralz/internal/controlstore"
	"github.com/ravindu-rev/ruralz/internal/controlstream"
	"github.com/ravindu-rev/ruralz/internal/errcode"
	controlv1 "github.com/ravindu-rev/ruralz/internal/gen/proto/ruralz/control/v1"
	"github.com/ravindu-rev/ruralz/internal/nodecert"
	"github.com/ravindu-rev/ruralz/internal/signed"
	"github.com/ravindu-rev/ruralz/internal/telemetry/catalog"
)

// Renewal bounds (targets).
const (
	// renewPace spaces the renewals of one stream.
	renewPace = 10 * time.Second
	// maxSerials bounds the certificates a Node may hold at once.
	maxSerials = 8
)

// renewals is a stream's certificate renewal: one is under way at a time,
// and a newer request takes the place of the one that waits.
type renewals struct {
	asked  *renewMsg
	busy   bool
	next   time.Time
	answer *renewal
	// keys are the keys of the certificates issued on this stream, by key
	// ID, which the Node signs with from then on.
	keys map[string]*ecdsa.PublicKey
}

// renewal is the outcome of one renewal: its answer, the key of the
// certificate issued, and why the stream ends after a refusal of the Node's
// identity.
type renewal struct {
	response *controlv1.RenewResponse
	key      *ecdsa.PublicKey
	fatal    error
}

// ask notes a RenewRequest.
func (r *renewals) ask(m renewMsg) { r.asked = &m }

// took notes the outcome of the renewal under way.
func (r *renewals) took(o *renewal) {
	r.busy, r.answer = false, o
	if o.key == nil {
		return
	}
	if id, err := signed.KeyID(o.key); err == nil {
		// The Node signs with the newest certificate's key or, until it
		// persisted that one, with the key before it.
		if len(r.keys) > 1 {
			r.keys = nil
		}
		if r.keys == nil {
			r.keys = map[string]*ecdsa.PublicKey{}
		}
		r.keys[id] = o.key
	}
}

// sendRenewal answers a RenewRequest, and starts the one that waits: the
// leader issues the certificate while the stream goes on.
func (x *session) sendRenewal(ctx context.Context, now time.Time) (bool, error) {
	r := &x.renewals
	if o := r.answer; o != nil {
		r.answer = nil
		if err := x.send(&controlv1.StreamResponse{Message: &controlv1.StreamResponse_RenewResponse{RenewResponse: o.response}}); err != nil {
			return false, err
		}
		return true, o.fatal
	}
	if r.asked == nil || r.busy {
		return false, nil
	}
	if now.Before(r.next) {
		x.at(r.next)
		return false, nil
	}
	m := *r.asked
	r.asked, r.busy, r.next = nil, true, now.Add(renewPace)
	x.parts.Go(func() {
		o := x.s.renew(ctx, x.peer, m)
		x.mu.Lock()
		x.renewed = o
		x.mu.Unlock()
		x.wake()
	})
	return false, nil
}

// renewRequest is a renewal on its way to the leader.
type renewRequest struct {
	// Certificate is the leaf the stream was opened with, DER.
	Certificate []byte `json:"certificate"`
	CSR         []byte `json:"csr"`
	Source      string `json:"source"`
}

// renewAnswer is the leader's answer.
type renewAnswer struct {
	refusal
	Chain [][]byte `json:"chain,omitempty"`
	Index uint64   `json:"index,omitempty"`
}

// renew has the leader renew a Node's certificate. The answer waits until
// this replica applied the renewal, as the Node may dial it again at once
// with its new certificate.
func (s *Service) renew(ctx context.Context, p controlstream.Peer, m renewMsg) *renewal {
	var a renewAnswer
	err := s.ask(ctx, kindRenew, renewRequest{Certificate: p.Certificate.Raw, CSR: m.csr, Source: p.Source}, &a)
	if err == nil {
		err = a.err()
	}
	if err == nil {
		err = s.await(ctx, a.Index)
	}
	if err == nil {
		return &renewal{response: &controlv1.RenewResponse{CertificateChain: a.Chain}, key: m.key}
	}
	err = coded(err)
	code, detail := codeOf(err)
	o := &renewal{response: &controlv1.RenewResponse{Error: &controlv1.ErrorDetail{Code: code, Detail: detail}}}
	if code == controlstream.CodeIdentity {
		o.fatal = err
	}
	return o
}

// renew answers a replica's renewal on the leader: it admits the presented
// certificate as a stream does, issues the next one for the same Node, and
// commits it with its audit entry in one entry. The certificates older than
// the presented one, which the Node no longer uses, lose their validity.
func (t *term) renew(ctx context.Context, _ controlstore.PeerIdentity, payload json.RawMessage) (any, error) {
	var req renewRequest
	if err := json.Unmarshal(payload, &req); err != nil {
		return nil, fmt.Errorf("stream: a renewal: %w", err)
	}
	p, err := t.presented(req)
	if err != nil {
		return answerOf(err)
	}
	for attempt := 1; ; attempt++ {
		a, err := t.renewOnce(ctx, p, req.CSR)
		if errors.Is(err, controlstore.ErrRejected) && attempt < proposeAttempts {
			// The Node's record changed meanwhile, as by its revocation.
			continue
		}
		if err != nil {
			return answerOf(err)
		}
		return a, nil
	}
}

// answerOf returns the answer that carries a coded error, and any other
// error as it is.
func answerOf(err error) (any, error) {
	if code, _ := codeOf(err); code == "" {
		return nil, err
	}
	return refuse(err), nil
}

// presented verifies the certificate a renewal presents. The replica did so
// in the handshake; the leader takes nobody's word for an identity it
// extends.
func (t *term) presented(req renewRequest) (controlstream.Peer, error) {
	cert, err := x509.ParseCertificate(req.Certificate)
	if err != nil {
		return controlstream.Peer{}, errcode.Wrap(controlstream.CodeIdentity, err)
	}
	pool, err := t.s.o.CA.Pool(pki.KindNode)
	if err != nil {
		return controlstream.Peer{}, err
	}
	if _, err := cert.Verify(x509.VerifyOptions{Roots: pool, CurrentTime: t.s.clk.Now(), KeyUsages: []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth}}); err != nil {
		return controlstream.Peer{}, errcode.Wrap(controlstream.CodeIdentity, err)
	}
	id, err := nodecert.Of(cert)
	if err != nil {
		return controlstream.Peer{}, errcode.Wrap(controlstream.CodeIdentity, err)
	}
	return controlstream.Peer{Identity: id, Certificate: cert, Source: req.Source}, nil
}

// renewOnce reads the Node's record and commits its renewal, or fails with
// controlstore.ErrRejected when the record changed meanwhile.
func (t *term) renewOnce(ctx context.Context, p controlstream.Peer, csr []byte) (renewAnswer, error) {
	s := t.s
	var n fleet.Node
	var index uint64
	var refused error
	if err := s.o.Store.View(func(v controlstore.View) {
		if n, refused = Admit(v, p); refused == nil {
			index = modified(v, fleet.BucketNodes, p.NodeID)
		}
	}); err != nil {
		return renewAnswer{}, err
	}
	if refused != nil {
		return renewAnswer{}, refused
	}
	ca, err := s.o.CA.CA(pki.KindNode)
	if err != nil {
		return renewAnswer{}, err
	}
	cert, err := s.o.CA.IssueNode(csr, p.Identity)
	if err != nil {
		return renewAnswer{}, err
	}
	n.Serials, n.NotAfter = serials(n.Serials, p.Certificate.SerialNumber.Text(16), cert.SerialNumber.Text(16)), cert.NotAfter
	res, err := t.commitNode(ctx, n, fleet.Unchanged(index), nil, cert, audit.Entry{
		Time: s.clk.Now().UTC(), Actor: audit.Actor{Kind: audit.ActorNode, Name: n.ID}, Action: audit.ActionNodeEnrolled,
		Target: fmt.Sprintf("node %s of Cluster %s, certificate renewed", n.ID, n.Cluster),
		Source: p.Source, Result: audit.ResultSuccess,
	})
	if err != nil {
		return renewAnswer{}, err
	}
	s.log.InfoContext(ctx, "Node certificate renewed", slog.String(catalog.KeyNodeID, n.ID), slog.Time(catalog.KeyNotAfter, cert.NotAfter))
	return renewAnswer{Chain: [][]byte{cert.Raw, ca.Raw}, Index: res.Index}, nil
}

// serials returns the serials a Node may present after a renewal: the one it
// renewed with, those issued after it, and the new one, the newest
// maxSerials.
func serials(held []string, presented, issued string) []string {
	out := []string{presented}
	if i := slices.Index(held, presented); i >= 0 {
		out = slices.Clone(held[i:])
	}
	if out = append(out, issued); len(out) > maxSerials {
		out = slices.Delete(out, 1, len(out)-maxSerials+1)
	}
	return out
}

// Revoke revokes a Node on the leader: its record says so, which every
// replica acts on as it applies the entry, closing the Node's stream and
// refusing its certificates and their renewal, and which the revocation
// list of backups is read from. entry returns the audit entry, committed
// with it. A Node that is revoked already stays as it is, and one that does
// not exist is access.ErrNotFound.
func (s *Service) Revoke(ctx context.Context, id string, entry func(fleet.Node) ([]byte, error)) (fleet.Node, error) {
	for attempt := 1; ; attempt++ {
		n, err := s.revokeOnce(ctx, id, entry)
		if errors.Is(err, controlstore.ErrRejected) && attempt < proposeAttempts {
			continue
		}
		return n, err
	}
}

// revokeOnce reads a Node's record and commits its revocation.
func (s *Service) revokeOnce(ctx context.Context, id string, entry func(fleet.Node) ([]byte, error)) (fleet.Node, error) {
	var n fleet.Node
	var index uint64
	var ok bool
	var readErr error
	if err := s.o.Store.View(func(v controlstore.View) {
		n, index, ok, readErr = fleet.Get[fleet.Node](v, fleet.BucketNodes, id)
	}); err != nil {
		return fleet.Node{}, err
	}
	switch {
	case readErr != nil:
		return fleet.Node{}, readErr
	case !ok:
		return fleet.Node{}, fmt.Errorf("%w: Node %s", access.ErrNotFound, id)
	case !n.RevokedAt.IsZero():
		return n, nil
	}
	n.RevokedAt = s.clk.Now().UTC()
	put, err := fleet.Put(fleet.BucketNodes, id, n, fleet.Unchanged(index))
	if err != nil {
		return fleet.Node{}, err
	}
	raw, err := entry(n)
	if err != nil {
		return fleet.Node{}, err
	}
	if _, err := s.o.Store.Propose(ctx, controlstore.Proposal{Ops: []controlstore.Op{put, controlstore.AppendAudit{Entries: [][]byte{raw}}}}); err != nil {
		return fleet.Node{}, err
	}
	s.met.enrolled(resultRevoked, 1)
	return n, nil
}
