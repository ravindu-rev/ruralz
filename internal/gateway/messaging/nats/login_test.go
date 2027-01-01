// Copyright 2027 Revington
// SPDX-License-Identifier: Apache-2.0

package nats

import (
	"encoding/base64"
	"encoding/json"
	"strings"
	"testing"
	"testing/synctest"

	"github.com/nats-io/jwt/v2"
	"github.com/nats-io/nats-server/v2/server"
	"github.com/nats-io/nkeys"

	"github.com/ravindu-rev/ruralz/internal/clock/clocktest"
	"github.com/ravindu-rev/ruralz/internal/gateway/messaging"
	"github.com/ravindu-rev/ruralz/internal/gateway/messaging/wire/wiretest"
	"github.com/ravindu-rev/ruralz/internal/gateway/upstream/resilience"
	"github.com/ravindu-rev/ruralz/internal/secret"
)

// must ends the test at an error that no test is about.
func must[T any](t *testing.T) func(v T, err error) T {
	return func(v T, err error) T {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
		return v
	}
}

// key returns a key with its public part and its seed.
func key(t *testing.T, create func() (nkeys.KeyPair, error)) (k nkeys.KeyPair, public, seed string) {
	t.Helper()
	k = must[nkeys.KeyPair](t)(create())
	return k, must[string](t)(k.PublicKey()), string(must[[]byte](t)(k.Seed()))
}

// operator is how a server knows its users by JWT.
type operator struct {
	t       *testing.T
	claims  *jwt.OperatorClaims
	account nkeys.KeyPair
	known   *server.MemAccResolver
}

func newOperator(t *testing.T) *operator {
	t.Helper()
	ok, op, _ := key(t, nkeys.CreateOperator)
	ak, ap, _ := key(t, nkeys.CreateAccount)
	o := &operator{t: t, claims: jwt.NewOperatorClaims(op), account: ak, known: &server.MemAccResolver{}}
	must[string](t)(o.claims.Encode(ok))
	if err := o.known.Store(ap, must[string](t)(jwt.NewAccountClaims(ap).Encode(ok))); err != nil {
		t.Fatal(err)
	}
	return o
}

// user returns a credentials file of a new user that account vouches for.
func (o *operator) user(account nkeys.KeyPair) (credentials, seed string) {
	o.t.Helper()
	_, up, seed := key(o.t, nkeys.CreateUser)
	token := must[string](o.t)(jwt.NewUserClaims(up).Encode(account))
	return string(must[[]byte](o.t)(jwt.FormatUserConfig(token, []byte(seed)))), seed
}

func value(s string) secret.Value { return secret.NewValue([]byte(s)) }

// Each way to sign in works with and without a client certificate beside it, and
// a server that refuses it says so.
func TestSignIn(t *testing.T) {
	_, public, seed := key(t, nkeys.CreateUser)
	_, _, wrong := key(t, nkeys.CreateUser)
	op := newOperator(t)
	credentials, _ := op.user(op.account)
	stranger, _, _ := key(t, nkeys.CreateAccount)
	strange, _ := op.user(stranger)
	decorated := "-----BEGIN USER NKEY SEED-----\n" + seed + "\n------END USER NKEY SEED------\n"
	tr := newTrust(t)
	for _, tc := range []struct {
		name   string
		server func(o *server.Options)
		right  []messaging.SignIn
		wrong  messaging.SignIn
	}{
		{
			"basic", func(o *server.Options) { o.Username, o.Password = "ruralz", "p'a s\"s" },
			[]messaging.SignIn{{Basic: wiretest.Basic("ruralz", "p'a s\"s")}},
			messaging.SignIn{Basic: wiretest.Basic("ruralz", "pass")},
		},
		{
			"token", func(o *server.Options) { o.Authorization = "t0ken" },
			[]messaging.SignIn{{Token: value("t0ken")}},
			messaging.SignIn{Token: value("token")},
		},
		{
			"nkey", func(o *server.Options) { o.Nkeys = []*server.NkeyUser{{Nkey: public}} },
			[]messaging.SignIn{{NKey: value(seed)}, {NKey: value(" " + seed + "\n")}, {NKey: value(decorated)}},
			messaging.SignIn{NKey: value(wrong)},
		},
		{
			"jwt", func(o *server.Options) {
				o.TrustedOperators, o.AccountResolver = []*jwt.OperatorClaims{op.claims}, op.known
			},
			[]messaging.SignIn{{JWT: value(credentials)}},
			messaging.SignIn{JWT: value(strange)},
		},
	} {
		for _, mutual := range []bool{false, true} {
			name := tc.name
			if mutual {
				name += " beside a client certificate"
			}
			t.Run(name, func(t *testing.T) {
				o := &server.Options{}
				tc.server(o)
				if mutual {
					o.TLSConfig, o.TLSVerify, o.TLSTimeout = tr.Server(true), true, wiretest.Patience.Seconds()
				}
				s := listening(t, o)
				try := func(in messaging.SignIn) messaging.State {
					p := outside(s, clocktest.New(wiretest.Epoch()))
					if p.SignIn = in; mutual {
						p.TLS = tr.Client(true)
					}
					_, st := open(t, p)
					return st.Await(t, "there", func(s messaging.State) bool { return s.Connected || s.Err != nil })
				}
				for i, in := range tc.right {
					if got := try(in); !got.Connected {
						t.Errorf("state = %v with sign-in %d, want that the client is signed in", got.Err, i)
					}
				}
				if got := try(tc.wrong); got.Connected || !wiretest.Refused(got.Err, messaging.ReasonSignIn) {
					t.Errorf("state = %+v, want a refused sign-in", got)
				}
				if got := try(messaging.SignIn{}); got.Connected || !wiretest.Refused(got.Err, messaging.ReasonSignIn) {
					t.Errorf("state = %+v without credentials, want a refused sign-in", got)
				}
			})
		}
	}
}

// A seed that no server could take is an error of the configuration. Nobody
// learns from the error what it was.
func TestOpenRefusesBrokenSecrets(t *testing.T) {
	op := newOperator(t)
	credentials, seed := op.user(op.account)
	_, _, account := key(t, nkeys.CreateAccount)
	token, _, _ := strings.Cut(strings.SplitN(credentials, "\n", 2)[1], "\n")
	seedless, _, _ := strings.Cut(credentials, "-----BEGIN USER")
	for _, tc := range []struct {
		name string
		in   messaging.SignIn
	}{
		{"no seed", messaging.SignIn{NKey: value("s3cret")}},
		{"the seed of an account", messaging.SignIn{NKey: value(account)}},
		{"a seed with a wrong check sum", messaging.SignIn{NKey: value(seed[:len(seed)-1] + "!")}},
		{"half a seed", messaging.SignIn{NKey: value(seed[:20])}},
		{"no credentials file", messaging.SignIn{JWT: value("s3cret")}},
		{"a credentials file without the seed", messaging.SignIn{JWT: value(seedless)}},
		{"a credentials file without the marks", messaging.SignIn{JWT: value(token + "\n" + seed + "\n")}},
		{"a seed in place of a credentials file", messaging.SignIn{JWT: value(seed)}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				p := newStage(t).Producer("s:1")
				p.SignIn = tc.in
				c, err := Open(p)
				if err == nil {
					c.Close(wiretest.Canceled())
					t.Fatal("Open takes it")
				}
				for _, part := range []string{"s3cret", seed, seed[:12], account, account[:12], token[:40]} {
					if strings.Contains(err.Error(), part) {
						t.Errorf("Open = %v, which tells the secret", err)
					}
				}
			})
		})
	}
}

func TestOpenRefusesWhatNoServerCouldTake(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s := newStage(t)
		if _, err := Open(s.Producer()); err == nil {
			t.Error("Open takes an Upstream without addresses")
		}
		p := s.Producer("s:1")
		p.Acks = "leader"
		if _, err := Open(p); err == nil {
			t.Error("Open takes acks that NATS does not have")
		}
	})
}

// The client proves that it has the seed by what it signs, and the seed is in
// nothing that it sends.
func TestTheSeedStaysHere(t *testing.T) {
	op := newOperator(t)
	credentials, seed := op.user(op.account)
	pair := must[nkeys.KeyPair](t)(nkeys.FromSeed([]byte(seed)))
	public := must[string](t)(pair.PublicKey())
	for name, in := range map[string]messaging.SignIn{"nkey": {NKey: value(seed)}, "jwt": {JWT: value(credentials)}} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				s := newStage(t)
				said := make(chan string, 1)
				s.play("s:1", func(p *peer) {
					p.say(strings.Replace(greeting, "INFO {", `INFO {"nonce":"n0nce",`, 1))
					line, _, _ := p.next()
					said <- line
					p.serve(p.ignore)
				})
				p := s.Producer("s:1")
				p.SignIn = in
				_, st := open(t, p)
				st.Connected(t)
				line := <-said
				if strings.Contains(line, seed) || strings.Contains(line, seed[2:20]) {
					t.Error("the client sends its seed")
				}
				var says struct{ NKey, JWT, Sig string }
				if err := json.Unmarshal([]byte(strings.TrimPrefix(line, "CONNECT ")), &says); err != nil {
					t.Fatal(err)
				}
				signature := must[[]byte](t)(base64.RawURLEncoding.DecodeString(says.Sig))
				if err := pair.Verify([]byte("n0nce"), signature); err != nil {
					t.Errorf("the client signs something else than the challenge: %v", err)
				}
				if name == "nkey" && says.NKey != public || name == "jwt" && !strings.Contains(credentials, says.JWT) {
					t.Errorf("the client says %q and %q", says.NKey, says.JWT)
				}
			})
		})
	}
}

// A server without a challenge knows no NKeys, and no other try helps either.
func TestAServerWithoutNKeys(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		_, _, seed := key(t, nkeys.CreateUser)
		s := newStage(t)
		s.play("s:1", func(p *peer) { p.say(greeting); p.serve(p.ignore) })
		p := s.Producer("s:1")
		p.SignIn.NKey = value(seed)
		_, st := open(t, p)
		if got := st.Away(t); !wiretest.Refused(got, messaging.ReasonSignIn) {
			t.Errorf("state = %v, want a refused sign-in", got)
		}
	})
}

// What a server says when it ends a connection.
func TestFarewell(t *testing.T) {
	for _, tc := range []struct {
		text             string
		before, signedIn resilience.Kind
		reason           messaging.Reason
	}{
		{"Authorization Violation", resilience.KindRefused, resilience.KindRefused, messaging.ReasonSignIn},
		{"User Authentication Expired", resilience.KindRefused, resilience.KindRefused, messaging.ReasonSignIn},
		{"User Authentication Revoked", resilience.KindRefused, resilience.KindRefused, messaging.ReasonSignIn},
		{"Account Authentication Expired", resilience.KindRefused, resilience.KindRefused, messaging.ReasonSignIn},
		{"maximum connections exceeded", resilience.KindRefused, resilience.KindRefused, messaging.ReasonQuota},
		{"maximum account active connections exceeded", resilience.KindRefused, resilience.KindRefused, messaging.ReasonQuota},
		{"Connection throttling is active. Please try again later.", resilience.KindRefused, resilience.KindRefused, messaging.ReasonBusy},
		{"Secure Connection - TLS Required", resilience.KindTLS, resilience.KindTLS, messaging.ReasonNone},
		{"Stale Connection", resilience.KindConnect, resilience.KindReset, messaging.ReasonNone},
		{"Maximum Payload Violation", resilience.KindConnect, resilience.KindReset, messaging.ReasonNone},
		{"something new", resilience.KindConnect, resilience.KindReset, messaging.ReasonNone},
	} {
		t.Run(tc.text, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				for signedIn, want := range map[bool]resilience.Kind{false: tc.before, true: tc.signedIn} {
					if got := farewell(tc.text, signedIn); got.Kind != want || got.Reason != tc.reason || !strings.Contains(got.Error(), tc.text) {
						t.Errorf("farewell(%v) = %v, want %v %v", signedIn, got, want, tc.reason)
					}
				}
			})
		})
	}
}
