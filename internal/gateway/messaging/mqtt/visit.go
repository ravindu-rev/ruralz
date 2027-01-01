// Copyright 2027 Revington
// SPDX-License-Identifier: Apache-2.0

package mqtt

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"slices"
	"time"

	"github.com/eclipse/paho.golang/packets"

	"github.com/ravindu-rev/ruralz/internal/clock"
	"github.com/ravindu-rev/ruralz/internal/gateway/messaging"
	"github.com/ravindu-rev/ruralz/internal/gateway/messaging/wire"
	"github.com/ravindu-rev/ruralz/internal/gateway/upstream/resilience"
)

var (
	errNoAnswer = errors.New("the broker did not answer a subscription or a ping in time")
	errGaveBack = errors.New("a message goes back to the broker, which takes the end of its connection")
)

// place is how far the subscriptions of a connection are, which begin and end
// together.
type place int

const (
	// apart has none, and joined has them.
	apart place = iota
	joined
	// joining waits for the answers to the SUBSCRIBEs, and parting for those to the
	// UNSUBSCRIBEs.
	joining
	parting
)

// parcel is a message that Work has, or that has no PUBACK yet.
type parcel struct {
	// id is its Packet ID; zero for one of QoS 0, which has no PUBACK.
	id  uint16
	job *wire.Job[*parcel]
	// back says that Work has it no more, done that nobody has to get it again, and
	// lost that nobody can confirm it any more.
	back, done, lost bool
	// code is the reason code of its PUBACK.
	code byte
}

// visit reads over one connection. All of it belongs to the goroutine of the
// session.
type visit struct {
	*reader
	c     *wire.Consumer[*parcel]
	line  *line
	desk  *desk
	beat  *wire.Beat
	timer clock.Timer
	now   time.Time

	place place
	// granted are the filters that the broker has taken, and asked has the one of each
	// packet that it has not answered, by the Packet ID, of which id is the last one.
	granted []string
	asked   map[uint16]string
	id      uint16
	// denied says that this broker refuses a filter, and again when to ask it once
	// more; tries spreads that.
	denied bool
	again  time.Time
	tries  messaging.Tries

	// call is a message that waits for its turn, and behind it all that the broker
	// sent later; nil while the client reads on. coming is the one that had its turn and
	// has not come whole yet.
	call   *call
	coming *parcel
	// order has the messages of QoS 1 as they came, until their PUBACK goes out.
	order []*parcel

	// pings counts the pings. The answer to the one with the number acked shows that
	// the broker has every PUBACK, and the answer to the one with the number came that
	// it has sent all that it had, once there is no subscription any more. Either is
	// later than the last ping after a PUBACK, and after a message.
	pings, acked, came uint64
	// The client waits for the answer to the ping with the number proof. quiet is
	// since when the broker could have answered that or a subscription, which it cannot
	// while it sends messages, of which the watch has read so many pieces.
	proof  uint64
	quiet  time.Time
	pieces uint64

	paused, leaving, closing bool
	// returns says that Work gave a message back. The connection ends for that, and no
	// other message that goes back with it comes to Work.
	returns bool
}

// run reads until the connection ends or nothing is left to do.
func (v *visit) run(ctx context.Context) error {
	v.quiet = v.s.Clock.Now()
	v.c.Drains(true)
	for {
		over, err := v.advance()
		if over {
			v.c.Drains(false) // Only the farewell is left, for which Close has a time.
		}
		if over || err != nil {
			return err
		}
		v.arm()
		select {
		case <-ctx.Done():
			return context.Cause(ctx)
		case <-v.line.wire.Done():
			return v.line.Why()
		case c := <-v.desk.calls:
			if err := v.called(c); err != nil {
				return err
			}
		case m := <-v.desk.arrivals:
			if err := v.arrived(m); err != nil {
				return err
			}
		case p := <-v.desk.in:
			if err := v.hear(p); err != nil {
				return err
			}
		case <-v.desk.news:
		case <-v.c.Changed():
		case <-v.timer.C():
		case <-v.beat.C():
			if v.beat.Next() {
				v.pings++
			}
		}
	}
}

// end leaves the broker. Nobody can confirm a message of this connection any more,
// and its broker may give those that have no PUBACK to another Node.
func (v *visit) end(ctx context.Context) {
	for _, p := range v.order {
		if p.lost = true; p.job != nil {
			p.job.Stop()
		}
	}
	if v.large != nil && v.large.job == nil {
		v.large = nil // It never came whole.
	}
	v.timer.Stop()
	v.beat.Stop()
	v.line.close(ctx)
}

// breach returns why the connection ends that broke the protocol, and lets the
// client say so as it leaves.
func (v *visit) breach(code byte, format string, args ...any) error {
	v.line.parting = code
	return wire.Broken(fmt.Errorf(format, args...))
}

// called takes a message that begins to come.
func (v *visit) called(c call) error {
	v.quiet = v.s.Clock.Now()
	v.call = &c
	if c.qos == 0 || v.shut() {
		return nil
	}
	return v.counts()
}

// counts returns an error when the broker sends one more message of QoS 1 than it
// may.
func (v *visit) counts() error {
	if len(v.order) < v.s.MaxInFlight {
		return nil
	}
	return v.breach(packets.DisconnectReceiveMaximumExceeded, "the broker sent more than %d messages without a PUBACK", v.s.MaxInFlight)
}

// hear takes an answer of the broker.
func (v *visit) hear(p packets.Packet) error {
	v.quiet = v.s.Clock.Now()
	switch p := p.(type) {
	case *packets.Suback:
		filter, ok := v.answer(joining, p.PacketID)
		if !ok || len(p.Reasons) != 1 {
			return v.breach(packets.DisconnectProtocolError, "the broker sent a SUBACK that answers nothing")
		}
		v.subscribed(filter, p)
	case *packets.Unsuback:
		// A subscription that the broker did not end is replaced by the next
		// SUBSCRIBE, and what comes until then waits.
		if _, ok := v.answer(parting, p.PacketID); !ok {
			return v.breach(packets.DisconnectProtocolError, "the broker sent an UNSUBACK that answers nothing")
		}
		if len(v.asked) == 0 {
			v.place, v.granted, v.came = apart, nil, v.pings+1
		}
	}
	return nil
}

// arrived gives a message to Work, which has room for it.
//
// Since its turn Work may have given another message back, and then it does not get this
// one either: the message goes back with the connection, which waits for nothing but
// what Work has. One of QoS 0 goes to Work all the same. Nobody else gets it, and the
// connection does not wait for it.
func (v *visit) arrived(m *arrival) error {
	v.quiet, v.came = v.s.Clock.Now(), v.pings+1
	if m.oversize > 0 {
		return v.passed(m)
	}
	p := v.coming
	v.coming = nil
	switch {
	case m.qos > 0 && m.id == 0:
		return v.breach(packets.DisconnectProtocolError, "the broker sent a message of QoS 1 without a Packet ID")
	case m.aliased:
		return v.breach(packets.DisconnectTopicAliasInvalid, "the broker sent a message with a Topic Alias, of which the client takes none")
	case m.Topic == "":
		return v.breach(packets.DisconnectProtocolError, "the broker sent a message without a topic")
	}
	if p.id = m.id; p.id > 0 {
		v.order = append(v.order, p)
	}
	if p.id == 0 || !v.returns {
		// It is nil when the source closes, and Work gets nothing more.
		p.job = v.c.Take(&m.Message, p)
	}
	if p.job == nil {
		v.gone(p)
	}
	return nil
}

// gone is when Work has p no more, or does not get it. Where it is larger than a request
// may be, the next one of those can come.
func (v *visit) gone(p *parcel) {
	p.back = true
	if v.large == p {
		v.large = nil
	}
}

// passed takes a message that the client has read past. The broker hears in its turn
// that nobody gets it.
func (v *visit) passed(m *arrival) error {
	if m.qos > 0 {
		if err := v.counts(); err != nil {
			return err
		}
		if m.id == 0 {
			return v.breach(packets.DisconnectProtocolError, "the broker sent a message of QoS 1 without a Packet ID")
		}
		v.order = append(v.order, &parcel{id: m.id, back: true, done: true, code: packets.PubackQuotaExceeded})
	}
	if v.s.Dropped != nil {
		v.s.Dropped(m.Topic, m.oversize)
	}
	return nil
}

// answer returns the filter of the packet with id, which the broker answers while
// the subscriptions are in place.
func (v *visit) answer(while place, id uint16) (filter string, ok bool) {
	filter, ok = v.asked[id]
	ok = ok && v.place == while
	if ok {
		delete(v.asked, id)
	}
	return filter, ok
}

// subscribed takes the answer to the SUBSCRIBE of filter. The source runs with all
// of its topics or not at all.
func (v *visit) subscribed(filter string, p *packets.Suback) {
	text := ""
	if p.Properties != nil {
		text = p.Properties.ReasonString
	}
	if why := ungranted(p.Reasons[0], filter, text); why != nil {
		v.deny(why)
	}
	if p.Reasons[0] < firstError {
		v.granted = append(v.granted, filter)
	}
	switch {
	case len(v.asked) > 0:
	case len(v.granted) == 0:
		v.place = apart
	default:
		v.place = joined
		if !v.denied {
			v.refused = nil
		}
	}
}

// deny says why the source cannot run with this broker for now.
func (v *visit) deny(why *messaging.Error) {
	if !v.denied {
		v.denied = true
		v.refused = why
		v.again = v.s.Clock.Now().Add(v.tries.Next(wire.Again(why), 0, wire.Draw(v.s.Rand)))
		v.c.Down(why)
	}
}

// advance does what is due. It reports whether the visit is over, or returns why it
// has to end.
func (v *visit) advance() (over bool, err error) {
	pieces := v.line.watch.pieces.Load() // What comes after this look counts for the next one.
	v.now = v.s.Clock.Now()
	if v.call != nil || pieces != v.pieces {
		// The client has read nothing since, or nothing but messages.
		v.pieces, v.quiet = pieces, v.now
	}
	work := v.c.Look()
	v.paused, v.leaving, v.closing = work.Paused, work.Leaving, work.Closing
	if err := v.returned(work.Returned); err != nil {
		return false, err
	}
	v.confirm()
	if over, err := v.through(work.Working); over || err != nil {
		return over, err
	}
	v.settle()
	if v.refused == nil && (v.place == joined || v.paused) {
		v.c.Up()
	}
	v.turn(work.Working)
	if v.waits() && v.now.Sub(v.quiet) >= v.s.ConnectTimeout {
		return false, &messaging.Error{Kind: resilience.KindTimeout, Err: errNoAnswer}
	}
	return false, nil
}

// shut reports whether no message of this connection comes to Work any more.
func (v *visit) shut() bool { return v.closing || v.returns }

// returned takes the messages that Work has returned, and returns a panic in one of
// them, which the message is not done with.
func (v *visit) returned(jobs []*wire.Job[*parcel]) (err error) {
	for _, j := range jobs {
		p := j.Of
		p.done = j.Done
		v.gone(p)
		if j.Err != nil {
			err = wire.Broken(j.Err)
		}
		// The broker wants to know nothing of a message of QoS 0.
		if p.id > 0 && !p.done && !p.lost {
			v.giveBack()
		}
	}
	return err
}

// giveBack is when Work gives a message back, or more of them: the broker takes them
// with the end of the connection alone, and with them the others that it has no
// PUBACK of.
func (v *visit) giveBack() {
	if v.shut() {
		return // Work has been told to.
	}
	v.returns = true
	v.c.Drains(false)
	for _, p := range v.order {
		if p.job != nil {
			p.job.Stop()
		}
	}
}

// confirm sends the PUBACKs of the messages that Work is done with, in the order in
// which these came: none goes out before that of an older message which Work has
// still. One that goes back has none.
func (v *visit) confirm() {
	n := 0
	var out []byte
	for ; n < len(v.order) && v.order[n].back; n++ {
		if p := v.order[n]; p.done {
			out = append(out, puback(p.id, p.code)...)
		}
	}
	v.order = slices.Delete(v.order, 0, n)
	if len(out) > 0 {
		v.line.wire.Send(func() {}, out)
		v.acked = v.pings + 1
	}
}

// puback returns the PUBACK of the message with id.
func puback(id uint16, code byte) []byte {
	p := []byte{packets.PUBACK << 4, 2, 0, 0}
	binary.BigEndian.PutUint16(p[2:], id)
	if code != packets.PubackSuccess {
		p[1] = 3
		p = append(p, code)
	}
	return p
}

// through reports whether the source closes and nothing is left to do, and returns
// why the connection ends of one that goes on, once nothing is left to do on it: Work
// gave a message back, or the broker refuses a filter, and the next one may not.
//
// What a broker has for a client that leaves it may give to nobody else. So the
// client ends its subscriptions, and works off what comes until the broker shows that
// it has no more.
func (v *visit) through(working int) (over bool, err error) {
	switch {
	case v.closing:
		return working == 0 && v.proven(v.acked), nil
	case v.returns:
		if len(v.order) == 0 && v.proven(v.acked) {
			err = wire.Broken(errGaveBack)
		}
		return false, err
	case v.place != apart || v.call != nil || v.coming != nil || len(v.order) > 0:
		return false, nil
	case v.leaving:
		return working == 0 && v.proven(max(v.acked, v.came)), nil
	case v.denied && v.proven(max(v.acked, v.came)):
		return false, v.refused
	}
	return false, nil
}

// proven reports whether the broker has answered the ping with the number n, or a
// later one. The ping goes out where it has not yet.
func (v *visit) proven(n uint64) bool {
	if v.pings < n {
		v.line.wire.Send(func() {}, []byte{pingreq, 0})
		v.beat.Pinged()
		v.pings++
	}
	if v.proof < n {
		v.proof, v.quiet = n, v.now
	}
	return v.desk.pongs.Load() >= n
}

// settle begins or ends the subscriptions, as the source runs or not. The next
// packets go out only once the broker has answered the last ones.
func (v *visit) settle() {
	wants := v.runs() && !v.now.Before(v.again)
	switch {
	case wants && v.place == apart:
		v.denied = false
		v.ask(joining, v.filters, subscribe)
	case !wants && v.place == joined:
		v.ask(parting, v.granted, unsubscribe)
	}
}

// runs reports whether the source takes messages on this connection, unless the
// broker refuses them.
func (v *visit) runs() bool { return !v.paused && !v.leaving && !v.returns }

// subscribe returns the SUBSCRIBE of filter. A source gets no message that was there
// before it, not even after a pause; MQTT has none of those for a shared
// subscription in any case.
func subscribe(id uint16, filter string) io.WriterTo {
	options := packets.SubOptions{Topic: filter, QoS: 1, RetainHandling: packets.RetainDoNotSend}
	return &packets.Subscribe{PacketID: id, Properties: &packets.Properties{}, Subscriptions: []packets.SubOptions{options}}
}

// unsubscribe returns the UNSUBSCRIBE of filter, which is shorter.
func unsubscribe(id uint16, filter string) io.WriterTo {
	return &packets.Unsubscribe{PacketID: id, Properties: &packets.Properties{}, Topics: []string{filter}}
}

// ask sends the broker a packet for each of filters, since some brokers take few of
// them in one, and goes on to next meanwhile.
func (v *visit) ask(next place, filters []string, about func(id uint16, filter string) io.WriterTo) {
	var out [][]byte
	v.asked = make(map[uint16]string, len(filters))
	for _, filter := range filters {
		if v.id++; v.id == 0 {
			v.id = 1
		}
		v.asked[v.id] = filter
		out = append(out, take(about(v.id, filter))...)
	}
	v.place, v.quiet = next, v.now
	v.line.wire.Send(func() {}, out...)
}

// turn says what becomes of the message that waits for its turn. Work gets it once
// it has room for it, and has no other one that is larger than a request may be. One
// that comes though the source is paused and has no subscription any more waits for
// the end of the pause.
func (v *visit) turn(working int) {
	switch {
	case v.call == nil:
		return
	case v.shut():
		v.desk.turns <- false
	case working >= v.s.MaxInFlight, v.call.large && v.large != nil, v.paused && v.place == apart:
		return
	default:
		v.coming = &parcel{}
		if v.call.large {
			v.large = v.coming
		}
		v.desk.turns <- true
	}
	v.call = nil
}

// waits reports whether the broker has to answer within a time. It cannot while the
// client reads nothing.
func (v *visit) waits() bool {
	return !v.closing && v.call == nil && (len(v.asked) > 0 || v.desk.pongs.Load() < v.proof)
}

// arm sets the timer to what is due next.
func (v *visit) arm() {
	next := v.now.Add(forever)
	if v.waits() {
		next = v.quiet.Add(v.s.ConnectTimeout)
	}
	if v.runs() && v.again.After(v.now) && v.again.Before(next) {
		next = v.again
	}
	v.timer.ResetAt(next)
}
