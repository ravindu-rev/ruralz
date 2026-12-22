// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package control

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"slices"
	"strconv"
	"time"

	"github.com/ravindu-rev/ruralz/internal/control/audit"
	"github.com/ravindu-rev/ruralz/internal/control/rest"
	"github.com/ravindu-rev/ruralz/internal/controlstore"
	"github.com/ravindu-rev/ruralz/internal/telemetry/auditexport"
	"github.com/ravindu-rev/ruralz/internal/telemetry/catalog"
	"github.com/ravindu-rev/ruralz/internal/telemetry/emit"
)

// Audit log targets (docs/architecture/04-control-plane-and-gitops.md
// "Audit and security", docs/architecture/10-observability.md "Control
// plane observability").
const (
	// sealAge seals the unsealed entries once the oldest is this old.
	sealAge = time.Hour
	// sealCheck is how often the leader checks whether to seal.
	sealCheck = time.Minute
	// exportBatch bounds one export.
	exportBatch = 512
	// markInterval spaces the high-water mark's commits.
	markInterval = time.Second
	// exportBackoff and exportBackoffMax bound the retries of a failed
	// export.
	exportBackoff    = time.Second
	exportBackoffMax = time.Minute
	// sweepInterval spaces the deletion of expired sessions and tokens.
	sweepInterval = 10 * time.Minute
	// failuresInterval spaces the session.failed entries.
	failuresInterval = time.Minute
	// segmentOverhead is a sealed entry's share of the segment around its
	// bytes, for the size estimate.
	segmentOverhead = 128
)

// bucketAudit holds the export high-water mark.
const (
	bucketAudit = "audit-export"
	keyMark     = "mark"
)

// markRecord is the highest audit sequence the sink acknowledged in
// order.
type markRecord struct {
	Seq uint64 `json:"seq"`
}

// auditServices runs the leader's audit work for one term: sealing,
// counting committed entries, exporting to the audit sink, sweeping
// expired credentials and auditing sign-in failures each minute. The
// leader series restart for the term and stop with it.
func (r *replica) auditServices(ctx context.Context) {
	if err := r.rt.Meter().Lead(catalog.ControlLeaderFamilies()...); err != nil {
		r.log.ErrorContext(ctx, "leader series", slog.String(catalog.KeyError, err.Error()))
	}
	defer func() { _ = r.rt.Meter().Unlead(catalog.ControlLeaderFamilies()...) }()
	done := make(chan struct{})
	go func() {
		defer close(done)
		r.exportLoop(ctx)
	}()
	r.wg.Go(func() { r.periodic(ctx, sealCheck, r.seal) })
	r.wg.Go(func() { r.periodic(ctx, sweepInterval, r.sweep) })
	r.wg.Go(func() { r.periodic(ctx, failuresInterval, r.auditFailures) })
	r.countEvents(ctx)
	<-done
}

// periodic runs fn every interval on the store clock until ctx ends.
func (r *replica) periodic(ctx context.Context, interval time.Duration, fn func(context.Context)) {
	t := r.clk.NewTimer(interval)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C():
			fn(ctx)
			t.Reset(interval)
		}
	}
}

// countEvents counts the audit entries committed this term in
// ruralz_control_audit_events_total by action and result.
func (r *replica) countEvents(ctx context.Context) {
	var counted uint64
	_ = r.store.View(func(v controlstore.View) {
		if es := v.AuditEntries(); len(es) > 0 {
			counted = es[len(es)-1].Seq
		} else if segs := v.AuditSegments(); len(segs) > 0 {
			counted = segs[len(segs)-1].LastSeq
		}
	})
	handles := map[[2]string]emit.Counter{}
	for {
		changed := r.store.Changed()
		var entries []controlstore.AuditEntry
		_ = r.store.View(func(v controlstore.View) { entries = v.AuditEntries() })
		for _, e := range entries {
			if e.Seq <= counted {
				continue
			}
			counted = e.Seq
			var a audit.Entry
			if json.Unmarshal(e.Data, &a) != nil || !slices.Contains(catalog.ControlAuditActions(), a.Action) {
				continue
			}
			key := [2]string{a.Action, a.Result}
			h, ok := handles[key]
			if !ok {
				var err error
				if h, err = r.rt.Meter().Counter(catalog.ControlAuditEventsTotal, a.Action, a.Result); err != nil {
					continue
				}
				handles[key] = h
			}
			h.Add(0, 1)
		}
		select {
		case <-ctx.Done():
			return
		case <-changed:
		}
	}
}

// seal seals the oldest unsealed entries into segments of at most 4 MiB
// while they reach that size or the oldest is an hour old.
func (r *replica) seal(ctx context.Context) {
	for ctx.Err() == nil {
		var entries []controlstore.AuditEntry
		var head controlstore.Digest
		_ = r.store.View(func(v controlstore.View) { entries, head = v.AuditEntries(), v.AuditHead() })
		if len(entries) == 0 {
			return
		}
		total, n := 0, 0
		for _, e := range entries {
			if total+len(e.Data)+segmentOverhead > controlstore.MaxAuditSegmentBytes {
				break
			}
			total += len(e.Data) + segmentOverhead
			n++
		}
		full := n < len(entries)
		if !full && r.clk.Now().Sub(entries[0].At) < sealAge {
			return
		}
		for n > 0 {
			seg := audit.Segment{Prev: rest.DigestText(head), FirstSeq: entries[0].Seq, LastSeq: entries[n-1].Seq}
			for _, e := range entries[:n] {
				seg.Entries = append(seg.Entries, audit.SealedEntry{Seq: e.Seq, Index: e.Index, At: e.At, Data: e.Data})
			}
			data, err := audit.EncodeSegment(seg)
			if err != nil {
				r.log.ErrorContext(ctx, "audit segment", slog.String(catalog.KeyError, err.Error()))
				return
			}
			if len(data) > controlstore.MaxAuditSegmentBytes {
				n--
				continue
			}
			obj := controlstore.Object{Kind: controlstore.KindAuditSegment, Format: audit.SegmentFormat, Data: data}
			if err := r.store.SealAudit(ctx, obj, seg.FirstSeq, seg.LastSeq); err != nil {
				if ctx.Err() == nil && !errors.Is(err, controlstore.ErrRejected) {
					r.log.WarnContext(ctx, "audit seal", slog.String(catalog.KeyError, err.Error()))
				}
				return
			}
			break
		}
		if !full {
			return
		}
	}
}

// sweep deletes expired sessions, API tokens and enrollment tokens, and
// the backup records the audit log no longer keeps entries of.
func (r *replica) sweep(ctx context.Context) {
	if _, err := r.access.Sweep(ctx); err != nil && ctx.Err() == nil {
		r.log.WarnContext(ctx, "credential sweep", slog.String(catalog.KeyError, err.Error()))
	}
	retention := time.Duration(r.cfg.Load().AuditRetentionDays()) * 24 * time.Hour
	if _, err := r.backups.Sweep(ctx, retention); err != nil && ctx.Err() == nil {
		r.log.WarnContext(ctx, "backup record sweep", slog.String(catalog.KeyError, err.Error()))
	}
}

// auditFailures commits one session.failed entry for the minute's
// sign-in failures.
func (r *replica) auditFailures(ctx context.Context) {
	n := r.rest.TakeFailures()
	if n == 0 {
		return
	}
	e, err := audit.Entry{
		Time: r.clk.Now(), Actor: audit.Actor{Kind: audit.ActorSystem, Name: r.id}, Action: audit.ActionSessionFailed,
		Target: strconv.Itoa(n) + " sign-in failures", Result: audit.ResultFailure,
	}.Encode()
	if err != nil {
		return
	}
	if _, err := r.store.Propose(ctx, controlstore.Proposal{Ops: []controlstore.Op{controlstore.AppendAudit{Entries: [][]byte{e}}}}); err != nil && ctx.Err() == nil {
		r.log.WarnContext(ctx, "sign-in failure audit", slog.String(catalog.KeyError, err.Error()))
	}
}

// exportLoop exports committed entries to the audit sink in order,
// batches of at most exportBatch, advancing the Raft-recorded high-water
// mark at most once per markInterval after each acknowledgment; a failed
// export retries with backoff, so the export lags and never drops. It
// keeps ruralz_control_audit_export_lag_entries: committed, not exported.
func (r *replica) exportLoop(ctx context.Context) {
	lag, err := r.rt.Meter().Gauge(catalog.ControlAuditExportLagEntries)
	if err != nil {
		return
	}
	var mark markRecord
	var markIdx uint64
	read := func() {
		_ = r.store.View(func(v controlstore.View) {
			if rec, ok := v.Record(bucketAudit, keyMark); ok {
				markIdx = rec.ModifyIndex
				_ = json.Unmarshal(rec.Value, &mark)
			}
		})
	}
	read()
	backoff := exportBackoff
	var lastMark time.Time
	for ctx.Err() == nil {
		changed := r.store.Changed()
		batch, last := r.pending(ctx, mark.Seq)
		lag.Set(int64(last - min(mark.Seq, last))) //nolint:gosec // G115: audit sequence numbers stay below 2^63.
		if len(batch) == 0 || r.exporter == nil {
			select {
			case <-ctx.Done():
				return
			case <-changed:
			}
			continue
		}
		if err := r.exporter.Export(ctx, batch); err != nil {
			if ctx.Err() != nil {
				return
			}
			r.log.WarnContext(ctx, "audit export failed", slog.String(catalog.KeyError, err.Error()))
			if r.wait(ctx, backoff) != nil {
				return
			}
			backoff = min(2*backoff, exportBackoffMax)
			continue
		}
		backoff = exportBackoff
		if wait := markInterval - r.clk.Since(lastMark); wait > 0 && !lastMark.IsZero() {
			if r.wait(ctx, wait) != nil {
				return
			}
		}
		next := markRecord{Seq: batch[len(batch)-1].Seq}
		value, _ := json.Marshal(next)
		cond := controlstore.Cond{Absent: markIdx == 0, Index: markIdx}
		res, err := r.store.Propose(ctx, controlstore.Proposal{Ops: []controlstore.Op{controlstore.Put{Bucket: bucketAudit, Key: keyMark, Value: value, Cond: cond}}})
		if err != nil {
			if ctx.Err() == nil {
				r.log.WarnContext(ctx, "audit export mark", slog.String(catalog.KeyError, err.Error()))
			}
			read()
			continue
		}
		mark, markIdx, lastMark = next, res.Index, r.clk.Now()
	}
}

// wait waits d on the store clock or until ctx ends.
func (r *replica) wait(ctx context.Context, d time.Duration) error {
	t := r.clk.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-t.C():
		return nil
	}
}

// pending returns up to exportBatch committed entries after mark, oldest
// first, from sealed segments too, and the newest committed sequence.
func (r *replica) pending(ctx context.Context, mark uint64) ([]auditexport.Record, uint64) {
	var entries []controlstore.AuditEntry
	var segments []controlstore.AuditSegment
	_ = r.store.View(func(v controlstore.View) { entries, segments = v.AuditEntries(), v.AuditSegments() })
	var last uint64
	if len(entries) > 0 {
		last = entries[len(entries)-1].Seq
	} else if len(segments) > 0 {
		last = segments[len(segments)-1].LastSeq
	}
	var out []auditexport.Record
	add := func(seq, index uint64, at time.Time, data []byte) bool {
		if seq <= mark {
			return true
		}
		var a audit.Entry
		_ = json.Unmarshal(data, &a)
		out = append(out, auditexport.Record{Seq: seq, Index: index, At: at, Action: a.Action, Result: a.Result, Data: data})
		return len(out) < exportBatch
	}
	for _, seg := range segments {
		if seg.LastSeq <= mark {
			continue
		}
		o, err := r.store.Content(ctx, seg.Digest)
		if err != nil {
			return out, last
		}
		content, err := audit.DecodeSegment(o.Data)
		if err != nil {
			return out, last
		}
		for _, e := range content.Entries {
			if !add(e.Seq, e.Index, e.At, e.Data) {
				return out, last
			}
		}
	}
	for _, e := range entries {
		if !add(e.Seq, e.Index, e.At, e.Data) {
			return out, last
		}
	}
	return out, last
}
