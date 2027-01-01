// Copyright 2027 Revington
// SPDX-License-Identifier: Apache-2.0

package join

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/ravindu-rev/ruralz/internal/controlstore"
)

// relayID is a relay that is on record in these tests, for relayClusters.
const relayID = controlstore.ServerID("01JRELAY00")

// audited is an Audit whose entry holds the Clusters before and after.
func audited(before, after []string) ([]byte, error) {
	return json.Marshal(map[string][]string{"before": before, "after": after})
}

// TestAllow: the Clusters of the request take the place of those on record, in one
// entry with the audit entry of both, and the record stays as it is otherwise. A relay
// that keeps its Clusters, in whatever order they come, changes nothing.
func TestAllow(t *testing.T) {
	r := withRelays(t)
	r.records(2)
	was := r.relays()
	allow := func(entries int, before string, clusters ...string) {
		t.Helper()
		proposals := r.store.Proposals
		from, to, err := r.joiner.Allow(t.Context(), AllowOptions{ID: relayID, Clusters: clusters, Audit: audited})
		if err != nil {
			t.Fatalf("Allow(%v) = %v", clusters, err)
		}
		want := slices.Sorted(slices.Values(clusters))
		if strings.Join(from, ",") != before || !slices.Equal(to, want) {
			t.Errorf("Allow(%v) = %v before and %v after, want %s and %v", clusters, from, to, before, want)
		}
		if got := r.store.Proposals - proposals; got != entries {
			t.Errorf("Allow(%v) took %d entries, want %d", clusters, got, entries)
		}
		now := r.relays()
		if !slices.Equal(now[0].Clusters, want) || now[0].ServerID != relayID || now[0].Address != was[0].Address || !now[0].JoinedAt.Equal(was[0].JoinedAt) {
			t.Errorf("after Allow(%v) the relay is %+v on record, and was %+v", clusters, now[0], was[0])
		}
		if !slices.Equal(now[1].Clusters, was[1].Clusters) {
			t.Errorf("after Allow(%v) the other relay serves %v, want %v as before", clusters, now[1].Clusters, was[1].Clusters)
		}
	}
	allow(1, "prod-eu,staging-eu", "prod-us", "prod-eu")
	allow(0, "prod-eu,prod-us", "prod-us", "prod-eu")
	allow(1, "prod-eu,prod-us", "lab")
	_ = r.store.View(func(v controlstore.View) {
		var got []string
		for _, e := range v.AuditEntries() {
			got = append(got, string(e.Data))
		}
		want := []string{
			`{"after":["prod-eu","prod-us"],"before":["prod-eu","staging-eu"]}`,
			`{"after":["lab"],"before":["prod-eu","prod-us"]}`,
		}
		if n := len(got); n < len(want) || !slices.Equal(got[n-len(want):], want) {
			t.Errorf("the audit entries are %q, want them to end with %q", got, want)
		}
	})
}

// TestAllowRefuses a list of Clusters that no token could have, a Cluster that is new
// to the relay and not defined, a server ID that is no relay's, and everything in a
// build that serves no relay. Nothing is stored then.
func TestAllowRefuses(t *testing.T) {
	r := withRelays(t)
	r.records(1)
	r.store.SetMembers([]controlstore.Member{{ServerID: "01JMEMBER", Address: "10.0.0.1:8092", Voter: true}})
	unserved := New(r.store, r.lead, r.ca, r.clk)
	many := make([]string, controlstore.MaxRelayClusters+1)
	for i := range many {
		many[i] = fmt.Sprintf("cluster-%d", i)
	}
	undefined := errors.New("there is no such Cluster")
	// Of the Clusters of the record staging-eu is not defined any more.
	defined := func(_ controlstore.View, cluster string) error {
		if cluster == "staging-eu" || cluster == "prod-ap" {
			return undefined
		}
		return nil
	}
	proposals := r.store.Proposals
	for _, tc := range []struct {
		name     string
		joiner   *Joiner
		id       controlstore.ServerID
		clusters []string
		code     string
		is       error
		want     string
	}{
		{"no Cluster", r.joiner, relayID, nil, codeInvalid, nil, "clusters: a relay serves 1 to 100 Clusters, not 0"},
		{"101 Clusters", r.joiner, relayID, many, codeInvalid, nil, "1 to 100 Clusters, not 101"},
		{"a Cluster twice", r.joiner, relayID, []string{"prod-us", "prod-us"}, codeInvalid, nil, "named twice"},
		{"no Cluster name", r.joiner, relayID, []string{"prod_us"}, codeInvalid, nil, `"prod_us" is not a Cluster name`},
		{"a Cluster that is not defined", r.joiner, relayID, []string{"prod-eu", "prod-ap"}, "", undefined, ""},
		{"nobody", r.joiner, "01JNOBODY", []string{"prod-eu"}, "", controlstore.ErrNotFound, "regional relay 01JNOBODY"},
		{"a replica", r.joiner, "01JMEMBER", []string{"prod-eu"}, "", controlstore.ErrNotFound, "regional relay 01JMEMBER"},
		{"a build without relays", unserved, relayID, []string{"prod-eu"}, codeInvalid, nil, "the regional relay is Planned (M4: Multi-region)"},
	} {
		before, after, err := tc.joiner.Allow(t.Context(), AllowOptions{ID: tc.id, Clusters: tc.clusters, Defined: defined, Audit: audited})
		if err == nil || codeOf(err) != tc.code || tc.is != nil && !errors.Is(err, tc.is) || !strings.Contains(err.Error(), tc.want) || before != nil || after != nil {
			t.Errorf("%s: Allow = %v, %v, %v; want an error with the code %q, %v, that says %q", tc.name, before, after, err, tc.code, tc.is, tc.want)
		}
	}
	if got := r.store.Proposals; got != proposals {
		t.Errorf("the refused requests took %d entries", got-proposals)
	}
	// The relay keeps a Cluster whose definition is gone beside one that it gains.
	if _, after, err := r.joiner.Allow(t.Context(), AllowOptions{ID: relayID, Clusters: []string{"staging-eu", "prod-us"}, Defined: defined}); err != nil || !slices.Equal(after, []string{"prod-us", "staging-eu"}) {
		t.Errorf("Allow with a Cluster of the record that is not defined = %v, %v", after, err)
	}
}

// overtaken is a Control Store in which another write comes before each of the first
// proposals, as many as left says.
type overtaken struct {
	Store
	left  int
	write func()
}

// Propose lets the other write go first.
func (s *overtaken) Propose(ctx context.Context, p controlstore.Proposal) (controlstore.Result, error) {
	if s.left > 0 {
		s.left--
		s.write()
	}
	return s.Store.Propose(ctx, p)
}

// TestAllowMeanwhile: a record that changed since it was read is read again, so the
// answer and the audit entry have the Clusters that the change took the place of, and
// a relay that left is none.
func TestAllowMeanwhile(t *testing.T) {
	r := withRelays(t)
	r.records(1)
	other := 0
	store := &overtaken{Store: r.store}
	joiner := New(store, r.lead, r.ca, r.clk, WithRelays(r.toLeader))
	store.write = func() {
		other++
		if _, _, err := r.joiner.Allow(t.Context(), AllowOptions{ID: relayID, Clusters: []string{fmt.Sprintf("other-%d", other)}}); err != nil {
			t.Error(err)
		}
	}
	allow := func(clusters ...string) ([]string, error) {
		before, _, err := joiner.Allow(t.Context(), AllowOptions{ID: relayID, Clusters: clusters, Audit: audited})
		return before, err
	}
	store.left = allowAttempts - 1
	if before, err := allow("prod-us"); err != nil || !slices.Equal(before, []string{"other-2"}) || !slices.Equal(r.relays()[0].Clusters, []string{"prod-us"}) {
		t.Errorf("Allow overtaken %d times = %v before, %v, and the record has %v", allowAttempts-1, before, err, r.relays()[0].Clusters)
	}
	store.left = allowAttempts
	if _, err := allow("prod-eu"); !errors.Is(err, controlstore.ErrRejected) || !slices.Equal(r.relays()[0].Clusters, []string{"other-5"}) {
		t.Errorf("Allow overtaken %d times = %v, want the rejection, and the record has %v", allowAttempts, err, r.relays()[0].Clusters)
	}
	store.left = 1
	store.write = func() {
		if _, err := r.store.Propose(t.Context(), controlstore.Proposal{Ops: []controlstore.Op{controlstore.Delete{Bucket: controlstore.BucketRelays, Key: string(relayID)}}}); err != nil {
			t.Error(err)
		}
	}
	if _, err := allow("prod-eu"); !errors.Is(err, controlstore.ErrNotFound) || len(r.relays()) != 0 {
		t.Errorf("Allow for a relay that leaves = %v, want ErrNotFound, and %d relays are on record", err, len(r.relays()))
	}
}
