// Copyright 2027 Revington
// SPDX-License-Identifier: Apache-2.0

package join

import (
	"context"
	"errors"
	"fmt"
	"slices"

	"github.com/ravindu-rev/ruralz/internal/controlstore"
	"github.com/ravindu-rev/ruralz/internal/errcode"
)

// allowAttempts is how often Allow reads the record of the relay again after
// another write changed it (target).
const allowAttempts = 3

// AllowOptions describe which Clusters a regional relay may serve from now on.
type AllowOptions struct {
	// ID is the server ID of the relay.
	ID controlstore.ServerID
	// Clusters take the place of those of the relay's record.
	Clusters []string
	// Defined refuses a Cluster that the deployment does not know; nil refuses
	// none. It is not asked for one that the record has already: a relay keeps a
	// Cluster whose definition is gone, as its Nodes are still there.
	Defined func(v controlstore.View, cluster string) error
	// Audit builds the audit entry of the change from the Clusters before and after
	// it; nil commits none.
	Audit func(before, after []string) ([]byte, error)
}

// Allow changes the record of a relay so that it may serve the Clusters of o and no
// other, with the audit entry in the same entry, and returns the Clusters before and
// after. The leader and the feeds go by the record, so the relay needs neither another
// join nor a restart. A relay that is to keep its Clusters leaves the record and the
// audit log as they are. One that is not on record is controlstore.ErrNotFound.
func (j *Joiner) Allow(ctx context.Context, o AllowOptions) (before, after []string, err error) {
	if j.ask == nil {
		return nil, nil, errcode.Errorf(codeInvalid, "the regional relay is %s", controlstore.RelayMilestone().Tag())
	}
	if err := controlstore.CheckRelayClusters(o.Clusters); err != nil {
		return nil, nil, errcode.Errorf(codeInvalid, "clusters: %v", err)
	}
	after = slices.Sorted(slices.Values(o.Clusters))
	for range allowAttempts {
		if before, err = j.allow(ctx, o, after); !errors.Is(err, controlstore.ErrRejected) {
			break
		}
	}
	if err != nil {
		return nil, nil, err
	}
	return before, after, nil
}

// allow changes the record as it is now, and returns the Clusters that it had. It fails
// with controlstore.ErrRejected when another write came first.
func (j *Joiner) allow(ctx context.Context, o AllowOptions, clusters []string) ([]string, error) {
	var relay controlstore.Relay
	var index uint64
	var refusal error
	if err := j.store.View(func(v controlstore.View) {
		known := false
		if relay, known = v.Relay(o.ID); !known {
			refusal = fmt.Errorf("%w: regional relay %s", controlstore.ErrNotFound, o.ID)
			return
		}
		record, _ := v.Record(controlstore.BucketRelays, string(o.ID))
		index = record.ModifyIndex
		for _, c := range clusters {
			if o.Defined != nil && !relay.Serves(c) && refusal == nil {
				refusal = o.Defined(v, c)
			}
		}
	}); err != nil {
		return nil, err
	}
	before := slices.Sorted(slices.Values(relay.Clusters))
	if refusal != nil || slices.Equal(before, clusters) {
		return before, refusal
	}
	relay.Clusters = clusters
	change, err := relay.Change(index)
	if err != nil {
		return nil, err
	}
	ops := []controlstore.Op{change}
	if o.Audit != nil {
		entry, err := o.Audit(before, clusters)
		if err != nil {
			return nil, err
		}
		ops = append(ops, controlstore.AppendAudit{Entries: [][]byte{entry}})
	}
	if _, err := j.store.Propose(ctx, controlstore.Proposal{Ops: ops}); err != nil {
		return nil, fmt.Errorf("join: the Clusters of relay %s: %w", o.ID, err)
	}
	return before, nil
}
