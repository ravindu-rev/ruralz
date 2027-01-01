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
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/ravindu-rev/ruralz/internal/control/config"
	"github.com/ravindu-rev/ruralz/internal/control/deployment"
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
const renewRetry = controlstore.ReportInterval

// credential is one TLS credential a listener serves; a renewal swaps it
// whole.
type credential struct {
	kind replicadir.Kind
	cur  atomic.Pointer[tls.Certificate]
	// supplied marks an operator-supplied 8090 credential, which is never
	// renewed.
	supplied bool
	// host is the name its certificate has when that is not the replica's
	// own; the 8093 credential alone has one.
	host string
	// issued is closed once there is a certificate.
	issued chan struct{}
	once   sync.Once
	// others are names that its certificate is to have beside the replica's
	// own; the 8090 credential alone has any. unnamed tells that the current
	// one lacks some of them: it serves until the leader issues another.
	others  []string
	unnamed atomic.Bool
}

// newCredential returns a credential without a certificate.
func newCredential(kind replicadir.Kind) *credential {
	return &credential{kind: kind, issued: make(chan struct{})}
}

// apiNames returns what the 8090 certificate of a replica at this address
// names beside the address: for one of the Helm chart the Service that leads
// to 8090, and localhost, where kubectl port-forward serves it.
func apiNames(address string) []string {
	d, ok := deployment.Of(address)
	if !ok {
		return nil
	}
	return []string{d.API().Host(), "localhost"}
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

// lacks returns the first of the other names that the leaf of a chain does not
// hold though the CA behind it may certify the name, "" when it holds all.
func (c *credential) lacks(chain []*x509.Certificate) string {
	for _, name := range c.others {
		if chain[0].VerifyHostname(name) != nil && pki.Permits(chain[len(chain)-1], name) {
			return name
		}
	}
	return ""
}

// set installs a key and its chain, leaf first.
func (c *credential) set(key *ecdsa.PrivateKey, chain []*x509.Certificate) {
	cert := &tls.Certificate{PrivateKey: key, Leaf: chain[0]}
	for _, x := range chain {
		cert.Certificate = append(cert.Certificate, x.Raw)
	}
	c.unnamed.Store(c.lacks(chain) != "")
	c.serve(cert)
}

// serve has the handshakes use cert from now on.
func (c *credential) serve(cert *tls.Certificate) {
	c.cur.Store(cert)
	c.once.Do(func() { close(c.issued) })
}

// credentials are a replica's credentials and the CA pools that verify
// replicas and Nodes.
type credentials struct {
	dir         replicadir.Dir
	server, api *credential
	// peer is the 8092 credential, nil under the postgres driver, whose
	// replicas do not connect to one another.
	peer *credential
	// webhook is the 8093 credential, nil on a replica that serves no
	// conversion webhook.
	webhook            *credential
	peerPool, nodePool atomic.Pointer[x509.CertPool]
}

// loadCredentials loads what the data directory holds, and the operator's
// 8090 credential when process configuration names one. webhookHost is the
// name that the 8093 certificate has, "" on a replica that serves no
// conversion webhook, and names are the other names of the 8090 certificate.
func loadCredentials(dir replicadir.Dir, cfg *config.Config, webhookHost string, names ...string) (*credentials, error) {
	c := &credentials{dir: dir, server: newCredential(replicadir.Server), api: newCredential(replicadir.API)}
	c.api.others = names
	if err := c.load(c.server); err != nil {
		return nil, err
	}
	if cfg.ControlStore.Driver != config.DriverPostgres {
		c.peer = newCredential(replicadir.Peer)
		if err := c.load(c.peer); err != nil {
			return nil, err
		}
	}
	if cfg.API.TLSCertFile != "" {
		pair, err := tls.LoadX509KeyPair(cfg.API.TLSCertFile, cfg.API.TLSKeyFile)
		if err != nil {
			return nil, fmt.Errorf("api.tlsCertFile and api.tlsKeyFile: %w", err)
		}
		c.api.supplied = true
		c.api.serve(&pair)
	} else if err := c.load(c.api); err != nil {
		return nil, err
	}
	if webhookHost != "" {
		c.webhook = newCredential(replicadir.Webhook)
		c.webhook.host = webhookHost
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

// unissued says which of 8090 and 8091 has no certificate yet, so every
// handshake there fails; "" once both have one.
func (c *credentials) unissued() string {
	var ports []string
	for _, p := range []struct {
		port int
		cred *credential
	}{{PortAPI, c.api}, {PortStream, c.server}} {
		if !isClosed(p.cred.issued) {
			ports = append(ports, strconv.Itoa(p.port))
		}
	}
	if len(ports) == 0 {
		return ""
	}
	return "the leader has issued no certificate for " + strings.Join(ports, " and ") + " yet"
}

// renewAt returns when a leaf falls due, at two thirds of its validity.
func renewAt(leaf *x509.Certificate) time.Time {
	return leaf.NotBefore.Add(leaf.NotAfter.Sub(leaf.NotBefore) * 2 / 3)
}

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
		at := renewAt(leaf)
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
// records for it, the 8091 and 8090 certificates that address's host, the 8090
// certificate also what apiNames returns for the address, and the 8093
// certificate the webhook's Service of the deployment the address is of, never
// a name the replica asks for.
func (r *replica) issue(id string, req certificatesRequest) (certificatesAnswer, error) {
	address := r.addressOf(id)
	if address == "" {
		return certificatesAnswer{}, errcode.Errorf(join.CodeRefused, "server %s is neither a member nor pending", id)
	}
	host, err := pki.CheckAdvertise(address)
	if err != nil {
		return certificatesAnswer{}, err
	}
	d, ok := deployment.Of(address)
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
		csr    []byte
		host   string
		others []string
		out    *[][]byte
	}{{req.Server, host, nil, &a.Server}, {req.API, host, apiNames(address), &a.API}, {req.Webhook, d.Webhook().Host(), nil, &a.Webhook}} {
		if len(s.csr) == 0 {
			continue
		}
		leaf, err := r.ca.IssueServer(s.csr, s.host, s.others...)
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
		if errors.Is(err, pki.ErrNoCA) {
			// The leader sets the deployment up still, so the replica asks
			// again, as while there is no leader.
			return nil, errcode.Errorf(controlstore.CodeNoLeader, "the leader has no CA yet: %w", err)
		}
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
	order, known := r.leaderRelease()
	if controlstore.CodeOf(err) == controlstore.CodeNoLeader || errors.Is(err, pki.ErrNoCA) ||
		(slices.Contains(kinds, replicadir.Webhook) || errors.Is(err, errUnnamed)) && known && order < 0 {
		lvl = slog.LevelDebug
	}
	r.log.Log(ctx, lvl, "certificate renewal failed", slog.String(catalog.KeyError, err.Error()))
	return false
}

// errUnnamed refuses an 8090 certificate that lacks a name it is to have.
var errUnnamed = errors.New("the certificate does not name")

// toRenew returns the credentials to renew now, and when to look again, zero
// for never: those that fell due, and an 8090 certificate that lacks a name. A
// leader of an earlier release knows of no such name, so the replica asks for
// it once one of its own release or a later one leads.
func (r *replica) toRenew() ([]replicadir.Kind, time.Time) {
	now := r.clk.Now()
	kinds, next := r.creds.due(now)
	if !r.creds.api.unnamed.Load() || slices.Contains(kinds, replicadir.API) {
		return kinds, next
	}
	if order, known := r.leaderRelease(); known && order >= 0 {
		return append(kinds, replicadir.API), next
	}
	if again := now.Add(renewRetry); next.IsZero() || again.Before(next) {
		next = again
	}
	return kinds, next
}

// leaderRelease compares the release of the leader with this replica's: below
// zero for an earlier one, as while an upgrade restarts one replica after the
// other. It is known once the leader reported it.
func (r *replica) leaderRelease() (order int, known bool) {
	leader, _ := r.store.Leader()
	if string(leader) == r.id {
		return 0, true
	}
	var report controlstore.ReplicaReport
	if err := r.store.View(func(v controlstore.View) { report = v.Reports()[leader] }); err != nil {
		return 0, false
	}
	theirs, err := controlstore.ParseVersion(report.BinaryVersion)
	if err != nil {
		return 0, false
	}
	ours, err := controlstore.ParseVersion(r.version)
	return theirs.Compare(ours), err == nil
}

// install stores an issued chain, checks it names this replica, and
// serves it. One without a name that the credential is to have does not take
// the place of a certificate that is not due yet.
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
	} else {
		cred := r.creds.of(k)
		if err := certs[0].VerifyHostname(cmp.Or(cred.host, r.host)); err != nil {
			return fmt.Errorf("the issued %s certificate: %w", k, err)
		}
		if name, leaf := cred.lacks(certs), cred.leaf(); name != "" && leaf != nil && r.clk.Now().Before(renewAt(leaf)) {
			return fmt.Errorf("the issued %s certificate: %w %s", k, errUnnamed, name)
		}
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
// issued one from two thirds of its validity and one that lacks a name,
// retrying a failure at the status report cadence or when kicked.
func (r *replica) renewLoop(ctx context.Context) {
	for {
		r.creds.refreshPools(r.ca)
		kinds, next := r.toRenew()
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
