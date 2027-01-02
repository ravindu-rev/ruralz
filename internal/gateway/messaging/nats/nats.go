// Copyright 2027 Revington
// SPDX-License-Identifier: Apache-2.0

package nats

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/ravindu-rev/ruralz/internal/gateway/messaging"
	"github.com/ravindu-rev/ruralz/internal/gateway/messaging/wire"
	"github.com/ravindu-rev/ruralz/pkg/config/v1alpha1"
)

// Open returns a client that publishes to the servers of p; it is a
// messaging.Open. It fails for credentials that no server could take.
func Open(p messaging.Producer) (messaging.Publisher, error) {
	l, err := newLogin(p.SignIn)
	switch {
	case err != nil:
		return nil, err
	case len(p.Addresses) == 0:
		return nil, errors.New("no address of a server")
	case p.Acks != v1alpha1.MessagingAcksAll && p.Acks != v1alpha1.MessagingAcksNone:
		return nil, fmt.Errorf("NATS has no acks %q", p.Acks)
	}
	c := &client{
		p:     p,
		ring:  wire.NewRing(p.Addresses, p.Rand),
		known: newSubjects(p.Clock),
	}
	c.dialer = dialer{Connection: &c.p.Connection, login: l, largest: largestReply}
	return wire.Start(&c.p.Connection, c.session), nil
}

// client is what publishes to one Upstream.
type client struct {
	p      messaging.Producer
	dialer dialer
	// ring belongs to the goroutine of the sessions.
	ring  *wire.Ring
	known *subjects
}

// session holds one connection, and the one after it when its server shuts down.
func (c *client) session(ctx context.Context, p *wire.Publisher, up func()) error {
	current, err := c.connect(ctx)
	if err != nil {
		return err
	}
	p.Use(current, up)
	for next := c.stay(ctx, current); next != nil; next = c.stay(ctx, current) {
		p.Use(next, up)
		old := current
		current = next
		old.retire()
		p.Go(func() { old.end(ctx) })
		c.ring.Learn(c.dialer.reachable(old.cluster()))
	}
	c.ring.Learn(c.dialer.reachable(current.cluster()))
	why := current.Why()
	if why != nil {
		p.Drop(current)
	}
	current.close()
	if why == nil {
		return nil
	}
	return why
}

// connect returns a connection to the next server that takes one.
func (c *client) connect(ctx context.Context) (*conn, error) {
	var open *conn
	err := c.ring.Round(ctx, func(ctx context.Context, address string) error {
		inbox, stream := "", ""
		if c.p.Acks == v1alpha1.MessagingAcksAll {
			inbox, stream = newInbox(), c.p.Stream
		}
		open = newConn(c.p.Clock, c.known, stream, inbox)
		return c.dialer.open(ctx, address, open.line, open.listen)
	})
	if err != nil {
		return nil, err
	}
	return open, nil
}

// stay watches the connection until it has ended or ctx, and then returns nil. A
// server that shuts down says so some time before it closes its connections, and
// stay returns the connection to another one as soon as it has one.
func (c *client) stay(ctx context.Context, current *conn) *conn {
	beat := wire.NewBeat(current.wire, c.p.Clock, wire.Silence, []byte("PING\r\n"))
	defer beat.Stop()
	again := c.p.Clock.NewTimer(time.Hour)
	again.Stop()
	defer again.Stop()
	leaves := current.leaves
	for n := 1; ; {
		select {
		case <-ctx.Done():
			return nil
		case <-current.wire.Done():
			return nil
		case <-beat.C():
			beat.Next()
			continue
		case <-leaves:
			leaves = nil
			c.ring.Learn(c.dialer.reachable(current.cluster()))
		case <-again.C():
		}
		next, err := c.connect(ctx)
		if err == nil {
			return next
		}
		again.Reset(pace(err).Pause(n, wire.Draw(c.p.Rand)))
		n++
	}
}

// pace returns how soon to try again after err.
func pace(err error) messaging.Pace {
	var why *messaging.Error
	if errors.As(err, &why) && why.Reason == messaging.ReasonSignIn {
		return messaging.SignInAgain()
	}
	return messaging.Reconnect()
}

// end closes a retired connection after its last message.
func (c *conn) end(ctx context.Context) {
	select {
	case <-c.unused:
	case <-c.wire.Done():
	case <-ctx.Done():
		c.Cut(messaging.ErrClosed)
	}
	c.close()
}
