// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package control

import (
	"context"
	"encoding/json"
	"log/slog"
	"os"
	"strings"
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
// yet at the status report cadence. Of a relay it looks at the file again when the
// relay's record changed, which decides what relay.clusters[] may name.
func (r *replica) reloadLoop(ctx context.Context) {
	interval := r.o.reloadInterval()
	t := r.clk.NewTimer(interval)
	defer t.Stop()
	lastRefused := ""
	var nextFlush time.Time
	for {
		recorded := false
		select {
		case <-ctx.Done():
			return
		case <-t.C():
			t.Reset(interval)
		case <-r.reloadKick:
		case <-r.recordKick:
			recorded, lastRefused = true, ""
		}
		lastRefused = r.reloadOnce(ctx, lastRefused)
		if recorded {
			r.warnUnserved(ctx)
		}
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
// what was refused. So does the file of a relay that names a Cluster that the
// relay's record lacks.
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
		next, err = readConfig(ctx, r.o, r.role, data, r.s.configFile)
	}
	if err == nil && r.isRelay() {
		err = r.checkRelayClusters(next)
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
// file's digest. That of a relay is its own, so nobody audits it: the leader gets
// its digest with the relay's status report.
func (r *replica) apply(ctx context.Context, next *config.Config) {
	if changes := r.start.RestartChanges(next); len(changes) > 0 {
		r.log.WarnContext(ctx, "process configuration settings that apply at restart changed", slog.Any(catalog.KeySettings, changes))
	}
	if r.isRelay() {
		r.applyRelay(next)
	} else {
		r.applyReplica(ctx, next)
	}
	if err := r.met.setDigest(next.Digest); err != nil {
		r.log.ErrorContext(ctx, "process configuration digest", slog.String(catalog.KeyError, err.Error()))
	}
	r.met.applied.Add(0, 1)
	r.log.InfoContext(ctx, "process configuration applied", slog.String(catalog.KeyDigest, next.Digest))
	if !r.isRelay() {
		r.queueConfigAudit(next.Digest)
		_ = r.flushConfigAudit(ctx)
	}
}

// applyReplica has the parts of a replica go by next.
func (r *replica) applyReplica(ctx context.Context, next *config.Config) {
	if err := r.store.SetTimedSoak(time.Duration(next.ControlStore.FinalizeAfter)); err != nil {
		r.log.ErrorContext(ctx, "controlStore.finalizeAfter", slog.String(catalog.KeyError, err.Error()))
	}
	if err := r.store.SetAuditRetention(time.Duration(next.AuditRetentionDays()) * 24 * time.Hour); err != nil {
		r.log.ErrorContext(ctx, "audit.retentionDays", slog.String(catalog.KeyError, err.Error()))
	}
	r.cfg.Store(next)
	r.sources.git.Reload()
}

// queueConfigAudit records that this replica applied the configuration
// file of digest, replacing an older application not audited yet.
func (r *replica) queueConfigAudit(digest string) {
	r.mu.Lock()
	r.pendingAudit = digest
	r.mu.Unlock()
}

// auditPending reports whether a configuration audit waits.
func (r *replica) auditPending() bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.pendingAudit != ""
}

// configApplied is the status-forwarding payload of statusConfigApplied:
// only the digest, as the leader builds the audit entry itself.
type configApplied struct {
	Digest string `json:"digest"`
}

// flushConfigAudit audits the waiting configuration application: on the
// leader directly, from a follower over the status class.
func (r *replica) flushConfigAudit(ctx context.Context) error {
	r.mu.Lock()
	digest := r.pendingAudit
	r.mu.Unlock()
	if digest == "" {
		return nil
	}
	if (leadership{r.store}).Leads() {
		if err := r.commitConfigAudit(ctx, r.id, digest); err != nil {
			return err
		}
	} else {
		payload, err := json.Marshal(configApplied{Digest: digest})
		if err != nil {
			return err
		}
		if _, err := r.store.SendStatus(ctx, statusConfigApplied, payload); err != nil {
			return err
		}
	}
	r.mu.Lock()
	if r.pendingAudit == digest {
		r.pendingAudit = ""
	}
	r.mu.Unlock()
	return nil
}

// commitConfigAudit commits, on the leader, the audit entry of replica
// from applying the configuration file of digest. The leader builds the
// whole entry from what it trusts, its own clock, the authenticated
// replica and the address the membership records for it, and takes from
// the replica only the digest, which must be sha256: and 64 hex digits.
func (r *replica) commitConfigAudit(ctx context.Context, from, digest string) error {
	if !isDigest(digest) {
		return errcode.Errorf(join.CodeRefused, "a configuration digest is sha256: and 64 lower-case hex digits")
	}
	entry, err := audit.Entry{
		Time: r.clk.Now(), Actor: audit.Actor{Kind: audit.ActorReplica, Name: from}, Action: audit.ActionConfigApplied,
		Target: "replica " + from, Digests: []string{digest}, Source: r.addressOf(from), Result: audit.ResultSuccess,
	}.Encode()
	if err != nil {
		return err
	}
	_, err = r.store.Propose(ctx, controlstore.Proposal{Ops: []controlstore.Op{controlstore.AppendAudit{Entries: [][]byte{entry}}}})
	return err
}

// isDigest reports whether s is sha256: and 64 lower-case hex digits.
func isDigest(s string) bool {
	h, ok := strings.CutPrefix(s, "sha256:")
	if !ok || len(h) != 64 {
		return false
	}
	for _, c := range h {
		if (c < '0' || c > '9') && (c < 'a' || c > 'f') {
			return false
		}
	}
	return true
}
