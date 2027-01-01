// Copyright 2027 Revington
// SPDX-License-Identifier: Apache-2.0

// Package messaging is what the Upstream layer and the clients of message
// brokers agree on: a message, how its publish ends, and what a client gets to
// connect and sign in (docs/architecture/07-multi-protocol.md "Kafka, NATS
// JetStream and MQTT"). The clients are the packages kafka, nats and mqtt below
// it, the only ones that import the library of a broker.
//
// The Upstream layer decides what to publish, whether to try again and what the
// client of the Node gets for an answer. A client of a broker sends one message
// at a time as it is told and says how that ended: in a Receipt, or in an Error
// with the error kind and, for a refusal, the reason.
//
// Every client passes the tests of messagingtest.Run, which hold it to the
// rules that this package states.
package messaging

import (
	"context"
	"crypto/tls"
	"math/rand/v2"
	"net"
	"time"

	"github.com/ravindu-rev/ruralz/internal/clock"
	"github.com/ravindu-rev/ruralz/internal/goroutine"
	"github.com/ravindu-rev/ruralz/internal/secret"
	"github.com/ravindu-rev/ruralz/pkg/config/v1alpha1"
)

// Message is one message for a broker. Who publishes it has checked that its
// texts fit the protocol (internal/brokermsg) and that its value is not too
// large for the Upstream. Nobody changes it, or what it holds, before the
// client has released it.
type Message struct {
	// Topic is the topic of Kafka or MQTT, or the subject of NATS.
	Topic string
	// Key is the key of a Kafka record; nil is a record without one.
	Key []byte
	// Value is the content. Nil is a value of no bytes, and not the null of
	// Kafka, for which Null asks.
	Value []byte
	// Null makes a Kafka record that has no value, such as one that deletes its
	// key from a compacted topic. Value is empty then, and the others send a
	// message of no bytes.
	Null bool
	// Headers go out in this order: record headers of Kafka, message headers of
	// NATS and user properties of MQTT, where content-type becomes the property
	// of that name.
	Headers []Header
	// ID says which messages are the same one. The client sends it as the
	// header Nats-Msg-Id of NATS, or as ruralz-message-id.
	ID string
}

// Header is one header of a message.
type Header struct{ Name, Value string }

// HeaderBytes returns what a list of n headers takes in the buffer budget beside
// their text: 32 bytes for each (target). One of up to 256 takes nothing there, as
// the header section of an HTTP request does not, which has no more field lines
// than that.
func HeaderBytes(n int) int64 {
	if n <= 256 {
		return 0
	}
	return int64(n) * 32
}

// Receipt is where the broker put a message, as far as it says so.
type Receipt struct {
	// Stored says that Partition and Offset are those of a Kafka record. No
	// other broker tells them, and nobody does with acks none.
	Stored    bool
	Partition int32
	Offset    int64
}

// Publisher is the client of one broker Upstream that publishes. Its methods
// are safe for concurrent use.
type Publisher interface {
	// Publish sends m and returns once the broker has confirmed it as
	// Producer.Acks asks for, which for acks none is once it is sent. Without a
	// connection it waits for one up to Connection.ConnectTimeout. It queues
	// nothing for later: a message that it could not send is not sent.
	//
	// The error is an *Error, or the cause of ctx when ctx ended first, and then
	// the broker may have the message all the same. For a message that has not gone
	// out, and that will not, it is that cause as Unsent returns it.
	//
	// Publish calls release exactly once, whatever happens, when the client
	// reads m no longer. That may be after it has returned, and on another
	// goroutine: a record that Kafka's client may have written cannot be taken
	// back. release does not block.
	Publish(ctx context.Context, m *Message, release func()) (Receipt, error)

	// Close takes no further message, waits until those under way have ended,
	// and closes the connections. Once ctx ends it waits no longer: what is still
	// under way fails, and everything is released before Close returns. A message
	// that comes after it fails with ErrClosed.
	Close(ctx context.Context)
}

// Open returns a client that connects in the background. It waits for no broker
// and fails only for settings that no broker could take.
type Open func(p Producer) (Publisher, error)

// Producer is what a client publishes with: its connection and the fields of
// the Upstream that hold for all of its messages. A field that the protocol has
// no use for is at its default.
type Producer struct {
	Connection

	// Acks is when a message is confirmed.
	Acks v1alpha1.MessagingAcks
	// MaxValueBytes is the largest value that a message has.
	MaxValueBytes int64
	// Compression and Partitioner are for Kafka.
	Compression v1alpha1.MessagingCompression
	Partitioner v1alpha1.MessagingPartitioner
	// Stream is the JetStream stream that has to store every message; empty for
	// any.
	Stream string
	// Retain is the Retain flag of MQTT.
	Retain bool
	// Repeats, RequestTimeout and Timeout are for Kafka, whose client repeats a
	// batch itself: how often at most for each message, how long a broker has for
	// one request, and how long a record may take in all. Zero timeouts are none.
	Repeats                 int
	RequestTimeout, Timeout time.Duration
}

// Connection is how a client reaches the brokers of an Upstream and signs in.
type Connection struct {
	// Addresses are the Endpoints of the Upstream, each host:port.
	Addresses []string
	// Dial connects to an address by TCP, one of Addresses or one that a broker
	// told, within ConnectTimeout. It refuses what the egress guard refuses and,
	// where a client signs in without TLS, every address that is no loopback
	// address. The connection counts as one of the Upstream until it is closed the
	// first time. Clients open no connection in another way.
	Dial func(ctx context.Context, network, address string) (net.Conn, error)
	// TLS returns the settings for a connection to host, which is an address
	// without its port. They follow the rotation of the certificates, so a client
	// asks for them each time. Nil means cleartext.
	TLS func(host string) *tls.Config
	// ConnectTimeout is also how long a message waits for a connection.
	ConnectTimeout time.Duration
	// HandshakeTimeout bounds a TLS handshake.
	HandshakeTimeout time.Duration
	// SignIn is how the client signs in, beside the client certificate of TLS or
	// without one.
	SignIn SignIn
	// Node is the node.id, of which a client makes the name that it gives to the
	// broker.
	Node string
	// OnState, when not nil, is told whether the client is connected: at each
	// change, and each time that the reason why it is not is another one. It is
	// called once at a time and in order. It does not block and calls nothing of
	// the client.
	OnState func(State)
	// OnFault hears of a panic that ends the goroutine which holds the
	// connections of the client, one after the other: the client connects no more.
	// Nil has the panic go on.
	OnFault func(goroutine.Fault)
	// OnRecover hears of each other panic of the client, once, as the client
	// recovers from it. Such a panic ends the connection or the work on the message
	// that it is about, and OnState is told of that as of any other loss. The client
	// may hold a lock of its own, so OnRecover does not block and calls nothing of
	// the client. Whoever logs the panic leaves its value out, which may be a part of
	// a message (docs/architecture/03-data-plane.md "Faults"). Nil hears of none.
	OnRecover func(goroutine.Fault)
	// Clock and Rand run and spread the pauses between two tries to connect.
	Clock clock.Clock
	Rand  rand.Source
}

// State is whether a client has a connection to a broker and is signed in.
type State struct {
	Connected bool
	// Err is why it has none; nil while it is connected, and before the first
	// try has ended.
	Err *Error
}

// SignIn is one way to sign in to a broker: at most one field is set, but for
// Extensions, which go with AccessToken. A client signs in with these values as
// long as it lives. When a secret gets a new value, a new client takes the place
// of the old one.
type SignIn struct {
	Basic *Basic
	// AccessToken returns an OAuth2 access token that is valid now, for SASL
	// OAUTHBEARER.
	AccessToken func(ctx context.Context) (string, error)
	// Extensions are the SASL extensions that a client sends beside each access
	// token, in the order of their names. Nobody changes them.
	Extensions map[string]string
	// AWS returns credentials of AWS that are valid now, for SASL AWS_MSK_IAM.
	AWS func(ctx context.Context) (AWSCredentials, error)
	// Token is the token of a NATS server.
	Token secret.Value
	// NKey is the seed of an NKey of NATS, and JWT a credentials file of NATS
	// with the JWT of a user and the seed of its NKey.
	NKey, JWT secret.Value
}

// Basic is a user name and a password.
type Basic struct {
	Username string
	Password secret.Value
	// Mechanism is how Kafka checks the password; empty for the others.
	Mechanism v1alpha1.MessagingMechanism
}

// AWSCredentials sign in to Amazon MSK in one region.
type AWSCredentials struct {
	Region      string
	AccessKeyID string
	SecretKey   secret.Value
	// SessionToken is empty for a key without one.
	SessionToken secret.Value
}
