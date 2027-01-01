// Copyright 2027 Revington
// SPDX-License-Identifier: Apache-2.0

package mqtt_test

import (
	"context"
	"fmt"
	"net"
	"reflect"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/eclipse/paho.golang/paho"

	"github.com/ravindu-rev/ruralz/internal/gateway/mqtt"
	"github.com/ravindu-rev/ruralz/internal/gateway/mqtt/packet"
)

// listen serves what connects to an address of the loopback interface, which it returns. around puts
// what a listener has around each connection, nil for nothing. The clock of the server stands still,
// so however slow the machine is, no time of a device runs out.
func (r *rig) listen(around func(net.Conn) net.Conn) string {
	r.t.Helper()
	r.gone = make(chan struct{}, 16)
	l, err := (&net.ListenConfig{}).Listen(r.t.Context(), "tcp", "127.0.0.1:0")
	if err != nil {
		r.t.Fatal(err)
	}
	var accepting sync.WaitGroup
	accepting.Go(func() {
		for {
			conn, err := l.Accept()
			if err != nil {
				return
			}
			if around != nil {
				conn = around(conn)
			}
			r.serve(conn)
		}
	})
	r.t.Cleanup(func() {
		_ = l.Close()
		accepting.Wait()
	})
	return l.Addr().String()
}

// over waits for the end of a connection, and returns the notes since the last call.
func (r *rig) over() []string {
	<-r.gone
	return r.taken()
}

// messages returns the messages of "d" among the notes, sorted.
func messages(notes []string) []string {
	notes = slices.DeleteFunc(notes, func(note string) bool { return !strings.HasPrefix(note, "d: ") })
	slices.Sort(notes)
	return notes
}

// client is a client of paho.golang, and what it got for its CONNECT.
type client struct {
	*paho.Client
	conn net.Conn
	ack  *paho.Connack
	err  error
	// told gets the DISCONNECT of the server.
	told chan *paho.Disconnect
}

// inOrder is a connection that closes the side that sends, and leaves the other open for the server to close. A
// client closes it while it still reads, and Windows then drops what was just sent, a DISCONNECT for example.
type inOrder struct{ *net.TCPConn }

// Close implements net.Conn.
func (c inOrder) Close() error { return c.CloseWrite() }

// client has a client of paho.golang connect to addr.
func (r *rig) client(addr string, hello *paho.Connect) *client {
	r.t.Helper()
	conn, err := (&net.Dialer{}).DialContext(r.t.Context(), "tcp", addr)
	if err != nil {
		r.t.Fatal(err)
	}
	c := &client{conn: conn, told: make(chan *paho.Disconnect, 1)}
	c.Client = paho.NewClient(paho.ClientConfig{
		Conn: inOrder{conn.(*net.TCPConn)}, PacketTimeout: 5 * time.Minute, OnServerDisconnect: func(d *paho.Disconnect) { c.told <- d },
	})
	c.ack, c.err = c.Connect(r.t.Context(), hello)
	r.t.Cleanup(func() {
		_ = conn.Close()
		if c.err == nil {
			<-c.Done()
		}
	})
	return c
}

// device7 returns the CONNECT of a client that the tests know as "d".
func device7() *paho.Connect { return &paho.Connect{ClientID: "d", CleanStart: true, KeepAlive: 60} }

// publish has the client publish a message, and returns the answer as the reason code and its text.
func (c *client) publish(ctx context.Context, p *paho.Publish) string {
	res, err := c.Publish(ctx, p)
	if res == nil {
		return fmt.Sprintf("no answer: %v", err)
	}
	if res.Properties == nil {
		return fmt.Sprintf("%#x", res.ReasonCode)
	}
	return fmt.Sprintf("%#x %s", res.ReasonCode, res.Properties.ReasonString)
}

// TestPaho: paho.golang, a client of MQTT 5.0 that others wrote, takes the server for one of that
// standard, over connections of the system.
func TestPaho(t *testing.T) {
	t.Run("learns from the CONNACK what there is", func(t *testing.T) {
		r := newRig(t)
		asked := make(chan *mqtt.Connect, 1)
		r.answer = func(_ context.Context, c *mqtt.Connect) mqtt.Answer {
			asked <- c
			return mqtt.Answer{}
		}
		c := r.client(r.listen(nil), &paho.Connect{KeepAlive: 3600, UsernameFlag: true, Username: "u", PasswordFlag: true, Password: []byte("\xff\x00")})
		if c.err != nil {
			t.Fatal(c.err)
		}
		got := <-asked
		if !got.Assigned || got.CleanStart || got.KeepAlive != 30*time.Minute || !got.HasUserName || got.UserName != "u" || !got.HasPassword || got.Password != "\xff\x00" {
			t.Errorf("the Handler was asked about %+v", got)
		}
		want := &paho.ConnackProperties{
			SessionExpiryInterval: new(uint32(0)), AssignedClientID: got.ClientID, ServerKeepAlive: new(uint16(1800)),
			ReceiveMaximum: new(uint16(4)), MaximumPacketSize: new(uint32(1<<20 + 4<<10)), MaximumQoS: new(byte(1)),
			TopicAliasMaximum: new(uint16(0)), User: paho.UserProperties{},
		}
		if c.ack.ReasonCode != 0 || c.ack.SessionPresent || !reflect.DeepEqual(c.ack.Properties, want) {
			t.Errorf("the CONNACK is %+v with %+v, want %+v", c.ack, c.ack.Properties, want)
		}
	})
	t.Run("is turned away with a reason", func(t *testing.T) {
		r := newRig(t)
		r.answer = func(context.Context, *mqtt.Connect) mqtt.Answer {
			return mqtt.Answer{Code: packet.BadUserNameOrPassword, Reason: "nobody knows you"}
		}
		c := r.client(r.listen(nil), device7())
		if c.err == nil || c.ack == nil || c.ack.ReasonCode != 0x86 || c.ack.Properties.ReasonString != "nobody knows you" {
			t.Errorf("the CONNECT got %+v, %v", c.ack, c.err)
		}
		if got, want := r.over(), []string{"connect d", "failed 5.0: denied, Bad User Name or Password"}; !slices.Equal(got, want) {
			t.Errorf("the server told its caller %q, want %q", got, want)
		}
	})
	t.Run("gets each answer for the message that it is for", func(t *testing.T) {
		const senders, each = 8, 25
		r := newRig(t)
		var running atomic.Int32
		r.publish = func(_ context.Context, m *mqtt.Message) mqtt.Result {
			defer running.Add(-1)
			if n := running.Add(1); n > 4 {
				t.Errorf("%d messages run at once", n)
			}
			if strings.HasSuffix(string(m.Payload), "7") {
				return mqtt.Result{Code: packet.NotAuthorized, Reason: "not " + string(m.Payload)}
			}
			return mqtt.Result{}
		}
		c := r.client(r.listen(nil), device7())
		if c.err != nil {
			t.Fatal(c.err)
		}
		var sending sync.WaitGroup
		for s := range senders {
			sending.Go(func() {
				for i := range each {
					payload, want := fmt.Sprintf("%d-%02d", s, i), "0x0 "
					if i%10 == 7 {
						want = "0x87 not " + payload
					}
					if got := c.publish(t.Context(), &paho.Publish{QoS: 1, Topic: "t", Payload: []byte(payload)}); got != want {
						t.Errorf("the message %s got %q, want %q", payload, got, want)
					}
				}
			})
		}
		sending.Wait()
		var want []string
		for s := range senders {
			for i := range each {
				want = append(want, fmt.Sprintf("d: t %d-%02d", s, i))
			}
		}
		if got := messages(r.taken()); !slices.Equal(got, want) {
			t.Errorf("the Session took %q, want each message once", got)
		}
	})
	t.Run("has all of a message arrive", func(t *testing.T) {
		r := newRig(t)
		large := strings.Repeat("0123456789abcdef", 1<<16)
		r.publish = func(_ context.Context, m *mqtt.Message) mqtt.Result {
			if m.Topic != "plant/ö/7" || string(m.Payload) != large || m.QoS != packet.AtLeastOnce || m.Dup || m.Will {
				t.Errorf("the message has the topic %q, a payload of %d bytes and QoS %d, %v, %v", m.Topic, len(m.Payload), m.QoS, m.Dup, m.Will)
			}
			var has []string
			for _, id := range []packet.PropertyID{packet.ContentType, packet.ResponseTopic, packet.CorrelationData} {
				s, _ := m.Properties.Text(id)
				has = append(has, s)
			}
			for _, id := range []packet.PropertyID{packet.PayloadFormatIndicator, packet.MessageExpiryInterval} {
				n, _ := m.Properties.Number(id)
				has = append(has, fmt.Sprint(n))
			}
			for name, value := range m.Properties.User() {
				has = append(has, name+"="+value)
			}
			if want := []string{"text/plain", "back", "\x00\x01\xff", "1", "60", "a=1", "b=", "a=2"}; !slices.Equal(has, want) {
				t.Errorf("the message has %q, want %q", has, want)
			}
			return mqtt.Result{}
		}
		c := r.client(r.listen(nil), device7())
		if c.err != nil {
			t.Fatal(c.err)
		}
		if got := c.publish(t.Context(), &paho.Publish{
			QoS: 1, Topic: "plant/ö/7", Payload: []byte(large), Properties: &paho.PublishProperties{
				ContentType: "text/plain", ResponseTopic: "back", CorrelationData: []byte("\x00\x01\xff"),
				PayloadFormat: new(byte(1)), MessageExpiry: new(uint32(60)),
				User: paho.UserProperties{{Key: "a", Value: "1"}, {Key: "b"}, {Key: "a", Value: "2"}},
			},
		}); got != "0x0 " {
			t.Errorf("the message got %q", got)
		}
	})
	t.Run("goes on after a SUBSCRIBE", func(t *testing.T) {
		r := newRig(t)
		c := r.client(r.listen(nil), device7())
		if c.err != nil {
			t.Fatal(c.err)
		}
		sub, err := c.Subscribe(t.Context(), &paho.Subscribe{Subscriptions: []paho.SubscribeOptions{{Topic: "a", QoS: 1}, {Topic: "b"}}})
		if err == nil || sub == nil || !slices.Equal(sub.Reasons, []byte{0x83, 0x83}) || sub.Properties.ReasonString != noSubscriptions {
			t.Errorf("the SUBSCRIBE got %+v, %v", sub, err)
		}
		unsub, err := c.Unsubscribe(t.Context(), &paho.Unsubscribe{Topics: []string{"a", "b"}})
		if err != nil || !slices.Equal(unsub.Reasons, []byte{0x11, 0x11}) {
			t.Errorf("the UNSUBSCRIBE got %+v, %v", unsub, err)
		}
		if got := c.publish(t.Context(), &paho.Publish{QoS: 1, Topic: "t", Payload: []byte("x")}); got != "0x0 " {
			t.Errorf("the message got %q", got)
		}
	})
	for name, tt := range map[string]struct {
		// leave ends the connection, and last is what the server tells of it.
		leave func(c *client) error
		last  []string
	}{
		"leaves without its Will Message": {
			func(c *client) error { return c.Disconnect(&paho.Disconnect{}) },
			[]string{"d ends: disconnected, Success", "closed 5.0: disconnected, Success"},
		},
		"leaves with its Will Message": {
			func(c *client) error { return c.Disconnect(&paho.Disconnect{ReasonCode: 0x04}) },
			[]string{
				"d, will: gone bye", "message 5.0: accepted, Success",
				"d ends: disconnected, Disconnect with Will Message", "closed 5.0: disconnected, Disconnect with Will Message",
			},
		},
		"is lost": {
			func(c *client) error { return c.conn.Close() },
			[]string{"d, will: gone bye", "message 5.0: accepted, Success", "d ends: lost, Unspecified error", "closed 5.0: lost, Unspecified error"},
		},
	} {
		t.Run(name, func(t *testing.T) {
			r := newRig(t)
			hello := device7()
			hello.WillMessage = &paho.WillMessage{Topic: "gone", Payload: []byte("bye"), QoS: 1}
			c := r.client(r.listen(nil), hello)
			if c.err != nil {
				t.Fatal(c.err)
			}
			if err := tt.leave(c); err != nil {
				t.Error(err)
			}
			if got, want := r.over(), append([]string{"connect d", "opened 5.0"}, tt.last...); !slices.Equal(got, want) {
				t.Errorf("the server told its caller %q, want %q", got, want)
			}
		})
	}
	t.Run("hears why the server ends the connection", func(t *testing.T) {
		r := newRig(t)
		addr := r.listen(nil)
		before := r.client(addr, device7())
		after := r.client(addr, device7())
		if before.err != nil || after.err != nil {
			t.Fatal(before.err, after.err)
		}
		if d := <-before.told; d.ReasonCode != 0x8e {
			t.Errorf("the connection that another took over ends with %#x", d.ReasonCode)
		}
		if err := r.srv.Shutdown(t.Context(), packet.ServerShuttingDown); err != nil {
			t.Error(err)
		}
		if d := <-after.told; d.ReasonCode != 0x8b {
			t.Errorf("a Drain ends the connection with %#x", d.ReasonCode)
		}
	})
}
