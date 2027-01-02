// Copyright 2027 Revington
// SPDX-License-Identifier: Apache-2.0

package postgres

import (
	"context"
	"errors"
	"io"
	"net"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/ravindu-rev/ruralz/internal/controlstore"
	"github.com/ravindu-rev/ruralz/internal/controlstore/controlstoretest/peertest"
	"github.com/ravindu-rev/ruralz/internal/goroutine"
	"github.com/ravindu-rev/ruralz/internal/goroutine/goroutinetest"
)

// peerPorts are the 8092 of the replicas of a deployment, in memory.
type peerPorts struct {
	t   *testing.T
	pki *peertest.PKI

	mu  sync.Mutex
	lns map[controlstore.ServerID]*peertest.Listener
}

// newPeerPorts has every replica of d that starts open 8092.
func newPeerPorts(t *testing.T, d *deployment) *peerPorts {
	t.Helper()
	d.ports = &peerPorts{t: t, pki: peertest.NewPKI(t), lns: map[controlstore.ServerID]*peertest.Listener{}}
	return d.ports
}

// PKI issued the certificates of the replicas.
func (p *peerPorts) PKI() *peertest.PKI { return p.pki }

// open gives a replica that starts a new 8092.
func (p *peerPorts) open(id controlstore.ServerID, cfg *Config) {
	p.t.Helper()
	p.mu.Lock()
	defer p.mu.Unlock()
	p.lns[id] = peertest.Listen()
	cfg.Listener, cfg.TLS = p.lns[id], p.pki.Source(p.pki.Replica(p.t, id))
}

// of returns the 8092 that the replica id opened last.
func (p *peerPorts) of(id controlstore.ServerID) *peertest.Listener {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.lns[id]
}

// answers opens a connection of a class to the replica a, and returns what the
// other side says before it closes it.
func (d *deployment) answers(class controlstore.Class, role controlstore.Role, caller controlstore.ServerID) string {
	d.t.Helper()
	cert := d.ports.pki.Cert(d.t, role, caller)
	var said []byte
	d.do("the end of a connection of class "+string(class), time.Minute, func() {
		raw, err := d.ports.of("a").Dial(context.Background())
		if err != nil {
			d.t.Errorf("dial: %v", err)
			return
		}
		conn, err := d.ports.pki.Call(context.Background(), d.t, raw, class, cert)
		if err != nil {
			return
		}
		defer func() { _ = conn.Close() }()
		said, _ = io.ReadAll(conn)
	})
	return string(said)
}

// servesRelays has the replicas serve every class that a relay may open, and
// say so.
func (d *deployment) servesRelays() {
	here := func(_ context.Context, pc *controlstore.PeerConn) { _, _ = io.WriteString(pc, "here") }
	d.tweak = func(_ *replica, cfg *Config) {
		cfg.JoinHandler = here
		cfg.RelayHandlers = map[controlstore.Class]controlstore.Handler{
			controlstore.ClassFeed: here, controlstore.ClassStatus: here, controlstore.ClassContent: here,
		}
	}
}

// relay records a relay.
func (r *replica) relay(id controlstore.ServerID) {
	r.d.t.Helper()
	op, err := controlstore.Relay{ServerID: id, Address: "relay.test:8091", Clusters: []string{"prod-eu"}}.Record()
	if err != nil {
		r.d.t.Fatal(err)
	}
	r.mustPropose(controlstore.Proposal{Ops: []controlstore.Op{op}})
}

// TestPortIsForNoReplica checks that the certificate of a replica opens no
// class of 8092, though it is a member: the replicas speak through the
// database.
func TestPortIsForNoReplica(t *testing.T) {
	bubble(t, func(t *testing.T, d *deployment) {
		newPeerPorts(t, d)
		d.servesRelays()
		a := d.start("a")
		d.start("b")
		a.relay("relay")
		for _, class := range controlstore.Classes() {
			if got := d.answers(class, controlstore.RoleReplica, "b"); got != "" {
				t.Errorf("class %s answers a replica with %q", class, got)
			}
		}
		if got := d.answers(controlstore.ClassStatus, controlstore.RoleRelay, "relay"); got != "here" {
			t.Errorf("class %s answers a relay with %q, want its handler", controlstore.ClassStatus, got)
		}
	})
}

// TestPortKnowsNobodyBeforeTheLog checks that a replica admits no relay, also
// one that it knew before its start, until it read the log.
func TestPortKnowsNobodyBeforeTheLog(t *testing.T) {
	bubble(t, func(t *testing.T, d *deployment) {
		newPeerPorts(t, d)
		d.servesRelays()
		a := d.start("a")
		a.relay("relay")
		a.stop()
		a.db.cutOff(errors.New("no route to the database"))
		a.open()
		if got := d.answers(controlstore.ClassStatus, controlstore.RoleRelay, "relay"); got != "" {
			t.Errorf("class %s answers a relay with %q before the log is read", controlstore.ClassStatus, got)
		}
		a.db.cutOff(nil)
		a.joined()
		if got := d.answers(controlstore.ClassStatus, controlstore.RoleRelay, "relay"); got != "here" {
			t.Errorf("class %s answers a relay with %q, want its handler", controlstore.ClassStatus, got)
		}
	})
}

// TestPortFault: a panic of what serves 8092 as a whole goes on in Run like one of the
// store's own goroutines, or in Shutdown where nobody runs Run, and only once. By then
// the replica holds neither the port nor its data directory any more.
func TestPortFault(t *testing.T) {
	for how, watched := range map[string]bool{"goes on in Run": true, "goes on in Shutdown": false} {
		t.Run(how, func(t *testing.T) {
			bubble(t, func(t *testing.T, d *deployment) {
				newPeerPorts(t, d)
				d.servesRelays()
				a := d.start("a")
				ran := func() *goroutine.Fault { return nil }
				if watched {
					ran = a.runs()
				}
				a.net.Go(goroutinetest.Panic)
				d.until("a panic of 8092 known to the store", time.Minute, func() bool { return isClosed(a.wg.Faulted()) })
				ended := ran()
				stopped := a.ends()
				if watched {
					goroutinetest.Check(t, ended)
					if stopped != nil {
						t.Errorf("the panic went on in Shutdown too: %v", stopped)
					}
				} else {
					goroutinetest.Check(t, stopped)
				}
				if !d.ports.of("a").Closed() {
					t.Error("8092 is still open")
				}
				a.startsAgain()
			})
		})
	}
}

// TestOpenClosesThePort checks that a store that does not open leaves no 8092
// behind, and that one without credentials does not open.
func TestOpenClosesThePort(t *testing.T) {
	bubble(t, func(t *testing.T, d *deployment) {
		newPeerPorts(t, d)
		for name, spoil := range map[string]func(*Config){
			"no credentials": func(cfg *Config) { cfg.TLS = nil },
			"no address":     func(cfg *Config) { cfg.Address = "" },
			"a data directory that is a file": func(cfg *Config) {
				cfg.DataDir = filepath.Join(t.TempDir(), "file")
				if err := os.WriteFile(cfg.DataDir, nil, 0o600); err != nil {
					t.Fatal(err)
				}
			},
		} {
			cfg := d.add("a").config()
			spoil(&cfg)
			if s, err := Open(cfg); err == nil {
				t.Errorf("%s: the store opens", name)
				_ = s.Shutdown(context.Background())
			}
			if _, err := cfg.Listener.Accept(); !errors.Is(err, net.ErrClosed) {
				t.Errorf("%s: 8092 is still open: %v", name, err)
			}
		}
	})
}
