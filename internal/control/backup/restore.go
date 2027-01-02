// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package backup

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"time"

	"github.com/ravindu-rev/ruralz/internal/clock"
	"github.com/ravindu-rev/ruralz/internal/control/access"
	"github.com/ravindu-rev/ruralz/internal/control/audit"
	"github.com/ravindu-rev/ruralz/internal/control/fleet"
	"github.com/ravindu-rev/ruralz/internal/control/join"
	"github.com/ravindu-rev/ruralz/internal/control/keys"
	"github.com/ravindu-rev/ruralz/internal/control/pki"
	"github.com/ravindu-rev/ruralz/internal/control/replicadir"
	"github.com/ravindu-rev/ruralz/internal/controlstore"
	"github.com/ravindu-rev/ruralz/internal/controlstore/postgres"
	"github.com/ravindu-rev/ruralz/internal/controlstore/raft"
	"github.com/ravindu-rev/ruralz/internal/errcode"
	"github.com/ravindu-rev/ruralz/internal/nodedir"
	"github.com/ravindu-rev/ruralz/internal/signed"
	"github.com/ravindu-rev/ruralz/internal/ulid"
)

// PreparedKeyFile is the file ruralz control restore --prepare writes in
// the data directory: the new online key, wrapped under the
// key-encryption key, which the restore installs and then removes.
const PreparedKeyFile = replicadir.PreparedKeyFile

// Records the restore leaves for the restored deployment.
const (
	// BucketRecovery holds what the restored deployment keeps of its
	// restore: the restore hold, the restore record and the retirement
	// records.
	BucketRecovery = "recovery"
	// KeyHold is the restore hold's record, a Hold.
	KeyHold = "hold"
	// KeyRestore is the restore's record, a RestoreRecord.
	KeyRestore = "restore"
	// PrefixRetired starts each retirement record's key, followed by the
	// retired storeEpoch in Unix nanoseconds; each holds the Signed record.
	PrefixRetired = "retired/"
)

// HoldReasonRestore is the reason of the hold a restore starts.
const HoldReasonRestore = "restore"

// Hold is the restore hold: deliveries follow the digests Nodes report
// until an admin confirms it.
type Hold struct {
	Since  time.Time `json:"since"`
	Reason string    `json:"reason"`
}

// RestoreRecord is what a restore records: when it ran, the backup, the
// retired and the opened storeEpochs and, when the restore was given one,
// the verified Node revocation list. Without a list, every Node
// certificate issued before At is refused until its Node re-enrolls; with
// one, only those it lists.
type RestoreRecord struct {
	At                time.Time        `json:"at"`
	Backup            string           `json:"backup"`
	BackupIndex       uint64           `json:"backupIndex"`
	RetiredStoreEpoch signed.Time      `json:"retiredStoreEpoch"`
	StoreEpoch        signed.Time      `json:"storeEpoch"`
	RevocationList    *signed.Envelope `json:"revocationList,omitempty"`
}

// Preparation is what ruralz control restore --prepare prints.
type Preparation struct {
	Backup Checked `json:"-"`
	// OnlineKey is the prepared online key's public half.
	OnlineKey signed.OnlineKey `json:"onlineKey"`
	// AnchorSet lists the prepared key alone, with the backup's server
	// CA, Plugin trust policy and compromisedSince; without a version or
	// storeEpoch it opens a new storeEpoch when the root signs it.
	AnchorSet signed.UnsignedAnchorSet `json:"anchorSet"`
	// RetirementRecord names the backed-up deployment.
	RetirementRecord signed.UnsignedRetirementRecord `json:"retirementRecord"`
}

// PrepareOptions configure Prepare.
type PrepareOptions struct {
	// Backup is the backup file.
	Backup string
	// DataDir is the empty data directory the restore will fill.
	DataDir string
	// Key is the backup private key.
	Key Key
	// KEK wraps the new online key: process configuration's
	// keyEncryptionKeyFile.
	KEK *keys.KEK
	// URLFile is RestoreOptions.URLFile of the restore.
	URLFile string
	// BinaryVersion is the preparing binary's product version.
	BinaryVersion string
	// Clock times the key; nil is clock.Real().
	Clock clock.Clock
}

// Prepare verifies a backup with the backup private key, generates the
// restored deployment's online key wrapped under the key-encryption key
// into the data directory, and returns the anchor set and retirement
// record the offline root signs. It refuses a backup in a Control Store
// version above the binary's, and a database that cannot take the restore, so
// the root never signs for one that cannot run. Failures are RZ-CP-015.
func Prepare(ctx context.Context, o PrepareOptions) (Preparation, error) {
	fail := func(err error) (Preparation, error) { return Preparation{}, errcode.Wrap(CodeBackup, err) }
	if o.Clock == nil {
		o.Clock = clock.Real()
	}
	if err := prepareDir(o.DataDir); err != nil {
		return fail(err)
	}
	opened, err := openFile(o.Backup, o.Key, o.BinaryVersion)
	if err != nil {
		return fail(err)
	}
	if o.URLFile != "" {
		if err := postgres.CheckVacant(ctx, postgres.URLFile(o.URLFile)); err != nil {
			return fail(err)
		}
	}
	pk, err := keys.PrepareOnlineKey(o.KEK, o.Clock.Now())
	if err != nil {
		return fail(err)
	}
	b, err := json.Marshal(pk)
	if err != nil {
		return fail(err)
	}
	if err := os.MkdirAll(o.DataDir, nodedir.DirPerm); err != nil {
		return fail(err)
	}
	if err := nodedir.WriteFileAtomic(o.DataDir, PreparedKeyFile, append(b, '\n'), nodedir.FilePerm); err != nil {
		return fail(err)
	}
	set, retired := opened.AnchorSet, opened.Header.StoreEpoch
	return Preparation{
		Backup:    opened.Checked,
		OnlineKey: pk.Online(),
		AnchorSet: signed.UnsignedAnchorSet{
			OnlineKeys: []signed.OnlineKey{pk.Online()}, ServerCAFingerprint: opened.Header.ServerCAFingerprint,
			PluginTrustPolicy: set.PluginTrustPolicy, CompromisedSince: set.CompromisedSince,
		},
		RetirementRecord: signed.UnsignedRetirementRecord{RetiredStoreEpoch: &retired, ServerCAFingerprint: opened.Header.ServerCAFingerprint},
	}, nil
}

// prepareDir checks a data directory --prepare may write: absent or
// empty, so no Control Store and no prepared key is there.
func prepareDir(dir string) error {
	entries, err := os.ReadDir(dir)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	for _, e := range entries {
		if e.Name() == PreparedKeyFile {
			return fmt.Errorf("%s already holds a prepared online key, which the root may have signed; restore with it, or remove it to prepare another", dir)
		}
	}
	if len(entries) > 0 {
		return fmt.Errorf("%s is not empty: a restore fills an empty data directory", dir)
	}
	return nil
}

// openFile verifies a backup file with a private key and checks its version
// against that of the binary, its product version.
func openFile(path string, k Key, binary string) (*Opened, error) {
	known, err := controlstore.ParseVersion(binary)
	if err != nil {
		return nil, fmt.Errorf("this binary's version: %w", err)
	}
	f, err := os.Open(path) //nolint:gosec // G304: the backup file the operator names.
	if err != nil {
		return nil, err
	}
	defer func() { _ = f.Close() }()
	o, err := Open(f, k)
	if err == nil {
		err = checkVersion(o.Header, known)
	}
	if err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	return o, nil
}

// checkVersion refuses a backup in a Control Store version above known, the
// newest one that the binary reads.
func checkVersion(h Header, known controlstore.Version) error {
	v, err := controlstore.ParseVersion(h.Version)
	if err != nil {
		return err
	}
	if v.Compare(known) > 0 {
		return fmt.Errorf("the backup's Control Store version %s is above this binary's %s: restore it with ruralz %s", v, known, v)
	}
	return nil
}

// RestoreOptions configure Restore.
type RestoreOptions struct {
	// Backup is the backup file.
	Backup string
	// DataDir holds the prepared online key and nothing else.
	DataDir string
	// Key is the backup private key.
	Key Key
	// KEK and PreviousKEK are process configuration's key-encryption
	// keys, which open the prepared key and the backed-up CA keys.
	KEK, PreviousKEK *keys.KEK
	// URLFile, when set, holds the connection string of the PostgreSQL
	// database that gets the Control Store: process configuration's
	// controlStore.postgres.urlFile. DataDir is then that of the replica which
	// serves it from there, and gets the Control Store itself when it is empty.
	URLFile string
	// Advertise is the restored replica's peer address, HOST:8092.
	Advertise string
	// AnchorSet is the root-signed anchor set holding the prepared key.
	AnchorSet signed.Envelope
	// RevocationList and RetirementRecord, when set, are the Signed Node
	// revocation list and retirement record.
	RevocationList, RetirementRecord *signed.Envelope
	// BinaryVersion is the restoring binary's product version.
	BinaryVersion string
	// Clock times the restore; nil is clock.Real().
	Clock clock.Clock
	// Logger receives raft's records; nil discards.
	Logger *slog.Logger
	// removeKey removes the installed prepared key; nil is os.Remove.
	removeKey func(path string) error
}

// Restored is a completed restore.
type Restored struct {
	ServerID   string
	Advertise  string
	Backup     Checked
	Index      uint64
	StoreEpoch signed.Time
	// Revocations reports whether a Node revocation list was given.
	Revocations bool
	// Retired reports whether a retirement record was stored.
	Retired bool
}

// Restore restores a backup, taken under either driver, into an empty data
// directory, or into a database without a Control Store, under the restore
// rules (docs/architecture/04-control-plane-and-gitops.md "Backup, restore
// and postgres"). It verifies the backup with the backup
// private key, refuses one in a Control Store version above the binary's,
// anchors its trust in the root that signed the new anchor set, which must
// open a storeEpoch above the backup's and list the prepared key, and
// verifies the revocation list and retirement record when given. The
// Control Store it writes has this replica as its one voter under a new
// server ID, the backup's members and pending members revoked, sessions,
// API tokens and unredeemed enrollment, join and bootstrap tokens dropped,
// the prepared key active, the control.restored audit entry appended, the
// restore hold set and the retirement record stored; the replica's peer
// certificate, which it needs over Raft alone, comes from the restored peer
// CA. Every failure is RZ-CP-015 and leaves only the prepared key behind, but
// for one after a database took the Control Store, which says what is left.
func Restore(ctx context.Context, o RestoreOptions) (Restored, error) {
	fail := func(err error) (Restored, error) { return Restored{}, errcode.Wrap(CodeBackup, err) }
	if o.Clock == nil {
		o.Clock = clock.Real()
	}
	if o.removeKey == nil {
		o.removeKey = os.Remove
	}
	if _, err := pki.CheckAdvertise(o.Advertise); err != nil {
		return fail(err)
	}
	pk, err := readPrepared(o.DataDir)
	if err != nil {
		return fail(err)
	}
	if err := pk.Check(o.KEK, o.PreviousKEK); err != nil {
		return fail(err)
	}
	opened, err := openFile(o.Backup, o.Key, o.BinaryVersion)
	if err != nil {
		return fail(err)
	}
	plan, rec, err := planOf(opened, pk, o)
	if err != nil {
		return fail(err)
	}
	peerKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return fail(err)
	}
	f, err := os.Open(o.Backup)
	if err != nil {
		return fail(err)
	}
	defer func() { _ = f.Close() }()
	pt, err := opened.reopen(f)
	if err != nil {
		return fail(err)
	}
	dir, id, keep := replicadir.Dir{Root: o.DataDir}, string(plan.ServerID), []string{PreparedKeyFile}
	prepared := filepath.Join(o.DataDir, PreparedKeyFile)
	var info controlstore.BackupInfo
	if o.URLFile == "" {
		var leaf []byte
		var peerCA *x509.Certificate
		check := func(snap *controlstore.Snapshot) error {
			if err := checkRestored(pt, snap, opened, o); err != nil {
				return err
			}
			leaf, peerCA, err = issuePeer(snap, peerKey, id, o)
			return err
		}
		if info, err = raft.Restore(ctx, pt, raft.RestoreConfig{
			DataDir: o.DataDir, Plan: plan, BinaryVersion: o.BinaryVersion, Logger: o.Logger, Keep: keep, Check: check,
		}); err != nil {
			return fail(uncoded(err))
		}
		if err = writeIdentity(dir, id, o.Advertise, peerKey, leaf, peerCA); err == nil {
			err = o.removeKey(prepared)
		}
		if err != nil {
			return fail(errors.Join(err, clearRestore(o.DataDir)))
		}
	} else {
		// The data directory says whose it is before the database has that
		// replica as its one voter, so nothing but the end of the prepared key
		// can fail after that.
		check := func(snap *controlstore.Snapshot) error {
			if err := checkRestored(pt, snap, opened, o); err != nil {
				return err
			}
			return dir.Init(id, o.Advertise)
		}
		if info, err = postgres.Restore(ctx, pt, postgres.RestoreConfig{
			DataDir: o.DataDir, URL: postgres.URLFile(o.URLFile), Plan: plan, BinaryVersion: o.BinaryVersion, Keep: keep, Check: check,
		}); err != nil {
			return fail(uncoded(err))
		}
		if err := o.removeKey(prepared); err != nil {
			return fail(fmt.Errorf("the database holds the restored Control Store, and %s is the data directory of the replica that serves it, which starts once you removed %s: %w",
				o.DataDir, PreparedKeyFile, err))
		}
	}
	return Restored{
		ServerID: id, Advertise: o.Advertise, Backup: opened.Checked, Index: info.Index,
		StoreEpoch: rec.StoreEpoch, Revocations: rec.RevocationList != nil, Retired: o.RetirementRecord != nil,
	}, nil
}

// readPrepared reads the data directory's prepared key.
func readPrepared(dir string) (keys.PreparedKey, error) {
	b, err := os.ReadFile(filepath.Join(dir, PreparedKeyFile)) //nolint:gosec // G304: a fixed name under the operator's data directory.
	if errors.Is(err, fs.ErrNotExist) {
		return keys.PreparedKey{}, fmt.Errorf("%s holds no prepared online key: run ruralz control restore --prepare first", dir)
	}
	if err != nil {
		return keys.PreparedKey{}, err
	}
	return keys.ParsePreparedKey(b)
}

// planOf anchors the opened backup's trust in the root that signed the
// new anchor set, checks the revocation list and retirement record, and
// returns the restore's plan and record.
func planOf(opened *Opened, pk keys.PreparedKey, o RestoreOptions) (controlstore.RestorePlan, RestoreRecord, error) {
	h := opened.Header
	set, err := h.RootChain.OpenAnchorSet(o.AnchorSet)
	if err != nil {
		return controlstore.RestorePlan{}, RestoreRecord{}, fmt.Errorf("--anchor-set is not an anchor set the backup's newest trust root signed: %w", err)
	}
	accepted, _ := opened.AnchorSet.Version.Nanos()
	epoch, _ := h.StoreEpoch.Nanos()
	switch {
	case !set.OpensEpoch():
		return controlstore.RestorePlan{}, RestoreRecord{}, errors.New("--anchor-set opens no storeEpoch: sign it without storeEpoch")
	case signed.CheckOrder(set, accepted, epoch) != nil:
		return controlstore.RestorePlan{}, RestoreRecord{}, fmt.Errorf("--anchor-set: %w", signed.CheckOrder(set, accepted, epoch))
	case set.ServerCAFingerprint != h.ServerCAFingerprint:
		return controlstore.RestorePlan{}, RestoreRecord{}, fmt.Errorf("--anchor-set names server CA %s, not the backup's %s", set.ServerCAFingerprint, h.ServerCAFingerprint)
	}
	setKeys, err := set.Keys()
	if err != nil {
		return controlstore.RestorePlan{}, RestoreRecord{}, err
	}
	if _, ok := setKeys[pk.Online().KeyID]; !ok {
		return controlstore.RestorePlan{}, RestoreRecord{}, fmt.Errorf("--anchor-set does not list the prepared online key %s", pk.Online().KeyID)
	}
	at := o.Clock.Now().UTC()
	rec := RestoreRecord{At: at, Backup: h.ID, BackupIndex: h.Index, RetiredStoreEpoch: h.StoreEpoch, StoreEpoch: set.StoreEpoch}
	var records []controlstore.Put
	if o.RevocationList != nil {
		if _, err := CheckRevocationList(opened.Checked, *o.RevocationList); err != nil {
			return controlstore.RestorePlan{}, RestoreRecord{}, fmt.Errorf("--revocation-list: %w", err)
		}
		env := *o.RevocationList
		rec.RevocationList = &env
	}
	if o.RetirementRecord != nil {
		r, err := h.RootChain.OpenRetirementRecord(*o.RetirementRecord)
		if err != nil {
			return controlstore.RestorePlan{}, RestoreRecord{}, fmt.Errorf("--retirement-record is not a retirement record the backup's newest trust root signed: %w", err)
		}
		if !r.RetiredStoreEpoch.Equal(h.StoreEpoch.Time) || r.ServerCAFingerprint != h.ServerCAFingerprint {
			return controlstore.RestorePlan{}, RestoreRecord{}, errors.New("--retirement-record names another deployment than the backup's storeEpoch and server CA")
		}
		raw, err := json.Marshal(*o.RetirementRecord)
		if err != nil {
			return controlstore.RestorePlan{}, RestoreRecord{}, err
		}
		retired, _ := r.RetiredStoreEpoch.Nanos()
		records = append(records, controlstore.Put{Bucket: BucketRecovery, Key: RetiredKey(retired), Value: raw})
	}
	keyRecords, err := pk.RestoreRecords()
	if err != nil {
		return controlstore.RestorePlan{}, RestoreRecord{}, err
	}
	records = append(records, keyRecords...)
	for key, v := range map[string]any{KeyHold: Hold{Since: at, Reason: HoldReasonRestore}, KeyRestore: rec} {
		b, err := json.Marshal(v)
		if err != nil {
			return controlstore.RestorePlan{}, RestoreRecord{}, err
		}
		records = append(records, controlstore.Put{Bucket: BucketRecovery, Key: key, Value: b})
	}
	id, err := ulid.New(at, rand.Reader)
	if err != nil {
		return controlstore.RestorePlan{}, RestoreRecord{}, err
	}
	fork, err := audit.Entry{
		Time: at, Actor: audit.Actor{Kind: audit.ActorReplica, Name: id.String()}, Action: audit.ActionRestored,
		Target: fmt.Sprintf("backup %s at index %d", h.ID, h.Index), Digests: []string{opened.HeaderDigest}, Result: audit.ResultSuccess,
	}.Encode()
	if err != nil {
		return controlstore.RestorePlan{}, RestoreRecord{}, err
	}
	raw, err := json.Marshal(o.AnchorSet)
	if err != nil {
		return controlstore.RestorePlan{}, RestoreRecord{}, err
	}
	version, _ := set.Version.Nanos()
	opens, _ := set.StoreEpoch.Nanos()
	return controlstore.RestorePlan{
		ServerID: controlstore.ServerID(id.String()), Address: o.Advertise,
		AnchorSet:   controlstore.AnchorSet{Version: version, Epoch: opens, Signed: raw},
		DropBuckets: append(access.CredentialBuckets(), join.TokenBucket(), fleet.BucketEnrollmentTokens),
		Fork:        fork, At: at, Records: records,
	}, rec, nil
}

// snapshotStore reads a restored snapshot through the key custodian and
// the CA, which never write to it.
type snapshotStore struct{ s *controlstore.Snapshot }

func (s snapshotStore) View(fn func(controlstore.View)) error { s.s.View(fn); return nil }

func (snapshotStore) Propose(context.Context, controlstore.Proposal) (controlstore.Result, error) {
	return controlstore.Result{}, errors.New("backup: a restored snapshot is read-only")
}

// checkRestored reads the backup to its end and checks the restored state
// against the verified header, and that the key-encryption keys open every key
// in it.
func checkRestored(pt *plaintext, snap *controlstore.Snapshot, opened *Opened, o RestoreOptions) error {
	if err := pt.finish(); err != nil {
		return err
	}
	var chain signed.RootChain
	var hasChain bool
	var err, kekErr error
	snap.View(func(v controlstore.View) {
		chain, hasChain, err = keys.RootChainOf(v)
		kekErr = keys.CheckKEK(v, o.KEK, o.PreviousKEK)
	})
	if err != nil {
		return err
	}
	want, _, werr := opened.Header.RootChain.Newest()
	got, _, gerr := chain.Newest()
	if !hasChain || werr != nil || gerr != nil || got.KeyID != want.KeyID {
		return errors.New("the restored trust root is not the root the backup's header names")
	}
	return kekErr
}

// issuePeer issues the replica's peer certificate from the restored peer CA.
func issuePeer(snap *controlstore.Snapshot, key *ecdsa.PrivateKey, id string, o RestoreOptions) ([]byte, *x509.Certificate, error) {
	st := snapshotStore{s: snap}
	custodian, err := keys.New(keys.Options{Store: st, KEK: o.KEK, PreviousKEK: o.PreviousKEK, Clock: o.Clock})
	if err != nil {
		return nil, nil, err
	}
	auth := pki.New(st, custodian, o.Clock, id)
	csr, err := x509.CreateCertificateRequest(rand.Reader, &x509.CertificateRequest{}, key)
	if err != nil {
		return nil, nil, err
	}
	leaf, err := auth.IssuePeer(csr, id, o.Advertise)
	if err != nil {
		return nil, nil, fmt.Errorf("issue this replica's peer certificate from the restored peer CA: %w", err)
	}
	ca, err := auth.CA(pki.KindPeer)
	if err != nil {
		return nil, nil, err
	}
	return leaf, ca, nil
}

// writeIdentity writes the restored replica's server ID, address and
// peer credential. The chain holds the peer CA as every issued one does:
// a joining replica finds the CA its join token pins there.
func writeIdentity(dir replicadir.Dir, id, advertise string, key *ecdsa.PrivateKey, leaf []byte, ca *x509.Certificate) error {
	if err := dir.Init(id, advertise); err != nil {
		return err
	}
	if err := dir.WriteKey(replicadir.Peer, key); err != nil {
		return err
	}
	if err := dir.WriteChain(replicadir.Peer, [][]byte{leaf, ca.Raw}); err != nil {
		return err
	}
	return dir.WritePeerCA(ca)
}

// clearRestore removes what a failed restore wrote, keeping the prepared
// key.
func clearRestore(dir string) error {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return err
	}
	for _, e := range entries {
		if e.Name() == PreparedKeyFile {
			continue
		}
		if err := os.RemoveAll(filepath.Join(dir, e.Name())); err != nil {
			return err
		}
	}
	return nil
}

// ReadSigned reads a Signed object's JSON form from a file.
func ReadSigned(path string) (signed.Envelope, error) {
	f, err := os.Open(path) //nolint:gosec // G304: a file the operator names.
	if err != nil {
		return signed.Envelope{}, err
	}
	defer func() { _ = f.Close() }()
	b, err := io.ReadAll(io.LimitReader(f, 2*signed.MaxPayload+1))
	if err != nil {
		return signed.Envelope{}, err
	}
	return signed.ParseEnvelope(b)
}

// Recovery is what a restored deployment keeps of its restore.
type Recovery struct {
	Hold    *Hold
	Restore *RestoreRecord
	// Retired are the deployments its retirement records name, oldest
	// first.
	Retired []signed.RetirementRecord
}

// RecoveryOf reads a deployment's recovery records from a view.
func RecoveryOf(v controlstore.View) (Recovery, error) {
	var out Recovery
	if r, ok := v.Record(BucketRecovery, KeyHold); ok {
		var h Hold
		if err := json.Unmarshal(r.Value, &h); err != nil {
			return Recovery{}, fmt.Errorf("backup: the hold record: %w", err)
		}
		out.Hold = &h
	}
	if r, ok := v.Record(BucketRecovery, KeyRestore); ok {
		var rec RestoreRecord
		if err := json.Unmarshal(r.Value, &rec); err != nil {
			return Recovery{}, fmt.Errorf("backup: the restore record: %w", err)
		}
		out.Restore = &rec
	}
	var err error
	v.Records(BucketRecovery, PrefixRetired, func(r controlstore.Record) bool {
		var env signed.Envelope
		var rr signed.RetirementRecord
		if err = json.Unmarshal(r.Value, &env); err == nil {
			err = json.Unmarshal(env.Payload, &rr)
		}
		if err != nil {
			err = fmt.Errorf("backup: retirement record %s: %w", r.Key, err)
			return false
		}
		out.Retired = append(out.Retired, rr)
		return true
	})
	return out, err
}
