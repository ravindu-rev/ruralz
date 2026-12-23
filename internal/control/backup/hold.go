// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package backup

import (
	"encoding/json"
	"time"

	"github.com/ravindu-rev/ruralz/internal/controlstore"
)

// HoldReasonRebuild is the reason of the hold that the first serve of an
// empty Control Store starts under bootstrap.restoreHold, as in a rebuild
// from Git.
const HoldReasonRebuild = "rebuild"

// RebuildHoldOp returns the op that starts the restore hold of a first
// serve at a time. The serve commits it in the entry of its bootstrap
// credential, so nothing can be signed, and nothing delivered, before the
// hold.
func RebuildHoldOp(at time.Time) (controlstore.Op, error) {
	b, err := json.Marshal(Hold{Since: at.UTC(), Reason: HoldReasonRebuild})
	if err != nil {
		return nil, err
	}
	return controlstore.Put{Bucket: BucketRecovery, Key: KeyHold, Value: b, Cond: controlstore.Cond{Absent: true}}, nil
}

// ConfirmOp returns the restore hold of a view and the op that ends it,
// which is rejected once another confirmation did; false without a hold.
func ConfirmOp(v controlstore.View) (Hold, controlstore.Op, bool, error) {
	rec, err := RecoveryOf(v)
	if err != nil || rec.Hold == nil {
		return Hold{}, nil, false, err
	}
	r, _ := v.Record(BucketRecovery, KeyHold)
	return *rec.Hold, controlstore.Delete{Bucket: BucketRecovery, Key: KeyHold, Cond: controlstore.Cond{Index: r.ModifyIndex}}, true, nil
}
