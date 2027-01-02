// Copyright 2027 Revington
// SPDX-License-Identifier: Apache-2.0

package upkeep

import (
	"context"
	"fmt"

	"github.com/ravindu-rev/ruralz/internal/controlstore"
)

// RemoveRelay takes a relay off the record and revokes its server ID, with its
// peer certificate and its last report, in one entry that also commits audit
// (docs/architecture/04-control-plane-and-gitops.md "The regional relay"). No
// majority depends on a relay, so the rules of a voter's removal do not hold.
func (k *Keeper) RemoveRelay(ctx context.Context, id controlstore.ServerID, audit []byte) error {
	if err := k.cfg.Check(); err != nil {
		return err
	}
	if err := id.Validate(); err != nil {
		return err
	}
	if err := k.cfg.CheckLeader(); err != nil {
		return err
	}
	var rec controlstore.Record
	var known bool
	k.machine.View(func(v controlstore.View) { rec, known = v.Record(controlstore.BucketRelays, string(id)) })
	if !known {
		return fmt.Errorf("%w: no relay %s is on record", controlstore.ErrNotFound, id)
	}
	ops := []controlstore.Op{
		controlstore.Delete{Bucket: rec.Bucket, Key: rec.Key, Cond: controlstore.Cond{Index: rec.ModifyIndex}},
		controlstore.RevokePeer{ServerID: id},
	}
	if len(audit) > 0 {
		ops = append(ops, controlstore.AppendAudit{Entries: [][]byte{audit}})
	}
	_, err := k.cfg.Commit(ctx, controlstore.Proposal{Ops: ops})
	return err
}
