// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package backup

import (
	"bytes"
	"crypto/ecdsa"
	"crypto/x509"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/ravindu-rev/ruralz/internal/control/access"
	"github.com/ravindu-rev/ruralz/internal/control/fleet"
	"github.com/ravindu-rev/ruralz/internal/control/join"
	"github.com/ravindu-rev/ruralz/internal/control/keys"
	"github.com/ravindu-rev/ruralz/internal/control/pki"
	"github.com/ravindu-rev/ruralz/internal/control/replicadir"
	"github.com/ravindu-rev/ruralz/internal/controlstore"
	"github.com/ravindu-rev/ruralz/internal/controlstore/peernet"
	"github.com/ravindu-rev/ruralz/internal/controlstore/raft"
	"github.com/ravindu-rev/ruralz/internal/signed"
	"github.com/ravindu-rev/ruralz/internal/testkit/proc"
)

// policy is the Plugin trust policy of the backed-up anchor set.
const policy = `{"mode":"enforce"}`

// backedUp is a deployment with a backup in a file, and what a restore of
// it takes.
type backedUp struct {
	*rig
	file    string
	header  Header
	checked Checked
	object  controlstore.Object
}

// newBackedUp backs up a deployment that holds credentials, an account, a
// pending member, a content object over a chunk long and a trust root
// rotated once.
func newBackedUp(t *testing.T) *backedUp {
	t.Helper()
	b := &backedUp{rig: newRaftRig(t), object: controlstore.Object{Kind: controlstore.KindSource, Format: "test", Data: pattern(ChunkSize + 5000)}}
	next := newECKey(t)
	nextDER, err := signed.PublicKeyDER(&next.PublicKey)
	if err != nil {
		t.Fatal(err)
	}
	b.clk.Advance(time.Second)
	previous, err := signed.KeyID(&b.root.PublicKey)
	if err != nil {
		t.Fatal(err)
	}
	if err := b.keys.AcceptRootLink(t.Context(), sign(t, b.root, signed.RootLink{Version: signed.Time{Time: b.clk.Now()}, PreviousKeyID: previous, RootKey: nextDER}), nil); err != nil {
		t.Fatal(err)
	}
	b.root = next
	compromised := signed.Time{Time: testStart}
	b.accept(t, func(u *signed.UnsignedAnchorSet) {
		u.PluginTrustPolicy, u.CompromisedSince = json.RawMessage(policy), &compromised
	})
	b.put(t, append(access.CredentialBuckets(), join.TokenBucket(), "access-users", "access-bindings")...)
	b.propose(t, controlstore.Proposal{
		Content: []controlstore.Object{b.object},
		Ops: []controlstore.Op{
			controlstore.Put{Bucket: "sources", Key: "k", Value: []byte(`"v"`), Refs: []controlstore.Digest{b.object.Digest()}},
			controlstore.AddPending{Member: controlstore.PendingMember{ServerID: "01KE5A3P00000000000000000B", Address: "127.0.0.1:1", At: b.clk.Now()}},
			controlstore.AppendAudit{Entries: [][]byte{[]byte(`{"entry":1}`)}},
		},
	})
	file, _ := b.take(t)
	b.file = b.write(t, "backup", file)
	c, err := Check(bytes.NewReader(file))
	if err != nil {
		t.Fatal(err)
	}
	b.header, b.checked = c.Header, c
	b.clk.Advance(time.Hour)
	return b
}

// write writes a file of its own directory and returns its path.
func (b *backedUp) write(t *testing.T, name string, data []byte) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), name)
	if err := os.WriteFile(path, data, 0o600); err != nil { //nolint:gosec // G703: a file under t.TempDir.
		t.Fatal(err)
	}
	return path
}

// prepare prepares a restore into a new directory.
func (b *backedUp) prepare(t *testing.T) (string, Preparation) {
	t.Helper()
	dir := filepath.Join(t.TempDir(), "restored")
	p, err := Prepare(t.Context(), PrepareOptions{Backup: b.file, DataDir: dir, Key: b.p256, KEK: b.kek, BinaryVersion: "0.2.0", Clock: b.clk})
	if err != nil {
		t.Fatal(err)
	}
	return dir, p
}

// options returns a restore's options without the optional files.
func (b *backedUp) options(t *testing.T, dir string, p Preparation) RestoreOptions {
	t.Helper()
	return RestoreOptions{
		Backup: b.file, DataDir: dir, Key: b.x25519, KEK: b.kek, Advertise: "127.0.0.1:18092",
		AnchorSet: b.signSet(t, b.root, p.AnchorSet), BinaryVersion: "0.2.0", Clock: b.clk,
	}
}

// names returns a directory's entries.
func names(t *testing.T, dir string) []string {
	t.Helper()
	entries, err := os.ReadDir(dir)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		t.Fatal(err)
	}
	var out []string
	for _, e := range entries {
		out = append(out, e.Name())
	}
	return out
}

// TestPrepare generates the restored deployment's online key into the
// data directory, wrapped under the key-encryption key, and returns the
// unsigned anchor set that lists it alone, with the backup's server CA,
// Plugin trust policy and compromisedSince but no storeEpoch, and the
// retirement record naming the backed-up deployment.
func TestPrepare(t *testing.T) {
	b := newBackedUp(t)
	dir, p := b.prepare(t)
	if !reflect.DeepEqual(p.Backup, b.checked) {
		t.Errorf("Prepare verified %+v, want the backup", p.Backup)
	}
	set := p.AnchorSet
	if len(set.OnlineKeys) != 1 || !reflect.DeepEqual(set.OnlineKeys[0], p.OnlineKey) || set.Version != nil || set.StoreEpoch != nil ||
		set.ServerCAFingerprint != b.serverCA(t) || string(set.PluginTrustPolicy) != policy || set.CompromisedSince == nil || !set.CompromisedSince.Equal(testStart) {
		t.Errorf("the anchor set to sign = %+v", set)
	}
	if slices.ContainsFunc(b.checked.AnchorSet.OnlineKeys, func(k signed.OnlineKey) bool { return k.KeyID == p.OnlineKey.KeyID }) {
		t.Error("the prepared key is one of the backup's")
	}
	if r := p.RetirementRecord; r.Version != nil || r.RetiredStoreEpoch == nil || !r.RetiredStoreEpoch.Equal(b.header.StoreEpoch.Time) || r.ServerCAFingerprint != b.serverCA(t) {
		t.Errorf("the retirement record to sign = %+v, want the backup's storeEpoch and server CA", r)
	}
	if got := names(t, dir); !slices.Equal(got, []string{"restore-online-key"}) {
		t.Errorf("the data directory holds %v, want the prepared key alone", got)
	}
	info, err := os.Stat(filepath.Join(dir, PreparedKeyFile))
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode().Perm()&0o077 != 0 {
		t.Errorf("the prepared key's mode is %v, want its user alone", info.Mode())
	}
	pk, err := readPrepared(dir)
	if err != nil {
		t.Fatal(err)
	}
	if err := pk.Check(b.kek, nil); err != nil || !reflect.DeepEqual(pk.Online(), p.OnlineKey) {
		t.Errorf("the prepared key = %+v, %v, want the printed one under the key-encryption key", pk.Online(), err)
	}
	js, err := json.Marshal(p)
	if err != nil {
		t.Fatal(err)
	}
	var members map[string]json.RawMessage
	if err := json.Unmarshal(js, &members); err != nil || len(members) != 3 || members["onlineKey"] == nil || members["anchorSet"] == nil || members["retirementRecord"] == nil {
		t.Errorf("the printed JSON = %s, %v, want onlineKey, anchorSet and retirementRecord", js, err)
	}
}

// TestPrepareRefusals writes no key unless the backup verifies, the binary
// can restore it and the data directory is empty; a second --prepare never
// replaces a key the root may have signed.
func TestPrepareRefusals(t *testing.T) {
	b := newBackedUp(t)
	tampered, err := os.ReadFile(b.file)
	if err != nil {
		t.Fatal(err)
	}
	tampered[len(tampered)/2] ^= 1
	changed := b.write(t, "backup", tampered)
	_, stranger := newRecipient(t, KEMP256)
	prepared, _ := b.prepare(t)
	first, err := os.ReadFile(filepath.Join(prepared, PreparedKeyFile)) //nolint:gosec // G304: a fixed name in the test's directory.
	if err != nil {
		t.Fatal(err)
	}
	filled := t.TempDir()
	if err := os.WriteFile(filepath.Join(filled, "server-id"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	for _, tt := range []struct {
		name string
		edit func(*PrepareOptions)
		want string
		// left is what the data directory holds afterwards.
		left []string
	}{
		{"a prepared key is there", func(o *PrepareOptions) { o.DataDir = prepared }, "already holds a prepared online key, which the root may have signed", []string{"restore-online-key"}},
		{"a directory that is not empty", func(o *PrepareOptions) { o.DataDir = filled }, "is not empty: a restore fills an empty data directory", []string{"server-id"}},
		{"a file for a directory", func(o *PrepareOptions) { o.DataDir = b.file }, "not a directory", nil},
		{"a missing backup", func(o *PrepareOptions) { o.Backup = filepath.Join(filled, "none") }, "no such file", nil},
		{"a key of no recipient", func(o *PrepareOptions) { o.Key = stranger }, "is not encrypted to key " + stranger.KeyID, nil},
		{"a changed backup", func(o *PrepareOptions) { o.Backup = changed }, "does not open", nil},
		{"no key-encryption key", func(o *PrepareOptions) { o.KEK = nil }, "no key-encryption key", nil},
		{"a binary older than the backup", func(o *PrepareOptions) { o.BinaryVersion = "0.1.9" }, b.file + ": the backup's Control Store version 0.2 is above this binary's 0.1: restore it with ruralz 0.2", nil},
		{"a malformed binary version", func(o *PrepareOptions) { o.BinaryVersion = "devel" }, `this binary's version: controlstore: invalid: version "devel" is not MAJOR.MINOR`, nil},
	} {
		t.Run(tt.name, func(t *testing.T) {
			o := PrepareOptions{Backup: b.file, DataDir: filepath.Join(t.TempDir(), "restored"), Key: b.x25519, KEK: b.kek, BinaryVersion: "0.2.0", Clock: b.clk}
			tt.edit(&o)
			if _, err := Prepare(t.Context(), o); !refused(err, tt.want) || code(err) != "RZ-CP-015" {
				t.Errorf("Prepare = %v, want RZ-CP-015 %q", err, tt.want)
			}
			if o.DataDir == b.file {
				return
			}
			if got := names(t, o.DataDir); !slices.Equal(got, tt.left) {
				t.Errorf("the data directory holds %v, want %v", got, tt.left)
			}
		})
	}
	if again, err := os.ReadFile(filepath.Join(prepared, PreparedKeyFile)); err != nil || !bytes.Equal(again, first) { //nolint:gosec // G304: a fixed name in the test's directory.
		t.Errorf("the first prepared key was replaced: %v", err)
	}
	// An empty directory that exists is one to fill, and a later binary
	// restores the backup.
	empty := t.TempDir()
	if _, err := Prepare(t.Context(), PrepareOptions{Backup: b.file, DataDir: empty, Key: b.x25519, KEK: b.kek, BinaryVersion: "0.3.0-rc.1", Clock: b.clk}); err != nil {
		t.Errorf("Prepare into an empty directory = %v", err)
	}
}

// TestRestore restores a backup under the restore rules and serves the
// directory: this replica is the one voter under a new server ID, whose
// peer certificate the restored peer CA issued and follows in the chain,
// as a joining replica's token pins it there; the storeEpoch is the new
// anchor set's; the prepared key signs; every member and pending member
// of the backup is revoked; credentials are gone and accounts stay; the
// audit log forks with control.restored; and the restore hold, the
// verified revocation list and the retirement record are kept.
func TestRestore(t *testing.T) {
	b := newBackedUp(t)
	b.putNodes(t, node(node1, b.clk.Now(), "1a"))
	list, _, err := b.svc.RevocationList(t.Context(), func(signed.RevocationList) ([]byte, error) { return []byte("{}"), nil })
	if err != nil {
		t.Fatal(err)
	}
	dir, p := b.prepare(t)
	ln := listen(t)
	o := b.options(t, dir, p)
	o.Advertise = ln.Addr().String()
	retired := b.signRetirement(t, b.root, p.RetirementRecord)
	o.RevocationList, o.RetirementRecord = &list, &retired
	res, err := Restore(t.Context(), o)
	if err != nil {
		t.Fatal(err)
	}
	version := signed.Time{Time: b.clk.Now()}
	if res.ServerID == replicaID || res.Advertise != o.Advertise || !reflect.DeepEqual(res.Backup, b.checked) || res.Index != b.header.Index+1 ||
		!res.StoreEpoch.Equal(version.Time) || !res.Revocations || !res.Retired {
		t.Errorf("Restore = %+v", res)
	}

	d := replicadir.Dir{Root: dir}
	if got := names(t, dir); slices.Contains(got, PreparedKeyFile) || !slices.Contains(got, "server-id") {
		t.Errorf("the restored directory holds %v, want the prepared key gone", got)
	}
	if id, ok, err := d.ServerID(); err != nil || !ok || id != res.ServerID {
		t.Errorf("ServerID = %s, %t, %v, want %s", id, ok, err, res.ServerID)
	}
	if a, ok, err := d.Advertise(); err != nil || !ok || a != o.Advertise {
		t.Errorf("Advertise = %s, %t, %v, want %s", a, ok, err, o.Advertise)
	}
	peerCA, err := b.ca.CA(pki.KindPeer)
	if err != nil {
		t.Fatal(err)
	}
	if got, err := d.PeerCA(); err != nil || !got.Equal(peerCA) {
		t.Errorf("PeerCA = %v, want the backup's peer CA", err)
	}
	chain, err := d.Chain(replicadir.Peer)
	if err != nil {
		t.Fatal(err)
	}
	roots := x509.NewCertPool()
	roots.AddCert(peerCA)
	if _, err := chain[0].Verify(x509.VerifyOptions{Roots: roots, DNSName: "127.0.0.1", CurrentTime: b.clk.Now(), KeyUsages: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth}}); err != nil {
		t.Errorf("the peer certificate: %v", err)
	}
	if len(chain) != 2 || !chain[1].Equal(peerCA) {
		t.Errorf("the peer chain holds %d certificates, want the leaf and the peer CA, which join tokens pin", len(chain))
	}
	if len(chain[0].URIs) != 1 || chain[0].URIs[0].String() != "urn:ruralz:replica:"+res.ServerID {
		t.Errorf("the peer certificate names %v, want server %s", chain[0].URIs, res.ServerID)
	}

	key, ok, err := d.Key(replicadir.Peer)
	if err != nil || !ok {
		t.Fatal(ok, err)
	}
	store := openRaft(t, raft.Config{
		DataDir: dir, ServerID: controlstore.ServerID(res.ServerID), Address: o.Advertise, Listener: ln, TLS: peernet.StaticTLS{Cert: credential(chain, key), Pool: roots}, Clock: b.clk,
	})
	custodian := b.served(t, store, o, p.OnlineKey.KeyID, res)

	// The restored deployment backs up in turn, and its trust verifies
	// from the same root.
	svc := NewService(ServiceOptions{Store: store, Signer: custodian.Signer, Recipients: func() ([]Recipient, error) { return b.recipients, nil }, Clock: b.clk})
	pending, err := svc.Open()
	if err != nil {
		t.Fatal(err)
	}
	defer pending.Close()
	var again bytes.Buffer
	if _, err := pending.Stream(t.Context(), &again, "user alice", auditBackup); err != nil {
		t.Fatal(err)
	}
	if c, err := Check(&again); err != nil || !c.Header.StoreEpoch.Equal(version.Time) || c.Signer != p.OnlineKey.KeyID {
		t.Errorf("a backup of the restored deployment = %+v, %v, want one of the new storeEpoch", c, err)
	}
}

// served checks what the Control Store of a restored deployment holds,
// whatever driver keeps it, when the restore res with the options o, both
// optional files among them, made it from b's backup: the replica is the one
// voter under a new server ID, everybody of the backup is revoked, its
// credentials are gone and its accounts are there, the audit log forks with
// control.restored, the hold, the list and the retirement record are kept, and
// the prepared key signs, whose ID is key. It returns the custodian of its keys.
func (b *backedUp) served(t *testing.T, store controlstore.Store, o RestoreOptions, key string, res Restored) *keys.Custodian {
	t.Helper()
	version := res.StoreEpoch
	custodian, err := keys.New(keys.Options{Store: store, KEK: b.kek, Clock: b.clk})
	if err != nil {
		t.Fatal(err)
	}
	signer, err := custodian.Signer()
	if err != nil {
		t.Fatal(err)
	}
	if id, err := signed.KeyID(signer.Public()); err != nil || id != key {
		t.Errorf("the restored deployment signs with %s, %v, want the prepared key %s", id, err, key)
	}
	err = store.View(func(v controlstore.View) {
		epoch, _ := version.Nanos()
		if set, ok := v.AnchorSet(); !ok || v.Epoch() != epoch || set.Version != epoch || set.Epoch != epoch {
			t.Errorf("the storeEpoch is %d with set %+v, want %d", v.Epoch(), set, epoch)
		}
		if m := v.Members(); len(m) != 1 || string(m[0].ServerID) != res.ServerID || m[0].Address != o.Advertise || !m[0].Voter {
			t.Errorf("Members = %+v, want this replica alone", m)
		}
		if m := v.Pending(); len(m) != 0 {
			t.Errorf("Pending = %+v, want none", m)
		}
		for _, id := range []controlstore.ServerID{replicaID, "01KE5A3P00000000000000000B"} {
			if !v.Revoked(id) {
				t.Errorf("server %s of the backup is not revoked", id)
			}
		}
		for _, bucket := range append(access.CredentialBuckets(), join.TokenBucket()) {
			if _, ok := v.Record(bucket, "k"); ok {
				t.Errorf("a record of %s survived the restore", bucket)
			}
		}
		for _, bucket := range []string{"access-users", "access-bindings", "sources"} {
			if _, ok := v.Record(bucket, "k"); !ok {
				t.Errorf("the record of %s was lost", bucket)
			}
		}
		entries := v.AuditEntries()
		last := entries[len(entries)-1]
		var e struct {
			Time    time.Time
			Actor   struct{ Kind, Name string }
			Action  string
			Target  string
			Result  string
			Digests []string
		}
		if err := json.Unmarshal(last.Data, &e); err != nil || e.Action != "control.restored" || e.Actor.Kind != "replica" || e.Actor.Name != res.ServerID ||
			!strings.HasPrefix(e.Target, "backup "+b.header.ID+" at index ") || !slices.Equal(e.Digests, []string{b.checked.HeaderDigest}) || e.Result != "success" || !e.Time.Equal(version.Time) {
			t.Errorf("the last audit entry = %s, %v, want the restore's fork record", last.Data, err)
		}
		if string(entries[len(entries)-2].Data) != `{"entry":1}` {
			t.Errorf("the entry before the fork = %s, want the backup's last", entries[len(entries)-2].Data)
		}
		rec, err := RecoveryOf(v)
		if err != nil {
			t.Fatal(err)
		}
		if rec.Hold == nil || rec.Hold.Reason != "restore" || !rec.Hold.Since.Equal(version.Time) {
			t.Errorf("the hold = %+v, want the restore's", rec.Hold)
		}
		want := &RestoreRecord{
			At: version.Time, Backup: b.header.ID, BackupIndex: b.header.Index, RetiredStoreEpoch: b.header.StoreEpoch, StoreEpoch: version, RevocationList: o.RevocationList,
		}
		if !reflect.DeepEqual(rec.Restore, want) {
			t.Errorf("the restore record = %+v, want %+v", rec.Restore, want)
		}
		if len(rec.Retired) != 1 || !rec.Retired[0].RetiredStoreEpoch.Equal(b.header.StoreEpoch.Time) || rec.Retired[0].ServerCAFingerprint != b.serverCA(t) {
			t.Errorf("the retired deployments = %+v, want the backup's", rec.Retired)
		}
	})
	if err != nil {
		t.Fatal(err)
	}
	if got, err := store.Content(t.Context(), b.object.Digest()); err != nil || !bytes.Equal(got.Data, b.object.Data) {
		t.Errorf("the backup's content object: %v", err)
	}
	return custodian
}

// TestRestoreWithoutTheOptionalFiles records that no revocation list came
// with the restore, so Node certificates issued before it are refused,
// and retires no deployment.
func TestRestoreWithoutTheOptionalFiles(t *testing.T) {
	b := newBackedUp(t)
	dir, p := b.prepare(t)
	ln := listen(t)
	o := b.options(t, dir, p)
	o.Advertise = ln.Addr().String()
	res, err := Restore(t.Context(), o)
	if err != nil {
		t.Fatal(err)
	}
	if res.Revocations || res.Retired {
		t.Errorf("Restore = %+v, want neither a revocation list nor a retirement record", res)
	}
	d := replicadir.Dir{Root: dir}
	chain, err := d.Chain(replicadir.Peer)
	if err != nil {
		t.Fatal(err)
	}
	key, _, err := d.Key(replicadir.Peer)
	if err != nil {
		t.Fatal(err)
	}
	store := openRaft(t, raft.Config{
		DataDir: dir, ServerID: controlstore.ServerID(res.ServerID), Address: o.Advertise, Listener: ln, TLS: peernet.StaticTLS{Cert: credential(chain, key), Pool: x509.NewCertPool()}, Clock: b.clk,
	})
	_ = store.View(func(v controlstore.View) {
		rec, err := RecoveryOf(v)
		if err != nil || rec.Hold == nil || rec.Restore == nil || rec.Restore.RevocationList != nil || len(rec.Retired) != 0 {
			t.Errorf("RecoveryOf = %+v, %v, want the hold and a restore without a revocation list", rec, err)
		}
	})
}

// TestRestoreRefusals refuses each input that breaks a restore rule with
// RZ-CP-015, named once, and leaves the prepared key alone in the data
// directory, so the operator corrects the input and restores with it.
func TestRestoreRefusals(t *testing.T) {
	b := newBackedUp(t)
	prepared, p := b.prepare(t)
	key, err := os.ReadFile(filepath.Join(prepared, PreparedKeyFile)) //nolint:gosec // G304: a fixed name in the test's directory.
	if err != nil {
		t.Fatal(err)
	}
	good := b.options(t, prepared, p)
	previousRoot := newECKey(t)
	set := func(edit func(*signed.UnsignedAnchorSet)) signed.Envelope {
		u := p.AnchorSet
		edit(&u)
		return b.signSet(t, b.root, u)
	}
	another, err := signed.NewOnlineKey(&newECKey(t).PublicKey)
	if err != nil {
		t.Fatal(err)
	}
	list := signed.RevocationList{Index: b.header.Index, StoreEpoch: b.header.StoreEpoch, NodeIDs: []string{}, Serials: []string{}}
	retired := func(root *ecdsa.PrivateKey, edit func(*signed.UnsignedRetirementRecord)) *signed.Envelope {
		u := p.RetirementRecord
		if edit != nil {
			edit(&u)
		}
		env := b.signRetirement(t, root, u)
		return &env
	}
	raw, err := os.ReadFile(b.file)
	if err != nil {
		t.Fatal(err)
	}
	cut := b.write(t, "backup", raw[:len(raw)-1])
	otherKEK := newKEK(t)
	malformed, err := json.Marshal(map[string]string{"keyId": "k"})
	if err != nil {
		t.Fatal(err)
	}
	_, stranger := newRecipient(t, KEMX25519)
	for _, tt := range []struct {
		name string
		edit func(*RestoreOptions)
		want string
		// key replaces the prepared key; none is written when it is empty.
		key []byte
	}{
		{"no prepared key", func(*RestoreOptions) {}, "holds no prepared online key: run ruralz control restore --prepare first", nil},
		{"a malformed prepared key", func(*RestoreOptions) {}, "the prepared online key", malformed},
		{"a prepared key under another key-encryption key", func(o *RestoreOptions) { o.KEK = otherKEK }, "which neither keyEncryptionKeyFile nor previousKeyEncryptionKeyFile holds", key},
		{"a malformed address", func(o *RestoreOptions) { o.Advertise = "replica-1" }, `advertised address "replica-1"`, key},
		{"a missing backup", func(o *RestoreOptions) { o.Backup = filepath.Join(prepared, "none") }, "no such file", key},
		{"a cut backup", func(o *RestoreOptions) { o.Backup = cut }, "a truncated trailer", key},
		{"a key of no recipient", func(o *RestoreOptions) { o.Key = stranger }, "is not encrypted to key " + stranger.KeyID, key},
		{"no anchor set", func(o *RestoreOptions) { o.AnchorSet = signed.Envelope{} }, "--anchor-set is not an anchor set the backup's newest trust root signed", key},
		{"an anchor set of another root", func(o *RestoreOptions) { o.AnchorSet = b.signSet(t, previousRoot, p.AnchorSet) }, "--anchor-set is not an anchor set the backup's newest trust root signed", key},
		{"an anchor set changed after it was signed", func(o *RestoreOptions) {
			o.AnchorSet.Payload = bytes.Replace(bytes.Clone(o.AnchorSet.Payload), []byte(p.OnlineKey.KeyID), []byte(another.KeyID), 1)
		}, "--anchor-set is not an anchor set the backup's newest trust root signed", key},
		{"an anchor set that carries the backup's storeEpoch", func(o *RestoreOptions) {
			o.AnchorSet = set(func(u *signed.UnsignedAnchorSet) { u.StoreEpoch = &b.header.StoreEpoch })
		}, "--anchor-set opens no storeEpoch: sign it without storeEpoch", key},
		{"an anchor set not above the backup's", func(o *RestoreOptions) {
			o.AnchorSet = set(func(u *signed.UnsignedAnchorSet) {
				v := b.checked.AnchorSet.Version
				u.Version, u.StoreEpoch, u.CompromisedSince = &v, &v, nil
			})
		}, "--anchor-set: signed: out of order", key},
		{"an anchor set of another server CA", func(o *RestoreOptions) {
			o.AnchorSet = set(func(u *signed.UnsignedAnchorSet) { u.ServerCAFingerprint = digestText(sum(nil)) })
		}, "--anchor-set names server CA " + digestText(sum(nil)), key},
		{"an anchor set without the prepared key", func(o *RestoreOptions) {
			o.AnchorSet = set(func(u *signed.UnsignedAnchorSet) { u.OnlineKeys = []signed.OnlineKey{another} })
		}, "--anchor-set does not list the prepared online key " + p.OnlineKey.KeyID, key},
		{"a revocation list of another key", func(o *RestoreOptions) {
			env := sign(t, newECKey(t), list)
			o.RevocationList = &env
		}, "--revocation-list: the revocation list: ", key},
		{"a revocation list before the backup's index", func(o *RestoreOptions) {
			l := list
			l.Index--
			env, err := signed.Sign(t.Context(), b.online(t), l)
			if err != nil {
				t.Fatal(err)
			}
			o.RevocationList = &env
		}, "--revocation-list: the revocation list is at index ", key},
		{"a retirement record of another root", func(o *RestoreOptions) { o.RetirementRecord = retired(previousRoot, nil) }, "--retirement-record is not a retirement record the backup's newest trust root signed", key},
		{"a retirement record of another storeEpoch", func(o *RestoreOptions) {
			o.RetirementRecord = retired(b.root, func(u *signed.UnsignedRetirementRecord) {
				u.RetiredStoreEpoch = &signed.Time{Time: b.header.StoreEpoch.Add(time.Nanosecond)}
			})
		}, "--retirement-record names another deployment than the backup's storeEpoch and server CA", key},
		{"a retirement record of another server CA", func(o *RestoreOptions) {
			o.RetirementRecord = retired(b.root, func(u *signed.UnsignedRetirementRecord) { u.ServerCAFingerprint = digestText(sum(nil)) })
		}, "--retirement-record names another deployment than the backup's storeEpoch and server CA", key},
		{"an anchor set for a retirement record", func(o *RestoreOptions) { env := o.AnchorSet; o.RetirementRecord = &env }, "--retirement-record is not a retirement record the backup's newest trust root signed", key},
		{"a binary older than the backup", func(o *RestoreOptions) { o.BinaryVersion = "0.1.9" }, b.file + ": the backup's Control Store version 0.2 is above this binary's 0.1: restore it with ruralz 0.2", key},
		{"a malformed binary version", func(o *RestoreOptions) { o.BinaryVersion = "devel" }, `this binary's version: controlstore: invalid: version "devel" is not MAJOR.MINOR`, key},
	} {
		t.Run(tt.name, func(t *testing.T) {
			o := good
			o.DataDir = t.TempDir()
			var left []string
			if len(tt.key) > 0 {
				left = []string{PreparedKeyFile}
				if err := os.WriteFile(filepath.Join(o.DataDir, PreparedKeyFile), tt.key, 0o600); err != nil {
					t.Fatal(err)
				}
			}
			tt.edit(&o)
			if _, err := Restore(t.Context(), o); !refused(err, tt.want) || code(err) != "RZ-CP-015" {
				t.Errorf("Restore = %v, want RZ-CP-015 once and %q", err, tt.want)
			}
			if got := names(t, o.DataDir); !slices.Equal(got, left) {
				t.Errorf("the data directory holds %v, want %v", got, left)
			}
		})
	}

	// The refusals changed nothing: the same prepared key and anchor set
	// restore.
	if _, err := Restore(t.Context(), good); err != nil {
		t.Errorf("Restore after the refusals = %v", err)
	}
	if _, err := Restore(t.Context(), good); !refused(err, "holds no prepared online key") {
		t.Errorf("a second Restore into the restored directory = %v", err)
	}
}

// TestRestoreIntoAFilledDirectory refuses a data directory that holds
// anything beside the prepared key, and leaves it as it is.
func TestRestoreIntoAFilledDirectory(t *testing.T) {
	b := newBackedUp(t)
	dir, p := b.prepare(t)
	o := b.options(t, dir, p)
	if err := os.WriteFile(filepath.Join(dir, "server-id"), []byte("another replica's"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := Restore(t.Context(), o); !refused(err, dir+" is not an empty Control Store") || code(err) != "RZ-CP-015" {
		t.Errorf("Restore = %v, want RZ-CP-015 for a filled directory", err)
	}
	if got := names(t, dir); !slices.Equal(got, []string{"restore-online-key", "server-id"}) {
		t.Errorf("the data directory holds %v, want what it held", got)
	}
}

// TestFailedRestoreLeavesOnlyThePreparedKey fails a restore at its last
// step, after the Control Store and the replica's identity are written:
// only the prepared key stays, and the next restore completes with it.
func TestFailedRestoreLeavesOnlyThePreparedKey(t *testing.T) {
	b := newBackedUp(t)
	dir, p := b.prepare(t)
	o := b.options(t, dir, p)
	var held []string
	o.removeKey = func(string) error { held = names(t, dir); return errors.New("the disk went away") }
	if _, err := Restore(t.Context(), o); !refused(err, "the disk went away") || code(err) != "RZ-CP-015" {
		t.Errorf("Restore = %v, want RZ-CP-015", err)
	}
	if want := []string{"advertise", "content", "peer", "raft", "restore-online-key", "server-id", "snapshots"}; !slices.Equal(held, want) {
		t.Errorf("the last step finds %v, want %v", held, want)
	}
	if got := names(t, dir); !slices.Equal(got, []string{"restore-online-key"}) {
		t.Errorf("the failed restore left %v, want the prepared key alone", got)
	}
	o.removeKey = nil
	if _, err := Restore(t.Context(), o); err != nil {
		t.Errorf("Restore again = %v", err)
	}
}

// TestRestoreUnderAReplacedKeyEncryptionKey restores a backup whose CA
// keys the previous key-encryption key wrapped, and refuses it without
// that key before writing a Control Store.
func TestRestoreUnderAReplacedKeyEncryptionKey(t *testing.T) {
	b := newBackedUp(t)
	current := newKEK(t)
	dir := filepath.Join(t.TempDir(), "restored")
	p, err := Prepare(t.Context(), PrepareOptions{Backup: b.file, DataDir: dir, Key: b.x25519, KEK: current, BinaryVersion: "0.2.0", Clock: b.clk})
	if err != nil {
		t.Fatal(err)
	}
	o := b.options(t, dir, p)
	o.KEK = current
	if _, err := Restore(t.Context(), o); !refused(err, "is wrapped under key-encryption key "+b.kek.ID()+", which neither keyEncryptionKeyFile nor previousKeyEncryptionKeyFile holds") || code(err) != "RZ-CP-015" {
		t.Errorf("Restore without the previous key-encryption key = %v", err)
	}
	if got := names(t, dir); !slices.Equal(got, []string{"restore-online-key"}) {
		t.Errorf("the refused restore left %v, want the prepared key alone", got)
	}
	o.PreviousKEK = b.kek
	if _, err := Restore(t.Context(), o); err != nil {
		t.Errorf("Restore with the previous key-encryption key = %v", err)
	}
}

// TestRestoreWithoutItsDatabase: a restore into a PostgreSQL database that does
// not answer, or without its connection string, fails and leaves the prepared
// key alone. --prepare asks the database first, so it makes no key for the root
// to sign that no restore could use. Nothing shows the password.
func TestRestoreWithoutItsDatabase(t *testing.T) {
	const password = "canary-41c7"
	b := newBackedUp(t)
	prepared, p := b.prepare(t)
	key, err := os.ReadFile(filepath.Join(prepared, PreparedKeyFile)) //nolint:gosec // G304: a fixed name in the test's directory.
	if err != nil {
		t.Fatal(err)
	}
	for _, tt := range []struct{ name, file, want string }{
		{"no file", filepath.Join(prepared, "none"), "none"},
		{"no server", b.write(t, "url", []byte("postgres://ruralz:"+password+"@127.0.0.1:"+strconv.Itoa(proc.FreePort(t))+"/ruralz\n")), "there is no connection to the database: "},
		{"an unencrypted connection", b.write(t, "url", []byte("postgres://ruralz:"+password+"@db.example/ruralz?sslmode=disable\n")), "sslmode"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			check := func(what string, err error, dir string, left ...string) {
				t.Helper()
				if !refused(err, tt.want) || code(err) != "RZ-CP-015" || strings.Contains(err.Error(), password) {
					t.Errorf("%s = %v, want RZ-CP-015 once and %q, without the password", what, err, tt.want)
				}
				if got := names(t, dir); !slices.Equal(got, left) {
					t.Errorf("%s left %v, want %v", what, got, left)
				}
			}
			dir := filepath.Join(t.TempDir(), "restored")
			_, err := Prepare(t.Context(), PrepareOptions{Backup: b.file, DataDir: dir, Key: b.x25519, KEK: b.kek, URLFile: tt.file, BinaryVersion: "0.2.0", Clock: b.clk})
			check("Prepare", err, dir)
			o := b.options(t, t.TempDir(), p)
			o.URLFile = tt.file
			if err := os.WriteFile(filepath.Join(o.DataDir, PreparedKeyFile), key, 0o600); err != nil { //nolint:gosec // G703: a file under t.TempDir.
				t.Fatal(err)
			}
			_, err = Restore(t.Context(), o)
			check("Restore", err, o.DataDir, PreparedKeyFile)
		})
	}
}

// TestBackupChangedDuringARestore: a restore reads the backup twice, and
// the second read must yield the header, plaintext and signer the first
// verified, so a file swapped in between restores nothing.
func TestBackupChangedDuringARestore(t *testing.T) {
	r, m := newMemRig(t, 100)
	file, _ := r.take(t)
	other, _ := r.take(t)
	o, err := Open(bytes.NewReader(file), r.x25519)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := o.reopen(bytes.NewReader(other)); !refused(err, "the backup changed after it was verified") {
		t.Errorf("reopen with another backup = %v", err)
	}
	if _, err := o.reopen(bytes.NewReader(file[:10])); !errors.Is(err, ErrFormat) {
		t.Errorf("reopen of a cut backup = %v, want ErrFormat", err)
	}
	finish := func(file []byte) error {
		t.Helper()
		pt, err := o.reopen(bytes.NewReader(file))
		if err != nil {
			t.Fatal(err)
		}
		return pt.finish()
	}
	if err := finish(file); err != nil {
		t.Errorf("finish of the verified backup = %v", err)
	}
	// Chunks a holder of the data key made pass the cipher, not the
	// digest; so does a trailer of another signer.
	p := split(t, file)
	var forged bytes.Buffer
	s, err := newSealer(&forged, o.dataKey, o.digest[:])
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.Write(append(bytes.Clone(m.stream), 0)); err != nil {
		t.Fatal(err)
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	longer := p
	longer.frames = [][]byte{forged.Bytes()}
	resigned := p
	resigned.setManifest(t, sign(t, newECKey(t), p.manifest(t)))
	for name, f := range map[string][]byte{"another stream": longer.join(), "another signer": resigned.join()} {
		if err := finish(f); !refused(err, "the backup changed after it was verified") {
			t.Errorf("finish with %s = %v", name, err)
		}
	}
	p.frames[0][10] ^= 1
	if err := finish(p.join()); !errors.Is(err, ErrFormat) {
		t.Errorf("finish of a changed chunk = %v, want ErrFormat", err)
	}
}

// TestRecoveryOf reads what a restored deployment keeps of its restore:
// nothing in one never restored, retired deployments oldest first, and an
// error for a malformed record.
func TestRecoveryOf(t *testing.T) {
	r, _ := newMemRig(t, 0)
	r.view(t, func(v controlstore.View) {
		if rec, err := RecoveryOf(v); err != nil || !reflect.DeepEqual(rec, Recovery{}) {
			t.Errorf("RecoveryOf without a restore = %+v, %v", rec, err)
		}
	})
	put := func(key string, v any) {
		t.Helper()
		op, err := fleet.Put(BucketRecovery, key, v, controlstore.Cond{})
		if err != nil {
			t.Fatal(err)
		}
		r.propose(t, controlstore.Proposal{Ops: []controlstore.Op{op}})
	}
	for _, s := range []time.Duration{30, 10, 20} {
		at := signed.Time{Time: testStart.Add(s * time.Second)}
		n, err := at.Nanos()
		if err != nil {
			t.Fatal(err)
		}
		put(fmt.Sprintf("%s%020d", PrefixRetired, n), sign(t, r.root, signed.RetirementRecord{Version: at, RetiredStoreEpoch: at, ServerCAFingerprint: r.serverCA(t)}))
	}
	r.view(t, func(v controlstore.View) {
		rec, err := RecoveryOf(v)
		if err != nil || len(rec.Retired) != 3 || !slices.IsSortedFunc(rec.Retired, func(a, b signed.RetirementRecord) int { return a.RetiredStoreEpoch.Compare(b.RetiredStoreEpoch.Time) }) {
			t.Errorf("Retired = %+v, %v, want 3 records, oldest first", rec.Retired, err)
		}
	})
	for _, tt := range []struct{ key, want string }{
		{PrefixRetired + "1", "retirement record " + PrefixRetired + "1"}, {KeyRestore, "the restore record"}, {KeyHold, "the hold record"},
	} {
		put(tt.key, 1)
		r.view(t, func(v controlstore.View) {
			if _, err := RecoveryOf(v); !refused(err, tt.want) {
				t.Errorf("RecoveryOf with a malformed %s = %v, want %q", tt.key, err, tt.want)
			}
		})
	}
}

// TestReadSigned reads a Signed object's file within the envelope's
// bound.
func TestReadSigned(t *testing.T) {
	b := &backedUp{}
	env := sign(t, newECKey(t), signed.RevocationList{Index: 1, StoreEpoch: signed.Time{Time: testStart}, NodeIDs: []string{}, Serials: []string{}})
	js, err := json.MarshalIndent(env, "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	if got, err := ReadSigned(b.write(t, "signed", append(js, '\n'))); err != nil || !reflect.DeepEqual(got, env) {
		t.Errorf("ReadSigned = %+v, %v, want the envelope", got, err)
	}
	for name, tt := range map[string]struct{ file, want string }{
		"a missing file":        {filepath.Join(t.TempDir(), "none"), "no such file"},
		"no envelope":           {b.write(t, "signed", []byte("{}")), "payload, keyId and signature are required"},
		"a file over the bound": {b.write(t, "signed", bytes.Repeat([]byte(" "), 2*signed.MaxPayload+2)), "an envelope of "},
	} {
		if _, err := ReadSigned(tt.file); !refused(err, tt.want) {
			t.Errorf("ReadSigned of %s = %v, want %q", name, err, tt.want)
		}
	}
}
