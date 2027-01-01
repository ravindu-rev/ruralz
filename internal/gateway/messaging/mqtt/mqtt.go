// Copyright 2027 Revington
// SPDX-License-Identifier: Apache-2.0

package mqtt

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/ravindu-rev/ruralz/internal/brokermsg"
	"github.com/ravindu-rev/ruralz/internal/gateway/messaging"
	"github.com/ravindu-rev/ruralz/internal/gateway/messaging/wire"
	"github.com/ravindu-rev/ruralz/pkg/config/v1alpha1"
)

// Open returns a client that publishes to the brokers of p; it is a
// messaging.Open. It fails for credentials that no broker could take.
func Open(p messaging.Producer) (messaging.Publisher, error) {
	switch {
	case len(p.Addresses) == 0:
		return nil, errors.New("no address of a broker")
	case p.Acks != v1alpha1.MessagingAcksAll && p.Acks != v1alpha1.MessagingAcksNone:
		return nil, fmt.Errorf("MQTT has no acks %q", p.Acks)
	}
	if b := p.SignIn.Basic; b != nil {
		if err := brokermsg.CheckText(v1alpha1.UpstreamProtocolMQTT, b.Username); err != nil {
			return nil, fmt.Errorf("the user name: %w", err)
		}
		if b.Password.Len() > brokermsg.MaxMQTTText {
			return nil, fmt.Errorf("the password has more than %d bytes", brokermsg.MaxMQTTText)
		}
	}
	c := &client{p: p, ring: wire.NewRing(p.Addresses, p.Rand)}
	c.dialer = dialer{Connection: &c.p.Connection, takes: forPublisher}
	return wire.Start(&c.p.Connection, c.session), nil
}

// client is what publishes to one Upstream.
type client struct {
	p      messaging.Producer
	dialer dialer
	// ring belongs to the goroutine of the sessions.
	ring *wire.Ring
}

// session holds one connection, and the one after it when its broker shuts down.
// A broker says so and ends the connection at once, so the client does not
// pause before it goes to the next one.
func (c *client) session(ctx context.Context, p *wire.Publisher, up func()) error {
	for first := true; ; first = false {
		current, err := c.connect(ctx)
		if err != nil {
			return err
		}
		p.Use(current, up)
		c.stay(ctx, current)
		why := current.Why()
		if why != nil {
			p.Drop(current)
		}
		current.close(ctx)
		switch {
		case why == nil:
			return nil
		case !first || !errors.Is(why, errShutsDown):
			return why
		}
	}
}

// connect returns a connection to the next broker that takes one.
func (c *client) connect(ctx context.Context) (*conn, error) {
	var open *conn
	err := c.ring.Round(ctx, func(ctx context.Context, address string) error {
		open = newConn(c.p.Clock, c.p.ConnectTimeout, c.p.Acks, c.p.Retain)
		return c.dialer.open(ctx, address, open)
	})
	if err != nil {
		return nil, err
	}
	return open, nil
}

// stay watches the connection until it has ended or ctx.
func (c *client) stay(ctx context.Context, current *conn) {
	beat := wire.NewBeat(current.wire, c.p.Clock, current.every, []byte{pingreq, 0})
	defer beat.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-current.wire.Done():
			return
		case <-beat.C():
			beat.Next()
		}
	}
}

// every returns how often a broker is pinged that has to hear of the client
// within keepAlive; zero is a broker that waits without end.
func every(keepAlive time.Duration) time.Duration {
	if keepAlive == 0 {
		return wire.Silence
	}
	return min(wire.Silence, keepAlive/2)
}
