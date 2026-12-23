// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package stream

import (
	"crypto/ecdsa"
	"encoding/json"
	"errors"
	"testing"
	"time"

	"github.com/ravindu-rev/ruralz/internal/control/audit"
	"github.com/ravindu-rev/ruralz/internal/control/backup"
	"github.com/ravindu-rev/ruralz/internal/control/fleet"
	"github.com/ravindu-rev/ruralz/internal/control/pki"
	"github.com/ravindu-rev/ruralz/internal/controlstore"
	"github.com/ravindu-rev/ruralz/internal/controlstream"
	"github.com/ravindu-rev/ruralz/internal/nodecert"
	"github.com/ravindu-rev/ruralz/internal/signed"
	"github.com/ravindu-rev/ruralz/pkg/config/v1alpha1"
)

// peer returns the connection of a Node's certificate.
func (n *scripted) peer() controlstream.Peer {
	return controlstream.Peer{Identity: n.id, Certificate: n.cert.Leaf, Source: "192.0.2.7:4711"}
}

// tick commits an audit entry now, after which nothing issued before is on
// its way any more.
func (d *deployment) tick(after time.Duration) {
	d.t.Helper()
	d.clk.Advance(after)
	raw := must(audit.Entry{Time: d.clk.Now(), Actor: audit.Actor{Kind: audit.ActorSystem, Name: "test"}, Action: audit.ActionNodeEnrolled, Result: audit.ResultSuccess}.Encode())(d.t)
	d.commit(controlstore.AppendAudit{Entries: [][]byte{raw}})
}

// restored commits the record of a restore now, with the revocation list of
// an operator when it is given.
func (d *deployment) restored(list *signed.RevocationList) {
	d.t.Helper()
	rec := backup.RestoreRecord{
		At: d.clk.Now(), Backup: "backup-1", BackupIndex: 7, RetiredStoreEpoch: signed.TimeOf(d.epoch - 1), StoreEpoch: signed.TimeOf(d.epoch),
	}
	if list != nil {
		env := must(signed.Sign(d.t.Context(), must(d.replicas[0].keys.Signer())(d.t), *list))(d.t)
		rec.RevocationList = &env
	}
	raw := must(json.Marshal(rec))(d.t)
	d.commit(controlstore.Put{Bucket: backup.BucketRecovery, Key: backup.KeyRestore, Value: raw})
}

// TestAdmit: a certificate is admitted when its Node's record holds its
// serial, and refused with RZ-CP-003 when the Node is unknown, revoked, in
// another Cluster or of a Cluster that moved, or a restore refuses it; one
// this replica may only not have applied yet is RZ-CP-004.
func TestAdmit(t *testing.T) {
	cases := []struct {
		name string
		// prepare changes the deployment after the Node enrolled.
		prepare func(d *deployment, n *scripted)
		want    string
		behind  bool
	}{
		{name: "enrolled"},
		{name: "not enrolled", want: controlstream.CodeIdentity, prepare: func(d *deployment, n *scripted) {
			d.remove(fleet.BucketNodes, n.id.NodeID)
			d.tick(2 * time.Minute)
		}},
		{name: "enrolled later than this replica applied", want: controlstream.CodeNoLeader, behind: true, prepare: func(d *deployment, n *scripted) {
			d.remove(fleet.BucketNodes, n.id.NodeID)
		}},
		{name: "another serial", want: controlstream.CodeIdentity, prepare: func(d *deployment, n *scripted) {
			d.tick(2 * time.Minute)
			n.cert = n.issue(n.key)
			d.tick(2 * time.Minute)
		}},
		{name: "a renewed serial this replica lacks", want: controlstream.CodeNoLeader, behind: true, prepare: func(d *deployment, n *scripted) {
			d.tick(2 * time.Minute)
			n.cert = n.issue(n.key)
		}},
		{name: "revoked", want: controlstream.CodeIdentity, prepare: func(d *deployment, n *scripted) {
			rec := d.record(n.id.NodeID)
			rec.RevokedAt = d.clk.Now()
			d.put(fleet.BucketNodes, n.id.NodeID, rec)
		}},
		{name: "a certificate of another Cluster", want: controlstream.CodeIdentity, prepare: func(_ *deployment, n *scripted) {
			n.id.Cluster = other
			n.cert = n.issue(n.key)
		}},
		{name: "a Cluster that moved to another Environment", want: controlstream.CodeIdentity, prepare: func(d *deployment, _ *scripted) {
			d.put(fleet.BucketClusters, prod, fleet.Cluster{Name: prod, Spec: v1alpha1.ClusterSpec{Environment: "staging"}})
		}},
		{name: "a Cluster no longer defined", prepare: func(d *deployment, _ *scripted) { d.remove(fleet.BucketClusters, prod) }},
		{name: "issued before a restore without a revocation list", want: controlstream.CodeIdentity, prepare: func(d *deployment, _ *scripted) {
			d.clk.Advance(time.Hour)
			d.restored(nil)
		}},
		{name: "issued before a restore whose list lets it pass, its renewal lost", prepare: func(d *deployment, n *scripted) {
			d.clk.Advance(time.Hour)
			n.cert = n.issue(n.key)
			d.clk.Advance(time.Hour)
			d.restored(&signed.RevocationList{Index: 7, StoreEpoch: signed.TimeOf(d.epoch), NodeIDs: []string{newNodeID(d.t)}})
			d.tick(time.Hour)
		}},
		{name: "a node.id on the restore's list", want: controlstream.CodeIdentity, prepare: func(d *deployment, n *scripted) {
			d.clk.Advance(time.Hour)
			d.restored(&signed.RevocationList{Index: 7, StoreEpoch: signed.TimeOf(d.epoch), NodeIDs: []string{n.id.NodeID}})
		}},
		{name: "a serial on the restore's list", want: controlstream.CodeIdentity, prepare: func(d *deployment, n *scripted) {
			d.clk.Advance(time.Hour)
			d.restored(&signed.RevocationList{Index: 7, StoreEpoch: signed.TimeOf(d.epoch), Serials: []string{n.cert.Leaf.SerialNumber.Text(16)}})
		}},
		{name: "enrolled again since a restore", prepare: func(d *deployment, n *scripted) {
			d.clk.Advance(time.Hour)
			d.restored(nil)
			d.clk.Advance(time.Hour)
			n.cert = n.issue(n.key)
			d.enroll(n)
		}},
		{name: "a retired deployment", want: controlstream.CodeNoLeader, prepare: func(d *deployment, _ *scripted) {
			raw := must(json.Marshal(d.retirement(d.root, d.epoch, d.serverCA())))(d.t)
			d.commit(controlstore.Put{Bucket: backup.BucketRecovery, Key: backup.RetiredKey(d.epoch), Value: raw})
		}},
		{name: "a record of another deployment's retirement", prepare: func(d *deployment, _ *scripted) {
			raw := must(json.Marshal(d.retirement(d.root, d.epoch-1, d.serverCA())))(d.t)
			d.commit(controlstore.Put{Bucket: backup.BucketRecovery, Key: backup.RetiredKey(d.epoch - 1), Value: raw})
		}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			d := deploy(t, options{})
			n := d.node(prod)
			if c.prepare != nil {
				c.prepare(d, n)
			}
			var rec fleet.Node
			var err error
			d.view(func(v controlstore.View) { rec, err = Admit(v, n.peer()) })
			if code(err) != c.want || (err == nil) != (c.want == "") {
				t.Fatalf("Admit = %v, want %q", err, c.want)
			}
			if errors.Is(err, errBehind) != c.behind {
				t.Errorf("Admit = %v, behind %v", err, c.behind)
			}
			if err == nil && (rec.ID != n.id.NodeID || rec.Cluster != prod || rec.Environment != live) {
				t.Errorf("Admit returned %+v", rec)
			}
		})
	}
}

// TestAdmissible: a Node's record counts as one that admits it exactly
// while Admit takes the newest certificate it was issued, and only as long
// as that is valid.
func TestAdmissible(t *testing.T) {
	list := func(edit func(l *signed.RevocationList, n *scripted)) func(d *deployment, n *scripted) {
		return func(d *deployment, n *scripted) {
			d.clk.Advance(time.Hour)
			l := signed.RevocationList{Index: 7, StoreEpoch: signed.TimeOf(d.epoch), NodeIDs: []string{newNodeID(d.t)}, Serials: []string{"0b"}}
			edit(&l, n)
			d.restored(&l)
		}
	}
	for _, c := range []struct {
		name    string
		prepare func(d *deployment, n *scripted)
		want    bool
	}{
		{name: "enrolled", want: true},
		{name: "expired", prepare: func(d *deployment, _ *scripted) { d.clk.Advance(pki.NodeLifetime) }},
		{name: "revoked", prepare: func(d *deployment, n *scripted) {
			rec := d.record(n.id.NodeID)
			rec.RevokedAt = d.clk.Now()
			d.put(fleet.BucketNodes, n.id.NodeID, rec)
		}},
		{name: "a Cluster that moved to another Environment", prepare: func(d *deployment, _ *scripted) {
			d.put(fleet.BucketClusters, prod, fleet.Cluster{Name: prod, Spec: v1alpha1.ClusterSpec{Environment: "staging"}})
		}},
		{name: "a Cluster no longer defined", want: true, prepare: func(d *deployment, _ *scripted) { d.remove(fleet.BucketClusters, prod) }},
		{name: "a restore without a revocation list", prepare: func(d *deployment, _ *scripted) {
			d.clk.Advance(time.Hour)
			d.restored(nil)
		}},
		{name: "a restore whose list names others", want: true, prepare: list(func(*signed.RevocationList, *scripted) {})},
		{name: "a restore whose list names the Node", prepare: list(func(l *signed.RevocationList, n *scripted) { l.NodeIDs = append(l.NodeIDs, n.id.NodeID) })},
		{name: "a restore whose list names its certificate", prepare: list(func(l *signed.RevocationList, n *scripted) {
			l.Serials = append(l.Serials, n.cert.Leaf.SerialNumber.Text(16))
		})},
		{name: "renewed since a restore", want: true, prepare: func(d *deployment, n *scripted) {
			d.clk.Advance(time.Hour)
			d.restored(nil)
			d.clk.Advance(time.Hour)
			n.cert = n.issue(n.key)
			d.enroll(n)
		}},
	} {
		t.Run(c.name, func(t *testing.T) {
			d := deploy(t, options{})
			n := d.node(prod)
			if c.prepare != nil {
				c.prepare(d, n)
			}
			var got bool
			var admitErr, err error
			d.view(func(v controlstore.View) {
				var admissible func(fleet.Node) bool
				if admissible, err = Admissible(v, d.clk.Now()); err == nil {
					rec, _, _, _ := fleet.Get[fleet.Node](v, fleet.BucketNodes, n.id.NodeID)
					got = admissible(rec)
				}
				_, admitErr = Admit(v, n.peer())
			})
			if err != nil || got != c.want {
				t.Fatalf("Admissible = %v, %v, want %v", got, err, c.want)
			}
			// Admit leaves the expiry to the TLS server.
			if valid := d.clk.Now().Before(n.cert.Leaf.NotAfter); valid && (admitErr == nil) != got {
				t.Errorf("Admit says %v of a Node that counts as admissible: %v", admitErr, got)
			}
		})
	}
}

// retirement returns a retirement record that root signs.
func (d *deployment) retirement(root *ecdsa.PrivateKey, epoch uint64, ca string) signed.Envelope {
	d.t.Helper()
	return must(signed.Sign(d.t.Context(), signed.KeySigner{Key: root}, signed.RetirementRecord{
		Version: signed.Time{Time: d.clk.Now()}, RetiredStoreEpoch: signed.TimeOf(epoch), ServerCAFingerprint: ca,
	}))(d.t)
}

// TestAdmitReadsTheRecordOnly: a certificate names its Node by its URI, so
// another Node's certificate never admits with this Node's record.
func TestAdmitReadsTheRecordOnly(t *testing.T) {
	d := deploy(t, options{})
	n, m := d.node(prod), d.node(prod)
	d.tick(2 * time.Minute)
	p := m.peer()
	p.Identity = nodecert.Identity{Cluster: prod, NodeID: n.id.NodeID}
	var err error
	d.view(func(v controlstore.View) { _, err = Admit(v, p) })
	if code(err) != controlstream.CodeIdentity {
		t.Errorf("Admit of another Node's certificate = %v", err)
	}
}
