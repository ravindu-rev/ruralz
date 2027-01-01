// Copyright 2027 Revington
// SPDX-License-Identifier: Apache-2.0

// Package ingress is what the parts of a Node agree on that turn the messages of
// brokers and devices into requests (docs/architecture/07-multi-protocol.md
// "Topic ingress" and "MQTT listeners"):
//
//   - A Consumer is the client that reads the topics of one event source. It
//     hands each message to Work, and confirms it to the broker once Work is done
//     with it. The consumers are in the packages kafka, nats and mqtt below
//     internal/gateway/messaging. Those of internal/gateway/testmessage have no
//     broker: they take the messages of ruralz test run.
//   - The engine of the event sources gives each consumer its Work. It tries a
//     message as often as it takes and decides what happens between the tries.
//   - The Runner is the request handler. It runs one attempt of a message as a
//     request on the Route that takes the topic, and says in an Ending how that
//     went. The MQTT listeners use it too, for the messages of devices.
//
// Every consumer passes the tests of ingresstest.Run, which hold it to the rules
// that this package states.
package ingress

import (
	"context"
	"log/slog"
	"strings"
	"time"

	"github.com/ravindu-rev/ruralz/internal/gateway/messaging"
	"github.com/ravindu-rev/ruralz/internal/httpfield"
	"github.com/ravindu-rev/ruralz/pkg/config/v1alpha1"
)

// Message is a message as a broker or a device sent it. Nobody changes it, or
// what it holds, at any time: a leg may still read the value when its attempt
// has ended.
type Message struct {
	// Topic is the topic of Kafka or MQTT, or the subject of NATS.
	Topic string
	// Key is the key of a Kafka record; nil is a record without one.
	Key []byte
	// Value is the content. Nil is a Kafka record without a value, which is not
	// the same as one of no bytes.
	Value []byte
	// Headers are the headers of Kafka or NATS or the user properties of MQTT,
	// names and values as they came. Those of Kafka and MQTT have their order,
	// and those of NATS the order of their names, since its library keeps none.
	// They are the first MaxHeaders that the message has.
	Headers []messaging.Header
	// ContentType is the property of that name of MQTT 5; empty for the others.
	ContentType string
	// Time is the time that Kafka or JetStream has for the message; zero for
	// MQTT.
	Time time.Time
	// Position is where the broker has the message: <topic>/<partition>/<offset>
	// of Kafka and <stream>/<sequence> of JetStream. It is empty for MQTT.
	Position string
}

// ID says which messages are the same one. It is the ID that the publisher gave
// in the header Nats-Msg-Id or ruralz-message-id, where HTTP can carry it, and
// else Position, so a message of MQTT may have none.
func (m *Message) ID() string {
	for _, name := range [...]string{"Nats-Msg-Id", "ruralz-message-id"} {
		for _, h := range m.Headers {
			if h.Value != "" && httpfield.IsToken(h.Name) && strings.EqualFold(h.Name, name) && httpfield.ValidValue(h.Value) {
				return h.Value
			}
		}
	}
	return m.Position
}

// LeaveTime is how long a consumer has to say goodbye to its broker: to confirm
// what is done and to leave the group (target).
const LeaveTime = 2 * time.Second

// MaxMessageBytes is the size of the largest message that a consumer of JetStream
// or MQTT reads (target). No server of NATS takes a larger one.
const MaxMessageBytes = 64 << 20

// MaxHeaders is how many headers of a message a consumer hands over (target): the
// first ones. A request takes 256, so Work takes a message with MaxHeaders or more for
// one over that limit, and nobody misses the rest.
const MaxHeaders = 4096

const (
	// LagPace is how often a consumer asks its broker how many messages wait, where
	// no other answer says so (target).
	LagPace = 10 * time.Second
	// LagAge is how old such a number may be (target). Nobody gets an older one.
	LagAge = 2 * LagPace
)

// Consumer reads the topics of one event source, in the group that the Nodes
// with that source share.
type Consumer interface {
	// Lag returns how many messages wait at the broker that no Node of the source is
	// done with: for Kafka those of the partitions that this Node has, and for
	// JetStream all of them. Nobody knows it where the broker has not said so for
	// LagAge, as one of MQTT never does, while the consumer has no connection or lacks
	// a topic, and once it closes. Lag asks no broker, and is safe for concurrent use
	// at any time.
	Lag() (messages int64, known bool)
	// Partitions returns the partitions of Kafka that this Node has, in the order of
	// their topics and numbers. The other protocols have none. It asks no broker
	// either, and is as safe as Lag.
	Partitions() []Partition
	// Close ends the consumer. It takes no further message, closes Stop of those
	// that Work has, and waits until Work has returned them all. Once ctx ends it
	// waits no longer, and ends the context of Work. Then it confirms what is
	// done, leaves the group, so that the others get the messages at once, and
	// closes its connections, all within LeaveTime.
	//
	// A consumer of MQTT first works off what its broker still has for it, since
	// some brokers give that to nobody else. It ends its subscriptions, and Work
	// gets every message that comes until the broker has no more. So there Stop
	// closes, and no further message comes to Work, only once ctx ends, once the
	// connection is lost, or once Work pauses at a message or gives one back.
	Close(ctx context.Context)
}

// Partition is a partition of Kafka that a Node has.
type Partition struct {
	Topic  string
	Number int32
	// Next is the offset of the first message that Work is not done with, from which
	// the group goes on, and End the one behind the last message that the broker has.
	// Each is -1 while nobody knows it.
	Next, End int64
	// Stopped is why the consumer cannot read on, as its state says it, Since when
	// that began, and Offset the one of the first message that it cannot get, -1
	// where nobody knows that. Stopped is nil while nothing is in the way. That Work
	// pauses at a message is no such reason.
	Stopped *messaging.Error
	Since   time.Time
	Offset  int64
}

// Open returns a consumer that connects in the background. It goes on trying for
// as long as it is open: at the pace messaging.Reconnect while the broker is
// away, and messaging.SignInAgain after any refusal. It fails only for settings
// that no broker could take.
type Open func(s Subscription) (Consumer, error)

// Subscription is what a consumer reads and what it does with the messages: the
// fields of an event source with their defaults. A field that the protocol has
// no use for is zero.
type Subscription struct {
	// Connection is how the consumer reaches the brokers of the source's
	// Upstream. OnState says Connected while the source takes messages, so once
	// it has joined the group or has subscribed, and it knows its position. Else
	// it says why not, a topic, stream or consumer that the Node cannot use
	// included.
	messaging.Connection

	// Source is the name of the event source, by which a consumer without a broker
	// gets its messages.
	Source string
	// Topics are the topics of Kafka, the subjects of NATS or the topic filters
	// of MQTT.
	Topics []string
	// Group is the consumer group, the durable consumer, or the name of the
	// shared subscription.
	Group string
	// Stream is the JetStream stream that holds the subjects.
	Stream string
	// Start is where a group without a position begins, for Kafka and JetStream.
	Start v1alpha1.EventStart
	// MaxInFlight is how many messages Work has at a time, for JetStream and
	// MQTT. Of Kafka it has one of each partition.
	MaxInFlight int
	// MaxFetchBytes bounds the records that a consumer of Kafka holds, the bytes
	// that a compressed batch becomes included.
	MaxFetchBytes int64
	// MaxValueBytes and MaxHeaderBytes are the largest value and the largest
	// header section that a request takes. They say how much a consumer asks a
	// broker for at a time. A larger message comes to Work all the same, one at a
	// time, since only Work can say what becomes of it.
	MaxValueBytes, MaxHeaderBytes int64

	// Work does what each message asks for.
	Work Work
	// Dropped says that the consumer read past a message with more than
	// MaxMessageBytes, so that nobody gets it. Only a broker of MQTT sends one.
	// Dropped returns at once.
	Dropped func(topic string, size int64)
	// Logger takes what a consumer has to say beside its state: where it goes on
	// after the broker has lost messages or removed them. Nil drops that.
	Logger *slog.Logger
}

// Work works on a message for as long as it takes, and reports whether it is
// done with it. The consumer then confirms the message to the broker. Else it
// gives the message back, so that it comes again, to this Node or to another.
//
// A message with MaxHeaders headers may have had more at the broker. It is over the
// limits of a request in any case.
//
// The consumer calls Work on a goroutine of its own for each message, for as
// many at a time as Subscription says, and for those of one partition of Kafka
// in their order. JetStream takes a message back at any time. So does MQTT, but
// only by the end of the connection: the consumer then closes Stop of the other
// messages and connects anew. For Kafka Work returns false only once
// Delivery.Stop is closed.
//
// ctx ends when the consumer cannot wait for Work any longer, which then returns
// at once.
type Work func(ctx context.Context, d *Delivery) (done bool)

// Delivery is a message that a consumer hands to Work.
type Delivery struct {
	*Message

	// Stop is closed when the consumer wants the message back: it closes, as
	// Consumer.Close says, the partition goes to another Node, or the broker may
	// have given the message to another Node already. Work then begins no further
	// attempt. One that is under way goes on to its end, and a message that it is
	// done with is still confirmed where that is possible.
	Stop <-chan struct{}

	// Pause says that the source stops at this message, or goes on. Work calls it
	// with true and later with false, or returns. Meanwhile the consumer takes no
	// other message, of Kafka none of the same partition; what it has handed to
	// Work already goes on.
	Pause func(paused bool)

	// Tell hears how far Work is with the message: after each attempt that another one
	// follows, each time that the message is held, and of its outcome. Work calls it
	// before it returns, and Tell returns at once. Take takes the dead letter that the
	// message becomes, as Letter.Take says. A consumer without a broker sets both, since it
	// has to say what became of its messages, and they are nil for every other one.
	Tell func(p Progress)
	Take func(t *Taken)
}

// Progress is how far Work is with a message.
type Progress struct {
	// Attempts is how many attempts the message has had.
	Attempts int
	// Last is how the last of them went. Of a message that is Held it says what for, and
	// that was no attempt.
	Last Ending
	// Held says that something that the message needs has no room or is away.
	Held bool
	// Outcome is what became of the message; zero while Work goes on with it.
	Outcome Outcome
	// Letter is how the dead letter of the message went, where that is what the message is
	// Held for or why the source is Paused at it; nil for any other one.
	Letter *LetterEnding
}

// Outcome is what becomes of a message of an event source in the end.
type Outcome uint8

// Outcomes.
const (
	// Done is a message whose attempt succeeded.
	Done Outcome = iota + 1
	// DeadLettered, Skipped and Paused are what onPoison does with one that cannot succeed.
	// At the last the source stands still, so Work goes on with the message, for as long as
	// the consumer lets it.
	DeadLettered
	Skipped
	Paused
)
