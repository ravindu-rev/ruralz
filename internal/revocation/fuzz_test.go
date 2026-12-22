// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package revocation

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	"github.com/ravindu-rev/ruralz/internal/clock/clocktest"
	"github.com/ravindu-rev/ruralz/internal/nodedir"
	"github.com/ravindu-rev/ruralz/internal/signed"
)

// FuzzParseItem: an accepted item is valid, written it reads back as the
// same item, by an operator's reader and a feed's alike, and it names a
// credential the list can enforce.
func FuzzParseItem(f *testing.F) {
	for _, i := range everyItem() {
		b, err := json.Marshal(i)
		if err != nil {
			f.Fatal(err)
		}
		f.Add(b)
	}
	f.Add([]byte(`{"type":"certificate","issuer":"O = Ex\\2Cample, CN = \\C3\\A9","serial":"00:1A:2B","notAfter":"2026-09-27T12:00:00Z"}`))
	f.Add([]byte(`{"type":"basic","username":"\u0000\ud83d\ude00"}`))
	f.Fuzz(func(t *testing.T, b []byte) {
		i, err := ParseItem(b)
		if err != nil {
			return
		}
		if err := i.Validate(); err != nil {
			t.Fatalf("an accepted item is not valid: %v", err)
		}
		out, err := json.Marshal(i)
		if err != nil {
			t.Fatal(err)
		}
		if back, err := ParseItem(out); err != nil || back != i {
			t.Fatalf("%s reads back as %+v, %v", out, back, err)
		}
		if back, ok := ReadItem(out); !ok || back != i {
			t.Fatalf("%s reads from a feed as %+v, %v", out, back, ok)
		}
		if i.Credential() == "" || entryOf(i).kind == kindNone {
			t.Fatalf("%s names no credential", out)
		}
	})
}

// FuzzStoredFeed: whatever happened to a Node's stored feed, reading it
// back enforces nothing that no trusted key signed, and the next update
// makes it whole.
func FuzzStoredFeed(f *testing.F) {
	s := newSigner(f)
	header := encodeLine(fileLine{Format: fileFormat, ID: "x", Cluster: testCluster})
	good := bytes.Join([][]byte{header, entryLine(s.entry(1, user(1))), entryLine(s.entry(2, user(2))), markLine(s.mark(2, t0()))}, nil)
	f.Add(good)
	f.Add(good[:len(good)-20])
	f.Add(bytes.Join([][]byte{header, markLine(s.mark(9, t0())), entryLine(s.entry(2, Item{Type: TypeCollected, Through: 2})), entryLine(newSigner(f).entry(1, user(9)))}, nil))
	f.Add([]byte("{}\n"))
	f.Add([]byte(nil))
	update := s.mark(3, t0().Add(1))
	third := s.entry(3, user(3))
	first, second := s.entry(1, user(1)), s.entry(2, user(2))
	f.Fuzz(func(t *testing.T, content []byte) {
		dir, err := nodedir.Open(filepath.Join(t.TempDir(), "data"))
		if err != nil {
			t.Fatal(err)
		}
		lock, err := dir.TryLock()
		if err != nil {
			t.Skip(err)
		}
		defer func() { _ = lock.Release() }()
		if err := os.WriteFile(dir.Path(nodedir.RevocationFile), content, 0o600); err != nil {
			t.Fatal(err)
		}
		open := func() *Feed {
			return Open(t.Context(), Options{
				Dir: dir, Lock: func() *nodedir.Lock { return lock }, Cluster: testCluster,
				Keys: keysOfSigners(s), Clock: clocktest.New(t0()),
			})
		}
		feed := open()
		if feed.RevokedBasic("u9") || feed.Len() > 2 {
			t.Fatalf("%d entries, u9 refused %v; want at most the two signed", feed.Len(), feed.RevokedBasic("u9"))
		}
		// The error, if any, is a mark of a higher sequence read back.
		_ = feed.Apply([]signed.Envelope{first, second, third}, update, keysOfSigners(s))
		again := open()
		for _, u := range []string{"u1", "u3"} {
			if !feed.RevokedBasic(u) || !again.RevokedBasic(u) {
				t.Fatalf("%s is refused at once %v and after a restart %v", u, feed.RevokedBasic(u), again.RevokedBasic(u))
			}
		}
	})
}
