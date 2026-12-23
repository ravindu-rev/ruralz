// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

// Package fleet is the vocabulary the parts of Ruralz Control share
// (docs/architecture/04-control-plane-and-gitops.md "Bundle, Revision and
// Rollout lifecycle" and "Control Stream"): the Control Store records one
// part writes and another reads, from a commit's build through its
// promotion and Rollout to the assignment each Node is served, and the
// interfaces by which the leader's parts learn what Nodes report and which
// revocations stand.
//
// The Git source and builder write definitions, builds, Revision records
// and their signatures; the Rollout engine promotions, Rollouts, plans,
// deliveries, quarantines, re-deliveries and Node counts; the Control
// Stream servers Nodes and Enrollment tokens. Every record is JSON under a
// bucket this package names. A record names only what its reader needs to
// act on committed state alone, so any replica serves its Nodes the same
// answer and a new leader continues where the last one stopped. A CRD
// source writes the object set it took last, and hands builds and
// definitions to the Git source's code.
package fleet

import (
	"bytes"
	"encoding/json"
	"fmt"

	"github.com/ravindu-rev/ruralz/internal/controlstore"
)

// Buckets of the Control Store, each with its keys.
const (
	// BucketEnvironments and BucketClusters hold the applied definitions,
	// an Environment and a Cluster, by name.
	BucketEnvironments = "environments"
	BucketClusters     = "clusters"
	// BucketDefinitions holds a Definitions record per kind of source that
	// defines Environments and Clusters, by the SourceKind.
	BucketDefinitions = "definitions"
	// BucketCRDSources holds the ObjectSet last taken of each Kubernetes
	// namespace a CRD source reads, by ObjectSetKey(namespace).
	BucketCRDSources = "crd-sources"
	// BucketBuilds holds a Build per attempt, by Key(Environment, ID).
	BucketBuilds = "builds"
	// BucketGitSources holds a GitSource per tracked branch, and
	// BucketWriteBacks a WriteBack per commit the Bundle editor made, by
	// commit ID.
	BucketGitSources = "git-sources"
	BucketWriteBacks = "write-backs"
	// BucketRevisionSignatures holds the signed Revision record of each
	// recorded Revision, a signed.Envelope, by Key(Environment, digest).
	BucketRevisionSignatures = "revision-signatures"
	// BucketTombstones holds a Tombstone per Revision that stopped being a
	// rollback target, by Key(Environment, digest).
	BucketTombstones = "tombstones"
	// BucketPromotions holds a Promotion by ID.
	BucketPromotions = "promotions"
	// BucketRollouts holds a Rollout by Key(Cluster, ID).
	BucketRollouts = "rollouts"
	// BucketRolloutAcks holds the ACK bitmaps of a Rollout by Key(Cluster,
	// Rollout ID).
	BucketRolloutAcks = "rollout-acks"
	// BucketDeliveries holds a Delivery by Cluster.
	BucketDeliveries = "deliveries"
	// BucketQuarantine holds a Quarantine by Key(Cluster, node.id).
	BucketQuarantine = "quarantine"
	// BucketRedeliveries holds a Redelivery by Key(Cluster, node.id).
	BucketRedeliveries = "redeliveries"
	// BucketNodeCounts holds a Cluster's published NodeCount by name.
	BucketNodeCounts = "node-counts"
	// BucketQualifications holds what qualified a Node for its Cluster's
	// Node count by Key(Cluster, node.id).
	BucketQualifications = "node-qualifications"
	// BucketTampering holds the last re-hash failure the Rollout engine
	// acted on for a Node, by Key(Cluster, node.id).
	BucketTampering = "tampering"
	// BucketNodes holds an enrolled Node by node.id, revoked ones
	// included.
	BucketNodes = "nodes"
)

// Key joins the parts of a record's key. Cluster and Environment names,
// digests, node.ids and ULIDs hold no slash.
func Key(parent, name string) string { return parent + "/" + name }

// Under is the prefix of the keys Key(parent, ...) returns.
func Under(parent string) string { return parent + "/" }

// Get returns the record at key of bucket, with its modify index for a
// precondition; false when there is none.
func Get[T any](v controlstore.View, bucket, key string) (T, uint64, bool, error) {
	var out T
	r, ok := v.Record(bucket, key)
	if !ok {
		return out, 0, false, nil
	}
	if err := json.Unmarshal(r.Value, &out); err != nil {
		return out, 0, false, fmt.Errorf("fleet: record %s/%s: %w", bucket, key, err)
	}
	return out, r.ModifyIndex, true, nil
}

// List returns the records of bucket whose keys start with prefix, in key
// order.
func List[T any](v controlstore.View, bucket, prefix string) ([]T, error) {
	var out []T
	var failed error
	v.Records(bucket, prefix, func(r controlstore.Record) bool {
		var rec T
		if err := json.Unmarshal(r.Value, &rec); err != nil {
			failed = fmt.Errorf("fleet: record %s/%s: %w", bucket, r.Key, err)
			return false
		}
		out = append(out, rec)
		return true
	})
	return out, failed
}

// Put returns the op that writes rec at key of bucket under cond, naming
// the content objects rec references.
func Put(bucket, key string, rec any, cond controlstore.Cond, refs ...controlstore.Digest) (controlstore.Put, error) {
	b, err := Encode(rec)
	if err != nil {
		return controlstore.Put{}, fmt.Errorf("fleet: encode %s/%s: %w", bucket, key, err)
	}
	return controlstore.Put{Bucket: bucket, Key: key, Value: b, Refs: refs, Cond: cond}, nil
}

// Encode returns the JSON of a record, which keeps <, > and & where
// json.Marshal writes six bytes for each: diagnostics stay as ruralz prints
// them, and text cut to a length stays within it.
func Encode(rec any) ([]byte, error) {
	var b bytes.Buffer
	enc := json.NewEncoder(&b)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(rec); err != nil {
		return nil, err
	}
	return bytes.TrimSuffix(b.Bytes(), []byte("\n")), nil
}

// Unchanged is the precondition that a record is still as Get returned it:
// absent for index zero, else at that modify index.
func Unchanged(index uint64) controlstore.Cond {
	if index == 0 {
		return controlstore.Cond{Absent: true}
	}
	return controlstore.Cond{Index: index}
}
