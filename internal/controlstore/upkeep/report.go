// Copyright 2027 Revington
// SPDX-License-Identifier: Apache-2.0

package upkeep

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"strings"

	"github.com/ravindu-rev/ruralz/internal/controlstore"
	"github.com/ravindu-rev/ruralz/internal/telemetry/catalog"
)

// Answer is the leader's side of a status request of another replica, or of
// this one: a replica's own report, or a kind that StatusHandler serves. A
// replica that does not lead names the leader it knows.
func (k *Keeper) Answer(ctx context.Context, from controlstore.PeerIdentity, req controlstore.StatusRequest) controlstore.StatusResponse {
	switch {
	case req.Kind == controlstore.StatusReplica && req.Replica != nil:
		// The replica that reports waits no longer for what the report
		// commits.
		ctx, cancel := context.WithTimeout(ctx, controlstore.SilenceLimit)
		defer cancel()
		return k.report(ctx, from.ServerID, *req.Replica)
	case req.Kind != "" && req.Kind != controlstore.StatusReplica:
		return k.serveStatus(ctx, from, req.Kind, req.Payload)
	default:
		return controlstore.StatusResponse{Detail: fmt.Sprintf("malformed status request of kind %q", req.Kind)}
	}
}

// redirect answers a request that reached a replica that does not lead.
func redirect(err error) controlstore.StatusResponse {
	resp := controlstore.StatusResponse{Detail: "not the leader"}
	var e *controlstore.Error
	if errors.As(err, &e) {
		resp.Leader = e.Leader()
	}
	return resp
}

// standing is what committed state says that a status report is judged by.
type standing struct {
	version controlstore.Version
	set     bool
	last    *controlstore.VersionAdvance
	members []controlstore.ServerID
	reports map[controlstore.ServerID]controlstore.ReplicaReport
}

// standing reads the committed state.
func (k *Keeper) standing() standing {
	var st standing
	k.machine.View(func(v controlstore.View) {
		st.version, st.set = v.Version()
		if a, ok := v.LastAdvance(); ok {
			st.last = &a
		}
		st.members = v.MemberIDs()
		st.reports = v.Reports()
	})
	return st
}

// refusal returns why the leader refuses a report from binary, or "".
func (s standing) refusal(binary string) string {
	if !s.set {
		return ""
	}
	return controlstore.ReportRefusal(s.version, binary, s.last, s.members, s.reports)
}

// Refusal returns why the leader refuses a status report from a replica of
// the product version binary now, or "".
func (k *Keeper) Refusal(binary string) string { return k.standing().refusal(binary) }

// report is the leader's side of a replica's own report: the driver does
// what it means for the membership, a binary newer than the Control Store
// version allows is refused with RZ-CP-021, and a changed binary version or
// a snapshot reaching the last version-advance entry is committed.
func (k *Keeper) report(ctx context.Context, from controlstore.ServerID, st controlstore.ReplicaStatus) controlstore.StatusResponse {
	if from != st.ServerID {
		return controlstore.StatusResponse{Detail: "a replica reports only its own status"}
	}
	if err := k.cfg.CheckLeader(); err != nil {
		return redirect(err)
	}
	if _, err := controlstore.ParseVersion(st.BinaryVersion); err != nil {
		return controlstore.StatusResponse{Code: controlstore.CodeFinalize, Detail: err.Error()}
	}
	at := k.clk.Now()
	k.mu.Lock()
	k.live[st.ServerID] = controlstore.LiveReport{
		ServerID: st.ServerID, Address: st.Address, BinaryVersion: st.BinaryVersion, AppliedIndex: st.AppliedIndex,
		SnapshotIndex: st.SnapshotIndex, ConfigDigest: st.ConfigDigest, At: at,
	}
	k.mu.Unlock()
	now := k.standing()
	if k.cfg.Admit != nil {
		k.cfg.Admit(ctx, st)
	}
	if !now.set {
		return controlstore.StatusResponse{Accepted: true}
	}
	if refusal := now.refusal(st.BinaryVersion); refusal != "" {
		return controlstore.StatusResponse{Code: controlstore.CodeFinalize, Detail: refusal}
	}
	committed, had := now.reports[st.ServerID]
	crossing := now.last != nil && st.SnapshotIndex >= now.last.Index &&
		(committed.SnapshotIndex < now.last.Index || committed.SnapshotSince.IsZero())
	if !had || committed.BinaryVersion != st.BinaryVersion || crossing {
		op := controlstore.Report{ServerID: st.ServerID, BinaryVersion: st.BinaryVersion, SnapshotIndex: st.SnapshotIndex}
		if _, err := k.cfg.Commit(ctx, controlstore.Proposal{Ops: []controlstore.Op{op}}); err != nil {
			k.log.WarnContext(ctx, "commit a status report", slog.String(catalog.KeyError, err.Error()))
		}
	}
	return controlstore.StatusResponse{Accepted: true}
}

// serveStatus serves a status request of an embedder's kind on the leader.
func (k *Keeper) serveStatus(ctx context.Context, from controlstore.PeerIdentity, kind string, payload json.RawMessage) controlstore.StatusResponse {
	if err := k.cfg.CheckLeader(); err != nil {
		return redirect(err)
	}
	if k.cfg.StatusHandler == nil {
		return controlstore.StatusResponse{Code: controlstore.CodeNoLeader, Detail: fmt.Sprintf("no handler for status kind %q", kind)}
	}
	out, err := k.cfg.StatusHandler(ctx, from, kind, payload)
	if err != nil {
		return controlstore.StatusResponse{Code: controlstore.CodeOf(err), Detail: err.Error()}
	}
	return controlstore.StatusResponse{Accepted: true, Payload: out}
}

// ClearReports forgets the live reports: those a previous term received are
// stale, and a term collects its own.
func (k *Keeper) ClearReports() {
	k.mu.Lock()
	defer k.mu.Unlock()
	clear(k.live)
}

// LiveReports returns, on the leader, the newest report this term of
// every member and pending member, ordered by server ID, so a replica
// whose process configuration differs shows; a follower receives none.
func (k *Keeper) LiveReports() []controlstore.LiveReport {
	if k.cfg.CheckLeader() != nil {
		return nil
	}
	known := map[controlstore.ServerID]bool{}
	k.machine.View(func(v controlstore.View) {
		for _, id := range v.MemberIDs() {
			known[id] = true
		}
		for _, p := range v.Pending() {
			known[p.ServerID] = true
		}
	})
	k.mu.Lock()
	defer k.mu.Unlock()
	out := make([]controlstore.LiveReport, 0, len(k.live))
	for id, r := range k.live {
		if known[id] {
			out = append(out, r)
		}
	}
	slices.SortFunc(out, func(a, b controlstore.LiveReport) int { return strings.Compare(string(a.ServerID), string(b.ServerID)) })
	return out
}
