// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package control

import (
	"bytes"
	"cmp"
	"context"
	"crypto/ecdsa"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"slices"
	"sync"
	"sync/atomic"
	"time"

	"github.com/ravindu-rev/ruralz/internal/control/config"
	"github.com/ravindu-rev/ruralz/internal/control/conversion"
	"github.com/ravindu-rev/ruralz/internal/control/join"
	"github.com/ravindu-rev/ruralz/internal/control/pki"
	"github.com/ravindu-rev/ruralz/internal/control/replicadir"
	"github.com/ravindu-rev/ruralz/internal/controlstore"
	"github.com/ravindu-rev/ruralz/internal/controlstore/raft"
	"github.com/ravindu-rev/ruralz/internal/errcode"
	"github.com/ravindu-rev/ruralz/internal/telemetry/catalog"
)

// Status-forwarding kinds of a replica (docs/architecture/04-control-plane-and-gitops.md
// "Certificates and replica join"): a renewal of its certificates, and
// the audit entry of a process configuration it applied.
const (
	statusCertificates  = "certificates"
	statusConfigApplied = "configApplied"
)

// renewRetry is how long a failed renewal or leader step waits before
// the next try: the status report cadence.
const renewRetry = raft.ReportInterval

// credential is one TLS credential a listener serves; a renewal swaps it
// whole.
type credential struct {
	kind replicadir.Kind
	cur  atomic.Pointer[tls.Certificate]
	// supplied marks an operator-supplied 8090 credential, which is never
	// renewed.
	supplied bool
	// host is the name its certificate has when that is not the replica's
	// own, and issued is closed once there is one; the 8093 credential alone
	// has both.
	host   string
	issued chan struct{}
	once   sync.Once
}

// get returns the current certificate.
func (c *credential) get() (*tls.Certificate, error) {
	if p := c.cur.Load(); p != nil {
		return p, nil
	}
	return nil, fmt.Errorf("the %s certificate is not issued yet", c.kind)
}

// leaf returns the current leaf, nil before one is issued.
func (c *credential) leaf() *x509.Certificate {
	if p := c.cur.Load(); p != nil {
		return p.Leaf
	}
	return nil
}

// set installs a key and its chain, leaf first.
func (c *credential) set(key *ecdsa.PrivateKey, chain []*x509.Certificate) {
	cert := &tls.Certificate{PrivateKey: key, Leaf: chain[0]}
	for _, x := range chain {
		cert.Certificate = append(cert.Certificate, x.Raw)
	}
	c.cur.Store(cert)
	if c.issued != nil {
		c.once.Do(func() { close(c.issued) })
	}
}

// credentials are a replica's credentials and the CA pools that verify
// replicas and Nodes.
type credentials struct {
	dir               replicadir.Dir
	peer, server, api *credential
	// webhook is the 8093 credential, nil on a replica that serves no
	// conversion webhook.
	webhook            *credential
	peerPool, nodePool atomic.Pointer[x509.CertPool]
}

// loadCredentials loads what the data directory holds, and the operator's
// 8090 credential when process configuration names one. webhookHost is the
// name that the 8093 certificate has, "" on a replica that serves no
// conversion webhook.
func loadCredentials(dir replicadir.Dir, cfg *config.Config, webhookHost string) (*credentials, error) {
	c := &credentials{
		dir: dir, peer: &credential{kind: replicadir.Peer}, server: &credential{kind: replicadir.Server}, api: &credential{kind: replicadir.API},
	}
	for _, cred := range []*credential{c.peer, c.server} {
		if err := c.load(cred); err != nil {
			return nil, err
		}
	}
	if cfg.API.TLSCertFile != "" {
		pair, err := tls.LoadX509KeyPair(cfg.API.TLSCertFile, cfg.API.TLSKeyFile)
		if err != nil {
			return nil, fmt.Errorf("api.tlsCertFile and api.tlsKeyFile: %w", err)
		}
		c.api.supplied = true
		c.api.cur.Store(&pair)
	} else if err := c.load(c.api); err != nil {
		return nil, err
	}
	if webhookHost != "" {
		c.webhook = &credential{kind: replicadir.Webhook, host: webhookHost, issued: make(chan struct{})}
		if err := c.load(c.webhook); err != nil {
			return nil, err
		}
	}
	if ca, err := dir.PeerCA(); err == nil {
		c.setPool(&c.peerPool, ca)
	} else if !errors.Is(err, replicadir.ErrNoCertificate) {
		return nil, err
	}
	return c, nil
}

// load reads one credential; one without a certificate, or with one that has
// another name than it is to have, stays empty.
func (c *credentials) load(cred *credential) error {
	chain, err := c.dir.Chain(cred.kind)
	if errors.Is(err, replicadir.ErrNoCertificate) {
		return nil
	}
	if err != nil {
		return err
	}
	key, ok, err := c.dir.Key(cred.kind)
	if err != nil {
		return err
	}
	if pub, isEC := chain[0].PublicKey.(*ecdsa.PublicKey); !ok || !isEC || !pub.Equal(&key.PublicKey) {
		return fmt.Errorf("the %s certificate in %s does not certify its key", cred.kind, c.dir.Root)
	}
	if cred.host != "" && chain[0].VerifyHostname(cred.host) != nil {
		return nil //nolint:nilerr // the certificate of another host is replaced, as a missing one is.
	}
	cred.set(key, chain)
	return nil
}

// setPool installs a pool holding one CA.
func (c *credentials) setPool(p *atomic.Pointer[x509.CertPool], ca *x509.Certificate) {
	pool := x509.NewCertPool()
	pool.AddCert(ca)
	p.Store(pool)
}

// refreshPools takes the peer and Node CAs from the Control Store once
// it holds them; until then a joined replica keeps the peer CA join
// stored.
func (c *credentials) refreshPools(a *pki.Authority) {
	if ca, err := a.CA(pki.KindPeer); err == nil {
		c.setPool(&c.peerPool, ca)
	}
	if ca, err := a.CA(pki.KindNode); err == nil {
		c.setPool(&c.nodePool, ca)
	}
}

// pool returns a pool, empty before its CA is known, so nothing verifies.
func pool(p *atomic.Pointer[x509.CertPool]) *x509.CertPool {
	if v := p.Load(); v != nil {
		return v
	}
	return x509.NewCertPool()
}

// peerSource returns the 8092 credentials the Control Store serves.
func (c *credentials) peerSource() raft.TLSSource { return peerSource{c} }

// peerSource is the raft.TLSSource of a replica.
type peerSource struct{ c *credentials }

// Certificate returns the peer certificate.
func (p peerSource) Certificate() (*tls.Certificate, error) { return p.c.peer.get() }

// PeerCAs returns the peer CA pool.
func (p peerSource) PeerCAs() *x509.CertPool { return pool(&p.c.peerPool) }

// due returns the credentials to renew now, a missing one at once and an
// issued one from two thirds of its validity, and when the next falls
// due, zero when none will.
func (c *credentials) due(now time.Time) ([]replicadir.Kind, time.Time) {
	var kinds []replicadir.Kind
	var next time.Time
	for _, cred := range []*credential{c.peer, c.server, c.api, c.webhook} {
		if cred == nil || cred.supplied {
			continue
		}
		leaf := cred.leaf()
		if leaf == nil {
			kinds = append(kinds, cred.kind)
			continue
		}
		at := leaf.NotBefore.Add(leaf.NotAfter.Sub(leaf.NotBefore) * 2 / 3)
		if !now.Before(at) {
			kinds = append(kinds, cred.kind)
			continue
		}
		if next.IsZero() || at.Before(next) {
			next = at
		}
	}
	return kinds, next
}

// of returns the credential of a kind.
func (c *credentials) of(k replicadir.Kind) *credential {
	switch k {
	case replicadir.Peer:
		return c.peer
	case replicadir.Server:
		return c.server
	case replicadir.API:
		return c.api
	case replicadir.Webhook:
		return c.webhook
	}
	return nil
}

// certificatesRequest asks the leader for certificates: one CSR per
// credential to renew, each proving its key.
type certificatesRequest struct {
	Peer    []byte `json:"peer,omitempty"`
	Server  []byte `json:"server,omitempty"`
	API     []byte `json:"api,omitempty"`
	Webhook []byte `json:"webhook,omitempty"`
}

// certificatesAnswer holds the issued chains, leaf first, and the peer
// CA.
type certificatesAnswer struct {
	Peer    [][]byte `json:"peer,omitempty"`
	PeerCA  []byte   `json:"peerCa,omitempty"`
	Server  [][]byte `json:"server,omitempty"`
	API     [][]byte `json:"api,omitempty"`
	Webhook [][]byte `json:"webhook,omitempty"`
}

// addressOf returns a replica's peer address from the membership: a
// member's or a pending member's, empty when it is neither.
func (r *replica) addressOf(id string) string {
	if id == r.id {
		return r.advertise
	}
	var addr string
	_ = r.store.View(func(v controlstore.View) {
		for _, m := range v.Members() {
			if string(m.ServerID) == id {
				addr = m.Address
			}
		}
		if p, ok := v.PendingMember(controlstore.ServerID(id)); ok && addr == "" {
			addr = p.Address
		}
	})
	return addr
}

// issue issues the requested certificates for replica id, on the leader:
// the peer certificate names the replica and the address the membership
// records for it, the 8091 and 8090 certificates that address's host, and the
// 8093 certificate the webhook's Service of the deployment the address is of,
// never a name the replica asks for.
func (r *replica) issue(id string, req certificatesRequest) (certificatesAnswer, error) {
	address := r.addressOf(id)
	if address == "" {
		return certificatesAnswer{}, errcode.Errorf(join.CodeRefused, "server %s is neither a member nor pending", id)
	}
	host, err := pki.CheckAdvertise(address)
	if err != nil {
		return certificatesAnswer{}, err
	}
	webhook, ok := conversion.ServiceOf(address)
	if !ok && len(req.Webhook) > 0 {
		return certificatesAnswer{}, errcode.Errorf(join.CodeRefused, "no Service leads to the conversion webhook of a replica at %s, which is no address of the Helm chart", address)
	}
	var a certificatesAnswer
	if len(req.Peer) > 0 {
		leaf, err := r.ca.IssuePeer(req.Peer, id, address)
		if err != nil {
			return certificatesAnswer{}, err
		}
		ca, err := r.ca.CA(pki.KindPeer)
		if err != nil {
			return certificatesAnswer{}, err
		}
		a.Peer, a.PeerCA = [][]byte{leaf, ca.Raw}, ca.Raw
	}
	for _, s := range []struct {
		csr  []byte
		host string
		out  *[][]byte
	}{{req.Server, host, &a.Server}, {req.API, host, &a.API}, {req.Webhook, webhook.Host(), &a.Webhook}} {
		if len(s.csr) == 0 {
			continue
		}
		leaf, err := r.ca.IssueServer(s.csr, s.host)
		if err != nil {
			return certificatesAnswer{}, err
		}
		ca, err := r.ca.CA(pki.KindServer)
		if err != nil {
			return certificatesAnswer{}, err
		}
		*s.out = [][]byte{leaf, ca.Raw}
	}
	return a, nil
}

// handleStatus serves, on the leader, the status-forwarding kinds of the
// replicas.
func (r *replica) handleStatus(ctx context.Context, from controlstore.PeerIdentity, kind string, payload json.RawMessage) (json.RawMessage, error) {
	if !r.up.Load() {
		return nil, errcode.Errorf(controlstore.CodeNoLeader, "the leader is starting")
	}
	if from.Role != controlstore.RoleReplica {
		return nil, errcode.Errorf(join.CodeRefused, "status kind %q is a replica's", kind)
	}
	switch kind {
	case statusCertificates:
		var req certificatesRequest
		if err := decodeStrict(payload, &req); err != nil {
			return nil, errcode.Errorf(join.CodeRefused, "a malformed certificates request: %v", err)
		}
		a, err := r.issue(string(from.ServerID), req)
		if err != nil {
			return nil, err
		}
		return json.Marshal(a)
	case statusConfigApplied:
		var req configApplied
		if err := decodeStrict(payload, &req); err != nil {
			return nil, errcode.Errorf(join.CodeRefused, "a malformed configuration application: %v", err)
		}
		return nil, r.commitConfigAudit(ctx, string(from.ServerID), req.Digest)
	default:
		if h := r.serviceStatus(kind); h != nil {
			return h(ctx, from, payload)
		}
		return nil, errcode.Errorf(join.CodeRefused, "unknown status kind %q", kind)
	}
}

// decodeStrict decodes one JSON value, refusing unknown members.
func decodeStrict(b []byte, v any) error {
	dec := json.NewDecoder(bytes.NewReader(b))
	dec.DisallowUnknownFields()
	return dec.Decode(v)
}

// renew renews kinds: through the CA when this replica leads, else from
// the leader over the status class.
func (r *replica) renew(ctx context.Context, kinds []replicadir.Kind) error {
	var req certificatesRequest
	for _, k := range kinds {
		csr, err := r.dir.CSR(k)
		if err != nil {
			return err
		}
		switch k {
		case replicadir.Peer:
			req.Peer = csr
		case replicadir.Server:
			req.Server = csr
		case replicadir.API:
			req.API = csr
		case replicadir.Webhook:
			req.Webhook = csr
		}
	}
	var a certificatesAnswer
	if (leadership{r.store}).Leads() {
		var err error
		if a, err = r.issue(r.id, req); err != nil {
			return err
		}
	} else {
		payload, err := json.Marshal(req)
		if err != nil {
			return err
		}
		out, err := r.store.SendStatus(ctx, statusCertificates, payload)
		if err != nil {
			return err
		}
		if err := decodeStrict(out, &a); err != nil {
			return fmt.Errorf("the leader's certificates: %w", err)
		}
	}
	for _, k := range kinds {
		var chain [][]byte
		switch k {
		case replicadir.Peer:
			chain = a.Peer
		case replicadir.Server:
			chain = a.Server
		case replicadir.API:
			chain = a.API
		case replicadir.Webhook:
			chain = a.Webhook
		}
		if err := r.install(k, chain, a.PeerCA); err != nil {
			return err
		}
	}
	return nil
}

// renewEach renews kinds and reports whether each is renewed. The 8093
// certificate has a request of its own: a leader of a release that knows no
// such certificate refuses all of the request that asks for one, and the other
// certificates do not wait for the end of an upgrade.
func (r *replica) renewEach(ctx context.Context, kinds []replicadir.Kind) bool {
	all := true
	if own := slices.DeleteFunc(slices.Clone(kinds), func(k replicadir.Kind) bool { return k == replicadir.Webhook }); len(own) > 0 {
		all = r.tryRenew(ctx, own...)
	}
	if slices.Contains(kinds, replicadir.Webhook) && ctx.Err() == nil {
		all = r.tryRenew(ctx, replicadir.Webhook) && all
	}
	return all
}

// tryRenew renews kinds in one request, and logs why when it does not.
func (r *replica) tryRenew(ctx context.Context, kinds ...replicadir.Kind) bool {
	err := r.renew(ctx, kinds)
	if err == nil || ctx.Err() != nil {
		return err == nil
	}
	lvl := slog.LevelWarn
	if controlstore.CodeOf(err) == controlstore.CodeNoLeader || errors.Is(err, pki.ErrNoCA) ||
		slices.Contains(kinds, replicadir.Webhook) && r.leaderIsEarlier() {
		lvl = slog.LevelDebug
	}
	r.log.Log(ctx, lvl, "certificate renewal failed", slog.String(catalog.KeyError, err.Error()))
	return false
}

// leaderIsEarlier reports whether the leader is of an earlier release than
// this replica, as while an upgrade restarts one replica after the other.
func (r *replica) leaderIsEarlier() bool {
	leader, _ := r.store.Leader()
	var report controlstore.ReplicaReport
	if err := r.store.View(func(v controlstore.View) { report = v.Reports()[leader] }); err != nil {
		return false
	}
	theirs, err := controlstore.ParseVersion(report.BinaryVersion)
	if err != nil {
		return false
	}
	ours, err := controlstore.ParseVersion(r.version)
	return err == nil && theirs.Compare(ours) < 0
}

// install stores an issued chain, checks it names this replica, and
// serves it.
func (r *replica) install(k replicadir.Kind, chain [][]byte, peerCA []byte) error {
	if len(chain) == 0 {
		return fmt.Errorf("the leader issued no %s certificate", k)
	}
	certs := make([]*x509.Certificate, len(chain))
	for i, der := range chain {
		c, err := x509.ParseCertificate(der)
		if err != nil {
			return fmt.Errorf("the issued %s certificate: %w", k, err)
		}
		certs[i] = c
	}
	if k == replicadir.Peer {
		if err := checkPeerLeaf(certs[0], r.id, r.host); err != nil {
			return fmt.Errorf("the issued peer certificate: %w", err)
		}
		ca, err := x509.ParseCertificate(peerCA)
		if err != nil {
			return fmt.Errorf("the issued peer CA: %w", err)
		}
		if err := r.dir.WritePeerCA(ca); err != nil {
			return err
		}
		r.creds.setPool(&r.creds.peerPool, ca)
	} else if err := certs[0].VerifyHostname(cmp.Or(r.creds.of(k).host, r.host)); err != nil {
		return fmt.Errorf("the issued %s certificate: %w", k, err)
	}
	if err := r.dir.WriteChain(k, chain); err != nil {
		return err
	}
	key, _, err := r.dir.Key(k)
	if err != nil {
		return err
	}
	r.creds.of(k).set(key, certs)
	r.log.Info("certificate issued", slog.String(catalog.KeyCredential, string(k)), slog.Time(catalog.KeyNotAfter, certs[0].NotAfter))
	return nil
}

// renewLoop keeps the credentials issued: a missing one at once, an
// issued one from two thirds of its validity, retrying a failure at the
// status report cadence or when kicked.
func (r *replica) renewLoop(ctx context.Context) {
	for {
		r.creds.refreshPools(r.ca)
		kinds, next := r.creds.due(r.clk.Now())
		var t interface {
			C() <-chan time.Time
			Stop() bool
		}
		switch {
		case len(kinds) > 0:
			if r.renewEach(ctx, kinds) {
				continue
			}
			if ctx.Err() != nil {
				return
			}
			t = r.clk.NewTimer(renewRetry)
		case !next.IsZero():
			t = r.clk.NewTimerAt(next)
		}
		var fire <-chan time.Time
		if t != nil {
			fire = t.C()
		}
		select {
		case <-ctx.Done():
			if t != nil {
				t.Stop()
			}
			return
		case <-fire:
		case <-r.renewKick:
			if t != nil {
				t.Stop()
			}
		}
	}
}

// checkPeerLeaf checks that a peer certificate names exactly the replica
// URI of id and the advertised host.
func checkPeerLeaf(leaf *x509.Certificate, id, host string) error {
	want := pki.PeerURI(id).String()
	if len(leaf.URIs) != 1 || leaf.URIs[0].String() != want {
		return fmt.Errorf("it names %v, not %s", leaf.URIs, want)
	}
	if ip := net.ParseIP(host); ip != nil {
		if !slices.ContainsFunc(leaf.IPAddresses, ip.Equal) {
			return fmt.Errorf("it does not name %s", host)
		}
		return nil
	}
	if !slices.Contains(leaf.DNSNames, host) {
		return fmt.Errorf("it does not name %s", host)
	}
	return nil
}
