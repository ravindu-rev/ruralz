// Copyright 2027 Revington
// SPDX-License-Identifier: Apache-2.0

//go:build integration

package mqtt

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/eclipse/paho.golang/paho"

	"github.com/ravindu-rev/ruralz/internal/clock"
	"github.com/ravindu-rev/ruralz/internal/clock/clocktest"
	"github.com/ravindu-rev/ruralz/internal/gateway/ingress"
	"github.com/ravindu-rev/ruralz/internal/gateway/ingress/ingresstest"
	"github.com/ravindu-rev/ruralz/internal/gateway/messaging"
	"github.com/ravindu-rev/ruralz/internal/gateway/messaging/mqtt"
	"github.com/ravindu-rev/ruralz/internal/gateway/messaging/wire/wiretest"
)

// source returns a source that reads orders/# from the listener on port in the
// group orders, one message at a time.
func (b *broker) source(t *testing.T, port string) *ingresstest.Bench {
	t.Helper()
	return sourceOf(b.producer(t, port).Connection)
}

func sourceOf(way messaging.Connection) *ingresstest.Bench {
	return &ingresstest.Bench{
		Kind: ingresstest.MQTT,
		Open: mqtt.OpenConsumer,
		Subscription: ingress.Subscription{
			Connection: way, Topics: []string{"orders/#"}, Group: "orders", MaxInFlight: 1, MaxValueBytes: 1 << 20, MaxHeaderBytes: 64 << 10,
		},
	}
}

// reads returns a source with most messages in Work at a time, once it has
// subscribed.
func reads(t *testing.T, with *ingresstest.Bench, most int) *ingresstest.Reader {
	t.Helper()
	with.Subscription.MaxInFlight = most
	r := ingresstest.Read(t, with)
	r.Connected(t)
	return r
}

// pings lets the time pass after which a connection that has nothing else to say says that it
// is there. The broker is another program, so no bubble of testing/synctest knows when it has
// had its turn: the test moves the clock itself, and no Reader does.
func pings(t *testing.T, clk *clocktest.Fake) {
	t.Helper()
	wiretest.Armed(t, clk, 5*time.Second)
	clk.Advance(5 * time.Second)
}

// kept reports an error unless the source told nothing but that it takes messages.
func kept(t *testing.T, r *ingresstest.Reader) {
	t.Helper()
	if all := r.States(); len(all) != 1 {
		t.Errorf("the source told %v, want that it stays connected", all)
	}
}

// inOrder returns the next n messages that Work gets, in the order of their values,
// which it does.
func inOrder(t *testing.T, r *ingresstest.Reader, n int) []string {
	t.Helper()
	items := r.Some(t, n)
	for _, i := range items {
		i.End(true)
	}
	return ingresstest.Values(items)
}

// TestConsume: what another program publishes comes to Work as it was sent,
// whatever its quality of service, and the broker hears once it is done.
func TestConsume(t *testing.T) {
	each(t, func(t *testing.T, image string) {
		b := start(t, image, "log_type all\nlistener 1883\nallow_anonymous true\n", nil, "1883")
		r := reads(t, b.source(t, "1883"), 1)
		c, _ := b.operator(t, "publisher")
		for qos := range byte(3) {
			if _, err := c.Publish(t.Context(), &paho.Publish{
				QoS: qos, Topic: "orders/created", Payload: []byte("{\"n\":1}\x00"),
				Properties: &paho.PublishProperties{ContentType: "application/json", User: paho.UserProperties{{Key: "x-b", Value: "2"}, {Key: "x-a", Value: "é"}, {Key: "x-b", Value: ""}}},
			}); err != nil {
				t.Fatal(err)
			}
			i := r.Next(t)
			want := []messaging.Header{{Name: "x-b", Value: "2"}, {Name: "x-a", Value: "é"}, {Name: "x-b", Value: ""}}
			if i.Topic != "orders/created" || string(i.Value) != "{\"n\":1}\x00" || i.ContentType != "application/json" || !slices.Equal(i.Headers, want) || i.Position != "" || !i.Time.IsZero() {
				t.Errorf("QoS %d: Work gets %+v", qos, *i.Message)
			}
			i.End(true)
			if _, err := c.Publish(t.Context(), &paho.Publish{QoS: qos, Topic: "orders/empty"}); err != nil {
				t.Fatal(err)
			}
			if i = r.Next(t); i.Topic != "orders/empty" || i.Value == nil || len(i.Value) != 0 || len(i.Headers) != 0 {
				t.Errorf("QoS %d: Work gets %+v, want a value of no bytes", qos, *i.Message)
			}
			i.End(true)
		}
		// What was published with QoS 2 comes with QoS 1, and nobody confirms QoS 0.
		if all := b.logs(t, "Received PUBACK from ruralz-"+wiretest.Node, 4); strings.Count(all, "Received PUBACK from ruralz-") != 4 || strings.Contains(all, "Received PUBREC from ruralz-") {
			t.Errorf("the broker got another number of confirmations than 4:\n%s", all)
		}
		kept(t, r)
	})
}

// TestNodesOfOneGroup: the Nodes with one group share the messages, each other
// group gets all of them, and what is published without a Node is lost.
func TestNodesOfOneGroup(t *testing.T) {
	each(t, func(t *testing.T, image string) {
		b := start(t, image, "listener 1883\nallow_anonymous true\n", nil, "1883")
		publish := b.publisher(t)
		publish(1, "orders/1", "too early")
		one, two := reads(t, b.source(t, "1883"), 10), reads(t, b.source(t, "1883"), 10)
		other := b.source(t, "1883")
		other.Subscription.Group = "billing"
		third := reads(t, other, 10)
		all := []string{"0", "1", "2", "3", "4", "5", "6", "7"}
		publish(1, "orders/1", all...)
		got := append(inOrder(t, one, 4), inOrder(t, two, 4)...)
		slices.Sort(got)
		if !slices.Equal(got, all) {
			t.Errorf("the Nodes of one group got %q, want each message once", got)
		}
		if got := inOrder(t, third, 8); !slices.Equal(got, all) {
			t.Errorf("another group got %q, want all messages", got)
		}

		// A Node that has left gets nothing more, and misses nothing.
		wiretest.Soon(t, one.Closing(t.Context()), "an end of Close")
		publish(1, "orders/1", all...)
		if got := inOrder(t, two, 8); !slices.Equal(got, all) {
			t.Errorf("the Node that is left got %q, want all messages", got)
		}
		kept(t, one)
		kept(t, two)
	})
}

// TestAPausedSource: a source that stops at a message gives up its subscription and
// keeps its connection, so that the message can be confirmed, and the other Nodes
// get what comes meanwhile.
func TestAPausedSource(t *testing.T) {
	each(t, func(t *testing.T, image string) {
		b := start(t, image, "log_type all\nlistener 1883\nallow_anonymous true\n", nil, "1883")
		publish := b.publisher(t)
		one := reads(t, b.source(t, "1883"), 2)
		publish(1, "orders/1", "poison")
		poison := one.Next(t)
		poison.Pause(true)
		b.logs(t, "Received UNSUBSCRIBE from ruralz-", 1)
		two := reads(t, b.source(t, "1883"), 10)
		publish(1, "orders/1", "a", "b", "c", "d")
		if got := inOrder(t, two, 4); !slices.Equal(got, []string{"a", "b", "c", "d"}) {
			t.Errorf("the other Node got %q, want all that came meanwhile", got)
		}
		one.None(t, "while the source is paused")
		if poison.Stopped() {
			t.Error("the source wants the message back that it is paused at")
		}
		poison.Pause(false)
		poison.End(true)
		b.logs(t, "Received SUBSCRIBE from ruralz-", 3)
		b.logs(t, "Received PUBACK from ruralz-", 5)
		b.logs(t, "Sending SUBACK to ruralz-", 3)
		publish(1, "orders/1", "e", "f")
		if got := append(inOrder(t, one, 1), inOrder(t, two, 1)...); len(got) != 2 {
			t.Errorf("the Nodes got %q, want one message each", got)
		}
		kept(t, one)
	})
}

// TestLimitsOfASource: the source keeps to what it can hold, whatever the broker
// has for it.
func TestLimitsOfASource(t *testing.T) {
	each(t, func(t *testing.T, image string) {
		b := start(t, image, `
log_type all
max_inflight_messages 20
max_keepalive 10
max_packet_size 100000000
allow_anonymous true
listener 1883
listener 1884
max_qos 0
`, nil, "1883", "1884")
		publish := b.publisher(t)

		t.Run("messages of QoS 1", func(t *testing.T) {
			with := b.source(t, "1883")
			with.Subscription.Topics = []string{"many/#"}
			r := reads(t, with, 3)
			var all []string
			for n := range 30 {
				all = append(all, fmt.Sprintf("%02d", n))
			}
			publish(1, "many/1", all...)
			var got []string
			for range 10 {
				items := r.Some(t, 3)
				r.None(t, "beyond those that the source asked for")
				for _, i := range items {
					i.End(true)
				}
				got = append(got, ingresstest.Values(items)...)
			}
			if !slices.Equal(got, all) {
				t.Errorf("Work got %q, want %q", got, all)
			}
			kept(t, r)
		})

		// The pings go on while Work has as many as it can, which keep the connection:
		// the broker ends the one of a client that it has not heard of for 15 seconds,
		// and this one says something every 5.
		t.Run("messages of QoS 0", func(t *testing.T) {
			clk := clocktest.New(wiretest.Epoch())
			with := b.source(t, "1883")
			with.Subscription.Topics, with.Subscription.Clock = []string{"loose/#"}, clk
			r := reads(t, with, 2)
			large := strings.Repeat("x", 4<<10)
			var all []string
			for n := range 50 {
				all = append(all, fmt.Sprintf("%02d %s", n, large))
			}
			publish(0, "loose/1", all...)
			working := r.Some(t, 2)
			before := strings.Count(said(t.Context(), t, b), "Received PINGREQ from ruralz-")
			for n := range 3 {
				pings(t, clk)
				b.logs(t, "Received PINGREQ from ruralz-", before+n+1)
			}
			r.None(t, "beyond those that the source asked for")
			var got []string
			for len(working) > 0 {
				got = append(got, string(working[0].Value))
				working[0].End(true)
				if working = working[1:]; len(got)+len(working) < len(all) {
					working = append(working, r.Next(t))
				}
			}
			slices.Sort(got)
			if !slices.Equal(got, all) {
				t.Errorf("Work got %d messages, want all %d", len(got), len(all))
			}
			kept(t, r)
		})

		// 2 KiB for the value and the headers, and 64 KiB for the rest, is what a request
		// takes. Of the messages that are larger Work has one at a time.
		large := func(begin string) string { return begin + strings.Repeat("x", 67<<10) }
		t.Run("large messages", func(t *testing.T) {
			with := b.source(t, "1883")
			with.Subscription.Topics, with.Subscription.MaxValueBytes, with.Subscription.MaxHeaderBytes = []string{"large/#"}, 1<<10, 1<<10
			r := reads(t, with, 3)
			publish(1, "large/1", large("1"), large("2"), "3")
			first := r.Next(t)
			r.None(t, "beside a large message")
			first.End(true)
			if got := inOrder(t, r, 2); string(first.Value) != large("1") || !slices.Equal(got, []string{large("2"), "3"}) {
				t.Errorf("Work got %.9q, and %.9q after it", first.Value, got)
			}
			kept(t, r)
		})

		// The next large message waits in the connection while the source is paused at the
		// first one, and the answers of the broker behind it. The pings go on.
		t.Run("a pause at a large message", func(t *testing.T) {
			clk := clocktest.New(wiretest.Epoch())
			with := b.source(t, "1883")
			with.Subscription.Topics, with.Subscription.MaxValueBytes, with.Subscription.MaxHeaderBytes = []string{"poison/#"}, 1<<10, 1<<10
			with.Subscription.Clock = clk
			r := reads(t, with, 3)
			id := b.client(t, "$share/orders/poison/#", 1)
			publish(1, "poison/1", large("1"), large("2"), large("3"), "4")
			poison := r.Next(t)
			poison.Pause(true)
			b.logs(t, "Received UNSUBSCRIBE from "+id, 1)
			for n := range 3 {
				pings(t, clk)
				b.logs(t, "Received PINGREQ from "+id, n+1)
			}
			r.None(t, "while the source is paused")
			poison.Pause(false)
			poison.End(true)
			r.Next(t).End(true)
			if got := inOrder(t, r, 2); !slices.Equal(got, []string{large("3"), "4"}) {
				t.Errorf("Work got %.9q once the source goes on", got)
			}
			b.logs(t, "Sending SUBACK to "+id, 2)
			publish(1, "poison/1", "next")
			if got := inOrder(t, r, 1); !slices.Equal(got, []string{"next"}) {
				t.Errorf("Work got %.9q after the pause", got)
			}
			kept(t, r)
		})

		// A packet of 64 MiB is the largest one that comes to Work. The broker hears of
		// each that is larger, and so does who counts them.
		t.Run("the largest message", func(t *testing.T) {
			type drop struct {
				topic string
				size  int64
			}
			dropped := make(chan drop, 8)
			with := b.source(t, "1883")
			with.Subscription.Topics = []string{"huge/#"}
			with.Subscription.Dropped = func(topic string, size int64) { dropped <- drop{topic, size} }
			r := reads(t, with, 1)
			const fits = ingress.MaxMessageBytes - 1 - 4 - 2 - len("huge/1") - 2 - 1
			publish(1, "huge/1", strings.Repeat("x", fits), strings.Repeat("x", fits+1), "after")
			i := r.Next(t)
			if len(i.Value) != fits || strings.Trim(string(i.Value), "x") != "" {
				t.Errorf("Work got %d bytes, want all %d", len(i.Value), fits)
			}
			i.End(true)
			if got := inOrder(t, r, 1); got[0] != "after" {
				t.Errorf("Work got %d bytes, want the message after the one that is too large", len(got[0]))
			}
			if got, want := wiretest.Soon(t, dropped, "a dropped message"), (drop{"huge/1", ingress.MaxMessageBytes + 1}); got != want || len(dropped) > 0 {
				t.Errorf("the source dropped %+v, want %+v", got, want)
			}
			b.logs(t, "RC:151)", 1)
			kept(t, r)
		})

		// A broker passes on any number of user properties. The Node reads the first ones.
		t.Run("user properties", func(t *testing.T) {
			with := b.source(t, "1883")
			with.Subscription.Topics = []string{"headers/#"}
			r := reads(t, with, 1)
			c, _ := b.operator(t, "headers")
			var all []messaging.Header
			var user paho.UserProperties
			for n := range 10_000 {
				h := messaging.Header{Name: fmt.Sprintf("x-%d", n%7), Value: fmt.Sprint(n)}
				all, user = append(all, h), append(user, paho.UserProperty{Key: h.Name, Value: h.Value})
			}
			for _, n := range []int{ingress.MaxHeaders - 1, ingress.MaxHeaders, len(all)} {
				if _, err := c.Publish(t.Context(), &paho.Publish{QoS: 1, Topic: "headers/1", Payload: []byte("v"), Properties: &paho.PublishProperties{ContentType: "a/b", User: user[:n]}}); err != nil {
					t.Fatal(err)
				}
				i := r.Next(t)
				if want := all[:min(n, ingress.MaxHeaders)]; !slices.Equal(i.Headers, want) || i.ContentType != "a/b" || string(i.Value) != "v" {
					t.Errorf("of %d user properties Work gets %d, want the first %d, with the type %q and the value %q", n, len(i.Headers), len(want), i.ContentType, i.Value)
				}
				i.End(true)
			}
			kept(t, r)
		})

		t.Run("no QoS 1", func(t *testing.T) {
			r := ingresstest.Read(t, b.source(t, "1884"))
			if got := r.Away(t); !wiretest.Refused(got, messaging.ReasonNoSharing) || !strings.Contains(got.Error(), "the Maximum QoS of the broker is 0") {
				t.Errorf("state = %v, want that the broker has no QoS 1", got)
			}
		})
	})
}

// TestPermissionsOfASource: what docs/architecture/07-multi-protocol.md "Signing in
// to brokers" gives the user of a Node is enough to consume, and is needed. The two
// ways of Mosquitto to say what a user may do differ in it.
func TestPermissionsOfASource(t *testing.T) {
	const reads, topic = "$share/orders/orders/#", "orders/#"
	each(t, func(t *testing.T, image string) {
		// An ACL file says which topics a user reads. It knows no shared subscriptions,
		// and a source that may not read a topic never hears so.
		t.Run("an ACL file", func(t *testing.T) {
			files := map[string]string{
				"passwords":   passwords(t, "node", "other", "admin"),
				"permissions": "user node\ntopic read " + topic + "\nuser other\ntopic read " + reads + "\ntopic read probe/#\nuser admin\ntopic readwrite #\n",
			}
			b := start(t, image, `
password_file /mosquitto/config/passwords
acl_file /mosquitto/config/permissions
allow_anonymous false
listener 1883
`, files, "1883")
			publish := b.publisher(t)
			for user, want := range map[string]string{"node": "orders/1", "other": "probe/1"} {
				with := b.source(t, "1883")
				with.Subscription.SignIn.Basic = wiretest.Basic(user, "p")
				with.Subscription.Topics = []string{topic, "probe/#"}
				with.Subscription.MaxInFlight = 2
				r := ingresstest.Read(t, with)
				r.Connected(t)
				for _, to := range []string{"orders/1", "probe/1", "orders/1", "probe/1"} {
					publish(1, to, "x")
				}
				for range 2 {
					i := r.Next(t)
					if i.Topic != want {
						t.Errorf("%s got a message of %s, want those of %s alone", user, i.Topic, want)
					}
					i.End(true)
				}
				kept(t, r)
				wiretest.Soon(t, r.Closing(t.Context()), "an end of Close")
			}
		})

		// The dynamic security plugin takes the filter of a SUBSCRIBE as it comes, and
		// the topics of the messages beside it.
		t.Run("dynamic security", func(t *testing.T) {
			allow := func(kind, topic string) map[string]any {
				return map[string]any{"acltype": kind, "topic": topic, "priority": 0, "allow": true}
			}
			b := start(t, image, `
plugin /usr/lib/mosquitto_dynamic_security.so
plugin_opt_config_file /mosquitto/config/dynamic.json
allow_anonymous false
listener 1883
`, map[string]string{"dynamic.json": dynamic(t, map[string][]map[string]any{
				"admin":   {allow("publishClientSend", "#"), allow("publishClientReceive", "#"), allow("subscribePattern", "#")},
				"node":    {allow("subscribePattern", reads), allow("publishClientReceive", topic)},
				"literal": {allow("subscribeLiteral", reads), allow("publishClientReceive", topic)},
				"plain":   {allow("subscribePattern", topic), allow("publishClientReceive", topic)},
			})}, "1883")
			publish := b.publisher(t)
			for user, want := range map[string]messaging.Reason{
				"node": messaging.ReasonNone, "literal": messaging.ReasonNone,
				"plain": messaging.ReasonNotReadable,
			} {
				with := b.source(t, "1883")
				with.Subscription.SignIn.Basic = wiretest.Basic(user, "p")
				r := ingresstest.Read(t, with)
				if want != messaging.ReasonNone {
					if got := r.Away(t); !wiretest.Refused(got, want) || !strings.Contains(got.Error(), "0x87") || !strings.Contains(got.Error(), reads) {
						t.Errorf("state = %v for the user %s, want a refused subscription", got, user)
					}
					continue
				}
				r.Connected(t)
				publish(1, "orders/1", "x")
				r.Next(t).End(true)
				kept(t, r)
				wiretest.Soon(t, r.Closing(t.Context()), "an end of Close")
			}
		})
	})
}

// dynamic returns the configuration of the dynamic security plugin with a user for
// each name, whose password is p, and what it may do.
func dynamic(t *testing.T, users map[string][]map[string]any) string {
	t.Helper()
	var clients, roles []map[string]any
	for name, may := range users {
		// $7$<rounds>$<salt>$<hash>, as in a password file.
		parts := strings.Split(strings.TrimSpace(passwords(t, name)), "$")
		var rounds int
		if _, err := fmt.Sscan(parts[2], &rounds); err != nil {
			t.Fatal(err)
		}
		clients = append(clients, map[string]any{
			"username": name, "password": parts[4], "salt": parts[3], "iterations": rounds, "roles": []map[string]any{{"rolename": name}},
		})
		roles = append(roles, map[string]any{"rolename": name, "acls": may})
	}
	all, err := json.Marshal(map[string]any{
		"defaultACLAccess": map[string]bool{"publishClientSend": false, "publishClientReceive": false, "subscribe": false, "unsubscribe": true},
		"clients":          clients, "groups": []any{}, "roles": roles,
	})
	if err != nil {
		t.Fatal(err)
	}
	return string(all)
}

// TestABrokerThatLeavesASource: the source goes to the other broker of the
// Upstream, and back once that one leaves too. What Work had of the one that left
// goes back.
func TestABrokerThatLeavesASource(t *testing.T) {
	each(t, func(t *testing.T, image string) {
		brokers := map[string]*broker{}
		for _, name := range []string{"b1", "b2"} {
			brokers[name] = start(t, image, "listener 1883\nallow_anonymous true\n", nil, "1883")
		}
		way := &wiretest.Names{Where: func(ctx context.Context, name string) (string, error) {
			return brokers[name].PortEndpoint(ctx, "1883/tcp", "")
		}}
		r := reads(t, sourceOf(wiretest.Producer(clock.Real(), way.Dial, "b1.test:1883", "b2.test:1883").Connection), 2)
		for range 2 {
			gone := way.Last()
			brokers[gone].publisher(t)(1, "orders/1", "under way")
			i := r.Next(t)
			told := len(r.States())
			if err := brokers[gone].Stop(t.Context(), nil); err != nil {
				t.Fatal(err)
			}
			r.Pass(t, "at the other broker", func() bool {
				all := r.States()
				return len(all) >= told+2 && all[len(all)-1].Connected
			})
			if way.Last() == gone {
				t.Errorf("the source is at %s, which is gone", gone)
			}
			r.Pass(t, "through with the message", i.Stopped)
			i.End(false)
			brokers[way.Last()].publisher(t)(1, "orders/1", "next")
			if got := inOrder(t, r, 1); got[0] != "next" {
				t.Errorf("Work got %q at the other broker", got)
			}
			if err := brokers[gone].Start(t.Context()); err != nil {
				t.Fatal(err)
			}
		}
	})
}
