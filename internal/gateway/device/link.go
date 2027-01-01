// Copyright 2027 Revington
// SPDX-License-Identifier: Apache-2.0

package device

import (
	"context"
	"encoding/binary"
	"runtime/debug"
	"slices"
	"sync/atomic"

	"github.com/ravindu-rev/ruralz/internal/filter"
	"github.com/ravindu-rev/ruralz/internal/gateway/body"
	"github.com/ravindu-rev/ruralz/internal/gateway/ingress"
	"github.com/ravindu-rev/ruralz/internal/gateway/messaging"
	"github.com/ravindu-rev/ruralz/internal/gateway/mqtt"
	"github.com/ravindu-rev/ruralz/internal/gateway/mqtt/packet"
	"github.com/ravindu-rev/ruralz/internal/gateway/snapshot"
	"github.com/ravindu-rev/ruralz/internal/gateway/stream"
	"github.com/ravindu-rev/ruralz/internal/telemetry/emit"
	"github.com/ravindu-rev/ruralz/pkg/config/v1alpha1"
)

// A message holds a list of its User Properties, which takes headerBytes for each beside their text. One of
// up to fewHeaders is not counted in the buffer budget, as the header section of an HTTP request is not,
// which has no more field lines than that. A packet has room for many more, and then the list counts.
const (
	headerBytes = 32
	fewHeaders  = 256
)

// link is the connection of one device. It has a Server of the protocol for itself, whose hooks so know
// which connection they are told of.
type link struct {
	s   *Server
	rec Conn
	srv *mqtt.Server
	m   *emit.DeviceMetrics
	// done is closed once nothing of the connection is left.
	done chan struct{}

	// What the sign-in found, which Connect writes before it sets signed. Run looks at no connection
	// before that.
	signed atomic.Bool
	conn   *mqtt.Conn
	who    Verdict
	// scheme is request.scheme of the messages.
	scheme string
	// fits is holdsBy, for every message.
	fits func(*snapshot.Snapshot) bool
	// entry is the place of the connection among the streams of the Node.
	entry stream.Entry
	// leaving is the reason code with which the connection is to end once its messages have, 0 for none.
	leaving atomic.Uint32
	// withdrawn is set where the credential is none any more, as after a rotation, and not a revoked one:
	// the device hears the same of both, and the metrics tell them apart.
	withdrawn atomic.Bool
}

var (
	_ mqtt.Handler  = (*link)(nil)
	_ mqtt.Session  = (*link)(nil)
	_ stream.Member = (*link)(nil)
)

// newLink returns the connection that rec describes.
func newLink(s *Server, rec Conn) *link {
	l := &link{s: s, rec: rec, m: &rec.Metrics().Devices, done: make(chan struct{})}
	l.fits = l.holdsBy
	l.srv = mqtt.New(mqtt.Config{Clock: s.o.Clock, Handler: l, Sessions: s.sessions, Hooks: mqtt.Hooks{
		Opened: l.opened, Closed: l.closed, Failed: l.failed, Message: l.ran, Panicked: l.panicked,
	}})
	return l
}

// Connect implements mqtt.Handler: the Policy of the listener decides, and the device goes by what it found
// from then on.
func (l *link) Connect(ctx context.Context, c *mqtt.Connect) mqtt.Answer {
	if l.s.draining() {
		return mqtt.Answer{Code: packet.ServerUnavailable, Reason: codeDrain}
	}
	v := l.s.o.Gate.SignIn(ctx, &Applicant{Conn: l.rec, TLS: c.TLS, UserName: c.UserName, Password: c.Password})
	switch {
	case v.Device == nil:
		return mqtt.Answer{Code: refusal(v.Status), Reason: v.Code}
	case l.s.draining():
		return mqtt.Answer{Code: packet.ServerUnavailable, Reason: codeDrain}
	}
	l.conn, l.who, l.scheme = c.Conn, v, string(v1alpha1.ListenerProtocolMQTT)
	if c.TLS != nil {
		l.scheme = string(v1alpha1.ListenerProtocolMQTTS)
	}
	l.signed.Store(true)
	l.s.o.Streams.Enter(&l.entry, nil, l, false)
	// Another snapshot may have become current since the Policy ran, and Run passed this connection by.
	l.look()
	return mqtt.Answer{Session: l, Key: key(v.Device.Identity, c.ClientID), Will: true, Until: v.Grant.Until}
}

// key returns the name under which the Node knows the connection of a device: its Consumer, or the
// principal of its credential where there is none, together with its Client Identifier. No two pairs have one
// name. It is empty for a device whose credential names nobody: another one with the same Client Identifier
// can be any device then, and neither ends the connection of the other.
func key(id *filter.Identity, client string) string {
	kind, name := byte('c'), ""
	switch {
	case id.Consumer != nil:
		name = id.Consumer.Name
	case id.Principal != "":
		kind, name = 'p', id.Principal
	default:
		return ""
	}
	b := make([]byte, 0, 1+binary.MaxVarintLen64+len(name)+len(client))
	b = binary.AppendUvarint(append(b, kind), uint64(len(name)))
	return string(append(append(b, name...), client...))
}

// holds says that a sign-in holds. Any other answer of judge is why it does not, as the reason of
// ruralz_mqtt_disconnects_total.
const holds = -1

// judge returns whether the sign-in of the device holds by the snapshot s (package documentation). It waits
// for nothing, and s may have retired.
func (l *link) judge(s *snapshot.Snapshot) int {
	if s == nil {
		return holds
	}
	name := l.rec.Listener()
	i := slices.IndexFunc(s.Listeners, func(at *snapshot.Listener) bool { return at.Name == name })
	if i < 0 || s.Listeners[i].MQTT == nil || s.Listeners[i].MQTT.Digest != l.rec.MQTT().Digest {
		return emit.DisconnectSuperseded
	}
	switch s.Listeners[i].MQTT.Keeper.Keeps(&l.who.Grant, l.s.o.Clock.Now()) {
	case filter.Kept:
	case filter.Revoked:
		return emit.DisconnectRevoked
	case filter.Expired:
		return emit.DisconnectExpired
	case filter.Rebound:
		return emit.DisconnectSuperseded
	default:
		return emit.DisconnectWithdrawn
	}
	if c := l.who.Device.Identity.Consumer; c != nil && s.ConsumerDigests[c.Name] != l.who.Consumer {
		return emit.DisconnectSuperseded
	}
	return holds
}

// says returns the reason code that the device hears where its sign-in does not hold for why, which judge
// returned.
func (l *link) says(why int) packet.ReasonCode {
	switch why {
	case emit.DisconnectWithdrawn:
		l.withdrawn.Store(true)
		return packet.NotAuthorized
	case emit.DisconnectRevoked:
		return packet.NotAuthorized
	case emit.DisconnectExpired:
		return packet.MaximumConnectTime
	default:
		return packet.AdministrativeAction
	}
}

// look ends the connection of a device whose sign-in does not hold by the current snapshot.
func (l *link) look() {
	if l.signed.Load() {
		l.holdsBy(l.s.o.Snapshots.Active())
	}
}

// revised is look for Run, which has the connections of others to look at too: a fault over one device ends
// its connection alone, once the messages at work have their answers
// (docs/architecture/03-data-plane.md "Goroutines").
func (l *link) revised(ctx context.Context) {
	defer func() {
		if v := recover(); v != nil {
			l.fault(ctx, v, debug.Stack())
			l.drain(packet.UnspecifiedError)
		}
	}()
	l.look()
}

// drain has the connection take no more messages, and end with code once those at work have their answers.
func (l *link) drain(code packet.ReasonCode) {
	l.leaving.CompareAndSwap(0, uint32(code))
	l.conn.Drain(code)
}

// holdsBy reports whether the sign-in holds by s, and drains the connection where it does not.
func (l *link) holdsBy(s *snapshot.Snapshot) bool {
	why := l.judge(s)
	if why != holds {
		l.drain(l.says(why))
	}
	return why == holds
}

// Check implements mqtt.Session: the device may go on while its sign-in holds by the current snapshot. A
// credential that is none any more ends the connection at once. After any other change, and at the end of its
// time, the device did nothing wrong, so the messages at work have their answers first.
func (l *link) Check() packet.ReasonCode {
	why := l.judge(l.s.o.Snapshots.Active())
	if why == holds {
		return packet.Success
	}
	code := l.says(why)
	if code == packet.NotAuthorized {
		return code
	}
	l.drain(code)
	return packet.Success
}

// Reserve implements mqtt.Session.
func (l *link) Reserve(n int64) (release func(), ok bool) {
	a := new(body.Account)
	a.Bind(l.s.o.Budget, body.Gate, l.rec.Stripe())
	if a.Reserve(n) != nil {
		return nil, false
	}
	return a.ReleaseAll, true
}

// Publish implements mqtt.Session: the message runs as a request on its Route.
func (l *link) Publish(ctx context.Context, m *mqtt.Message) mqtt.Result {
	headers := 0
	for range m.Properties.User() {
		headers++
	}
	if headers > fewHeaders {
		release, ok := l.Reserve(int64(headers) * headerBytes)
		if !ok {
			return mqtt.Result{Code: packet.QuotaExceeded, Reason: codeNoMemory}
		}
		defer release()
	}
	e := l.s.o.Runner.Run(ctx, &ingress.Arrival{
		Message: message(m, headers), Listener: l.rec.Listener(), Scheme: l.scheme, Device: l.who.Device, Fits: l.fits,
	})
	return answer(&e)
}

// message returns m, which has so many User Properties, as a message of any broker. What MQTT 5 says beside
// those and the Content Type is for a broker that keeps messages and has others to give them to: how long
// it may keep this one, and where the answer of a reader goes.
func message(m *mqtt.Message, headers int) *ingress.Message {
	out := &ingress.Message{Topic: m.Topic, Value: m.Payload}
	if out.Value == nil {
		// Nil is a Kafka record without a value.
		out.Value = []byte{}
	}
	out.ContentType, _ = m.Properties.Text(packet.ContentType)
	if headers > 0 {
		out.Headers = make([]messaging.Header, 0, headers)
		for name, value := range m.Properties.User() {
			out.Headers = append(out.Headers, messaging.Header{Name: name, Value: value})
		}
	}
	return out
}

// End implements mqtt.Session. The hooks and Serve see to the end.
func (*link) End(mqtt.End) {}

// GoAway implements stream.Member: the Node drains.
func (l *link) GoAway(stream.Reason) { l.drain(packet.ServerShuttingDown) }

// shutdown is GoAway for a connection whose device need not be signed in.
func (l *link) shutdown() {
	l.leaving.CompareAndSwap(0, uint32(packet.ServerShuttingDown))
	l.srv.Drain(packet.ServerShuttingDown)
}
