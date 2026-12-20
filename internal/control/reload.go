// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package control

import (
	"bytes"
	"context"
	"log/slog"
	"os"
	"time"

	"github.com/ravindu-rev/ruralz/internal/control/audit"
	"github.com/ravindu-rev/ruralz/internal/control/config"
	"github.com/ravindu-rev/ruralz/internal/control/join"
	"github.com/ravindu-rev/ruralz/internal/controlstore"
	"github.com/ravindu-rev/ruralz/internal/errcode"
	"github.com/ravindu-rev/ruralz/internal/telemetry/catalog"
)

// reloadLoop reloads the process configuration on SIGHUP and when its
// file changes, checked every reload interval
// (docs/architecture/04-control-plane-and-gitops.md "Process
// configuration"), and retries a configuration audit entry not committed
// yet at the status report cadence.
func (r *replica) reloadLoop(ctx context.Context) {
	interval := r.o.reloadInterval()
	t := r.clk.NewTimer(interval)
	defer t.Stop()
	lastRefused := ""
	var nextFlush time.Time
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C():
			t.Reset(interval)
		case <-r.reloadKick:
		}
		lastRefused = r.reloadOnce(ctx, lastRefused)
		if r.auditPending() && !r.clk.Now().Before(nextFlush) {
			if err := r.flushConfigAudit(ctx); err != nil {
				nextFlush = r.clk.Now().Add(renewRetry)
			}
		}
	}
}

// reloadOnce reads the file and applies it when it changed. An invalid
// or unreadable file keeps the previous settings, logs the error and
// counts a refused reload once until the file changes again; it returns
// what was refused.
func (r *replica) reloadOnce(ctx context.Context, lastRefused string) string {
	data, err := os.ReadFile(r.s.configFile)
	seen := ""
	if err != nil {
		seen = "unreadable: " + err.Error()
	} else {
		seen = digestOf(data)
	}
	if seen == r.cfg.Load().Digest || seen == lastRefused {
		return lastRefused
	}
	var next *config.Config
	if err == nil {
		next, err = config.Parse(ctx, data, r.s.configFile)
	}
	if err != nil {
		r.met.refused.Add(0, 1)
		r.log.ErrorContext(ctx, "process configuration refused; the previous settings stay",
			slog.String(catalog.KeyFile, r.s.configFile), slog.String(catalog.KeyError, err.Error()))
		return seen
	}
	r.apply(ctx, next)
	return ""
}

// apply applies a valid configuration: the reloadable settings at once,
// those that apply only at restart logged, the change audited with the
// file's digest.
func (r *replica) apply(ctx context.Context, next *config.Config) {
	if changes := r.start.RestartChanges(next); len(changes) > 0 {
		r.log.WarnContext(ctx, "process configuration settings that apply at restart changed", slog.Any(catalog.KeySettings, changes))
	}
	if err := r.store.SetTimedSoak(time.Duration(next.ControlStore.FinalizeAfter)); err != nil {
		r.log.ErrorContext(ctx, "controlStore.finalizeAfter", slog.String(catalog.KeyError, err.Error()))
	}
	if err := r.store.SetAuditRetention(time.Duration(next.AuditRetentionDays()) * 24 * time.Hour); err != nil {
		r.log.ErrorContext(ctx, "audit.retentionDays", slog.String(catalog.KeyError, err.Error()))
	}
	r.cfg.Store(next)
	if err := r.met.setDigest(next.Digest); err != nil {
		r.log.ErrorContext(ctx, "process configuration digest", slog.String(catalog.KeyError, err.Error()))
	}
	r.met.applied.Add(0, 1)
	r.log.InfoContext(ctx, "process configuration applied", slog.String(catalog.KeyDigest, next.Digest))
	r.queueConfigAudit(next.Digest)
	_ = r.flushConfigAudit(ctx)
}

// queueConfigAudit records the audit entry of a configuration this
// replica applied, replacing an older one not committed yet.
func (r *replica) queueConfigAudit(digest string) {
	entry, err := audit.Entry{
		Time: r.clk.Now(), Actor: audit.Actor{Kind: audit.ActorReplica, Name: r.id}, Action: audit.ActionConfigApplied,
		Target: "replica " + r.id, Digests: []string{digest}, Result: audit.ResultSuccess,
	}.Encode()
	if err != nil {
		r.log.Error("process configuration audit entry", slog.String(catalog.KeyError, err.Error()))
		return
	}
	r.mu.Lock()
	r.pendingAudit = entry
	r.mu.Unlock()
}

// auditPending reports whether a configuration audit entry waits.
func (r *replica) auditPending() bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.pendingAudit != nil
}

// flushConfigAudit commits the waiting configuration audit entry: on the
// leader directly, from a follower over the status class.
func (r *replica) flushConfigAudit(ctx context.Context) error {
	r.mu.Lock()
	entry := r.pendingAudit
	r.mu.Unlock()
	if entry == nil {
		return nil
	}
	var err error
	if (leadership{r.store}).Leads() {
		err = r.commitConfigAudit(ctx, r.id, entry)
	} else {
		_, err = r.store.SendStatus(ctx, statusConfigApplied, entry)
	}
	if err != nil {
		return err
	}
	r.mu.Lock()
	if bytes.Equal(r.pendingAudit, entry) {
		r.pendingAudit = nil
	}
	r.mu.Unlock()
	return nil
}

// commitConfigAudit commits, on the leader, the configuration audit entry
// replica from sent, which must name it and one digest.
func (r *replica) commitConfigAudit(ctx context.Context, from string, entry []byte) error {
	var e audit.Entry
	if err := decodeStrict(entry, &e); err != nil {
		return errcode.Errorf(join.CodeRefused, "a malformed configuration audit entry: %v", err)
	}
	if e.Action != audit.ActionConfigApplied || e.Actor.Kind != audit.ActorReplica || e.Actor.Name != from || len(e.Digests) != 1 {
		return errcode.Errorf(join.CodeRefused, "a configuration audit entry must name its sender and one digest")
	}
	canonical, err := e.Encode()
	if err != nil {
		return errcode.Errorf(join.CodeRefused, "%v", err)
	}
	_, err = r.store.Propose(ctx, controlstore.Proposal{Ops: []controlstore.Op{controlstore.AppendAudit{Entries: [][]byte{canonical}}}})
	return err
}
