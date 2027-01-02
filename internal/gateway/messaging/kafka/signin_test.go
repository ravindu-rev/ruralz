// Copyright 2027 Revington
// SPDX-License-Identifier: Apache-2.0

package kafka

import (
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/twmb/franz-go/pkg/kerr"
	"github.com/twmb/franz-go/pkg/kfake"
	"github.com/twmb/franz-go/pkg/kmsg"
	"github.com/twmb/franz-go/pkg/sasl"
	"github.com/twmb/franz-go/pkg/sasl/aws"

	"github.com/ravindu-rev/ruralz/internal/gateway/messaging"
	"github.com/ravindu-rev/ruralz/internal/gateway/upstream/resilience"
	"github.com/ravindu-rev/ruralz/internal/secret"
	"github.com/ravindu-rev/ruralz/internal/testkit/pki"
	"github.com/ravindu-rev/ruralz/pkg/config/v1alpha1"
)

// signInUser is the user name of every sign-in with a password.
const signInUser = "ruralz"

func basicSignIn(mechanism v1alpha1.MessagingMechanism, password string) *messaging.Basic {
	return &messaging.Basic{Username: signInUser, Password: secret.NewValue([]byte(password)), Mechanism: mechanism}
}

// A bubble begins in the year 2000, and certificates are valid by its clock.
func validity() (time.Time, time.Time) {
	return time.Date(1999, 1, 1, 0, 0, 0, 0, time.UTC), time.Date(2100, 1, 1, 0, 0, 0, 0, time.UTC)
}

func newCA(t *testing.T) *pki.CA {
	t.Helper()
	from, to := validity()
	ca, err := pki.NewCA(pki.CAOptions{NotBefore: from, NotAfter: to})
	if err != nil {
		t.Fatal(err)
	}
	return ca
}

// brokerTLS returns the settings of brokers at 127.0.0.1 whose certificate is
// from ca.
func brokerTLS(t *testing.T, ca *pki.CA) *tls.Config {
	t.Helper()
	from, to := validity()
	leaf, err := ca.Issue(pki.LeafOptions{IPAddresses: []net.IP{net.IPv4(127, 0, 0, 1)}, Server: true, NotBefore: from, NotAfter: to})
	if err != nil {
		t.Fatal(err)
	}
	cfg, err := leaf.ServerTLS(nil)
	if err != nil {
		t.Fatal(err)
	}
	return cfg
}

// trusts is a messaging.Connection.TLS that trusts ca.
func trusts(ca *pki.CA) func(host string) *tls.Config {
	return func(host string) *tls.Config {
		return &tls.Config{RootCAs: ca.Pool(), ServerName: host, MinVersion: tls.VersionTLS12}
	}
}

// takes makes the cluster sign in by a mechanism that it does not have itself,
// each time for lifetime, or for as long as the connection lasts for zero. check
// returns what the broker answers to a message of a client, or the error that
// refuses it with its words. A client signs in again at any time, so check holds
// r.mu, and a test reads through r.with what that wrote.
func (r *rig) takes(mechanism string, lifetime time.Duration, check func(first string) (string, *kerr.Error)) {
	r.cluster.ControlKey(int16(kmsg.SASLHandshake), func(req kmsg.Request) (kmsg.Response, error, bool) {
		r.cluster.KeepControl()
		resp := req.ResponseKind().(*kmsg.SASLHandshakeResponse)
		resp.SupportedMechanisms = []string{mechanism}
		if got := req.(*kmsg.SASLHandshakeRequest).Mechanism; got != mechanism {
			r.t.Errorf("the client signs in by %s, want %s", got, mechanism)
		}
		return resp, nil, true
	})
	r.cluster.ControlKey(int16(kmsg.SASLAuthenticate), func(req kmsg.Request) (kmsg.Response, error, bool) {
		r.cluster.KeepControl()
		resp := req.ResponseKind().(*kmsg.SASLAuthenticateResponse)
		var answer string
		var err *kerr.Error
		r.with(func() { answer, err = check(string(req.(*kmsg.SASLAuthenticateRequest).SASLAuthBytes)) })
		if err != nil {
			resp.ErrorCode, resp.ErrorMessage = err.Code, kmsg.StringPtr(answer)
			return resp, nil, true //nolint:nilerr // the answer says that the broker refuses.
		}
		resp.SASLAuthBytes = []byte(answer)
		resp.SessionLifetimeMillis = lifetime.Milliseconds()
		return resp, nil, true
	})
}

// shows reports the secrets that the text of what has.
func shows(t *testing.T, what any, secrets ...string) {
	t.Helper()
	for _, text := range []string{fmt.Sprintf("%v", what), fmt.Sprintf("%+v", what), fmt.Sprintf("%#v", what)} {
		for _, s := range secrets {
			if strings.Contains(text, s) {
				t.Errorf("%.200q shows %q", text, s)
			}
		}
	}
}

// TestPasswords checks each mechanism for a user name and a password, with the
// right password and with a wrong one.
func TestPasswords(t *testing.T) {
	const password, wrong = "the right one, 32 bytes at least", "a wrong one that no error may show"
	for _, tc := range []struct {
		mechanism v1alpha1.MessagingMechanism
		name      string
	}{
		{v1alpha1.MessagingMechanismPlain, "PLAIN"},
		{v1alpha1.MessagingMechanismSCRAMSHA256, "SCRAM-SHA-256"},
		{v1alpha1.MessagingMechanismSCRAMSHA512, "SCRAM-SHA-512"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			opts := append(topics(3, "orders"), kfake.EnableSASL(), kfake.Superuser(tc.name, signInUser, password))
			bubble(t, 2, opts, func(t *testing.T, r *rig) {
				r.set.SignIn.Basic = basicSignIn(tc.mechanism, password)
				r.open()
				for i := range 10 {
					r.must("orders", fmt.Sprint(i), "v")
				}
				r.wantStates("connected")
				r.pub.Close(t.Context())
				r.settled()
				shows(t, r.pub, password)
				shows(t, r.pub.c, password)
			})
			bubble(t, 2, opts, func(t *testing.T, r *rig) {
				r.set.SignIn.Basic = basicSignIn(tc.mechanism, wrong)
				r.open()
				s := r.send("orders", "", "v")
				r.failed(s, resilience.KindRefused, messaging.ReasonSignIn)
				shows(t, s.err, wrong, password)
				r.wantStates(messaging.ReasonSignIn.String())
			})
		})
	}
}

// TestBrokerWithoutThePassword checks that a client leaves a broker that takes any
// password and cannot show that it knows it.
func TestBrokerWithoutThePassword(t *testing.T) {
	for _, mechanism := range []v1alpha1.MessagingMechanism{v1alpha1.MessagingMechanismSCRAMSHA256, v1alpha1.MessagingMechanismSCRAMSHA512} {
		t.Run(string(mechanism), func(t *testing.T) {
			bubble(t, 1, nil, func(t *testing.T, r *rig) {
				r.takes(strings.ToUpper(string(mechanism)), 0, func(got string) (string, *kerr.Error) {
					if nonce, first := strings.CutPrefix(got, "n,,n=ruralz,r="); first {
						return "r=" + nonce + "more,s=c2FsdCBvZiBhIGJyb2tlcg==,i=4096", nil
					}
					return "v=bm90IHRoZSBzaWduYXR1cmU=", nil
				})
				r.set.SignIn.Basic = basicSignIn(mechanism, "the password")
				r.open()
				s := r.send("orders", "", "v")
				r.failed(s, resilience.KindRefused, messaging.ReasonSignIn)
				if want := "broker: refused: " + messaging.ReasonSignIn.String() + ": " + errProof.Error(); s.err.Error() != want {
					t.Errorf("Publish = %q, want %q and no signature", s.err, want)
				}
			})
		})
	}
}

// TestAccessToken checks that a client signs in with an access token that is
// valid now: a new one for each connection, and again on an open one before the
// broker ends the session.
func TestAccessToken(t *testing.T) {
	bubble(t, 1, topics(1, "orders"), func(t *testing.T, r *rig) {
		var issued atomic.Int64
		used := map[string]bool{}
		r.takes("OAUTHBEARER", time.Minute, func(first string) (string, *kerr.Error) {
			token, begins := strings.CutPrefix(first, "n,,\x01auth=Bearer token-")
			token, ends := strings.CutSuffix(token, "\x01\x01")
			if !begins || !ends || used[token] {
				t.Errorf("the client signs in with %q, want a token that it has not used", first)
			}
			used[token] = true
			return "", nil
		})
		r.set.SignIn.AccessToken = func(context.Context) (string, error) { return fmt.Sprint("token-", issued.Add(1)), nil }
		r.open()
		const minutes = 20
		for range minutes {
			r.must("orders", "", "v")
			time.Sleep(time.Minute)
		}
		r.wantStates("connected")
		var n int
		r.with(func() { n = len(used) })
		if n < minutes || n > 4*minutes {
			t.Errorf("the client signed in %d times in %d minutes, want about once a minute on each of two connections", n, minutes)
		}
		if n := len(r.net.dialed(brokerAt(0))); n > 3 {
			t.Errorf("the client dialed %d times, want no new connection for a new token", n)
		}
	})
}

// TestExtensions checks that a client sends its SASL extensions beside the access token
// in the order of their names, which a map of Go does not keep: at each sign-in on a new
// connection, and at each one on an open connection.
func TestExtensions(t *testing.T) {
	extensions := map[string]string{
		"logicalCluster": "lkc-1a2b3c", "identityPoolId": "pool-a1,pool-b2", "Zone": "a=b\t~\r\n", "authority": "Bearer x", "a": "1", "b": "2",
	}
	const want = "Zone=a=b\t~\r\n\x01a=1\x01authority=Bearer x\x01b=2\x01identityPoolId=pool-a1,pool-b2\x01logicalCluster=lkc-1a2b3c\x01\x01"
	const minutes = 10
	for name, run := range map[string]func(r *rig) *network{
		"a publisher": func(r *rig) *network {
			r.open()
			for range minutes {
				r.must("orders", "", "v")
				time.Sleep(time.Minute)
			}
			r.wantStates("connected")
			return r.net
		},
		"a consumer": func(r *rig) *network {
			n := r.join()
			n.connected()
			time.Sleep(minutes * time.Minute)
			if got := n.told(); len(got) != 1 {
				r.t.Errorf("the states are %+v, want one", got)
			}
			return n.net
		},
	} {
		t.Run(name, func(t *testing.T) {
			bubble(t, 1, topics(1, "orders"), func(t *testing.T, r *rig) {
				var signed, issued atomic.Int64
				r.takes("OAUTHBEARER", time.Minute, func(first string) (string, *kerr.Error) {
					signed.Add(1)
					token, begins := strings.CutPrefix(first, "n,,\x01auth=Bearer token-")
					if _, got, _ := strings.Cut(token, "\x01"); !begins || got != want {
						t.Errorf("the client signs in with %q, want a token and then %q", first, want)
					}
					return "", nil
				})
				r.set.SignIn = messaging.SignIn{
					AccessToken: func(context.Context) (string, error) { return fmt.Sprint("token-", issued.Add(1)), nil },
					Extensions:  extensions,
				}
				dialed := len(run(r).dialed(brokerAt(0)))
				if n := int(signed.Load()); n < minutes || n <= dialed {
					t.Errorf("the client signed in %d times on %d connections in %d minutes, want it again on an open one", n, dialed, minutes)
				}
			})
		})
	}
}

// TestRefusedToken checks a token and a SASL extension that the broker refuses, in the
// two messages that OAUTHBEARER has for that.
func TestRefusedToken(t *testing.T) {
	for _, tc := range []struct {
		name, answer string
		extensions   map[string]string
	}{
		{"the token", `{"status":"invalid_token"}`, nil},
		{"an extension", `{"status":"invalid_request"}`, map[string]string{"identityPoolId": "the-pool-of-somebody"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			bubble(t, 1, nil, func(t *testing.T, r *rig) {
				r.takes("OAUTHBEARER", 0, func(got string) (string, *kerr.Error) {
					if got == "\x01" {
						return tc.answer, kerr.SaslAuthenticationFailed
					}
					if strings.Contains(got, "identityPoolId=the-pool-of-somebody\x01") != (tc.extensions != nil) {
						t.Errorf("the client signs in with %q", got)
					}
					return tc.answer, nil
				})
				r.set.SignIn.AccessToken = func(context.Context) (string, error) { return "a-token-of-somebody", nil }
				r.set.SignIn.Extensions = tc.extensions
				r.open()
				s := r.send("orders", "", "v")
				r.failed(s, resilience.KindRefused, messaging.ReasonSignIn)
				shows(t, s.err, "a-token-of-somebody", "the-pool-of-somebody")
				if !strings.Contains(s.err.Error(), tc.answer) {
					t.Errorf("Publish = %v, want the words of the broker", s.err)
				}
				r.wantStates(messaging.ReasonSignIn.String())
			})
		})
	}
}

// awsCredentials are those of the tests.
func awsCredentials(region string) messaging.AWSCredentials {
	return messaging.AWSCredentials{
		Region: region, AccessKeyID: "AKIDEXAMPLE",
		SecretKey:    secret.NewValue([]byte("the-secret-access-key")),
		SessionToken: secret.NewValue([]byte("the/session+token==")),
	}
}

// TestAWS checks what a client signs for Amazon MSK against the library's own
// mechanism, which takes the region from the name of an MSK broker and the time
// from the clock that the two share here.
func TestAWS(t *testing.T) {
	bubble(t, 1, nil, func(t *testing.T, r *rig) {
		const address = "b-1.demo.abc123.c2.kafka.eu-west-1.amazonaws.com:9098"
		for _, token := range []string{"", "the/session+token=="} {
			creds := awsCredentials("eu-west-1")
			creds.SessionToken = secret.NewValue([]byte(token))
			r.set.SignIn.AWS = func(context.Context) (messaging.AWSCredentials, error) { return creds, nil }
			c := &client{conn: &r.set.Connection, lines: newLines(&r.set.Connection, watch{lost: func(int32) {}})}
			mine, err := c.mechanism()
			if err != nil {
				t.Fatal(err)
			}
			library := aws.Auth{
				AccessKey: creds.AccessKeyID, SecretKey: "the-secret-access-key", SessionToken: token, UserAgent: clientID,
			}.AsManagedStreamingIAMMechanism()
			if mine.Name() != library.Name() {
				t.Errorf("the mechanism is %s, want %s", mine.Name(), library.Name())
			}
			var signed [2]map[string]string
			for i, m := range []sasl.Mechanism{mine, library} {
				_, first, err := m.Authenticate(t.Context(), address)
				if err != nil {
					t.Fatal(err)
				}
				if err := json.Unmarshal(first, &signed[i]); err != nil {
					t.Fatal(err)
				}
			}
			if !maps.Equal(signed[0], signed[1]) {
				t.Errorf("the client signs %q, want %q", signed[0], signed[1])
			}
		}
	})
}

// TestSignsInWithAWS checks a sign-in to a broker with a name of one's own, in
// the region of the credentials, and that each one is signed anew.
func TestSignsInWithAWS(t *testing.T) {
	bubble(t, 1, topics(1, "orders"), func(t *testing.T, r *rig) {
		dates := map[string]bool{}
		r.takes("AWS_MSK_IAM", time.Minute, func(first string) (string, *kerr.Error) {
			var got map[string]string
			if err := json.Unmarshal([]byte(first), &got); err != nil {
				t.Errorf("the client sends %q: %v", first, err)
			}
			if at, want := got["x-amz-credential"], "/ap-south-1/kafka-cluster/aws4_request"; !strings.HasSuffix(at, want) {
				t.Errorf("the credential is for %q, want the region ap-south-1", at)
			}
			if got["host"] != "127.0.0.1" || got["user-agent"] != "ruralz" || got["action"] != "kafka-cluster:Connect" {
				t.Errorf("the client signs %q", got)
			}
			dates[got["x-amz-date"]] = true
			shows(t, first, "the-secret-access-key")
			return `{"version":"2020_10_22","request-id":"1"}`, nil
		})
		r.set.SignIn.AWS = func(context.Context) (messaging.AWSCredentials, error) { return awsCredentials("ap-south-1"), nil }
		r.open()
		for range 5 {
			r.must("orders", "", "v")
			time.Sleep(time.Minute)
		}
		r.wantStates("connected")
		var n int
		r.with(func() { n = len(dates) })
		if n < 5 {
			t.Errorf("the client signed at %d times in five minutes, want once a minute", n)
		}
	})
}

// TestRefusedByAWS checks the two ways in which a broker of Amazon MSK refuses a
// sign-in.
func TestRefusedByAWS(t *testing.T) {
	for _, err := range []*kerr.Error{kerr.SaslAuthenticationFailed, nil} {
		t.Run(fmt.Sprintf("code=%t", err != nil), func(t *testing.T) {
			bubble(t, 1, nil, func(t *testing.T, r *rig) {
				r.takes("AWS_MSK_IAM", 0, func(string) (string, *kerr.Error) { return "", err })
				r.set.SignIn.AWS = func(context.Context) (messaging.AWSCredentials, error) { return awsCredentials("us-east-1"), nil }
				r.open()
				s := r.send("orders", "", "v")
				r.failed(s, resilience.KindRefused, messaging.ReasonSignIn)
				shows(t, s.err, "the-secret-access-key", "the/session+token==")
				r.wantStates(messaging.ReasonSignIn.String())
			})
		})
	}
}

// TestNoCredentials checks a client that cannot obtain what it signs in with: no
// broker refused it, so it connects again at the pace for one that is away.
func TestNoCredentials(t *testing.T) {
	cause := errors.New("the token endpoint answers 503")
	known := &messaging.Error{Kind: resilience.KindTimeout, Err: cause}
	for _, tc := range []struct {
		name string
		by   string
		in   messaging.SignIn
		kind resilience.Kind
	}{
		{"access token", "OAUTHBEARER", messaging.SignIn{AccessToken: func(context.Context) (string, error) { return "", cause }}, resilience.KindConnect},
		{"AWS", "AWS_MSK_IAM", messaging.SignIn{AWS: func(context.Context) (messaging.AWSCredentials, error) { return messaging.AWSCredentials{}, cause }}, resilience.KindConnect},
		{"with a kind", "OAUTHBEARER", messaging.SignIn{AccessToken: func(context.Context) (string, error) { return "", known }}, resilience.KindTimeout},
	} {
		t.Run(tc.name, func(t *testing.T) {
			bubble(t, 1, topics(1, "orders"), func(t *testing.T, r *rig) {
				r.takes(tc.by, 0, func(string) (string, *kerr.Error) { return "", nil })
				r.set.SignIn = tc.in
				r.open()
				s := r.send("orders", "", "v")
				r.failed(s, tc.kind, messaging.ReasonNone)
				if !errors.Is(s.err, cause) {
					t.Errorf("Publish = %v, want the cause", s.err)
				}
				time.Sleep(10 * time.Minute)
				paced(t, r.net.dialed(brokerAt(0)), messaging.Reconnect())
			})
		})
	}
}

// TestCredentialsTakeTooLong checks that a source of credentials that does not
// answer holds up a sign-in no longer than a broker may, and that it ends with
// the client.
func TestCredentialsTakeTooLong(t *testing.T) {
	bubble(t, 1, topics(1, "orders"), func(t *testing.T, r *rig) {
		r.takes("OAUTHBEARER", 0, func(string) (string, *kerr.Error) { return "", nil })
		var asked, ended atomic.Int64
		r.set.SignIn.AccessToken = func(ctx context.Context) (string, error) {
			asked.Add(1)
			defer ended.Add(1)
			<-ctx.Done()
			return "", context.Cause(ctx)
		}
		r.open()
		r.until("away", func() bool { return len(r.told()) > 0 })
		if at := r.told()[0].at; at != signInTimeout {
			t.Errorf("the client gave up after %v, want %v", at, signInTimeout)
		}
		r.wantStates("connect")
		r.until("asked again", func() bool { return asked.Load() > ended.Load() })
		gone, cancel := context.WithCancel(t.Context())
		cancel()
		r.pub.Close(gone)
		if asked.Load() != ended.Load() {
			t.Error("the source of credentials still works for a closed client")
		}
	})
}

// TestCredentialsGoAway checks what a client tells that can no longer renew its
// sign-in on an open connection.
func TestCredentialsGoAway(t *testing.T) {
	bubble(t, 1, topics(1, "orders"), func(_ *testing.T, r *rig) {
		r.takes("OAUTHBEARER", time.Minute, func(string) (string, *kerr.Error) { return "", nil })
		var gone atomic.Bool
		r.set.SignIn.AccessToken = func(context.Context) (string, error) {
			if gone.Load() {
				return "", errors.New("the token endpoint is away")
			}
			return "a-token", nil
		}
		r.open()
		r.must("orders", "", "v")
		gone.Store(true)
		time.Sleep(2 * time.Minute)
		r.wantStates("connected", "connect")
		r.failed(r.send("orders", "", "v"), resilience.KindConnect, messaging.ReasonNone)
		gone.Store(false)
		r.connected()
		r.must("orders", "", "v")
		r.wantStates("connected", "connect", "connected")
	})
}

// TestUnknownMechanism checks that Open fails for a mechanism that no broker has.
func TestUnknownMechanism(t *testing.T) {
	set := messaging.Producer{Connection: messaging.Connection{
		Addresses: []string{brokerAt(0)}, SignIn: messaging.SignIn{Basic: basicSignIn("gssapi", "the password")},
	}}
	if _, err := Open(set); err == nil {
		t.Error("Open = nil, want an error")
	}
	set.SignIn = messaging.SignIn{}
	set.Compression = "brotli"
	if _, err := Open(set); err == nil {
		t.Error("Open = nil, want an error")
	}
}
