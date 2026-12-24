// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package enrollment

import (
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/ravindu-rev/ruralz/internal/signed"
	"github.com/ravindu-rev/ruralz/internal/testkit/mockcontrol"
)

// TestAcceptTrust covers a TrustUpdate the Node accepts: a higher version,
// a rotated root, a new key, another server CA and retirement records, all
// kept over a restart.
func TestAcceptTrust(t *testing.T) {
	r := newRig(t)
	r.enroll()
	first := r.auth.Signer()
	second := r.auth.AddKey(t)
	acceptTrust(t, r)
	if id := r.store.Current(); keyOf(t, id, first) == nil || keyOf(t, id, second) == nil {
		t.Fatal("the Node does not trust both online keys")
	}
	r.auth.RotateRoot(t)
	ca := r.auth.NewCA(t, "next server CA")
	set, _ := r.auth.AnchorSet()
	r.auth.Retire(t, set.StoreEpoch, set.ServerCAFingerprint)
	r.auth.DropKey(t, first, func(set *signed.AnchorSet) {
		mockcontrol.OpenEpoch(set)
		set.ServerCAFingerprint = ca.Fingerprint()
		set.PluginTrustPolicy = []byte(`{"mode":"enforce"}`)
	})
	acceptTrust(t, r)
	check := func(when string) {
		t.Helper()
		id := r.store.Current()
		if len(id.roots.Roots) != 2 || keyOf(t, id, first) != nil || keyOf(t, id, second) == nil {
			t.Errorf("%s: %d roots, first key trusted %t, second %t", when, len(id.roots.Roots), keyOf(t, id, first) != nil, keyOf(t, id, second) != nil)
		}
		if got := r.store.ServerCAs(); len(got) != 1 || got[0] != ca.Fingerprint() {
			t.Errorf("%s: a dial trusts %v, want only the new server CA", when, got)
		}
		if len(id.serverCA) != 0 {
			t.Errorf("%s: the Node keeps the replaced server CA certificate", when)
		}
		if string(id.AnchorSet().PluginTrustPolicy) != `{"mode":"enforce"}` {
			t.Errorf("%s: Plugin trust policy %s", when, id.AnchorSet().PluginTrustPolicy)
		}
		if len(id.Retired()) != 1 || len(id.former) != 1 {
			t.Errorf("%s: %d retirement records and %d removed keys, want 1 and 1", when, len(id.Retired()), len(id.former))
		}
	}
	check("after the update")
	r.restart()
	check("after a restart")

	// The same set again, as after a lost Ack, changes nothing.
	before := r.store.Current()
	acceptTrust(t, r)
	if r.store.Current() != before {
		t.Error("an update that was already accepted wrote the identity again")
	}
}

// TestAcceptTrustSkipsSetsBetween: a Node that missed root links and sets
// catches up with the newest alone.
func TestAcceptTrustSkipsSetsBetween(t *testing.T) {
	r := newRig(t)
	r.enroll()
	for range 3 {
		r.auth.RotateRoot(t)
		r.auth.Publish(t, mockcontrol.OpenEpoch)
	}
	r.auth.Publish(t, nil)
	acceptTrust(t, r)
	set, _ := r.auth.AnchorSet()
	if got := r.store.Current().AnchorSet(); !got.Version.Equal(set.Version.Time) || !got.StoreEpoch.Equal(set.StoreEpoch.Time) {
		t.Errorf("anchor set = %v of epoch %v, want %v of %v", got.Version, got.StoreEpoch, set.Version, set.StoreEpoch)
	}
}

// TestAcceptTrustRefuses covers the updates a Node refuses, keeping the
// trust it has.
func TestAcceptTrustRefuses(t *testing.T) {
	for name, tc := range map[string]struct {
		// update publishes trust the Node must refuse.
		update func(t *testing.T, r *rig) (anchor signed.Envelope, links, records []signed.Envelope)
		want   error
	}{
		"a lower version": {
			update: func(t *testing.T, r *rig) (signed.Envelope, []signed.Envelope, []signed.Envelope) {
				_, stale := r.auth.AnchorSet()
				r.auth.Publish(t, nil)
				acceptTrust(t, r)
				return stale, nil, nil
			}, want: ErrStale,
		},
		"the accepted version with other content": {
			update: func(t *testing.T, r *rig) (signed.Envelope, []signed.Envelope, []signed.Envelope) {
				set, _ := r.auth.AnchorSet()
				set.ServerCAFingerprint = r.auth.NodeCA().Fingerprint()
				return r.auth.RootSign(t, set), nil, nil
			}, want: ErrStale,
		},
		"a storeEpoch that goes back": {
			update: func(t *testing.T, r *rig) (signed.Envelope, []signed.Envelope, []signed.Envelope) {
				first, _ := r.auth.AnchorSet()
				r.auth.Publish(t, mockcontrol.OpenEpoch)
				acceptTrust(t, r)
				return r.auth.Publish(t, func(set *signed.AnchorSet) { set.StoreEpoch = first.StoreEpoch }), nil, nil
			}, want: ErrStale,
		},
		"a set of a replaced root": {
			update: func(t *testing.T, r *rig) (signed.Envelope, []signed.Envelope, []signed.Envelope) {
				late := r.auth.Publish(t, nil)
				r.auth.RotateRoot(t)
				return late, r.auth.Links(), nil
			}, want: ErrStale,
		},
		"a root the links do not reach": {
			update: func(t *testing.T, r *rig) (signed.Envelope, []signed.Envelope, []signed.Envelope) {
				r.auth.RotateRoot(t)
				r.auth.RotateRoot(t)
				return r.auth.Publish(t, nil), r.auth.Links()[1:], nil
			}, want: ErrChain,
		},
		"a tampered set": {
			update: func(t *testing.T, r *rig) (signed.Envelope, []signed.Envelope, []signed.Envelope) {
				return mockcontrol.Tamper(t, r.auth.Publish(t, nil), `"onlineKeys"`, `"onlineKeyz"`), nil, nil
			}, want: signed.ErrSignature,
		},
		"a tampered root link": {
			update: func(t *testing.T, r *rig) (signed.Envelope, []signed.Envelope, []signed.Envelope) {
				link := mockcontrol.Tamper(t, r.auth.RotateRoot(t), `"previousKeyId"`, `"previousKeyIx"`)
				return r.auth.Publish(t, nil), []signed.Envelope{link}, nil
			}, want: signed.ErrSignature,
		},
		"a tampered retirement record": {
			update: func(t *testing.T, r *rig) (signed.Envelope, []signed.Envelope, []signed.Envelope) {
				set, _ := r.auth.AnchorSet()
				record := mockcontrol.Tamper(t, r.auth.Retire(t, set.StoreEpoch, r.auth.NodeCA().Fingerprint()), "retiredStoreEpoch", "retiredStoreEpocs")
				return r.auth.Publish(t, nil), nil, []signed.Envelope{record}
			}, want: signed.ErrSignature,
		},
	} {
		t.Run(name, func(t *testing.T) {
			r := newRig(t)
			r.enroll()
			anchor, links, records := tc.update(t, r)
			before := r.store.Current()
			if err := r.store.AcceptTrust(anchor, links, records); !errors.Is(err, tc.want) {
				t.Errorf("AcceptTrust() = %v, want %v", err, tc.want)
			}
			if r.store.Current() != before {
				t.Error("the Node's trust changed")
			}
		})
	}
	r := newRig(t)
	if err := r.store.AcceptTrust(signed.Envelope{}, nil, nil); !errors.Is(err, ErrNoIdentity) {
		t.Errorf("AcceptTrust() before Enrollment = %v, want ErrNoIdentity", err)
	}
}

// TestAcceptTrustOfARetiredDeployment: the Node refuses the anchor set of a
// deployment whose retirement record came with it, and keeps the record: it
// refuses the deployment's deliveries too, after a restart as well.
func TestAcceptTrustOfARetiredDeployment(t *testing.T) {
	r := newRig(t)
	before := r.enroll()
	set, _ := r.auth.AnchorSet()
	record := r.auth.Retire(t, set.StoreEpoch, set.ServerCAFingerprint)
	next := r.auth.Publish(t, nil)
	for _, when := range []string{"at first", "again"} {
		if err := r.store.AcceptTrust(next, nil, []signed.Envelope{record}); !errors.Is(err, ErrRetired) {
			t.Errorf("AcceptTrust() %s = %v, want ErrRetired", when, err)
		}
	}
	check := func(when string) {
		t.Helper()
		id := r.store.Current()
		if len(id.Retired()) != 1 || id.AnchorSetVersion() != before.AnchorSetVersion() || !id.Refuses(set.StoreEpoch, set.ServerCAFingerprint) {
			t.Errorf("%s the Node holds %d records and anchor set %d, want the record and the set %d", when, len(id.Retired()), id.AnchorSetVersion(), before.AnchorSetVersion())
		}
		assignment, rec := r.auth.Assign(t, digest("a"), "")
		if _, err := r.store.Accept(assignment, rec, nil); !errors.Is(err, ErrRetired) {
			t.Errorf("%s Accept() = %v, want ErrRetired", when, err)
		}
	}
	check("then")
	r.restart()
	check("after a restart")
}

// TestRetirementByANewRoot: a retirement record of a root the Node learns
// with it is kept beside the accepted anchor set, which the root before it
// signed, and a restarted Node still reads both.
func TestRetirementByANewRoot(t *testing.T) {
	r := newRig(t)
	before := r.enroll()
	set, _ := r.auth.AnchorSet()
	r.auth.RotateRoot(t)
	record := r.auth.Retire(t, set.StoreEpoch, set.ServerCAFingerprint)
	next := r.auth.Publish(t, nil)
	if err := r.store.AcceptTrust(next, r.auth.Links(), []signed.Envelope{record}); !errors.Is(err, ErrRetired) {
		t.Errorf("AcceptTrust() = %v, want ErrRetired", err)
	}
	r.restart()
	id := r.store.Current()
	if id == nil {
		t.Fatal("the restarted Node has no identity")
	}
	if len(id.Retired()) != 1 || !id.Refuses(set.StoreEpoch, set.ServerCAFingerprint) || id.AnchorSetVersion() != before.AnchorSetVersion() || id.NodeID != before.NodeID {
		t.Errorf("the restarted Node is %s with %d records and anchor set %d, want %s with one and %d", id.NodeID, len(id.Retired()), id.AnchorSetVersion(), before.NodeID, before.AnchorSetVersion())
	}
}

// TestRetirementRecordsAreBounded: the newest records are kept.
func TestRetirementRecordsAreBounded(t *testing.T) {
	r := newRig(t)
	r.enroll()
	set, _ := r.auth.AnchorSet()
	for n := range maxRetired + 3 {
		r.auth.Retire(t, signed.Time{Time: set.StoreEpoch.Add(-time.Duration(n+1) * time.Hour)}, r.auth.NodeCA().Fingerprint())
	}
	r.auth.Publish(t, nil)
	acceptTrust(t, r)
	got := r.store.Current().Retired()
	if len(got) != maxRetired || !got[maxRetired-1].Record.RetiredStoreEpoch.Equal(set.StoreEpoch.Add(-time.Duration(maxRetired+3)*time.Hour)) {
		t.Errorf("the Node keeps %d records, the last of epoch %v; want the newest %d", len(got), got[len(got)-1].Record.RetiredStoreEpoch, maxRetired)
	}
	// One more record, with nothing else new, takes the oldest one's place
	// on disk too.
	gone := signed.Time{Time: set.StoreEpoch.Add(-100 * time.Hour)}
	r.auth.Retire(t, gone, r.auth.NodeCA().Fingerprint())
	acceptTrust(t, r)
	r.restart()
	if id := r.store.Current(); len(id.Retired()) != maxRetired || !id.Refuses(gone, r.auth.NodeCA().Fingerprint()) {
		t.Errorf("after a restart the Node keeps %d records, the newest deployment's not among them", len(id.Retired()))
	}
}

// TestDamagedIdentityIsNone covers identity files a Node cannot use: each
// is logged and counts as no identity, so the Node enrolls again.
func TestDamagedIdentityIsNone(t *testing.T) {
	for name, edit := range map[string]func(string) string{
		"cut":                  func(s string) string { return s[:len(s)/2] },
		"another format":       func(s string) string { return strings.Replace(s, Format, "ruralz.identity.v2", 1) },
		"another Cluster":      func(s string) string { return strings.Replace(s, `"cluster":"`+testCluster, `"cluster":"other`, 1) },
		"no Environment":       func(s string) string { return strings.Replace(s, `"environment":"prod"`, `"environment":""`, 1) },
		"a node.id not a ULID": func(s string) string { return strings.Replace(s, `"nodeId":"0`, `"nodeId":"!`, 1) },
		"no private key":       func(s string) string { return strings.Replace(s, `"privateKey":"M`, `"privateKey":"A`, 1) },
		"no certificate":       func(s string) string { return strings.Replace(s, `"certificateChain":[`, `"certificateChainx":[`, 1) },
		"no roots":             func(s string) string { return strings.Replace(s, `"roots":[`, `"rootsx":[`, 1) },
		"no anchor set":        func(s string) string { return strings.Replace(s, `"anchorSet":{`, `"anchorSetx":{`, 1) },
		"an incomplete mark":   func(s string) string { return strings.Replace(s, `"sequence":1`, `"sequence":0`, 1) },
		"another server CA":    func(s string) string { return strings.Replace(s, `"serverCa":"M`, `"serverCa":"N`, 1) },
		"a removed key's ID": func(s string) string {
			return strings.Replace(s, `"formerKeys":[{"keyId":"sha256:`, `"formerKeys":[{"keyId":"sha257:`, 1)
		},
		"a record's signature": func(s string) string {
			return strings.Replace(s, `"retirementRecords":[{"payload":"e`, `"retirementRecords":[{"payload":"f`, 1)
		},
		"trailing other values": func(s string) string { return s + "{}" },
	} {
		t.Run(name, func(t *testing.T) {
			r := newRig(t)
			r.enroll()
			old := r.auth.Signer()
			r.auth.SignWith(r.auth.AddKey(t))
			set, _ := r.auth.AnchorSet()
			r.auth.Retire(t, set.StoreEpoch, r.auth.NodeCA().Fingerprint())
			r.auth.DropKey(t, old, nil)
			acceptTrust(t, r)
			assignment, record := r.auth.Assign(t, digest("a"), "")
			if _, err := r.store.Accept(assignment, record, nil); err != nil {
				t.Fatal(err)
			}
			good, err := r.dir.ReadFile("identity/identity.json", maxIdentityBytes)
			if err != nil {
				t.Fatal(err)
			}
			bad := edit(string(good))
			if bad == string(good) {
				t.Fatal("the edit changed nothing")
			}
			if err := r.lock.WriteFile("identity/identity.json", []byte(bad)); err != nil {
				t.Fatal(err)
			}
			r.restart()
			if id := r.store.Current(); id != nil {
				t.Errorf("the Node uses the damaged identity of %s", id.NodeID)
			}
			if !strings.Contains(r.log.String(), "the Node identity is unusable") {
				t.Errorf("no log line reports it:\n%s", r.log)
			}
			// The Node recovers with a new token.
			r.newToken()
			r.enroll()
		})
	}
}
