// Copyright 2027 Revington
// SPDX-License-Identifier: Apache-2.0

package client

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"time"

	"github.com/ravindu-rev/ruralz/internal/clock"
	"github.com/ravindu-rev/ruralz/internal/goroutine"
	"github.com/ravindu-rev/ruralz/internal/mqtt/packet"
)

const (
	// maxAnswer is the most bytes of a packet that a device takes: 64 KiB (target). Its CONNECT
	// says so in MQTT 5.0.
	maxAnswer = 64 << 10
	// keepAlive is the keep alive that a device asks for, in seconds: 30 (target).
	keepAlive = 30
	// pingPace is how often a device says that it is there while it waits for its answer: each
	// second (target), the shortest keep alive that a listener can hold it to.
	pingPace = time.Second
	// leaveTime is how long a device that said goodbye waits for the server to close the
	// connection: 1 s (target).
	leaveTime = time.Second
	// messageID is the Packet Identifier of the message.
	messageID = 1
)

// Answer is what a server does with a device and its message.
type Answer struct {
	// Accepted says that a CONNACK let the device in.
	Accepted bool
	// Packet is the type of the packet that is the answer: TypeConnack for a device that the
	// server does not let in or that has no message, TypePuback for a message of QoS 1,
	// TypePingresp for one of QoS 0, which has no answer but was read before the PINGREQ behind
	// it, and TypeDisconnect where the server ends the connection in place of any of them. It is 0
	// for a connection that the server closes without a word.
	Packet packet.Type
	// Code is the reason code of the packet, or the return code of a CONNACK of 3.1.1. Reason is
	// its Reason String, empty for a packet without one.
	Code   packet.ReasonCode
	Reason string
}

// Exchange has a device connect to the server at the other end of conn with connect, publish
// the message once the server has let it in, and say goodbye once it has the answer to that.
// publish has QoS 0 or 1, and is nil for a device that only signs in. The message goes out whatever
// the CONNACK says of the size and of the QoS of one, so that its answer shows what the server does
// with a message above them. Exchange asks for a session of its own, and sets what connect says of
// that, of the keep alive and of the size of a packet, and the Packet Identifier of publish.
//
// The error says why there is no answer: the cause of ctx once that has ended, a packet that the
// server may not send, or a connection that failed. Exchange closes conn in any case.
func Exchange(ctx context.Context, clk clock.Clock, conn net.Conn, connect *packet.Connect, publish *packet.Publish) (Answer, error) {
	defer func() { _ = conn.Close() }()
	x := &exchange{
		clk: clk, conn: conn, accepted: make(chan struct{}), over: make(chan struct{}),
		in: packet.NewReader(conn, packet.Server, packet.Limits{Packet: maxAnswer, Head: maxAnswer}),
	}
	x.in.SetVersion(connect.Version)
	if err := x.encode(*connect, publish); err != nil {
		return Answer{}, err
	}
	writer, ctx := goroutine.NewGroup(ctx)
	defer writer.Stop()
	// Closing the connection as ctx ends stops what waits for the server.
	stop := context.AfterFunc(ctx, func() { _ = conn.Close() })
	defer stop()
	writer.Go(func() { x.write(ctx) })
	a, err := x.hear(ctx)
	close(x.over)
	if err == nil && a.Accepted && a.Packet != 0 && a.Packet != packet.TypeDisconnect {
		x.leave(writer.Done())
	}
	_ = conn.Close()
	writer.Wait()
	return a, err
}

// exchange is one connection of a device. Its packets go out on a goroutine of their own, since a
// server may answer a message before it has read all of it, and read no more then.
type exchange struct {
	clk  clock.Clock
	conn net.Conn
	in   *packet.Reader
	qos  packet.QoS
	// hello, message, ping and bye are the encoded packets. message is nil for a device without
	// one, and has a PINGREQ behind a message of QoS 0.
	hello, message, ping, bye []byte
	// accepted is closed once the server has let in a device with a message, and over once nothing
	// more is to be sent but the goodbye.
	accepted, over chan struct{}
}

// encode encodes what the device sends. Its error is a text that no packet can have.
func (x *exchange) encode(connect packet.Connect, publish *packet.Publish) error {
	v := connect.Version
	connect.CleanStart, connect.KeepAlive = true, keepAlive
	if v == packet.V5 {
		connect.Properties.SetNumber(packet.MaximumPacketSize, maxAnswer)
	}
	var err error
	if x.hello, err = connect.Append(nil, v); err != nil {
		return err
	}
	if x.ping, err = (&packet.Pingreq{}).Append(nil, v); err != nil {
		return err
	}
	if x.bye, err = (&packet.Disconnect{}).Append(nil, v); err != nil || publish == nil {
		return err
	}
	m := *publish
	if x.qos, m.ID = m.QoS, messageID; m.QoS == packet.AtMostOnce {
		m.ID = 0
	}
	if x.message, err = m.Append(nil, v); err == nil && m.QoS == packet.AtMostOnce {
		x.message = append(x.message, x.ping...)
	}
	return err
}

// send sends the encoded packets b. Why it fails is for hear to find out, which may have an answer
// yet.
func (x *exchange) send(b []byte) bool {
	_, err := x.conn.Write(b)
	return err == nil
}

// write sends the CONNECT, then the message once the device is let in, and then a PINGREQ each
// pingPace until the answer is there, so that no keep alive ends the connection meanwhile.
func (x *exchange) write(ctx context.Context) {
	if !x.send(x.hello) {
		return
	}
	select {
	case <-x.accepted:
	case <-x.over:
		return
	case <-ctx.Done():
		return
	}
	if !x.send(x.message) {
		return
	}
	t := x.clk.NewTimer(pingPace)
	defer t.Stop()
	for {
		select {
		case <-x.over:
			return
		case <-ctx.Done():
			return
		case <-t.C():
			if !x.send(x.ping) {
				return
			}
			t.Reset(pingPace)
		}
	}
}

// hear reads what the server sends until it has the answer.
func (x *exchange) hear(ctx context.Context) (Answer, error) {
	p, err := x.next(ctx)
	if p == nil {
		return Answer{}, err
	}
	// A server says nothing before its CONNACK (MQTT-3.2.0-1 of both versions).
	c, ok := p.(*packet.Connack)
	switch {
	case !ok:
		return Answer{}, unasked(p)
	case c.Code != packet.Success:
		return Answer{Packet: packet.TypeConnack, Code: c.Code, Reason: reasonOf(&c.Properties)}, nil
	}
	a := Answer{Accepted: true}
	if x.message == nil {
		a.Packet, a.Reason = packet.TypeConnack, reasonOf(&c.Properties)
		return a, nil
	}
	close(x.accepted)
	for {
		p, err := x.next(ctx)
		switch p := p.(type) {
		case nil:
			return a, err
		case *packet.Pingresp:
			if x.qos != packet.AtMostOnce {
				continue
			}
			a.Packet = packet.TypePingresp
			return a, nil
		case *packet.Ack:
			if p.Of != packet.TypePuback || p.ID != messageID || x.qos == packet.AtMostOnce {
				return a, unasked(p)
			}
			a.Packet, a.Code, a.Reason = packet.TypePuback, p.Code, reasonOf(&p.Properties)
			return a, nil
		case *packet.Disconnect:
			a.Packet, a.Code, a.Reason = packet.TypeDisconnect, p.Code, reasonOf(&p.Properties)
			return a, nil
		default:
			return a, unasked(p)
		}
	}
}

// next returns the next packet of the server, and nil without an error for a connection that the
// server has closed between two packets. What comes once ctx has ended is no answer any more.
func (x *exchange) next(ctx context.Context) (packet.Packet, error) {
	p, err := x.in.Next()
	if ctx.Err() != nil {
		return nil, context.Cause(ctx)
	}
	if err == nil {
		return p, nil
	}
	if _, ok := errors.AsType[*packet.Error](err); ok {
		return nil, fmt.Errorf("the server sent a packet that MQTT does not allow: %w", err)
	}
	if x.in.Begun() {
		return nil, fmt.Errorf("the connection ended within a packet: %w", err)
	}
	if errors.Is(err, io.EOF) || reset(err) {
		return nil, nil
	}
	return nil, err
}

// unasked is the error of a packet that answers nothing that the device sent.
func unasked(p packet.Packet) error {
	return fmt.Errorf("the server sent a packet that nothing asked for: %s", p.Type())
}

// reasonOf returns the Reason String of p, empty where it has none.
func reasonOf(p *packet.Properties) string {
	s, _ := p.Text(packet.ReasonString)
	return s
}

// leave says goodbye once written is closed, which write then has nothing more to send, and waits
// until the server has closed the connection, so that it can give the place of the device to the
// next one. It waits for that no longer than leaveTime.
func (x *exchange) leave(written <-chan struct{}) {
	t := x.clk.AfterFunc(leaveTime, func() { _ = x.conn.Close() })
	defer t.Stop()
	<-written
	if !x.send(x.bye) {
		return
	}
	for {
		if _, err := x.in.Next(); err != nil {
			return
		}
	}
}
