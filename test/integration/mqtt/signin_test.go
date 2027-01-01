// Copyright 2027 Revington
// SPDX-License-Identifier: Apache-2.0

//go:build integration

package mqtt

import (
	"testing"

	"github.com/ravindu-rev/ruralz/internal/gateway/messaging"
	"github.com/ravindu-rev/ruralz/internal/gateway/messaging/mqtt"
	"github.com/ravindu-rev/ruralz/internal/gateway/messaging/wire/wiretest"
	"github.com/ravindu-rev/ruralz/internal/gateway/upstream/resilience"
	"github.com/ravindu-rev/ruralz/pkg/config/v1alpha1"
)

// TestSignIn: a user signs in with a password, beside a client certificate and
// without one, or with the certificate alone where the broker takes the user from
// it.
func TestSignIn(t *testing.T) {
	each(t, func(t *testing.T, image string) {
		tr := wiretest.NewTrust(t, "localhost", "127.0.0.1")
		files := tr.Files()
		files["passwords"] = passwords(t, "node")
		b := start(t, image, `
password_file /mosquitto/config/passwords
allow_anonymous false
listener 1883
listener 8883
certfile /mosquitto/config/server.crt
keyfile /mosquitto/config/server.key
listener 8884
certfile /mosquitto/config/server.crt
keyfile /mosquitto/config/server.key
cafile /mosquitto/config/ca.crt
require_certificate true
listener 8885
certfile /mosquitto/config/server.crt
keyfile /mosquitto/config/server.key
cafile /mosquitto/config/ca.crt
require_certificate true
use_identity_as_username true
`, files, "1883", "8883", "8884", "8885")
		const signedIn, refused, untrusted = "signed in", "refused", "untrusted"
		right, wrong := wiretest.Basic("node", "p"), wiretest.Basic("node", "pass")
		for _, tc := range []struct {
			name string
			port string
			tls  *wiretest.Trust
			cert bool
			user *messaging.Basic
			want string
		}{
			{"a password", "1883", nil, false, right, signedIn},
			{"a wrong password", "1883", nil, false, wrong, refused},
			{"nothing", "1883", nil, false, nil, refused},
			{"a password over TLS", "8883", tr, false, right, signedIn},
			{"a wrong password over TLS", "8883", tr, false, wrong, refused},
			{"a password to a broker that nobody vouches for", "8883", wiretest.NewTrust(t, "localhost"), false, right, untrusted},
			{"a password beside a client certificate", "8884", tr, true, right, signedIn},
			{"a client certificate alone", "8884", tr, true, nil, refused},
			{"a password without the client certificate", "8884", tr, false, right, untrusted},
			{"the user of a client certificate", "8885", tr, true, nil, signedIn},
		} {
			p := b.producer(t, tc.port)
			if p.SignIn.Basic = tc.user; tc.tls != nil {
				p.TLS = tc.tls.Client(tc.cert)
			}
			_, st := wiretest.Open(t, mqtt.Open, p)
			state := st.Await(t, "there", func(s messaging.State) bool { return s.Connected || s.Err != nil })
			got := ""
			switch {
			case state.Connected:
				got = signedIn
			case wiretest.Refused(state.Err, messaging.ReasonSignIn):
				got = refused
			case wiretest.Of(state.Err, resilience.KindTLS):
				got = untrusted
			}
			if got != tc.want {
				t.Errorf("state = %+v with %s, want %s", state, tc.name, tc.want)
			}
		}
	})
}

// TestPermissions: what docs/architecture/07-multi-protocol.md "Signing in to
// brokers" gives the user of a Node is enough to publish, and is needed.
func TestPermissions(t *testing.T) {
	each(t, func(t *testing.T, image string) {
		files := map[string]string{"passwords": passwords(t, "node", "admin"), "permissions": "user node\ntopic write orders/#\nuser admin\ntopic readwrite #\n"}
		b := start(t, image, `
password_file /mosquitto/config/passwords
acl_file /mosquitto/config/permissions
allow_anonymous false
listener 1883
`, files, "1883")
		arrives := b.listen(t, "#")
		for acks, want := range map[v1alpha1.MessagingAcks]messaging.Reason{
			v1alpha1.MessagingAcksAll: messaging.ReasonNotAllowed,
			// Nobody tells the client what becomes of such a message.
			v1alpha1.MessagingAcksNone: messaging.ReasonNone,
		} {
			p := b.producer(t, "1883")
			p.SignIn.Basic, p.Acks = wiretest.Basic("node", "p"), acks
			c, st := open(t, p)
			for range 2 { // The refused message costs the next one nothing.
				if err := wiretest.Publish(t, c, &messaging.Message{Topic: "billing/created"}); want == messaging.ReasonNone && err != nil || want != messaging.ReasonNone && !wiretest.Refused(err, want) {
					t.Errorf("Publish = %v to another topic with acks %s, want %v", err, acks, want)
				}
				if err := wiretest.Publish(t, c, &messaging.Message{Topic: "orders/created"}); err != nil {
					t.Errorf("Publish = %v with the permissions that a Node needs, acks %s", err, acks)
				}
				if got := wiretest.Soon(t, arrives, "the message"); got.Topic != "orders/created" {
					t.Errorf("there came a message to %s", got.Topic)
				}
			}
			stayed(t, st)
		}
	})
}
