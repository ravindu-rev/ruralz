// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package stream

import (
	"context"
	"crypto/ecdsa"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"crypto/x509"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"time"

	"github.com/ravindu-rev/ruralz/internal/capin"
	"github.com/ravindu-rev/ruralz/internal/control/access"
	"github.com/ravindu-rev/ruralz/internal/control/audit"
	"github.com/ravindu-rev/ruralz/internal/control/fleet"
	"github.com/ravindu-rev/ruralz/internal/control/pki"
	"github.com/ravindu-rev/ruralz/internal/controlstore"
	"github.com/ravindu-rev/ruralz/internal/controlstream"
	"github.com/ravindu-rev/ruralz/internal/enrollcred"
	"github.com/ravindu-rev/ruralz/internal/enrolltoken"
	"github.com/ravindu-rev/ruralz/internal/errcode"
	controlv1 "github.com/ravindu-rev/ruralz/internal/gen/proto/ruralz/control/v1"
	"github.com/ravindu-rev/ruralz/internal/nodecert"
	"github.com/ravindu-rev/ruralz/internal/signed"
	"github.com/ravindu-rev/ruralz/internal/telemetry/catalog"
	"github.com/ravindu-rev/ruralz/internal/ulid"
)

// CodeKeyUnavailable is RZ-CP-014: no usable online key, or no trust root
// and anchor set yet.
const CodeKeyUnavailable = "RZ-CP-014"

// Enrollment bounds (targets).
const (
	// TokenLifetime is how long an Enrollment token admits a Node.
	TokenLifetime = time.Hour
	// maxForwards bounds the Enroll requests one replica has with the
	// leader.
	maxForwards = 64
	// catchUp is how long a replica waits for its own Control Store to
	// apply what a Node it answers already knows.
	catchUp = 5 * time.Second
	// proposeAttempts is how often the leader reads again and proposes
	// again after another entry changed a record it wrote.
	proposeAttempts = 4
	// capacityAge is how long the leader counts a Cluster's Nodes from its
	// own additions before it counts the records again, and capacityFloor
	// the least time between two counts that refuse a Node.
	capacityAge   = time.Minute
	capacityFloor = time.Second
)

// tokenRefused is the one text of a refused token, whatever was wrong with
// it: the caller proves nothing by telling which.
const tokenRefused = "the Enrollment token is not valid, expired or used"

// tokenHash returns the hexadecimal SHA-256 of a token's text.
func tokenHash(text string) string {
	sum := sha256.Sum256([]byte(strings.TrimSpace(text)))
	return hex.EncodeToString(sum[:])
}

// MintRequest asks for an Enrollment token.
type MintRequest struct {
	Cluster string
	// Audit returns the audit entry of the minted token.
	Audit func(t enrolltoken.Token) ([]byte, error)
}

// Mint issues a one-time Enrollment token for a Cluster, on the leader. It
// is stored hashed and commits with its audit entry; its text, which only
// the caller sees, pins the 8091 server CA and the newest trust root. A
// Cluster that minted its quota within the last hour, or holds as many
// Nodes as its cap allows, is refused with RZ-CP-010, and a deployment
// without a trust root and an anchor set with RZ-CP-014, as a Node could
// verify nothing it is sent. A Cluster no definition names is
// access.ErrNotFound.
func (s *Service) Mint(ctx context.Context, m MintRequest) (string, enrolltoken.Token, error) {
	t := s.term.Load()
	if t == nil {
		return "", enrolltoken.Token{}, errcode.Errorf(controlstream.CodeNoLeader, "this replica does not lead")
	}
	t.minting.Lock()
	defer t.minting.Unlock()
	now := s.clk.Now().UTC()
	limits := s.o.Limits()
	var tr *trust
	var defined, gone bool
	var minted []time.Time
	var readErr error
	if err := s.o.Store.View(func(v controlstore.View) {
		if gone, readErr = Retired(v); readErr != nil || gone {
			return
		}
		if tr, readErr = s.states.trustOf(v); readErr != nil {
			return
		}
		_, defined = v.Record(fleet.BucketClusters, m.Cluster)
		var recs []fleet.EnrollmentToken
		if recs, readErr = fleet.List[fleet.EnrollmentToken](v, fleet.BucketEnrollmentTokens, ""); readErr != nil {
			return
		}
		for _, r := range recs {
			if r.Cluster == m.Cluster && now.Sub(r.IssuedAt) < time.Hour {
				minted = append(minted, r.IssuedAt)
			}
		}
	}); err != nil {
		return "", enrolltoken.Token{}, err
	}
	switch {
	case readErr != nil:
		return "", enrolltoken.Token{}, readErr
	case gone:
		return "", enrolltoken.Token{}, errcode.Wrap(controlstream.CodeNoLeader, errRetired)
	case !defined:
		return "", enrolltoken.Token{}, fmt.Errorf("%w: Cluster %s", access.ErrNotFound, m.Cluster)
	case tr == nil:
		return "", enrolltoken.Token{}, errcode.Errorf(CodeKeyUnavailable, "no trust root and anchor set yet: upload an anchor set first")
	}
	if quota := limits.MintingQuota(m.Cluster); len(minted) >= quota {
		// IDs sort by time, so the first is the one that frees a place.
		return "", enrolltoken.Token{}, shedError(minted[len(minted)-quota].Add(time.Hour).Sub(now), "Cluster %s minted its quota of %d Enrollment tokens within the last hour", m.Cluster, quota)
	}
	if limit := limits.NodeCap(m.Cluster); !t.capacity.room(m.Cluster, limit) {
		return "", enrolltoken.Token{}, fullError(m.Cluster, limit)
	}
	id, err := ulid.New(now, rand.Reader)
	if err != nil {
		return "", enrolltoken.Token{}, err
	}
	tok := enrolltoken.Token{
		ID: id.String(), Secret: make([]byte, enrolltoken.SecretBytes), Cluster: m.Cluster,
		ServerCA: capin.Fingerprint(tr.serverCA), TrustRoot: capin.Fingerprint(tr.newestRoot),
		Expires: now.Add(TokenLifetime).Truncate(time.Second),
	}
	if _, err := rand.Read(tok.Secret); err != nil {
		return "", enrolltoken.Token{}, err
	}
	text, err := tok.Encode()
	if err != nil {
		return "", enrolltoken.Token{}, err
	}
	put, err := fleet.Put(fleet.BucketEnrollmentTokens, tok.ID, fleet.EnrollmentToken{
		ID: tok.ID, Cluster: tok.Cluster, Hash: tokenHash(text), IssuedAt: now, Expires: tok.Expires,
	}, controlstore.Cond{Absent: true})
	if err != nil {
		return "", enrolltoken.Token{}, err
	}
	entry, err := m.Audit(tok)
	if err != nil {
		return "", enrolltoken.Token{}, err
	}
	if _, err := s.o.Store.Propose(ctx, controlstore.Proposal{Ops: []controlstore.Op{put, controlstore.AppendAudit{Entries: [][]byte{entry}}}}); err != nil {
		return "", enrolltoken.Token{}, fmt.Errorf("stream: mint an Enrollment token: %w", err)
	}
	return text, tok, nil
}

// RetryError is an RZ-CP-010, Err, that says when to ask again.
type RetryError struct {
	After time.Duration
	Err   error
}

// Error returns the error's text.
func (e *RetryError) Error() string { return e.Err.Error() }

// Unwrap returns the coded error.
func (e *RetryError) Unwrap() error { return e.Err }

// shedError returns an RZ-CP-010 to retry after a duration.
func shedError(after time.Duration, format string, args ...any) error {
	return &RetryError{After: max(time.Second, after), Err: errcode.Errorf(controlstream.CodeShed, format, args...)}
}

// fullError refuses a token, minted or presented, of a Cluster at its Node
// cap, which has room again once the cap rises or a Node leaves.
func fullError(cluster string, limit int) error {
	return shedError(capacityAge, "Cluster %s holds as many Nodes as its cap of %d allows", cluster, limit)
}

// enrollRequest is an Enroll request on its way to the leader. The
// receiving replica checked its form and has the claim of its one token: of
// an Enrollment token, which the leader checks since only it can consume it,
// or of a service account token, which the replica verified.
type enrollRequest struct {
	Token   *tokenClaim   `json:"token,omitempty"`
	Account *accountClaim `json:"account,omitempty"`
	NodeID  string        `json:"nodeId"`
	CSR     []byte        `json:"csr"`
	Source  string        `json:"source"`
}

// cluster returns the Cluster the request's token names, "" without one.
func (r enrollRequest) cluster() string {
	switch {
	case r.Token != nil:
		return r.Token.Cluster
	case r.Account != nil:
		return r.Account.Cluster
	default:
		return ""
	}
}

// tokenClaim names a one-time token and carries the hash of its text, so
// the token itself never leaves the replica it was presented to.
type tokenClaim struct {
	ID      string `json:"id"`
	Cluster string `json:"cluster"`
	Hash    string `json:"hash"`
}

// enrollAnswer is the leader's answer.
type enrollAnswer struct {
	refusal
	// Kept marks the RZ-CP-001 of a leader of an earlier release for a good
	// token at the Node cap: the token was not used.
	Kept        bool     `json:"kept,omitempty"`
	Cluster     string   `json:"cluster,omitempty"`
	Environment string   `json:"environment,omitempty"`
	Chain       [][]byte `json:"chain,omitempty"`
	// Index is the log index the enrollment committed at.
	Index uint64 `json:"index,omitempty"`
}

// Enroll redeems a token for a Node without a certificate
// (docs/architecture/04-control-plane-and-gitops.md "Enrollment and
// mTLS"). Any replica takes the request, applies the limits of its source
// and Cluster and has the leader admit the Node; the answer's trust
// material comes from the replica's own Control Store, once that holds the
// enrollment, so the Node's first Hello to it finds the Node enrolled.
func (s *Service) Enroll(ctx context.Context, source string, req *controlv1.EnrollRequest) (*controlv1.EnrollResponse, error) {
	if err := s.serving(); err != nil {
		return nil, err
	}
	forward, key, err := s.claim(ctx, source, req)
	if err != nil {
		if c, _ := codeOf(err); c != controlstream.CodeNoLeader {
			s.local.refuse()
		}
		return nil, err
	}
	select {
	case s.forwards <- struct{}{}:
		defer func() { <-s.forwards }()
	default:
		s.local.refuse()
		return nil, shedError(time.Second, "the replica forwards as many Enroll requests as it may")
	}
	var a enrollAnswer
	if err := s.ask(ctx, kindEnroll, forward, &a); err != nil {
		return nil, coded(err)
	}
	if a.Kept {
		return nil, shedError(capacityAge, "%s", a.Detail)
	}
	if err := a.err(); err != nil {
		if a.Code == controlstream.CodeToken {
			s.sources.fail(key)
		}
		return nil, err
	}
	if err := s.await(ctx, a.Index); err != nil {
		return nil, err
	}
	var tr *trust
	var trustErr error
	if err := s.o.Store.View(func(v controlstore.View) { tr, trustErr = s.states.trustOf(v) }); err != nil {
		return nil, err
	}
	switch {
	case trustErr != nil:
		return nil, trustErr
	case tr == nil:
		return nil, errcode.Wrap(controlstream.CodeNoLeader, errBehind)
	}
	return &controlv1.EnrollResponse{
		Cluster: a.Cluster, Environment: a.Environment, CertificateChain: a.Chain,
		ServerCa: tr.serverCA, TrustRoot: tr.root, RootLinks: tr.links, AnchorSet: tr.anchorSet, RetirementRecords: tr.retired,
	}, nil
}

// claim checks what of an Enroll request the replica that takes it can: the
// limits of its source and Cluster, its form, and the token of a service
// account. It returns the request for the leader, which holds no token, and
// the key its failures count for.
func (s *Service) claim(ctx context.Context, source string, req *controlv1.EnrollRequest) (enrollRequest, sourceKey, error) {
	out := enrollRequest{NodeID: req.GetNodeId(), CSR: req.GetCsr(), Source: source}
	text, cluster := req.GetToken(), ""
	account := s.o.Accounts != nil && enrollcred.IsServiceAccountToken(text)
	if account {
		cluster = s.o.Accounts.Cluster(text)
	} else if tok, err := enrolltoken.Parse(text); err == nil {
		out.Token = &tokenClaim{ID: tok.ID, Cluster: tok.Cluster, Hash: tokenHash(text)}
		cluster = tok.Cluster
	}
	named := cluster
	covered, defined := s.knows(cluster)
	if !defined {
		cluster = ""
	}
	key := keyOf(source, cluster)
	if after, ok := s.sources.take(key); !ok {
		return enrollRequest{}, key, shedError(after, "too many Enroll requests from %s; retry in %s", key.from, after.Round(time.Second))
	}
	if !account && out.Token == nil {
		s.sources.fail(key)
		return enrollRequest{}, key, errcode.Errorf(controlstream.CodeToken, tokenRefused)
	}
	if named != "" && !covered {
		// The token may be good: the Node keeps it for another address.
		return enrollRequest{}, key, errUnserved(named)
	}
	if _, err := ulid.Parse(req.GetNodeId()); err != nil {
		return enrollRequest{}, key, errcode.Errorf(controlstream.CodeToken, "the node.id %q is not a ULID", clean(req.GetNodeId(), 64))
	}
	if _, err := nodecert.CheckRequest(req.GetCsr()); err != nil {
		return enrollRequest{}, key, errcode.Wrap(controlstream.CodeToken, err)
	}
	if account {
		var err error
		if out.Account, err = s.account(ctx, key, source, text); err != nil {
			return enrollRequest{}, key, err
		}
	}
	return out, key, nil
}

// knows reports whether this replica's state says what there is of a Cluster, as
// that of a regional relay does of its own Clusters alone, and whether it defines
// it. Where the state does not read, the leader finds out.
func (s *Service) knows(cluster string) (covered, defined bool) {
	covered = true
	_ = s.o.Store.View(func(v controlstore.View) {
		covered = v.Covers(cluster)
		_, defined = v.Record(fleet.BucketClusters, cluster)
	})
	return covered, defined
}

// await waits until this replica applied index, up to catchUp: a replica
// further behind than that answers with what it has, as the Node retries a
// Hello refused with RZ-CP-004.
func (s *Service) await(ctx context.Context, index uint64) error {
	limit := s.clk.NewTimer(catchUp)
	defer limit.Stop()
	for {
		changed := s.o.Store.Changed()
		var at uint64
		if err := s.o.Store.View(func(v controlstore.View) { at = v.Index() }); err != nil {
			return err
		}
		if at >= index {
			return nil
		}
		select {
		case <-changed:
		case <-limit.C():
			return nil
		case <-ctx.Done():
			return ctx.Err()
		}
	}
}

// admitted is what a verified token admits: a Node into a Cluster, by an
// admission the Node's record names and the audit log says by whom.
type admitted struct {
	cluster, admission, by string
	// source names the request's source address in the audit log; nil names
	// it alone.
	source func(address string) string
	// consume returns the ops that use the token up for a certificate, none
	// for a token that is not one-time.
	consume func(certificate []byte) ([]controlstore.Op, error)
	// again is the certificate a repeated request is given once more.
	again *x509.Certificate
	// kept says that the Node's record keeps the certificate for that.
	kept bool
	// enrolled is the Node, last modified at index, whose repeated request is
	// issued another certificate, as its record does not hold the first one; nil
	// for any other.
	enrolled *fleet.Node
	index    uint64
}

// admission verifies the token of an Enroll request against a view.
func (t *term) admission(v controlstore.View, req enrollRequest, key *ecdsa.PublicKey, now time.Time) (admitted, error) {
	switch {
	case req.Token != nil:
		return admitToken(v, *req.Token, req.NodeID, key, now)
	case req.Account != nil:
		return admitAccount(v, *req.Account, req.NodeID, key, now)
	default:
		return admitted{}, errcode.Errorf(controlstream.CodeToken, tokenRefused)
	}
}

// admitToken verifies a one-time Enrollment token.
func admitToken(v controlstore.View, c tokenClaim, nodeID string, key *ecdsa.PublicKey, now time.Time) (admitted, error) {
	refused := errcode.Errorf(controlstream.CodeToken, tokenRefused)
	rec, index, ok, err := fleet.Get[fleet.EnrollmentToken](v, fleet.BucketEnrollmentTokens, c.ID)
	if err != nil {
		return admitted{}, err
	}
	if !ok || subtle.ConstantTimeCompare([]byte(rec.Hash), []byte(c.Hash)) != 1 || rec.Cluster != c.Cluster || !now.Before(rec.Expires) {
		return admitted{}, refused
	}
	out := admitted{cluster: rec.Cluster, admission: rec.ID, by: "Enrollment token " + rec.ID}
	if !rec.UsedAt.IsZero() {
		// The answer may have been lost: the Node that used the token gets
		// the same certificate again for the same key, and nobody else does.
		cert, err := x509.ParseCertificate(rec.Certificate)
		if err != nil {
			return admitted{}, fmt.Errorf("stream: the certificate of Enrollment token %s: %w", rec.ID, err)
		}
		n, _, ok, err := fleet.Get[fleet.Node](v, fleet.BucketNodes, nodeID)
		if err != nil {
			return admitted{}, err
		}
		admissible, err := Admissible(v, now)
		if err != nil {
			return admitted{}, err
		}
		if !ok || rec.NodeID != nodeID || !admissible(n) || !key.Equal(cert.PublicKey) {
			return admitted{}, refused
		}
		out.again = cert
		return out, nil
	}
	out.consume = func(certificate []byte) ([]controlstore.Op, error) {
		rec.UsedAt, rec.NodeID, rec.Certificate = now, nodeID, certificate
		put, err := fleet.Put(fleet.BucketEnrollmentTokens, rec.ID, rec, fleet.Unchanged(index))
		return []controlstore.Op{put}, err
	}
	return out, nil
}

// enroll answers an Enroll request on the leader, which a replica or a regional
// relay passed on: it verifies the token, issues the Node's certificate, and commits
// the token's use, the Node's record and the audit entry in one entry.
func (t *term) enroll(ctx context.Context, from controlstore.PeerIdentity, payload json.RawMessage) (any, error) {
	var req enrollRequest
	if err := json.Unmarshal(payload, &req); err != nil {
		return nil, fmt.Errorf("stream: an Enroll request: %w", err)
	}
	if relayed(from) {
		if err := req.fromRelay(); err != nil {
			t.s.met.enrolled(resultRejected, 1)
			t.dropRefused(from, catalog.FeedDropEnroll, err)
			return refusalOf(err), nil
		}
	}
	pub, err := nodecert.CheckRequest(req.CSR)
	if err != nil {
		return nil, err
	}
	cluster := req.cluster()
	if _, defined := t.s.knows(cluster); !defined {
		cluster = ""
	}
	key, limits := keyOf(req.Source, cluster), t.limits(from)
	if d := limits.locked(key); d > 0 {
		t.s.met.enrolled(resultRejected, 1)
		return refusalOf(shedError(d, "Enroll is locked for %s for %s after %d rejected tokens", key.from, d.Round(time.Second), lockFailures)), nil
	}
	a, err := t.redeem(ctx, from, req, pub)
	if err == nil {
		return a, nil
	}
	t.s.met.enrolled(resultRejected, 1)
	t.dropRefused(from, catalog.FeedDropEnroll, err)
	code, _ := codeOf(err)
	if code == "" {
		return nil, err
	}
	if code == controlstream.CodeToken {
		limits.fail(key)
	}
	return refusalOf(err), nil
}

// redeem admits a Node with the token of a request that from passed on.
func (t *term) redeem(ctx context.Context, from controlstore.PeerIdentity, req enrollRequest, pub *ecdsa.PublicKey) (enrollAnswer, error) {
	for attempt := 1; ; attempt++ {
		a, err := t.redeemOnce(ctx, from, req, pub)
		if errors.Is(err, controlstore.ErrRejected) && attempt < proposeAttempts {
			// Another entry used the token, took the node.id or removed the relay:
			// what is committed now decides.
			continue
		}
		return a, err
	}
}

// redeemOnce reads what the token admits and commits the enrollment, or
// fails with controlstore.ErrRejected when a record changed meanwhile.
func (t *term) redeemOnce(ctx context.Context, from controlstore.PeerIdentity, req enrollRequest, pub *ecdsa.PublicKey) (enrollAnswer, error) {
	s := t.s
	now := s.clk.Now().UTC()
	var ad admitted
	var w word
	var env string
	var index uint64
	var refused error
	if err := s.o.Store.View(func(v controlstore.View) {
		index = v.Index()
		gone, err := Retired(v)
		if err != nil {
			refused = err
			return
		}
		if gone {
			refused = errcode.Wrap(controlstream.CodeNoLeader, errRetired)
			return
		}
		if ad, refused = t.admission(v, req, pub, now); refused != nil {
			return
		}
		w = wordOf(v, from)
		if refused = t.takes(w, req, ad.cluster); refused != nil {
			return
		}
		c, _, ok, err := fleet.Get[fleet.Cluster](v, fleet.BucketClusters, ad.cluster)
		switch {
		case err != nil:
			refused = err
			return
		case !ok:
			// The token is good, and the Nodes of a Helm release start before
			// the operator defines their Cluster: they ask again.
			refused = errcode.Errorf(controlstream.CodeNoLeader, "Cluster %s is not defined", ad.cluster)
			return
		}
		env = c.Spec.Environment
		if ad.again != nil {
			return
		}
		if tr, err := s.states.trustOf(v); err != nil || tr == nil {
			refused = err
			if err == nil {
				refused = errcode.Errorf(controlstream.CodeNoLeader, "no anchor set is accepted yet")
			}
			return
		}
		if _, ok := v.Record(fleet.BucketNodes, req.NodeID); ok && ad.enrolled == nil {
			refused = errcode.Errorf(controlstream.CodeNodeTaken, "node.id %s is enrolled already", req.NodeID)
		}
	}); err != nil {
		return enrollAnswer{}, err
	}
	if refused != nil {
		return enrollAnswer{}, refused
	}
	ca, err := s.o.CA.CA(pki.KindNode)
	if err != nil {
		return enrollAnswer{}, err
	}
	a := enrollAnswer{Cluster: ad.cluster, Environment: env, Index: index}
	if ad.again != nil {
		a.Chain = [][]byte{ad.again.Raw, ca.Raw}
		return a, nil
	}
	keyID, err := signed.KeyID(pub)
	if err != nil {
		return enrollAnswer{}, err
	}
	rec, cond, release := fleet.Node{
		ID: req.NodeID, Cluster: ad.cluster, Environment: env, Admission: ad.admission, EnrolledAt: now, Key: keyID,
	}, controlstore.Cond{Absent: true}, func() {}
	if ad.enrolled != nil {
		rec, cond = *ad.enrolled, fleet.Unchanged(ad.index)
	} else {
		limit := s.o.Limits().NodeCap(ad.cluster)
		var ok bool
		if release, ok = t.capacity.reserve(ad.cluster, limit); !ok {
			return enrollAnswer{}, fullError(ad.cluster, limit)
		}
	}
	cert, err := s.o.CA.IssueNode(req.CSR, nodecert.Identity{Cluster: ad.cluster, NodeID: req.NodeID})
	if err != nil {
		release()
		return enrollAnswer{}, err
	}
	rec.Serials, rec.NotAfter = append(rec.Serials, cert.SerialNumber.Text(16)), cert.NotAfter
	if ad.kept {
		rec.Certificate = cert.Raw
	}
	source := req.Source
	if ad.source != nil {
		source = ad.source(source)
	}
	res, err := t.commitNode(ctx, w, rec, cond, ad.consume, cert, audit.Entry{
		Time: now, Actor: audit.Actor{Kind: audit.ActorNode, Name: rec.ID}, Action: audit.ActionNodeEnrolled,
		Target: fmt.Sprintf("node %s of Cluster %s, admitted by %s", rec.ID, rec.Cluster, ad.by),
		Source: w.source(source), Result: audit.ResultSuccess,
	})
	if err != nil {
		release()
		return enrollAnswer{}, err
	}
	s.met.enrolled(resultIssued, 1)
	s.log.InfoContext(ctx, "Node enrolled", slog.String(catalog.KeyNodeID, rec.ID), slog.String(catalog.KeyCluster, rec.Cluster))
	a.Chain, a.Index = [][]byte{cert.Raw, ca.Raw}, res.Index
	return a, nil
}

// commitNode commits a Node's record with the use of what admitted it and
// its audit entry, on the word of who passed the request on.
func (t *term) commitNode(ctx context.Context, w word, rec fleet.Node, cond controlstore.Cond, consume func([]byte) ([]controlstore.Op, error), cert *x509.Certificate, entry audit.Entry) (controlstore.Result, error) {
	ops := w.holds()
	if consume != nil {
		used, err := consume(cert.Raw)
		if err != nil {
			return controlstore.Result{}, err
		}
		ops = append(ops, used...)
	}
	put, err := fleet.Put(fleet.BucketNodes, rec.ID, rec, cond)
	if err != nil {
		return controlstore.Result{}, err
	}
	raw, err := entry.Encode()
	if err != nil {
		return controlstore.Result{}, err
	}
	return t.s.o.Store.Propose(ctx, controlstore.Proposal{Ops: append(ops, put, controlstore.AppendAudit{Entries: [][]byte{raw}})})
}
