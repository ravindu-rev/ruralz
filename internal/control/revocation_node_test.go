// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package control

import (
	"context"
	"crypto/ecdsa"
	"crypto/pbkdf2"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ravindu-rev/ruralz/internal/config/hub"
	"github.com/ravindu-rev/ruralz/internal/control/access"
	"github.com/ravindu-rev/ruralz/internal/controlstore"
	"github.com/ravindu-rev/ruralz/internal/egress"
	"github.com/ravindu-rev/ruralz/internal/filter"
	"github.com/ravindu-rev/ruralz/internal/filter/builtin"
	"github.com/ravindu-rev/ruralz/internal/filter/builtin/builtintest"
	"github.com/ravindu-rev/ruralz/internal/filter/filtertest"
	"github.com/ravindu-rev/ruralz/internal/identity"
	"github.com/ravindu-rev/ruralz/internal/nodedir"
	"github.com/ravindu-rev/ruralz/internal/phase"
	nodelist "github.com/ravindu-rev/ruralz/internal/revocation"
	"github.com/ravindu-rev/ruralz/internal/secret"
	"github.com/ravindu-rev/ruralz/internal/signed"
	"github.com/ravindu-rev/ruralz/internal/testkit/mockidp"
	pkitest "github.com/ravindu-rev/ruralz/internal/testkit/pki"
	"github.com/ravindu-rev/ruralz/internal/tlsconf"
	"github.com/ravindu-rev/ruralz/pkg/config/v1alpha1"
)

// anchorKeys returns the online keys of the accepted anchor set, which every
// Node gets with it.
func (n *node) anchorKeys(t *testing.T) map[string]*ecdsa.PublicKey {
	t.Helper()
	var accepted controlstore.AnchorSet
	if err := n.r.store.View(func(v controlstore.View) { accepted, _ = v.AnchorSet() }); err != nil {
		t.Fatal(err)
	}
	var env signed.Envelope
	var set signed.AnchorSet
	if err := errors.Join(json.Unmarshal(accepted.Signed, &env), json.Unmarshal(env.Payload, &set)); err != nil {
		t.Fatal(err)
	}
	keys, err := set.Keys()
	if err != nil {
		t.Fatal(err)
	}
	return keys
}

// clients is who calls the Nodes of the tests: an identity provider, a CA of
// client certificates and the Consumer acme, whose credentials the Nodes'
// Revision holds.
type clients struct {
	t        *testing.T
	h        *harness
	idp      *mockidp.Server
	idpCA    *pkitest.CA
	ca       *pkitest.CA
	consumer *v1alpha1.Consumer
}

// newClients starts the identity provider on the harness's clock.
func newClients(t *testing.T, h *harness) *clients {
	t.Helper()
	c := &clients{t: t, h: h}
	var err error
	// The identity provider's certificate is checked on the real clock.
	if c.idpCA, err = pkitest.NewCA(pkitest.CAOptions{}); err != nil {
		t.Fatal(err)
	}
	leaf, err := c.idpCA.Server("127.0.0.1")
	if err != nil {
		t.Fatal(err)
	}
	conf, err := leaf.ServerTLS(nil)
	if err != nil {
		t.Fatal(err)
	}
	if c.idp, err = mockidp.Start(context.WithoutCancel(t.Context()), mockidp.Config{TLS: conf, Now: h.clk.Now}); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = c.idp.Close() })
	now := h.clk.Now()
	if c.ca, err = pkitest.NewCA(pkitest.CAOptions{CommonName: `Partners, "EU"`, NotBefore: now.Add(-time.Hour), NotAfter: now.Add(48 * time.Hour)}); err != nil {
		t.Fatal(err)
	}
	c.consumer = &v1alpha1.Consumer{Metadata: v1alpha1.ObjectMeta{Name: "acme"}, Spec: v1alpha1.ConsumerSpec{Credentials: v1alpha1.Credentials{
		APIKeys: []v1alpha1.APIKey{{Name: "leaked", Hash: keyDigest("leaked-key")}, {Name: "good", Hash: keyDigest("good-key")}},
		Basic:   []v1alpha1.BasicCredential{{Username: "bob", Hash: c.stored("open sesame")}, {Username: "alice", Hash: c.stored("open sesame")}},
	}}}
	return c
}

// stored returns the hash a Consumer holds of a password.
func (c *clients) stored(password string) string {
	c.t.Helper()
	salt := []byte("0123456789abcdef")
	key, err := pbkdf2.Key(sha256.New, password, salt, identity.DefaultIterations, 32)
	if err != nil {
		c.t.Fatal(err)
	}
	enc := base64.RawURLEncoding
	return identity.BasicHashPrefix + enc.EncodeToString(salt) + ":" + enc.EncodeToString(key)
}

// keyDigest returns the digest a Consumer and an entry name an API key by.
func keyDigest(key string) string {
	d := sha256.Sum256([]byte(key))
	return "sha256:" + hex.EncodeToString(d[:])
}

// presented is what a client presents to the Policy of a type.
type presented struct {
	policy  v1alpha1.PolicyType
	present func(*filtertest.Exchange)
}

// bearer presents a token of the identity provider that it issues now.
func (c *clients) bearer(alg mockidp.Alg, sub, jti string) presented {
	c.t.Helper()
	tok, err := c.idp.Mint(alg, map[string]any{"aud": "shop", "sub": sub, "jti": jti})
	if err != nil {
		c.t.Fatal(err)
	}
	return presented{v1alpha1.PolicyTypeAuthJWT, func(x *filtertest.Exchange) { x.Hdr.Set("Authorization", "Bearer "+tok) }}
}

// certificate issues a client certificate.
func (c *clients) certificate(cn string) *x509.Certificate {
	c.t.Helper()
	now := c.h.clk.Now()
	l, err := c.ca.Issue(pkitest.LeafOptions{CommonName: cn, Client: true, NotBefore: now.Add(-time.Hour), NotAfter: now.Add(24 * time.Hour)})
	if err != nil {
		c.t.Fatal(err)
	}
	return l.Cert
}

// withKey presents an API key.
func withKey(key string) presented {
	return presented{v1alpha1.PolicyTypeAuthAPIKey, func(x *filtertest.Exchange) { x.Hdr.Set("X-Api-Key", key) }}
}

// asUser presents a user name and password.
func asUser(name, password string) presented {
	return presented{v1alpha1.PolicyTypeAuthBasic, func(x *filtertest.Exchange) {
		x.Hdr.Set("Authorization", "Basic "+base64.StdEncoding.EncodeToString([]byte(name+":"+password)))
	}}
}

// withCertificate presents a client certificate on the connection.
func withCertificate(cert *x509.Certificate) presented {
	return presented{v1alpha1.PolicyTypeAuthMTLS, func(x *filtertest.Exchange) {
		x.TLSV = &filter.ConnTLS{
			State:               &tls.ConnectionState{Version: tls.VersionTLS13, PeerCertificates: []*x509.Certificate{cert}},
			ClientCertRequested: true, Cache: &filter.ConnCache{},
		}
	}}
}

// secrets is a resolved secret table that never rotates.
type secrets map[secret.Ref][]byte

// Get implements secret.Store.
func (s secrets) Get(r secret.Ref) (secret.Value, bool) {
	v, ok := s[r]
	return secret.NewValue(v), ok
}

// Watch implements secret.Store.
func (secrets) Watch(secret.Ref, func(secret.Value) error) func() { return func() {} }

// edge is what of a Node decides on credentials: its revocation list in its
// data directory, and the client authentication Filters that ask it, built
// as ruralzd builds them.
type edge struct {
	t       *testing.T
	c       *clients
	from    *node
	cluster string
	dir     *nodedir.Dir
	lock    *nodedir.Lock
	keys    map[string]*ecdsa.PublicKey
	feed    *nodelist.Feed
	filters map[v1alpha1.PolicyType]filter.Filter
	stop    func()
}

// newEdge starts a Node of a Cluster on an empty data directory, which
// knows the online keys of the deployment's anchor set.
func newEdge(t *testing.T, c *clients, from *node, cluster string) *edge {
	t.Helper()
	dir, err := nodedir.Open(filepath.Join(t.TempDir(), "data"))
	if err != nil {
		t.Fatal(err)
	}
	lock, err := dir.TryLock()
	if errors.Is(err, errors.ErrUnsupported) {
		t.Skipf("flock unsupported: %v", err)
	}
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = lock.Release() })
	e := &edge{t: t, c: c, from: from, cluster: cluster, dir: dir, lock: lock, keys: from.anchorKeys(t)}
	e.start()
	t.Cleanup(func() { e.stop() })
	return e
}

// start runs the Node's process on what its data directory holds.
func (e *edge) start() {
	e.t.Helper()
	ctx, cancel := context.WithCancel(context.WithoutCancel(e.t.Context()))
	clk := e.c.h.clk
	e.feed = nodelist.Open(ctx, nodelist.Options{Dir: e.dir, Lock: func() *nodedir.Lock { return e.lock }, Cluster: e.cluster, Keys: e.keys, Clock: clk})
	guard, err := egress.ParseAllow("127.0.0.1")
	if err != nil {
		e.t.Fatal(err)
	}
	table, err := builtintest.New(builtin.Options{Clock: clk, Guard: guard, TLS: tlsconf.Client(e.c.idpCA.Pool()), Revoker: e.feed})
	if err != nil {
		e.t.Fatal(err)
	}
	var wg sync.WaitGroup
	for _, c := range append(table.Components(), filter.Component(e.feed)) {
		wg.Go(func() {
			if err := c.Run(ctx); err != nil {
				e.t.Errorf("component %s: %v", c.Name(), err)
			}
		})
	}
	ca := secret.Ref{Provider: v1alpha1.SecretProviderFile, Name: "/etc/ruralz/partners.pem"}
	configs := map[v1alpha1.PolicyType]any{
		v1alpha1.PolicyTypeAuthJWT: &v1alpha1.AuthJWTConfig{Issuers: []v1alpha1.JWTIssuer{
			{Issuer: e.c.idp.Issuer(), JWKSURL: e.c.idp.JWKSURL(), Audiences: []string{"shop"}},
		}},
		v1alpha1.PolicyTypeAuthAPIKey: &v1alpha1.AuthAPIKeyConfig{},
		v1alpha1.PolicyTypeAuthBasic:  &v1alpha1.AuthBasicConfig{},
		v1alpha1.PolicyTypeAuthMTLS:   &v1alpha1.AuthMTLSConfig{CACertificate: v1alpha1.SecretValue{SecretRef: v1alpha1.SecretRef{Provider: ca.Provider, Name: ca.Name}}},
	}
	e.filters = map[v1alpha1.PolicyType]filter.Filter{}
	for typ, cfg := range configs {
		f, ok := table.Factory(typ)
		if !ok {
			e.t.Fatalf("no Factory of %s", typ)
		}
		built, err := f.Build(ctx, filter.BuildEnv{
			Policy: &v1alpha1.Policy{Metadata: v1alpha1.ObjectMeta{Name: "clients"}, Spec: v1alpha1.PolicySpec{Type: typ}}, Config: cfg,
			Bundle:    hub.NewBundle([]*hub.Resource{{ID: hub.ID{Kind: v1alpha1.KindConsumer, Name: "acme"}, Object: e.c.consumer}}),
			Consumers: identity.CompileConsumers([]*v1alpha1.Consumer{e.c.consumer}).Map(),
			Secrets:   secrets{ca: e.c.ca.CertPEM}, Clock: clk,
		})
		if err != nil {
			e.t.Fatalf("%s: %v", typ, err)
		}
		e.filters[typ] = built
	}
	e.stop = func() {
		for _, f := range e.filters {
			if c, ok := f.(filter.Closer); ok {
				_ = c.Close()
			}
		}
		cancel()
		wg.Wait()
	}
}

// restart ends the Node's process and starts the next one, which has no
// connection to Ruralz Control yet.
func (e *edge) restart() {
	e.t.Helper()
	e.stop()
	e.start()
}

// pull takes what the replica's Control Stream server delivers, up to a
// sequence.
func (e *edge) pull(through uint64) {
	e.t.Helper()
	waitFor(e.t, fmt.Sprintf("the feed up to sequence %d", through), func() bool {
		entries, mark, ok := e.from.r.revocations.Since(e.cluster, e.feed.Sequence())
		if !ok {
			return false
		}
		if err := e.feed.Apply(entries, mark, e.keys); err != nil {
			e.t.Fatalf("Apply of %d entries = %v", len(entries), err)
		}
		return e.feed.Sequence() >= through
	})
}

// refusal sends a request with a credential and returns the code it is
// refused with, empty for a request that goes on with its identity.
func (e *edge) refusal(c presented) string {
	e.t.Helper()
	x := &filtertest.Exchange{Start: e.c.h.clk.Now(), Hdr: http.Header{}}
	c.present(x)
	r := e.filters[c.policy].Handle(e.t.Context(), phase.OnRequestHeaders, x)
	switch {
	case r.Outcome == filter.Continue && x.Ident != nil:
		return ""
	case r.Outcome == filter.Respond && r.Response.Status == http.StatusUnauthorized && x.Ident == nil:
		return r.Response.Code
	}
	e.t.Fatalf("%s answered %+v (%+v) with the identity %+v", c.policy, r, r.Response, x.Ident)
	return ""
}

// TestRevokedCredentialsAreRefused follows an entry of every type from the
// REST API through the leader's signed feed to a Node, whose Filter then
// refuses the credential with RZ-AUTH-004 and goes on accepting another of
// the same kind. The Node refuses them all after a restart without Ruralz
// Control, and after an online key rotation and the emergency removal of a
// key, which each sign the feed anew. A removed key entry admits its key
// again.
func TestRevokedCredentialsAreRefused(t *testing.T) {
	const revoked = "RZ-AUTH-004"
	h := newHarness(t)
	b, root := h.revocable(t)
	sec := b.member(t, "sec-eu", access.RoleSecurityAdmin, "cluster/prod-eu")
	c := newClients(t, h)
	e := newEdge(t, c, b.n, "prod-eu")
	rs, _ := c.idp.Key(mockidp.RS256)
	stolen, kept := c.certificate("stolen"), c.certificate("kept")
	// The serial and the issuer as openssl prints them, in upper case and
	// with colons.
	var serial []string
	for _, octet := range stolen.SerialNumber.Bytes() {
		serial = append(serial, fmt.Sprintf("%02X", octet))
	}
	exp := h.clk.Now().Add(time.Hour)

	type refused struct {
		name string
		c    presented
	}
	var all []refused
	var keyEntry string
	for _, tc := range []struct {
		name  string
		item  map[string]any
		c     presented
		other func() presented
		codes []string
	}{
		{
			"a token",
			map[string]any{"type": "jwt", "issuer": c.idp.Issuer(), "jti": "t-1", "exp": exp},
			c.bearer(mockidp.ES256, "ann", "t-1"), func() presented { return c.bearer(mockidp.ES256, "ann", "t-2") },
			[]string{revoked},
		},
		{
			"a subject's older tokens",
			map[string]any{"type": "subject", "issuer": c.idp.Issuer(), "subject": "ben"},
			c.bearer(mockidp.ES256, "ben", "t-3"), func() presented { h.clk.Advance(time.Second); return c.bearer(mockidp.ES256, "ben", "t-4") },
			[]string{revoked},
		},
		{
			"an API key",
			map[string]any{"type": "api-key", "hash": keyDigest("leaked-key")},
			withKey("leaked-key"), func() presented { return withKey("good-key") },
			[]string{revoked},
		},
		{
			"a user",
			map[string]any{"type": "basic", "username": "bob"},
			asUser("bob", "open sesame"), func() presented { return asUser("alice", "open sesame") },
			[]string{revoked},
		},
		{
			"a client certificate",
			map[string]any{"type": "certificate", "issuer": `O=Ruralz tests,CN=Partners\, \"EU\"`, "serial": strings.Join(serial, ":"), "notAfter": stolen.NotAfter},
			withCertificate(stolen), func() presented { return withCertificate(kept) },
			[]string{revoked},
		},
		{
			// The key leaves the JWKS cache at the same time, after which
			// its tokens name no key the Node holds.
			"an IdP key",
			map[string]any{"type": "key", "issuer": c.idp.Issuer(), "kid": rs.ID},
			c.bearer(mockidp.RS256, "cat", "t-5"), func() presented { return c.bearer(mockidp.ES256, "cat", "t-6") },
			[]string{revoked, "RZ-AUTH-005"},
		},
	} {
		if code := e.refusal(tc.c); code != "" {
			t.Fatalf("%s is refused with %s before its entry", tc.name, code)
		}
		if code := e.refusal(tc.other()); code != "" {
			t.Fatalf("%s: the other one is refused with %s", tc.name, code)
		}
		entry := sec.revoke(t, "prod-eu", tc.item)
		if code := e.refusal(tc.c); code != "" {
			t.Errorf("%s is refused with %s before the Node has its entry", tc.name, code)
		}
		e.pull(entry.Sequence)
		if code := e.refusal(tc.c); !slices.Contains(tc.codes, code) {
			t.Errorf("%s got %q with its entry in force, want %v", tc.name, code, tc.codes)
		}
		if code := e.refusal(tc.other()); code != "" {
			t.Errorf("%s: the other one is refused with %s", tc.name, code)
		}
		all = append(all, refused{tc.name, tc.c})
		keyEntry = entry.ID
	}
	still := func(when string) {
		t.Helper()
		for _, r := range all {
			if code := e.refusal(r.c); code != revoked && (r.name != "an IdP key" || code != "RZ-AUTH-005") {
				t.Errorf("%s: %s got %q, want a refusal", when, r.name, code)
			}
		}
		if code := e.refusal(withKey("good-key")); code != "" {
			t.Errorf("%s: the good key got %s", when, code)
		}
	}
	still("with every entry")
	waitFor(t, "the report of the revoked key", func() bool {
		for issuer, kid := range e.feed.RevokedKeysServed() {
			if issuer == c.idp.Issuer() && kid == rs.ID {
				return true
			}
		}
		return false
	})
	e.restart()
	still("after a restart without Ruralz Control")

	// A planned rotation: the root lists both keys, and the leader signs the
	// feed anew once the next one is active.
	custodian := b.n.r.keys
	online, first, err := custodian.OnlineKeys()
	if err != nil {
		t.Fatal(err)
	}
	epoch := b.n.epoch(t)
	next, err := custodian.Rotate(t.Context(), nil)
	if err != nil {
		t.Fatal(err)
	}
	h.clk.Advance(time.Second)
	root.anchor(b.n, signed.Time{Time: h.clk.Now().UTC()}, epoch, append(online, next)...)
	if err := custodian.Activate(t.Context(), next.KeyID, nil); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "a feed the last key signs nothing of", func() bool {
		h.walk(time.Second)
		return !b.n.r.revocations.Signs(first)
	})
	e.keys = map[string]*ecdsa.PublicKey{next.KeyID: b.n.anchorKeys(t)[next.KeyID]}
	e.pull(1)
	still("after a rotation")
	e.restart()
	still("after a rotation and a restart")
	if e.feed.Sequence() == 0 {
		t.Error("the Node holds nothing the next key signed")
	}

	// The removal of a compromised key opens a new storeEpoch, whose anchor
	// set lists only a key made after it.
	last, err := custodian.Rotate(t.Context(), nil)
	if err != nil {
		t.Fatal(err)
	}
	h.clk.Advance(time.Second)
	now := signed.Time{Time: h.clk.Now().UTC()}
	root.anchor(b.n, now, now, last)
	waitFor(t, "a feed of the new storeEpoch", func() bool {
		h.walk(time.Second)
		return !b.n.r.revocations.Signs(next.KeyID)
	})
	e.keys = b.n.anchorKeys(t)
	e.pull(1)
	still("in a new storeEpoch")
	e.restart()
	still("in a new storeEpoch and after a restart")

	// Its operator takes the key back.
	if rep := sec.write(t, http.MethodDelete, "/api/v1/revocations/"+keyEntry, nil); rep.status != http.StatusNoContent {
		t.Fatalf("remove the key's entry = %d %s", rep.status, rep.body)
	}
	e.pull(e.feed.Sequence() + 1)
	waitFor(t, "the key's tokens to be accepted again", func() bool { return e.refusal(c.bearer(mockidp.RS256, "cat", "t-7")) == "" })
}

// epoch returns the storeEpoch of the accepted anchor set.
func (n *node) epoch(t *testing.T) signed.Time {
	t.Helper()
	var at uint64
	if err := n.r.store.View(func(v controlstore.View) { at = v.Epoch() }); err != nil {
		t.Fatal(err)
	}
	return signed.TimeOf(at)
}
