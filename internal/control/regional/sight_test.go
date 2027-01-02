// Copyright 2027 Revington
// SPDX-License-Identifier: Apache-2.0

package regional

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/ravindu-rev/ruralz/internal/clock"
	"github.com/ravindu-rev/ruralz/internal/control/fleet"
	"github.com/ravindu-rev/ruralz/internal/controlstore"
	"github.com/ravindu-rev/ruralz/internal/controlstore/controlstoretest"
	"github.com/ravindu-rev/ruralz/internal/controlstore/feed"
)

// canary is a word that says where in the Control Store it is from.
func canary(where ...string) string {
	return "canary:" + strings.Join(where, ":") + ";"
}

// canaries returns the canaries in b, sorted and each once.
func canaries(b []byte) []string {
	out := regexp.MustCompile(`canary:[^;]*;`).FindAllString(string(b), -1)
	slices.Sort(out)
	return slices.Compact(out)
}

// everything fills every bucket that there is, for the Clusters eu and us, the
// Environments prod and qa and the two relays: each record has every field that a
// rule names and one that no rule knows, and a canary in each.
func (r *region) everything() {
	r.t.Helper()
	for _, rl := range rules() {
		var keys []string
		switch {
		case rl.bucket == controlstore.BucketRelays || rl.bucket == fleet.BucketClusters:
			// newRegion made these. Their other fields get canaries below.
			keys = nil
		case rl.key != "" && !strings.HasSuffix(rl.key, "/"):
			keys = []string{rl.key}
		case rl.key != "":
			keys = []string{rl.key + "1", rl.key + "2"}
		case rl.reach == byEnvironment:
			keys = []string{"prod/x", "qa/x"}
		case rl.reach == byValue:
			keys = []string{"node-eu", "node-us"}
		default:
			// A bucket that reaches nobody may be keyed as the others are.
			keys = []string{"eu", "us", "eu/x", "us/x", "prod/x", "qa/x", "x"}
		}
		for _, key := range keys {
			fields := append(slices.Concat(rl.fields, rl.withheld), "unknown")
			rec := map[string]any{}
			for _, f := range fields {
				rec[f] = canary(rl.bucket, key, f)
			}
			if rl.bucket == fleet.BucketNodes {
				rec["cluster"] = strings.TrimPrefix(key, "node-")
			}
			plan := object(controlstore.KindPlan, canary(rl.bucket, key, "object"))
			op, err := fleet.Put(rl.bucket, key, rec, controlstore.Cond{}, plan.Digest())
			if err != nil {
				r.t.Fatal(err)
			}
			r.store([]controlstore.Object{plan}, op)
		}
	}
	for cluster, env := range map[string]string{"eu": "prod", "us": "qa"} {
		r.put(fleet.BucketClusters, cluster, map[string]any{
			"name": cluster, "spec": map[string]string{"environment": env, "extra": canary(fleet.BucketClusters, cluster, "spec")},
			"source": map[string]string{"commit": canary(fleet.BucketClusters, cluster, "source")}, "unknown": canary(fleet.BucketClusters, cluster, "unknown"),
		})
		form, source := object(controlstore.KindRevision, canary(env, "form")), object(controlstore.KindSource, canary(env, "source"))
		diff, pinned := object(controlstore.KindDiff, canary(env, "diff")), object(controlstore.KindPinned, canary(env, "file"))
		meta, err := json.Marshal(map[string]string{"artifacts": canary(env, "artifacts"), "source": canary(env, "origin"), "impacts": canary(env, "impacts")})
		if err != nil {
			r.t.Fatal(err)
		}
		rev := controlstore.RevisionRecord{
			Environment: env, Digest: form.Digest(), Source: source.Digest(), Diff: diff.Digest(), Pinned: []controlstore.Digest{pinned.Digest()}, Meta: meta,
		}
		r.store([]controlstore.Object{form, source, diff, pinned}, controlstore.RecordRevision{Revision: rev})
		var next controlstore.Fence
		_ = r.View(func(v controlstore.View) { next = v.AssignmentFence(cluster).Next() })
		r.commit(controlstore.Assign{Assignment: controlstore.Assignment{
			Cluster: cluster, Environment: env, Digest: rev.Digest, RolloutID: canary(cluster, "rollout"), Signed: []byte(canary(cluster, "assignment")), Fence: next,
		}}, controlstore.Promote{Promotion: controlstore.Promotion{
			Cluster: cluster, PromotedDigest: rev.Digest, Signed: []byte(canary(cluster, "promotion")), Fence: next,
		}})
	}
	r.commit(controlstore.AppendAudit{Entries: [][]byte{[]byte(canary("audit"))}},
		controlstore.AddPending{Member: controlstore.PendingMember{ServerID: "cp-9", Address: canary("pending"), At: time.Now()}},
		controlstore.RecordBackup{Backup: controlstore.BackupRecord{ID: canary("backup"), Index: 1, At: time.Now()}})
	r.SetMembers([]controlstore.Member{{ServerID: "cp-1", Address: homeA, Voter: true}, {ServerID: "cp-2", Address: homeB, Voter: true}})
	r.revoke("cp-8")
}

// decoded returns b with what each base64 string in it encodes behind it, and
// what those encode in turn: a record lies in an item as one.
func decoded(b []byte) []byte {
	out := slices.Clone(b)
	word := regexp.MustCompile(`"[A-Za-z0-9+/]{8,}=*"`)
	for _, w := range word.FindAll(b, -1) {
		var data []byte
		if json.Unmarshal(w, &data) == nil {
			out = append(out, decoded(data)...)
		}
	}
	return out
}

// TestWhatARelayGets has a Control Store with a canary in everything, and a relay
// of the Cluster eu: it looks for the canaries in all that leaves the replica, in
// the state of the relay and on its disk, and finds those of the Cluster, of its
// Environment and of the deployment that the list allows, and no other.
func TestWhatARelayGets(t *testing.T) {
	want := []string{
		canary("clusters", "eu", "spec"),
		canary("deliveries", "eu", "object"),
		canary("eu", "assignment"), canary("eu", "promotion"), canary("eu", "rollout"),
		canary("prod", "artifacts"), canary("prod", "file"), canary("prod", "form"),
		canary("revision-signatures", "prod/x", "unknown"),
		canary("recovery", "retired/1", "unknown"), canary("recovery", "retired/2", "unknown"),
		canary("pending"),
	}
	add := func(bucket, key string, fields ...string) {
		for _, f := range fields {
			want = append(want, canary(bucket, key, f))
		}
	}
	for _, key := range []string{"eu", "eu/x"} {
		add("deliveries", key, "cluster", "environment", "epoch", "target", "base", "rollout", "plan", "batches", "dispatched")
		add("quarantine", key, "nodeId", "cluster", "epoch", "seq")
		add("redeliveries", key, "nodeId", "cluster", "at")
		add("node-counts", key, "cluster", "count")
		add("revocation-feeds", key, "cluster", "epoch", "sequence", "mark", "horizon", "generation", "rewrites")
		add("revocations", key, "entry", "at")
	}
	want = append(want, canary("deliveries", "eu/x", "object"))
	add("nodes", "node-eu", "id", "environment", "serials", "notAfter", "revokedAt")
	add("recovery", "hold", "since", "reason")
	add("recovery", "restore", "at", "retiredStoreEpoch", "storeEpoch", "revocationList")
	add("trust", "root-chain", "chain", "links")
	for _, ca := range []string{"ca/node", "ca/server", "ca/peer"} {
		add("pki", ca, "certificate")
	}
	slices.Sort(want)

	bubble(t, func(t *testing.T) {
		r := newRegion(t)
		h := r.open(homeA)
		r.everything()
		rel := r.relay(relayEU, "", nil, homeA)
		r.loads(rel)
		// A second time as changes, which are another way to the same.
		r.everything()
		pass(time.Second)

		if got := canaries(decoded(h.outlet())); !slices.Equal(got, want) {
			t.Errorf("what left the replica has %s", difference(got, want))
		}
		var state []byte
		if err := rel.View(func(v controlstore.View) {
			for _, rl := range rules() {
				v.Records(rl.bucket, "", func(rec controlstore.Record) bool {
					state = append(state, rec.Value...)
					return true
				})
			}
			for _, env := range v.Environments() {
				for _, rev := range v.Revisions(env) {
					state = append(state, rev.Meta...)
				}
			}
			for _, c := range v.Clusters() {
				for _, a := range v.Assignments(c) {
					state = append(append(state, a.RolloutID...), a.Signed...)
				}
				p, _ := v.Promotion(c)
				state = append(state, p.Signed...)
			}
			if len(v.AuditEntries()) > 0 || v.NewestAudit().IsZero() {
				t.Errorf("the relay has the audit entries %v, and the newest one is of %s", v.AuditEntries(), v.NewestAudit())
			}
			if got, want := v.Members(), []controlstore.Member{{ServerID: "cp-1", Address: homeA}, {ServerID: "cp-2", Address: homeB}}; !slices.Equal(got, want) {
				t.Errorf("the relay has the replicas %v, want %v", got, want)
			}
			if got, want := v.Pending(), []controlstore.PendingMember{{ServerID: "cp-9", Address: canary("pending")}}; !slices.Equal(got, want) {
				t.Errorf("the relay has the pending replicas %v, want %v", got, want)
			}
			if got, want := v.RevokedIDs(), []controlstore.ServerID{"cp-8"}; !slices.Equal(got, want) {
				t.Errorf("the relay has the removed replicas %v, want %v", got, want)
			}
		}); err != nil {
			t.Fatal(err)
		}
		objects := []string{
			canary("deliveries", "eu/x", "object"), canary("deliveries", "eu", "object"), canary("prod", "file"), canary("prod", "form"),
		}
		records := without(want, append([]string{canary("pending")}, objects...))
		if got := canaries(state); !slices.Equal(got, records) {
			t.Errorf("the state of the relay has %s", difference(got, records))
		}
		// On disk are the objects, and which replicas the deployment has and had.
		kept := slices.Sorted(slices.Values(append([]string{canary("pending")}, objects...)))
		if got := canaries(files(t, rel.dir)); !slices.Equal(got, kept) {
			t.Errorf("the data directory of the relay has %s", difference(got, kept))
		}
	})
}

// without returns the strings of a that b does not have.
func without(a, b []string) []string {
	return slices.DeleteFunc(slices.Clone(a), func(s string) bool { return slices.Contains(b, s) })
}

// difference says what got has beside want, and what it lacks.
func difference(got, want []string) string {
	return fmt.Sprintf("%v beside what it should have, and lacks %v", without(got, want), without(want, got))
}

// files returns the bytes of all files under dir.
func files(t *testing.T, dir string) []byte {
	t.Helper()
	var out bytes.Buffer
	if err := filepath.WalkDir(dir, func(path string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		b, err := os.ReadFile(path) //nolint:gosec // A file of this test's own directory.
		out.Write(b)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	return out.Bytes()
}

// TestClusterMovesToAnotherEnvironment changes the Environment of a Cluster
// beneath an open feed: the relay gets the Revisions of the new one and lets go
// of those of the old one, with their content.
func TestClusterMovesToAnotherEnvironment(t *testing.T) {
	bubble(t, func(t *testing.T) {
		r := newRegion(t)
		r.open(homeA)
		old, other := r.revision("prod", "old"), r.revision("qa", "new")
		rel := r.relay(relayEU, "", nil, homeA)
		r.loads(rel)
		recorded := func(rev controlstore.RevisionRecord) bool {
			ok := false
			_ = rel.View(func(v controlstore.View) { _, ok = v.Revision(rev.Environment, rev.Digest) })
			return ok
		}
		if !recorded(old) || recorded(other) || !rel.HasContent(old.Digest) || rel.HasContent(other.Digest) {
			t.Fatalf("the relay has the Revision of prod %t and of qa %t", recorded(old), recorded(other))
		}
		r.cluster("eu", "qa")
		pass(time.Second)
		if recorded(old) || !recorded(other) || rel.HasContent(old.Digest) || !rel.HasContent(other.Digest) {
			t.Errorf("after the move the relay has the Revision of prod %t and of qa %t", recorded(old), recorded(other))
		}
		if got := rel.Wholes(feed.WholeSight); got != 1 {
			t.Errorf("the relay took the whole state %d times for another sight, want once", got)
		}
		// A Cluster that is taken off the definitions stays in the Environment of
		// what its Nodes are served.
		r.put(fleet.BucketDeliveries, "eu", fleet.Delivery{Cluster: "eu", Environment: "qa"})
		r.commit(controlstore.Delete{Bucket: fleet.BucketClusters, Key: "eu"})
		pass(time.Second)
		if !recorded(other) || rel.record(fleet.BucketClusters, "eu") != "" {
			t.Errorf("without a definition the relay has the Revision of qa %t, and the definition %q", recorded(other), rel.record(fleet.BucketClusters, "eu"))
		}
	})
}

// TestNodesOfTheRelay: the key of a Node does not name its Cluster, and still a
// relay hears of the Nodes of its Clusters alone, also of one that is deleted or
// enrolled for another Cluster.
func TestNodesOfTheRelay(t *testing.T) {
	bubble(t, func(t *testing.T) {
		r := newRegion(t)
		h := r.open(homeA)
		node := func(id, cluster string) { r.put(fleet.BucketNodes, id, fleet.Node{ID: id, Cluster: cluster}) }
		node("a", "eu")
		node("b", "us")
		rel := r.relay(relayEU, "", nil, homeA)
		r.loads(rel)
		has := func(want ...string) {
			t.Helper()
			pass(time.Second)
			var got []string
			_ = rel.View(func(v controlstore.View) {
				v.Records(fleet.BucketNodes, "", func(rec controlstore.Record) bool {
					got = append(got, rec.Key)
					return true
				})
			})
			if !slices.Equal(got, want) {
				t.Errorf("the relay has the Nodes %v, want %v", got, want)
			}
		}
		has("a")
		node("b", "eu")
		has("a", "b")
		node("a", "us")
		has("b")
		r.commit(controlstore.Delete{Bucket: fleet.BucketNodes, Key: "b"})
		has()
		// Nothing of the other Cluster's Node, not that it went either.
		before := len(h.outlet())
		node("secret", "us")
		r.commit(controlstore.Delete{Bucket: fleet.BucketNodes, Key: "secret"})
		has()
		if sent := h.outlet()[before:]; bytes.Contains(sent, []byte("secret")) {
			t.Errorf("the replica sent %s", sent)
		}
		if got := rel.Wholes(feed.WholeSight) + rel.Wholes(feed.WholeForgotten); got != 0 {
			t.Errorf("the relay took the whole state %d times again", got)
		}
	})
}

// TestLook makes a Sight anew exactly when something changed that it was made
// from.
func TestLook(t *testing.T) {
	r := newRegion(t)
	r.put(fleet.BucketDeliveries, "eu", fleet.Delivery{Cluster: "eu", Environment: "prod"})
	look := func(before feed.Sight, named ...string) feed.Sight {
		t.Helper()
		var out feed.Sight
		var err error
		_ = r.View(func(v controlstore.View) { out, err = Look(v, relayEU, named, before) })
		if err != nil {
			t.Fatal(err)
		}
		return out
	}
	first := look(nil)
	if got := first.Clusters(); !slices.Equal(got, []string{"eu"}) {
		t.Errorf("the relay serves %v, want eu", got)
	}
	r.put(fleet.BucketClusters, "us", fleet.Cluster{Name: "us"})
	r.put(fleet.BucketDeliveries, "eu", fleet.Delivery{Cluster: "eu", Environment: "qa"})
	r.revision("prod", "one")
	if look(first) != first || look(first, "eu") != first {
		t.Error("a Sight is made anew although nothing changed that it was made from")
	}
	if look(nil).Token() != first.Token() {
		t.Error("the same Sight has another token")
	}
	r.cluster("eu", "qa")
	moved := look(first)
	if moved == first || moved.Token() == first.Token() {
		t.Error("a Cluster that moved to another Environment left the Sight as it was")
	}
	// A definition that changes otherwise makes a new Sight of the same token.
	r.put(fleet.BucketClusters, "eu", map[string]any{"name": "eu", "spec": map[string]string{"environment": "qa"}, "source": map[string]string{"commit": "2"}})
	if same := look(moved); same == moved || same.Token() != moved.Token() {
		t.Error("a definition of the same Environment changed what the relay sees")
	}
	// The format of what a relay gets may change with the Control Store version.
	r.Store = controlstoretest.NewAt(clock.Real(), controlstore.RelaysSince())
	r.join(relayEU, "eu")
	early := look(nil)
	if err := r.Advance(); err != nil {
		t.Fatal(err)
	}
	if late := look(early); late == early || late.Token() == early.Token() {
		t.Error("an advance of the Control Store version left the Sight as it was")
	}
}

// TestClusters: a relay serves, and sees, the Clusters of its record that its
// settings name, all of them without names, and Admits says which ones the record
// lacks.
func TestClusters(t *testing.T) {
	r := newRegion(t)
	r.join("relay-many", "us", "eu", "ap")
	for _, tc := range []struct {
		id          controlstore.ServerID
		named       []string
		want, lacks string
	}{
		{id: "relay-many", want: "ap,eu,us"},
		{id: "relay-many", named: []string{"us", "eu", "us"}, want: "eu,us"},
		{id: "relay-many", named: []string{"eu", "asia"}, want: "eu", lacks: "the relay may not serve Cluster asia: its record has Clusters us, eu, ap"},
		{id: "relay-many", named: []string{"sa", "asia", "sa"}, lacks: "the relay may not serve Clusters asia, sa: its record has Clusters us, eu, ap"},
		{id: relayEU, named: []string{"us"}, lacks: "the relay may not serve Cluster us: its record has Cluster eu"},
		{id: "relay-gone", lacks: "no relay relay-gone is on record"},
		{id: "relay-gone", named: []string{"eu"}, lacks: "no relay relay-gone is on record"},
	} {
		var got []string
		var lacks, unseen error
		var sees feed.Sight
		_ = r.View(func(v controlstore.View) {
			got, lacks = Clusters(v, tc.id, tc.named), Admits(v, tc.id, tc.named)
			sees, unseen = Look(v, tc.id, tc.named, nil)
		})
		if strings.Join(got, ",") != tc.want {
			t.Errorf("Clusters(%s, %v) = %v, want %s", tc.id, tc.named, got, tc.want)
		}
		if lacks == nil && tc.lacks != "" || lacks != nil && lacks.Error() != tc.lacks {
			t.Errorf("Admits(%s, %v) = %v, want %q", tc.id, tc.named, lacks, tc.lacks)
		}
		if tc.id == "relay-gone" {
			if unseen == nil || unseen.Error() != tc.lacks {
				t.Errorf("Look for %s = %v, want %q", tc.id, unseen, tc.lacks)
			}
			continue
		}
		if unseen != nil || !slices.Equal(sees.Clusters(), got) {
			t.Errorf("Look for %s with %v: %v, want to see %v", tc.id, tc.named, unseen, got)
		}
	}
}
