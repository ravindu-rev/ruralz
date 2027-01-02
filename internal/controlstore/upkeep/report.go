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
	"github.com/ravindu-rev/ruralz/internal/errcode"
	"github.com/ravindu-rev/ruralz/internal/telemetry/catalog"
)

// Answer is the leader's side of a status request of another replica, or of
// this one: a replica's own report, a request that a relay made of it, how far
// the leader is, or a kind that StatusHandler serves. A replica that does not
// lead names the leader it knows.
func (k *Keeper) Answer(ctx context.Context, from controlstore.PeerIdentity, req controlstore.StatusRequest) controlstore.StatusResponse {
	replica := from.Role == controlstore.RoleReplica
	switch req.Kind {
	case controlstore.StatusReplica:
		if req.Replica != nil {
			// The replica that reports waits no longer for what the report
			// commits.
			ctx, cancel := context.WithTimeout(ctx, controlstore.SilenceLimit)
			defer cancel()
			return k.report(ctx, from, *req.Replica)
		}
	case controlstore.StatusRelayed:
		if replica {
			return k.answerRelayed(ctx, req.Payload)
		}
	case controlstore.StatusPosition:
		if replica {
			return k.position()
		}
	case "":
	default:
		return k.serveStatus(ctx, from, req.Kind, req.Payload)
	}
	return controlstore.StatusResponse{Detail: fmt.Sprintf("malformed status request of kind %q", req.Kind)}
}

// position answers how far this replica is as the leader, which has applied
// every entry that the deployment committed before it led.
func (k *Keeper) position() controlstore.StatusResponse {
	if err := k.cfg.CheckLeader(); err != nil {
		return redirect(err)
	}
	var p controlstore.Position
	k.machine.View(func(v controlstore.View) { p = v.Position() })
	payload, err := json.Marshal(p)
	if err != nil {
		return controlstore.StatusResponse{Code: controlstore.CodeNoLeader, Detail: err.Error()}
	}
	return controlstore.StatusResponse{Accepted: true, Payload: payload}
}

// answerRelayed answers a request that a replica passed on for a relay, as the
// relay's own. It takes nothing of a relay that is not on record, and a report
// only for the relay itself, which says its release and its progress: the rest
// of it is what the record says.
func (k *Keeper) answerRelayed(ctx context.Context, payload json.RawMessage) controlstore.StatusResponse {
	var r controlstore.RelayedRequest
	if err := json.Unmarshal(payload, &r); err != nil {
		return controlstore.StatusResponse{Code: controlstore.CodeNoLeader, Detail: fmt.Sprintf("a malformed request of a relay: %v", err)}
	}
	if err := k.cfg.CheckLeader(); err != nil {
		return redirect(err)
	}
	var relay controlstore.Relay
	var known bool
	k.machine.View(func(v controlstore.View) { relay, known = v.Relay(r.Relay) })
	if !known {
		return controlstore.StatusResponse{Code: controlstore.CodeNoLeader, Detail: fmt.Sprintf("no relay %s is on record", r.Relay)}
	}
	if r.Request.Replica != nil {
		st := *r.Request.Replica
		st.ServerID, st.Address, st.SnapshotIndex = relay.ServerID, relay.Address, 0
		r.Request.Replica = &st
	}
	return k.Answer(ctx, controlstore.PeerIdentity{Role: controlstore.RoleRelay, ServerID: relay.ServerID}, r.Request)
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
	relays  []controlstore.ServerID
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
		st.members, st.relays = v.MemberIDs(), v.RelayIDs()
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

// Refusal returns why the leader refuses a status report from a replica or a
// relay of the product version binary now, or "".
func (k *Keeper) Refusal(binary string) string { return k.standing().refusal(binary) }

// report is the leader's side of the own report of a replica or a relay: the
// driver does what a replica's means for the membership, which a relay never
// has a part in, a binary newer than the Control Store version allows is refused
// with RZ-CP-021, and a changed binary version or a snapshot reaching the last
// version-advance entry is committed.
func (k *Keeper) report(ctx context.Context, from controlstore.PeerIdentity, st controlstore.ReplicaStatus) controlstore.StatusResponse {
	if from.ServerID != st.ServerID {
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
	if k.cfg.Admit != nil && from.Role == controlstore.RoleReplica {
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
		return refusal(err)
	}
	return controlstore.StatusResponse{Accepted: true, Payload: out}
}

// refusal answers a request with the error of the StatusHandler: its code, whether the
// handler gave it one or it is the Control Store's own, and its text without that
// code.
func refusal(err error) controlstore.StatusResponse {
	code, coded := errcode.CodeOf(err)
	if !coded {
		code = controlstore.CodeOf(err)
	}
	return controlstore.StatusResponse{Code: code, Detail: strings.TrimPrefix(err.Error(), code+": ")}
}

// ClearReports forgets the live reports: those a previous term received are
// stale, and a term collects its own.
func (k *Keeper) ClearReports() {
	k.mu.Lock()
	defer k.mu.Unlock()
	clear(k.live)
}

// LiveReports returns, on the leader, the newest report this term of
// every member, pending member and relay, ordered by server ID, so a replica
// whose process configuration differs shows; a follower receives none.
func (k *Keeper) LiveReports() []controlstore.LiveReport {
	if k.cfg.CheckLeader() != nil {
		return nil
	}
	known := map[controlstore.ServerID]bool{}
	k.machine.View(func(v controlstore.View) {
		for _, id := range slices.Concat(v.MemberIDs(), v.RelayIDs()) {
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
