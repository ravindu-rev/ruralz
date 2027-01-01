// Copyright 2027 Revington
// SPDX-License-Identifier: Apache-2.0

package device_test

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"net"
	"net/http"
	"reflect"
	"slices"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/ravindu-rev/ruralz/internal/filter"
	"github.com/ravindu-rev/ruralz/internal/gateway/body"
	"github.com/ravindu-rev/ruralz/internal/gateway/device"
	"github.com/ravindu-rev/ruralz/internal/gateway/device/devicetest"
	"github.com/ravindu-rev/ruralz/internal/gateway/ingress"
	"github.com/ravindu-rev/ruralz/internal/gateway/messaging"
	"github.com/ravindu-rev/ruralz/internal/gateway/mqtt/packet"
	"github.com/ravindu-rev/ruralz/internal/telemetry/emit"
	"github.com/ravindu-rev/ruralz/internal/testkit/pki"
)

// TestNew: a Server needs everything in its Options but the Logger.
func TestNew(t *testing.T) {
	alone(t, func(t *testing.T, r *rig) {
		whole := device.Options{Gate: r.gate, Runner: r.runner, Snapshots: r, Budget: r.budget, Streams: r.streams, Clock: r.clk}
		if _, err := device.New(whole); err != nil {
			t.Errorf("New without a Logger: %v", err)
		}
		for name, drop := range map[string]func(*device.Options){
			"Gate":      func(o *device.Options) { o.Gate = nil },
			"Runner":    func(o *device.Options) { o.Runner = nil },
			"Snapshots": func(o *device.Options) { o.Snapshots = nil },
			"Budget":    func(o *device.Options) { o.Budget = nil },
			"Streams":   func(o *device.Options) { o.Streams = nil },
			"Clock":     func(o *device.Options) { o.Clock = nil },
		} {
			o := whole
			drop(&o)
			if _, err := device.New(o); !errors.Is(err, device.ErrOptions) || !strings.Contains(err.Error(), name) {
				t.Errorf("New without the %s: %v", name, err)
			}
		}
	})
}

// TestRefused covers docs/architecture/07-multi-protocol.md "MQTT listeners", the sign-in: what a device
// hears that may not connect, by the status that an HTTP client would get, and how it is counted.
func TestRefused(t *testing.T) {
	for _, tt := range []struct {
		name     string
		status   int
		code     string
		v5, v311 string
		counts   int
	}{
		{"401", 401, "RZ-AUTH-001", "0x86 RZ-AUTH-001", "0x04", emit.ConnectDenied},
		{"403", 403, "RZ-AUTH-015", "0x87 RZ-AUTH-015", "0x05", emit.ConnectDenied},
		{"429", 429, "RZ-AUTH-007", "0x97 RZ-AUTH-007", "0x03", emit.ConnectUnavailable},
		{"503", 503, "RZ-RT-005", "0x88 RZ-RT-005", "0x03", emit.ConnectUnavailable},
		{"503 without a code", 503, "", "0x88", "0x03", emit.ConnectUnavailable},
		{"500", 500, "RZ-RT-025", "0x88 RZ-RT-025", "0x03", emit.ConnectUnavailable},
		{"the connection ended", 0, "", "0x88", "0x03", emit.ConnectUnavailable},
	} {
		each(t, tt.name, func(t *testing.T, r *rig, v packet.Version) {
			r.gate = func(context.Context, *device.Applicant) device.Verdict {
				return device.Verdict{Status: tt.status, Code: tt.code}
			}
			d := r.dial(v, first)
			d.Connect(devicetest.As("sensor", "wrong"))
			d.Publish(1, "t", "a message that no device may send yet")
			want, version := "CONNACK "+tt.v5, emit.MQTT5
			if v == v311 {
				want, version = "CONNACK "+tt.v311, emit.MQTT311
			}
			r.hears(d, want, devicetest.Closed)
			if got := r.topics(); len(got) > 0 {
				t.Errorf("messages of a device that is not signed in ran: %q", got)
			}
			if n := r.counts.Connects[version][tt.counts].Value(); n != 1 {
				t.Errorf("the refusal is counted %d times at its result", n)
			}
		})
	}
}

// TestApplicant: the Gate hears what the device sent and where it comes from, and nobody else does: no line
// of the log has a credential.
func TestApplicant(t *testing.T) {
	each(t, "", func(t *testing.T, r *rig, v packet.Version) {
		var got device.Applicant
		r.gate = func(_ context.Context, a *device.Applicant) device.Verdict {
			got = *a
			return device.Verdict{Status: http.StatusUnauthorized}
		}
		d := r.dial(v, second)
		d.Connect(devicetest.As("name-1", "secret-1"))
		r.hears(d, map[packet.Version]string{v5: "CONNACK 0x86", v311: "CONNACK 0x04"}[v], devicetest.Closed)
		if got.UserName != "name-1" || got.Password != "secret-1" || got.TLS != nil || got.Conn.Listener() != second {
			t.Errorf("the Gate got %+v", got)
		}
		if s := r.logs.take(); strings.Contains(s, "name-1") || strings.Contains(s, "secret-1") {
			t.Errorf("the log has a credential: %s", s)
		}
	})
}

// TestOverTLS: on an mqtts listener the Gate gets the TLS session, with the certificate of the device, and the
// scheme of a message is mqtts.
func TestOverTLS(t *testing.T) {
	each(t, "", func(t *testing.T, r *rig, v packet.Version) {
		ca, err := pki.NewCA(pki.CAOptions{})
		if err != nil {
			t.Fatal(err)
		}
		node, err := ca.Server("mqtt.example")
		if err != nil {
			t.Fatal(err)
		}
		at, err := node.ServerTLS(ca)
		if err != nil {
			t.Fatal(err)
		}
		own, err := ca.Client("device-7")
		if err != nil {
			t.Fatal(err)
		}
		with, err := pki.ClientTLS(ca, own)
		if err != nil {
			t.Fatal(err)
		}
		with.ServerName = "mqtt.example"
		r.over = func(near, far net.Conn) (net.Conn, net.Conn) { return tls.Server(near, at), tls.Client(far, with) }
		subject := ""
		r.gate = func(_ context.Context, a *device.Applicant) device.Verdict {
			if a.TLS != nil && len(a.TLS.PeerCertificates) > 0 {
				subject = a.TLS.PeerCertificates[0].Subject.CommonName
			}
			return r.taken("sensor")
		}
		d := r.open(v)
		d.Publish(1, "t", "x")
		r.hears(d, "PUBACK 1 0x00")
		if got := r.runner.Arrivals()[0].Scheme; got != "mqtts" || subject != "device-7" {
			t.Errorf("the message came by %s from a device with the certificate of %q", got, subject)
		}
	})
}

// TestGoneBeforeTheAnswer: a device that does not wait for its CONNACK leaves nothing behind.
func TestGoneBeforeTheAnswer(t *testing.T) {
	each(t, "", func(t *testing.T, r *rig, v packet.Version) {
		decide := make(chan struct{})
		r.gate = func(_ context.Context, a *device.Applicant) device.Verdict {
			<-decide
			return r.taken(a.UserName)
		}
		d := r.dial(v, first)
		d.Connect(devicetest.As("sensor", ""), devicetest.Will("gone", ""))
		d.Vanish()
		close(decide)
		r.served.Wait()
		if n := r.counts.Connects[map[packet.Version]int{v5: emit.MQTT5, v311: emit.MQTT311}[v]][emit.ConnectLost].Value(); n != 1 {
			t.Errorf("the connection is counted %d times as lost", n)
		}
		if got := r.topics(); len(got) > 0 {
			t.Errorf("messages ran: %q", got)
		}
	})
}

// TestFaultAtSignIn: a fault in the Gate refuses the device, and the log has no more of it than its type.
func TestFaultAtSignIn(t *testing.T) {
	alone(t, func(t *testing.T, r *rig) {
		r.gate = func(_ context.Context, a *device.Applicant) device.Verdict { panic(errors.New(a.Password)) }
		d := r.dial(v5, first)
		d.Connect(devicetest.As("sensor", "secret-1"))
		r.hears(d, "CONNACK 0x80", devicetest.Closed)
		r.served.Wait()
		if n := r.counts.Connects[emit.MQTT5][emit.ConnectUnavailable].Value(); n != 1 {
			t.Errorf("the CONNECT is counted %d times as one that nobody decided on", n)
		}
		r.faulty()
	})
}

// faulty checks that the log has one fault, and nothing of its text, which is secret-1 in each test.
func (r *rig) faulty() {
	r.t.Helper()
	s := r.logs.take()
	if strings.Count(s, "level=ERROR") != 1 || !strings.Contains(s, "listener="+first) || !strings.Contains(s, "*errors.errorString") || !strings.Contains(s, "goroutine") {
		r.t.Errorf("the log has %q, want the listener, the type of the fault and where it is", s)
	}
	if strings.Contains(s, "secret-1") {
		r.t.Errorf("the log has the text of the fault: %s", s)
	}
}

// TestAnswers covers docs/architecture/07-multi-protocol.md "MQTT listeners", the answers: what a device hears
// of a message whose request ended so, row by row. In 3.1.1 a message that has to come again ends the
// connection, and any other failure is a success.
func TestAnswers(t *testing.T) {
	const again = true
	for _, tt := range []struct {
		name  string
		e     ingress.Ending
		v5    string
		again bool
		// counts has the results in 5.0 and in 3.1.1.
		counts [2]int
	}{
		{"200", ingress.Ending{Status: 200}, "0x00", false, [2]int{emit.IngressAccepted, emit.IngressAccepted}},
		{"299", ingress.Ending{Status: 299}, "0x00", false, [2]int{emit.IngressAccepted, emit.IngressAccepted}},
		{"401 of the Node", ingress.Ending{Status: 401, Code: "RZ-AUTH-001"}, "0x87 RZ-AUTH-001", false, [2]int{emit.IngressRefused, emit.IngressDropped}},
		{"403 of a Policy", ingress.Ending{Status: 403, Code: "RZ-AUTH-010"}, "0x87 RZ-AUTH-010", false, [2]int{emit.IngressRefused, emit.IngressDropped}},
		{"403 of the Upstream", ingress.Ending{Status: 403}, "0x87", false, [2]int{emit.IngressRefused, emit.IngressDropped}},
		{"no Route", ingress.Ending{Status: 404, Code: "RZ-RT-001"}, "0x90 RZ-RT-001", false, [2]int{emit.IngressRefused, emit.IngressDropped}},
		{"a topic that is none", ingress.Ending{Status: 400, Code: "RZ-RT-017"}, "0x90 RZ-RT-017", false, [2]int{emit.IngressRefused, emit.IngressDropped}},
		{"300", ingress.Ending{Status: 300}, "0x83", false, [2]int{emit.IngressRefused, emit.IngressDropped}},
		{"404 of the Upstream", ingress.Ending{Status: 404}, "0x83", false, [2]int{emit.IngressRefused, emit.IngressDropped}},
		{"413", ingress.Ending{Status: 413, Code: "RZ-RT-003"}, "0x83 RZ-RT-003", false, [2]int{emit.IngressRefused, emit.IngressDropped}},
		{"499", ingress.Ending{Status: 499}, "0x83", false, [2]int{emit.IngressRefused, emit.IngressDropped}},
		{"429 of a Policy", ingress.Ending{Status: 429, Code: "RZ-RL-001"}, "0x97 RZ-RL-001", again, [2]int{emit.IngressRefused, emit.IngressRefused}},
		{"429 of the Upstream", ingress.Ending{Status: 429}, "0x97", again, [2]int{emit.IngressRefused, emit.IngressRefused}},
		{"no memory", ingress.Ending{Status: 503, Code: "RZ-RT-004"}, "0x97 RZ-RT-004", again, [2]int{emit.IngressRefused, emit.IngressRefused}},
		{"a full Node", ingress.Ending{Status: 503, Code: "RZ-RT-005"}, "0x97 RZ-RT-005", again, [2]int{emit.IngressRefused, emit.IngressRefused}},
		{"408", ingress.Ending{Status: 408}, "0x80", again, [2]int{emit.IngressRefused, emit.IngressRefused}},
		{"500 of the Upstream", ingress.Ending{Status: 500}, "0x80", again, [2]int{emit.IngressRefused, emit.IngressRefused}},
		{"no Upstream", ingress.Ending{Status: 502, Code: "RZ-UP-001"}, "0x80 RZ-UP-001", again, [2]int{emit.IngressRefused, emit.IngressRefused}},
		{"an answer that broke off", ingress.Ending{Status: 200, Code: "RZ-UP-009"}, "0x80 RZ-UP-009", again, [2]int{emit.IngressRefused, emit.IngressRefused}},
		{"no answer", ingress.Ending{}, "0x80", again, [2]int{emit.IngressRefused, emit.IngressRefused}},
		{"a snapshot by which it may not run", ingress.Ending{Superseded: true}, "0x80", again, [2]int{emit.IngressRefused, emit.IngressRefused}},
	} {
		each(t, tt.name, func(t *testing.T, r *rig, v packet.Version) {
			r.runner.Answer(func(context.Context, *ingress.Arrival) ingress.Ending { return tt.e })
			d := r.open(v)
			counts := tt.counts[0]
			d.Publish(7, "t", "x")
			switch {
			case v == v5:
				r.hears(d, "PUBACK 7 "+tt.v5)
				d.Goes()
			case tt.again:
				counts = tt.counts[1]
				r.hears(d, devicetest.Closed)
				r.counted(emit.DisconnectResend)
			default:
				counts = tt.counts[1]
				r.hears(d, "PUBACK 7 0x00")
				d.Goes()
			}
			if n := r.counts.Messages[counts].Value(); n != 1 {
				t.Errorf("the message is counted %d times at its result", n)
			}
		})
		// A device does not hear of a message with QoS 0.
		each(t, tt.name+", QoS 0", func(t *testing.T, r *rig, v packet.Version) {
			r.runner.Answer(func(context.Context, *ingress.Arrival) ingress.Ending { return tt.e })
			d := r.open(v)
			d.Publish(0, "t", "x")
			synctest.Wait()
			d.Goes()
			counts := emit.IngressDropped
			if tt.v5 == "0x00" {
				counts = emit.IngressAccepted
			}
			if n := r.counts.Messages[counts].Value(); n != 1 {
				t.Errorf("the message is counted %d times at its result", n)
			}
		})
	}
}

// TestFaultInAMessage: a fault behind a message ends its request, and not the connection.
func TestFaultInAMessage(t *testing.T) {
	alone(t, func(_ *testing.T, r *rig) {
		r.runner.Answer(func(_ context.Context, a *ingress.Arrival) ingress.Ending { panic(errors.New(string(a.Value))) })
		d := r.open(v5)
		d.Publish(1, "t", "secret-1")
		r.hears(d, "PUBACK 1 0x80")
		d.Goes()
		r.faulty()
	})
}

// TestMessage covers docs/architecture/07-multi-protocol.md "MQTT listeners", a message as a request: what the
// request is made of, and what becomes of the properties of MQTT 5.
func TestMessage(t *testing.T) {
	each(t, "", func(t *testing.T, r *rig, v packet.Version) {
		d := r.open(v)
		d.Publish(1, "devices/7/telemetry", "21.5", func(p *packet.Properties) {
			p.SetNumber(packet.PayloadFormatIndicator, 1)
			p.SetNumber(packet.MessageExpiryInterval, 1)
			p.SetText(packet.ContentType, "text/plain")
			p.SetText(packet.ResponseTopic, "answers")
			p.SetText(packet.CorrelationData, "c-1")
			p.AddUser("unit", "celsius")
			p.AddUser("site", "7")
			p.AddUser("unit", "C")
		})
		r.hears(d, "PUBACK 1 0x00")
		arrivals := r.runner.Arrivals()
		if len(arrivals) != 1 {
			t.Fatalf("%d requests ran, want 1", len(arrivals))
		}
		a := arrivals[0]
		want := ingress.Message{Topic: "devices/7/telemetry", Value: []byte("21.5")}
		if v == v5 {
			want.ContentType = "text/plain"
			want.Headers = []messaging.Header{{Name: "unit", Value: "celsius"}, {Name: "site", Value: "7"}, {Name: "unit", Value: "C"}}
		}
		if !reflect.DeepEqual(*a.Message, want) {
			t.Errorf("the message is %+v, want %+v", *a.Message, want)
		}
		if a.Listener != first || a.Scheme != "mqtt" || a.Attempt != 0 || a.Device.Identity.Consumer.Name != "sensor" {
			t.Errorf("the request came as %+v of %+v", a, a.Device)
		}
		if a.Fits == nil || !a.Fits(r.now.Load()) {
			t.Error("the message does not run on the snapshot that its device signed in with")
		}
	})
}

// TestClientIdentifier covers docs/architecture/07-multi-protocol.md "MQTT listeners": each message of a device, its
// Will Message included, comes with the Client Identifier that the device gave. Nothing of it is there where the
// device gave none, since the Node made one up then, and no User Property changes it.
func TestClientIdentifier(t *testing.T) {
	for _, tt := range []struct{ name, given string }{
		{"one that the device gave", "meter-7"},
		{"one of other letters", "zähler 7/links"},
		{"none", ""},
	} {
		each(t, tt.name, func(t *testing.T, r *rig, v packet.Version) {
			d := r.open(v, devicetest.Named(tt.given), devicetest.Will("gone/7", "lost"))
			for id := range uint16(2) {
				d.Publish(id+1, "t", "1", func(p *packet.Properties) { p.AddUser("ruralz-client-id", "forged") })
				d.Hears()
			}
			d.Vanish()
			synctest.Wait()
			arrivals := r.runner.Arrivals()
			if len(arrivals) != 3 || arrivals[2].Topic != "gone/7" {
				t.Fatalf("%d messages ran, want two and the Will Message", len(arrivals))
			}
			for _, a := range arrivals {
				if a.Device.ClientID != tt.given || a.Device.Identity.Consumer.Name != "sensor" {
					t.Errorf("a message to %s is of the Client Identifier %q and of %s, want %q and sensor", a.Topic, a.Device.ClientID, a.Device.Identity.Consumer.Name, tt.given)
				}
			}
			if log := r.logs.take(); tt.given != "" && strings.Contains(log, tt.given) {
				t.Errorf("the log has the Client Identifier:\n%s", log)
			}
		})
	}
}

// TestEmptyPayload: a message of no bytes has a value, unlike a Kafka record without one.
func TestEmptyPayload(t *testing.T) {
	each(t, "", func(t *testing.T, r *rig, v packet.Version) {
		d := r.open(v)
		d.Publish(1, "t", "")
		r.hears(d, "PUBACK 1 0x00")
		if got := r.runner.Arrivals()[0].Value; got == nil || len(got) != 0 {
			t.Errorf("the value is %#v, want no bytes", got)
		}
	})
}

// TestMemory: a message takes its memory of the buffer budget of the Node for as long as its request runs, and
// one that finds none fails without a request. So does one with a list of more than 256 User Properties,
// which takes 32 bytes for each of them.
func TestMemory(t *testing.T) {
	for _, tt := range []struct {
		name string
		// user is how many User Properties the message has, and takes what it holds.
		user  int
		takes int64
	}{
		{"few User Properties", 256, body.Increment},
		{"many User Properties", 257, 2 * body.Increment},
	} {
		with := func(p *packet.Properties) {
			for i := range tt.user {
				p.AddUser("n", fmt.Sprint(i))
			}
		}
		t.Run(tt.name, func(t *testing.T) {
			alone(t, func(t *testing.T, r *rig) {
				r.budget.SetTotal(tt.takes)
				end := r.hold()
				d := r.open(v5)
				d.Publish(1, "slow", "x", with)
				synctest.Wait()
				if got := r.budget.Used(); got != tt.takes {
					t.Errorf("a message that runs holds %d bytes, want %d", got, tt.takes)
				}
				end(ingress.Ending{Status: http.StatusOK})
				r.hears(d, "PUBACK 1 0x00")
				synctest.Wait()
				if got := r.budget.Used(); got != 0 {
					t.Errorf("a message that is done holds %d bytes", got)
				}
				if got := len(r.runner.Arrivals()[0].Headers); got != tt.user {
					t.Errorf("the message has %d headers, want %d", got, tt.user)
				}
			})
		})
		t.Run(tt.name+", no room", func(t *testing.T) {
			alone(t, func(t *testing.T, r *rig) {
				r.budget.SetTotal(tt.takes - body.Increment)
				d := r.open(v5)
				d.Publish(1, "t", "x", with)
				r.hears(d, "PUBACK 1 0x97 RZ-RT-004")
				if got := r.topics(); len(got) > 0 {
					t.Errorf("requests ran: %q", got)
				}
			})
		})
	}
	t.Run("no room in MQTT 3.1.1", func(t *testing.T) {
		alone(t, func(_ *testing.T, r *rig) {
			r.budget.SetTotal(0)
			d := r.open(v311)
			d.Publish(1, "t", "x")
			r.hears(d, devicetest.Closed)
		})
	})
}

// TestLimits covers docs/architecture/07-multi-protocol.md "MQTT listeners", the limits: those of the listener
// and, for the size of a packet, those of the Revision that is active when the device connects. A later one
// does not change what the device was told.
func TestLimits(t *testing.T) {
	alone(t, func(t *testing.T, r *rig) {
		r.reload(func(p *plan) { p.limits.MaxRequestBodyBytes, p.limits.MaxRequestHeaderBytes = 1000, 200 })
		d := r.dial(v5, first)
		d.Connect(devicetest.As("sensor", ""), func(c *packet.Connect) { c.KeepAlive = 0 })
		ack, ok := d.Next().(*packet.Connack)
		if !ok || ack.Code != packet.Success {
			t.Fatalf("the device hears %+v", ack)
		}
		synctest.Wait()
		for id, want := range map[packet.PropertyID]uint32{
			packet.MaximumPacketSize: 1200, packet.ReceiveMaximum: 4, packet.ServerKeepAlive: 1200,
		} {
			if got, _ := ack.Properties.Number(id); got != want {
				t.Errorf("the device is told a %s of %d, want %d", id, got, want)
			}
		}
		r.reload(func(p *plan) { p.limits.MaxRequestBodyBytes = 10 })
		d.Publish(1, "t", strings.Repeat("x", 1000))
		r.hears(d, "PUBACK 1 0x00")
		d.Publish(2, "t", strings.Repeat("x", 1001))
		r.hears(d, "PUBACK 2 0x83 RZ-RT-003")
	})
}

// identified returns a Gate that takes each device as what its user name says: "consumer:" or "principal:" with
// a name, or nobody.
func (r *rig) identified() gateFunc {
	return func(_ context.Context, a *device.Applicant) device.Verdict {
		kind, name, _ := strings.Cut(a.UserName, ":")
		v := r.taken(name)
		switch kind {
		case "consumer":
		case "principal":
			v.Device.Identity = &filter.Identity{Principal: name}
		default:
			v.Device.Identity = &filter.Identity{}
		}
		return v
	}
}

// TestOneConnection covers docs/architecture/07-multi-protocol.md "Embedded MQTT broker mode", one connection for
// each device: a device is its Client Identifier together with its Consumer, or with the name in its
// credential, over all listeners of the Node.
func TestOneConnection(t *testing.T) {
	type who struct{ name, id, listener string }
	for _, tt := range []struct {
		name     string
		old, new who
		ends     bool
	}{
		{"the same device", who{"consumer:sensor", "a", first}, who{"consumer:sensor", "a", first}, true},
		{"on another listener", who{"consumer:sensor", "a", first}, who{"consumer:sensor", "a", second}, true},
		{"another Consumer", who{"consumer:sensor", "a", first}, who{"consumer:probe", "a", first}, false},
		{"another Client Identifier", who{"consumer:sensor", "a", first}, who{"consumer:sensor", "b", first}, false},
		{"the same credential without a Consumer", who{"principal:jwt:i#7", "a", first}, who{"principal:jwt:i#7", "a", second}, true},
		{"another credential", who{"principal:jwt:i#7", "a", first}, who{"principal:jwt:i#8", "a", first}, false},
		{"a credential with the name of a Consumer", who{"consumer:sensor", "a", first}, who{"principal:sensor", "a", first}, false},
		{"names that read alike together", who{"principal:jwt:i#7", "1", first}, who{"principal:jwt:i#", "71", first}, false},
		{"credentials without a name", who{"", "a", first}, who{"", "a", first}, false},
	} {
		each(t, tt.name, func(_ *testing.T, r *rig, v packet.Version) {
			r.gate = r.identified()
			signIn := func(w who) *devicetest.Device {
				d := r.dial(v, w.listener)
				r.enter(d, devicetest.As(w.name, ""), devicetest.Named(w.id))
				return d
			}
			old := signIn(tt.old)
			signIn(tt.new).Goes()
			if !tt.ends {
				old.Goes()
				return
			}
			r.hears(old, "DISCONNECT 0x8E", devicetest.Closed)
			synctest.Wait()
			if n := r.counts.Disconnects[emit.DisconnectTakenOver].Value(); n != 1 {
				r.t.Errorf("the end of the connection is counted %d times at its reason", n)
			}
		})
	}
}

// TestWill covers docs/architecture/07-multi-protocol.md "Embedded MQTT broker mode", the Will Message: it runs as
// the last message of a device that is gone, and not where the Node ended the connection.
func TestWill(t *testing.T) {
	for _, tt := range []struct {
		name string
		// ends has the connection end.
		ends func(r *rig, d *devicetest.Device)
		runs bool
		// counts is the result of the message, -1 where nothing is counted.
		counts int
		// only is the one version that can have this, 0 for both.
		only packet.Version
	}{
		{"the connection is lost", func(_ *rig, d *devicetest.Device) { d.Vanish() }, true, emit.IngressAccepted, 0},
		{"a DISCONNECT that asks for it", func(_ *rig, d *devicetest.Device) { d.Send(&packet.Disconnect{Code: packet.DisconnectWithWill}) }, true, emit.IngressAccepted, v5},
		{"the keep alive passed", func(r *rig, _ *devicetest.Device) { r.pass(90 * time.Second) }, true, emit.IngressAccepted, 0},
		{"the device connected again", func(r *rig, d *devicetest.Device) { r.open(d.Version()) }, true, emit.IngressAccepted, 0},
		{"a normal DISCONNECT", func(_ *rig, d *devicetest.Device) { d.Send(&packet.Disconnect{}) }, false, -1, 0},
		{"a packet that is not allowed", func(_ *rig, d *devicetest.Device) {
			d.Send(&packet.Publish{Topic: "t", QoS: packet.ExactlyOnce, ID: 1})
		}, false, emit.IngressDropped, 0},
		{"a credential that is revoked", func(r *rig, d *devicetest.Device) {
			r.keeper.says.Store(uint32(filter.Revoked))
			d.Send(&packet.Pingreq{})
		}, false, emit.IngressDropped, 0},
		{"a credential that was revoked as the connection was lost", func(r *rig, d *devicetest.Device) {
			r.keeper.says.Store(uint32(filter.Revoked))
			d.Vanish()
		}, false, emit.IngressDropped, 0},
		{"a new Revision", func(r *rig, _ *devicetest.Device) { r.reload(func(p *plan) { delete(p.on, first) }) }, false, emit.IngressDropped, 0},
		{"a Drain", func(r *rig, _ *devicetest.Device) { r.streams.Drain(0) }, false, emit.IngressDropped, 0},
		{"a message that has to come again", func(_ *rig, d *devicetest.Device) { d.Publish(1, "fails", "") }, false, emit.IngressDropped, v311},
	} {
		each(t, tt.name, func(t *testing.T, r *rig, v packet.Version) {
			if tt.only != 0 && v != tt.only {
				t.Skip("the other version has no such end")
			}
			r.runner.Answer(func(_ context.Context, a *ingress.Arrival) ingress.Ending {
				if a.Topic == "fails" {
					return ingress.Ending{Status: http.StatusServiceUnavailable}
				}
				return ingress.Ending{Status: http.StatusOK}
			})
			d := r.open(v, devicetest.Will("gone/7", "lost"))
			tt.ends(r, d)
			synctest.Wait()
			ran := slices.Contains(r.topics(), "gone/7")
			if ran != tt.runs {
				t.Errorf("the Will Message ran: %t, want %t", ran, tt.runs)
			}
			if ran {
				a := r.runner.Arrivals()[0]
				if string(a.Value) != "lost" || a.Listener != first || a.Device.Identity.Consumer.Name != "sensor" {
					t.Errorf("the Will Message ran as %+v of %+v", a.Message, a.Device)
				}
			}
			for i, c := range r.counts.Messages {
				var want int64
				if i == tt.counts {
					want = 1
				}
				if tt.name == "a message that has to come again" && i == emit.IngressRefused {
					want = 1
				}
				if got := c.Value(); got != want {
					t.Errorf("%d messages have the result %d, want %d", got, i, want)
				}
			}
		})
	}
}

// TestWillMemory: a Will Message takes its memory while the connection is open, and a device that finds none for it
// does not get in.
func TestWillMemory(t *testing.T) {
	each(t, "", func(t *testing.T, r *rig, v packet.Version) {
		r.budget.SetTotal(body.Increment)
		d := r.open(v, devicetest.Named("a"), devicetest.Will("gone", "x"))
		if got := r.budget.Used(); got != body.Increment {
			t.Errorf("the Will Message holds %d bytes, want %d", got, body.Increment)
		}
		late := r.dial(v, first)
		late.Connect(devicetest.As("sensor", ""), devicetest.Named("b"), devicetest.Will("gone", "x"))
		r.hears(late, map[packet.Version]string{v5: "CONNACK 0x97 RZ-RT-004", v311: "CONNACK 0x03"}[v], devicetest.Closed)
		d.Leave()
		r.served.Wait()
	})
}
