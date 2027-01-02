// Copyright 2027 Revington
// SPDX-License-Identifier: Apache-2.0

package raft

import (
	"context"
	"errors"
	"io"
	"io/fs"
	"net"
	"os"
	"path/filepath"
	"testing"

	"github.com/ravindu-rev/ruralz/internal/clock/clocktest"
	"github.com/ravindu-rev/ruralz/internal/controlstore"
	"github.com/ravindu-rev/ruralz/internal/controlstore/controlstoretest"
	"github.com/ravindu-rev/ruralz/internal/controlstore/controlstoretest/peertest"
)

// TestConformance holds the driver to the contract of every Control Store
// driver, with one voter.
func TestConformance(t *testing.T) {
	controlstoretest.RunConformance(t, func(t *testing.T, run func(*testing.T, controlstoretest.Deployment)) {
		run(t, &conformed{c: newCluster(t)})
	})
}

// TestPortConformance holds 8092 to what it is for relays and for who joins
// under every driver.
func TestPortConformance(t *testing.T) {
	controlstoretest.RunPortConformance(t, func(t *testing.T, run func(*testing.T, controlstoretest.Ported)) {
		run(t, &conformed{c: newCluster(t)})
	})
}

// conformed is a cluster as the conformance suite drives it.
type conformed struct {
	c    *cluster
	left string
}

// PKI implements controlstoretest.Ported.
func (d *conformed) PKI() *peertest.PKI { return d.c.pki }

// Connect implements controlstoretest.Ported.
func (d *conformed) Connect(ctx context.Context, id controlstore.ServerID) (net.Conn, error) {
	return (&net.Dialer{}).DialContext(ctx, "tcp", d.c.replicas[id].addr)
}

// Clock implements controlstoretest.Deployment.
func (d *conformed) Clock() *clocktest.Fake { return d.c.fake }

// Until implements controlstoretest.Deployment.
func (d *conformed) Until(what string, holds func() bool) {
	d.c.t.Helper()
	waitFor(d.c.t, what, holds)
}

// Do implements controlstoretest.Deployment.
func (d *conformed) Do(_ string, fn func(context.Context)) { fn(boundedCtx(d.c.t)) }

// Start implements controlstoretest.Deployment.
func (d *conformed) Start(id controlstore.ServerID, s controlstoretest.Settings) (controlstore.Replica, error) {
	c := d.c
	c.t.Helper()
	set := func(cfg *Config) {
		cfg.BinaryVersion, cfg.AuditRetention, cfg.ConfigDigest = s.BinaryVersion, s.AuditRetention, s.ConfigDigest
		cfg.TimedSoak, cfg.TimedFinalizeAudit = s.TimedSoak, s.TimedFinalizeAudit
		cfg.ForwardHandler, cfg.StatusHandler, cfg.OnHalt = s.ForwardHandler, s.StatusHandler, s.OnHalt
		cfg.JoinHandler, cfg.RelayHandlers = s.JoinHandler, s.RelayHandlers
		cfg.KeepChanges, cfg.ClusterOf = s.KeepChanges, s.ClusterOf
	}
	r := c.replicas[id]
	switch {
	case r != nil:
		set(&r.cfg)
		if err := r.restart(); err != nil {
			return nil, err
		}
	case len(c.replicas) == 0:
		c.tweak = set
		r = c.startOn(id, listen(c.t, ""), true)
	default:
		c.tweak = set
		r = c.join(id)
	}
	waitFor(c.t, "replica "+string(id)+" to load", func() bool {
		select {
		case <-r.store.Ready():
			return true
		default:
			return false
		}
	})
	return r.store, nil
}

// Stop implements controlstoretest.Deployment.
func (d *conformed) Stop(id controlstore.ServerID) {
	if r := d.c.replicas[id]; r != nil {
		r.stop()
	}
}

// Restore implements controlstoretest.Deployment.
func (d *conformed) Restore(backup io.Reader, s controlstoretest.RestoreSettings) (controlstoretest.Deployment, error) {
	t := d.c.t
	t.Helper()
	// The replica binds the port again when it starts.
	ln := listen(t, "")
	addr := ln.Addr().String()
	_ = ln.Close()
	_, port, _ := net.SplitHostPort(addr)
	r := &replica{t: t, id: s.Plan.ServerID, dir: filepath.Join(t.TempDir(), "restored"), port: port, addr: addr}
	s.Plan.Address = addr
	_, err := Restore(boundedCtx(t), backup, RestoreConfig{DataDir: r.dir, Plan: s.Plan, BinaryVersion: s.BinaryVersion, Check: s.Check})
	if err != nil {
		d.left = ""
		if _, err := os.Stat(r.dir); !errors.Is(err, fs.ErrNotExist) {
			d.left = "its data directory"
		}
		return nil, err
	}
	next := newCluster(t)
	next.fake, next.clk = d.c.fake, d.c.clk
	r.cfg = next.config(r, false, nil)
	next.replicas[r.id] = r
	t.Cleanup(r.stop)
	return &conformed{c: next}, nil
}

// Left implements controlstoretest.Deployment.
func (d *conformed) Left() string { return d.left }
