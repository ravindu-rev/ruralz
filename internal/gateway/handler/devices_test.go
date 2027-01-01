// Copyright 2027 Revington
// SPDX-License-Identifier: Apache-2.0

package handler

import (
	"context"
	"crypto/pbkdf2"
	"crypto/sha256"
	"crypto/tls"
	"encoding/base64"
	"encoding/hex"
	"math/big"
	"net"
	"net/http"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/ravindu-rev/ruralz/internal/egress"
	"github.com/ravindu-rev/ruralz/internal/filter"
	"github.com/ravindu-rev/ruralz/internal/filter/builtin"
	"github.com/ravindu-rev/ruralz/internal/gateway/device"
	"github.com/ravindu-rev/ruralz/internal/gateway/device/devicetest"
	"github.com/ravindu-rev/ruralz/internal/gateway/handler/handlertest"
	"github.com/ravindu-rev/ruralz/internal/gateway/ingress"
	"github.com/ravindu-rev/ruralz/internal/gateway/ingress/ingresstest"
	"github.com/ravindu-rev/ruralz/internal/gateway/mqtt/packet"
	"github.com/ravindu-rev/ruralz/internal/gateway/snapshot"
	"github.com/ravindu-rev/ruralz/internal/identity"
	"github.com/ravindu-rev/ruralz/internal/testkit/mockidp"
	"github.com/ravindu-rev/ruralz/internal/testkit/pki"
	"github.com/ravindu-rev/ruralz/internal/tlsconf"
	"github.com/ravindu-rev/ruralz/pkg/config/v1alpha1"
)

// revocations is the revocation list of a Node, which its test writes.
type revocations struct {
	identity.NopRevoker
	mu sync.Mutex
	on map[string]bool
}

// set puts what on the list or takes it off.
func (r *revocations) set(what string, revoked bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.on[what] = revoked
}

func (r *revocations) has(what string) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.on[what]
}

func (r *revocations) RevokedJWT(_, _, jti, _ string, _ time.Time) bool { return r.has(jti) }
func (r *revocations) RevokedAPIKey(digest [32]byte) bool {
	return r.has(hex.EncodeToString(digest[:]))
}
func (r *revocations) RevokedBasic(username string) bool          { return r.has(username) }
func (r *revocations) RevokedCert(_ []byte, serial *big.Int) bool { return r.has(serial.String()) }

// issuer is an identity provider on this machine, whose time is epoch. A Node meets it over a real
// connection, so it stays outside of the bubble that a test may have for the Node.
type issuer struct {
	*mockidp.Server
	guard *egress.Guard
	tls   *tls.Config
}

// newIssuer returns one that runs until the test ends. It closes each connection after its answer, so that a
// Node that has the keys waits for nothing of it.
func newIssuer(t *testing.T) *issuer {
	t.Helper()
	ca, err := pki.NewCA(pki.CAOptions{})
	if err != nil {
		t.Fatal(err)
	}
	leaf, err := ca.Server("127.0.0.1")
	if err != nil {
		t.Fatal(err)
	}
	with, err := leaf.ServerTLS(nil)
	if err != nil {
		t.Fatal(err)
	}
	guard, err := egress.ParseAllow("127.0.0.1")
	if err != nil {
		t.Fatal(err)
	}
	idp, err := mockidp.Start(t.Context(), mockidp.Config{TLS: with, Now: epoch})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = idp.Close() })
	idp.SetJWKSOverride(mockidp.Override{Header: http.Header{"Connection": {"close"}}})
	client := tlsconf.Client(ca.Pool())
	client.Time = func() time.Time { return leaf.Cert.NotBefore.Add(time.Hour) }
	return &issuer{Server: idp, guard: guard, tls: client}
}

// fleet is a Node with devices. Each of its listeners signs them in by a Policy of another type, whose
// name it has: the Handler runs that, with the Filters of the release, and a Runner of the test what the
// devices publish.
type fleet struct {
	*served
	srv     *device.Server
	runner  *ingresstest.Runner
	idp     *issuer
	ca      *pki.CA
	revoked *revocations
	// serverTLS is what the listener with TLS shakes hands by.
	serverTLS *tls.Config
	serve     func(rec device.Conn, conn net.Conn)
}

// The listeners of a fleet.
const (
	tokens       = "tokens"
	keys         = "keys"
	names        = "names"
	certificates = "certificates"
)

// newFleet returns a fleet that has the keys of idp, and serves everything.
func newFleet(t *testing.T, idp *issuer) *fleet {
	t.Helper()
	f := &fleet{runner: ingresstest.NewRunner(), idp: idp, revoked: &revocations{on: make(map[string]bool)}}
	var err error
	if f.ca, err = pki.NewCA(pki.CAOptions{NotBefore: epoch().Add(-time.Hour), NotAfter: epoch().Add(24 * time.Hour)}); err != nil {
		t.Fatal(err)
	}
	own, err := f.ca.Issue(pki.LeafOptions{CommonName: "node", DNSNames: []string{"mqtt.example"}, Server: true, NotBefore: f.ca.Cert.NotBefore, NotAfter: f.ca.Cert.NotAfter})
	if err != nil {
		t.Fatal(err)
	}
	if f.serverTLS, err = own.ServerTLS(nil); err != nil {
		t.Fatal(err)
	}
	f.serverTLS.ClientAuth, f.serverTLS.Time = tls.RequestClientCert, epoch
	f.served = newServed(t, nil, func(sent) reply { return reply{status: http.StatusOK} }, func(o *kitOptions) {
		o.env = map[string]string{"RURALZ_SECRET_CA": string(f.ca.CertPEM), "RURALZ_SECRET_CRT": string(own.ChainPEM), "RURALZ_SECRET_KEY": string(own.KeyPEM)}
		o.filters = func(b *builtin.Options) { b.Guard, b.TLS, b.Revoker = idp.guard, idp.tls, f.revoked }
	})
	f.srv, err = device.New(device.Options{Gate: f.h, Runner: f.runner, Snapshots: f.holder, Budget: f.budget, Streams: f.streams, Clock: f.clk})
	if err != nil {
		t.Fatal(err)
	}
	// The loops of the Node wait by then, as apply says. The keys of the issuer have one of their own.
	f.apply(nil, edge(""))
	f.load(everything())
	ctx, cut := context.WithCancel(context.Background())
	var all sync.WaitGroup
	all.Go(func() {
		if err := f.srv.Run(ctx); err != nil {
			t.Errorf("Run() = %v", err)
		}
	})
	f.serve = func(rec device.Conn, conn net.Conn) { all.Go(func() { f.srv.ServeConn(ctx, rec, conn) }) }
	t.Cleanup(func() { cut(); all.Wait() })
	return f
}

// bundled is what a test changes of the Bundle of a fleet: the config of two Policies, as JSON, and more
// resources.
type bundled struct {
	audiences, subjects string
	more                []string
}

// everything is the Bundle that a fleet begins with.
func everything() bundled { return bundled{audiences: `["devices"]`, subjects: `[]`} }

// The credentials of devices for the listeners keys and names: a good one, and one that a test revokes.
const (
	goodKey, goneKey   = "rk-meter-7", "rk-meter-6"
	goodUser, goneUser = "meter-7", "meter-6"
	passWord           = "pa:ss"
)

func digestOf(key string) string {
	sum := sha256.Sum256([]byte(key))
	return hex.EncodeToString(sum[:])
}

// load has the Node serve b, and the device server hear of it. The when of the Policy keys names all that a
// sign-in is in CEL.
func (f *fleet) load(b bundled) *snapshot.Snapshot {
	f.t.Helper()
	listener := func(name, protocol, port, extra string) string {
		return "    - name: " + name + "\n      protocol: " + protocol + "\n      port: " + port + "\n" + extra + "      mqtt: {authentication: " + name + "}\n"
	}
	const fromEnv = "{secretRef: {provider: env, name: RURALZ_SECRET_"
	docs := []string{
		edge(listener(tokens, "mqtt", "1883", "") + listener(keys, "mqtt", "1884", "") + listener(names, "mqtt", "1885", "") +
			listener(certificates, "mqtts", "8883", "      tls:\n        certificates:\n          - name: node\n            certificate: "+fromEnv+"CRT}}\n            privateKey: "+fromEnv+"KEY}}\n")),
		policy(tokens, v1alpha1.PolicyTypeAuthJWT, `{"issuers":[{"issuer":"`+f.idp.Issuer()+`","jwksUrl":"`+f.idp.JWKSURL()+`","audiences":`+b.audiences+`}]}`, ""),
		policy(keys, v1alpha1.PolicyTypeAuthAPIKey, "{}", "  when: 'route == null && consumer == null && auth == null && request.method == \"CONNECT\" && request.scheme == \"mqtt\" && "+
			"request.path == \"\" && request.host == \"\" && size(request.headers) == 0 && source.ip == \"192.0.2.7\"'\n"),
		policy(names, v1alpha1.PolicyTypeAuthBasic, "{}", ""),
		policy(certificates, v1alpha1.PolicyTypeAuthMTLS, `{"caCertificate":{"secretRef":{"provider":"env","name":"RURALZ_SECRET_CA"}},"subjects":`+b.subjects+`}`, ""),
		resource("Consumer", "meters", "  credentials:\n"+
			"    apiKeys: [{name: a, hash: \"sha256:"+digestOf(goodKey)+"\"}, {name: b, hash: \"sha256:"+digestOf(goneKey)+"\"}]\n"+
			"    jwt: [{issuer: \""+f.idp.Issuer()+"\", subject: meter-7}]\n"+
			"    basic: [{username: "+goodUser+", hash: \""+hashed(f.t, goodUser)+"\"}, {username: "+goneUser+", hash: \""+hashed(f.t, goneUser)+"\"}]\n"+
			"    certificates: [{name: a, subject: \""+nameOf("meter-7")+"\"}]\n"),
	}
	s := f.apply(nil, append(docs, b.more...)...)
	f.srv.Revised()
	return s
}

// nameOf is the subject of the certificate of a device.
func nameOf(cn string) string { return "CN=" + cn + ",O=Ruralz tests" }

// hashed returns the hash of passWord for the user name user.
func hashed(t *testing.T, user string) string {
	t.Helper()
	salt := sha256.Sum256([]byte(user))
	sum, err := pbkdf2.Key(sha256.New, passWord, salt[:16], identity.DefaultIterations, sha256.Size)
	if err != nil {
		t.Fatal(err)
	}
	enc := base64.RawURLEncoding
	return identity.BasicHashPrefix + enc.EncodeToString(salt[:16]) + ":" + enc.EncodeToString(sum)
}

// shown is a credential as a device shows it: in its CONNECT, or as the certificate of its TLS session.
type shown struct {
	connect func(*packet.Connect)
	cert    *pki.Leaf
}

// token is the credential of a device with a token of the identity provider, which has the claims.
func (f *fleet) token(claims map[string]any) shown {
	f.t.Helper()
	with := map[string]any{"aud": "devices", "sub": "meter-7"}
	for k, v := range claims {
		with[k] = v
	}
	tok, err := f.idp.Mint(mockidp.ES256, with)
	if err != nil {
		f.t.Fatal(err)
	}
	return shown{connect: devicetest.Secret(tok)}
}

// certificate is the credential of a device with a certificate of ca.
func (f *fleet) certificate(ca *pki.CA, until time.Time) shown {
	f.t.Helper()
	leaf, err := ca.Issue(pki.LeafOptions{CommonName: "meter-7", Client: true, NotBefore: epoch().Add(-time.Hour), NotAfter: until})
	if err != nil {
		f.t.Fatal(err)
	}
	return shown{cert: leaf}
}

// dial returns a device with a connection to the listener name, where it shows c once it signs in.
func (f *fleet) dial(v packet.Version, name string, c shown) *devicetest.Device {
	f.t.Helper()
	l := listenerOf(f.holder.Active(), name)
	rec := handlertest.NewConn(name, "192.0.2.7:50123")
	rec.MetricsV, rec.MQTTV = l.Metrics, l.MQTT
	near, far := net.Pipe()
	if l.TLS != nil {
		rec.CertRequested = l.TLS.RequestClientCert
		with, err := pki.ClientTLS(f.ca, c.cert)
		if err != nil {
			f.t.Fatal(err)
		}
		with.ServerName, with.Time = "mqtt.example", epoch
		near, far = tls.Server(near, f.serverTLS), tls.Client(far, with)
	}
	f.serve(rec, near)
	return devicetest.New(f.t, far, v)
}

// knock has d sign in with c, and returns what it hears.
func knock(d *devicetest.Device, c shown) string {
	if c.connect == nil {
		c.connect = func(*packet.Connect) {}
	}
	return d.SignIn(c.connect)
}

// enter returns a device that has signed in with c on the listener name.
func (f *fleet) enter(v packet.Version, name string, c shown) *devicetest.Device {
	f.t.Helper()
	d := f.dial(v, name, c)
	if got, want := knock(d, c), "CONNACK 0x00"; got != want {
		f.t.Fatalf("%s: the device hears %s, want %s", name, got, want)
	}
	return d
}

// heard checks what d hears next. A device of 3.1.1 hears no DISCONNECT.
func heard(t *testing.T, d *devicetest.Device, want ...string) {
	t.Helper()
	for _, w := range want {
		if d.Version() != packet.V5 && strings.HasPrefix(w, "DISCONNECT") {
			continue
		}
		if got := d.Hears(); got != w {
			t.Errorf("the device hears %s, want %s", got, w)
		}
	}
}

// TestDevicePolicies covers docs/architecture/07-multi-protocol.md "MQTT listeners", the sign-in, with the Filters of
// the four Policy types: a good credential lets a device in, whose messages then run as its Consumer, and a bad one,
// none at all and a revoked one each have their reason. The end of a credential that is revoked later is the
// end of its connection.
func TestDevicePolicies(t *testing.T) {
	f := newFleet(t, newIssuer(t))
	stranger, err := pki.NewCA(pki.CAOptions{NotBefore: epoch().Add(-time.Hour), NotAfter: epoch().Add(time.Hour)})
	if err != nil {
		t.Fatal(err)
	}
	good, gone := f.certificate(f.ca, epoch().Add(time.Hour)), f.certificate(f.ca, epoch().Add(time.Hour))
	token := f.token(map[string]any{"jti": "j7"})
	for _, tt := range []struct {
		name, method string
		good, bad    shown
		code         string
		gone         shown
		// is and was are the good and the revoked credential on the revocation list.
		is, was string
	}{
		{tokens, filter.MethodJWT, token, f.token(map[string]any{"aud": "others"}), "RZ-AUTH-003", f.token(map[string]any{"jti": "j6"}), "j7", "j6"},
		{keys, filter.MethodAPIKey, shown{connect: devicetest.Secret(goodKey)}, shown{connect: devicetest.Secret("rk-other")}, "RZ-AUTH-002", shown{connect: devicetest.Secret(goneKey)}, digestOf(goodKey), digestOf(goneKey)},
		{names, filter.MethodBasic, shown{connect: devicetest.As(goodUser, passWord)}, shown{connect: devicetest.As(goodUser, "pass")}, "RZ-AUTH-002", shown{connect: devicetest.As(goneUser, passWord)}, goodUser, goneUser},
		{certificates, filter.MethodMTLS, good, f.certificate(stranger, epoch().Add(time.Hour)), "RZ-AUTH-002", gone, good.cert.Cert.SerialNumber.String(), gone.cert.Cert.SerialNumber.String()},
	} {
		f.revoked.set(tt.was, true)
		for _, v := range []packet.Version{packet.V5, packet.V311} {
			t.Run(tt.name+"/"+v.String(), func(t *testing.T) {
				for what, c := range map[string]struct {
					shown
					code string
				}{
					"a bad one": {tt.bad, tt.code}, "none": {shown{}, "RZ-AUTH-001"}, "a revoked one": {tt.gone, "RZ-AUTH-004"},
				} {
					want := "CONNACK 0x86 " + c.code
					if v != packet.V5 {
						want = "CONNACK 0x04"
					}
					d := f.dial(v, tt.name, c.shown)
					if got := knock(d, c.shown); got != want {
						t.Errorf("with %s the device hears %s, want %s", what, got, want)
					}
					heard(t, d, devicetest.Closed)
				}

				before := len(f.runner.Arrivals())
				d := f.enter(v, tt.name, tt.good)
				d.Publish(1, "meters/7", "21.5")
				heard(t, d, "PUBACK 1 0x00")
				a := f.runner.Await(t, before+1)[before]
				if id := a.Device.Identity; id == nil || id.Consumer == nil || id.Consumer.Name != "meters" || id.Method != tt.method {
					t.Errorf("the message is from %+v", id)
				}
				if got := a.Listener + " " + a.Scheme; got != tt.name+" mqtt" && got != certificates+" mqtts" {
					t.Errorf("the message came by %s", got)
				}
				f.revoked.set(tt.is, true)
				defer f.revoked.set(tt.is, false)
				d.Send(&packet.Pingreq{})
				heard(t, d, "DISCONNECT 0x87", devicetest.Closed)
			})
		}
	}
}

// TestDeviceCredentialExpires: the connection of a device ends with its token, for which the Node has 60 s of
// tolerance, and with its certificate.
func TestDeviceCredentialExpires(t *testing.T) {
	idp := newIssuer(t)
	// The tools that all tests share belong to no bubble.
	if _, err := sharedPreview(); err != nil {
		t.Fatal(err)
	}
	for _, v := range []packet.Version{packet.V5, packet.V311} {
		for _, name := range []string{tokens, certificates} {
			t.Run(name+"/"+v.String(), func(t *testing.T) {
				synctest.Test(t, func(t *testing.T) {
					const open = 90 * time.Second
					f := newFleet(t, idp)
					c := f.token(map[string]any{"exp": epoch().Add(open - time.Minute).Unix()})
					if name == certificates {
						c = f.certificate(f.ca, epoch().Add(open))
					}
					show := c.connect
					c.connect = func(p *packet.Connect) {
						if show != nil {
							show(p)
						}
						p.KeepAlive = 600
					}
					d := f.enter(v, name, c)
					synctest.Wait()
					f.clk.Advance(open - time.Second)
					d.Goes()
					synctest.Wait()
					f.clk.Advance(time.Second)
					heard(t, d, "DISCONNECT 0xA0", devicetest.Closed)
				})
			})
		}
	}
}

// TestRevisionOfASignIn covers docs/architecture/07-multi-protocol.md "Life of a connection": a Revision that changes
// anything of the Policy that signed a device in ends its connection with that reason, whether or not the Policy
// would take the credential as it is now. The message that was at work ends before that, by the snapshot that it has
// pinned. A Revision that changes something else ends nothing.
func TestRevisionOfASignIn(t *testing.T) {
	f := newFleet(t, newIssuer(t))
	const more = `[{"subject":"CN=meter-7,O=Ruralz tests"},{"subject":"CN=meter-8,O=Ruralz tests"}]`
	for _, tt := range []struct {
		name, listener string
		change         func(b *bundled)
		ends           bool
	}{
		{"an audience more", tokens, func(b *bundled) { b.audiences = `["devices","tools"]` }, true},
		{"another audience", tokens, func(b *bundled) { b.audiences = `["tools"]` }, true},
		{"a subject more", certificates, func(b *bundled) { b.subjects = more }, true},
		{"another subject", certificates, func(b *bundled) { b.subjects = `[{"subject":"CN=meter-8,O=Ruralz tests"}]` }, true},
		{"the subjects of another Policy", tokens, func(b *bundled) { b.subjects = more }, false},
		{"another Consumer", tokens, func(b *bundled) {
			b.more = []string{resource("Consumer", "others", "  credentials:\n    jwt: [{issuer: \""+f.idp.Issuer()+"\", subject: meter-8}]\n")}
		}, false},
	} {
		for _, v := range []packet.Version{packet.V5, packet.V311} {
			t.Run(tt.name+"/"+v.String(), func(t *testing.T) {
				b := everything()
				b.subjects = `[{"subject":"CN=meter-7,O=Ruralz tests"}]`
				f.load(b)
				began, end := make(chan struct{}), make(chan struct{})
				// It does with the snapshot what the request handler does.
				f.runner.Answer(func(_ context.Context, a *ingress.Arrival) ingress.Ending {
					pin := new(snapshot.PinnedRequest)
					s := f.holder.Pin(0, pin)
					defer f.holder.Unpin(s, 0, pin)
					if !a.Fits(s) {
						return ingress.Ending{Superseded: true}
					}
					began <- struct{}{}
					<-end
					if !a.Fits(s) {
						t.Error("the message does not fit the snapshot any more that it has pinned")
					}
					return ingress.Ending{Status: http.StatusAccepted}
				})
				c := f.token(nil)
				if tt.listener == certificates {
					c = f.certificate(f.ca, epoch().Add(time.Hour))
				}
				d := f.enter(v, tt.listener, c)
				d.Publish(1, "meters/7", "21.5")
				<-began
				before := f.holder.Active()
				tt.change(&b)
				after := f.load(b)
				a := f.runner.Arrivals()[len(f.runner.Arrivals())-1]
				if !a.Fits(before) {
					t.Error("the message does not fit the snapshot before")
				}
				if got := a.Fits(after); got == tt.ends {
					t.Errorf("a message that pins the snapshot now fits it: %v", got)
				}
				close(end)
				heard(t, d, "PUBACK 1 0x00")
				if tt.ends {
					heard(t, d, "DISCONNECT 0x98", devicetest.Closed)
					return
				}
				d.Goes()
				d.Leave()
			})
		}
	}
}
