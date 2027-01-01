// Copyright 2027 Revington
// SPDX-License-Identifier: Apache-2.0

package mqtt_test

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"reflect"
	"slices"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/ravindu-rev/ruralz/internal/clock"
	"github.com/ravindu-rev/ruralz/internal/clock/clocktest"
	"github.com/ravindu-rev/ruralz/internal/gateway/mqtt"
	"github.com/ravindu-rev/ruralz/internal/gateway/mqtt/packet"
	"github.com/ravindu-rev/ruralz/internal/goroutine"
)

// Short names for what nearly every test has.
const (
	v5   = packet.V5
	v311 = packet.V311
)

// both is the two versions, for what holds in either.
func both() []packet.Version { return []packet.Version{v5, v311} }

// rig is a server with a fake clock, and all that it told its caller. It lives in a bubble of
// testing/synctest: when that stands still, so does everything that the server does.
type rig struct {
	t   *testing.T
	clk *clocktest.Fake
	srv *mqtt.Server
	lim mqtt.Limits
	// serve serves a connection on a goroutine of its own, and cancel ends the context of all.
	serve  func(net.Conn)
	cancel context.CancelFunc
	// answer, check and publish are what the Handler and the Sessions do beside taking notes.
	answer  func(context.Context, *mqtt.Connect) mqtt.Answer
	check   func() packet.ReasonCode
	publish func(context.Context, *mqtt.Message) mqtt.Result
	// unread is how much a device is sent that it does not read.
	unread int
	// conn is the connection that the Handler was asked about last, and line the server's end of the one
	// that was dialed last.
	conn *mqtt.Conn
	line *faulty
	// gone gets an element for each connection that was served to its end, for a test without a bubble.
	// It is nil in one.
	gone chan struct{}

	mu sync.Mutex
	// notes is what the Handler, the Sessions and the hooks were told, in that order. broken is the hook
	// that panics the next time, "" for none.
	notes  []string
	broken string
	// fault is the panic that the hook for it heard of last.
	fault *goroutine.Fault
	// room is how much memory there is, held what of it is granted and most the most that was.
	// asked is every Reserve.
	room, held, most int64
	asked            []int64
	// servers is the server's end of every connection, served how many were served to their end, and
	// opened and ended how many of them the hooks told of.
	servers               []*end
	served, opened, ended int
	sessions              []*session
}

// start is the time at which every test begins.
func start() time.Time { return time.Date(2027, 1, 1, 0, 0, 0, 0, time.UTC) }

// newRig returns a server that accepts every device.
func newRig(t *testing.T) *rig {
	t.Helper()
	r := &rig{
		t: t, clk: clocktest.New(start()), room: 1 << 40, unread: 1 << 20,
		lim: mqtt.Limits{ReceiveMaximum: 4, MaxKeepAlive: 30 * time.Minute, MaxPayloadBytes: 1 << 20, MaxHeaderBytes: 4 << 10},
	}
	r.srv = r.server(r.clk, nil)
	ctx, cancel := context.WithCancel(t.Context())
	var serving sync.WaitGroup
	r.cancel = cancel
	r.serve = func(conn net.Conn) {
		srv, lim := r.srv, r.lim
		serving.Go(func() {
			srv.Serve(ctx, conn, lim)
			r.mu.Lock()
			r.served++
			r.mu.Unlock()
			if r.gone != nil {
				r.gone <- struct{}{}
			}
		})
	}
	t.Cleanup(func() {
		cancel()
		serving.Wait()
		r.finish()
	})
	return r
}

// finish checks what holds for every test: nothing is left of a connection once it was served.
func (r *rig) finish() {
	r.t.Helper()
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.held != 0 {
		r.t.Errorf("%d bytes of memory were not given back", r.held)
	}
	for i, s := range r.servers {
		if s.closes == 0 {
			r.t.Errorf("connection %d was not closed", i)
		}
	}
	for _, s := range r.sessions {
		if s.ends != 1 {
			r.t.Errorf("the session of %q was told %d times of its end", s.id, s.ends)
		}
	}
	if r.ended != r.served {
		r.t.Errorf("the hooks told how %d connections ended, of %d", r.ended, r.served)
	}
	if r.opened != 0 {
		r.t.Errorf("the hooks told of %d connections that opened and never closed", r.opened)
	}
}

// server returns a server whose Handler, Sessions and hooks take notes.
func (r *rig) server(clk clock.Clock, shared *mqtt.Sessions) *mqtt.Server {
	return mqtt.New(mqtt.Config{Clock: clk, Handler: r, Sessions: shared, Hooks: mqtt.Hooks{
		Opened: func(v packet.Version) { r.hook("Opened", "opened "+v.String(), 1, 0) },
		Closed: func(v packet.Version, e mqtt.End) { r.hook("Closed", "closed "+v.String()+": "+said(e), -1, 1) },
		Failed: func(v packet.Version, e mqtt.End) { r.hook("Failed", "failed "+v.String()+": "+said(e), 0, 1) },
		Message: func(v packet.Version, o mqtt.Outcome, c packet.ReasonCode) {
			r.hook("Message", fmt.Sprintf("message %s: %s, %s", v, o, c), 0, 0)
		},
		Subscribe: func(v packet.Version, c packet.ReasonCode) {
			r.hook("Subscribe", fmt.Sprintf("subscribe %s: %s", v, c), 0, 0)
		},
		Panicked: func(value any, stack []byte) {
			if !strings.Contains(string(stack), "goroutine") {
				r.t.Errorf("the stack of a panic is %q", stack)
			}
			r.mu.Lock()
			r.fault = &goroutine.Fault{Value: value, Stack: stack}
			r.mu.Unlock()
			r.hook("Panicked", fmt.Sprintf("panicked: %v", value), 0, 0)
		},
	}})
}

// hook takes the note of the hook name, counts how many connections it says opened and ended, and
// panics if it is broken.
func (r *rig) hook(name, note string, opened, ended int) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.opened += opened
	r.ended += ended
	r.notes = append(r.notes, note)
	if r.broken == name {
		r.broken = ""
		panic("in " + name)
	}
}

// end counts a connection whose end a hook of the test was told of.
func (r *rig) end() {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.ended++
}

// said returns an end as the notes have it.
func said(e mqtt.End) string { return e.Cause.String() + ", " + e.Code.String() }

// note notes s.
func (r *rig) note(s string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.notes = append(r.notes, s)
}

// Connect implements mqtt.Handler. The Key of a device is its Client Identifier.
func (r *rig) Connect(ctx context.Context, c *mqtt.Connect) mqtt.Answer {
	r.note("connect " + c.ClientID)
	r.mu.Lock()
	r.conn = c.Conn
	r.mu.Unlock()
	a := mqtt.Answer{Key: c.ClientID, Will: true}
	if r.answer != nil {
		if a = r.answer(ctx, c); a.Code != packet.Success {
			return a
		}
	}
	s := &session{r: r, id: c.ClientID}
	r.mu.Lock()
	defer r.mu.Unlock()
	r.sessions = append(r.sessions, s)
	a.Session = s
	return a
}

// session is the Session of one connection.
type session struct {
	r  *rig
	id string
	// running counts the messages that run, and ends the calls of End, both under the mutex of r.
	running, ends int
}

// Check implements mqtt.Session.
func (s *session) Check() packet.ReasonCode {
	if s.r.check != nil {
		return s.r.check()
	}
	return packet.Success
}

// Reserve implements mqtt.Session.
func (s *session) Reserve(n int64) (release func(), ok bool) {
	r := s.r
	r.mu.Lock()
	defer r.mu.Unlock()
	r.asked = append(r.asked, n)
	if r.held+n > r.room {
		return nil, false
	}
	r.held += n
	r.most = max(r.most, r.held)
	released := false
	return func() {
		r.mu.Lock()
		defer r.mu.Unlock()
		if released {
			r.t.Errorf("%d bytes were given back twice", n)
		}
		released = true
		r.held -= n
	}, true
}

// Publish implements mqtt.Session.
func (s *session) Publish(ctx context.Context, m *mqtt.Message) mqtt.Result {
	r, what := s.r, ": "
	if m.Will {
		what = ", will: "
	}
	r.mu.Lock()
	r.notes = append(r.notes, s.id+what+m.Topic+" "+string(m.Payload))
	if s.ends > 0 {
		r.t.Errorf("%q got a message behind its end", s.id)
	}
	s.running++
	r.mu.Unlock()
	defer func() {
		r.mu.Lock()
		defer r.mu.Unlock()
		s.running--
	}()
	if r.publish != nil {
		return r.publish(ctx, m)
	}
	return mqtt.Result{}
}

// End implements mqtt.Session.
func (s *session) End(e mqtt.End) {
	s.r.mu.Lock()
	defer s.r.mu.Unlock()
	s.ends++
	s.r.notes = append(s.r.notes, s.id+" ends: "+said(e))
	if s.running != 0 {
		s.r.t.Errorf("%q was told of its end while %d messages ran", s.id, s.running)
	}
}

// said checks that the notes since the last call are want.
func (r *rig) said(want ...string) {
	r.t.Helper()
	if got := r.noted(); !slices.Equal(got, want) {
		r.t.Errorf("the server told its caller\n\t%s\nwant\n\t%s", strings.Join(got, "\n\t"), strings.Join(want, "\n\t"))
	}
}

// saidToo checks that the notes since the last call are want in any order, for what happens side by
// side.
func (r *rig) saidToo(want ...string) {
	r.t.Helper()
	got := slices.Sorted(slices.Values(r.noted()))
	if slices.Sort(want); !slices.Equal(got, want) {
		r.t.Errorf("the server told its caller, in some order,\n\t%s\nwant\n\t%s", strings.Join(got, "\n\t"), strings.Join(want, "\n\t"))
	}
}

// noted returns the notes since the last call, once nothing moves any more.
func (r *rig) noted() []string {
	synctest.Wait()
	return r.taken()
}

// taken returns the notes since the last call, as far as the server is.
func (r *rig) taken() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	notes := r.notes
	r.notes = nil
	return notes
}

// pass has the time d pass, and waits for what the server does over it.
func (r *rig) pass(d time.Duration) {
	synctest.Wait()
	r.clk.Advance(d)
	synctest.Wait()
}

// shutdown shuts the server down with code while the test goes on. done waits for it, for what
// Shutdown returned.
func (r *rig) shutdown(ctx context.Context) (done func() error) {
	result := make(chan error, 1)
	go func() { result <- r.srv.Shutdown(ctx, packet.ServerShuttingDown) }()
	synctest.Wait()
	return func() error { return <-result }
}

// slow has the messages to the topics run until end is called for them, or until their context ends,
// which is a failure. Any other message does what it did before.
func (r *rig) slow(topics ...string) (end func(topic string, res mqtt.Result)) {
	others := r.publish
	waits := make(map[string]chan mqtt.Result)
	for _, topic := range topics {
		waits[topic] = make(chan mqtt.Result, 1)
	}
	r.publish = func(ctx context.Context, m *mqtt.Message) mqtt.Result {
		wait, ok := waits[m.Topic]
		switch {
		case ok:
		case others != nil:
			return others(ctx, m)
		default:
			return mqtt.Result{}
		}
		select {
		case res := <-wait:
			return res
		case <-ctx.Done():
			return mqtt.Result{Code: packet.UnspecifiedError}
		}
	}
	return func(topic string, res mqtt.Result) { waits[topic] <- res }
}

// device is the other end of a connection.
type device struct {
	r    *rig
	t    *testing.T
	v    packet.Version
	conn *end
	// got is what the server sent and nobody looked at.
	got string
}

// dial opens a network connection to the server.
func (r *rig) dial(v packet.Version) *device {
	server, conn := wire(1<<22, r.unread)
	r.mu.Lock()
	r.servers = append(r.servers, server)
	r.mu.Unlock()
	r.line = &faulty{end: server}
	r.serve(r.line)
	return &device{r: r, t: r.t, v: v, conn: conn}
}

// connect returns the CONNECT of a device whose Client Identifier is "d", as the functions change
// it.
func connect(v packet.Version, with ...func(*packet.Connect)) *packet.Connect {
	c := &packet.Connect{Version: v, CleanStart: true, ClientID: "d", KeepAlive: 60}
	for _, f := range with {
		f(c)
	}
	return c
}

// named has the Client Identifier be id.
func named(id string) func(*packet.Connect) { return func(c *packet.Connect) { c.ClientID = id } }

// open returns a device that is connected. Nothing of that is left in the notes.
func (r *rig) open(v packet.Version, with ...func(*packet.Connect)) *device {
	r.t.Helper()
	d := r.dial(v)
	d.send(connect(v, with...))
	if ack, ok := d.next().(*packet.Connack); !ok || ack.Code != packet.Success {
		r.t.Fatalf("the CONNECT got %s", show(ack))
	}
	r.noted()
	return d
}

// send sends packets.
func (d *device) send(ps ...packet.Packet) {
	d.t.Helper()
	var b []byte
	for _, p := range ps {
		var err error
		if b, err = p.Append(b, d.v); err != nil {
			d.t.Fatal(err)
		}
	}
	d.raw(string(b))
}

// raw sends bytes.
func (d *device) raw(s string) {
	d.t.Helper()
	if _, err := d.conn.Write([]byte(s)); err != nil {
		d.t.Fatalf("the server takes no more: %v", err)
	}
}

// next returns the next packet that the server sent once nothing moves any more, nil for none.
func (d *device) next() packet.Packet {
	d.t.Helper()
	synctest.Wait()
	s, _ := d.conn.take()
	d.got += s
	if d.got == "" {
		return nil
	}
	n := length(d.got)
	if n > len(d.got) {
		d.t.Fatalf("the server sent %q, a part of a packet", d.got)
	}
	in := packet.NewReader(strings.NewReader(d.got[:n]), packet.Server, packet.Limits{Packet: packet.MaxSize, Head: packet.MaxSize})
	in.SetVersion(d.v)
	p, err := in.Next()
	if err != nil {
		d.t.Fatalf("the server sent %q: %v", d.got[:n], err)
	}
	d.got = d.got[n:]
	return p
}

// length returns how many bytes the first packet of s has.
func length(s string) int {
	rest, shift := 0, 0
	for i := 1; i < len(s); i++ {
		rest |= int(s[i]&0x7f) << shift
		shift += 7
		if s[i]&0x80 == 0 {
			return i + 1 + rest
		}
	}
	return len(s) + 1
}

// want checks that the server sent exactly the packets since the last look.
func (d *device) want(ps ...packet.Packet) {
	d.t.Helper()
	for i := 0; ; i++ {
		got := d.next()
		switch {
		case got == nil && i >= len(ps):
			return
		case got == nil:
			d.t.Errorf("the server did not send %s", show(ps[i]))
			return
		case i >= len(ps):
			d.t.Errorf("the server sent %s too", show(got))
		case !reflect.DeepEqual(got, ps[i]):
			d.t.Errorf("the server sent %s, want %s", show(got), show(ps[i]))
		}
	}
}

// left checks that the server sent the packets, and closed the connection behind them. The device
// does so too.
func (d *device) left(ps ...packet.Packet) {
	d.t.Helper()
	d.want(ps...)
	if _, err := d.conn.take(); !errors.Is(err, io.EOF) {
		d.t.Errorf("the connection goes on, or ended with %v", err)
	}
	_ = d.conn.Close()
	synctest.Wait()
}

// dropped checks that the server closed the connection without a word, which loses what was on its
// way.
func (d *device) dropped() {
	d.t.Helper()
	synctest.Wait()
	if s, err := d.conn.take(); d.got+s != "" || err == nil {
		d.t.Errorf("the connection ended with %q and %v", d.got+s, err)
	}
	_ = d.conn.Close()
	synctest.Wait()
}

// stays checks that the connection goes on: a PINGREQ has its answer.
func (d *device) stays() {
	d.t.Helper()
	d.send(&packet.Pingreq{})
	d.want(&packet.Pingresp{})
}

// show returns a packet for a message.
func show(p packet.Packet) string {
	if p == nil || reflect.ValueOf(p).IsNil() {
		return "nothing"
	}
	return fmt.Sprintf("%s %+v", p.Type(), reflect.ValueOf(p).Elem().Interface())
}

// properties returns the properties that the functions set.
func properties(set ...func(*packet.Properties)) packet.Properties {
	var p packet.Properties
	for _, f := range set {
		f(&p)
	}
	return p
}

// number sets a property that is a number, and text one that is a text.
func number(id packet.PropertyID, n uint32) func(*packet.Properties) {
	return func(p *packet.Properties) { p.SetNumber(id, n) }
}

func text(id packet.PropertyID, s string) func(*packet.Properties) {
	return func(p *packet.Properties) { p.SetText(id, s) }
}

// because returns a Reason String, or none for "".
func because(reason string) packet.Properties {
	if reason == "" {
		return packet.Properties{}
	}
	return properties(text(packet.ReasonString, reason))
}

// message returns a PUBLISH, with QoS 0 if id is 0 and with QoS 1 otherwise.
func message(id uint16, topic, payload string) *packet.Publish {
	p := &packet.Publish{Topic: topic, ID: id, Payload: []byte(payload)}
	if id != 0 {
		p.QoS = packet.AtLeastOnce
	}
	return p
}

// puback, connack and disconnect return what the server sends, with a reason for the device or "".
func puback(id uint16, c packet.ReasonCode, reason string) *packet.Ack {
	return &packet.Ack{Of: packet.TypePuback, ID: id, Code: c, Properties: because(reason)}
}

func connack(c packet.ReasonCode, reason string) *packet.Connack {
	return &packet.Connack{Code: c, Properties: because(reason)}
}

func disconnect(c packet.ReasonCode, reason string) *packet.Disconnect {
	return &packet.Disconnect{Code: c, Properties: because(reason)}
}

// bubble runs f with a rig in a bubble of its own, as the subtest name.
func bubble(t *testing.T, name string, f func(t *testing.T, r *rig)) {
	t.Helper()
	t.Run(name, func(t *testing.T) { alone(t, f) })
}

// alone runs f with a rig in a bubble of its own.
func alone(t *testing.T, f func(t *testing.T, r *rig)) {
	t.Helper()
	synctest.Test(t, func(t *testing.T) { f(t, newRig(t)) })
}

// each runs f for each version, as a subtest.
func each(t *testing.T, f func(t *testing.T, r *rig, v packet.Version)) {
	t.Helper()
	for _, v := range both() {
		bubble(t, v.String(), func(t *testing.T, r *rig) { f(t, r, v) })
	}
}
