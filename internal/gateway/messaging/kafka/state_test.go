// Copyright 2027 Revington
// SPDX-License-Identifier: Apache-2.0

package kafka

import (
	"context"
	"fmt"
	"math"
	"strings"
	"testing"
	"time"

	"github.com/twmb/franz-go/pkg/kerr"
	"github.com/twmb/franz-go/pkg/kfake"
	"github.com/twmb/franz-go/pkg/kmsg"

	"github.com/ravindu-rev/ruralz/internal/gateway/messaging"
	"github.com/ravindu-rev/ruralz/internal/gateway/upstream/resilience"
	"github.com/ravindu-rev/ruralz/pkg/config/v1alpha1"
)

// wantStates fails unless the client told exactly these states, each "connected"
// or the kind and reason of why it is not.
func (r *rig) wantStates(want ...string) {
	r.t.Helper()
	var got []string
	for _, s := range r.told() {
		switch {
		case s.Connected:
			got = append(got, "connected")
		case s.Err.Reason != messaging.ReasonNone:
			got = append(got, s.Err.Reason.String())
		default:
			got = append(got, s.Err.Kind.String())
		}
	}
	if fmt.Sprint(got) != fmt.Sprint(want) {
		r.t.Errorf("states = %q, want %q", got, want)
	}
}

// paced fails unless the times follow each other at that pace.
func paced(t *testing.T, at []time.Time, pace messaging.Pace) {
	t.Helper()
	for i := 1; i < len(at); i++ {
		gap, least, most := at[i].Sub(at[i-1]), pace.Pause(i, 0), pace.Pause(i, math.MaxUint64)
		if gap < least || gap > most {
			t.Errorf("try %d came %v after the one before, want %v to %v", i+1, gap, least, most)
		}
	}
}

// TestConnectsWithoutAMessage checks that a client says that it is connected
// before anybody publishes, and that it keeps one connection open from then on.
func TestConnectsWithoutAMessage(t *testing.T) {
	bubble(t, 3, topics(3, "orders"), func(t *testing.T, r *rig) {
		r.open()
		// The library asks for the brokers by itself once an hour, of any of them,
		// and closes that connection when nothing has used it for a while.
		ones, minutes := 0, 180
		for range minutes {
			time.Sleep(time.Minute)
			switch n := len(r.net.open("")); n {
			case 1:
				ones++
			case 2:
			default:
				t.Errorf("%d connections are open without a message", n)
			}
		}
		if ones < minutes-10 {
			t.Errorf("the client had one connection in %d of %d minutes", ones, minutes)
		}
		r.wantStates("connected")
		if at := r.told()[0].at; at != 0 {
			t.Errorf("connected after %v, want at once", at)
		}
	})
}

// TestTellsThatEveryBrokerIsAway checks that a client finds out without a message
// that no broker answers any more, says so once, and finds them again.
func TestTellsThatEveryBrokerIsAway(t *testing.T) {
	bubble(t, 3, topics(3, "orders"), func(t *testing.T, r *rig) {
		r.open()
		r.connected()
		time.Sleep(25 * time.Second)
		cut := time.Since(r.begun)
		r.net.cut("", true)
		time.Sleep(10 * time.Minute)
		r.wantStates("connected", "connect")
		if late := r.told()[1].at - cut; late > lookGap {
			t.Errorf("the client noticed after %v, want %v at most", late, lookGap)
		}
		r.net.cut("", false)
		back := time.Since(r.begun)
		r.connected()
		r.wantStates("connected", "connect", "connected")
		if late := r.told()[2].at - back; late > messaging.Reconnect().Most {
			t.Errorf("the client was back after %v, want %v at most", late, messaging.Reconnect().Most)
		}
	})
}

// TestOneBrokerAway checks that the state of a client is that of its cluster: it
// stays connected while any broker answers.
func TestOneBrokerAway(t *testing.T) {
	bubble(t, 3, topics(3, "orders"), func(t *testing.T, r *rig) {
		r.open()
		r.connected()
		for range 10 {
			at := r.net.open("")[0].address
			r.net.cut(at, true)
			time.Sleep(time.Minute)
			if now := r.net.open(""); len(now) != 1 || now[0].address == at {
				t.Errorf("the client has %d connections, want one to another broker", len(now))
			}
			r.net.cut(at, false)
		}
		r.wantStates("connected")
	})
}

// TestReconnectPace checks how often a client dials a broker that is away.
func TestReconnectPace(t *testing.T) {
	bubble(t, 1, nil, func(t *testing.T, r *rig) {
		r.net.cut("", true)
		r.open()
		time.Sleep(10 * time.Minute)
		at := r.net.dialed(brokerAt(0))
		if len(at) < 20 {
			t.Errorf("%d dials in 10 minutes", len(at))
		}
		paced(t, at, messaging.Reconnect())
		r.wantStates("connect")
	})
}

// TestSignInPace checks that a client tries a refused sign-in again so slowly
// that it locks no account, with one try each time, whatever it has to publish.
func TestSignInPace(t *testing.T) {
	bubble(t, 1, []kfake.Opt{kfake.EnableSASL(), kfake.Superuser("PLAIN", "ruralz", "the password")}, func(t *testing.T, r *rig) {
		r.set.Addresses = append(r.set.Addresses, "127.0.0.1:9100", "127.0.0.1:9101")
		r.set.SignIn.Basic = basicSignIn(v1alpha1.MessagingMechanismPlain, "a wrong password")
		var at []time.Time
		r.watchRequests(kmsg.SASLAuthenticate, func(kmsg.Request) { at = append(at, time.Now()) })
		r.open()
		for range 100 {
			s := r.publish(t.Context(), message("orders", "", "v"))
			_ = s.end()
			r.failed(s, resilience.KindRefused, messaging.ReasonSignIn)
		}
		if len(at) < 10 {
			t.Errorf("%d sign-ins in %v", len(at), time.Since(r.begun))
		}
		paced(t, at, messaging.SignInAgain())
		r.wantStates(messaging.ReasonSignIn.String())
	})
}

// TestBrokerThatSaysNothing checks that a client does not wait for a broker that
// takes connections and then stays silent.
func TestBrokerThatSaysNothing(t *testing.T) {
	bubble(t, 1, topics(1, "orders"), func(t *testing.T, r *rig) {
		r.open()
		r.connected()
		r.cluster.Control(func(kmsg.Request) (kmsg.Response, error, bool) {
			r.cluster.KeepControl()
			return nil, nil, true
		})
		silent := time.Since(r.begun)
		r.until("away", func() bool { return len(r.told()) > 1 })
		r.wantStates("connected", "connect")
		// One look, and a try with the broker as itself and as a bootstrap address.
		most := lookEvery + answerTimeout + 2*(dialTimeout+r.set.HandshakeTimeout+signInTimeout+answerTimeout)
		if late := r.told()[1].at - silent; late > most {
			t.Errorf("the client noticed after %v, want %v at most", late, most)
		}
		if n := len(r.net.open("")); n != 0 {
			t.Errorf("%d connections to the silent broker are left", n)
		}
	})
}

// TestBootstrapAddressAway checks that a client connects through any of its
// addresses.
func TestBootstrapAddressAway(t *testing.T) {
	bubble(t, 1, topics(1, "orders"), func(t *testing.T, r *rig) {
		r.set.Addresses = []string{"127.0.0.1:9100", "127.0.0.1:9101", brokerAt(0)}
		r.net.silent["127.0.0.1:9101"] = true
		r.open()
		r.connected()
		if at := r.told()[0].at; at > dialTimeout {
			t.Errorf("connected after %v, want %v at most for one address that does not answer", at, dialTimeout)
		}
		r.must("orders", "", "v")
		r.wantStates("connected")
	})
}

// TestFollowsTheCluster checks that a client reaches a cluster whose brokers have
// all been replaced since it connected, though no bootstrap address answers any
// more.
func TestFollowsTheCluster(t *testing.T) {
	bubble(t, 2, topics(2, "orders"), func(t *testing.T, r *rig) {
		r.open()
		r.must("orders", "", "before")
		for i := range 2 {
			if _, _, err := r.cluster.AddNode(int32(10+i), 9200+i); err != nil {
				t.Fatal(err)
			}
		}
		time.Sleep(2 * lookEvery)
		for i := range 2 {
			if err := r.cluster.RemoveNode(int32(i)); err != nil {
				t.Fatal(err)
			}
		}
		for range 20 {
			r.must("orders", "", "after")
			time.Sleep(time.Second)
		}
		r.wantStates("connected")
		time.Sleep(2 * idleTimeout)
		for _, w := range r.net.open("") {
			if w.address != "127.0.0.1:9200" && w.address != "127.0.0.1:9201" {
				t.Errorf("the client is still connected to %s", w.address)
			}
		}
	})
}

// TestTLSFailure checks the state of a client that does not trust its brokers.
func TestTLSFailure(t *testing.T) {
	bubble(t, 1, []kfake.Opt{kfake.TLS(brokerTLS(t, newCA(t)))}, func(t *testing.T, r *rig) {
		// One address refuses connections, the other fails TLS. The state is the one
		// that says more, whichever the client asks last.
		r.set.Addresses = []string{brokerAt(0), "127.0.0.1:9100"}
		r.set.TLS = trusts(newCA(t))
		r.open()
		s := r.send("orders", "", "v")
		r.failed(s, resilience.KindTLS, messaging.ReasonNone)
		time.Sleep(10 * time.Minute)
		r.wantStates("tls")
	})
}

// TestTLS checks that a client reaches brokers over TLS, each by its own name.
func TestTLS(t *testing.T) {
	ca := newCA(t)
	bubble(t, 2, append(topics(2, "orders"), kfake.TLS(brokerTLS(t, ca))), func(_ *testing.T, r *rig) {
		r.set.TLS = trusts(ca)
		r.open()
		for i := range 10 {
			r.must("orders", fmt.Sprint(i), "v")
		}
		r.wantStates("connected")
	})
}

// TestCleartextToTLS checks that a client without TLS says what is wrong with a
// broker that has it.
func TestCleartextToTLS(t *testing.T) {
	bubble(t, 1, []kfake.Opt{kfake.TLS(brokerTLS(t, newCA(t)))}, func(t *testing.T, r *rig) {
		r.open()
		s := r.send("orders", "", "v")
		r.failed(s, resilience.KindConnect, messaging.ReasonNone)
		if s.err != nil && !strings.Contains(strings.ToLower(s.err.Error()), "tls") {
			t.Errorf("Publish = %v, want a hint at TLS", s.err)
		}
	})
}

// TestBrokerWithoutSASL checks that a broker that does not know the mechanism is
// one that refuses the sign-in.
func TestBrokerWithoutSASL(t *testing.T) {
	for _, mechanism := range []v1alpha1.MessagingMechanism{v1alpha1.MessagingMechanismPlain, v1alpha1.MessagingMechanismSCRAMSHA512} {
		t.Run(string(mechanism), func(t *testing.T) {
			bubble(t, 1, []kfake.Opt{kfake.EnableSASL(), kfake.Superuser("PLAIN", "ruralz", "the password")}, func(_ *testing.T, r *rig) {
				r.set.SignIn.Basic = basicSignIn(mechanism, "the password")
				r.cluster.ControlKey(int16(kmsg.SASLHandshake), func(req kmsg.Request) (kmsg.Response, error, bool) {
					r.cluster.KeepControl()
					resp := req.ResponseKind().(*kmsg.SASLHandshakeResponse)
					resp.ErrorCode = kerr.UnsupportedSaslMechanism.Code
					resp.SupportedMechanisms = []string{"GSSAPI"}
					return resp, nil, true
				})
				r.open()
				r.failed(r.send("orders", "", "v"), resilience.KindRefused, messaging.ReasonSignIn)
				r.wantStates(messaging.ReasonSignIn.String())
			})
		})
	}
}

// TestCloseLeavesNothing checks that no connection is left once Close returns,
// whatever the client was doing. That no goroutine is left, the bubble of every
// test checks.
func TestCloseLeavesNothing(t *testing.T) {
	ended, cancel := context.WithCancel(context.Background())
	cancel()
	for _, tc := range []struct {
		name    string
		prepare func(t *testing.T, r *rig)
	}{
		{"connected", func(_ *testing.T, r *rig) { r.connected() }},
		{"with messages sent", func(_ *testing.T, r *rig) {
			for i := range 10 {
				r.must("orders", fmt.Sprint(i), "v")
			}
		}},
		{"with a message under way", func(t *testing.T, r *rig) {
			r.must("orders", "", "v")
			r.net.hush(true)
			s := r.publish(t.Context(), message("orders", "", "stuck"))
			time.Sleep(time.Second)
			t.Cleanup(func() { _ = s.end() })
		}},
		{"with messages that wait", func(t *testing.T, r *rig) {
			r.must("orders", "", "v")
			r.net.cut("", true)
			for i := range 5 {
				s := r.publish(t.Context(), message("orders", fmt.Sprint(i), "stuck"))
				t.Cleanup(func() { _ = s.end() })
			}
			time.Sleep(time.Second)
		}},
		{"while it dials", func(_ *testing.T, r *rig) {
			r.connected()
			r.net.change(func() { r.net.silent[""] = true })
			r.net.drop("")
			time.Sleep(lookEvery + time.Second)
		}},
		{"while it signs in", func(_ *testing.T, r *rig) {
			r.cluster.Control(func(kmsg.Request) (kmsg.Response, error, bool) {
				r.cluster.KeepControl()
				return nil, nil, true
			})
			r.net.drop("")
			time.Sleep(time.Second)
		}},
		{"between two tries", func(_ *testing.T, r *rig) {
			r.net.cut("", true)
			time.Sleep(time.Minute)
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			bubble(t, 3, topics(12, "orders"), func(t *testing.T, r *rig) {
				r.open() //nolint:contextcheck // a client takes no context: Close ends it.
				tc.prepare(t, r)
				begun := time.Now()
				r.pub.Close(ended)
				if d := time.Since(begun); d != 0 {
					t.Errorf("Close took %v", d)
				}
				if n := len(r.net.open("")); n != 0 {
					t.Errorf("Close left %d connections", n)
				}
			})
		})
	}
}
