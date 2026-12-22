// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package control

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/ravindu-rev/ruralz/internal/control/audit"
	"github.com/ravindu-rev/ruralz/internal/control/backup"
	"github.com/ravindu-rev/ruralz/internal/control/rest"
	"github.com/ravindu-rev/ruralz/internal/controlstore"
)

// holdAnswer is the restore hold as the REST API shows it.
type holdAnswer struct {
	Since    time.Time        `json:"since"`
	Reason   string           `json:"reason"`
	Clusters []map[string]any `json:"clusters"`
}

// hold returns the deployment's restore hold, nil for none.
func (n *node) hold(t *testing.T) *backup.Hold {
	t.Helper()
	var rec backup.Recovery
	var recErr error
	if err := n.r.store.View(func(v controlstore.View) { rec, recErr = backup.RecoveryOf(v) }); err != nil || recErr != nil {
		t.Fatal(err, recErr)
	}
	return rec.Hold
}

// TestRestoreHoldOfAFirstServe: bootstrap.restoreHold starts the restore
// hold in the entry of the bootstrap credential, only an admin with step-up
// ends it, once and audited, and a later serve never starts it again.
func TestRestoreHoldOfAFirstServe(t *testing.T) {
	h := newHarness(t)
	n := h.firstServe("bootstrap:\n  restoreHold: true\n")
	b := h.bootstrap(t, n)
	auth := bearer(b.adminToken)
	hold := n.hold(t)
	if hold == nil || hold.Reason != backup.HoldReasonRebuild {
		t.Fatalf("the first serve started the hold %+v, want one for a rebuild", hold)
	}
	_ = n.r.store.View(func(v controlstore.View) {
		held, _ := v.Record(backup.BucketRecovery, backup.KeyHold)
		for _, e := range v.AuditEntries() {
			var a audit.Entry
			if json.Unmarshal(e.Data, &a) == nil && a.Action == audit.ActionTokenCreated && a.Actor.Kind == audit.ActorReplica && e.Index != held.CreateIndex {
				t.Errorf("the hold committed at %d, the bootstrap credential at %d", held.CreateIndex, e.Index)
			}
		}
	})
	var shown struct {
		Hold *holdAnswer `json:"hold"`
	}
	b.c.call(http.MethodGet, "/api/v1/control-store", nil, auth).json(t, &shown)
	if shown.Hold == nil || shown.Hold.Reason != "rebuild" || !shown.Hold.Since.Equal(hold.Since) || shown.Hold.Clusters == nil || len(shown.Hold.Clusters) != 0 {
		t.Errorf("GET control-store shows the hold %+v, want %+v without Clusters", shown.Hold, hold)
	}

	if rep := b.c.call(http.MethodPost, "/api/v1/control-store/confirm", nil, auth); rep.status != http.StatusForbidden || n.hold(t) == nil {
		t.Errorf("a confirmation without step-up = %d %s, and the hold is %+v", rep.status, rep.body, n.hold(t))
	}
	confirm := func() (out struct {
		Confirmed bool        `json:"confirmed"`
		Hold      *holdAnswer `json:"hold"`
	},
	) {
		t.Helper()
		h.nextStep()
		rep := b.c.call(http.MethodPost, "/api/v1/control-store/confirm", nil, with(auth, rest.HeaderTOTP, h.totpFor(t, b.adminURI)))
		if rep.status != http.StatusOK {
			t.Fatalf("confirm = %d %s", rep.status, rep.body)
		}
		rep.json(t, &out)
		return out
	}
	if out := confirm(); !out.Confirmed || out.Hold == nil || !out.Hold.Since.Equal(hold.Since) {
		t.Errorf("the confirmation answered %+v, want the hold it ended", out)
	}
	if held := n.hold(t); held != nil {
		t.Errorf("the hold after its confirmation = %+v", held)
	}
	if out := confirm(); out.Confirmed || out.Hold != nil {
		t.Errorf("a second confirmation answered %+v, want none", out)
	}
	var entries []audit.Entry
	for _, e := range n.audits() {
		if e.Action == audit.ActionConfirmed {
			entries = append(entries, e)
		}
	}
	if len(entries) != 1 || !strings.HasSuffix(entries[0].Actor.Name, " of root") || !strings.HasPrefix(entries[0].Target, "restore hold of ") {
		t.Errorf("the confirmations are audited as %+v, want one entry of root's token", entries)
	}

	n.stop()
	n.start()
	waitFor(t, "the restarted replica to lead", n.leads)
	if held := n.hold(t); held != nil {
		t.Errorf("a later serve started the hold %+v", held)
	}
}

// TestNoRestoreHoldByDefault: a first serve without bootstrap.restoreHold
// starts no hold.
func TestNoRestoreHoldByDefault(t *testing.T) {
	h := newHarness(t)
	n := h.firstServe("")
	waitFor(t, "the bootstrap credential", func() bool { return n.hasAudit(audit.ActionTokenCreated, "") })
	if held := n.hold(t); held != nil {
		t.Errorf("the first serve started the hold %+v", held)
	}
}
