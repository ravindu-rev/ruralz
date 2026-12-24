// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package revocation

import (
	"encoding/json"
	"fmt"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/ravindu-rev/ruralz/internal/control/fleet"
	"github.com/ravindu-rev/ruralz/internal/controlstore"
	"github.com/ravindu-rev/ruralz/internal/revocation"
	"github.com/ravindu-rev/ruralz/internal/signed"
)

// heapUse returns how many bytes of heap do leaves in use.
func heapUse(do func()) int64 {
	var before, after runtime.MemStats
	runtime.GC()
	runtime.ReadMemStats(&before)
	do()
	runtime.GC()
	runtime.ReadMemStats(&after)
	return int64(after.HeapAlloc) - int64(before.HeapAlloc) //nolint:gosec // G115: no heap has 2^63 bytes.
}

// fill writes n jwt entries, each expiring after d, behind the beginning of
// the feed of prod. Their signatures are of the usual length and nothing
// else: the Control Store is the leader's own, so its copy verifies none.
func (c *control) fill(n int, d time.Duration) {
	c.t.Helper()
	head := c.headOf()
	var ops []controlstore.Op
	for i := range n {
		item := itemJSON(c.t, jwt(fmt.Sprintf("%08x-0000-4000-8000-%012x", i, i), d))
		seq := head.Sequence + uint64(i) + 1
		payload, err := json.Marshal(signed.RevocationEntry{Cluster: prod, StoreEpoch: signed.TimeOf(head.Epoch), Sequence: seq, Item: item})
		if err != nil {
			c.t.Fatal(err)
		}
		e := entryRecord{Entry: signed.Envelope{Payload: payload, KeyID: c.active.id, Signature: make([]byte, 64)}, Reason: "leaked", At: t0(), By: operator().Actor}
		op, err := fleet.Put(bucketEntries, entryKey(prod, head.Generation, seq), e, controlstore.Cond{})
		if err != nil {
			c.t.Fatal(err)
		}
		if ops = append(ops, op); len(ops) == 1000 || i == n-1 {
			c.commit(ops...)
			ops = nil
		}
	}
	head.Sequence += uint64(n) //nolint:gosec // G115: how many entries to add, at least one.
	c.put(bucketFeeds, prod, head)
}

// TestFullFeed holds a feed at its entry cap to the documented bounds: the
// memory of a replica's copy, what an answer and a write cost, and that its
// collection takes proposals the Control Store accepts, which refuses one
// of 1 MiB.
func TestFullFeed(t *testing.T) {
	c := newControl(t)
	if raceEnabled {
		c.limit, c.reserved = Cap/20, ReservedKeys/20
	}
	c.work()
	others := uint64(c.limit - c.reserved) //nolint:gosec // G115: the limit is the larger.
	c.fill(c.limit-c.reserved, 20*time.Hour)

	if got := heapUse(func() {
		if err := c.sync(t.Context()); err != nil {
			t.Fatal(err)
		}
	}); got > 64<<20 {
		t.Errorf("the copy of a full feed takes %d bytes, over 64 MiB", got)
	} else {
		t.Logf("the copy of %d entries takes %d bytes", others, got)
	}
	if entries, _, ok := c.Since(prod, 0); !ok || uint64(len(entries)) != others+1 {
		t.Fatalf("Since = %d entries, %v", len(entries), ok)
	}
	if n := testing.AllocsPerRun(20, func() { _, _, _ = c.Since(prod, base()+others/2) }); n != 0 {
		t.Errorf("Since makes %v allocations, want none", n)
	}

	// The cap holds for everything but the keys it is reserved for.
	if _, _, err := c.Create(t.Context(), operator(), prod, itemJSON(t, user("alice")), "x"); code(err) != CodeCap {
		t.Errorf("an entry at the cap = %v, want %s", err, CodeCap)
	}
	before := (*c.feeds.Load())[prod]
	c.revoke(prod, kid("leaked"))
	if after := (*c.feeds.Load())[prod]; &after.recs[0] != &before.recs[0] {
		t.Error("one more entry made the copy read the others again")
	}
	if page, next, err := c.List(Query{Covers: everyCluster, After: entryID(prod, base()+others/2), Limit: 1}); err != nil || len(page) != 1 || page[0].Sequence != base()+others/2-1 || next != page[0].ID {
		t.Errorf("a page in the middle = %+v, next %q, %v", page, next, err)
	}

	proposals := c.store.Proposals
	c.pass(21 * time.Hour)
	if st := c.stateOf(); st.Entries != 1 || len((*c.feeds.Load())[prod].recs) > 4 {
		t.Errorf("after the tokens expired: %+v in %d records", st, len((*c.feeds.Load())[prod].recs))
	}
	t.Logf("collecting a full feed took %d proposals", c.store.Proposals-proposals)
}

// TestLongestEntriesFitAProposal signs the longest entries anew, whose
// every byte is escaped: a proposal holds fewer of them, and the Control
// Store takes each.
func TestLongestEntriesFitAProposal(t *testing.T) {
	c := newControl(t)
	c.work()
	long := func(i int) string {
		n := fmt.Sprint(i)
		return n + strings.Repeat("<", revocation.MaxText-len(n))
	}
	for i := range 60 {
		item := revocation.Item{Type: revocation.TypeJWT, Issuer: long(1), JTI: long(i), Subject: long(i), Exp: t0().Add(time.Hour)}
		if _, _, err := c.Create(t.Context(), operator(), prod, itemJSON(t, item), strings.Repeat("<", MaxReason)); err != nil {
			t.Fatal(err)
		}
	}
	before := c.store.Proposals
	next := newKey(t)
	c.activate(next)
	c.work()
	if f := (*c.feeds.Load())[prod]; f.err != nil || f.signers[next.id] != len(f.recs) || c.log.count("sign the feed anew") != 0 {
		t.Errorf("signers = %v of %d entries: %s", f.signers, len(f.recs), c.log.b.String())
	}
	if n := c.store.Proposals - before; n < 3 {
		t.Errorf("%d proposals signed them", n)
	}
	c.pass(2 * time.Hour)
	if st := c.stateOf(); st.Entries != 0 {
		t.Errorf("state = %+v", st)
	}
}

// TestManyRevokedNodesAtOnce revokes more Nodes than a proposal takes, each
// audited by itself.
func TestManyRevokedNodesAtOnce(t *testing.T) {
	c := newControl(t)
	c.work()
	const nodes = 1500
	var ops []controlstore.Op
	for i := range nodes {
		ops = append(ops, c.nodeOp(fmt.Sprintf("node-%04d", i), t0(), t0().Add(20*time.Hour), fmt.Sprintf("%x", 0xabcdef0000+i)))
	}
	c.commit(ops...)
	c.pass(time.Second)
	if st := c.stateOf(); st.Entries != nodes || c.log.count("level=WARN") != 0 {
		t.Errorf("%d certificates are revoked, want %d: %s", st.Entries, nodes, c.log.b.String())
	}
	if got := len(c.audits("credential.revoked")); got != nodes {
		t.Errorf("%d audit entries, want %d", got, nodes)
	}
}
