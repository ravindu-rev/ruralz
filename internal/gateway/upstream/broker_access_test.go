// Copyright 2027 Revington
// SPDX-License-Identifier: Apache-2.0

package upstream

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"maps"
	"net"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ravindu-rev/ruralz/internal/egress"
	"github.com/ravindu-rev/ruralz/internal/filter/auth/upstreamcred"
	"github.com/ravindu-rev/ruralz/internal/gateway/messaging"
	"github.com/ravindu-rev/ruralz/internal/gateway/messaging/messagingtest"
	"github.com/ravindu-rev/ruralz/internal/gateway/upstream/discovery"
	"github.com/ravindu-rev/ruralz/internal/gateway/upstream/resilience"
	"github.com/ravindu-rev/ruralz/internal/telemetry/emit"
	"github.com/ravindu-rev/ruralz/internal/testkit/pki"
	"github.com/ravindu-rev/ruralz/internal/tlsconf"
	"github.com/ravindu-rev/ruralz/pkg/config/v1alpha1"
)

// TestBrokerDial checks how a client connects, to an address of the Upstream as to one that
// a broker told it: through the egress guard, and counted as an active connection of the
// Upstream until it is closed the first time.
func TestBrokerDial(t *testing.T) {
	guard, err := egress.ParseAllow("127.0.0.1")
	if err != nil {
		t.Fatal(err)
	}
	f := newBrokers(t, func(o *Options) { o.Dial, o.Guard = nil, guard })
	met := newMetrics()
	f.serve(kafka, nil, met)
	dial := f.client().Producer.Dial
	if c, err := dial(t.Context(), "tcp", "169.254.169.254:9092"); c != nil || !errors.Is(err, egress.ErrDenied) {
		t.Errorf("a connection to the metadata address = %v, %v; want the refusal of the guard", c, err)
	}
	active := met.pool[emit.PoolActive]
	srv := newServer(t, status(200, ""))
	var conns []net.Conn
	for i := range 2 {
		c, err := dial(t.Context(), "tcp", srv.addr)
		if err != nil {
			t.Fatal(err)
		}
		conns = append(conns, c)
		if n := active.get(); n != int64(i+1) {
			t.Errorf("%d active connections after connection %d", n, i+1)
		}
	}
	for range 2 {
		_ = conns[0].Close()
	}
	if n := active.get(); n != 1 {
		t.Errorf("%d active connections after one of two is closed twice, want 1", n)
	}
	_ = conns[1].Close()
	if n, idle := active.get(), met.pool[emit.PoolIdle].get(); n != 0 || idle != 0 {
		t.Errorf("%d active and %d idle connections in the end, want none", n, idle)
	}
}

// TestBrokerDialInCleartext checks where a client connects to that signs in without TLS:
// a broker on the loopback interface, and none that this one names elsewhere. Such a
// connection is not opened, which is a connect error, and the process log says why, at
// most once a minute.
func TestBrokerDialInCleartext(t *testing.T) {
	guard, err := egress.ParseAllow("127.0.0.0/8")
	if err != nil {
		t.Fatal(err)
	}
	srv := newServer(t, status(200, ""))
	f := newBrokers(t, func(o *Options) { o.Dial, o.Guard = nil, guard })
	met := newMetrics()
	s := f.compile(newTurning(map[string]string{"password": "secret"}), Config{Metrics: met.m, Upstream: brokerUpstream(kafka, password, addresses(srv.addr))})
	f.log.take()
	dial := f.client().Producer.Dial
	c, err := dial(t.Context(), "tcp", srv.addr)
	if err != nil {
		t.Fatalf("a broker on the loopback interface: %v", err)
	}
	_ = c.Close()
	f.logged("a broker on the loopback interface")
	const line = `level=WARN msg="connection to a message broker not opened" upstream=events error_type=connect ` +
		`error="credentials without tls go to loopback addresses only: dial tcp4 %s: egress: destination address denied: %s is not a loopback address" count=%d`
	for i, announced := range []string{"192.0.2.7", "10.0.0.7", "169.254.169.254"} {
		c, err := dial(t.Context(), "tcp4", net.JoinHostPort(announced, "9092"))
		var e *messaging.Error
		if c != nil || !errors.As(err, &e) || e.Kind != resilience.KindConnect || !errors.Is(err, egress.ErrNotLoopback) {
			t.Errorf("a connection to %s, which the broker names, = %v, %v; want none, as a connect error", announced, c, err)
		}
		if i == 0 {
			f.logged("the first of them", fmt.Sprintf(line, "192.0.2.7:9092", "192.0.2.7", 1))
		}
	}
	f.logged("within a minute")
	f.clk.Advance(time.Minute)
	f.logged("after a minute", fmt.Sprintf(line, "169.254.169.254:9092", "169.254.169.254", 2))
	if n := met.pool[emit.PoolActive].get(); n != 0 {
		t.Errorf("%d connections are active, want none", n)
	}
	_ = s.Close()
}

// TestBrokerDialElsewhere checks that an Upstream without credentials, and one that has
// them over TLS, connect as the egress guard allows, to other hosts too.
func TestBrokerDialElsewhere(t *testing.T) {
	over := func(s *v1alpha1.UpstreamSpec) { s.TLS = &v1alpha1.UpstreamTLS{} }
	for _, tc := range []struct {
		name string
		mods []func(*v1alpha1.UpstreamSpec)
		only bool
	}{
		{"credentials in cleartext", []func(*v1alpha1.UpstreamSpec){password}, true},
		{"credentials over TLS", []func(*v1alpha1.UpstreamSpec){password, over}, false},
		{"no credentials", nil, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			// The guard refuses this address in any case, so nothing is sent: what
			// tells the two apart is why.
			f := newBrokers(t, func(o *Options) { o.Dial, o.Guard = nil, nil })
			f.compile(newTurning(map[string]string{"password": "secret"}), Config{Upstream: brokerUpstream(kafka, tc.mods...)})
			_, err := f.client().Producer.Dial(t.Context(), "tcp", "169.254.169.254:9092")
			if !errors.Is(err, egress.ErrDenied) || errors.Is(err, egress.ErrNotLoopback) != tc.only {
				t.Errorf("Dial = %v; want a refusal, and loopback addresses only %t", err, tc.only)
			}
		})
	}
}

// TestBrokerDialTimeout checks that a connection takes no longer than connectTimeout, on
// the clock of the Node, and that its end is a connect error.
func TestBrokerDialTimeout(t *testing.T) {
	f := newBrokers(t, func(o *Options) {
		o.Dial = func(ctx context.Context, _, _ string) (net.Conn, error) {
			<-ctx.Done()
			return nil, ctx.Err()
		}
	})
	f.serve(kafka, nil, nil, func(s *v1alpha1.UpstreamSpec) { s.ConnectTimeout = dur(700 * time.Millisecond) })
	done := make(chan error, 1)
	go func() {
		_, err := f.client().Producer.Dial(t.Context(), "tcp", "broker-1.internal:9092")
		done <- err
	}()
	f.pass(700 * time.Millisecond)
	if err := <-done; !errors.Is(err, discovery.ErrDialBudget) || resilience.ClassifyStage(t.Context(), err, resilience.StageDial) != resilience.KindConnect {
		t.Errorf("Dial = %v, want the end of connectTimeout as a connect error", err)
	}
}

// pemOf returns the certificate of srv in PEM.
func pemOf(srv *httptest.Server) string {
	return string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: srv.Certificate().Raw}))
}

// TestBrokerTLS checks the TLS settings of a connection: the CA bundle and the SNI of the
// Upstream, or the name of the broker that the client connects to. A certificate for another
// name fails.
func TestBrokerTLS(t *testing.T) {
	srv := newTLSServer(t, status(200, ""))
	host, _, err := net.SplitHostPort(srv.addr)
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name, sni, host string
		ok              bool
	}{
		{"the address", "", host, true},
		{"another name", "", "broker.internal", false},
		{"sni", "example.com", "broker.internal", true},
		{"another sni", "broker.internal", host, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newBrokers(t)
			f.compile(newTurning(map[string]string{"ca": pemOf(srv.Server)}), Config{Upstream: brokerUpstream(kafka, func(s *v1alpha1.UpstreamSpec) {
				s.TLS = &v1alpha1.UpstreamTLS{CACertificate: fileValue("ca"), SNI: tc.sni}
			})})
			p := &f.client().Producer
			c, err := p.Dial(t.Context(), "tcp", srv.addr)
			if err != nil {
				t.Fatal(err)
			}
			s := tls.Client(c, p.TLS(tc.host))
			defer func() { _ = s.Close() }()
			if err := s.HandshakeContext(t.Context()); (err == nil) != tc.ok {
				t.Errorf("the handshake = %v, want ok %t", err, tc.ok)
			}
		})
	}
}

// TestBrokerCertificateRotation checks a CA bundle and a client certificate that get new
// values: each opens one client more, which sees the new ones, a pair that is renewed in
// two steps when both halves fit, and the same value again opens none.
func TestBrokerCertificateRotation(t *testing.T) {
	ca, err := pki.NewCA(pki.CAOptions{})
	if err != nil {
		t.Fatal(err)
	}
	var certs, keys []string
	for range 2 {
		l, err := ca.Client("node-a")
		if err != nil {
			t.Fatal(err)
		}
		certs, keys = append(certs, string(l.ChainPEM)), append(keys, string(l.KeyPEM))
	}
	f := newBrokers(t)
	f.run()
	secrets := newTurning(map[string]string{"ca": string(ca.CertPEM), "cert": certs[0], "key": keys[0]})
	f.compile(secrets, Config{Upstream: brokerUpstream(kafka, func(s *v1alpha1.UpstreamSpec) {
		s.TLS = &v1alpha1.UpstreamTLS{CACertificate: fileValue("ca"), ClientCertificate: fileValue("cert"), ClientKey: fileValue("key")}
	})})
	for _, step := range []struct {
		name, file, value string
		fails, opens      bool
	}{
		{"the same certificate again", "cert", certs[0], false, false},
		{"a certificate whose key has not come yet", "cert", certs[1], true, false},
		{"its key", "key", keys[1], false, true},
		{"another CA bundle", "ca", string(ca.CertPEM) + pemOf(newTLSServer(t, status(200, "")).Server), false, true},
	} {
		was := f.client()
		if err := secrets.turn(step.file, step.value); (err != nil) != step.fails {
			t.Errorf("%s: the store hears %v, want an error %t", step.name, err, step.fails)
		}
		waitFor(t, "one client after "+step.name, func() bool { return f.left() == 1 })
		if opened := f.client() != was; opened != step.opens {
			t.Errorf("%s: another client is open %t, want %t", step.name, opened, step.opens)
		}
	}
	shown, err := f.client().Producer.TLS("broker.internal").GetClientCertificate(&tls.CertificateRequestInfo{
		Version: tls.VersionTLS13, SignatureSchemes: []tls.SignatureScheme{tls.ECDSAWithP256AndSHA256},
	})
	if err != nil {
		t.Fatal(err)
	}
	want, _ := pem.Decode([]byte(certs[1]))
	if string(shown.Certificate[0]) != string(want.Bytes) {
		t.Error("the client shows the old certificate")
	}
}

// saySignIn writes how a client signs in.
func saySignIn(t *testing.T, s *messaging.SignIn) string {
	t.Helper()
	var out []string
	if b := s.Basic; b != nil {
		out = append(out, fmt.Sprintf("basic %s %q %s", b.Username, b.Password.Reveal(), b.Mechanism))
	}
	for name, v := range map[string][]byte{"token": s.Token.Reveal(), "nkey": s.NKey.Reveal(), "jwt": s.JWT.Reveal()} {
		if len(v) > 0 {
			out = append(out, fmt.Sprintf("%s %q", name, v))
		}
	}
	if s.AWS != nil {
		c, err := s.AWS(t.Context())
		if err != nil {
			t.Fatal(err)
		}
		out = append(out, fmt.Sprintf("aws %s %s %q %q", c.Region, c.AccessKeyID, c.SecretKey.Reveal(), c.SessionToken.Reveal()))
	}
	if s.AccessToken != nil {
		out = append(out, "access token")
	}
	if s.Extensions != nil {
		out = append(out, fmt.Sprint(s.Extensions))
	}
	return strings.Join(out, ", ")
}

// TestBrokerSignIn checks how a client signs in for each form of messaging.credentials:
// with the values that the secrets have when it is opened, without the newline at the end of
// a file, and a token and a seed without white space around them. A credentials file stays as
// it is.
func TestBrokerSignIn(t *testing.T) {
	files := map[string]string{"password": " pass word \r\n", "token": " abc\n", "nkey": "\tSUAB\n", "jwt": "-----BEGIN-----\nx\n", "id": "secret\n", "session": "session"} //nolint:gosec // G101: made up for the test.
	for _, tc := range []struct {
		name string
		c    *v1alpha1.MessagingCredentials
		want string
	}{
		{"none", nil, ""},
		{
			"basic with a mechanism",
			&v1alpha1.MessagingCredentials{Basic: &v1alpha1.MessagingBasicCredentials{Username: "gateway", Password: *fileValue("password"), Mechanism: v1alpha1.MessagingMechanismSCRAMSHA512}},
			`basic gateway " pass word " scram-sha-512`,
		},
		{"token", &v1alpha1.MessagingCredentials{Token: fileValue("token")}, `token "abc"`},
		{"nkey", &v1alpha1.MessagingCredentials{NKey: fileValue("nkey")}, `nkey "SUAB"`},
		{"jwt", &v1alpha1.MessagingCredentials{JWT: fileValue("jwt")}, `jwt "-----BEGIN-----\nx\n"`},
		{
			"static AWS keys",
			&v1alpha1.MessagingCredentials{SigV4: &v1alpha1.AISigV4{Region: "eu-west-1", Source: v1alpha1.SigV4CredentialsStatic, AccessKeyID: "AKIA1", SecretAccessKey: fileValue("id"), SessionToken: fileValue("session")}},
			`aws eu-west-1 AKIA1 "secret" "session"`,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newBrokers(t)
			store := newTurning(files)
			f.compile(store, Config{Upstream: brokerUpstream(kafka, func(s *v1alpha1.UpstreamSpec) { s.Messaging.Credentials = tc.c })})
			c := f.client()
			if got := saySignIn(t, &c.Producer.SignIn); got != tc.want {
				t.Errorf("the client signs in with %s, want %s", got, tc.want)
			}
			for name := range files {
				_ = store.turn(name, "another")
			}
			if got := saySignIn(t, &c.Producer.SignIn); got != tc.want {
				t.Errorf("after a new value the first client signs in with %s, want %s", got, tc.want)
			}
		})
	}
}

// tokenBrokers is newBrokers with an authorization server at the token endpoint of
// signsIn, whose access tokens are at-1, at-2 and so on.
type tokenBrokers struct {
	*brokers
	url    string
	store  *turning
	issued *atomic.Int64
}

func newTokenBrokers(t *testing.T) *tokenBrokers {
	t.Helper()
	tb := &tokenBrokers{store: newTurning(map[string]string{"client": "secret"}), issued: &atomic.Int64{}}
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := tb.issued.Add(1)
		if u, p, ok := r.BasicAuth(); !ok || u != "gateway" || p != "secret" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, fmt.Sprintf(`{"access_token":"at-%d","token_type":"Bearer","expires_in":3600}`, n))
	}))
	t.Cleanup(srv.Close)
	guard, err := egress.ParseAllow("127.0.0.1")
	if err != nil {
		t.Fatal(err)
	}
	roots := x509.NewCertPool()
	roots.AddCert(srv.Certificate())
	var reg *upstreamcred.Registry
	tb.url = srv.URL
	tb.brokers = newBrokers(t, func(o *Options) {
		reg = upstreamcred.NewRegistry(upstreamcred.Options{Clock: o.Clock})
		o.Credentials, o.Guard, o.CredentialTLS = reg, guard, tlsconf.Client(roots)
	})
	runRegistry(t, reg)
	return tb
}

// signsIn has the Node sign in with an access token and these SASL extensions.
func (tb *tokenBrokers) signsIn(extensions map[string]string) func(*v1alpha1.UpstreamSpec) {
	return func(s *v1alpha1.UpstreamSpec) {
		s.Messaging.Credentials = &v1alpha1.MessagingCredentials{OAuth2: &v1alpha1.MessagingOAuth2{
			AuthUpstreamOAuth2Config: v1alpha1.AuthUpstreamOAuth2Config{TokenURL: ptr(tb.url), ClientID: ptr("gateway"), ClientSecret: fileValue("client")},
			Extensions:               extensions,
		}}
	}
}

// tokenFor returns the access token with which a client signs in.
func (tb *tokenBrokers) tokenFor(s *messaging.SignIn) string {
	tb.t.Helper()
	got, err := s.AccessToken(tb.t.Context())
	if err != nil {
		tb.t.Fatal(err)
	}
	return got
}

// TestBrokerAccessToken checks credentials.oauth2: the client gets the access token alone,
// which the Node fetches once for all snapshots that share the client, and which outlives the
// snapshot that it was fetched for. Its age is the gauge of the Upstream.
func TestBrokerAccessToken(t *testing.T) {
	f := newTokenBrokers(t)
	met := newMetrics()
	c := Config{Metrics: met.m, Upstream: brokerUpstream(kafka, f.signsIn(nil))}
	older := f.compile(f.store, c)
	client := f.client()
	if got := f.tokenFor(&client.Producer.SignIn); got != "at-1" {
		t.Errorf("the access token is %q, want at-1 alone", got)
	}
	f.compile(f.store, c)
	_ = older.Close()
	f.clk.Advance(time.Minute)
	if got, n := f.tokenFor(&client.Producer.SignIn), f.issued.Load(); got != "at-1" || n != 1 || f.client() != client {
		t.Errorf("after a Hot Reload the token is %q after %d fetches, want the same one", got, n)
	}
	if age := met.age.get(); age != 60 {
		t.Errorf("the age of the token is %d s, want 60", age)
	}
}

// TestBrokerExtensions checks credentials.oauth2.extensions: what publishes gets them beside
// the access token, and so does what reads an event source. Another value is another
// configuration, which opens another client, and the token stays the one that the Node has.
func TestBrokerExtensions(t *testing.T) {
	f := newTokenBrokers(t)
	f.run()
	one := map[string]string{"logicalCluster": "lkc-1", "identityPoolId": "pool-a1,pool-b2"}
	other := map[string]string{"logicalCluster": "lkc-2"}
	var last *messagingtest.Client
	var older *Set
	for _, step := range []struct {
		name       string
		extensions map[string]string
		want       string
		opens      bool
	}{
		{"extensions", one, "access token, map[identityPoolId:pool-a1,pool-b2 logicalCluster:lkc-1]", true},
		{"the same ones again", maps.Clone(one), "access token, map[identityPoolId:pool-a1,pool-b2 logicalCluster:lkc-1]", false},
		{"other ones", other, "access token, map[logicalCluster:lkc-2]", true},
		{"none", nil, "access token", true},
	} {
		s := f.compile(f.store, Config{Read: true, Upstream: brokerUpstream(kafka, f.signsIn(step.extensions))})
		if older != nil {
			_ = older.Close()
		}
		older = s
		waitFor(t, "one client with "+step.name, func() bool { return f.left() == 1 })
		c := f.client()
		if opened := c != last; opened != step.opens {
			t.Errorf("%s: another client is open %t, want %t", step.name, opened, step.opens)
		}
		last = c
		l, _ := f.lease(f.way(s, events))
		reads := l.Connection()
		for who, in := range map[string]*messaging.SignIn{"publishes": &c.Producer.SignIn, "reads": &reads.SignIn} {
			if got := saySignIn(t, in); got != step.want {
				t.Errorf("%s: what %s signs in with %s, want %s", step.name, who, got, step.want)
			}
			if got := f.tokenFor(in); got != "at-1" {
				t.Errorf("%s: what %s signs in with the token %s, want the first one", step.name, who, got)
			}
		}
		l.Release()
	}
}

// TestBrokerExtensionsStayOutOfSight checks that neither the process log nor
// /debug/upstreams shows the value of an extension when a broker refuses the sign-in.
func TestBrokerExtensionsStayOutOfSight(t *testing.T) {
	f := newTokenBrokers(t)
	f.signIn = func(p *messaging.Producer) error {
		if p.SignIn.Extensions["identityPoolId"] != "pool-of-nobody" {
			t.Errorf("the client signs in with %q", p.SignIn.Extensions)
		}
		return errors.New(`{"status":"invalid_request"}`)
	}
	f.compile(f.store, Config{Upstream: brokerUpstream(kafka, f.signsIn(map[string]string{"identityPoolId": "pool-of-nobody"}))})
	said := strings.Join(f.log.take(), "\n")
	if !strings.Contains(said, "invalid_request") {
		t.Errorf("the log says %q, want the refusal", said)
	}
	status, err := json.Marshal(f.m.Status())
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(status), events) {
		t.Errorf("the status is %s, want the Upstream", status)
	}
	for where, text := range map[string]string{"the process log": said, "/debug/upstreams": string(status)} {
		if strings.Contains(text, "pool-of-nobody") || strings.Contains(text, "identityPoolId") {
			t.Errorf("%s shows an extension: %s", where, text)
		}
	}
}

// TestBrokerFetchFails checks credentials that the Node cannot fetch: the client gets an error,
// one fetch counts under its reason, and the process log has one warning for it that names the
// Upstream.
func TestBrokerFetchFails(t *testing.T) {
	var reg *upstreamcred.Registry
	f := newBrokers(t, func(o *Options) {
		reg = upstreamcred.NewRegistry(upstreamcred.Options{Clock: o.Clock})
		o.Credentials = reg
	})
	runRegistry(t, reg)
	met := newMetrics()
	f.compile(nil, Config{Metrics: met.m, Upstream: brokerUpstream(kafka, func(s *v1alpha1.UpstreamSpec) {
		s.Messaging.Credentials = &v1alpha1.MessagingCredentials{SigV4: &v1alpha1.AISigV4{
			Region: "eu-west-1", Source: v1alpha1.SigV4CredentialsWebIdentity, RoleARN: "arn:aws:iam::1:role/r", WebIdentityTokenFile: filepath.Join(t.TempDir(), "absent"),
		}}
	})})
	f.log.take()
	if c, err := f.client().Producer.SignIn.AWS(t.Context()); err == nil {
		t.Fatalf("AWS = %+v without a token file", c)
	}
	var l []string
	waitFor(t, "the warning", func() bool { l = f.log.take(); return len(l) > 0 })
	total := uint64(0)
	for _, c := range met.fetches {
		total += c.get()
	}
	if total != 1 {
		t.Errorf("%d failed fetches are counted, want 1", total)
	}
	if len(l) != 1 || !strings.Contains(l[0], "level=WARN") || !strings.Contains(l[0], "upstream=events") {
		t.Errorf("the log says %q, want one warning that names the Upstream", l)
	}
}

// runRegistry runs reg until the test ends.
func runRegistry(t *testing.T, reg *upstreamcred.Registry) {
	t.Helper()
	ctx, stop := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- reg.Run(ctx) }()
	t.Cleanup(func() {
		stop()
		if err := <-done; err != nil {
			t.Errorf("Run = %v", err)
		}
	})
}

// TestBrokerCredentialsRefused checks credentials that the packages of their kind refuse:
// Check and Compile say so with the field of the Upstream.
func TestBrokerCredentialsRefused(t *testing.T) {
	f := newBrokers(t)
	c := Config{Upstream: brokerUpstream(kafka, func(s *v1alpha1.UpstreamSpec) {
		s.Messaging.Credentials = &v1alpha1.MessagingCredentials{SigV4: &v1alpha1.AISigV4{Region: "eu-west-1", Source: v1alpha1.SigV4CredentialsStatic}}
	})}
	for name, err := range map[string]error{
		"Check": f.m.Check(&c, secretStore{}),
		"Compile": func() error {
			_, err := f.m.Compile(t.Context(), Input{Upstreams: []Config{c}, Secrets: secretStore{}})
			return err
		}(),
	} {
		if codeOf(err) != "RZ-CFG-005" || !strings.Contains(err.Error(), "messaging.credentials.sigv4") {
			t.Errorf("%s = %v, want RZ-CFG-005 with the field", name, err)
		}
	}
}
