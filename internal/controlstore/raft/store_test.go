// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package raft

import (
	"errors"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ravindu-rev/ruralz/internal/controlstore"
)

// TestShutdownClosesStore: a single voter stops without attempting a
// leadership transfer, and calls after Shutdown fail with ErrClosed.
func TestShutdownClosesStore(t *testing.T) {
	c := newCluster(t)
	r := c.bootstrap()
	c.leader()
	s := r.store
	var attempts atomic.Int32
	count := func() error {
		attempts.Add(1)
		return errors.New("injected: a single voter has no one to hand over to")
	}
	s.beforeTransfer.Store(&count)
	transferred := make(chan error, 1)
	hook := func(err error) { transferred <- err }
	s.afterStepDown.Store(&hook)
	r.stop()
	if n := attempts.Load(); n != 0 {
		t.Errorf("a single voter made %d leadership transfer attempts at shutdown", n)
	}
	select {
	case err := <-transferred:
		t.Errorf("a single voter transferred leadership at shutdown: %v", err)
	default:
	}
	if err := s.View(func(controlstore.View) {}); !errors.Is(err, controlstore.ErrClosed) {
		t.Errorf("View after Shutdown = %v", err)
	}
	if _, err := s.Propose(boundedCtx(t), controlstore.Proposal{Ops: []controlstore.Op{controlstore.Put{Bucket: "a", Key: "b"}}}); !errors.Is(err, controlstore.ErrClosed) {
		t.Errorf("Propose after Shutdown = %v", err)
	}
	if err := s.Shutdown(boundedCtx(t)); err != nil {
		t.Errorf("a second Shutdown = %v", err)
	}
}

// TestOpenValidates refuses incomplete configurations.
func TestOpenValidates(t *testing.T) {
	c := newCluster(t)
	good := func() Config {
		return Config{
			DataDir: t.TempDir(), ServerID: "r1", Address: "127.0.0.1:8092", Listener: listen(t, ""),
			TLS: c.pki.Source(c.pki.Replica(t, "r1")), BinaryVersion: "0.2.0",
		}
	}
	cases := map[string]func(*Config){
		"no data directory": func(cfg *Config) { cfg.DataDir = "" },
		"no address":        func(cfg *Config) { cfg.Address = "" },
		"bad address":       func(cfg *Config) { cfg.Address = "nohost" },
		"bad server ID":     func(cfg *Config) { cfg.ServerID = "a b" },
		"no TLS":            func(cfg *Config) { cfg.TLS = nil },
		"bad version":       func(cfg *Config) { cfg.BinaryVersion = "dev" },
		"timed soak alone":  func(cfg *Config) { cfg.TimedSoak = time.Hour },
		"negative soak": func(cfg *Config) {
			cfg.TimedSoak, cfg.TimedFinalizeAudit = -time.Hour, func(controlstore.FinalizeStatus) []byte { return nil }
		},
		"negative audit retention": func(cfg *Config) { cfg.AuditRetention = -time.Hour },
	}
	for name, mod := range cases {
		cfg := good()
		mod(&cfg)
		if s, err := Open(cfg); err == nil {
			_ = s.Shutdown(boundedCtx(t))
			t.Errorf("%s: Open succeeded", name)
		}
	}
}
