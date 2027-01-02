// Copyright 2027 Revington
// SPDX-License-Identifier: Apache-2.0

package backupstream

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/ravindu-rev/ruralz/internal/controlstore"
)

// at is the fixed time of the tests.
func at() time.Time { return time.Date(2027, 1, 1, 8, 0, 0, 0, time.UTC) }

// v02 is the version of the tests.
func v02() controlstore.Version { return controlstore.Version{Major: 0, Minor: 2} }

// target is a Control Store in memory that a restore fills; it records the
// calls in their order.
type target struct {
	calls   []string
	objects map[controlstore.Digest][]byte
	snap    *controlstore.Snapshot
}

// Begin records the call.
func (t *target) Begin(context.Context) error {
	t.calls = append(t.calls, "begin")
	t.objects = map[controlstore.Digest][]byte{}
	return nil
}

// Put keeps an object that hashes to its digest.
func (t *target) Put(_ context.Context, d controlstore.Digest, h controlstore.ObjectHeader, r io.Reader) error {
	t.calls = append(t.calls, "put")
	data, err := io.ReadAll(r)
	if err != nil {
		return err
	}
	if controlstore.Sum(data) != d || int64(len(data)) != h.Size {
		return fmt.Errorf("object %s does not verify", d)
	}
	t.objects[d] = data
	return nil
}

// Commit keeps the state.
func (t *target) Commit(_ context.Context, snap *controlstore.Snapshot) error {
	t.calls = append(t.calls, "commit")
	t.snap = snap
	return nil
}

// deployment is a state that references two plans, and their objects.
func deployment(t *testing.T) (*controlstore.Machine, map[controlstore.Digest]controlstore.Object) {
	t.Helper()
	m := controlstore.NewMachine(v02())
	objects := map[controlstore.Digest]controlstore.Object{}
	apply := func(p controlstore.Proposal) {
		data, err := m.Prepare(p, at())
		if err != nil {
			t.Fatal(err)
		}
		if _, err := controlstore.Outcome(m.Apply(m.Index()+1, data)); err != nil {
			t.Fatal(err)
		}
	}
	apply(controlstore.Proposal{Ops: []controlstore.Op{controlstore.InitVersion{Version: v02()}}})
	m.SetConfiguration(m.Index()+1, []controlstore.Member{{ServerID: "old", Address: "old:8092", Voter: true}})
	for _, name := range []string{"a", "b"} {
		o := controlstore.Object{Kind: controlstore.KindPlan, Format: "plan.v1", Data: []byte(strings.Repeat(name, 100_000))}
		objects[o.Digest()] = o
		apply(controlstore.Proposal{Content: []controlstore.Object{o}, Ops: []controlstore.Op{
			controlstore.Put{Bucket: "rollouts", Key: name, Value: []byte(name), Refs: []controlstore.Digest{o.Digest()}},
		}})
	}
	return m, objects
}

// stream returns the backup of a deployment.
func stream(t *testing.T) ([]byte, controlstore.BackupInfo) {
	t.Helper()
	m, objects := deployment(t)
	released := 0
	src := Open(m.Snapshot(), "0.2.7", func(_ context.Context, d controlstore.Digest) (controlstore.Object, error) {
		return objects[d], nil
	}, func() { released++ })
	var buf bytes.Buffer
	info, err := WriteTo(t.Context(), &buf, src)
	if err != nil {
		t.Fatal(err)
	}
	src.Close()
	if released != 1 {
		t.Errorf("the pinned content was released %d times, want once", released)
	}
	return buf.Bytes(), info
}

// options are the options of a good restore.
func options() RestoreOptions {
	return RestoreOptions{Binary: v02(), Plan: controlstore.RestorePlan{
		ServerID: "new", Address: "new:8092", AnchorSet: controlstore.AnchorSet{Version: 9, Epoch: 9, Signed: []byte("a")},
		Fork: []byte("fork"), At: at(),
	}}
}

// TestRestoreOrder: a restore begins once it read the state, puts every
// object, and commits last, with the state its plan changed.
func TestRestoreOrder(t *testing.T) {
	data, info := stream(t)
	if info.Objects != 2 || info.BinaryVersion != "0.2.7" || info.Version != v02() || info.Index != 4 {
		t.Fatalf("BackupInfo = %+v", info)
	}
	tg := &target{}
	o := options()
	checked := false
	o.Check = func(*controlstore.Snapshot) error {
		checked = !slices.Contains(tg.calls, "commit")
		return nil
	}
	got, err := Restore(t.Context(), bytes.NewReader(data), o, tg)
	if err != nil {
		t.Fatal(err)
	}
	if want := []string{"begin", "put", "put", "commit"}; !slices.Equal(tg.calls, want) || !checked {
		t.Errorf("the calls are %v, checked before the commit: %t", tg.calls, checked)
	}
	if got.Index != info.Index+1 || got.Objects != 2 || got.BinaryVersion != "0.2.7" {
		t.Errorf("Restore = %+v", got)
	}
	tg.snap.View(func(v controlstore.View) {
		if m := v.Members(); len(m) != 1 || m[0].ServerID != "new" || v.Epoch() != 9 || !v.Revoked("old") {
			t.Errorf("the restored state has members %+v, epoch %d, old revoked %t", m, v.Epoch(), v.Revoked("old"))
		}
	})
}

// TestRestoreCommitsNothingItMustNot: of a stream that is cut, holds an
// object twice, lacks one or fails the caller's check, nothing commits.
func TestRestoreCommitsNothingItMustNot(t *testing.T) {
	data, _ := stream(t)
	// frameAt returns where the first frame of a type from the offset from on
	// starts: at the length before its header.
	frameAt := func(from int, header string) int { return from + bytes.Index(data[from:], []byte(header)) - 4 }
	first := frameAt(0, `{"t":"object"`)
	second := frameAt(first+5, `{"t":"object"`)
	end := frameAt(second, `{"t":"end"`)
	if first < 0 || second <= first || end <= second {
		t.Fatalf("frames at %d, %d, %d", first, second, end)
	}
	oneObject := func(n int) []byte { return fmt.Appendf(nil, "\x00\x00\x00\x17{\"t\":\"end\",\"objects\":%d}", n) }
	for _, tc := range []struct {
		name  string
		data  []byte
		check error
	}{
		{"cut inside an object", data[:second-1], nil},
		{"cut before the end", data[:end], nil},
		{"an object twice", slices.Concat(data[:second], data[first:second], data[second:]), nil},
		{"an object missing", slices.Concat(data[:second], oneObject(1)), nil},
		{"a wrong count", slices.Concat(data[:end], oneObject(3)), nil},
		{"the caller's check", data, errors.New("another trust root")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tg := &target{}
			o := options()
			o.Check = func(*controlstore.Snapshot) error { return tc.check }
			if _, err := Restore(t.Context(), bytes.NewReader(tc.data), o, tg); err == nil {
				t.Error("the restore succeeded")
			}
			if tg.snap != nil {
				t.Error("the restore committed")
			}
		})
	}
}

// TestBackupFailsWithItsCode: a backup that cannot read an object fails with
// RZ-CP-015 and releases what it pinned.
func TestBackupFailsWithItsCode(t *testing.T) {
	m, _ := deployment(t)
	released := false
	src := Open(m.Snapshot(), "0.2.7", func(_ context.Context, d controlstore.Digest) (controlstore.Object, error) {
		return controlstore.Object{}, fmt.Errorf("%w: %s", controlstore.ErrNotFound, d)
	}, func() { released = true })
	if _, err := WriteTo(t.Context(), io.Discard, src); controlstore.CodeOf(err) != controlstore.CodeBackup || !released {
		t.Errorf("WriteTo = %v, released %t, want %s", err, released, controlstore.CodeBackup)
	}
}
