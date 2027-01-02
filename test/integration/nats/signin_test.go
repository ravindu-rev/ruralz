// Copyright 2027 Revington
// SPDX-License-Identifier: Apache-2.0

//go:build integration

package nats

import (
	"fmt"
	"testing"

	"github.com/nats-io/jwt/v2"
	"github.com/nats-io/nkeys"

	"github.com/ravindu-rev/ruralz/internal/gateway/messaging"
	"github.com/ravindu-rev/ruralz/internal/gateway/messaging/nats"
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

// operator returns the configuration of a server that knows its users by JWT, and
// the credentials file of a user of its account and of one of another account.
func operator(t *testing.T) (config, right, wrong string) {
	t.Helper()
	ok, op, _ := key(t, nkeys.CreateOperator)
	ak, ap, _ := key(t, nkeys.CreateAccount)
	stranger, _, _ := key(t, nkeys.CreateAccount)
	user := func(account nkeys.KeyPair) string {
		_, up, seed := key(t, nkeys.CreateUser)
		token := must[string](t)(jwt.NewUserClaims(up).Encode(account))
		return string(must[[]byte](t)(jwt.FormatUserConfig(token, []byte(seed))))
	}
	config = fmt.Sprintf("operator: %s\nresolver: MEMORY\nresolver_preload: { %s: %s }\n",
		must[string](t)(jwt.NewOperatorClaims(op).Encode(ok)), ap, must[string](t)(jwt.NewAccountClaims(ap).Encode(ok)))
	return config, user(ak), user(stranger)
}

// TestSignIn: each way to sign in works beside a client certificate and without
// one, and a server that refuses it is known for that.
func TestSignIn(t *testing.T) {
	each(t, func(t *testing.T, image string) {
		value := func(s string) secret.Value { return secret.NewValue([]byte(s)) }
		_, public, seed := key(t, nkeys.CreateUser)
		_, _, unknown := key(t, nkeys.CreateUser)
		vouched, credentials, strange := operator(t)
		for _, tc := range []struct {
			name, config string
			right, wrong messaging.SignIn
		}{
			{
				"basic", `authorization { user: "node", password: "pa ss" }`,
				messaging.SignIn{Basic: wiretest.Basic("node", "pa ss")},
				messaging.SignIn{Basic: wiretest.Basic("node", "pass")},
			},
			{"token", `authorization { token: "t0ken" }`, messaging.SignIn{Token: value("t0ken")}, messaging.SignIn{Token: value("token")}},
			{"nkey", `authorization { users: [ { nkey: ` + public + ` } ] }`, messaging.SignIn{NKey: value(seed)}, messaging.SignIn{NKey: value(unknown)}},
			{"jwt", vouched, messaging.SignIn{JWT: value(credentials)}, messaging.SignIn{JWT: value(strange)}},
		} {
			t.Run(tc.name, func(t *testing.T) {
				t.Parallel()
				tr := wiretest.NewTrust(t, "localhost", "127.0.0.1")
				s := start(t, image, tc.config+mutual+"allow_non_tls: true\n", tr.Files())
				for _, secured := range []bool{false, true} {
					for in, want := range map[*messaging.SignIn]bool{&tc.right: true, &tc.wrong: false, {}: false} {
						p := s.producer(t)
						if p.SignIn = *in; secured {
							p.TLS = tr.Client(true)
						}
						_, st := wiretest.Open(t, nats.Open, p)
						got := st.Await(t, "there", func(s messaging.State) bool { return s.Connected || s.Err != nil })
						if got.Connected != want || !want && !wiretest.Refused(got.Err, messaging.ReasonSignIn) {
							t.Errorf("state = %+v with TLS: %v, want that the client is signed in: %v", got, secured, want)
						}
					}
				}
			})
		}
	})
}

// TestTLS: a server that takes the user from the client certificate needs nothing
// else for the sign-in, and a connection without the right certificates is an
// error of kind tls.
func TestTLS(t *testing.T) {
	each(t, func(t *testing.T, image string) {
		tr := wiretest.NewTrust(t, "localhost", "127.0.0.1")
		s := start(t, image, `
authorization { users: [ { user: "CN=ruralz,O=Ruralz tests", permissions: { publish: "orders.>", subscribe: "_INBOX.ruralz.>" } } ] }
tls {
  cert_file: "/etc/nats/server.crt"
  key_file: "/etc/nats/server.key"
  ca_file: "/etc/nats/ca.crt"
  verify_and_map: true
  timeout: 30
}
`, tr.Files())
		for name, tc := range map[string]struct {
			change func(p *messaging.Producer)
			signed bool
		}{
			"a client certificate":  {func(p *messaging.Producer) { p.TLS = tr.Client(true) }, true},
			"no client certificate": {func(p *messaging.Producer) { p.TLS = tr.Client(false) }, false},
			"no TLS":                {func(*messaging.Producer) {}, false},
			"the CA of others":      {func(p *messaging.Producer) { p.TLS = wiretest.NewTrust(t, "localhost").Client(true) }, false},
		} {
			p := s.producer(t)
			tc.change(&p)
			_, st := wiretest.Open(t, nats.Open, p)
			got := st.Await(t, "there", func(s messaging.State) bool { return s.Connected || s.Err != nil })
			if got.Connected != tc.signed || !tc.signed && !wiretest.Of(got.Err, resilience.KindTLS) {
				t.Errorf("state = %+v with %s, want that the client is signed in: %v, and else an error of kind tls", got, name, tc.signed)
			}
		}
	})
}
