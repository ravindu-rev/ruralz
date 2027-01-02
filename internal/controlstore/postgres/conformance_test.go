// Copyright 2027 Revington
// SPDX-License-Identifier: Apache-2.0

package postgres

import (
	"context"
	"errors"
	"io"
	"io/fs"
	"net"
	"os"
	"testing"
	"time"

	"github.com/ravindu-rev/ruralz/internal/clock/clocktest"
	"github.com/ravindu-rev/ruralz/internal/controlstore"
	"github.com/ravindu-rev/ruralz/internal/controlstore/controlstoretest"
)

// inMemory runs a case of the conformance suite on a deployment whose tables
// are in memory. The store clock of its replicas is one of its own.
func inMemory(t *testing.T, run func(*testing.T, controlstoretest.Deployment)) {
	bubble(t, func(t *testing.T, d *deployment) {
		run(t, &conformed{d: d, store: clocktest.New(testStart)})
	})
}

// TestConformance and TestClusterConformance hold the driver to the contract
// of every Control Store driver, on tables in memory. TestDatabaseConformance
// does it on PostgreSQL.
func TestConformance(t *testing.T)        { controlstoretest.RunConformance(t, inMemory) }
func TestClusterConformance(t *testing.T) { controlstoretest.RunClusterConformance(t, inMemory) }

// TestPortConformance holds 8092 to what it is for relays and for who joins
// under every driver.
func TestPortConformance(t *testing.T) {
	bubble(t, func(t *testing.T, d *deployment) {
		controlstoretest.RunPortConformance(t, func(t *testing.T, run func(*testing.T, controlstoretest.Ported)) {
			run(t, &ported{conformed: &conformed{d: d, store: clocktest.New(testStart)}, peerPorts: newPeerPorts(t, d)})
		})
	})
}

// ported is a deployment whose replicas open 8092.
type ported struct {
	*conformed
	*peerPorts
}

// Connect implements controlstoretest.Ported.
func (p *ported) Connect(ctx context.Context, id controlstore.ServerID) (net.Conn, error) {
	return p.of(id).Dial(ctx)
}

// conformed is a deployment as the conformance suite drives it.
type conformed struct {
	d     *deployment
	store *clocktest.Fake
	left  string
}

// Clock implements controlstoretest.Deployment.
func (c *conformed) Clock() *clocktest.Fake { return c.store }

// Until implements controlstoretest.Deployment.
func (c *conformed) Until(what string, holds func() bool) {
	c.d.t.Helper()
	c.d.until(what, 5*time.Minute, holds)
}

// Do implements controlstoretest.Deployment.
func (c *conformed) Do(what string, fn func(context.Context)) {
	c.d.t.Helper()
	c.d.do(what, time.Minute, func() { fn(context.Background()) })
}

// settle applies what the suite says of a replica to its configuration.
func settle(cfg *Config, s controlstoretest.Settings) {
	cfg.BinaryVersion, cfg.AuditRetention, cfg.ConfigDigest = s.BinaryVersion, s.AuditRetention, s.ConfigDigest
	cfg.TimedSoak, cfg.TimedFinalizeAudit = s.TimedSoak, s.TimedFinalizeAudit
	cfg.ForwardHandler, cfg.StatusHandler, cfg.OnHalt = s.ForwardHandler, s.StatusHandler, s.OnHalt
	cfg.JoinHandler, cfg.RelayHandlers = s.JoinHandler, s.RelayHandlers
	cfg.KeepChanges, cfg.ClusterOf = s.KeepChanges, s.ClusterOf
}

// Start implements controlstoretest.Deployment.
func (c *conformed) Start(id controlstore.ServerID, s controlstoretest.Settings) (controlstore.Replica, error) {
	d := c.d
	d.t.Helper()
	d.tweak = func(_ *replica, cfg *Config) {
		settle(cfg, s)
		cfg.Clock = c.store
	}
	var r *replica
	for _, known := range d.all {
		if known.id == id {
			r = known
		}
	}
	if r == nil {
		r = d.add(id)
	}
	r.open()
	d.until("replica "+string(id)+" loaded", time.Minute, func() bool { return r.loaded() || r.Halted() != nil })
	if err := r.Halted(); err != nil {
		r.stop()
		return nil, err
	}
	d.until("replica "+string(id)+" a voter", time.Minute, func() bool {
		voter := false
		_ = r.View(func(v controlstore.View) { voter = v.IsMember(id) })
		return voter || r.Halted() != nil
	})
	return r.Store, nil
}

// Stop implements controlstoretest.Deployment.
func (c *conformed) Stop(id controlstore.ServerID) {
	c.d.t.Helper()
	for _, r := range c.d.all {
		if r.id == id {
			r.stop()
		}
	}
}

// Restore implements controlstoretest.Deployment.
func (c *conformed) Restore(backup io.Reader, s controlstoretest.RestoreSettings) (controlstoretest.Deployment, error) {
	c.d.t.Helper()
	next := &deployment{t: c.d.t, clk: c.d.clk, db: newMemory(c.d.clk), versions: map[controlstore.ServerID]string{}}
	r := next.add(s.Plan.ServerID)
	var err error
	c.Do("a restore", func(ctx context.Context) {
		_, err = Restore(ctx, backup, RestoreConfig{
			DataDir: r.dir, Plan: s.Plan, BinaryVersion: s.BinaryVersion, Check: s.Check,
			tables: &access{m: next.db}, waits: next.clk, jitter: func(time.Duration) time.Duration { return 0 },
		})
	})
	if err != nil {
		c.left = leftBehind(r.dir, next.db.copied().store)
		return nil, err
	}
	return &conformed{d: next, store: c.store}, nil
}

// leftBehind says what of a restore that failed is still there: its data
// directory dir, or a deployment in the database.
func leftBehind(dir, store string) string {
	if _, err := os.Stat(dir); !errors.Is(err, fs.ErrNotExist) {
		return "its data directory"
	}
	if store != "" {
		return "the deployment " + store + " in the database"
	}
	return ""
}

// Left implements controlstoretest.Deployment.
func (c *conformed) Left() string { return c.left }
