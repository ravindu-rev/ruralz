// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package stream

import (
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"time"

	"github.com/ravindu-rev/ruralz/internal/control/backup"
	"github.com/ravindu-rev/ruralz/internal/control/fleet"
	"github.com/ravindu-rev/ruralz/internal/control/pki"
	"github.com/ravindu-rev/ruralz/internal/controlstore"
	"github.com/ravindu-rev/ruralz/internal/controlstream"
	"github.com/ravindu-rev/ruralz/internal/errcode"
	"github.com/ravindu-rev/ruralz/internal/signed"
)

// clockSkew is how far the clocks of two leaders may differ (target): a
// replica that knows no audited change of this long after a certificate's
// issue cannot tell whether it has the enrollment that issued it.
const clockSkew = time.Minute

// errBehind reports a certificate issued later than anything this replica
// applied, whose enrollment or renewal may only not have reached it yet.
var errBehind = errors.New("this replica has not applied the enrollment yet")

// errRetired reports a deployment that a retirement record names.
var errRetired = errors.New("this deployment is retired")

// errUnserved refuses a Node of a Cluster that a regional relay does not serve. The
// relay knows nothing of it, so it neither takes the Node's identity from it nor
// uses its token up: the Node asks again, at another address too.
func errUnserved(cluster string) error {
	return errcode.Errorf(controlstream.CodeNoLeader, "this regional relay does not serve Cluster %s", cluster)
}

// Admit applies the rule of every RPC of 8091 but Enroll
// (docs/architecture/04-control-plane-and-gitops.md "Enrollment and
// mTLS"): the connection's certificate is that of an enrolled Node, valid
// and unrevoked. It returns the Node's record, whose Cluster and
// Environment are the ones the Node receives, or the error the Control
// Stream answers. RZ-CP-003 sends the Node to enroll again: its node.id or
// serial is unknown, revoked, or of a Cluster that moved to another
// Environment, or a restore refuses the certificate. RZ-CP-004 lets it try
// again: the deployment is retired, this regional relay does not serve its
// Cluster, or this replica may not have applied the Node's enrollment yet. The
// certificate's expiry is the TLS server's and controlstream.RequireUnexpired's to
// check, as a view has no clock.
func Admit(v controlstore.View, p controlstream.Peer) (fleet.Node, error) {
	gone, err := Retired(v)
	if err != nil {
		return fleet.Node{}, err
	}
	if gone {
		return fleet.Node{}, errcode.Wrap(controlstream.CodeNoLeader, errRetired)
	}
	if !v.Covers(p.Cluster) {
		return fleet.Node{}, errUnserved(p.Cluster)
	}
	issued := pki.IssuedAt(p.Certificate)
	unknown := func(what string) (fleet.Node, error) {
		if issued.Add(clockSkew).After(v.NewestAudit()) {
			return fleet.Node{}, errcode.Wrap(controlstream.CodeNoLeader, errBehind)
		}
		return fleet.Node{}, errcode.Errorf(controlstream.CodeIdentity, "%s", what)
	}
	n, _, ok, err := fleet.Get[fleet.Node](v, fleet.BucketNodes, p.NodeID)
	if err != nil {
		return fleet.Node{}, err
	}
	if !ok {
		return unknown("the Node is not enrolled")
	}
	if n.Cluster != p.Cluster {
		return fleet.Node{}, errcode.Errorf(controlstream.CodeIdentity, "the Node is enrolled in Cluster %s", n.Cluster)
	}
	if !n.RevokedAt.IsZero() {
		return fleet.Node{}, errcode.Errorf(controlstream.CodeIdentity, "the Node was revoked at %s", n.RevokedAt.UTC().Format(time.RFC3339))
	}
	c, _, defined, err := fleet.Get[fleet.Cluster](v, fleet.BucketClusters, n.Cluster)
	if err != nil {
		return fleet.Node{}, err
	}
	if env := c.Spec.Environment; defined && env != n.Environment {
		return fleet.Node{}, errcode.Errorf(controlstream.CodeIdentity, "Cluster %s moved from Environment %s to %s", n.Cluster, n.Environment, env)
	}
	serial := p.Certificate.SerialNumber.Text(16)
	restored, err := restorationOf(v)
	if err != nil {
		return fleet.Node{}, err
	}
	passed, err := restored.admits(issued, p.NodeID, serial)
	if err != nil {
		return fleet.Node{}, err
	}
	if !passed && !slices.Contains(n.Serials, serial) {
		return unknown("the certificate is not one of the Node's")
	}
	return n, nil
}

// Admissible returns a check of whether Admit takes a Node of the view at
// now with the newest certificate its record knows. One it does not take
// enrolls again under another node.id, as after a restore or once its
// Cluster moved to another Environment: its record stands for no Node any
// more, and counts against no Node cap.
func Admissible(v controlstore.View, now time.Time) (func(fleet.Node) bool, error) {
	restored, err := restorationOf(v)
	if err == nil {
		err = restored.read()
	}
	if err != nil {
		return nil, err
	}
	environments := map[string]string{}
	return func(n fleet.Node) bool {
		if !n.Certified(now) {
			return false
		}
		env, known := environments[n.Cluster]
		if !known {
			// Of a Cluster that is not defined, or does not read, nothing says
			// that it moved.
			c, _, _, _ := fleet.Get[fleet.Cluster](v, fleet.BucketClusters, n.Cluster)
			env = c.Spec.Environment
			environments[n.Cluster] = env
		}
		if env != "" && env != n.Environment {
			return false
		}
		serial := ""
		if len(n.Serials) > 0 {
			serial = n.Serials[len(n.Serials)-1]
		}
		_, err := restored.admits(n.NotAfter.Add(-pki.NodeLifetime), n.ID, serial)
		return err == nil
	}, nil
}

// restoration is a restore's rule for the certificates issued before it:
// without an operator's revocation list every one is refused, and with one
// only those it lists, by node.id or serial.
type restoration struct {
	// at is when the deployment was restored, in whole seconds, as a
	// certificate says when it was issued; zero if it never was.
	at time.Time
	// record is the restore's record, nil without one and once it was read.
	record []byte
	// listed holds the node.ids and serials of the list, nil without one.
	listed map[string]struct{}
}

// restorationOf returns the rule of the restore a view knows.
func restorationOf(v controlstore.View) (*restoration, error) {
	r, ok := v.Record(backup.BucketRecovery, backup.KeyRestore)
	if !ok {
		return &restoration{}, nil
	}
	var rec struct {
		At time.Time `json:"at"`
	}
	if err := json.Unmarshal(r.Value, &rec); err != nil {
		return nil, fmt.Errorf("stream: the restore record: %w", err)
	}
	return &restoration{at: rec.At.Truncate(time.Second), record: r.Value}, nil
}

// read reads the list, which only a certificate it can name needs.
func (r *restoration) read() error {
	if r.record == nil {
		return nil
	}
	var rec backup.RestoreRecord
	if err := json.Unmarshal(r.record, &rec); err != nil {
		return fmt.Errorf("stream: the restore record: %w", err)
	}
	if rec.RevocationList != nil {
		var list signed.RevocationList
		if err := json.Unmarshal(rec.RevocationList.Payload, &list); err != nil {
			return fmt.Errorf("stream: the restore's revocation list: %w", err)
		}
		r.listed = make(map[string]struct{}, len(list.NodeIDs)+len(list.Serials))
		for _, name := range slices.Concat(list.NodeIDs, list.Serials) {
			r.listed[name] = struct{}{}
		}
	}
	r.record = nil
	return nil
}

// admits returns true for a certificate that the restore's list lets pass,
// whose renewal the restored backup may not hold, false for one the restore
// says nothing about, and RZ-CP-003 for one it refuses.
func (r *restoration) admits(issued time.Time, nodeID, serial string) (bool, error) {
	if !issued.Before(r.at) {
		return false, nil
	}
	if err := r.read(); err != nil {
		return false, err
	}
	if r.listed == nil {
		return false, errcode.Errorf(controlstream.CodeIdentity, "the certificate was issued before the restore of %s, which had no revocation list", r.at.UTC().Format(time.RFC3339))
	}
	_, node := r.listed[nodeID]
	_, cert := r.listed[serial]
	if node || cert {
		return false, errcode.Errorf(controlstream.CodeIdentity, "the restore's revocation list holds the Node")
	}
	return true, nil
}

// Retired reports whether the Control Store holds a retirement record that
// names this deployment, by its storeEpoch and its 8091 server CA
// (docs/architecture/04-control-plane-and-gitops.md "Backup, restore and
// postgres").
func Retired(v controlstore.View) (bool, error) {
	epoch := v.Epoch()
	if epoch == 0 {
		return false, nil
	}
	r, ok := v.Record(backup.BucketRecovery, backup.RetiredKey(epoch))
	if !ok {
		return false, nil
	}
	env, err := signed.ParseEnvelope(r.Value)
	if err != nil {
		return false, fmt.Errorf("stream: retirement record %s: %w", r.Key, err)
	}
	var rec signed.RetirementRecord
	if err := json.Unmarshal(env.Payload, &rec); err != nil {
		return false, fmt.Errorf("stream: retirement record %s: %w", r.Key, err)
	}
	return names(v, rec)
}

// names reports whether a retirement record names this deployment.
func names(v controlstore.View, rec signed.RetirementRecord) (bool, error) {
	epoch, err := rec.RetiredStoreEpoch.Nanos()
	if err != nil || epoch != v.Epoch() {
		return false, nil //nolint:nilerr // A record without a valid storeEpoch names no deployment.
	}
	ca, err := pki.CAOf(v, pki.KindServer)
	if errors.Is(err, pki.ErrNoCA) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return pki.Fingerprint(ca) == rec.ServerCAFingerprint, nil
}
