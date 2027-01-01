// Copyright 2027 Revington
// SPDX-License-Identifier: Apache-2.0

package mqtt_test

import (
	"context"
	"crypto/tls"
	"io"
	"net"
	"strings"
	"testing"
	"time"

	"github.com/ravindu-rev/ruralz/internal/gateway/mqtt"
	"github.com/ravindu-rev/ruralz/internal/gateway/mqtt/packet"
	"github.com/ravindu-rev/ruralz/internal/testkit/pki"
)

// wrapped is a connection as a listener has it around that of the system.
type wrapped struct{ net.Conn }

func (w wrapped) NetConn() net.Conn { return w.Conn }

// secure returns what both ends of a TLS session have, whose device shows a certificate.
func secure(t *testing.T) (server, device *tls.Config) {
	t.Helper()
	ca, err := pki.NewCA(pki.CAOptions{})
	if err != nil {
		t.Fatal(err)
	}
	node, err := ca.Server("mqtt.example")
	if err != nil {
		t.Fatal(err)
	}
	client, err := ca.Client("device-7")
	if err != nil {
		t.Fatal(err)
	}
	if server, err = node.ServerTLS(ca); err != nil {
		t.Fatal(err)
	}
	if device, err = pki.ClientTLS(ca, client); err != nil {
		t.Fatal(err)
	}
	device.ServerName = "mqtt.example"
	return server, device
}

// secured is a device behind a TLS session, read by a goroutine of its own.
type secured struct {
	*device
	session *tls.Conn
}

// dialTLS opens a connection with TLS. The listener may wrap the session, or what is below it.
func (r *rig) dialTLS(v packet.Version, around func(net.Conn) net.Conn) *secured {
	r.t.Helper()
	at, with := secure(r.t)
	server, conn := wire(1<<22, r.unread)
	r.servers = append(r.servers, server)
	r.serve(around(tls.Server(wrapped{server}, at)))
	return &secured{device: &device{r: r, t: r.t, v: v, conn: conn}, session: tls.Client(conn, with)}
}

// send sends packets through the session.
func (s *secured) send(ps ...packet.Packet) {
	s.t.Helper()
	for _, p := range ps {
		b, err := p.Append(nil, s.v)
		if err != nil {
			s.t.Fatal(err)
		}
		if _, err := s.session.Write(b); err != nil {
			s.t.Fatal(err)
		}
	}
}

// next returns the bytes of the next packet that the server sent, whose length has one byte.
func (s *secured) next() string {
	s.t.Helper()
	b := make([]byte, 2+0x7f)
	if _, err := io.ReadFull(s.session, b[:2]); err != nil {
		s.t.Fatalf("the server sent no packet: %v", err)
	}
	b = b[:2+int(b[1])]
	if _, err := io.ReadFull(s.session, b[2:]); err != nil {
		s.t.Fatalf("the server sent a part of a packet: %v", err)
	}
	return string(b)
}

// TestTLS: the Handler gets the state of the TLS session, whose handshake runs within the time for the
// CONNECT, whatever the listener has around it. The session ends as it should behind the last
// packet.
func TestTLS(t *testing.T) {
	for name, around := range map[string]func(net.Conn) net.Conn{
		"as it is":               func(c net.Conn) net.Conn { return c },
		"wrapped by a listener":  func(c net.Conn) net.Conn { return wrapped{c} },
		"wrapped more than once": func(c net.Conn) net.Conn { return wrapped{wrapped{c}} },
	} {
		for _, v := range both() {
			bubble(t, name+"/"+v.String(), func(t *testing.T, r *rig) {
				var state *tls.ConnectionState
				r.answer = func(_ context.Context, c *mqtt.Connect) mqtt.Answer {
					state = c.TLS
					if got := c.Peer.String(); got != "198.51.100.9:50123" {
						t.Errorf("the address of the device is %s", got)
					}
					return mqtt.Answer{}
				}
				d := r.dialTLS(v, around)
				d.send(connect(v))
				if ack := d.next(); ack[0] != 0x20 || ack[3] != 0 {
					t.Fatalf("the CONNECT got %q", ack)
				}
				if state == nil || !state.HandshakeComplete || state.ServerName != "mqtt.example" || len(state.PeerCertificates) != 1 || state.PeerCertificates[0].Subject.CommonName != "device-7" {
					t.Errorf("the state of the TLS session is %+v", state)
				}
				d.send(message(3, "t", "x"))
				if ack := d.next(); ack != "\x40\x02\x00\x03" {
					t.Errorf("the message got %q", ack)
				}
				r.conn.Drain(packet.AdministrativeAction)
				rest, err := io.ReadAll(d.session)
				if want := map[packet.Version]string{v5: "\xe0\x01\x98", v311: ""}[v]; string(rest) != want || err != nil {
					t.Errorf("the session ends with %q and %v, want %q", rest, err, want)
				}
				_ = d.session.Close()
			})
		}
	}
}

// TestTLSHandshakeTime: a client that opens a connection and never ends its handshake has the time for
// a CONNECT, and no more.
func TestTLSHandshakeTime(t *testing.T) {
	alone(t, func(_ *testing.T, r *rig) {
		d := r.dialTLS(v5, func(c net.Conn) net.Conn { return c })
		r.pass(10*time.Second - 1)
		d.want()
		r.pass(1)
		d.left()
		r.said("failed unknown: stalled, Unspecified error")
	})
}

// TestTLSDrain: a Drain that interrupts the payload of a message leaves the TLS session as it is. The
// device is served until its other messages have run, and hears the reason.
func TestTLSDrain(t *testing.T) {
	alone(t, func(t *testing.T, r *rig) {
		end := r.slow("slow")
		d := r.dialTLS(v311, func(c net.Conn) net.Conn { return c })
		d.send(connect(v311), message(1, "slow", ""))
		if ack := d.next(); ack != "\x20\x02\x00\x00" {
			t.Fatalf("the CONNECT got %q", ack)
		}
		b, err := message(2, "t", strings.Repeat("x", 50<<10)).Append(nil, v311)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := d.session.Write(b[:20<<10]); err != nil {
			t.Fatal(err)
		}
		r.said("connect d", "opened 3.1.1", "d: slow ")
		if r.held < 20<<10 {
			t.Errorf("%d bytes are held of a message of which 20 KiB came", r.held)
		}
		r.conn.Drain(packet.ServerShuttingDown)
		if r.said("message 3.1.1: refused, Server shutting down"); r.held != 16 {
			t.Errorf("%d bytes are held, of which the message that runs has 16", r.held)
		}
		if _, err := d.session.Write(b[20<<10:]); err != nil {
			t.Fatal(err)
		}
		d.send(&packet.Pingreq{})
		if answer := d.next(); answer != "\xd0\x00" {
			t.Errorf("the PINGREQ got %q", answer)
		}
		end("slow", mqtt.Result{})
		if rest, err := io.ReadAll(d.session); string(rest) != "\x40\x02\x00\x01" || err != nil {
			t.Errorf("the session ends with %q and %v", rest, err)
		}
		_ = d.session.Close()
	})
}

// TestTLSUnread: a device behind TLS that takes nothing does not hold the connection, whose goodbye it
// would not take either.
func TestTLSUnread(t *testing.T) {
	alone(t, func(_ *testing.T, r *rig) {
		d := r.dialTLS(v311, func(c net.Conn) net.Conn { return c })
		d.send(connect(v311))
		_ = d.next()
		d.conn.full()
		d.send(message(1, "t", ""))
		r.noted()
		r.pass(30*time.Second - 1)
		r.said()
		r.pass(1)
		r.said("d ends: unread, Unspecified error", "closed 3.1.1: unread, Unspecified error")
	})
}
