// Copyright 2027 Revington
// SPDX-License-Identifier: Apache-2.0

package testrun

import (
	"context"
	"crypto/tls"
	"encoding/hex"
	"fmt"
	"io"
	"net"
	"net/url"
	"slices"
	"strconv"

	"github.com/ravindu-rev/ruralz/internal/brokermsg"
	"github.com/ravindu-rev/ruralz/internal/config/tree"
	mqttclient "github.com/ravindu-rev/ruralz/internal/mqtt/client"
	"github.com/ravindu-rev/ruralz/internal/mqtt/packet"
	"github.com/ravindu-rev/ruralz/internal/tlsconf"
	"github.com/ravindu-rev/ruralz/pkg/config/v1alpha1"
)

// An mqtt case is a device (docs/reference/01-cli-and-api-surface.md "Device
// cases"): it connects to a listener, publishes one message, waits for the answer to
// that and says goodbye.

// errPassword is a password that no CONNECT can have.
var errPassword = fmt.Errorf("password has more than %d bytes", brokermsg.MaxMQTTText)

// deviceRequest is what the request of an mqtt case says of its device.
type deviceRequest struct {
	// version is 0 for one that is none.
	version packet.Version
	qos     packet.QoS
	// clientID is empty for one that each run makes up.
	clientID string
	// username and password are nil for a device without them.
	username *string
	password *header
}

// deviceExpect is what an mqtt case expects of its listener, each nil without its
// member.
type deviceExpect struct {
	connectCode, reasonCode, disconnectCode *packet.ReasonCode
	// noConnack expects a connection that closes in place of the CONNACK, and closed
	// one that closes without a word wherever it does.
	noConnack, closed bool
	reasonString      *string
}

// deviceRequest decodes m, a member of the request of an mqtt case that no other
// protocol has; false is for one that it does not have either.
func (d decoder) deviceRequest(m tree.Member, r *deviceRequest) bool {
	switch m.Key {
	case "version":
		r.version = 0
		switch {
		case m.Value.Kind == tree.KindString && m.Value.Text == packet.V5.String():
			r.version = packet.V5
		case m.Value.Kind == tree.KindString && m.Value.Text == packet.V311.String():
			r.version = packet.V311
		default:
			d.fail(m.Value.Pos, `version must be "5.0" or "3.1.1", in quotes`)
		}
	case "qos":
		if n, ok := d.integer(m, 0, 1); ok {
			r.qos = packet.QoS(n) //nolint:gosec // G115: 0 or 1.
		}
	case "clientId":
		r.clientID = d.str(m, true)
		d.text(m.Value, m.Key, r.clientID)
	case "username":
		if r.username = d.field(m); r.username != nil {
			d.text(m.Value, m.Key, *r.username)
		}
	case "password":
		if r.password = d.value(m, m.Key); r.password != nil && len(r.password.value) > brokermsg.MaxMQTTText {
			d.fail(m.Value.Pos, "%v", errPassword)
		}
	default:
		return false
	}
	return true
}

// text reports a text s that no packet of MQTT can have; what names it.
func (d decoder) text(n *tree.Node, what, s string) {
	if err := brokermsg.CheckText(v1alpha1.UpstreamProtocolMQTT, s); err != nil {
		d.fail(n.Pos, "%s: %v", what, err)
	}
}

// deviceExpect decodes m, a member of the expect of an mqtt case; false is for one that
// it does not have.
func (d decoder) deviceExpect(m tree.Member, e *deviceExpect) bool {
	code := func() *packet.ReasonCode {
		n, ok := d.integer(m, 0, 255)
		if !ok {
			return nil
		}
		return new(packet.ReasonCode(n)) //nolint:gosec // G115: a byte.
	}
	switch m.Key {
	case "connectCode":
		switch e.noConnack = m.Value.Kind == tree.KindString && m.Value.Text == "none"; {
		case e.noConnack:
		case m.Value.Kind != tree.KindInt:
			d.fail(m.Value.Pos, "connectCode must be an integer from 0 to 255, or none")
		default:
			e.connectCode = code()
		}
	case "reasonCode":
		e.reasonCode = code()
	case "disconnectCode":
		e.disconnectCode = code()
	case "reasonString":
		e.reasonString = d.field(m)
	case "closed":
		if e.closed = m.Value.Kind == tree.KindBool && m.Value.Bool; !e.closed {
			d.fail(m.Value.Pos, "closed must be true")
		}
	default:
		return false
	}
	return true
}

// device checks the mqtt case n as a whole: that its version has what it sends, and that
// what it expects is one of the answers of a listener, each of which has one way to be
// expected (docs/architecture/07-multi-protocol.md "MQTT listeners").
func (d decoder) device(n *tree.Node, c *testCase) {
	request, ok := n.Get("request")
	if !ok || request.Kind != tree.KindMap {
		return
	}
	r, e := &c.req.device, &c.exp.device
	if _, set := request.Get("version"); !set {
		r.version = packet.V5
	}
	if _, set := request.Get("qos"); !set {
		r.qos = packet.AtLeastOnce
	}
	if c.req.topic != "" {
		if err := brokermsg.CheckTopic(v1alpha1.UpstreamProtocolMQTT, c.req.topic); err != nil {
			d.fail(place(request, "topic"), "topic %q: %v", c.req.topic, err)
		}
	}
	if r.version == 0 {
		return
	}
	if r.version == packet.V311 {
		if v, set := request.Get("headers"); set {
			d.fail(v.Pos, `headers need version "5.0": a message of MQTT 3.1.1 has none`)
		}
		if v, set := request.Get("password"); set && r.username == nil {
			d.fail(v.Pos, `password needs username in version "3.1.1"`)
		}
	}
	expect, ok := n.Get("expect")
	if !ok || expect.Kind != tree.KindMap {
		return
	}
	if name, why := e.misfit(r); why != "" {
		d.fail(place(expect, name), "%s %s", name, why)
	}
}

// misfit returns a member of e that says what no listener answers the device r, with the
// reason, or "" for none.
func (e *deviceExpect) misfit(r *deviceRequest) (name, why string) {
	v5 := r.version == packet.V5
	// after returns the members for what comes once the device is let in.
	var after []string
	for _, m := range []struct {
		name string
		set  bool
	}{{"reasonCode", e.reasonCode != nil}, {"disconnectCode", e.disconnectCode != nil}, {"closed", e.closed && !e.noConnack}} {
		if m.set {
			after = append(after, m.name)
		}
	}
	for _, m := range []struct {
		name string
		code *packet.ReasonCode
		all  []packet.ReasonCode
		what string
	}{
		{"connectCode", e.connectCode, mqttclient.ConnectCodes(r.version), "answers a CONNECT"},
		{"reasonCode", e.reasonCode, mqttclient.MessageCodes(r.version), "answers a message"},
		{"disconnectCode", e.disconnectCode, mqttclient.DisconnectCodes(r.version), "ends a connection"},
	} {
		switch {
		case m.code == nil:
		case m.all == nil && m.name == "reasonCode":
			return m.name, `needs version "5.0": a PUBACK of MQTT 3.1.1 has no code`
		case m.all == nil:
			return m.name, `needs version "5.0": a listener ends a connection of MQTT 3.1.1 without a word, which closed expects`
		case !slices.Contains(m.all, *m.code):
			return m.name, fmt.Sprintf("must be %s, the codes with which a listener %s of version %s", joinCodes(m.all), m.what, r.version)
		}
	}
	refused := e.connectCode != nil && *e.connectCode != packet.Success
	switch {
	case e.noConnack && !e.closed:
		return "connectCode", "none needs closed: a listener that says nothing closes the connection"
	case (refused || e.noConnack) && len(after) > 0:
		return after[0], "needs connectCode 0: a device that is not let in publishes nothing"
	case len(after) > 1:
		return after[1], "stands beside " + after[0] + ", and a message has one answer"
	case e.reasonCode != nil && r.qos == packet.AtMostOnce:
		return "reasonCode", "needs qos 1: a message of QoS 0 has no answer"
	case e.closed && !e.noConnack && v5:
		return "closed", `needs version "3.1.1" or connectCode none: a listener ends a connection of MQTT 5.0 with a DISCONNECT, which disconnectCode expects`
	case e.reasonString == nil:
	case !v5:
		return "reasonString", `needs version "5.0": MQTT 3.1.1 has none`
	case e.want(r).code == packet.Success:
		return "reasonString", "needs a code other than 0, of which it is the reason"
	}
	return "", ""
}

// joinCodes lists codes as a sentence does.
func joinCodes(codes []packet.ReasonCode) string {
	words := make([]string, 0, len(codes))
	for _, c := range codes {
		words = append(words, strconv.Itoa(int(c)))
	}
	return joinWords(words, "or")
}

// outcome is what a listener does with the device of a case and with its message.
type outcome struct {
	kind outcomeKind
	// code is that of the CONNACK, the PUBACK or the DISCONNECT; 0 without one.
	code packet.ReasonCode
}

type outcomeKind uint8

const (
	// refused is a CONNACK with another code than 0, and unanswered a connection that
	// closes in its place.
	refused outcomeKind = iota
	unanswered
	// letIn is a CONNACK with the code 0 for a device that publishes nothing.
	letIn
	// acknowledged is a PUBACK, and pinged a PINGRESP behind a message of QoS 0.
	acknowledged
	pinged
	// sentAway is a DISCONNECT in place of them, and dropped a connection that closes
	// without one.
	sentAway
	dropped
)

// want returns the outcome that e expects for the device r.
func (e *deviceExpect) want(r *deviceRequest) outcome {
	switch {
	case e.noConnack:
		return outcome{kind: unanswered}
	case e.connectCode != nil && *e.connectCode != packet.Success:
		return outcome{refused, *e.connectCode}
	case e.disconnectCode != nil:
		return outcome{sentAway, *e.disconnectCode}
	case e.closed:
		return outcome{kind: dropped}
	case r.qos == packet.AtMostOnce:
		return outcome{kind: pinged}
	case e.reasonCode != nil:
		return outcome{acknowledged, *e.reasonCode}
	default:
		return outcome{kind: acknowledged}
	}
}

// outcomeOf returns the outcome that the answer a is.
func outcomeOf(a mqttclient.Answer) outcome {
	switch {
	case a.Accepted && a.Packet == packet.TypeConnack:
		return outcome{kind: letIn}
	case a.Packet == packet.TypeConnack:
		return outcome{refused, a.Code}
	case a.Packet == packet.TypePuback:
		return outcome{acknowledged, a.Code}
	case a.Packet == packet.TypePingresp:
		return outcome{kind: pinged}
	case a.Packet == packet.TypeDisconnect:
		return outcome{sentAway, a.Code}
	case a.Accepted:
		return outcome{kind: dropped}
	default:
		return outcome{kind: unanswered}
	}
}

// signIn returns the outcome of the CONNECT alone that o is part of.
func (o outcome) signIn() outcome {
	if o.kind == refused || o.kind == unanswered {
		return o
	}
	return outcome{kind: letIn}
}

// member returns the member of expect that has the code of o for a device of version v,
// and "" for an outcome without a code.
func (o outcome) member(v packet.Version) string {
	switch {
	case o.kind == refused || o.kind == letIn:
		return "connectCode"
	case o.kind == acknowledged && v == packet.V5:
		return "reasonCode"
	case o.kind == sentAway:
		return "disconnectCode"
	default:
		return ""
	}
}

// text returns o as a failure of a device of version v names it.
func (o outcome) text(v packet.Version) string {
	if name := o.member(v); name != "" {
		return name + " " + strconv.Itoa(int(o.code))
	}
	switch o.kind {
	case acknowledged:
		return "a PUBACK"
	case pinged:
		return "a PINGRESP"
	case unanswered:
		return "a connection that closes without a CONNACK"
	default:
		return "a connection that closes without an answer to the message"
	}
}

// checkAnswer returns the failures of a: another outcome than the expected one, with the
// Reason String that came with it, or else another Reason String.
func (p *prepared) checkAnswer(a mqttclient.Answer) []string {
	got, want, v := outcomeOf(a), p.exp.device.want(&p.req.device), p.req.device.version
	reason := p.secrets.hide(a.Reason)
	if got != want {
		if got.signIn() == got {
			// What the case expects of the message is not what differs.
			want = want.signIn()
		}
		text := got.text(v)
		if a.Reason != "" {
			text += " with reasonString " + strconv.Quote(reason)
		}
		text += ", want "
		if got.member(v) != "" && got.member(v) == want.member(v) {
			return []string{text + strconv.Itoa(int(want.code))}
		}
		return []string{text + want.text(v)}
	}
	switch s := p.exp.device.reasonString; {
	case s == nil || *s == a.Reason:
		return nil
	case *s == "":
		return []string{fmt.Sprintf("reasonString is %q, want none", reason)}
	case a.Reason == "":
		return []string{fmt.Sprintf("reasonString missing, want %q", *s)}
	default:
		return []string{fmt.Sprintf("reasonString is %q, want %q", reason, *s)}
	}
}

// deviceSession is an mqtt case ready to run.
type deviceSession struct {
	// address is where the listener is, and tls the TLS configuration, nil for none.
	address string
	tls     *tls.Config
	// connect and publish are what the device sends. connect has no Client Identifier
	// where each run makes one up from rand, and publish is nil for a device that the case
	// does not expect to be let in.
	connect packet.Connect
	publish *packet.Publish
	rand    io.Reader
}

// prepareDevice reads the files of the mqtt case c and makes its packets. The server name
// of TLS is that of the target unless the case has sni.
func (t *target) prepareDevice(c *testCase) (*prepared, error) {
	p := &prepared{testCase: c, clock: t.clock, held: t.held}
	base := t.mqtt
	if c.tls != nil {
		base = t.mqtts
	}
	r := &c.req.device
	s := &deviceSession{address: mqttAddress(base), connect: packet.Connect{Version: r.version, ClientID: r.clientID}, rand: t.rand}
	if base.Scheme == schemeMQTTS {
		files := c.tls
		if files == nil {
			files = &tlsFiles{}
		}
		cfg, err := files.config(base.Hostname(), t.clock)
		if err != nil {
			return nil, err
		}
		cfg.NextProtos = []string{tlsconf.ProtoMQTT}
		s.tls = cfg
	}
	if r.username != nil {
		s.connect.HasUserName, s.connect.UserName = true, *r.username
	}
	if r.password != nil {
		v, err := p.content(r.password, "password")
		if err != nil {
			return nil, err
		}
		if len(v) > brokermsg.MaxMQTTText {
			return nil, errPassword
		}
		if r.password.file == nil {
			p.secrets = p.secrets.hiding(v, "{password}")
		}
		s.connect.HasPassword, s.connect.Password = true, v
	}
	headers, typ, err := p.messageFields(v1alpha1.UpstreamProtocolMQTT)
	if err != nil {
		return nil, err
	}
	body, err := p.payload()
	if err != nil {
		return nil, err
	}
	m := &packet.Publish{QoS: r.qos, Topic: c.req.topic, Payload: body}
	if typ != "" && r.version == packet.V5 {
		m.Properties.SetText(packet.ContentType, typ)
	}
	for _, h := range headers {
		m.Properties.AddUser(h.name, h.value)
	}
	if c.exp.device.want(r).signIn().kind == letIn {
		s.publish = m
	}
	p.device = s
	return p, nil
}

// exchangeMQTT runs an mqtt case: its device connects, publishes its message and hears what the
// listener says.
func (p *prepared) exchangeMQTT(ctx context.Context) []string {
	s := p.device
	connect := s.connect
	if connect.ClientID == "" {
		id, err := freshClientID(s.rand)
		if err != nil {
			return []string{"no clientId for the device: " + err.Error()}
		}
		connect.ClientID = id
	}
	conn, err := new(net.Dialer).DialContext(ctx, "tcp", s.address)
	if err != nil {
		return []string{p.noAnswer(ctx, mqttclient.Answer{}, err)}
	}
	if s.tls != nil {
		// Exchange makes the handshake as it sends the first packet.
		conn = tls.Client(conn, s.tls)
	}
	a, err := mqttclient.Exchange(ctx, p.clock, conn, &connect, s.publish)
	if err != nil {
		return []string{p.noAnswer(ctx, a, err)}
	}
	return p.checkAnswer(a)
}

// noAnswer is the failure of a run that ended with err, without the answer that a has
// not: the packet that the device waited for, if its time is up.
func (p *prepared) noAnswer(ctx context.Context, a mqttclient.Answer, err error) string {
	if !timedOut(ctx) {
		return "request failed: " + p.secrets.hide(err.Error())
	}
	waited := packet.TypeConnack
	switch {
	case !a.Accepted:
	case p.req.device.qos == packet.AtMostOnce:
		waited = packet.TypePingresp
	default:
		waited = packet.TypePuback
	}
	return "no " + waited.String() + " within " + bound()
}

// freshClientID returns a Client Identifier that no other device has: every server of MQTT
// takes one of at most 23 ASCII letters and digits.
func freshClientID(rand io.Reader) (string, error) {
	var b [8]byte
	if _, err := io.ReadFull(rand, b[:]); err != nil {
		return "", err
	}
	return "ruralz" + hex.EncodeToString(b[:]), nil
}

// The schemes of a target of mqtt cases.
const (
	schemeMQTT  = "mqtt"
	schemeMQTTS = "mqtts"
)

// isMQTT reports the URL of a target for mqtt cases: a scheme, a host and maybe a port.
func isMQTT(u *url.URL) bool {
	return (u.Scheme == schemeMQTT || u.Scheme == schemeMQTTS) && u.Hostname() != "" && u.User == nil &&
		u.Path == "" && u.RawQuery == "" && !u.ForceQuery && u.Fragment == ""
}

// mqttAddress returns the address of the target u, whose port is that of its scheme unless it has
// one.
func mqttAddress(u *url.URL) string {
	port := u.Port()
	if port == "" {
		port = map[string]string{schemeMQTT: "1883", schemeMQTTS: "8883"}[u.Scheme]
	}
	return net.JoinHostPort(u.Hostname(), port)
}
