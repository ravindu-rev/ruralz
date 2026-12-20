// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package control

import (
	"context"
	"fmt"
	"log/slog"
	"os"
	"sync"

	"github.com/ravindu-rev/ruralz/internal/control/audit"
	"github.com/ravindu-rev/ruralz/internal/control/config"
	"github.com/ravindu-rev/ruralz/internal/control/pki"
	"github.com/ravindu-rev/ruralz/internal/signed"
	"github.com/ravindu-rev/ruralz/internal/telemetry/catalog"
)

// leaderLoop runs the leader's own work for each term this replica leads.
func (r *replica) leaderLoop(ctx context.Context) {
	for {
		lead, err := r.store.AwaitLeadership(ctx)
		if err != nil {
			return
		}
		term, cancel := context.WithCancel(ctx)
		var wg sync.WaitGroup
		wg.Go(func() { r.leaderWork(term) })
		select {
		case <-lead.Lost():
		case <-ctx.Done():
		}
		cancel()
		wg.Wait()
	}
}

// leaderStep is one idempotent step of a new leader.
type leaderStep struct {
	name string
	run  func(context.Context) error
}

// leaderWork runs the steps of a new leader until each succeeded or the
// term ends, retrying the failed ones at the status report cadence. The
// trust root and the CAs come into being on the first serve of an empty
// Control Store: a leader finds them missing only on that serve, or its
// restart before they committed, as no replica joins before the CAs
// exist.
func (r *replica) leaderWork(ctx context.Context) {
	steps := []leaderStep{
		{"pin the trust root", r.pinRoot},
		{"create the CAs", r.bootstrapCAs},
		{"keep an online key", r.ensureOnlineKey},
		{"rewrap under the key-encryption key", r.rewrap},
		{"commit the process configuration audit entry", r.flushConfigAudit},
	}
	for {
		var failed []leaderStep
		for _, s := range steps {
			if err := s.run(ctx); err != nil {
				if ctx.Err() != nil {
					return
				}
				r.log.WarnContext(ctx, "leader step failed", slog.String(catalog.KeyReason, s.name), slog.String(catalog.KeyError, err.Error()))
				failed = append(failed, s)
			}
		}
		if len(failed) == 0 {
			return
		}
		steps = failed
		t := r.clk.NewTimer(renewRetry)
		select {
		case <-ctx.Done():
			t.Stop()
			return
		case <-t.C():
		}
	}
}

// trustAudit returns the audit entry of a trust change this leader makes.
func (r *replica) trustAudit(target string) ([]byte, error) {
	return audit.Entry{
		Time: r.clk.Now(), Actor: audit.Actor{Kind: audit.ActorReplica, Name: r.id}, Action: audit.ActionTrustPolicyChanged,
		Target: target, Result: audit.ResultSuccess,
	}.Encode()
}

// pinRoot pins trust.rootKeyFile while the Control Store holds no trust
// root; a held chain stays, whatever the file says.
func (r *replica) pinRoot(ctx context.Context) error {
	path := r.start.Trust.RootKeyFile
	if path == "" {
		return nil
	}
	if _, _, ok, err := r.keys.RootChain(); err != nil || ok {
		return err
	}
	b, err := os.ReadFile(path) //nolint:gosec // G304: the operator's trust.rootKeyFile.
	if err != nil {
		return fmt.Errorf("trust.rootKeyFile: %w", err)
	}
	root, err := signed.ParsePublicKeyPEM(b)
	if err != nil {
		return fmt.Errorf("trust.rootKeyFile: %w", err)
	}
	entry, err := r.trustAudit("trust root")
	if err != nil {
		return err
	}
	return r.keys.PinRoot(ctx, root, entry)
}

// supplied returns the CAs process configuration supplies.
func supplied(cfg *config.Config) map[string]pki.Supplied {
	out := map[string]pki.Supplied{}
	for kind, ca := range map[string]*config.CAFiles{pki.KindNode: cfg.CA.Node, pki.KindServer: cfg.CA.Server, pki.KindPeer: cfg.CA.Peer} {
		if ca != nil {
			out[kind] = pki.Supplied{CertFile: ca.CertFile, KeyFile: ca.KeyFile}
		}
	}
	return out
}

// bootstrapCAs creates or loads the CAs the Control Store lacks, then
// wakes the renewal loop, which issues this replica's certificates.
func (r *replica) bootstrapCAs(ctx context.Context) error {
	if err := r.ca.Bootstrap(ctx, supplied(r.start)); err != nil {
		return err
	}
	r.creds.refreshPools(r.ca)
	wake(r.renewKick)
	return nil
}

// ensureOnlineKey keeps an online key for the first anchor set to list.
func (r *replica) ensureOnlineKey(ctx context.Context) error {
	entry, err := r.trustAudit("online key")
	if err != nil {
		return err
	}
	_, err = r.keys.EnsureOnlineKey(ctx, entry)
	return err
}

// rewrap moves every key the previous key-encryption key wrapped under
// the current one.
func (r *replica) rewrap(ctx context.Context) error {
	if r.start.PreviousKeyEncryptionKeyFile == "" {
		return nil
	}
	entry, err := r.trustAudit("key-encryption key")
	if err != nil {
		return err
	}
	n, err := r.keys.Rewrap(ctx, entry)
	if err == nil && n > 0 {
		r.log.InfoContext(ctx, "keys rewrapped", slog.Int(catalog.KeyCount, n))
	}
	return err
}
