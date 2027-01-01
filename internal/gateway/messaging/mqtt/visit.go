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
	errNoAnswer = errors.New("the broker did not answer a subscription in time")
	errGaveBack = errors.New("the client gave a message back that it has to keep")
)

// place is how far the subscriptions of a connection are, which begin and end
// together.
type place int

const (
	// apart has none, and joined has them.
	apart place = iota
	joined
	// joining waits for the answers to the SUBSCRIBEs, and leaving for those to the
	// UNSUBSCRIBEs.
	joining
	leaving
)

// parcel is a message of QoS 1 that has no PUBACK yet.
type parcel struct {
	id uint16
	// m is the message until Work has it, and job what Work has of it then. back says
	// that Work has returned it, done that it is done with it, and lost that nobody
	// can confirm it any more.
	m                *packets.Publish
	job              *wire.Job[*parcel]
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
	// quiet is since when the broker could have answered, which it cannot while it
	// sends messages, of which the watch has read so many pieces.
	granted []string
	asked   map[uint16]string
	id      uint16
	quiet   time.Time
	pieces  uint64
	// denied says that this broker refuses a filter, and again when to ask it once
	// more; tries spreads that.
	denied bool
	again  time.Time
	tries  messaging.Tries

	// order has the messages of QoS 1 as they came. Work has or had the first ones,
	// of which there are begun, and may have as many as ready. It never gets one that
	// is too large.
	order        []*parcel
	begun, ready int
	// free is how many more messages Work can have. full says that no message of QoS
	// 0 has its turn now, so that the library may have stopped reading at one.
	free int
	full bool

	// unproved says that a PUBACK went out after the last ping. The answer to the
	// ping with the number proof says that the broker has all those before, and pings
	// counts them.
	unproved     bool
	pings, proof uint64

	paused, closing bool
}

// run reads until the connection ends or nothing is left to do.
func (v *visit) run(ctx context.Context) error {
	v.quiet = v.s.Clock.Now()
	for {
		if over, err := v.advance(); over || err != nil {
			return err
		}
		v.arm()
		loosely := v.desk.loosely
		if v.full {
			loosely = nil
		}
		select {
		case <-ctx.Done():
			return context.Cause(ctx)
		case <-v.line.wire.Done():
			return v.line.Why()
		case p := <-v.desk.in:
			if err := v.hear(p); err != nil {
				return err
			}
		case m := <-loosely:
			// A source that closes drops it: nothing could give it to another Node.
			v.c.Take(message(m.Packet()), nil)
		case <-v.desk.news:
		case <-v.c.Changed():
		case <-v.timer.C():
		case <-v.beat.C():
			if v.beat.Next() {
				v.pinged()
			}
		}
	}
}

// end leaves the broker. Nobody can confirm a message of this connection any more,
// and its broker may give those that have no PUBACK to another Node.
func (v *visit) end(ctx context.Context) {
	for _, p := range v.order[:v.begun] {
		if p.job != nil {
			p.lost = true
			p.job.Stop()
		}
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

// hear takes a packet of the broker.
func (v *visit) hear(p packets.Packet) error {
	v.quiet = v.s.Clock.Now()
	switch p := p.(type) {
	case *packets.Publish:
		return v.arrived(&parcel{id: p.PacketID, m: p})
	case *oversize:
		// The broker hears in its turn that nobody gets it.
		return v.arrived(&parcel{id: p.PacketID, back: true, done: true, code: packets.PubackQuotaExceeded})
	case *packets.Suback:
		filter, ok := v.answer(joining, p.PacketID)
		if !ok || len(p.Reasons) != 1 {
			return v.breach(packets.DisconnectProtocolError, "the broker sent a SUBACK that answers nothing")
		}
		v.subscribed(filter, p)
	case *packets.Unsuback:
		// A subscription that the broker did not end is replaced by the next
		// SUBSCRIBE, and what comes until then waits.
		if _, ok := v.answer(leaving, p.PacketID); !ok {
			return v.breach(packets.DisconnectProtocolError, "the broker sent an UNSUBACK that answers nothing")
		}
		if len(v.asked) == 0 {
			v.place, v.granted = apart, nil
		}
	}
	return nil
}

// arrived takes a message of QoS 1, which has a place until its PUBACK.
func (v *visit) arrived(p *parcel) error {
	if len(v.order) >= v.s.MaxInFlight {
		return v.breach(packets.DisconnectReceiveMaximumExceeded, "the broker sent more than %d messages without a PUBACK", v.s.MaxInFlight)
	}
	if p.id == 0 {
		return v.breach(packets.DisconnectProtocolError, "the broker sent a message of QoS 1 without a Packet ID")
	}
	v.order = append(v.order, p)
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
	if v.full || pieces != v.pieces {
		// The library may have read nothing since, or nothing but messages.
		v.pieces, v.quiet = pieces, v.now
	}
	work := v.c.Look()
	v.paused, v.closing, v.free = work.Paused, work.Closing, v.s.MaxInFlight-work.Working
	if err := v.returned(work.Returned); err != nil {
		return false, err
	}
	v.confirm()
	if v.closing && work.Working == 0 && v.proven() {
		return true, nil
	}
	if v.denied && len(v.order) == 0 && v.place != joining {
		// The next broker may not refuse, or this one on another connection.
		return false, v.refused
	}
	v.settle()
	if v.refused == nil && (v.place == joined || v.paused) {
		v.c.Up()
	}
	v.begin()
	v.full = !v.closing && (v.free <= 0 || v.begun < v.ready || v.held())
	if v.waits() && v.now.Sub(v.quiet) >= v.s.ConnectTimeout {
		return false, &messaging.Error{Kind: resilience.KindTimeout, Err: errNoAnswer}
	}
	return false, nil
}

// returned takes the messages that Work has returned, and returns a panic in one of
// them, which the message is not done with. Work gives a message back only when the
// client wants that.
func (v *visit) returned(jobs []*wire.Job[*parcel]) (err error) {
	for _, j := range jobs {
		if j.Err != nil {
			err = wire.Broken(j.Err)
		}
		p := j.Of
		if p == nil {
			continue // The broker wants to know nothing of it.
		}
		p.back, p.done = true, j.Done
		if !j.Done && !p.lost && !v.closing && err == nil {
			err = wire.Broken(errGaveBack)
		}
	}
	return err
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
	v.begun, v.ready = max(v.begun-n, 0), max(v.ready-n, 0)
	if len(out) > 0 {
		v.line.wire.Send(func() {}, out)
		v.unproved = true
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

// proven reports whether the broker has all PUBACKs, which it says with the answer
// to a later ping. It pings where none has gone out since.
func (v *visit) proven() bool {
	if v.unproved {
		v.line.wire.Send(func() {}, []byte{pingreq, 0})
		v.beat.Pinged()
		v.pinged()
	}
	return v.desk.pongs.Load() >= v.proof
}

// pinged says that a ping went out.
func (v *visit) pinged() {
	v.pings++
	if v.unproved {
		v.unproved, v.proof = false, v.pings
	}
}

// settle begins or ends the subscriptions, as the source runs or not. The next
// packets go out only once the broker has answered the last ones.
func (v *visit) settle() {
	wants := !v.paused && !v.closing && !v.now.Before(v.again)
	switch {
	case wants && v.place == apart:
		v.denied = false
		v.ask(joining, v.filters, subscribe)
	case !wants && v.place == joined:
		v.ask(leaving, v.granted, unsubscribe)
	}
}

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

// waits reports whether the broker has to answer within a time.
func (v *visit) waits() bool { return len(v.asked) > 0 && !v.closing && !v.full }

// held reports whether messages wait that come though the source is paused and has
// no subscription any more.
func (v *visit) held() bool { return v.paused && v.place == apart }

// begin gives messages to Work as far as it has room, in the order in which they
// came.
func (v *visit) begin() {
	if !v.held() {
		v.ready = len(v.order)
	}
	for ; v.begun < v.ready; v.begun++ {
		p := v.order[v.begun]
		if p.back {
			continue // It is too large.
		}
		if v.free <= 0 {
			return
		}
		if p.job = v.c.Take(message(p.m), p); p.job == nil {
			return // The source closes.
		}
		p.m = nil
		v.free--
	}
}

// arm sets the timer to what is due next.
func (v *visit) arm() {
	next := v.now.Add(forever)
	if v.waits() {
		next = v.quiet.Add(v.s.ConnectTimeout)
	}
	if v.again.After(v.now) && v.again.Before(next) && !v.paused && !v.closing {
		next = v.again
	}
	v.timer.ResetAt(next)
}
