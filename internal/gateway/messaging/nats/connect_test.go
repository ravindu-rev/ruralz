// Copyright 2027 Revington
// SPDX-License-Identifier: Apache-2.0

package nats

import (
	"crypto/tls"
	"encoding/json"
	"errors"
	"io"
	"net"
	"slices"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/nats-io/nats-server/v2/server"
	"github.com/nats-io/nats.go"

	"github.com/ravindu-rev/ruralz/internal/clock/clocktest"
	"github.com/ravindu-rev/ruralz/internal/gateway/messaging"
	"github.com/ravindu-rev/ruralz/internal/gateway/messaging/wire/wiretest"
	"github.com/ravindu-rev/ruralz/internal/gateway/upstream/resilience"
)

func newTrust(t *testing.T) *wiretest.Trust {
	t.Helper()
	return wiretest.NewTrust(t, "127.0.0.1", "nats.example")
}

// A server says its INFO before TLS or takes TLS from the first byte, and the
// client gets on with each.
func TestTLS(t *testing.T) {
	tr := newTrust(t)
	for _, tc := range []struct {
		name   string
		mutual bool
		change func(o *server.Options)
		// plain says that the client has no TLS.
		plain bool
		want  resilience.Kind
	}{
		{"required", false, func(*server.Options) {}, false, resilience.KindNone},
		{"mutual", true, func(o *server.Options) { o.TLSVerify = true }, false, resilience.KindNone},
		{"offered", false, func(o *server.Options) { o.AllowNonTLS = true }, false, resilience.KindNone},
		{"from the first byte", false, func(o *server.Options) { o.TLSHandshakeFirst = true }, false, resilience.KindNone},
		{"from the first byte or after the INFO", false, func(o *server.Options) {
			o.TLSHandshakeFirst, o.TLSHandshakeFirstFallback = true, time.Hour
		}, false, resilience.KindNone},
		{"not offered", false, func(o *server.Options) { o.TLSConfig = nil }, false, resilience.KindTLS},
		{"without a client certificate", false, func(o *server.Options) { o.TLSVerify = true }, false, resilience.KindConnect},
		{"required of a client without it", false, func(*server.Options) {}, true, resilience.KindTLS},
		{"offered to a client without it", false, func(o *server.Options) { o.AllowNonTLS = true }, true, resilience.KindNone},
	} {
		t.Run(tc.name, func(t *testing.T) {
			o := &server.Options{TLSTimeout: wiretest.Patience.Seconds()}
			o.TLSConfig = tr.Server(false)
			tc.change(o)
			if o.TLSVerify {
				o.TLSConfig = tr.Server(true)
			}
			s := listening(t, o)
			p := outside(s, clocktest.New(wiretest.Epoch()))
			if !tc.plain {
				p.TLS = tr.Client(tc.mutual)
			}
			c, st := open(t, p)
			if tc.want != resilience.KindNone {
				got := st.Away(t)
				// With TLS 1.3 a client learns only after its handshake that the
				// server does not take its certificate.
				if got.Kind != tc.want && (tc.want != resilience.KindConnect || got.Kind != resilience.KindTLS) {
					t.Errorf("state = %v, want an error of kind %v", got, tc.want)
				}
				return
			}
			st.Connected(t)
			listenInside(t, s, tr, o)
			if err := wiretest.Publish(t, c, &messaging.Message{Topic: "orders", ID: "1", Value: []byte("x")}); err != nil {
				t.Errorf("Publish = %v", err)
			}
		})
	}
}

// listenInside confirms the messages to orders within the server itself.
func listenInside(t *testing.T, s *server.Server, tr *wiretest.Trust, o *server.Options) {
	t.Helper()
	with := nats.GetDefaultOptions()
	with.Url, with.TLSHandshakeFirst = s.ClientURL(), o.TLSHandshakeFirst
	if o.TLSConfig != nil {
		with.Secure, with.TLSConfig = true, tr.Client(true)("127.0.0.1")
	}
	nc, err := with.Connect()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(nc.Close)
	if _, err := nc.Subscribe("orders", func(m *nats.Msg) { _ = m.Respond([]byte(stored(nil))) }); err != nil {
		t.Fatal(err)
	}
	if err := nc.Flush(); err != nil {
		t.Fatal(err)
	}
}

// What a server says before its TLS can be anything.
func TestGreeting(t *testing.T) {
	tr := newTrust(t)
	full := func(err error) bool { return wiretest.Refused(err, messaging.ReasonQuota) }
	protocol := func(err error) bool { return wiretest.Of(err, resilience.KindConnect) && errors.Is(err, errProtocol) }
	for _, tc := range []struct {
		name, says string
		// plain and secured check the error of a client without and with TLS.
		plain, secured func(err error) bool
	}{
		{"a server that is full", "-ERR 'maximum connections exceeded'\r\n", full, full},
		{"another protocol", "HTTP/1.1 400 Bad Request\r\n\r\n", protocol, func(err error) bool {
			return wiretest.Of(err, resilience.KindTLS) && errors.Is(err, errProtocol)
		}},
		{"no JSON", "INFO {\r\n", protocol, func(err error) bool { return wiretest.Of(err, resilience.KindTLS) && errors.Is(err, errProtocol) }},
		{"a line without an end", "INFO " + strings.Repeat("x", longestLine), func(err error) bool {
			return wiretest.Of(err, resilience.KindConnect) && errors.Is(err, errLine)
		}, func(err error) bool { return wiretest.Of(err, resilience.KindTLS) && errors.Is(err, errLine) }},
		{"nothing", "", func(err error) bool { return wiretest.Of(err, resilience.KindConnect) && errors.Is(err, io.EOF) }, func(err error) bool {
			return wiretest.Of(err, resilience.KindTLS)
		}},
		{"more than its INFO before TLS", strings.Replace(greeting, "INFO {", `INFO {"tls_required":true,`, 1) + "\r\nPONG\r\n", func(err error) bool {
			return wiretest.Of(err, resilience.KindTLS) && errors.Is(err, errNeedsTLS)
		}, func(err error) bool { return wiretest.Of(err, resilience.KindTLS) }},
		{"no TLS", greeting + "\r\n", nil, func(err error) bool { return wiretest.Of(err, resilience.KindTLS) && errors.Is(err, errNoTLS) }},
	} {
		for _, secured := range []bool{false, true} {
			name, ok := tc.name+" in cleartext", tc.plain
			if secured {
				name, ok = tc.name+" before TLS", tc.secured
			}
			if ok == nil {
				continue
			}
			t.Run(name, func(t *testing.T) {
				synctest.Test(t, func(t *testing.T) {
					s := newStage(t)
					s.play("s:1", func(p *peer) {
						go func() { _, _ = io.Copy(io.Discard, p.conn) }()
						_, _ = io.WriteString(p.conn, tc.says)
					})
					p := s.Producer("s:1")
					if secured {
						p.TLS = tr.Client(false)
					}
					_, st := open(t, p)
					if got := st.Away(t); !ok(got) {
						t.Errorf("state = %v", got)
					}
				})
			})
		}
	}
}

// A server may fall silent at any point of the way to a connection.
func TestConnectingIsBounded(t *testing.T) {
	tr := newTrust(t)
	quiet := func(p *peer) { _, _ = io.Copy(io.Discard, p.conn) }
	for _, tc := range []struct {
		name    string
		secured bool
		want    resilience.Kind
		script  func(p *peer)
	}{
		{"before its INFO", false, resilience.KindConnect, quiet},
		{"before TLS", true, resilience.KindTLS, quiet},
		{"after its INFO", false, resilience.KindConnect, func(p *peer) { p.say(greeting); quiet(p) }},
		{"after the sign-in", false, resilience.KindConnect, func(p *peer) {
			p.say(greeting)
			for line := ""; line != "PING"; line, _, _ = p.next() {
				continue
			}
			p.say("PONG")
			quiet(p)
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				s := newStage(t)
				s.play("s:1", tc.script)
				p := s.Producer("s:1")
				if tc.secured {
					p.TLS = tr.Client(false)
				}
				_, st := open(t, p)
				wiretest.Armed(t, s.Clock, 5*time.Second)
				s.Clock.Pass(5*time.Second - 1)
				time.Sleep(5 * time.Millisecond)
				if all := st.All(); len(all) > 0 {
					t.Fatalf("state = %v too early", all)
				}
				s.Clock.Pass(1)
				if got := st.Away(t); got.Kind != tc.want {
					t.Errorf("state = %v, want an error of kind %v", got, tc.want)
				}
			})
		})
	}
}

// The name tells an operator which Node a connection is of.
func TestConnectionName(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s := newStage(t)
		connects := make(chan string, 1)
		s.play("s:1", func(p *peer) {
			p.say(greeting)
			line, _, _ := p.next()
			connects <- line
			p.serve(p.ignore)
		})
		open(t, s.Producer("s:1"))
		var says struct {
			Name     string `json:"name"`
			Verbose  bool   `json:"verbose"`
			Headers  bool   `json:"headers"`
			NoReply  bool   `json:"no_responders"`
			User     string `json:"user"`
			Password string `json:"pass"`
		}
		line := <-connects
		if err := json.Unmarshal([]byte(strings.TrimPrefix(line, "CONNECT ")), &says); err != nil {
			t.Fatalf("the client says %q: %v", line, err)
		}
		if says.Name != "ruralz-"+wiretest.Node || says.Verbose || !says.Headers || !says.NoReply || says.User != "" || says.Password != "" {
			t.Errorf("the client says %+v", says)
		}
	})
}

// The client goes to the servers that a cluster tells as well, without TLS only
// while it shows no credentials or stays on the loopback interface.
func TestToldAddresses(t *testing.T) {
	const tells = `"connect_urls":["10.0.0.2:4222","127.0.0.1:4333","b.example:4222","nonsense"]`
	told := strings.Replace(greeting, "INFO {", "INFO {"+tells+",", 1)
	all := []string{"10.0.0.2:4222", "127.0.0.1:4333", "b.example:4222"}
	for _, tc := range []struct {
		name            string
		signIn, secured bool
		// late says that the server tells them again once the client is signed in.
		late bool
		want []string
	}{
		{"without credentials", false, false, false, all},
		{"with credentials in cleartext", true, false, false, all[1:2]},
		{"before TLS", true, true, false, nil},
		{"with TLS", true, true, true, all},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				s, tr := newStage(t), newTrust(t)
				seen := make(chan struct{})
				s.PlayTLS("s:1", func(conn net.Conn) {
					p := newPeer(conn)
					if tc.secured {
						p = p.secure(strings.Replace(told, "INFO {", `INFO {"tls_required":true,`, 1), tr.Server(false))
					} else {
						p.say(told)
					}
					for pings := 0; pings < 2; {
						line, _, ok := p.next()
						if !ok {
							return
						}
						if line != "PING" {
							continue
						}
						if pings++; tc.late && pings == 2 {
							p.say(told)
						}
						p.say("PONG")
					}
					select { // The connection lasts until the test has seen it.
					case <-seen:
					case <-t.Context().Done():
					}
				})
				p := s.Producer("s:1")
				if tc.signIn {
					p.SignIn.Basic = wiretest.Basic("u", "p")
				}
				if tc.secured {
					secured := tr.Client(false)
					p.TLS = func(string) *tls.Config { return secured("nats.example") }
				}
				_, st := open(t, p)
				st.Connected(t)
				s.play("s:1", nil)
				close(seen)
				for deadline := time.Now().Add(wiretest.Patience); ; time.Sleep(time.Millisecond) {
					asked := s.Asked()
					if n := len(asked); n >= 2+len(tc.want)+1 {
						round := slices.Clone(asked[1 : 1+len(tc.want)+1])
						slices.Sort(round)
						if want := append(slices.Clone(tc.want), "s:1"); !slices.Equal(round, want) {
							t.Errorf("the client went to %v, want %v", round, want)
						}
						return
					}
					if time.Now().After(deadline) {
						t.Fatalf("the client went to %v alone", asked)
					}
					s.Clock.Pass(time.Second)
				}
			})
		})
	}
}

// An address of the Upstream that is none at all is no reason to stop.
func TestAnAddressWithoutAPort(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s := newStage(t)
		_, st := open(t, s.Producer("nats.example"))
		if got := st.Away(t); got.Kind != resilience.KindConnect || len(s.Asked()) != 0 {
			t.Errorf("state = %v after %v", got, s.Asked())
		}
	})
}

// Each connection waits for its confirmations at a place that nobody can guess.
func TestInboxesDiffer(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		a, b := newInbox(), newInbox()
		if a == b || !strings.HasPrefix(a, "_INBOX.ruralz.") || !strings.HasSuffix(a, ".") || len(a) != len("_INBOX.ruralz.")+26+1 {
			t.Errorf("the inboxes are %q and %q", a, b)
		}
	})
}
