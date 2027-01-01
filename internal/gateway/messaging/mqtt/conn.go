// Copyright 2027 Revington
// SPDX-License-Identifier: Apache-2.0

package mqtt

import (
	"context"
	"errors"
	"fmt"
	"io"
	"strings"
	"sync"
	"time"

	"github.com/eclipse/paho.golang/packets"
	"github.com/eclipse/paho.golang/paho"

	"github.com/ravindu-rev/ruralz/internal/clock"
	"github.com/ravindu-rev/ruralz/internal/gateway/messaging"
	"github.com/ravindu-rev/ruralz/internal/gateway/messaging/wire"
	"github.com/ravindu-rev/ruralz/pkg/config/v1alpha1"
)

const (
	// mostUnconfirmed is how many messages wait for their PUBACK at most
	// (target), also where the broker would take more.
	mostUnconfirmed = 1024

	contentType = "content-type"
	messageID   = "ruralz-message-id"

	pingreq    = packets.PINGREQ << 4
	disconnect = packets.DISCONNECT << 4
)

// conn is a connection to one broker.
type conn struct {
	clk clock.Clock
	// patience bounds how long the last packet may take to go out.
	patience time.Duration
	qos      byte
	retain   bool

	// wire is set when the connection is open.
	wire   *wire.Conn
	flight *flight
	// signedIn says that the library reads the connection. left is closed when it
	// reads no more and nothing of it runs any longer, because of fault.
	signedIn bool
	once     sync.Once
	left     chan struct{}
	fault    error

	// What the broker allows. largest is the largest packet that it takes, and
	// zero for any.
	highestQoS byte
	retains    bool
	largest    int64
	// every is how often to ping it.
	every time.Duration
}

func newConn(clk clock.Clock, patience time.Duration, acks v1alpha1.MessagingAcks, retain bool) *conn {
	c := &conn{
		clk: clk, patience: patience, retain: retain,
		flight: &flight{waiting: map[uint16]chan error{}}, left: make(chan struct{}),
	}
	if acks == v1alpha1.MessagingAcksAll {
		c.qos = 1
	}
	return c
}

// agree takes what the broker says in its CONNACK. It may have given the client
// another ID, which changes nothing: no session outlives the connection.
func (c *conn) agree(ack *paho.Connack) {
	c.highestQoS, c.retains = 2, true
	places, alive := mostUnconfirmed, keepAlive
	if p := ack.Properties; p != nil {
		c.retains = p.RetainAvailable
		if p.MaximumQoS != nil {
			c.highestQoS = *p.MaximumQoS
		}
		if p.MaximumPacketSize != nil {
			c.largest = int64(*p.MaximumPacketSize)
		}
		if p.ReceiveMaximum != nil {
			places = min(places, int(*p.ReceiveMaximum))
		}
		if p.ServerKeepAlive != nil {
			alive = time.Duration(*p.ServerKeepAlive) * time.Second
		}
	}
	c.flight.places = make(chan struct{}, places)
	c.every = every(alive)
	c.signedIn = true
}

// refused returns why the library could not sign in with err.
func (c *conn) refused(err error) error {
	if why := c.wire.Err(); why != nil && !errors.Is(why, errGaveUp) {
		return why
	}
	return fmt.Errorf("%w: %w", errProtocol, err)
}

// leave takes the error with which the library ends.
func (c *conn) leave(err error) {
	c.once.Do(func() {
		c.fault = err
		close(c.left)
	})
}

// Publish implements wire.Session.
func (c *conn) Publish(ctx context.Context, m *messaging.Message, hold *wire.Hold) error {
	p := c.packet(m)
	switch {
	case p.QoS > c.highestQoS:
		return messaging.Refused(messaging.ReasonUnsupported, fmt.Errorf("the Maximum QoS of the broker is %d", c.highestQoS))
	case p.Retain && !c.retains:
		return messaging.Refused(messaging.ReasonUnsupported, errors.New("the broker has no retained messages"))
	}
	size, err := p.WriteTo(io.Discard)
	if err != nil {
		return messaging.Refused(messaging.ReasonTooLarge, err)
	}
	if c.largest > 0 && size > c.largest {
		return messaging.Refused(messaging.ReasonTooLarge, fmt.Errorf("a packet of %d bytes, and the Maximum Packet Size of the broker is %d", size, c.largest))
	}
	if p.QoS == 0 {
		_, err := c.wire.Deliver(ctx, hold, nil, take(p)...)
		return err
	}
	var answer chan error
	if p.PacketID, answer, err = c.flight.begin(ctx, c.wire.Done()); err != nil {
		return err
	}
	taken, err := c.wire.Deliver(ctx, hold, answer, take(p)...)
	if !taken && !c.flight.end(p.PacketID, nil) {
		// The broker confirmed a message that it never got.
		return wire.ErrUnsent
	}
	return err
}

// packet returns the PUBLISH of m.
func (c *conn) packet(m *messaging.Message) *packets.Publish {
	p := &packets.Properties{User: make([]packets.User, 0, len(m.Headers)+1)}
	for _, h := range m.Headers {
		if p.ContentType == "" && strings.EqualFold(h.Name, contentType) {
			p.ContentType = h.Value
			continue
		}
		p.User = append(p.User, packets.User{Key: h.Name, Value: h.Value})
	}
	if m.ID != "" {
		p.User = append(p.User, packets.User{Key: messageID, Value: m.ID})
	}
	return &packets.Publish{Topic: m.Topic, Payload: m.Value, Properties: p, QoS: c.qos, Retain: c.retain}
}

// pieces takes a packet as it is written, without a copy. The library makes each
// piece for the packet alone, apart from the payload, which stays what it is.
type pieces [][]byte

// Write implements io.Writer.
func (s *pieces) Write(p []byte) (int, error) {
	*s = append(*s, p)
	return len(p), nil
}

// take returns what p is on the wire.
func take(p *packets.Publish) [][]byte {
	s := make(pieces, 0, 4)
	_, _ = p.WriteTo(&s) // It has been written once.
	return s
}

// flight has the messages that the broker has not confirmed yet. Each has a
// Packet ID and a place, of which the broker gives as many as its Receive
// Maximum. It has them until its PUBACK comes, also when nobody waits for that
// any more.
type flight struct {
	places chan struct{}

	mu      sync.Mutex
	waiting map[uint16]chan error
	last    uint16
}

// begin waits for a place and returns the ID of the next message, and where its
// answer comes. Nothing of a message without a place goes out.
func (f *flight) begin(ctx context.Context, done <-chan struct{}) (uint16, chan error, error) {
	select {
	case f.places <- struct{}{}:
	case <-ctx.Done():
		return 0, nil, messaging.Unsent(context.Cause(ctx))
	case <-done:
		return 0, nil, wire.ErrUnsent
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	for {
		f.last++
		if _, used := f.waiting[f.last]; !used && f.last != 0 {
			break
		}
	}
	answer := make(chan error, 1)
	f.waiting[f.last] = answer
	return f.last, answer, nil
}

// end gives the message with id its answer and its place back, and reports
// whether there is such a message.
func (f *flight) end(id uint16, err error) bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	answer, ok := f.waiting[id]
	if ok {
		delete(f.waiting, id)
		answer <- err
		<-f.places
	}
	return ok
}

func (f *flight) confirm(ack *packets.Puback) { f.end(ack.PacketID, confirmation(ack)) }

// Why implements wire.Session.
func (c *conn) Why() *messaging.Error {
	err := c.wire.Err()
	switch {
	case err == nil:
		return nil
	case errors.Is(err, errGaveUp):
		<-c.left
		err = fmt.Errorf("%w: %w", errProtocol, c.fault)
	}
	var known *messaging.Error
	if errors.As(err, &known) {
		return known
	}
	return wire.Broken(err)
}

// Cut implements wire.Session.
func (c *conn) Cut(cause error) { c.wire.Fail(cause) }

// errSlow is the cause when the last packet of the client does not go out.
var errSlow = errors.New("the broker reads nothing any more")

// close says farewell to a broker that is still there, also when ctx has ended,
// ends the connection and waits until it holds no message any more.
func (c *conn) close(ctx context.Context) {
	if c.signedIn && c.wire.Err() == nil {
		c.wire.Send(func() {}, []byte{disconnect, 0})
		ctx, free := wire.Within(context.WithoutCancel(ctx), c.clk, c.patience, errSlow)
		_ = c.wire.Flush(ctx)
		free()
	}
	_ = c.wire.Close()
	c.wire.Wait()
	if c.signedIn {
		<-c.left
	}
}
