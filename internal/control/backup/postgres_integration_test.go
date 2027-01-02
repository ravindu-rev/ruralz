// Copyright 2027 Revington
// SPDX-License-Identifier: Apache-2.0

//go:build integration

package backup

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/ravindu-rev/ruralz/internal/control/keys"
	"github.com/ravindu-rev/ruralz/internal/control/replicadir"
	"github.com/ravindu-rev/ruralz/internal/controlstore"
	"github.com/ravindu-rev/ruralz/internal/controlstore/controlstoretest/postgresserver"
	"github.com/ravindu-rev/ruralz/internal/controlstore/peernet"
	"github.com/ravindu-rev/ruralz/internal/controlstore/postgres"
	"github.com/ravindu-rev/ruralz/internal/controlstore/raft"
	"github.com/ravindu-rev/ruralz/internal/signed"
)

// openPostgres starts the replica whose data directory is dir on the database
// whose connection string urlFile holds, and waits until it leads.
func (b *backedUp) openPostgres(t *testing.T, dir, urlFile string) *postgres.Store {
	t.Helper()
	d := replicadir.Dir{Root: dir}
	id, _, err := d.ServerID()
	if err != nil {
		t.Fatal(err)
	}
	address, _, err := d.Advertise()
	if err != nil {
		t.Fatal(err)
	}
	s, err := postgres.Open(postgres.Config{
		DataDir: dir, ServerID: controlstore.ServerID(id), Address: address, URL: postgres.URLFile(urlFile), BinaryVersion: "0.2.0", Clock: b.clk, KEK: b.kek, MaxStreams: 1,
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), waitBound)
		defer cancel()
		if err := s.Shutdown(ctx); err != nil {
			t.Errorf("Shutdown = %v", err)
		}
	})
	ctx, cancel := context.WithTimeout(t.Context(), waitBound)
	defer cancel()
	if _, err := s.AwaitLeadership(ctx); err != nil {
		t.Fatalf("the restored replica does not lead: %v, %v", err, s.Halted())
	}
	return s
}

// TestRestoreIntoPostgres takes a deployment from Raft into a PostgreSQL
// database with a backup and a restore, and from there onto Raft again. What a
// restore promises holds in the database too: the data directory becomes that
// of its one voter, without a peer certificate, and a database that holds a
// Control Store takes no second one, which --prepare says already.
func TestRestoreIntoPostgres(t *testing.T) {
	s := postgresserver.Start(t, postgresserver.Process, postgresserver.Options{TLS: true})
	b := newBackedUp(t)
	url := b.write(t, "url", []byte(s.URL(postgresserver.Owner())+"\n"))
	list, _, err := b.svc.RevocationList(t.Context(), func(signed.RevocationList) ([]byte, error) { return []byte("{}"), nil })
	if err != nil {
		t.Fatal(err)
	}
	dir := filepath.Join(t.TempDir(), "restored")
	p, err := Prepare(t.Context(), PrepareOptions{Backup: b.file, DataDir: dir, Key: b.p256, KEK: b.kek, URLFile: url, BinaryVersion: "0.2.0", Clock: b.clk})
	if err != nil {
		t.Fatal(err)
	}
	o := b.options(t, dir, p)
	retired := b.signRetirement(t, b.root, p.RetirementRecord)
	o.URLFile, o.RevocationList, o.RetirementRecord = url, &list, &retired
	res, err := Restore(t.Context(), o)
	if err != nil {
		t.Fatal(err)
	}
	if res.ServerID == replicaID || res.Advertise != o.Advertise || res.Index != b.header.Index+1 || !res.StoreEpoch.Equal(b.clk.Now()) || !res.Revocations || !res.Retired {
		t.Errorf("Restore = %+v", res)
	}
	if got, want := names(t, dir), []string{"advertise", "content", "postgres", "server-id"}; !slices.Equal(got, want) {
		t.Errorf("the data directory holds %v, want %v", got, want)
	}
	store := b.openPostgres(t, dir, url)
	custodian := b.served(t, store, o, p.OnlineKey.KeyID, res)

	// The database is taken: nothing is prepared for it, and nothing restored.
	other := filepath.Join(t.TempDir(), "other")
	if _, err := Prepare(t.Context(), PrepareOptions{Backup: b.file, DataDir: other, Key: b.p256, KEK: b.kek, URLFile: url, BinaryVersion: "0.2.0", Clock: b.clk}); !refused(err, "DROP SCHEMA ruralz CASCADE") || code(err) != "RZ-CP-015" {
		t.Errorf("Prepare for a database that holds a Control Store = %v", err)
	}
	if got := names(t, other); len(got) > 0 {
		t.Errorf("Prepare for a database that holds a Control Store left %v", got)
	}
	second, q := b.prepare(t)
	again := b.options(t, second, q)
	again.URLFile = url
	if _, err := Restore(t.Context(), again); !refused(err, "DROP SCHEMA ruralz CASCADE") || code(err) != "RZ-CP-015" {
		t.Errorf("Restore into a database that holds a Control Store = %v", err)
	}
	if got := names(t, second); !slices.Equal(got, []string{PreparedKeyFile}) {
		t.Errorf("the refused restore left %v, want the prepared key alone", got)
	}

	// Back onto Raft, with a backup of the deployment in the database.
	back := &backedUp{rig: &rig{clk: b.clk, store: store, kek: b.kek, root: b.root, keys: custodian, x25519: b.x25519, p256: b.p256, recipients: b.recipients}}
	back.svc = back.service(nil)
	file, _ := back.take(t)
	back.file = back.write(t, "backup", file)
	if back.checked, err = Check(bytes.NewReader(file)); err != nil || back.checked.Signer != p.OnlineKey.KeyID || !back.checked.Header.StoreEpoch.Equal(res.StoreEpoch.Time) {
		t.Fatalf("the backup of the deployment in the database = %+v, %v, want one that the prepared key signed", back.checked, err)
	}
	dir, p = back.prepare(t)
	ln := listen(t)
	o = back.options(t, dir, p)
	o.Advertise = ln.Addr().String()
	onRaft, err := Restore(t.Context(), o)
	if err != nil {
		t.Fatal(err)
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
	served := openRaft(t, raft.Config{
		DataDir: dir, ServerID: controlstore.ServerID(onRaft.ServerID), Address: o.Advertise, Listener: ln, TLS: peernet.StaticTLS{Cert: credential(chain, key), Pool: nil}, Clock: b.clk,
	})
	err = served.View(func(v controlstore.View) {
		if m := v.Members(); len(m) != 1 || string(m[0].ServerID) != onRaft.ServerID || !v.Revoked(controlstore.ServerID(res.ServerID)) || !v.Revoked(replicaID) {
			t.Errorf("the members after the way back = %+v, want the restored replica alone and the ones before it revoked", m)
		}
		for _, bucket := range []string{"access-users", "access-bindings", "sources"} {
			if _, ok := v.Record(bucket, "k"); !ok {
				t.Errorf("the record of %s was lost on the way back", bucket)
			}
		}
		if epoch, err := onRaft.StoreEpoch.Nanos(); err != nil || v.Epoch() != epoch {
			t.Errorf("the storeEpoch after the way back is %d, want %d", v.Epoch(), epoch)
		}
	})
	if err != nil {
		t.Fatal(err)
	}
	if got, err := served.Content(t.Context(), b.object.Digest()); err != nil || !bytes.Equal(got.Data, b.object.Data) {
		t.Errorf("the content object after the way back: %v", err)
	}
	if _, err := keys.New(keys.Options{Store: served, KEK: b.kek, Clock: b.clk}); err != nil {
		t.Errorf("the keys after the way back: %v", err)
	}
}

// TestRestoredDatabaseWithThePreparedKeyLeft: when the prepared key cannot be
// removed once the database took the Control Store, the restore fails and says
// what is left: the replica's data directory stays, and serves the database as
// soon as that key is gone.
func TestRestoredDatabaseWithThePreparedKeyLeft(t *testing.T) {
	s := postgresserver.Start(t, postgresserver.Process, postgresserver.Options{TLS: true})
	b := newBackedUp(t)
	url := b.write(t, "url", []byte(s.URL(postgresserver.Owner())+"\n"))
	list, _, err := b.svc.RevocationList(t.Context(), func(signed.RevocationList) ([]byte, error) { return []byte("{}"), nil })
	if err != nil {
		t.Fatal(err)
	}
	dir, p := b.prepare(t)
	o := b.options(t, dir, p)
	retired := b.signRetirement(t, b.root, p.RetirementRecord)
	o.URLFile, o.RevocationList, o.RetirementRecord = url, &list, &retired
	o.removeKey = func(string) error { return errors.New("the disk went away") }
	_, err = Restore(t.Context(), o)
	if !refused(err, "the database holds the restored Control Store, and "+dir+" is the data directory of the replica that serves it, which starts once you removed "+PreparedKeyFile+": the disk went away") || code(err) != "RZ-CP-015" {
		t.Errorf("Restore = %v, want RZ-CP-015 and what is left", err)
	}
	if got, want := names(t, dir), []string{"advertise", "content", "postgres", PreparedKeyFile, "server-id"}; !slices.Equal(got, want) {
		t.Errorf("the data directory holds %v, want %v", got, want)
	}
	if err := os.Remove(filepath.Join(dir, PreparedKeyFile)); err != nil {
		t.Fatal(err)
	}
	id, _, err := replicadir.Dir{Root: dir}.ServerID()
	if err != nil {
		t.Fatal(err)
	}
	b.served(t, b.openPostgres(t, dir, url), o, p.OnlineKey.KeyID, Restored{ServerID: id, StoreEpoch: signed.Time{Time: b.clk.Now()}})
}
