// Copyright 2027 Revington
// SPDX-License-Identifier: Apache-2.0

package controlstoretest

import (
	"context"
	"crypto/tls"
	"fmt"
	"io"
	"net"
	"strings"
	"sync"
	"testing"

	"github.com/ravindu-rev/ruralz/internal/controlstore"
	"github.com/ravindu-rev/ruralz/internal/controlstore/controlstoretest/peertest"
)

// Ported is a deployment whose replicas open 8092 with certificates for
// 127.0.0.1.
type Ported interface {
	Deployment
	// PKI issued these certificates.
	PKI() *peertest.PKI
	// Connect opens a connection to the 8092 of the replica id.
	Connect(ctx context.Context, id controlstore.ServerID) (net.Conn, error)
}

// RunPortConformance holds a driver to what 8092 is for regional relays and
// for who joins, which is the same under each.
func RunPortConformance(t *testing.T, on func(t *testing.T, run func(t *testing.T, d Ported))) {
	on(t, func(t *testing.T, d Ported) {
		testPort(&trial{t: t, Deployment: d, running: map[controlstore.ServerID]controlstore.Replica{}}, d)
	})
}

// caller is who opens connections to 8092 in testPort: nobody without a server
// ID.
type caller struct {
	controlstore.PeerIdentity
	certs []tls.Certificate
}

// call is a connection to 8092, and what came over it.
type call struct {
	conn io.Closer
	mu   sync.Mutex
	got  strings.Builder
	over bool
}

// Write keeps what came.
func (c *call) Write(p []byte) (int, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.got.Write(p)
}

// end notes that nothing more comes.
func (c *call) end() {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.over = true
}

// state returns what came, and whether the connection is over.
func (c *call) state() (got string, over bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.got.String(), c.over
}

// port is the 8092 of one replica, whose handlers say whom they serve.
type port struct {
	*trial
	d  Ported
	id controlstore.ServerID
}

// served is what the handlers of these tests write first.
func served(class controlstore.Class, who controlstore.PeerIdentity) string {
	return fmt.Sprintf("%s for %q %q", class, who.Role, who.ServerID)
}

// call opens a connection of a class, and reads it to its end. One that fails is over.
func (p *port) call(class controlstore.Class, who caller) *call {
	p.t.Helper()
	c := &call{}
	p.Do("a handshake on 8092", func(ctx context.Context) {
		raw, err := p.d.Connect(ctx, p.id)
		if err != nil {
			c.end()
			return
		}
		conn, err := p.d.PKI().Call(ctx, p.t, raw, class, who.certs...)
		if err != nil {
			c.end()
			return
		}
		c.conn = conn
		done := make(chan struct{})
		go func() {
			defer close(done)
			defer c.end()
			_, _ = io.Copy(c, conn)
		}()
		p.t.Cleanup(func() {
			_ = conn.Close()
			<-done
		})
	})
	return c
}

// wantServed checks that a caller is served, and stays so.
func (p *port) wantServed(class controlstore.Class, who caller) *call {
	p.t.Helper()
	c := p.call(class, who)
	p.Until("an answer of class "+string(class), func() bool {
		got, over := c.state()
		return got != "" || over
	})
	if got, over := c.state(); got != served(class, who.PeerIdentity) || over {
		p.t.Errorf("class %s answers %+v with %q, over: %t, want the handler to serve it", class, who.PeerIdentity, got, over)
	}
	return c
}

// wantRefused checks that a caller gets nothing of a class.
func (p *port) wantRefused(class controlstore.Class, who caller) {
	p.t.Helper()
	c := p.call(class, who)
	p.Until("the end of a connection of class "+string(class), func() bool { _, over := c.state(); return over })
	if got, _ := c.state(); got != "" {
		p.t.Errorf("class %s answers %+v with %q, want nothing", class, who.PeerIdentity, got)
	}
}

// testPort: a relay on record opens its three classes, and who has no
// certificate Join alone. No other relay is served, but that the feed is there
// for the moment that it takes to say why. The connections of a relay end once
// it is taken off the record, its feed after that moment, and no connection
// outlives the replica.
func testPort(c *trial, d Ported) {
	t := c.t
	const id controlstore.ServerID = "r1"
	serve := func(ctx context.Context, pc *controlstore.PeerConn) {
		_, _ = io.WriteString(pc, served(pc.Class, pc.Peer))
		<-ctx.Done()
	}
	relayClasses := map[controlstore.Class]controlstore.Handler{}
	for _, class := range []controlstore.Class{controlstore.ClassFeed, controlstore.ClassStatus, controlstore.ClassContent} {
		relayClasses[class] = serve
	}
	r := c.start(id, Settings{JoinHandler: serve, RelayHandlers: relayClasses})
	_ = c.leader()
	for _, relay := range []controlstore.ServerID{"relay-1", "relay-2"} {
		on, err := controlstore.Relay{ServerID: relay, Address: "relay.test:8091", Clusters: []string{"prod-eu"}}.Record()
		if err != nil {
			t.Fatal(err)
		}
		c.propose(ops(on))
	}
	p := &port{trial: c, d: d, id: id}
	relay := func(id controlstore.ServerID) caller {
		return caller{PeerIdentity: controlstore.PeerIdentity{Role: controlstore.RoleRelay, ServerID: id}, certs: []tls.Certificate{d.PKI().Relay(t, id)}}
	}
	known, other, stranger, nobody := relay("relay-1"), relay("relay-2"), relay("relay-3"), caller{}

	open, stays := map[controlstore.Class]*call{}, map[controlstore.Class]*call{}
	for _, class := range controlstore.Classes() {
		if relayClasses[class] == nil {
			p.wantRefused(class, known)
		} else {
			open[class], stays[class] = p.wantServed(class, known), p.wantServed(class, other)
		}
		if class == controlstore.ClassJoin {
			p.wantServed(class, nobody)
		} else {
			p.wantRefused(class, nobody)
		}
		if class != controlstore.ClassFeed {
			p.wantRefused(class, stranger)
		}
	}
	farewell := p.call(controlstore.ClassFeed, stranger)
	p.Until("the end of the feed of a relay that is not on record", func() bool { _, over := farewell.state(); return over })
	if got, _ := farewell.state(); got != served(controlstore.ClassFeed, stranger.PeerIdentity) {
		t.Errorf("the feed tells a relay that is not on record %q, want what the handler says", got)
	}

	var err error
	c.Do("the removal of a relay", func(ctx context.Context) { err = r.RemoveRelay(ctx, known.ServerID, []byte("removed a relay")) })
	if err != nil {
		t.Fatalf("RemoveRelay = %v", err)
	}
	for class, conn := range open {
		p.Until("the end of class "+string(class)+" of the removed relay", func() bool { _, over := conn.state(); return over })
	}
	p.wantRefused(controlstore.ClassStatus, known)
	for class, conn := range stays {
		if _, over := conn.state(); over {
			t.Errorf("class %s of another relay ended with the removal", class)
		}
	}
	c.stop(id)
	for class, conn := range stays {
		p.Until("the end of class "+string(class)+" with the replica", func() bool { _, over := conn.state(); return over })
	}
	c.Do("a connection to a replica that stopped", func(ctx context.Context) {
		if conn, err := d.Connect(ctx, id); err == nil {
			_ = conn.Close()
			t.Error("8092 is open although the replica stopped")
		}
	})
}
