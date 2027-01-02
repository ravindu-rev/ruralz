// Copyright 2027 Revington
// SPDX-License-Identifier: Apache-2.0

package testrun

import (
	"crypto/tls"
	"errors"
	"net"
	"net/http"
	"net/url"
	"reflect"
	"strings"
	"testing"
	"testing/iotest"
	"time"

	"github.com/ravindu-rev/ruralz/internal/clock/clocktest"
	"github.com/ravindu-rev/ruralz/internal/mqtt/packet"
	"github.com/ravindu-rev/ruralz/internal/testkit/pki"
)

// TestDeviceCaseProblems checks what the members of an mqtt case may hold, as
// TestCaseFileProblems does for the others. What a case may expect is what a
// listener can answer a device of its version.
func TestDeviceCaseProblems(t *testing.T) {
	const (
		device = "name: c, protocol: mqtt, "
		topic  = device + "request: {topic: a}"
		old    = device + `request: {topic: a, version: "3.1.1"}`
		once   = device + "request: {topic: a, qos: 0}"
		// connect, message and end name the codes of a listener.
		connect = "connectCode must be 0, 128, 134, 135, 136, 149 or 151, the codes with which a listener answers a CONNECT of version 5.0"
		message = "reasonCode must be 0, 128, 131, 135, 144 or 151, the codes with which a listener answers a message of version 5.0"
		end     = "disconnectCode must be 128, 135, 139, 142, 149, 152 or 160, the codes with which a listener ends a connection of version 5.0"
		out     = "needs connectCode 0: a device that is not let in publishes nothing"
	)
	for _, tc := range []struct{ name, one, want string }{
		{"no topic", "{" + device + "request: ^{body: x}}", "topic is required"},
		{"empty topic", `{` + device + `request: {topic: ^""}}`, "topic must be a non-empty string"},
		{"topic with a wildcard", `{` + device + `request: {topic: ^"a/+"}}`, `topic "a/+": a message goes to one topic of MQTT, so + and # are not in it`},
		{"topic with a control character", `{` + device + `request: {topic: ^"a\tb"}}`, `topic "a\tb": a text of MQTT is UTF-8 without control characters and noncharacters`},
		{"path of mqtt", "{" + device + "request: {topic: a, ^path: /x}}", "path is for protocols http, sse, grpc and websocket, not mqtt"},
		{"source of mqtt", "{" + device + "request: {topic: a, ^source: orders}}", "source is for protocol message, not mqtt"},
		{"unknown member of a request", "{" + device + "request: {topic: a, ^retain: true}}", `unknown field "retain"`},
		{"qos 2", "{" + device + "request: {topic: a, qos: ^2}}", "qos must be an integer from 0 to 1"},
		{"version of a number", "{" + device + "request: {topic: a, version: ^5.0}}", `version must be "5.0" or "3.1.1", in quotes`},
		{"another version", "{" + device + `request: {topic: a, version: ^"3.1"}}`, `version must be "5.0" or "3.1.1", in quotes`},
		{"empty clientId", "{" + device + `request: {topic: a, clientId: ^""}}`, "clientId must be a non-empty string"},
		{"clientId with a control character", "{" + device + `request: {topic: a, clientId: ^"a\e"}}`, "clientId: a text of MQTT is UTF-8 without control characters and noncharacters"},
		{"username of a number", "{" + device + "request: {topic: a, username: ^7}}", "username must be a string"},
		{"username with a line break", "{" + device + `request: {topic: a, username: ^"a\nb"}}`, "username: it holds CR, LF or U+0000"},
		{"password of a number", "{" + device + "request: {topic: a, username: a, password: ^7}}", "password must be a string or {file: PATH}"},
		{"password outside", "{" + device + "request: {topic: a, username: a, password: {file: ^../key}}}", "password file must be a path inside the case file's directory"},
		{"password above 64 KiB", "{" + device + "request: {topic: a, username: a, password: ^" + strings.Repeat("s", 65536) + "}}", "password has more than 65535 bytes"},
		{"body and json", "{" + device + "request: ^{topic: a, body: x, json: {}}}", "a request holds at most one of body and json"},

		{"headers of a list", "{" + device + "request: {topic: a, headers: ^[a]}}", "headers must be an object"},
		{"header of a number", "{" + device + "request: {topic: a, headers: {a: ^1}}}", `header "a" must be a string or {file: PATH}`},
		{"header name with a control character", "{" + device + `request: {topic: a, headers: {^"a\tb": c}}}`, `the name of header "a\tb": a text of MQTT is UTF-8 without control characters and noncharacters`},
		{"header with a control character", "{" + device + `request: {topic: a, headers: {a: ^"b\tc"}}}`, `header "a": a text of MQTT is UTF-8 without control characters and noncharacters`},
		{"two content types", "{" + device + "request: {topic: a, headers: {content-type: a, ^Content-Type: b}}}", `header "Content-Type": a message has one Content Type`},

		{"headers of 3.1.1", "{" + device + `request: {topic: a, version: "3.1.1", headers: ^{a: b}}}`, `headers need version "5.0": a message of MQTT 3.1.1 has none`},
		{"password alone in 3.1.1", "{" + device + `request: {topic: a, version: "3.1.1", password: ^a}}`, `password needs username in version "3.1.1"`},

		{"empty expect", "{" + topic + ", expect: ^{}}", "expect must be an object with any of connectCode, reasonCode, disconnectCode, reasonString and closed"},
		{"status of mqtt", "{" + topic + ", expect: {^status: 200}}", "status is for protocols http, sse, grpc, websocket and message, not mqtt"},
		{"result of mqtt", "{" + topic + ", expect: {^result: done}}", "result is for protocol message, not mqtt"},
		{"unknown member of expect", "{" + topic + ", expect: {^ack: true}}", `unknown field "ack"`},
		{"connectCode by name", "{" + topic + ", expect: {connectCode: ^refused}}", "connectCode must be an integer from 0 to 255, or none"},
		{"connectCode above a byte", "{" + topic + ", expect: {connectCode: ^256}}", "connectCode must be an integer from 0 to 255"},
		{"reasonCode below 0", "{" + topic + ", expect: {reasonCode: ^-1}}", "reasonCode must be an integer from 0 to 255"},
		{"reasonString of a number", "{" + topic + ", expect: {reasonString: ^1}}", "reasonString must be a string"},
		{"closed false", "{" + topic + ", expect: {closed: ^false}}", "closed must be true"},

		{"connectCode of no listener", "{" + topic + ", expect: {connectCode: ^132}}", connect},
		{"connectCode of 3.1.1 in 5.0", "{" + topic + ", expect: {connectCode: ^5}}", connect},
		{"connectCode of 5.0 in 3.1.1", "{" + old + ", expect: {connectCode: ^135}}", "connectCode must be 0, 3, 4 or 5, the codes with which a listener answers a CONNECT of version 3.1.1"},
		{"reasonCode of no listener", "{" + topic + ", expect: {reasonCode: ^16}}", message},
		{"reasonCode in 3.1.1", "{" + old + ", expect: {reasonCode: ^0}}", `reasonCode needs version "5.0": a PUBACK of MQTT 3.1.1 has no code`},
		{"reasonCode for QoS 0", "{" + once + ", expect: {reasonCode: ^0}}", "reasonCode needs qos 1: a message of QoS 0 has no answer"},
		{"disconnectCode of no listener", "{" + topic + ", expect: {disconnectCode: ^0}}", end},
		{"disconnectCode in 3.1.1", "{" + old + ", expect: {disconnectCode: ^152}}", `disconnectCode needs version "5.0": a listener ends a connection of MQTT 3.1.1 without a word, which closed expects`},
		{"two answers to a message", "{" + topic + ", expect: {reasonCode: 0, disconnectCode: ^152}}", "disconnectCode stands beside reasonCode, and a message has one answer"},

		{"reasonCode of a refused device", "{" + topic + ", expect: {connectCode: 135, reasonCode: ^135}}", "reasonCode " + out},
		{"disconnectCode of a refused device", "{" + topic + ", expect: {connectCode: 135, disconnectCode: ^152}}", "disconnectCode " + out},
		{"closed for a refused device", "{" + old + ", expect: {connectCode: 5, closed: ^true}}", "closed " + out},
		{"reasonCode of a device without an answer", "{" + topic + ", expect: {connectCode: none, closed: true, reasonCode: ^0}}", "reasonCode " + out},
		{"connectCode none alone", "{" + topic + ", expect: {connectCode: ^none}}", "connectCode none needs closed: a listener that says nothing closes the connection"},
		{"closed in 5.0", "{" + topic + ", expect: {closed: ^true}}", `closed needs version "3.1.1" or connectCode none: a listener ends a connection of MQTT 5.0 with a DISCONNECT, which disconnectCode expects`},

		{"reasonString of a success", "{" + topic + ", expect: {reasonString: ^a}}", "reasonString needs a code other than 0, of which it is the reason"},
		{"reasonString of a closed connection", "{" + topic + ", expect: {connectCode: none, closed: true, reasonString: ^a}}", "reasonString needs a code other than 0, of which it is the reason"},
		{"reasonString in 3.1.1", "{" + old + ", expect: {connectCode: 5, reasonString: ^a}}", `reasonString needs version "5.0": MQTT 3.1.1 has none`},
	} {
		t.Run(tc.name, func(t *testing.T) { checkProblem(t, tc.one, tc.want) })
	}
}

// sensor is the device of a case as the server of a test sees it.
type sensor struct {
	t       *testing.T
	conn    net.Conn
	in      *packet.Reader
	connect *packet.Connect
	// serverName is the name that the device asked for over TLS.
	serverName string
}

// serveSensors hands every device that connects to a port of its own, over TLS with cfg unless
// that is nil, to serve, one after another, and returns the URL of the port. The connection
// closes once serve returns.
func serveSensors(t *testing.T, cfg *tls.Config, serve func(s *sensor)) string {
	t.Helper()
	address := listen(t, func(c net.Conn) {
		s := &sensor{t: t, conn: c}
		if cfg != nil {
			secure := tls.Server(c, cfg)
			if secure.HandshakeContext(t.Context()) != nil {
				return
			}
			s.conn, s.serverName = secure, secure.ConnectionState().ServerName
		}
		s.in = packet.NewReader(s.conn, packet.Client, packet.Limits{Packet: packet.MaxSize, Head: packet.MaxSize})
		var err error
		if s.connect, err = s.in.Connect(); err != nil {
			t.Errorf("the CONNECT: %v", err)
			return
		}
		serve(s)
	})
	scheme := "mqtt"
	if cfg != nil {
		scheme = "mqtts"
	}
	return scheme + strings.TrimPrefix(address, "http")
}

// says sends packets to the device.
func (s *sensor) says(ps ...packet.Packet) {
	s.t.Helper()
	var b []byte
	for _, p := range ps {
		var err error
		if b, err = p.Append(b, s.connect.Version); err != nil {
			s.t.Errorf("a %s that no server sends: %v", p.Type(), err)
		}
	}
	_, _ = s.conn.Write(b)
}

// takes lets the device in and returns its message with the payload.
func (s *sensor) takes() (*packet.Publish, string) {
	s.t.Helper()
	s.says(&packet.Connack{})
	p, err := s.in.Next()
	m, ok := p.(*packet.Publish)
	if err != nil || !ok {
		s.t.Errorf("the device sends %v, %v, want its message", p, err)
		return &packet.Publish{}, ""
	}
	b := make([]byte, s.in.Unread())
	if err := s.in.ReadPayload(b); err != nil {
		s.t.Errorf("the payload: %v", err)
	}
	return m, string(b)
}

// leaves reads until the device has said goodbye or closed the connection, and returns how many
// messages came on the way.
func (s *sensor) leaves() (messages int) {
	for {
		switch p, err := s.in.Next(); p.(type) {
		case *packet.Publish:
			messages++
		case *packet.Disconnect:
			return messages
		default:
			if err != nil {
				return messages
			}
		}
	}
}

// because returns the properties of a packet with a Reason String.
func because(reason string) (p packet.Properties) {
	p.SetText(packet.ReasonString, reason)
	return p
}

// deviceCase returns an mqtt case with the members request, in braces, and expect; an empty one is none.
func deviceCase(request, expect string) string {
	one := "{name: c, protocol: mqtt, request: " + request
	if expect != "" {
		one += ", expect: " + expect
	}
	return caseFileOf(one + "}")
}

// TestDeviceCases runs a case against each answer of a listener: it passes where it expects that one, and
// otherwise says what came and what it expects. A device that the case does not expect to be let in publishes
// nothing.
func TestDeviceCases(t *testing.T) {
	const (
		v5   = "{topic: a/b, body: x}"
		v3   = `{topic: a/b, body: x, version: "3.1.1"}`
		once = "{topic: a/b, body: x, qos: 0}"
		code = "RZ-AUTH-001"
	)
	refuses := func(c packet.ReasonCode, reason string) func(*sensor) {
		return func(s *sensor) {
			p := &packet.Connack{Code: c}
			if reason != "" {
				p.Properties = because(reason)
			}
			s.says(p)
			if s.leaves() != 0 {
				s.t.Error("a device that is not let in publishes its message")
			}
		}
	}
	hangsUp := func(*sensor) {}
	letsIn := func(s *sensor) {
		s.says(&packet.Connack{})
		if s.leaves() != 0 {
			s.t.Error("a device that should not be let in publishes its message")
		}
	}
	answers := func(ps ...packet.Packet) func(*sensor) {
		return func(s *sensor) {
			s.takes()
			s.says(ps...)
			s.leaves()
		}
	}
	puback := func(c packet.ReasonCode, reason string) *packet.Ack {
		p := &packet.Ack{Of: packet.TypePuback, ID: 1, Code: c}
		if reason != "" {
			p.Properties = because(reason)
		}
		return p
	}
	drops := func(s *sensor) { s.takes() }
	for _, tc := range []struct {
		name, request, expect string
		serve                 func(*sensor)
		want                  string
	}{
		{"a message that is taken", v5, "", answers(puback(0, "")), ""},
		{"a message that is taken, said", v5, "{connectCode: 0, reasonCode: 0}", answers(puback(0, "")), ""},
		{"a message of 3.1.1 that is taken", v3, "", answers(puback(0, "")), ""},
		{"a message of QoS 0 that is read", once, "", answers(&packet.Pingresp{}), ""},
		{"a message of QoS 0 and 3.1.1 that is read", `{topic: a/b, qos: 0, version: "3.1.1"}`, "{connectCode: 0}", answers(&packet.Pingresp{}), ""},
		{"a message that is refused", v5, "{reasonCode: 135, reasonString: " + code + "}", answers(puback(packet.NotAuthorized, code)), ""},
		{"a message that is refused without a reason", v5, `{reasonCode: 135, reasonString: ""}`, answers(puback(packet.NotAuthorized, "")), ""},
		{"a message that ends the connection", v5, "{disconnectCode: 152, reasonString: RZ-RT-018}", answers(&packet.Disconnect{Code: packet.AdministrativeAction, Properties: because("RZ-RT-018")}), ""},
		{"a message of QoS 0 that ends the connection", once, "{disconnectCode: 149}", answers(&packet.Disconnect{Code: packet.PacketTooLarge}), ""},
		{"a message of 3.1.1 that ends the connection", v3, "{closed: true}", drops, ""},
		{"a device that is refused", v5, "{connectCode: 134, reasonString: " + code + "}", refuses(packet.BadUserNameOrPassword, code), ""},
		{"a code in hexadecimal, as the standard has it", v5, "{connectCode: 0x86}", refuses(packet.BadUserNameOrPassword, ""), ""},
		{"a device of 3.1.1 that is refused", v3, "{connectCode: 4}", refuses(packet.RefusedCredentials, ""), ""},
		{"a device without an answer", v5, "{connectCode: none, closed: true}", hangsUp, ""},
		{"a device of 3.1.1 without an answer", v3, "{connectCode: none, closed: true}", hangsUp, ""},

		{"another code of a message", v5, "", answers(puback(packet.NotAuthorized, code)), `reasonCode 135 with reasonString "RZ-AUTH-001", want 0`},
		{"a code of a message that is taken", v5, "{reasonCode: 135}", answers(puback(0, "")), "reasonCode 0, want 135"},
		{"another code of a device", v5, "{connectCode: 134}", refuses(packet.NotAuthorized, ""), "connectCode 135, want 134"},
		{"another code of a device of 3.1.1", v3, "", refuses(packet.RefusedNotAuthorized, ""), "connectCode 5, want 0"},
		{"a device that is let in", v5, "{connectCode: 134}", letsIn, "connectCode 0, want 134"},
		{"a device that is let in and not expected to hear anything", v5, "{connectCode: none, closed: true}", letsIn, "connectCode 0, want a connection that closes without a CONNACK"},
		{"a device that is refused before its message", v5, "{reasonCode: 131}", refuses(packet.NotAuthorized, code), `connectCode 135 with reasonString "RZ-AUTH-001", want 0`},
		{"no answer to a device", v5, "", hangsUp, "a connection that closes without a CONNACK, want connectCode 0"},
		{"no answer to a device that is to be refused", v5, "{connectCode: 134}", hangsUp, "a connection that closes without a CONNACK, want connectCode 134"},
		{"no answer to a message", v5, "", drops, "a connection that closes without an answer to the message, want reasonCode 0"},
		{"no answer to a message of 3.1.1", v3, "", drops, "a connection that closes without an answer to the message, want a PUBACK"},
		{"no answer behind a message of QoS 0", once, "", drops, "a connection that closes without an answer to the message, want a PINGRESP"},
		{"an answer that was to be none", v3, "{closed: true}", answers(puback(0, "")), "a PUBACK, want a connection that closes without an answer to the message"},
		{"a DISCONNECT in place of a PUBACK", v5, "{reasonCode: 135}", answers(&packet.Disconnect{Code: packet.AdministrativeAction, Properties: because("RZ-RT-018")}), `disconnectCode 152 with reasonString "RZ-RT-018", want reasonCode 135`},
		{"a PUBACK in place of a DISCONNECT", v5, "{disconnectCode: 152}", answers(puback(0, "")), "reasonCode 0, want disconnectCode 152"},
		{"another code of a DISCONNECT", v5, "{disconnectCode: 152}", answers(&packet.Disconnect{Code: packet.ServerShuttingDown}), "disconnectCode 139, want 152"},
		{"a PINGRESP in place of a DISCONNECT", once, "{disconnectCode: 152}", answers(&packet.Pingresp{}), "a PINGRESP, want disconnectCode 152"},

		{"another reasonString", v5, "{reasonCode: 135, reasonString: RZ-AUTH-002}", answers(puback(packet.NotAuthorized, code)), `reasonString is "RZ-AUTH-001", want "RZ-AUTH-002"`},
		{"no reasonString", v5, "{reasonCode: 135, reasonString: RZ-AUTH-002}", answers(puback(packet.NotAuthorized, "")), `reasonString missing, want "RZ-AUTH-002"`},
		{"a reasonString that was to be none", v5, `{connectCode: 135, reasonString: ""}`, refuses(packet.NotAuthorized, code), `reasonString is "RZ-AUTH-001", want none`},

		{"what no server sends", v5, "", func(s *sensor) { s.says(&packet.Pingresp{}); s.leaves() }, "request failed: the server sent a packet that nothing asked for: PINGRESP"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tg := targetAt(t, serveSensors(t, nil, tc.serve), still())
			tg.proxy = func(*http.Request) (*url.URL, error) { return nil, errors.New("no device asks for a proxy") }
			got := failures(t, tg, t.TempDir(), deviceCase(tc.request, tc.expect))
			if tc.want == "" {
				check(t, got)
				return
			}
			check(t, got, tc.want)
		})
	}
}

// TestWhatADeviceSends checks the CONNECT and the message of a case, whose values may come from
// files: names and passwords, the version, the headers, and a content type for json that no header
// gives.
func TestWhatADeviceSends(t *testing.T) {
	type sent struct {
		version                     packet.Version
		user, password              string
		hasUser, hasPassword        bool
		qos                         packet.QoS
		topic, contentType, payload string
		hasContentType              bool
		headers                     []string
	}
	for _, tc := range []struct {
		name, request string
		want          sent
	}{
		{"nothing said", "{topic: a/b}", sent{version: packet.V5, qos: 1, topic: "a/b"}},
		{
			"everything said",
			"{topic: a/b, qos: 0, clientId: s-7, username: u, password: {file: ./key}, headers: {unit: celsius, Unit: {file: key}, content-type: text/csv}, json: {a: 1}}",
			sent{
				version: packet.V5, hasUser: true, user: "u", hasPassword: true, password: "s3cr3t", topic: "a/b", payload: `{"a":1}`,
				headers: []string{"unit=celsius", "Unit=s3cr3t"}, hasContentType: true, contentType: "text/csv",
			},
		},
		{"json", "{topic: a, json: [1.50]}", sent{version: packet.V5, qos: 1, topic: "a", payload: "[1.50]", hasContentType: true, contentType: "application/json"}},
		{"json with an empty content type", `{topic: a, headers: {Content-Type: ""}, json: 1}`, sent{version: packet.V5, qos: 1, topic: "a", payload: "1"}},
		{"json in 3.1.1", `{topic: a, json: 1, version: "3.1.1"}`, sent{version: packet.V311, qos: 1, topic: "a", payload: "1"}},
		{"an empty name and a password", `{topic: a, body: x, username: "", password: p, version: "5.0"}`, sent{version: packet.V5, hasUser: true, hasPassword: true, password: "p", qos: 1, topic: "a", payload: "x"}},
		{"a password alone", "{topic: a, password: p}", sent{version: packet.V5, hasPassword: true, password: "p", qos: 1, topic: "a"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := make(chan sent, 1)
			base := serveSensors(t, nil, func(s *sensor) {
				m, payload := s.takes()
				c := s.connect
				g := sent{
					version: c.Version, user: c.UserName, password: c.Password, hasUser: c.HasUserName, hasPassword: c.HasPassword,
					qos: m.QoS, topic: m.Topic, payload: payload,
				}
				g.contentType, g.hasContentType = m.Properties.Text(packet.ContentType)
				for name, value := range m.Properties.User() {
					g.headers = append(g.headers, name+"="+value)
				}
				got <- g
				if m.QoS == packet.AtMostOnce {
					s.says(&packet.Pingresp{})
				} else {
					s.says(&packet.Ack{Of: packet.TypePuback, ID: 1})
				}
				s.leaves()
			})
			dir := t.TempDir()
			write(t, dir, "key", "s3cr3t\n")
			check(t, failures(t, targetAt(t, base, still()), dir, deviceCase(tc.request, "")))
			if g := <-got; !reflect.DeepEqual(g, tc.want) {
				t.Errorf("the device sent\n%+v\nwant\n%+v", g, tc.want)
			}
		})
	}
}

// TestClientIDs: a case without clientId is another device each time that it runs, with a name that
// every server of MQTT takes, and one with it is the same.
func TestClientIDs(t *testing.T) {
	ids := make(chan string, 2)
	base := serveSensors(t, nil, func(s *sensor) {
		ids <- s.connect.ClientID
		s.takes()
		s.says(&packet.Ack{Of: packet.TypePuback, ID: 1})
		s.leaves()
	})
	run := func(request string) [2]string {
		t.Helper()
		check(t, failures(t, targetAt(t, base, still()), t.TempDir(), caseFileOf("{name: c, protocol: mqtt, repeat: 2, request: "+request+"}")))
		return [2]string{<-ids, <-ids}
	}
	got := run("{topic: a}")
	for _, id := range got {
		if len(id) != 22 || strings.Trim(id, "abcdefghijklmnopqrstuvwxyz0123456789") != "" {
			t.Errorf("the device is %q, want at most 23 letters and digits", id)
		}
	}
	if got[0] == got[1] {
		t.Errorf("both runs are the device %s", got[0])
	}
	if got := run("{topic: a, clientId: s-7}"); got != [2]string{"s-7", "s-7"} {
		t.Errorf("the devices are %q, want s-7 twice", got)
	}
	tg := targetAt(t, base, still())
	tg.rand = iotest.ErrReader(errors.New("no randomness"))
	check(t, failures(t, tg, t.TempDir(), deviceCase("{topic: a}", "")), "no clientId for the device: no randomness")
}

// TestDevicesRunOutOfTime: a case fails once its 30 s are over, and says for which packet it waited,
// though that comes with the end of the time.
func TestDevicesRunOutOfTime(t *testing.T) {
	for _, tc := range []struct {
		name, request string
		late          func(s *sensor, up func())
		want          string
	}{
		{"a CONNACK", "{topic: a}", func(s *sensor, up func()) { up(); s.says(&packet.Connack{}) }, "no CONNACK within 30s"},
		{"a PUBACK", "{topic: a}", func(s *sensor, up func()) { s.takes(); up(); s.says(&packet.Ack{Of: packet.TypePuback, ID: 1}) }, "no PUBACK within 30s"},
		{"a PINGRESP", "{topic: a, qos: 0}", func(s *sensor, up func()) { s.takes(); up(); s.says(&packet.Pingresp{}) }, "no PINGRESP within 30s"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			clk := clocktest.New(epoch())
			base := serveSensors(t, nil, func(s *sensor) {
				tc.late(s, func() { clk.Advance(RequestTimeout) })
				s.leaves()
			})
			check(t, failures(t, targetAt(t, base, clk), t.TempDir(), deviceCase(tc.request, "")), tc.want)
			if n := clk.Pending(); n != 0 {
				t.Errorf("%d timers are still set", n)
			}
		})
	}
}

// TestDevicesNeedAListener: a case whose target nobody serves fails with the reason.
func TestDevicesNeedAListener(t *testing.T) {
	ln, err := (&net.ListenConfig{}).Listen(t.Context(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	address := ln.Addr().String()
	_ = ln.Close()
	got := failures(t, targetAt(t, "mqtt://"+address, still()), t.TempDir(), deviceCase("{topic: a}", ""))
	if len(got) != 1 || !strings.HasPrefix(got[0], "request failed: dial tcp "+address+": ") {
		t.Errorf("failures %q, want a connection that failed", got)
	}
}

// TestDevicesOverTLS checks which name a device sends and verifies, which certificates it trusts, the one
// that it shows, and that it asks for the protocol mqtt. An mqtts target takes the cases without tls too, and
// verifies against the system roots then.
func TestDevicesOverTLS(t *testing.T) {
	ca, clients := newCA(t), newCA(t)
	dir := t.TempDir()
	device := issue(t, clients, pki.LeafOptions{CommonName: "sensor-7", Client: true})
	for file, content := range map[string][]byte{"ca.pem": ca.CertPEM, "device.pem": device.ChainPEM, "device.key": device.KeyPEM} {
		write(t, dir, file, string(content))
	}
	serve := func(s *sensor) {
		s.takes()
		s.says(&packet.Ack{Of: packet.TypePuback, ID: 1})
		s.leaves()
	}
	named := serverTLS(t, ca, nil)
	local, err := issue(t, ca, pki.LeafOptions{CommonName: "server", DNSNames: []string{"localhost"}, Server: true}).ServerTLS(clients)
	if err != nil {
		t.Fatal(err)
	}
	local.Time = epoch
	for _, cfg := range []*tls.Config{named, local} {
		cfg.NextProtos = []string{"mqtt"}
	}
	const trust = "caCertificate: {file: ca.pem}"
	for _, tc := range []struct {
		name string
		cfg  *tls.Config
		host string
		tls  string
		sni  string
		want string
	}{
		{"the name of the case", named, "127.0.0.1", "tls: {sni: api.shop.example, " + trust + "}, ", "api.shop.example", ""},
		{"the name of the target and a client certificate", local, "localhost", "tls: {" + trust + ", clientCertificate: {file: device.pem}, clientKey: {file: device.key}}, ", "localhost", ""},
		{"no client certificate", local, "localhost", "tls: {" + trust + "}, ", "localhost", "request failed: "},
		{"another name", named, "127.0.0.1", "tls: {" + trust + "}, ", "", "request failed: tls: failed to verify certificate: x509: cannot validate certificate for 127.0.0.1 because it doesn't contain any IP SANs"},
		{"nothing said", named, "127.0.0.1", "", "", "request failed: tls: failed to verify certificate: x509: "},
		{"no file", named, "127.0.0.1", "tls: {caCertificate: {file: none.pem}}, ", "", "tls caCertificate: "},
	} {
		t.Run(tc.name, func(t *testing.T) {
			names := make(chan string, 1)
			base := serveSensors(t, tc.cfg, func(s *sensor) {
				names <- s.serverName
				serve(s)
			})
			_, port, _ := net.SplitHostPort(strings.TrimPrefix(base, "mqtts://"))
			got := failures(t, targetAt(t, "mqtts://"+net.JoinHostPort(tc.host, port), clocktest.New(epoch())), dir,
				caseFileOf("{name: c, protocol: mqtt, "+tc.tls+"request: {topic: a}}"))
			if tc.want != "" {
				if len(got) != 1 || !strings.HasPrefix(got[0], tc.want) {
					t.Errorf("failures %q, want the one %q", got, tc.want)
				}
				return
			}
			check(t, got)
			if name := <-names; name != tc.sni {
				t.Errorf("the device asks for %q, want %q", name, tc.sni)
			}
		})
	}
}

// TestSecretsOfADevice: neither a password nor a value from a file shows where a listener repeats it.
func TestSecretsOfADevice(t *testing.T) {
	dir := t.TempDir()
	write(t, dir, "key", "k3y-of-sensor\n")
	for name, tc := range map[string]struct{ request, want string }{
		"a password":           {"{topic: a, username: u, password: p4ss-of-sensor}", `connectCode 134 with reasonString "the password {password} is wrong", want 0`},
		"a password in a file": {"{topic: a, username: u, password: {file: ./key}}", `connectCode 134 with reasonString "the password {file: ./key} is wrong", want 0`},
		"a header in a file":   {"{topic: a, username: u, password: k3y-of-sensor, headers: {token: {file: key}}}", `connectCode 134 with reasonString "the password {password} is wrong", want 0`},
	} {
		t.Run(name, func(t *testing.T) {
			base := serveSensors(t, nil, func(s *sensor) {
				s.says(&packet.Connack{Code: packet.BadUserNameOrPassword, Properties: because("the password " + s.connect.Password + " is wrong")})
				s.leaves()
			})
			check(t, failures(t, targetAt(t, base, still()), dir, deviceCase(tc.request, "")), tc.want)
		})
	}
}

// TestValuesThatNoDeviceCanSend: a value from a file is checked once it is read.
func TestValuesThatNoDeviceCanSend(t *testing.T) {
	dir := t.TempDir()
	write(t, dir, "binary", "a\x00b")
	write(t, dir, "long", strings.Repeat("s", 65536))
	for name, tc := range map[string]struct{ request, want string }{
		"a header":   {"{topic: a, headers: {token: {file: binary}}}", "header token: a text of MQTT is UTF-8 without control characters and noncharacters"},
		"a password": {"{topic: a, username: u, password: {file: long}}", "password has more than 65535 bytes"},
		"no file":    {"{topic: a, username: u, password: {file: none}}", "password: "},
	} {
		t.Run(name, func(t *testing.T) {
			got := failures(t, targetAt(t, "mqtt://127.0.0.1:1", still()), dir, deviceCase(tc.request, ""))
			if len(got) != 1 || !strings.HasPrefix(got[0], tc.want) {
				t.Errorf("failures %q, want the one %q", got, tc.want)
			}
		})
	}
}

// TestAddressesOfDevices checks the port that an mqtt and an mqtts target have without one.
func TestAddressesOfDevices(t *testing.T) {
	for target, want := range map[string]string{
		"mqtt://broker.example": "broker.example:1883", "mqtts://broker.example": "broker.example:8883",
		"mqtt://[::1]": "[::1]:1883", "mqtts://broker.example:9000": "broker.example:9000",
	} {
		u, err := url.Parse(target)
		if err != nil {
			t.Fatal(err)
		}
		if got := mqttAddress(u); !isMQTT(u) || got != want {
			t.Errorf("mqttAddress(%s) = %s, want %s", target, got, want)
		}
	}
}

// TestDevicesLeave: a case waits for the listener to close the connection after the goodbye, but no longer than
// a second.
func TestDevicesLeave(t *testing.T) {
	clk := clocktest.New(epoch())
	over := make(chan struct{})
	base := serveSensors(t, nil, func(s *sensor) {
		s.takes()
		s.says(&packet.Ack{Of: packet.TypePuback, ID: 1})
		s.leaves()
		// The device has said goodbye, and the listener keeps the connection.
		clk.Advance(time.Second)
		<-over
	})
	got := failures(t, targetAt(t, base, clk), t.TempDir(), deviceCase("{topic: a}", ""))
	close(over)
	check(t, got)
}
