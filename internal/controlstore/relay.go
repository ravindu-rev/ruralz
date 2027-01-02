// Copyright 2027 Revington
// SPDX-License-Identifier: Apache-2.0

package controlstore

import (
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/ravindu-rev/ruralz/internal/milestone"
	"github.com/ravindu-rev/ruralz/internal/netaddr"
)

// BucketRelays holds the regional relays of a deployment, by server ID
// (docs/architecture/04-control-plane-and-gitops.md "The regional relay"). A
// relay is no member: no driver replicates to one, and none counts for a
// majority or votes.
const BucketRelays = "relays"

// The bounds of relays.
const (
	// MaxRelays is how many relays a deployment has at most (target).
	MaxRelays = 64
	// MaxRelayClusters is how many Clusters a relay may serve at most
	// (target).
	MaxRelayClusters = 100
)

// RelayMilestone returns what delivers the regional relay, Planned (M4:
// Multi-region): a build that does not serve it takes no relay in, runs as none
// and feeds none.
func RelayMilestone() milestone.Item {
	return milestone.Item{Milestone: 4, Track: milestone.MultiRegion}
}

// RelaysSince is the first Control Store version with relays. A leader of the
// release before knows neither their records nor their requests, so none joins
// before the upgrade to this version is finalized.
func RelaysSince() Version { return Version{Major: 0, Minor: 7} }

// HasRelays reports whether a deployment at Control Store version v may have
// relays. The version of a deployment that a development build began is no
// release's, and has everything.
func (v Version) HasRelays() bool { return v.IsZero() || v.Compare(RelaysSince()) >= 0 }

// CheckRelayClusters checks the names of the Clusters that a relay may serve, or
// that it serves: 1 to MaxRelayClusters, and each one once.
func CheckRelayClusters(clusters []string) error {
	if n := len(clusters); n < 1 || n > MaxRelayClusters {
		return fmt.Errorf("a relay serves 1 to %d Clusters, not %d", MaxRelayClusters, n)
	}
	seen := make(map[string]bool, len(clusters))
	for _, c := range clusters {
		// A Cluster has a metadata.name, an RFC 1123 label.
		if err := netaddr.CheckLabel(c); err != nil {
			return fmt.Errorf("%q is not a Cluster name: %w", c, err)
		}
		if seen[c] {
			return fmt.Errorf("the Cluster %s is named twice", c)
		}
		seen[c] = true
	}
	return nil
}

// ClusterNames names the Clusters of a relay, as an audit entry, a log and the output
// of ruralz have them.
func ClusterNames(clusters []string) string {
	switch len(clusters) {
	case 0:
		return "no Cluster"
	case 1:
		return "Cluster " + clusters[0]
	default:
		return "Clusters " + strings.Join(clusters, ", ")
	}
}

// Relay is one regional relay on record: what the leader believes of it,
// whatever the relay itself says.
type Relay struct {
	ServerID ServerID `json:"serverId"`
	// Address is HOST:PORT of the relay's 8091, which its Nodes dial. Several
	// relays may have the same one.
	Address string `json:"address"`
	// Clusters are the Clusters that the relay may serve, sorted.
	Clusters []string  `json:"clusters"`
	JoinedAt time.Time `json:"joinedAt"`
}

// Serves reports whether the relay may serve a Cluster.
func (r Relay) Serves(cluster string) bool { return slices.Contains(r.Clusters, cluster) }

// Record returns the op that puts a new relay on record.
func (r Relay) Record() (Put, error) { return r.put(Cond{Absent: true}) }

// Change returns the op that puts r in the place of the relay's record, which is
// still as it was at the modify index index.
func (r Relay) Change(index uint64) (Put, error) { return r.put(Cond{Index: index}) }

// put returns the op that writes the relay's record where cond holds.
func (r Relay) put(cond Cond) (Put, error) {
	b, err := json.Marshal(r)
	if err != nil {
		return Put{}, fmt.Errorf("controlstore: encode relay %s: %w", r.ServerID, err)
	}
	return Put{Bucket: BucketRelays, Key: string(r.ServerID), Value: b, Cond: cond}, nil
}

// Scope is the Clusters that a peer speaks for.
type Scope struct {
	// every is set for a replica, and clusters are those of a relay.
	every    bool
	clusters []string
}

// ScopeOf returns the Clusters for which the leader takes the word of p: every
// one for a replica, and for a regional relay those of its record, whatever the
// relay says that it serves. A relay that is not on record speaks for none.
func (v View) ScopeOf(p PeerIdentity) Scope {
	switch p.Role {
	case RoleReplica:
		return Scope{every: true}
	case RoleRelay:
		relay, _ := v.Relay(p.ServerID)
		return Scope{clusters: relay.Clusters}
	default:
		return Scope{}
	}
}

// Has reports whether a Cluster is one of the scope.
func (s Scope) Has(cluster string) bool { return s.every || slices.Contains(s.clusters, cluster) }

// Clusters returns the names of the Clusters, or true for every one.
func (s Scope) Clusters() (names []string, every bool) { return s.clusters, s.every }

// Relay returns the relay id on record.
func (v View) Relay(id ServerID) (Relay, bool) {
	r, ok := v.Record(BucketRelays, string(id))
	if !ok {
		return Relay{}, false
	}
	return relayOf(r)
}

// Relays returns the relays on record, sorted by server ID.
func (v View) Relays() []Relay {
	var out []Relay
	v.Records(BucketRelays, "", func(r Record) bool {
		if relay, ok := relayOf(r); ok {
			out = append(out, relay)
		}
		return true
	})
	return out
}

// RelayIDs returns the server IDs of the relays on record, sorted.
func (v View) RelayIDs() []ServerID {
	var out []ServerID
	v.Records(BucketRelays, "", func(r Record) bool {
		out = append(out, ServerID(r.Key))
		return true
	})
	return out
}

// relayOf reads the record of a relay. One that cannot be read is none.
func relayOf(rec Record) (Relay, bool) {
	var r Relay
	if err := json.Unmarshal(rec.Value, &r); err != nil || string(r.ServerID) != rec.Key {
		return Relay{}, false
	}
	return r, true
}
