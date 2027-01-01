// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package stream

import (
	"context"
	"crypto/ecdsa"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"github.com/ravindu-rev/ruralz/internal/control/audit"
	"github.com/ravindu-rev/ruralz/internal/control/backup"
	"github.com/ravindu-rev/ruralz/internal/control/keys"
	"github.com/ravindu-rev/ruralz/internal/controlstore"
	"github.com/ravindu-rev/ruralz/internal/controlstream"
	"github.com/ravindu-rev/ruralz/internal/errcode"
	"github.com/ravindu-rev/ruralz/internal/signed"
	"github.com/ravindu-rev/ruralz/internal/telemetry/catalog"
)

// retireRetry spaces the attempts to commit a retirement record a Node
// presented (target).
const retireRetry = 5 * time.Second

// presented is a retirement record on its way to the leader, with the Node
// whose Hello held it; none for a record the replica kept over a restart.
type presented struct {
	Record signed.Envelope `json:"record"`
	NodeID string          `json:"nodeId,omitempty"`
	Source string          `json:"source,omitempty"`
}

// OwnRetirement reports whether a retirement record names the deployment of
// a view and one of its trust roots signed it. The cheap comparison comes
// first, since every Node of a restored deployment presents the records of
// its predecessors.
func OwnRetirement(v controlstore.View, env signed.Envelope) (bool, error) {
	var claimed signed.RetirementRecord
	if json.Unmarshal(env.Payload, &claimed) != nil {
		return false, nil //nolint:nilerr // what does not read names no deployment.
	}
	if own, err := names(v, claimed); !own || err != nil {
		return false, err
	}
	chain, _, err := keys.RootChainOf(v)
	if err != nil {
		return false, err
	}
	roots := make(map[string]*ecdsa.PublicKey, len(chain.Roots))
	for _, r := range chain.Roots {
		pub, err := signed.ParsePublicKey(r.PublicKey)
		if err != nil {
			return false, fmt.Errorf("stream: trust root %s: %w", r.KeyID, err)
		}
		roots[r.KeyID] = pub
	}
	var rec signed.RetirementRecord
	return signed.Open(env, roots, &rec) == nil && rec.Validate() == nil, nil
}

// present checks the retirement records of a Hello. One that names this
// deployment ends its service at once, on this replica, and on every other
// as soon as the leader committed it. The leader is given it only once
// Options.OnRetired heard of it: this replica learns of a committed record
// from its Control Store too, and would retire without that call.
func (s *Service) present(records []signed.Envelope, node, source string) error {
	var own *signed.Envelope
	var readErr error
	if err := s.o.Store.View(func(v controlstore.View) {
		for i := range records {
			var is bool
			if is, readErr = OwnRetirement(v, records[i]); is || readErr != nil {
				if is {
					own = &records[i]
				}
				return
			}
		}
	}); err != nil {
		return coded(err)
	}
	if readErr != nil {
		return readErr
	}
	if own == nil {
		return nil
	}
	s.retire(own)
	select {
	case s.presented <- presented{Record: *own, NodeID: node, Source: source}:
	default:
	}
	return errcode.Wrap(controlstream.CodeNoLeader, errRetired)
}

// retire stops serving Nodes for good: a deployment restored from this
// one's backup took its place. record is the verified record a Node
// presented, nil for the one the Control Store holds; Options.OnRetired
// hears of a presented one before the streams end. Nodes present the record
// at the same time, and Options.OnRetired hears of the first one alone:
// every call returns only once that one is kept.
func (s *Service) retire(record *signed.Envelope) {
	if s.retired.Swap(true) {
		<-s.kept
		return
	}
	// A panic on the way leaves neither the others waiting nor a stream open.
	defer func() {
		close(s.kept)
		for _, x := range s.all() {
			x.end(errcode.Wrap(controlstream.CodeNoLeader, errRetired))
		}
	}()
	s.log.Error("a retirement record names this deployment: it serves no Node any more", slog.String(catalog.KeyServerID, string(s.o.Store.ServerID())))
	if record != nil && s.o.OnRetired != nil {
		s.o.OnRetired(*record)
	}
}

// forwardRetirement has the leader commit a presented or kept retirement
// record, until this replica's Control Store holds it. A deployment without
// a leader may never take it, so a refusal is logged once.
func (s *Service) forwardRetirement(ctx context.Context) {
	var p presented
	select {
	case p = <-s.presented:
	case <-ctx.Done():
		return
	}
	retry := s.clk.NewTimer(retireRetry)
	defer retry.Stop()
	logged := ""
	for !s.holdsRetirement() {
		var a refusal
		err := s.ask(ctx, kindRetired, p, &a)
		if err == nil {
			err = a.err()
		}
		if ctx.Err() != nil {
			return
		}
		if err != nil && err.Error() != logged {
			logged = err.Error()
			s.log.WarnContext(ctx, "the leader did not take a retirement record", slog.String(catalog.KeyError, logged))
		}
		retry.Reset(retireRetry)
		select {
		case <-retry.C():
		case <-ctx.Done():
			return
		}
	}
}

// holdsRetirement reports whether this replica's Control Store holds the
// retirement record of its deployment.
func (s *Service) holdsRetirement() bool {
	held := false
	_ = s.o.Store.View(func(v controlstore.View) { held, _ = Retired(v) })
	return held
}

// retired answers a replica's retirement record on the leader: it verifies
// it again and commits it with its audit entry, once. It answers after the
// leader's own replica retired too, as another replica may have learned of
// the record first.
func (t *term) retired(ctx context.Context, from controlstore.PeerIdentity, payload json.RawMessage) (any, error) {
	var p presented
	if err := json.Unmarshal(payload, &p); err != nil {
		return nil, fmt.Errorf("stream: a retirement record: %w", err)
	}
	var own, known bool
	var epoch uint64
	var readErr error
	if err := t.s.o.Store.View(func(v controlstore.View) {
		epoch = v.Epoch()
		if known, readErr = Retired(v); known || readErr != nil {
			return
		}
		own, readErr = OwnRetirement(v, p.Record)
	}); err != nil {
		return nil, err
	}
	switch {
	case readErr != nil:
		return nil, readErr
	case known:
		return refusal{}, nil
	case !own:
		return refuse(errcode.Errorf(controlstream.CodeIdentity, "the retirement record names another deployment")), nil
	}
	raw, err := json.Marshal(p.Record)
	if err != nil {
		return nil, err
	}
	actor, by := audit.Actor{Kind: audit.ActorNode, Name: p.NodeID}, "presented by node "+p.NodeID
	if p.NodeID == "" {
		actor, by = audit.Actor{Kind: audit.ActorReplica, Name: string(from.ServerID)}, "kept by replica "+string(from.ServerID)
	}
	entry, err := audit.Entry{
		Time: t.s.clk.Now().UTC(), Actor: actor, Action: audit.ActionTrustPolicyChanged,
		Target: "retirement record of this deployment, " + by, Source: p.Source, Result: audit.ResultSuccess,
	}.Encode()
	if err != nil {
		return nil, err
	}
	if _, err := t.s.o.Store.Propose(ctx, controlstore.Proposal{Ops: []controlstore.Op{
		controlstore.Put{Bucket: backup.BucketRecovery, Key: backup.RetiredKey(epoch), Value: raw, Cond: controlstore.Cond{Absent: true}},
		controlstore.AppendAudit{Entries: [][]byte{entry}},
	}}); err != nil && !errors.Is(err, controlstore.ErrRejected) {
		return nil, err
	}
	// A rejected entry met the record another replica brought.
	return refusal{}, nil
}
