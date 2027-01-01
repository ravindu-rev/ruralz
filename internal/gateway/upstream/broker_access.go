// Copyright 2027 Revington
// SPDX-License-Identifier: Apache-2.0

package upstream

import (
	"bytes"
	"context"
	"crypto/sha256"
	"crypto/tls"
	"errors"
	"fmt"
	"net"
	"slices"
	"sync/atomic"

	"github.com/ravindu-rev/ruralz/internal/egress"
	"github.com/ravindu-rev/ruralz/internal/errcode"
	"github.com/ravindu-rev/ruralz/internal/filter/auth/upstreamcred"
	"github.com/ravindu-rev/ruralz/internal/filter/auth/upstreamoauth2"
	"github.com/ravindu-rev/ruralz/internal/filter/auth/upstreamsigv4"
	"github.com/ravindu-rev/ruralz/internal/gateway/messaging"
	"github.com/ravindu-rev/ruralz/internal/gateway/upstream/discovery"
	"github.com/ravindu-rev/ruralz/internal/gateway/upstream/resilience"
	"github.com/ravindu-rev/ruralz/internal/secret"
	"github.com/ravindu-rev/ruralz/internal/sockbuf"
	"github.com/ravindu-rev/ruralz/internal/telemetry/catalog"
	"github.com/ravindu-rev/ruralz/internal/telemetry/emit"
	"github.com/ravindu-rev/ruralz/internal/tlsconf"
	"github.com/ravindu-rev/ruralz/pkg/config/v1alpha1"
)

// access is what a snapshot lends the clients of a broker Upstream: its secrets,
// the certificates that it follows, and the credentials that the Node fetches.
type access struct {
	secrets secret.Store
	refs    []secret.Ref
	// certs is nil for a cleartext Upstream.
	certs *tlsconf.ClientConfig
	// tokens are those of credentials.oauth2 and keys those of credentials.sigv4.
	tokens *upstreamoauth2.Tokens
	keys   *upstreamsigv4.BrokerKeys
	stops  []func()
	// uses counts who has it: the snapshot, and each consumer that goes by it
	// (sourceWay.Lease). The last one gives back what it holds (close).
	uses atomic.Int32
}

// Fetched reports whether what the Node signs in with at the brokers of m has an age: an
// access token or keyless AWS credentials, which the Node fetches and refreshes. Any
// other credentials are secrets of the Revision.
func Fetched(m *v1alpha1.Messaging) bool {
	if m == nil || m.Credentials == nil {
		return false
	}
	c := m.Credentials
	return c.OAuth2 != nil || c.SigV4 != nil && c.SigV4.Source != v1alpha1.SigV4CredentialsStatic
}

// lend makes the access of a snapshot with the table secrets to the Upstream of
// st. Its errors have the code of tlsconf and of the packages of the credentials,
// RZ-CFG-026 for a secret that the snapshot does not hold.
func (m *Manager) lend(st *settings, secrets secret.Store, cm *emit.CredentialMetrics) (*access, error) {
	a := &access{secrets: secrets, refs: st.broker.secrets}
	a.uses.Store(1)
	if err := m.fill(a, st, cm); err != nil {
		a.close()
		return nil, err
	}
	return a, nil
}

func (m *Manager) fill(a *access, st *settings, cm *emit.CredentialMetrics) error {
	var err error
	if st.tls != nil {
		if a.certs, err = tlsconf.Upstream(*st.tls, a.secrets); err != nil {
			return err
		}
	}
	h := upstreamcred.Holder{Secrets: a.secrets, Log: m.log}
	if cm != nil {
		h.Age, h.Reasons = cm.Age, cm.Failures
	}
	switch c := st.broker.credentials; {
	case c == nil:
	case c.OAuth2 != nil:
		from := upstreamoauth2.Factory{Registry: m.credentials, Guard: m.guard, TLS: m.credentialTLS}
		if a.tokens, err = from.BrokerTokens(st.name, &c.OAuth2.AuthUpstreamOAuth2Config, h); err != nil {
			return err
		}
	case c.SigV4 != nil:
		from := upstreamsigv4.Sources{Registry: m.credentials, Guard: m.guard, TLS: m.credentialTLS, NodeID: m.node()}
		if a.keys, err = from.BrokerKeys(st.name, c.SigV4, h); err != nil {
			return err
		}
	}
	_, err = a.material()
	return err
}

// follow calls rotated for every new value of a secret and for every other certificate
// of the Upstream that rt is of, until unfollow.
func (a *access) follow(rt *runtime, rotated func() error) {
	for _, r := range a.refs {
		a.stops = append(a.stops, a.secrets.Watch(r, func(secret.Value) error { return rotated() }))
	}
	if a.certs != nil {
		a.certs.OnRotate(func() {
			if err := rotated(); err != nil {
				rt.m.log.Warn(msgBrokerRotation, catalog.KeyUpstream, rt.name, catalog.KeyError, err.Error())
			}
		})
	}
}

// unfollow ends follow.
func (a *access) unfollow() {
	for _, stop := range a.stops {
		stop()
	}
	a.stops = nil
	if a.certs != nil {
		a.certs.OnRotate(nil)
	}
}

// hold adds one to uses, and reports false when a is given back already.
func (a *access) hold() bool {
	for {
		n := a.uses.Load()
		if n == 0 {
			return false
		}
		if a.uses.CompareAndSwap(n, n+1) {
			return true
		}
	}
}

// close is called once for each of uses, and gives back what a holds with the last one:
// nobody lends it any more. What a client still reads of it meanwhile is as it was.
func (a *access) close() {
	if a.uses.Add(-1) > 0 {
		return
	}
	if a.certs != nil {
		a.certs.Close()
	}
	if a.tokens != nil {
		_ = a.tokens.Close()
	}
	if a.keys != nil {
		_ = a.keys.Close()
	}
}

// material is what a client signs in with: the values of the secrets when it was
// opened, and what tells its certificates from others. A connection keeps both as
// long as it lives.
type material struct {
	secrets []secret.Value
	// secured is set over TLS, and certs is the fingerprint of the certificates.
	secured bool
	certs   [sha256.Size]byte
	// keys are the static keys among the secrets.
	keys upstreamsigv4.Credentials
}

// material returns the values of a now.
func (a *access) material() (material, error) {
	var with material
	for _, r := range a.refs {
		if a.secrets == nil {
			return material{}, errcode.Errorf(codeUnresolved, "messaging.credentials %s: no secret table", r)
		}
		v, ok := a.secrets.Get(r)
		if !ok {
			return material{}, errcode.Errorf(codeUnresolved, "messaging.credentials %s is not resolved", r)
		}
		with.secrets = append(with.secrets, v)
	}
	if a.certs != nil {
		with.secured, with.certs = true, a.certs.Fingerprint()
	}
	if a.keys != nil {
		k, _, err := a.keys.Static()
		if err != nil {
			return material{}, errcode.Errorf(codeUnresolved, "messaging.credentials.sigv4: %w", err)
		}
		with.keys = k
	}
	return with, nil
}

// equal reports whether a client opened with o signs in as one opened with w does.
func (w *material) equal(o *material) bool {
	if w.secured != o.secured || w.certs != o.certs || len(w.secrets) != len(o.secrets) {
		return false
	}
	for i := range w.secrets {
		if !bytes.Equal(w.secrets[i].Reveal(), o.secrets[i].Reveal()) {
			return false
		}
	}
	return true
}

// owner is whose a connection to a broker is: the link of the clients that publish, or
// the lease of a consumer.
type owner interface {
	// lent returns what the newest snapshot lends.
	lent() *access
	// count adds d to the connections that the Upstream has open.
	count(d int64)
	// refused logs a connection that the Node does not open, and why.
	refused(e *messaging.Error)
}

// connection returns what a client gets to reach the brokers of w, and to sign in there
// with the values of with. What it opens is o's. The goroutine of the client that opens its
// connections belongs to the background of the Node, whoever has the client
// (docs/architecture/03-data-plane.md "Faults"). Who opens the client hears of its state and
// of its other panics.
func (m *Manager) connection(w *way, with *material, o owner) messaging.Connection {
	c := messaging.Connection{
		Addresses: slices.Clone(w.addresses),
		Dial: func(ctx context.Context, network, address string) (net.Conn, error) {
			return m.dialBroker(ctx, w, o, network, address)
		},
		ConnectTimeout:   w.conn.connect,
		HandshakeTimeout: w.conn.handshake,
		SignIn:           w.signIn(with, o),
		Node:             m.node(),
		OnFault:          m.faults.Fail,
		Clock:            m.clk,
		Rand:             m.rand,
	}
	if with.secured {
		// The certificates as the newest snapshot has them.
		c.TLS = func(host string) *tls.Config { return o.lent().certs.ForHost(host) }
	}
	return c
}

// signIn returns how a client signs in that is opened with the values of with. A
// file that holds a secret often ends with a newline, which is no part of it.
func (w *way) signIn(with *material, o owner) messaging.SignIn {
	c := w.credentials
	switch {
	case c == nil:
		return messaging.SignIn{}
	case c.Basic != nil:
		return messaging.SignIn{Basic: &messaging.Basic{
			Username:  c.Basic.Username,
			Password:  secret.NewValue(bytes.TrimRight(with.secrets[0].Reveal(), "\r\n")),
			Mechanism: c.Basic.Mechanism,
		}}
	case c.OAuth2 != nil:
		return messaging.SignIn{
			AccessToken: func(ctx context.Context) (string, error) { return o.lent().tokens.AccessToken(ctx) },
			Extensions:  c.OAuth2.Extensions,
		}
	case c.SigV4 != nil:
		return messaging.SignIn{AWS: w.awsKeys(with, o)}
	case c.Token != nil:
		return messaging.SignIn{Token: bare(with.secrets[0])}
	case c.NKey != nil:
		return messaging.SignIn{NKey: bare(with.secrets[0])}
	case c.JWT != nil:
		return messaging.SignIn{JWT: with.secrets[0]}
	default:
		return messaging.SignIn{}
	}
}

// awsKeys returns messaging.SignIn.AWS: the static keys of with, or those of the
// keyless source, fetched and refreshed for the newest snapshot.
func (w *way) awsKeys(with *material, o owner) func(context.Context) (messaging.AWSCredentials, error) {
	region := w.credentials.SigV4.Region
	of := func(k upstreamsigv4.Credentials) messaging.AWSCredentials {
		return messaging.AWSCredentials{Region: region, AccessKeyID: k.AccessKeyID, SecretKey: k.SecretAccessKey, SessionToken: k.SessionToken}
	}
	if fixed := with.keys; fixed.AccessKeyID != "" {
		return func(context.Context) (messaging.AWSCredentials, error) { return of(fixed), nil }
	}
	return func(ctx context.Context) (messaging.AWSCredentials, error) {
		k, err := o.lent().keys.Credentials(ctx)
		if err != nil {
			return messaging.AWSCredentials{}, err
		}
		return of(k), nil
	}
}

// lent implements owner.
func (l *link) lent() *access {
	l.b.mu.Lock()
	defer l.b.mu.Unlock()
	return l.lender
}

// count implements owner.
func (l *link) count(d int64) { l.b.rt.poolAdd(emit.PoolActive, d) }

// refused implements owner.
func (l *link) refused(e *messaging.Error) { l.b.refused(e) }

// bare returns v without the white space around it.
func bare(v secret.Value) secret.Value { return secret.NewValue(bytes.TrimSpace(v.Reveal())) }

// errCleartext is why a client with credentials and without TLS has no connection to an
// address that is not a loopback one.
var errCleartext = errors.New("credentials without tls go to loopback addresses only")

// dialBroker is messaging.Connection.Dial for a connection of o on the way w: through
// the egress guard, whoever named the address, and within connectTimeout on the clock of
// the Node. Credentials go without TLS to loopback addresses alone, also where a broker
// on the loopback interface names another broker, or a resolver sends a name elsewhere
// (docs/architecture/07-multi-protocol.md "Signing in to brokers"). The connection is
// an active one of the Upstream until it is closed.
func (m *Manager) dialBroker(ctx context.Context, w *way, o owner, network, address string) (net.Conn, error) {
	guard := m.guard
	if w.cleartext {
		guard = guard.Loopback()
	}
	ctx, dl := resilience.WithDeadline(ctx, m.clk, m.clk.Now().Add(w.conn.connect), discovery.ErrDialBudget)
	defer dl.Cancel()
	c, err := m.dialThrough(guard)(ctx, network, address)
	switch {
	case err == nil:
	case errors.Is(err, egress.ErrNotLoopback):
		refused := &messaging.Error{Kind: resilience.KindConnect, Err: fmt.Errorf("%w: %w", errCleartext, err)}
		o.refused(refused)
		return nil, refused
	case errors.Is(context.Cause(ctx), discovery.ErrDialBudget):
		return nil, fmt.Errorf("%w: %w", discovery.ErrDialBudget, err)
	default:
		return nil, err
	}
	sockbuf.LimitUnsent(c)
	o.count(1)
	return &brokerConn{Conn: c, of: o}, nil
}

// brokerConn counts a connection to a broker until it is closed the first time: a
// TLS handshake that fails closes it once more.
type brokerConn struct {
	net.Conn
	of   owner
	gone atomic.Bool
}

// Close closes the connection and uncounts it.
func (c *brokerConn) Close() error {
	err := c.Conn.Close()
	if c.gone.CompareAndSwap(false, true) {
		c.of.count(-1)
	}
	return err
}
