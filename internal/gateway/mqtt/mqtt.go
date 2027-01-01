// Copyright 2027 Revington
// SPDX-License-Identifier: Apache-2.0

package mqtt

import (
	"context"
	"crypto/tls"
	"net/netip"
	"time"

	"github.com/ravindu-rev/ruralz/internal/clock"
	"github.com/ravindu-rev/ruralz/internal/gateway/mqtt/packet"
)

// Handler decides which devices may connect.
type Handler interface {
	// Connect is asked about each CONNECT that is as the protocol has it, before anything is
	// answered. The device waits meanwhile and nothing more of it is read, so the Handler sees to
	// its own time limit. ctx ends when the connection has to go.
	Connect(ctx context.Context, c *Connect) Answer
}

// Connect is what a device says when it connects, and where it comes from. What is a credential
// stays out of every log.
type Connect struct {
	Version packet.Version
	// ClientID is the Client Identifier of the device. Assigned says that it sent none and the
	// server made this one, which MQTT 5.0 tells it.
	ClientID string
	Assigned bool
	// CleanStart says that the device wants no earlier session. It gets none either way.
	CleanStart bool
	// UserName and Password are there where HasUserName and HasPassword are set.
	HasUserName, HasPassword bool
	UserName, Password       string
	// KeepAlive is the keep alive in effect: the one that the device asked for, or the most that
	// it may have.
	KeepAlive time.Duration
	// Will is the Will Message, nil without one. It is never retained.
	Will *packet.Will
	// Properties are those of the CONNECT of MQTT 5.0, its User Properties among them.
	Properties packet.Properties
	// Peer is the address of the device, from the PROXY protocol where the listener has it. TLS is
	// the state of its TLS session, nil without one.
	Peer netip.AddrPort
	TLS  *tls.ConnectionState
	// Conn is the connection, for whoever has to end this one alone.
	Conn *Conn
}

// Answer is what a Handler says to a CONNECT.
type Answer struct {
	// Session takes the messages of the device. nil refuses the connection.
	Session Session
	// Key is the name under which the device is known, such as its Consumer and its Client
	// Identifier together. A connection ends the earlier one of the same Key. One without a Key
	// ends none.
	Key string
	// Will says that Session takes the Will Message too, as the last message of a device that is
	// gone without a word. Without it the Will Message is dropped, and no hook tells of that.
	Will bool
	// Until is when what signed the device in expires, zero where it does not. The connection ends
	// then, as by Conn.Drain with MaximumConnectTime. No message begins to run from that time on,
	// not even one that came before it, nor does the Will Message.
	Until time.Time
	// Code says why the connection is refused, in the terms of MQTT 5.0. One that no CONNACK has
	// becomes UnspecifiedError. MQTT 3.1.1 gets the nearest of its return codes, and no answer at
	// all where there is none.
	Code packet.ReasonCode
	// Reason is a text for the device, for the Reason String of MQTT 5.0.
	Reason string
}

// Session takes what one connection brings. Every connection that a Handler accepts has one of its
// own, or shares one whose methods stand that.
//
// What signed the device in can stop to hold while the connection is open. The Session knows whether
// it does, and the connection asks it through Check and keeps to the answer. So Publish may take the
// device for the one that connected, and does not look again.
type Session interface {
	// Check returns whether the device may go on by what signed it in: Success, or a failure, such
	// as NotAuthorized for a credential that was revoked. Where it panics, the connection ends as
	// Faulted. The connection asks
	//
	//   - with every packet but a DISCONNECT, before anything is done with it,
	//   - every second while a message waits, for its turn or for the rest of its payload,
	//   - once the whole message is there, right before Publish takes it, and
	//   - right before Publish takes the Will Message.
	//
	// A failure ends the connection with that reason code. The message that it was asked for never
	// runs: its memory and its place are free at once, and Hooks.Message tells of it as of any other
	// that was not taken. Messages that run already go on to their end. The time of Answer.Until
	// counts at the same places, and the Session does not have to look at it.
	//
	// It is called from several goroutines, and does not wait for anything.
	Check() packet.ReasonCode
	// Reserve asks for n bytes of memory, for a part of a message that is about to be read.
	// release gives them back, once, from any goroutine. ok is false where there is no room. It
	// does not wait for some.
	Reserve(n int64) (release func(), ok bool)
	// Publish takes a message, and returns what came of it. m may not be used after that, and the
	// memory that Reserve granted for what it holds is given back. Nobody changes what it holds, so
	// somebody who still reads the payload then may go on.
	// Up to the receive maximum of calls run at once, for messages that came one after the other.
	// It returns soon when ctx ends. A device that leaves does not end ctx. The Will Message comes
	// alone, behind all others.
	Publish(ctx context.Context, m *Message) Result
	// End tells how the connection ended. It is called once, behind every other call.
	End(e End)
}

// Message is a message that a device published.
type Message struct {
	Topic   string
	Payload []byte
	// QoS is AtMostOnce or AtLeastOnce. Dup says that the device may have sent the message before.
	QoS packet.QoS
	Dup bool
	// Properties are those of MQTT 5.0.
	Properties packet.Properties
	// Will says that this is the Will Message: the device sent it when it connected, and is gone
	// without a normal DISCONNECT. None comes where the Node itself ended the connection.
	Will bool
}

// Result is what came of a message.
type Result struct {
	// Code is the reason code of the PUBACK: Success, or why the message failed. One that no PUBACK
	// has becomes UnspecifiedError. With QoS 0 the device does not hear of it.
	//
	// MQTT 3.1.1 has no PUBACK for a failure. One that would come again each time, which is
	// NotAuthorized, TopicNameInvalid, PayloadFormatInvalid and ImplementationSpecificError, gets
	// the PUBACK of a success there, so that the device goes on without the message. Any other ends
	// the connection, so that the device sends the message again (MQTT-3.3.5-2 and MQTT-4.8.0-2 of
	// 3.1.1).
	Code packet.ReasonCode
	// Reason is a text for the device, for the Reason String of MQTT 5.0.
	Reason string
}

// Outcome is what became of a message, for whoever counts them.
type Outcome uint8

const (
	// Accepted is a message that the Session took.
	Accepted Outcome = iota + 1
	// Refused is one that failed and that the device knows of: it was told so, or its connection
	// ended before the PUBACK, so that it sends the message again.
	Refused
	// Dropped is one that failed without the device learning of it: one with QoS 0, a Will Message,
	// or one that MQTT 3.1.1 has no refusal for and that would fail each time.
	Dropped
)

// String returns the outcome as one word.
func (o Outcome) String() string {
	switch o {
	case Accepted:
		return "accepted"
	case Refused:
		return "refused"
	case Dropped:
		return "dropped"
	default:
		return "unknown"
	}
}

// Cause says what ended a connection.
type Cause uint8

const (
	// Disconnected is a DISCONNECT of the device.
	Disconnected Cause = iota + 1
	// Lost is the end of the network connection without one.
	Lost
	// Violated is a packet that the device may not send: one that the protocol does not allow, or
	// that asks for what the server does not have.
	Violated
	// KeepAlive is a device that was silent for one and a half times its keep alive.
	KeepAlive
	// Stalled is a packet that did not come in the time for it, the CONNECT among them.
	Stalled
	// Unread is a device that did not take what was sent to it.
	Unread
	// Denied is a server that does not go on with the device: it refused the CONNECT, Session.Check
	// failed, a message has to come again that MQTT 3.1.1 has no other answer for, or the device
	// does not take an answer of that size.
	Denied
	// TakenOver is another connection of the same Key.
	TakenOver
	// Shutdown is a call of Server.Drain, Server.Shutdown or Conn.Drain, or the time of Answer.Until.
	Shutdown
	// Canceled is the end of the context that Serve has.
	Canceled
	// Faulted is a panic that Hooks.Panicked told of: in the Handler, in Session.Check, in a hook, or in
	// what the server itself does for the connection.
	Faulted
)

// left reports whether the device is gone: it or its network ended the connection, or it has a new
// one. Every other end is one by the Node.
func (c Cause) left() bool {
	switch c {
	case Disconnected, Lost, KeepAlive, Stalled, Unread, TakenOver:
		return true
	default:
		return false
	}
}

// String returns the cause as one word or two.
func (c Cause) String() string {
	switch c {
	case Disconnected:
		return "disconnected"
	case Lost:
		return "lost"
	case Violated:
		return "violated"
	case KeepAlive:
		return "keep alive"
	case Stalled:
		return "stalled"
	case Unread:
		return "unread"
	case Denied:
		return "denied"
	case TakenOver:
		return "taken over"
	case Shutdown:
		return "shutdown"
	case Canceled:
		return "canceled"
	case Faulted:
		return "faulted"
	default:
		return "unknown"
	}
}

// End is how a connection ended.
type End struct {
	Cause Cause
	// Code is the reason code of the DISCONNECT or the CONNACK with which it ended, or of the one
	// that MQTT 3.1.1 does not have. It is UnspecifiedError where nobody could say anything.
	Code packet.ReasonCode
	// Err is the error behind it, nil where there is none. It has nothing of what the device sent.
	Err error
}

// Limits bound one connection. What is outside of what the protocol can say counts as the nearest
// value that it can.
type Limits struct {
	// ReceiveMaximum is the most messages of a device that run at once, and the most with QoS 1
	// that wait for their PUBACK.
	ReceiveMaximum int
	// MaxKeepAlive is the longest keep alive that a device may have, in whole seconds.
	MaxKeepAlive time.Duration
	// MaxPayloadBytes is the size of the largest payload of a PUBLISH.
	MaxPayloadBytes int64
	// MaxHeaderBytes is the size of the largest packet without that payload: of a CONNECT, for
	// example, or of all that a PUBLISH has before its payload. A device is told both together as
	// the Maximum Packet Size.
	MaxHeaderBytes int
}

// Hooks are told what happens on the connections, for whoever counts it. Each may be nil. They are
// called from many goroutines and hold up the connection, so they do not wait for anything.
//
// Each call of Serve is told of by Failed, or by Opened and then Closed.
type Hooks struct {
	// Opened tells of a connection whose device was told that it is open.
	Opened func(v packet.Version)
	// Closed tells how such a connection ended.
	Closed func(v packet.Version, e End)
	// Failed tells how a connection ended that was never open. v is the version that an answer to
	// the device has, 0 where the device did not say one that is known.
	Failed func(v packet.Version, e End)
	// Message tells what became of a message, once for each, those with QoS 0 included. c is the
	// reason code of its PUBACK, or the one that it would have had.
	//
	// A message that was not taken, since the connection was about to end or what signed the device
	// in did not hold any more, is Refused with QoS 1 and Dropped with QoS 0. So is a Will Message
	// Dropped that does not run for that reason, or since the Node ended the connection. c is the
	// reason code of that end for all of them.
	//
	// It does not tell of a PUBLISH over which the connection ends as Violated, of one that was on
	// its way when the connection was lost or that stopped halfway, or of a Will Message that the
	// device took back.
	Message func(v packet.Version, o Outcome, c packet.ReasonCode)
	// Subscribe tells of a SUBSCRIBE, all of which are refused, with the code of its first filter.
	Subscribe func(v packet.Version, c packet.ReasonCode)
	// Panicked tells of a panic, with the stack of its place: in the Handler, in a Session, in another hook,
	// or in what the server itself does. It goes no further than the connection, which gives back all that it
	// holds. Where Session.Publish panicked the message fails with UnspecifiedError, and where
	// Session.Reserve did there is no room for it. Anywhere else the connection ends as Faulted, unless
	// it was about to end already.
	Panicked func(value any, stack []byte)
}

// Config is what a Server needs.
type Config struct {
	// Clock is the Node clock, by which every time limit runs.
	Clock   clock.Clock
	Handler Handler
	// Sessions finds the earlier connection of a Key, among all Servers that share it. nil is one
	// for this Server alone.
	Sessions *Sessions
	Hooks    Hooks
}
