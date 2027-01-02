// Copyright 2027 Revington
// SPDX-License-Identifier: Apache-2.0

//go:build integration

package postgres

import (
	"context"
	"io"
	"net"
	"path/filepath"
	"strconv"
	"testing"
	"time"

	"github.com/ravindu-rev/ruralz/internal/clock/clocktest"
	"github.com/ravindu-rev/ruralz/internal/controlstore"
	"github.com/ravindu-rev/ruralz/internal/controlstore/controlstoretest"
	"github.com/ravindu-rev/ruralz/internal/controlstore/controlstoretest/postgresserver"
	"github.com/ravindu-rev/ruralz/internal/controlstore/peernet"
	"github.com/ravindu-rev/ruralz/internal/controlstore/raft"
	"github.com/ravindu-rev/ruralz/internal/testkit/pki"
	"github.com/ravindu-rev/ruralz/internal/testkit/proc"
)

// onRaft is a deployment of one replica under raft, as the conformance suite
// drives it.
type onRaft struct {
	t     *testing.T
	store *clocktest.Fake
	dir   string
	addr  string
	// first says that the replica begins the deployment.
	first bool
	r     *raft.Store
}

// newOnRaft returns an empty deployment under raft.
func newOnRaft(t *testing.T, store *clocktest.Fake) *onRaft {
	t.Helper()
	o := &onRaft{t: t, store: store, dir: filepath.Join(t.TempDir(), "raft"), addr: net.JoinHostPort("127.0.0.1", strconv.Itoa(proc.FreePort(t)))}
	t.Cleanup(func() { o.Stop("") })
	return o
}

// Clock implements controlstoretest.Deployment.
func (o *onRaft) Clock() *clocktest.Fake { return o.store }

// Until implements controlstoretest.Deployment.
func (o *onRaft) Until(what string, holds func() bool) {
	o.t.Helper()
	until(o.t, what, holds)
}

// Do implements controlstoretest.Deployment.
func (o *onRaft) Do(_ string, fn func(context.Context)) {
	ctx, cancel := context.WithTimeout(o.t.Context(), time.Minute)
	defer cancel()
	fn(ctx)
}

// Start implements controlstoretest.Deployment.
func (o *onRaft) Start(id controlstore.ServerID, s controlstoretest.Settings) (controlstore.Replica, error) {
	o.t.Helper()
	ln, err := (&net.ListenConfig{}).Listen(o.t.Context(), "tcp", o.addr)
	if err != nil {
		o.t.Fatal(err)
	}
	const patience = 100 * time.Millisecond
	o.r, err = raft.Open(raft.Config{
		DataDir: o.dir, ServerID: id, Address: o.addr, Listener: ln, TLS: o.credentials(id), Bootstrap: o.first,
		BinaryVersion: s.BinaryVersion, Clock: o.store,
		HeartbeatTimeout: patience, ElectionTimeout: patience, LeaderLeaseTimeout: patience,
	})
	if err != nil {
		return nil, err
	}
	until(o.t, "the replica under raft loaded", func() bool { return closed(o.r.Ready()) })
	return o.r, nil
}

// credentials returns the peer certificate of the replica id, which no other
// one checks.
func (o *onRaft) credentials(id controlstore.ServerID) peernet.StaticTLS {
	o.t.Helper()
	from, to := testStart.AddDate(-10, 0, 0), testStart.AddDate(50, 0, 0)
	ca, err := pki.NewCA(pki.CAOptions{CommonName: "Ruralz Test Peer CA", NotBefore: from, NotAfter: to})
	if err != nil {
		o.t.Fatal(err)
	}
	uri, err := controlstore.PeerURI(controlstore.RoleReplica, id)
	if err != nil {
		o.t.Fatal(err)
	}
	leaf, err := ca.Issue(pki.LeafOptions{
		CommonName: "peer", IPAddresses: []net.IP{net.IPv4(127, 0, 0, 1)}, URIs: []string{uri.String()}, NotBefore: from, NotAfter: to,
	})
	if err != nil {
		o.t.Fatal(err)
	}
	cert, err := leaf.TLSCertificate()
	if err != nil {
		o.t.Fatal(err)
	}
	return peernet.StaticTLS{Cert: cert, Pool: ca.Pool()}
}

// Stop implements controlstoretest.Deployment.
func (o *onRaft) Stop(controlstore.ServerID) {
	if o.r == nil {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	_ = o.r.Shutdown(ctx)
	o.r = nil
}

// Restore implements controlstoretest.Deployment.
func (o *onRaft) Restore(backup io.Reader, s controlstoretest.RestoreSettings) (controlstoretest.Deployment, error) {
	o.t.Helper()
	next := newOnRaft(o.t, o.store)
	return next, next.fill(backup, s)
}

// fill restores a backup into the deployment, which is empty.
func (o *onRaft) fill(backup io.Reader, s controlstoretest.RestoreSettings) error {
	s.Plan.Address = o.addr
	var err error
	o.Do("a restore", func(ctx context.Context) {
		_, err = raft.Restore(ctx, backup, raft.RestoreConfig{DataDir: o.dir, Plan: s.Plan, BinaryVersion: s.BinaryVersion, Check: s.Check})
	})
	return err
}

// Left implements controlstoretest.Deployment.
func (o *onRaft) Left() string { return "" }

// moving is a deployment whose backup fills one under another driver.
type moving struct {
	controlstoretest.Deployment
	fill func(io.Reader, controlstoretest.RestoreSettings) error
	into controlstoretest.Deployment
}

// Restore implements controlstoretest.Deployment.
func (m moving) Restore(backup io.Reader, s controlstoretest.RestoreSettings) (controlstoretest.Deployment, error) {
	return m.into, m.fill(backup, s)
}

// TestMoveBetweenDrivers checks that a deployment moves from raft to postgres
// and back with a backup and a restore, with all that it holds.
func TestMoveBetweenDrivers(t *testing.T) {
	s := process(t, postgresserver.Options{TLS: true})
	for name, move := range map[string]func(l *live, o *onRaft) moving{
		"from raft to postgres": func(l *live, o *onRaft) moving {
			o.first = true
			return moving{Deployment: o, fill: l.fill, into: l}
		},
		"from postgres to raft": func(l *live, o *onRaft) moving {
			return moving{Deployment: l, fill: o.fill, into: o}
		},
	} {
		t.Run(name, func(t *testing.T) {
			controlstoretest.RunMove(t, func(t *testing.T, run func(*testing.T, controlstoretest.Deployment)) {
				l := s.live(t)
				run(t, move(l, newOnRaft(t, l.store)))
			})
		})
	}
}
