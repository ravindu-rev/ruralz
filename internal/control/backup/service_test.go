// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package backup

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/hpke"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/ravindu-rev/ruralz/internal/clock/clocktest"
	"github.com/ravindu-rev/ruralz/internal/control/fleet"
	"github.com/ravindu-rev/ruralz/internal/control/keys"
	"github.com/ravindu-rev/ruralz/internal/controlstore"
	"github.com/ravindu-rev/ruralz/internal/controlstore/controlstoretest"
	"github.com/ravindu-rev/ruralz/internal/signed"
	"github.com/ravindu-rev/ruralz/internal/ulid"
)

// TestBackupToEveryRecipient takes a backup encrypted to an X25519 and a
// P-256 key: each private key alone opens it, a third key does not, and
// without a key its header and signature check out against the deployment.
func TestBackupToEveryRecipient(t *testing.T) {
	r, m := newMemRig(t, 3*ChunkSize)
	r.clk.Advance(time.Minute)
	var index, epoch uint64
	r.view(t, func(v controlstore.View) { index, epoch = v.Index(), v.Epoch() })
	file, res := r.take(t)

	c, err := Check(bytes.NewReader(file))
	if err != nil {
		t.Fatal(err)
	}
	h := c.Header
	if h.Index != index || !h.StoreEpoch.Equal(signed.TimeOf(epoch).Time) || h.ServerCAFingerprint != r.serverCA(t) || !h.Created.Equal(r.clk.Now()) || h.Version != controlstoretest.StoreVersion().String() || h.BinaryVersion != "0.2.0" {
		t.Errorf("Header = %+v, want the deployment's at index %d and storeEpoch %d", h, index, epoch)
	}
	if id, err := ulid.Parse(h.ID); err != nil || !id.Time().Equal(r.clk.Now()) {
		t.Errorf("the backup's ID %s is of %v, %v, want the clock's time", h.ID, id.Time(), err)
	}
	tr, err := r.keys.Trust()
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(h.RootChain, tr.Chain) || !reflect.DeepEqual(&h.AnchorSet, tr.SignedAnchorSet) || c.Signer != tr.KeyID(keys.KeyActive) {
		t.Errorf("the backup verifies through %+v and %+v, signed by %s, want the accepted anchor set and the active key", h.RootChain, h.AnchorSet, c.Signer)
	}
	if c.Manifest.PlaintextDigest != digestText(sum(m.stream)) {
		t.Errorf("the manifest signs plaintext %s, want the stream's %s", c.Manifest.PlaintextDigest, digestText(sum(m.stream)))
	}
	if err := signed.Verify(res.Manifest, r.online(t).Public()); err != nil || res.Manifest.KeyID != c.Signer {
		t.Errorf("Stream returned the manifest %+v: %v", res.Manifest, err)
	}

	for name, k := range map[string]Key{"X25519": r.x25519, "P-256": r.p256} {
		o, err := Open(bytes.NewReader(file), k)
		if err != nil {
			t.Errorf("Open with the %s key: %v", name, err)
			continue
		}
		pt, err := o.reopen(bytes.NewReader(file))
		if err != nil {
			t.Fatal(err)
		}
		if got, err := io.ReadAll(pt); err != nil || !bytes.Equal(got, m.stream) {
			t.Errorf("the %s key opens %d bytes, %v, want the stream", name, len(got), err)
		}
	}
	for name, kem := range map[string]uint16{"X25519": KEMX25519, "P-256": KEMP256} {
		_, stranger := newRecipient(t, kem)
		if _, err := Open(bytes.NewReader(file), stranger); !refused(err, "the backup is not encrypted to key "+stranger.KeyID) {
			t.Errorf("Open with another %s key = %v", name, err)
		}
	}
	// The same key ID with another key's half: the sealed data key does
	// not open.
	_, wrong := newRecipient(t, KEMX25519)
	wrong.KeyID = r.x25519.KeyID
	if _, err := Open(bytes.NewReader(file), wrong); !refused(err, "does not open") || !errors.Is(err, ErrFormat) {
		t.Errorf("Open with a key of another's ID = %v", err)
	}

	// The documented HPKE suite and info open each sealed data key.
	for i, k := range []Key{r.x25519, r.p256} {
		e := h.Recipients[i]
		rcpt, err := hpke.NewRecipient(e.Enc, k.priv, hpke.HKDFSHA256(), hpke.AES256GCM(), []byte("ruralz backup v1"))
		if err != nil {
			t.Fatal(err)
		}
		if key, err := rcpt.Open(nil, e.SealedKey); err != nil || len(key) != 32 {
			t.Errorf("recipient %d's data key = %d bytes, %v, want 32", i, len(key), err)
		}
	}
}

// TestBackupsShareNothing: two backups of one state have their own IDs,
// data keys and encapsulated keys.
func TestBackupsShareNothing(t *testing.T) {
	r, _ := newMemRig(t, 100)
	a, _ := r.take(t)
	b, _ := r.take(t)
	pa, pb := split(t, a), split(t, b)
	if bytes.Equal(pa.frames[0], pb.frames[0]) {
		t.Error("two backups of one stream hold the same ciphertext")
	}
	ca, errA := Check(bytes.NewReader(a))
	cb, errB := Check(bytes.NewReader(b))
	if errA != nil || errB != nil {
		t.Fatal(errA, errB)
	}
	if ca.Header.ID == cb.Header.ID || bytes.Equal(ca.Header.Recipients[0].Enc, cb.Header.Recipients[0].Enc) || bytes.Equal(ca.Header.Recipients[0].SealedKey, cb.Header.Recipients[0].SealedKey) {
		t.Errorf("two backups share an ID or a sealed key: %+v and %+v", ca.Header, cb.Header)
	}
}

// TestBackupNeeds refuses a backup before its first byte when it lacks a
// recipient, a usable online key or a consistent trust, releasing the
// state it took.
func TestBackupNeeds(t *testing.T) {
	stranger := func(o *ServiceOptions) {
		o.Signer = func() (signed.Signer, error) { return signed.KeySigner{Key: newECKey(t)}, nil }
	}
	for _, tt := range []struct {
		name string
		edit func(*testing.T, *rig, *memStore, *ServiceOptions)
		code string
		want string
		// took is whether the refusal comes after the state was taken.
		took bool
	}{
		{"no recipients", func(_ *testing.T, _ *rig, _ *memStore, o *ServiceOptions) {
			o.Recipients = func() ([]Recipient, error) { return nil, nil }
		}, "RZ-CP-015", "backup.recipientFiles names no public key", false},
		{"unreadable recipients", func(_ *testing.T, _ *rig, _ *memStore, o *ServiceOptions) {
			o.Recipients = func() ([]Recipient, error) { return LoadRecipients([]string{"/nonexistent/key"}) }
		}, "RZ-CP-015", "backup.recipientFiles[0]: ", false},
		{"no usable online key", func(t *testing.T, _ *rig, _ *memStore, o *ServiceOptions) {
			bare, _ := newBareMemRig(t, 0)
			o.Signer = bare.keys.Signer
		}, "RZ-CP-014", "no accepted anchor set lists an online key", false},
		{"an online key that is not P-256", func(_ *testing.T, _ *rig, _ *memStore, o *ServiceOptions) {
			o.Signer = func() (signed.Signer, error) { return keylessSigner{}, nil }
		}, "RZ-CP-014", "the online key: ", false},
		{"a store that takes no backup", func(_ *testing.T, _ *rig, m *memStore, _ *ServiceOptions) {
			m.openErr = controlstore.ErrHalted
		}, "", "controlstore: replica halted", false},
		{"no accepted anchor set", func(t *testing.T, _ *rig, m *memStore, o *ServiceOptions) {
			_, bare := newBareMemRig(t, 0)
			m.Store = bare.Store
			stranger(o)
		}, "RZ-CP-014", "no anchor set is accepted yet", true},
		{"no server CA", func(_ *testing.T, _ *rig, m *memStore, o *ServiceOptions) {
			m.Store = controlstoretest.New(clocktest.New(testStart))
			stranger(o)
		}, "RZ-CP-015", "pki: the CA does not exist yet: server", true},
		{"a signer the accepted anchor set does not list", func(_ *testing.T, _ *rig, _ *memStore, o *ServiceOptions) {
			stranger(o)
		}, "RZ-CP-014", "is not in the backed-up anchor set", true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			r, m := newMemRig(t, 10)
			s := r.service(func(o *ServiceOptions) { tt.edit(t, r, m, o) })
			_, err := s.Open()
			if !refused(err, tt.want) || code(err) != tt.code {
				t.Errorf("Open = %v, want %s %q", err, tt.code, tt.want)
			}
			if want := map[bool]int{true: 1}[tt.took]; m.closed != want {
				t.Errorf("Open closed %d sources, want %d", m.closed, want)
			}
		})
	}
}

// keylessSigner is a signer without a P-256 key.
type keylessSigner struct{}

func (keylessSigner) Public() *ecdsa.PublicKey { return nil }

func (keylessSigner) SignDigest(context.Context, []byte) ([]byte, error) { return nil, nil }

// failingSigner is the deployment's signer whose service went away.
type failingSigner struct{ signed.Signer }

func (failingSigner) SignDigest(context.Context, []byte) ([]byte, error) {
	return nil, errors.New("the signer is unreachable")
}

// limitWriter fails once n bytes were written.
type limitWriter struct {
	w io.Writer
	n int
}

func (l *limitWriter) Write(p []byte) (int, error) {
	if len(p) > l.n {
		return 0, errors.New("the client went away")
	}
	l.n -= len(p)
	return l.w.Write(p)
}

// TestBackupFailures fails a backup at every step after its first byte:
// the bytes sent hold no trailer, so they never check, and nothing is
// recorded or audited. Only a client that leaves during the trailer had
// its backup recorded.
func TestBackupFailures(t *testing.T) {
	const size = 2 * ChunkSize
	for _, tt := range []struct {
		name string
		fail func(*rig, *memStore, *ServiceOptions)
		// limit is how many bytes the client takes, given the sizes of a
		// whole backup's header, stream and trailer; nil takes all.
		limit func(head, stream, trailer int) int
		// entry fails the audit entry.
		entry    bool
		code     string
		want     string
		recorded bool
	}{
		{name: "the client leaves during the header", limit: func(int, int, int) int { return 0 }, code: "RZ-CP-015", want: "the client went away"},
		{name: "the client leaves during the stream", limit: func(head, _, _ int) int { return head + 10 }, code: "RZ-CP-015", want: "the client went away"},
		{name: "the client leaves during the last chunk", limit: func(head, stream, _ int) int { return head + stream - 1 }, code: "RZ-CP-015", want: "the client went away"},
		{name: "the client leaves during the trailer", limit: func(head, stream, trailer int) int { return head + stream + trailer - 1 }, code: "RZ-CP-015", want: "the client went away", recorded: true},
		{name: "a content object is gone", fail: func(_ *rig, m *memStore, _ *ServiceOptions) {
			m.writeErr = controlstore.Errorf(controlstore.ErrBackup, "backup at index %d: %w", 7, errors.New("no copy of the object"))
		}, code: "RZ-CP-015", want: "no copy of the object"},
		{name: "the online key does not sign", fail: func(r *rig, _ *memStore, o *ServiceOptions) {
			o.Signer = func() (signed.Signer, error) { return failingSigner{r.online(t)}, nil }
		}, code: "RZ-CP-014", want: "the signer is unreachable"},
		{name: "the audit entry fails", entry: true, code: "RZ-CP-015", want: "no entry"},
		{name: "the replica stops leading", fail: func(_ *rig, m *memStore, _ *ServiceOptions) { m.SetLeading(false) }, code: "RZ-CP-015", want: "record: RZ-CP-004: "},
	} {
		t.Run(tt.name, func(t *testing.T) {
			r, m := newMemRig(t, size)
			whole, _ := r.take(t)
			p := split(t, whole)
			before := state(t, r)
			s := r.service(func(o *ServiceOptions) {
				if tt.fail != nil {
					tt.fail(r, m, o)
				}
			})
			pending, err := s.Open()
			if err != nil {
				t.Fatal(err)
			}
			defer pending.Close()
			var out bytes.Buffer
			w := &limitWriter{w: &out, n: 1 << 30}
			if tt.limit != nil {
				w.n = tt.limit(len(p.head), len(whole)-len(p.head)-len(p.trailer)-4, len(p.trailer))
			}
			_, err = pending.Stream(t.Context(), w, "user alice", func(rec Record) ([]byte, error) {
				if tt.entry {
					return nil, errors.New("no entry")
				}
				return auditBackup(rec)
			})
			if !refused(err, tt.want) || code(err) != tt.code {
				t.Errorf("Stream = %v, want %s once and %q", err, tt.code, tt.want)
			}
			if err != nil && !strings.Contains(err.Error(), pending.Header().ID) {
				t.Errorf("Stream = %v, want it to name backup %s", err, pending.Header().ID)
			}
			if _, err := Check(bytes.NewReader(out.Bytes())); !errors.Is(err, ErrFormat) {
				t.Errorf("Check of the %d bytes sent = %v, want ErrFormat", out.Len(), err)
			}
			if after := state(t, r); (after != before) != tt.recorded {
				t.Errorf("the backup went from %+v to %+v, want recorded %t", before, after, tt.recorded)
			}
		})
	}
}

// backups counts a deployment's backup records and audit entries, and
// names its newest recorded backup.
type backups struct {
	records, entries int
	newest           string
}

// state reads a deployment's backups.
func state(t *testing.T, r *rig) backups {
	t.Helper()
	recs, err := r.svc.List()
	if err != nil {
		t.Fatal(err)
	}
	out := backups{records: len(recs)}
	r.view(t, func(v controlstore.View) {
		out.entries = len(v.AuditEntries())
		b, _ := v.Backup()
		out.newest = b.ID
	})
	return out
}

// TestBackupRecords records each completed backup with its audit entry in
// one entry: the list answers them newest first, and the Control Store
// knows the newest, whose index says which audit segments it holds.
func TestBackupRecords(t *testing.T) {
	r, m := newMemRig(t, ChunkSize)
	if recs, err := r.svc.List(); err != nil || len(recs) != 0 {
		t.Errorf("List without a backup = %+v, %v", recs, err)
	}
	var taken []Result
	for range 3 {
		r.clk.Advance(time.Hour)
		proposals := m.Proposals
		file, res := r.take(t)
		if m.Proposals != proposals+1 {
			t.Errorf("a backup committed %d entries, want 1", m.Proposals-proposals)
		}
		taken = append(taken, res)
		rec := res.Record
		p := split(t, file)
		if rec.Size != int64(len(file)) || rec.Digest != digestText(sum(p.head)) || !rec.At.Equal(r.clk.Now()) || rec.By != "user alice" ||
			!slices.Equal(rec.Recipients, []string{r.x25519.KeyID, r.p256.KeyID}) || rec.Index == 0 {
			t.Errorf("Record = %+v of a file of %d bytes", rec, len(file))
		}
		r.view(t, func(v controlstore.View) {
			if b, ok := v.Backup(); !ok || b.ID != rec.ID || b.Index != rec.Index || !b.At.Equal(rec.At) {
				t.Errorf("the Control Store's backup = %+v, %t, want %+v", b, ok, rec)
			}
			entries := v.AuditEntries()
			if got := string(entries[len(entries)-1].Data); got != `{"backup":"`+rec.ID+`"}` {
				t.Errorf("the last audit entry = %s, want the backup's", got)
			}
		})
	}
	recs, err := r.svc.List()
	if err != nil || len(recs) != 3 {
		t.Fatalf("List = %+v, %v, want 3 backups", recs, err)
	}
	for i, rec := range recs {
		if want := taken[2-i].Record; !reflect.DeepEqual(rec, want) {
			t.Errorf("List()[%d] = %+v, want %+v", i, rec, want)
		}
	}
	r.propose(t, controlstore.Proposal{Ops: []controlstore.Op{controlstore.Put{Bucket: bucketBackups, Key: "z", Value: []byte(`{"id":1}`)}}})
	if _, err := r.svc.List(); !refused(err, "backup record z: ") {
		t.Errorf("List with a malformed record = %v", err)
	}
}

// TestBackupRecordSweep deletes the backup records older than the audit
// retention, and no other.
func TestBackupRecordSweep(t *testing.T) {
	r, m := newMemRig(t, 10)
	const day = 24 * time.Hour
	var ids []string
	for range 3 {
		_, res := r.take(t)
		ids = append(ids, res.Record.ID)
		r.clk.Advance(day)
	}
	sweep := func(retention time.Duration, want int, left ...string) {
		t.Helper()
		if n, err := r.svc.Sweep(t.Context(), retention); err != nil || n != want {
			t.Errorf("Sweep(%v) = %d, %v, want %d", retention, n, err, want)
		}
		recs, err := r.svc.List()
		if err != nil {
			t.Fatal(err)
		}
		var got []string
		for _, rec := range recs {
			got = append(got, rec.ID)
		}
		if !slices.Equal(got, left) {
			t.Errorf("after Sweep(%v) the backups are %v, want %v", retention, got, left)
		}
	}
	// The records are 1, 2 and 3 days old; one exactly the retention old
	// stays.
	proposals := m.Proposals
	sweep(3*day, 0, ids[2], ids[1], ids[0])
	if m.Proposals != proposals {
		t.Error("a sweep of nothing committed an entry")
	}
	sweep(2*day, 1, ids[2], ids[1])
	m.SetLeading(false)
	if _, err := r.svc.Sweep(t.Context(), 0); controlstore.CodeOf(err) != controlstore.CodeNoLeader {
		t.Errorf("Sweep on a follower = %v, want %s", err, controlstore.CodeNoLeader)
	}
	m.SetLeading(true)
	sweep(0, 2)
}

// TestBackupRecordSweepTakesAnyBacklog: more expired records than one
// 1 MiB Raft entry can delete, as a shortened retention leaves, are all
// deleted by one sweep, in several entries.
func TestBackupRecordSweepTakesAnyBacklog(t *testing.T) {
	r, m := newMemRig(t, 0)
	const expired = 12000
	var ops []controlstore.Op
	for i := range expired {
		b, err := json.Marshal(Record{ID: fmt.Sprintf("%026d", i), At: r.clk.Now(), StoreEpoch: signed.Time{Time: testStart}})
		if err != nil {
			t.Fatal(err)
		}
		ops = append(ops, controlstore.Put{Bucket: bucketBackups, Key: fmt.Sprintf("%026d", i), Value: b})
	}
	for batch := range slices.Chunk(ops, 1000) {
		r.propose(t, controlstore.Proposal{Ops: batch})
	}
	r.clk.Advance(48 * time.Hour)
	_, kept := r.take(t)
	before := m.Proposals
	if n, err := r.svc.Sweep(t.Context(), 24*time.Hour); err != nil || n != expired {
		t.Errorf("Sweep of %d expired records = %d, %v", expired, n, err)
	}
	if m.Proposals-before < 2 {
		t.Errorf("the sweep took %d entries, want several", m.Proposals-before)
	}
	if recs, err := r.svc.List(); err != nil || len(recs) != 1 || recs[0].ID != kept.Record.ID {
		t.Errorf("the sweep left %d records, %v, want the newest backup's alone", len(recs), err)
	}
}

// node returns a Node record, revoked when at is not zero.
func node(id string, at time.Time, serials ...string) fleet.Node {
	return fleet.Node{ID: id, Cluster: "eu", Environment: "prod", EnrolledAt: testStart, Serials: serials, NotAfter: testStart.Add(24 * time.Hour), RevokedAt: at}
}

// putNodes commits Node records.
func (r *rig) putNodes(t *testing.T, nodes ...fleet.Node) {
	t.Helper()
	var ops []controlstore.Op
	for _, n := range nodes {
		op, err := fleet.Put(fleet.BucketNodes, n.ID, n, controlstore.Cond{})
		if err != nil {
			t.Fatal(err)
		}
		ops = append(ops, op)
	}
	r.propose(t, controlstore.Proposal{Ops: ops})
}

// Node IDs of the revocation tests, in order.
const (
	node1 = "01KE5A3P0000000000000000N1"
	node2 = "01KE5A3P0000000000000000N2"
	node3 = "01KE5A3P0000000000000000N3"
)

// TestRevocationList signs the revoked Nodes' node.ids and serials, from
// the records Enrollment and ruralz node revoke write, sorted and each
// once, at the applied index; the download commits its audit entry.
func TestRevocationList(t *testing.T) {
	r, _ := newMemRig(t, 10)
	auditList := func(l signed.RevocationList) ([]byte, error) { return json.Marshal(l) }
	env, list, err := r.svc.RevocationList(t.Context(), auditList)
	if err != nil {
		t.Fatal(err)
	}
	if list.NodeIDs == nil || list.Serials == nil || len(list.NodeIDs)+len(list.Serials) != 0 || !strings.Contains(string(env.Payload), `"nodeIds":[]`) {
		t.Errorf("a list without revocations = %+v, payload %s, want two empty arrays", list, env.Payload)
	}

	at := testStart.Add(time.Minute)
	r.putNodes(t, node(node3, at, "9f", "1a"), node(node1, at, "1a", "2b"), node(node2, time.Time{}, "3c"))
	var index, epoch uint64
	r.view(t, func(v controlstore.View) { index, epoch = v.Index(), v.Epoch() })
	env, list, err = r.svc.RevocationList(t.Context(), auditList)
	if err != nil {
		t.Fatal(err)
	}
	want := signed.RevocationList{Index: index, StoreEpoch: signed.TimeOf(epoch), NodeIDs: []string{node1, node3}, Serials: []string{"1a", "2b", "9f"}}
	if !reflect.DeepEqual(list, want) {
		t.Errorf("RevocationList = %+v, want %+v", list, want)
	}
	var got signed.RevocationList
	online := r.online(t).Public()
	id, err := signed.KeyID(online)
	if err != nil {
		t.Fatal(err)
	}
	if err := signed.Open(env, map[string]*ecdsa.PublicKey{id: online}, &got); err != nil || !reflect.DeepEqual(got, want) {
		t.Errorf("the signed list = %+v, %v, want %+v", got, err, want)
	}
	r.view(t, func(v controlstore.View) {
		entries := v.AuditEntries()
		if want, _ := auditList(want); string(entries[len(entries)-1].Data) != string(want) {
			t.Errorf("the last audit entry = %s, want the download's", entries[len(entries)-1].Data)
		}
	})
}

// TestRevocationListRefusals answers no list without a usable online key,
// a readable state or its audit entry.
func TestRevocationListRefusals(t *testing.T) {
	noEntry := func(signed.RevocationList) ([]byte, error) { return []byte("{}"), nil }
	for _, tt := range []struct {
		name  string
		edit  func(*testing.T, *rig, *memStore, *ServiceOptions)
		entry func(signed.RevocationList) ([]byte, error)
		code  string
		want  string
	}{
		{"no usable online key", func(t *testing.T, _ *rig, _ *memStore, o *ServiceOptions) {
			bare, _ := newBareMemRig(t, 0)
			o.Signer = bare.keys.Signer
		}, noEntry, "RZ-CP-014", "no accepted anchor set lists an online key"},
		{"the online key does not sign", func(t *testing.T, r *rig, _ *memStore, o *ServiceOptions) {
			o.Signer = func() (signed.Signer, error) { return failingSigner{r.online(t)}, nil }
		}, noEntry, "RZ-CP-014", "the signer is unreachable"},
		{"an unreadable Node record", func(t *testing.T, r *rig, _ *memStore, _ *ServiceOptions) {
			r.propose(t, controlstore.Proposal{Ops: []controlstore.Op{controlstore.Put{Bucket: fleet.BucketNodes, Key: "n", Value: []byte(`{"id":1}`)}}})
		}, noEntry, "RZ-CP-015", "nodes"},
		{"a revoked Node with a malformed node.id", func(t *testing.T, r *rig, _ *memStore, _ *ServiceOptions) {
			r.putNodes(t, node("n1", testStart))
		}, noEntry, "RZ-CP-015", "the Node revocation list: "},
		{"more revoked Nodes than a Signed object holds", func(t *testing.T, r *rig, _ *memStore, _ *ServiceOptions) {
			var nodes []fleet.Node
			for i := range 12000 {
				nodes = append(nodes, node(fmt.Sprintf("%026d", i), testStart, fmt.Sprintf("a%031x", i), fmt.Sprintf("b%031x", i)))
			}
			for batch := range slices.Chunk(nodes, 1000) {
				r.putNodes(t, batch...)
			}
		}, noEntry, "RZ-CP-015", "the Node revocation list: signed: invalid content: a payload of "},
		{"no audit entry", nil, func(signed.RevocationList) ([]byte, error) { return nil, errors.New("no entry") }, "", "no entry"},
		{"a replica that does not lead", func(_ *testing.T, _ *rig, m *memStore, _ *ServiceOptions) { m.SetLeading(false) }, noEntry, "", "RZ-CP-004: "},
	} {
		t.Run(tt.name, func(t *testing.T) {
			r, m := newMemRig(t, 10)
			s := r.service(func(o *ServiceOptions) {
				if tt.edit != nil {
					tt.edit(t, r, m, o)
				}
			})
			env, _, err := s.RevocationList(t.Context(), tt.entry)
			if !refused(err, tt.want) || code(err) != tt.code || len(env.Payload) != 0 {
				t.Errorf("RevocationList = %+v, %v, want %s %q", env, err, tt.code, tt.want)
			}
		})
	}
}

// TestCheckRevocationList accepts a list an online key of the backup's
// anchor set signed at or after the backup's index, and refuses one of
// another key, storeEpoch or an earlier index, which may miss a
// revocation the backup holds. The backup's own trailer, which the online
// key signed at that index, is no list that revokes nothing.
func TestCheckRevocationList(t *testing.T) {
	r, _ := newMemRig(t, 10)
	file, _ := r.take(t)
	c, err := Check(bytes.NewReader(file))
	if err != nil {
		t.Fatal(err)
	}
	list := signed.RevocationList{Index: c.Header.Index, StoreEpoch: c.Header.StoreEpoch, NodeIDs: []string{node1}, Serials: []string{"1a"}}
	online := func(t *testing.T, edit func(*signed.RevocationList)) signed.Envelope {
		t.Helper()
		l := list
		if edit != nil {
			edit(&l)
		}
		env, err := signed.Sign(t.Context(), r.online(t), l)
		if err != nil {
			t.Fatal(err)
		}
		return env
	}
	for _, tt := range []struct {
		name string
		env  func(*testing.T) signed.Envelope
		want string
	}{
		{"at the backup's index", func(t *testing.T) signed.Envelope { return online(t, nil) }, ""},
		{"after the backup's index", func(t *testing.T) signed.Envelope {
			return online(t, func(l *signed.RevocationList) { l.Index += 100 })
		}, ""},
		{"before the backup's index", func(t *testing.T) signed.Envelope {
			return online(t, func(l *signed.RevocationList) { l.Index-- })
		}, "the revocation list is at index "},
		{"of another storeEpoch", func(t *testing.T) signed.Envelope {
			return online(t, func(l *signed.RevocationList) { l.StoreEpoch = signed.Time{Time: l.StoreEpoch.Add(time.Second)} })
		}, "the revocation list is of another storeEpoch than the backup"},
		{"with unsorted node.ids", func(t *testing.T) signed.Envelope {
			return online(t, func(l *signed.RevocationList) { l.NodeIDs = []string{node2, node1} })
		}, "the revocation list: signed: invalid content"},
		{"signed by another key", func(t *testing.T) signed.Envelope { return sign(t, newECKey(t), list) }, "is not trusted"},
		{"signed by the trust root", func(t *testing.T) signed.Envelope { return sign(t, r.root, list) }, "is not trusted"},
		{"changed after it was signed", func(t *testing.T) signed.Envelope {
			env := online(t, nil)
			env.Payload = bytes.Replace(env.Payload, []byte(node1), []byte(node2), 1)
			return env
		}, "the signature does not verify"},
		{"the backup's own trailer", func(t *testing.T) signed.Envelope {
			env, err := signed.ParseEnvelope(split(t, file).trailer)
			if err != nil {
				t.Fatal(err)
			}
			return env
		}, "a revocation list holds nodeIds and serials"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			l, err := CheckRevocationList(c, tt.env(t))
			if !refused(err, tt.want) {
				t.Errorf("CheckRevocationList = %+v, %v, want %q", l, err, tt.want)
			}
		})
	}
}
