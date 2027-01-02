// Copyright 2027 Revington
// SPDX-License-Identifier: Apache-2.0

package regional

import (
	"bytes"
	"encoding/json"
	"fmt"
	"strings"

	"github.com/ravindu-rev/ruralz/internal/control/backup"
	"github.com/ravindu-rev/ruralz/internal/control/fleet"
	"github.com/ravindu-rev/ruralz/internal/controlstore"
)

// reach says whose a record is, and with that which relays get it.
type reach uint8

// The reaches.
const (
	// nobody: no relay gets a record of the bucket.
	nobody reach = iota
	// everybody: every relay does.
	everybody
	// itself: the key is the server ID of a relay, which alone does.
	itself
	// byCluster: the key is the name of a Cluster, or begins with it and a
	// slash.
	byCluster
	// byEnvironment: the key begins with the name of an Environment and a slash.
	byEnvironment
	// byValue: the key does not say of which Cluster the record is, but its
	// field cluster does.
	byValue
)

// rule is what relays get of the records of a bucket.
type rule struct {
	bucket string
	reach  reach
	// key limits the rule to the record at it or, when it ends with a slash, to
	// the records under it; "" is the whole bucket. What no rule of a bucket
	// covers reaches nobody.
	key string
	// fields are the fields of a record that a relay gets, and withheld the
	// others, so that both together are all that there are. Without fields the
	// record is signed as it is, and goes whole.
	fields, withheld []string
	// content is true where the objects that a record references are for Nodes.
	content bool
}

// rules is the one list of what a relay may see of the records of the Control
// Store (docs/architecture/04-control-plane-and-gitops.md "What a relay sees").
// It has every bucket there is, those that reach nobody too, and every field of
// what reaches somebody, so that whoever adds one has to decide.
func rules() []rule {
	return []rule{
		// What the Nodes of a Cluster are served, and who they are.
		{bucket: fleet.BucketClusters, reach: byCluster, fields: []string{"name", "spec"}, withheld: []string{"source", "at"}},
		{bucket: fleet.BucketDeliveries, reach: byCluster, content: true, fields: []string{
			"cluster", "environment", "epoch", "target", "base", "rollout", "plan", "batches", "dispatched",
		}},
		{bucket: fleet.BucketQuarantine, reach: byCluster, fields: []string{"nodeId", "cluster", "epoch", "seq"}, withheld: []string{"reason", "detail", "at", "by"}},
		{bucket: fleet.BucketRedeliveries, reach: byCluster, fields: []string{"nodeId", "cluster", "at"}, withheld: []string{"by"}},
		{bucket: fleet.BucketNodeCounts, reach: byCluster, fields: []string{"cluster", "count"}, withheld: []string{"at"}},
		{
			bucket: fleet.BucketNodes, reach: byValue,
			fields:   []string{"id", "cluster", "environment", "serials", "notAfter", "revokedAt"},
			withheld: []string{"admission", "enrolledAt", "key", "certificate", "asked"},
		},
		{bucket: "revocation-feeds", reach: byCluster, fields: []string{
			"cluster", "epoch", "sequence", "mark", "horizon", "generation", "rewrites",
		}, withheld: []string{"leftover"}},
		{bucket: "revocations", reach: byCluster, fields: []string{"entry", "at"}, withheld: []string{"reason", "by"}},

		// What an Environment of these Clusters recorded.
		{bucket: fleet.BucketRevisionSignatures, reach: byEnvironment},

		// What every Node trusts Ruralz Control by, and what ends that trust. The
		// revocation list of a restore is one signed object for all Nodes.
		{bucket: backup.BucketRecovery, key: backup.KeyHold, reach: everybody, fields: []string{"since", "reason"}},
		{
			bucket: backup.BucketRecovery, key: backup.KeyRestore, reach: everybody,
			fields:   []string{"at", "retiredStoreEpoch", "storeEpoch", "revocationList"},
			withheld: []string{"backup", "backupIndex"},
		},
		{bucket: backup.BucketRecovery, key: backup.PrefixRetired, reach: everybody},
		{bucket: "trust", key: "root-chain", reach: everybody, fields: []string{"chain", "links"}},
		{bucket: "pki", key: "ca/node", reach: everybody, fields: []string{"certificate"}},
		{bucket: "pki", key: "ca/server", reach: everybody, fields: []string{"certificate"}},
		{bucket: "pki", key: "ca/peer", reach: everybody, fields: []string{"certificate"}},

		// What the deployment has on record of the relay.
		{bucket: controlstore.BucketRelays, reach: itself, fields: []string{"serverId", "address", "clusters", "joinedAt"}},

		// The rest is for the replicas, and for people.
		{bucket: fleet.BucketEnvironments},
		{bucket: fleet.BucketDefinitions},
		{bucket: fleet.BucketCRDSources},
		{bucket: fleet.BucketBuilds},
		{bucket: fleet.BucketGitSources},
		{bucket: fleet.BucketWriteBacks},
		{bucket: fleet.BucketTombstones},
		{bucket: fleet.BucketPromotions},
		{bucket: fleet.BucketRollouts},
		{bucket: fleet.BucketRolloutAcks},
		{bucket: fleet.BucketQualifications},
		{bucket: fleet.BucketTampering},
		{bucket: fleet.BucketEnrollmentTokens},
		{bucket: "join-tokens"},
		{bucket: "keys"},
		{bucket: "backups"},
		{bucket: "audit-export"},
		{bucket: "access-users"},
		{bucket: "access-bindings"},
		{bucket: "access-tokens"},
		{bucket: "access-sessions"},
		{bucket: "access-totp"},
		{bucket: "access-bootstrap"},
		{bucket: "access-enroll"},
		{bucket: "access-signing-keys"},
	}
}

// metaFields are the fields of a recorded Revision's metadata (fleet.RevisionMeta)
// that a relay gets: the Plugin pull relay serves the artifacts that the Revision
// names.
func metaFields() []string { return []string{"artifacts"} }

// covers reports whether the rule is for the record at key.
func (r rule) covers(key string) bool {
	return r.key == "" || r.key == key || strings.HasSuffix(r.key, "/") && strings.HasPrefix(key, r.key)
}

// pass returns what a relay gets of a record that the rule lets it have.
func (r rule) pass(rec controlstore.Record) (controlstore.Record, error) {
	if !r.content {
		rec.Refs = nil
	}
	if r.fields == nil {
		return rec, nil
	}
	value, err := reduced(rec.Value, r.fields)
	if err != nil {
		return controlstore.Record{}, fmt.Errorf("record %s of %s: %w", rec.Key, rec.Bucket, err)
	}
	rec.Value = value
	return rec, nil
}

// reduced returns the JSON object value with those of its fields alone that are
// listed, in the order of the list.
func reduced(value []byte, fields []string) ([]byte, error) {
	var all map[string]json.RawMessage
	if err := json.Unmarshal(value, &all); err != nil {
		return nil, err
	}
	var b bytes.Buffer
	b.WriteByte('{')
	for _, f := range fields {
		raw, ok := all[f]
		if !ok {
			continue
		}
		if b.Len() > 1 {
			b.WriteByte(',')
		}
		b.WriteString(`"` + f + `":`)
		b.Write(raw)
	}
	b.WriteByte('}')
	return b.Bytes(), nil
}

// ClusterOf returns the Cluster that a record is of when its key does not say so,
// and "" for every other one: a replica remembers it for the relays when the
// record goes (raft.Config.ClusterOf, postgres.Config.ClusterOf).
func ClusterOf(bucket string, value []byte) string {
	if bucket != fleet.BucketNodes {
		return ""
	}
	var rec struct {
		Cluster string `json:"cluster"`
	}
	if json.Unmarshal(value, &rec) != nil {
		return ""
	}
	return rec.Cluster
}
