// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package revocation

import (
	"encoding/json"
	"fmt"
	"maps"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/ravindu-rev/ruralz/internal/control/fleet"
	"github.com/ravindu-rev/ruralz/internal/revocation"
)

// idsOf returns the entries as "Cluster/sequence", counted from the base.
func idsOf(es []Entry) string {
	var out []string
	for _, e := range es {
		out = append(out, fmt.Sprintf("%s/%d", e.Cluster, rel(e.Sequence)))
	}
	return strings.Join(out, " ")
}

func TestList(t *testing.T) {
	c := newControl(t)
	c.addCluster("prod-us", env)
	c.addCluster("prod.x", env)
	c.work()
	for i := range 5 {
		c.revoke(prod, jwt(fmt.Sprint("t", i), time.Duration(i+1)*time.Hour))
	}
	c.revoke(prod, user("alice"))
	c.revoke("prod-us", user("alice"))
	gone := c.revoke("prod-us", kid("k"))
	c.revoke("prod-us", user("bob"))
	if err := c.Remove(t.Context(), operator(), gone.ID); err != nil {
		t.Fatal(err)
	}
	// The first token expired, though it is not collected yet.
	c.clk.Advance(time.Hour + revocation.ClockSkew)
	if err := c.sync(t.Context()); err != nil {
		t.Fatal(err)
	}
	only := func(names ...string) func(string) bool {
		return func(n string) bool { return slices.Contains(names, n) }
	}
	tests := []struct {
		name string
		q    Query
		want []string // the pages
	}{
		{"every entry", Query{Covers: everyCluster, Limit: 100}, []string{"prod-eu/6 prod-eu/5 prod-eu/4 prod-eu/3 prod-eu/2 prod-us/3 prod-us/1"}},
		{"in pages", Query{Covers: everyCluster, Limit: 3}, []string{"prod-eu/6 prod-eu/5 prod-eu/4", "prod-eu/3 prod-eu/2 prod-us/3", "prod-us/1"}},
		{"in full pages", Query{Covers: everyCluster, Cluster: prod, Limit: 5}, []string{"prod-eu/6 prod-eu/5 prod-eu/4 prod-eu/3 prod-eu/2"}},
		{"one Cluster's", Query{Covers: everyCluster, Cluster: "prod-us", Limit: 100}, []string{"prod-us/3 prod-us/1"}},
		{"one type's", Query{Covers: everyCluster, Type: string(revocation.TypeBasic), Limit: 2}, []string{"prod-eu/6 prod-us/3", "prod-us/1"}},
		{"a type without entries", Query{Covers: everyCluster, Type: string(revocation.TypeKey), Limit: 2}, []string{""}},
		{"what the caller may see", Query{Covers: only("prod-us", "prod.x"), Limit: 100}, []string{"prod-us/3 prod-us/1"}},
		{"a Cluster the caller may not see", Query{Covers: only("prod-us"), Cluster: prod, Limit: 100}, []string{""}},
		{"an unknown Cluster", Query{Covers: everyCluster, Cluster: "nowhere", Limit: 100}, []string{""}},
		{"a Cluster without entries", Query{Covers: everyCluster, Cluster: "prod.x", Limit: 100}, []string{""}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			q := tt.q
			for i, want := range tt.want {
				page, next, err := c.List(q)
				if err != nil {
					t.Fatal(err)
				}
				if got := idsOf(page); got != want || page == nil {
					t.Errorf("page %d = %q, want %q", i, got, want)
				}
				if last := i == len(tt.want)-1; (next == "") != last {
					t.Fatalf("after page %d of %d next = %q", i+1, len(tt.want), next)
				}
				q.After = next
			}
		})
	}
	// A page goes on behind an entry that is gone, and behind a Cluster
	// that has no feed any longer.
	for after, want := range map[string]string{
		fmt.Sprintf("%s.%d", prod, base()+9): "prod-eu/6 prod-eu/5 prod-eu/4 prod-eu/3 prod-eu/2 prod-us/3 prod-us/1",
		fmt.Sprintf("%s.%d", prod, base()+1): "prod-us/3 prod-us/1",
		fmt.Sprintf("prod-f.%d", base()):     "prod-us/3 prod-us/1",
		gone.ID:                              "prod-us/1",
		fmt.Sprintf("zzz.%d", base()):        "",
	} {
		if page, _, err := c.List(Query{Covers: everyCluster, After: after, Limit: 100}); err != nil || idsOf(page) != want {
			t.Errorf("after %s = %q, %v, want %q", after, idsOf(page), err, want)
		}
	}
	for _, typ := range []string{"passkey", "collected", "removed", "JWT"} {
		if _, _, err := c.List(Query{Covers: everyCluster, Type: typ, Limit: 100}); code(err) != "RZ-CP-025" {
			t.Errorf("type %q = %v, want RZ-CP-025", typ, err)
		}
	}
	for _, after := range []string{"x", "prod-eu.", "prod-eu.x", ".7"} {
		if _, _, err := c.List(Query{Covers: everyCluster, After: after, Limit: 100}); code(err) != "RZ-CP-025" {
			t.Errorf("after %q = %v, want RZ-CP-025", after, err)
		}
	}
}

func TestStates(t *testing.T) {
	c := newControl(t)
	c.addCluster("prod-us", env)
	c.work()
	c.revoke(prod, jwt("a", time.Hour))
	c.revoke(prod, jwt("b", 3*time.Hour))
	key := c.revoke(prod, kid("leaked"))
	c.revoke(prod, user("alice"))
	c.live.report(fleet.NodeStatus{NodeID: "node-a", Connected: true, LastSeen: t0(), RevokedKeysServed: []fleet.ServedKey{{Issuer: issuer, KeyID: "leaked"}}})
	// Marks of one instant are a millisecond apart.
	issued := t0().Add(4 * time.Millisecond)
	c.clk.Advance(2 * time.Hour)
	states, err := c.States(Query{Covers: everyCluster, Type: string(revocation.TypeBasic), After: "ignored", Limit: 1})
	if err != nil || len(states) != 2 {
		t.Fatalf("States = %+v, %v, want both Clusters'", states, err)
	}
	got := states[0]
	if want := map[revocation.Type]int{revocation.TypeJWT: 1, revocation.TypeKey: 1, revocation.TypeBasic: 1}; !maps.Equal(got.ByType, want) {
		t.Errorf("by type = %v, want %v", got.ByType, want)
	}
	if got.Cluster != prod || got.Sequence != base()+4 || got.Entries != 3 || got.Cap != 100_000 || got.ReservedKeys != 1000 ||
		got.MarkAgeSeconds != c.clk.Now().Sub(issued).Seconds() || !got.MarkIssuedAt.Equal(issued) {
		t.Errorf("state = %+v", got)
	}
	if want := []KeyServed{{EntryID: key.ID, Issuer: issuer, KID: "leaked", Nodes: 1}}; !slices.Equal(got.KeysServed, want) {
		t.Errorf("keys served = %+v, want %+v", got.KeysServed, want)
	}
	if states, err := c.States(Query{Covers: func(string) bool { return false }}); err != nil || states == nil || len(states) != 0 {
		t.Errorf("States of nothing = %+v, %v, want an empty list", states, err)
	}
}

// TestJSONForms pins the form of the REST API's answers.
func TestJSONForms(t *testing.T) {
	c := newControl(t)
	c.work()
	e := c.revoke(prod, jwt("a", time.Hour))
	forever := c.revoke(prod, user("alice"))
	for _, tt := range []struct {
		name string
		v    any
		want string
	}{
		{"an entry that expires", e, `{"id":"prod-eu.1798970400001","cluster":"prod-eu","sequence":1798970400001,"item":{"type":"jwt","issuer":"https://idp.example","jti":"a","exp":"2027-01-04T11:00:00Z"},"reason":"leaked","createdAt":"2027-01-04T10:00:00Z","createdBy":{"kind":"user","name":"sec"},"expiresAt":"2027-01-04T11:01:00Z"}`},
		{"an entry that does not", forever, `{"id":"prod-eu.1798970400002","cluster":"prod-eu","sequence":1798970400002,"item":{"type":"basic","username":"alice"},"reason":"leaked","createdAt":"2027-01-04T10:00:00Z","createdBy":{"kind":"user","name":"sec"}}`},
		{"a state", c.stateOf(prod), `{"cluster":"prod-eu","sequence":1798970400002,"markIssuedAt":"2027-01-04T10:00:00.002Z","markAgeSeconds":0,"entries":2,"byType":{"basic":1,"jwt":1},"cap":100000,"reservedKeys":1000,"keysServed":[]}`},
	} {
		b, err := json.Marshal(tt.v)
		if err != nil {
			t.Fatal(err)
		}
		if string(b) != tt.want {
			t.Errorf("%s = %s\nwant %s", tt.name, b, tt.want)
		}
	}
}
