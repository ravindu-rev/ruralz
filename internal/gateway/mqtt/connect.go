// Copyright 2027 Revington
// SPDX-License-Identifier: Apache-2.0

package mqtt

import (
	"context"
	"crypto/sha256"
	"math"
	"time"

	"github.com/ravindu-rev/ruralz/internal/clientaddr"
	"github.com/ravindu-rev/ruralz/internal/gateway/mqtt/packet"
	"github.com/ravindu-rev/ruralz/internal/ulid"
)

// connect reads the CONNECT, has the Handler decide and answers it. It reports whether the
// connection is open. Where it is not it has begun to end, which answers a CONNECT that is refused.
func (c *Conn) connect(ctx context.Context) bool {
	c.reads.set(c.s.clk.Now().Add(connectTime), End{Cause: Stalled, Code: packet.UnspecifiedError})
	p, err := c.in.Connect()
	c.reads.clear()
	c.version = c.in.Version()
	if err != nil {
		c.broke(err)
		return false
	}
	if n, ok := p.Properties.Number(packet.MaximumPacketSize); ok {
		c.most = int(min(n, packet.MaxSize) & math.MaxInt32)
	}
	if n, ok := p.Properties.Number(packet.RequestProblemInformation); ok {
		c.quiet = n == 0
	}
	if n, ok := p.Properties.Number(packet.SessionExpiryInterval); ok {
		c.stays = n != 0
	}
	if code, problem := c.unserved(p); code != packet.Success {
		c.end(*denied(code, problem))
		return false
	}
	return c.accept(ctx, p)
}

// unserved returns the reason code with which a CONNECT is refused that asks for what the server
// does not have, and Success for one that does not.
func (c *Conn) unserved(p *packet.Connect) (code packet.ReasonCode, problem string) {
	switch {
	case p.Properties.Has(packet.AuthenticationMethod):
		// MQTT-4.12.0-1.
		return packet.BadAuthenticationMethod, "there is no authentication beside that of the CONNECT"
	case p.Will != nil && p.Will.QoS > packet.AtLeastOnce:
		// MQTT-3.2.2-12.
		return packet.QoSNotSupported, "there is no QoS 2"
	case p.Will != nil && p.Will.Retain && c.version == packet.V5:
		// MQTT-3.2.2-13.
		return packet.RetainNotSupported, "no message is retained"
	case p.ClientID == "" && !p.CleanStart && c.version == packet.V311:
		// MQTT-3.1.3-8 of 3.1.1.
		return packet.ClientIdentifierNotValid, "a session without a client identifier"
	default:
		return packet.Success, ""
	}
}

// accept asks the Handler about the CONNECT p, and opens the connection if it says so.
func (c *Conn) accept(ctx context.Context, p *packet.Connect) bool {
	id, assigned := p.ClientID, false
	if id == "" {
		// MQTT-3.1.3-6, in 3.1.1 MQTT-3.1.3-6 too.
		made, err := ulid.New(c.s.clk.Now(), nil)
		if err != nil {
			c.end(End{Cause: Denied, Code: packet.UnspecifiedError, Err: err})
			return false
		}
		id, assigned = made.String(), true
	}
	keepAlive := c.keepAlive(p.KeepAlive)
	if p.Will != nil {
		// 3.1.1 has no way to say that nothing is retained.
		p.Will.Retain = false
	}
	connect := &Connect{
		Version: p.Version, ClientID: id, Assigned: assigned, CleanStart: p.CleanStart,
		HasUserName: p.HasUserName, HasPassword: p.HasPassword, UserName: p.UserName, Password: p.Password,
		KeepAlive: time.Duration(keepAlive) * time.Second, Will: p.Will, Properties: p.Properties,
		Peer: clientaddr.PeerOf(c.conn), Conn: c,
	}
	if c.session != nil {
		state := c.session.ConnectionState()
		connect.TLS = &state
	}
	answer, ok := c.ask(ctx, connect)
	if !ok {
		c.fault()
		return false
	}
	if answer.Session == nil {
		code := answer.Code
		if !code.Failed() {
			code = packet.UnspecifiedError
		}
		c.end(*denied(code, answer.Reason))
		return false
	}
	c.taker = answer.Session
	if !c.goes() {
		return false
	}
	if answer.Will && p.Will != nil {
		free, ok := c.reserve(size(len(p.Will.Topic)) + size(p.Will.Properties.Size()) + size(len(p.Will.Payload)))
		if !ok {
			c.end(*denied(packet.QuotaExceeded, codeNoMemory))
			return false
		}
		c.will, c.freeWill = p.Will, free
	}
	if answer.Key != "" {
		c.replace(sha256.Sum256([]byte(answer.Key)))
	}
	if !c.goes() {
		return false
	}
	c.patience = time.Duration(keepAlive) * time.Second * 3 / 2
	if !c.welcome(id, assigned, keepAlive != p.KeepAlive, keepAlive) {
		return false
	}
	if c.expires = answer.Until; !c.expires.IsZero() {
		c.until.set(c.expires, End{})
	}
	return true
}

// keepAlive returns the seconds of the keep alive that a device has which asks for asked, 0 for none
// (MQTT-3.1.2-21).
func (c *Conn) keepAlive(asked uint16) uint16 {
	most := uint16(c.lim.MaxKeepAlive / time.Second & math.MaxUint16)
	if asked == 0 || asked > most {
		return most
	}
	return asked
}

// ask has the Handler decide, whose context ends with the connection. ok is false when it
// panicked. Nobody asks it about a connection that ended before.
func (c *Conn) ask(ctx context.Context, connect *Connect) (answer Answer, ok bool) {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	c.mu.Lock()
	c.abort = cancel
	ended := c.ended
	c.mu.Unlock()
	if ended {
		return Answer{}, true
	}
	ok = c.guard(func() { answer = c.s.handler.Connect(ctx, connect) })
	c.mu.Lock()
	defer c.mu.Unlock()
	c.abort = nil
	return answer, ok
}

// replace makes c the connection of key, and ends the one that was (MQTT-3.1.4-3, in 3.1.1
// MQTT-3.1.4-2). It waits until that one is closed and its Will Message was published, so that
// this does not follow what the device sends next, but no longer than a goodbye takes.
func (c *Conn) replace(key sessionKey) {
	c.key, c.keyed = key, true
	c.before = c.s.sessions.take(key, c)
	if c.before == nil {
		return
	}
	c.before.end(End{Cause: TakenOver, Code: packet.SessionTakenOver})
	t := c.s.clk.NewTimer(goodbyeTime)
	defer t.Stop()
	for c.before != nil {
		select {
		case <-c.before.gone:
			// One that ended while it waited itself leaves the one that it waited for to c.
			c.before = c.before.before
		case <-t.C():
			c.before = nil
		case <-c.stop:
			return
		}
	}
}

// welcome tells the device that the connection is open. limited says that its keep alive is not
// the one it asked for.
func (c *Conn) welcome(id string, assigned, limited bool, keepAlive uint16) bool {
	var p packet.Properties
	if c.version == packet.V5 {
		p.SetNumber(packet.SessionExpiryInterval, 0)
		p.SetNumber(packet.ReceiveMaximum, uint32(c.lim.ReceiveMaximum&math.MaxUint16))
		p.SetNumber(packet.MaximumQoS, 1)
		p.SetNumber(packet.RetainAvailable, 0)
		p.SetNumber(packet.MaximumPacketSize, uint32(c.maxPacket()&math.MaxUint32))
		if assigned {
			p.SetText(packet.AssignedClientIdentifier, id)
		}
		p.SetNumber(packet.TopicAliasMaximum, 0)
		p.SetNumber(packet.WildcardSubscriptionAvailable, 0)
		p.SetNumber(packet.SubscriptionIdentifierAvailable, 0)
		p.SetNumber(packet.SharedSubscriptionAvailable, 0)
		if limited {
			p.SetNumber(packet.ServerKeepAlive, uint32(keepAlive))
		}
	}
	sent := false
	c.turn <- struct{}{}
	c.turned(func() {
		sent = c.write("", func(packet.Properties) packet.Packet { return &packet.Connack{Properties: p} })
		if !sent {
			return
		}
		c.mu.Lock()
		c.open = true
		c.mu.Unlock()
		if c.s.hooks.Opened != nil {
			c.s.hooks.Opened(c.version)
		}
	})
	c.flush()
	return sent
}
