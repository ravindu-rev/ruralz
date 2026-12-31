// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package nodedir

import (
	"bytes"
	"errors"
	"io/fs"
	"net/netip"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// goldenAdmin is the record in testdata/admin.golden.json, its time in another
// zone.
func goldenAdmin(t testing.TB) Admin {
	t.Helper()
	return Admin{
		Format:    AdminFormat,
		Addresses: []netip.AddrPort{netip.MustParseAddrPort("127.0.0.1:9901"), netip.MustParseAddrPort("[::1]:9901")},
		Since:     time.Date(2026, 12, 1, 12, 0, 0, 123456789, time.FixedZone("", 2*60*60)),
	}
}

// adminGolden returns the bytes of testdata/admin.golden.json.
func adminGolden(t testing.TB) []byte {
	t.Helper()
	data, err := os.ReadFile(filepath.Join("testdata", "admin.golden.json"))
	if err != nil {
		t.Fatal(err)
	}
	return data
}

// TestAdminGolden checks the admin.json golden: member order format, addresses,
// since; the time in UTC; one line.
func TestAdminGolden(t *testing.T) {
	want := adminGolden(t)
	got, err := goldenAdmin(t).Encode()
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(got, want) {
		t.Fatalf("Encode:\n got %s\nwant %s", got, want)
	}
	a, err := DecodeAdmin(want)
	if err != nil {
		t.Fatal(err)
	}
	if !a.Equal(goldenAdmin(t)) {
		t.Fatalf("DecodeAdmin = %+v", a)
	}
}

// TestAdminEqual: a record is the same only with the same addresses in the same
// order and the same time, so a holder that came back to an address tells it.
func TestAdminEqual(t *testing.T) {
	a := goldenAdmin(t)
	for name, mutate := range map[string]func(*Admin){
		"another format":  func(b *Admin) { b.Format = "ruralz.admin.v2" },
		"another port":    func(b *Admin) { b.Addresses[0] = netip.MustParseAddrPort("127.0.0.1:9902") },
		"another host":    func(b *Admin) { b.Addresses[0] = netip.MustParseAddrPort("127.0.0.2:9901") },
		"an address less": func(b *Admin) { b.Addresses = b.Addresses[:1] },
		"another order":   func(b *Admin) { b.Addresses = []netip.AddrPort{b.Addresses[1], b.Addresses[0]} },
		"a later time":    func(b *Admin) { b.Since = b.Since.Add(time.Nanosecond) },
	} {
		b := goldenAdmin(t)
		mutate(&b)
		if a.Equal(b) || b.Equal(a) {
			t.Errorf("%s: the records are the same", name)
		}
	}
	b := goldenAdmin(t)
	b.Since = b.Since.UTC()
	if !a.Equal(b) {
		t.Error("the same time in another zone makes another record")
	}
}

// TestAdminRoundTrip: WriteAdmin under the lock, ReadAdminAt reads it back, mode
// 0600; another record replaces it; Release removes it, after which nothing
// writes one.
func TestAdminRoundTrip(t *testing.T) {
	d, lk := openLocked(t)
	if _, err := ReadAdminAt(d.Root()); !errors.Is(err, ErrNoAdmin) {
		t.Fatalf("before the first record err = %v, want ErrNoAdmin", err)
	}
	a := goldenAdmin(t)
	a.Format = "" // WriteAdmin fills it
	if err := lk.WriteAdmin(a); err != nil {
		t.Fatal(err)
	}
	assertPerm(t, d.AdminPath(), 0o600)
	if got, err := os.ReadFile(d.AdminPath()); err != nil || !bytes.Equal(got, adminGolden(t)) {
		t.Errorf("admin.json = %s, %v; want the golden bytes", got, err)
	}
	if got, err := ReadAdminAt(d.Root()); err != nil || !got.Equal(goldenAdmin(t)) {
		t.Fatalf("ReadAdminAt = %+v, %v", got, err)
	}
	a.Addresses = []netip.AddrPort{netip.MustParseAddrPort("127.0.0.1:9902")}
	if err := lk.WriteAdmin(a); err != nil {
		t.Fatal(err)
	}
	if got, err := ReadAdminAt(d.Root()); err != nil || len(got.Addresses) != 1 || got.Addresses[0].Port() != 9902 {
		t.Fatalf("after another record ReadAdminAt = %+v, %v", got, err)
	}
	if err := lk.Release(); err != nil {
		t.Fatal(err)
	}
	if _, err := ReadAdminAt(d.Root()); !errors.Is(err, ErrNoAdmin) {
		t.Fatalf("after Release err = %v, want ErrNoAdmin", err)
	}
	if err := lk.WriteAdmin(a); !errors.Is(err, ErrReleased) {
		t.Errorf("WriteAdmin after Release = %v, want ErrReleased", err)
	}
	if _, err := os.Lstat(d.AdminPath()); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("admin.json written after Release: %v", err)
	}
}

// TestWriteAdminFailure: a record that cannot be written leaves none, neither
// the one before nor part of itself: the holder leaves the address that the one
// before names.
func TestWriteAdminFailure(t *testing.T) {
	t.Run("a record without an address", func(t *testing.T) {
		d, lk := openLocked(t)
		if err := lk.WriteAdmin(goldenAdmin(t)); err != nil {
			t.Fatal(err)
		}
		if err := lk.WriteAdmin(Admin{Since: goldenAdmin(t).Since}); !errors.Is(err, ErrAdminInvalid) {
			t.Errorf("WriteAdmin = %v, want ErrAdminInvalid", err)
		}
		if _, err := ReadAdminAt(d.Root()); !errors.Is(err, ErrNoAdmin) {
			t.Errorf("the record before stays: %v", err)
		}
	})
	t.Run("a file that cannot be replaced", func(t *testing.T) {
		d, lk := openLocked(t)
		// No file can take the name of a directory.
		if err := os.Mkdir(d.AdminPath(), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := lk.WriteAdmin(goldenAdmin(t)); err == nil {
			t.Error("WriteAdmin over a directory succeeded")
		}
		entries, err := os.ReadDir(d.Root())
		if err != nil {
			t.Fatal(err)
		}
		for _, e := range entries {
			if e.Name() == AdminFile || strings.HasPrefix(e.Name(), tempPrefix) {
				t.Errorf("%s is left", e.Name())
			}
		}
	})
}

// TestTryLockRemovesAdmin: the admin.json that a crashed holder left names an
// address where it listens no more, so the next holder starts without it; one
// that cannot be removed fails TryLock, which then holds no lock.
func TestTryLockRemovesAdmin(t *testing.T) {
	d, lk := openLocked(t)
	if err := lk.Release(); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(d.AdminPath(), adminGolden(t), 0o600); err != nil {
		t.Fatal(err)
	}
	next, err := d.TryLock()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := ReadAdminAt(d.Root()); !errors.Is(err, ErrNoAdmin) {
		t.Errorf("the record of the crashed holder stays: %v", err)
	}
	if err := next.Release(); err != nil {
		t.Fatal(err)
	}

	if err := os.MkdirAll(filepath.Join(d.AdminPath(), "busy"), 0o700); err != nil {
		t.Fatal(err)
	}
	if lk, err := d.TryLock(); err == nil {
		_ = lk.Release()
		t.Fatal("TryLock kept an admin.json that it cannot remove")
	}
	if err := os.RemoveAll(d.AdminPath()); err != nil {
		t.Fatal(err)
	}
	last, err := d.TryLock()
	if err != nil {
		t.Fatalf("the failed TryLock holds the lock: %v", err)
	}
	if err := last.Release(); err != nil {
		t.Fatal(err)
	}
}

// TestReadAdminAt covers the reading rules: missing is ErrNoAdmin (and
// fs.ErrNotExist); unparsable, another format, no usable address or no time is
// ErrAdminInvalid; unknown members are ignored.
func TestReadAdminAt(t *testing.T) {
	const ok = `{"format":"ruralz.admin.v1","addresses":["127.0.0.1:9901"],"since":"2026-12-01T10:00:00Z"`
	with := func(old, next string) *string { return ptr(strings.Replace(ok, old, next, 1) + "}") }
	for _, tc := range []struct {
		name    string
		content *string
		want    error
	}{
		{"missing", nil, ErrNoAdmin},
		{"minimal", ptr(ok + "}"), nil},
		{"additive member", ptr(ok + `,"future":{"x":[1]}}`), nil},
		{"empty", ptr(""), ErrAdminInvalid},
		{"garbage", ptr("127.0.0.1:9901"), ErrAdminInvalid},
		{"truncated", ptr(ok), ErrAdminInvalid},
		{"trailing data", ptr(ok + "}{}"), ErrAdminInvalid},
		{"array", ptr("[]"), ErrAdminInvalid},
		{"other format", with("admin.v1", "admin.v2"), ErrAdminInvalid},
		{"no format", with(`"format":"ruralz.admin.v1",`, ""), ErrAdminInvalid},
		{"no addresses", with(`"addresses":["127.0.0.1:9901"],`, ""), ErrAdminInvalid},
		{"empty addresses", with(`"127.0.0.1:9901"`, ""), ErrAdminInvalid},
		{"an empty address", with("127.0.0.1:9901", ""), ErrAdminInvalid},
		{"a name for an address", with("127.0.0.1", "localhost"), ErrAdminInvalid},
		{"no port", with(":9901", ""), ErrAdminInvalid},
		{"port zero", with("9901", "0"), ErrAdminInvalid},
		{"port too large", with("9901", "99010"), ErrAdminInvalid},
		{"no since", with(`,"since":"2026-12-01T10:00:00Z"`, ""), ErrAdminInvalid},
		{"since is no time", with("2026-12-01T10:00:00Z", "today"), ErrAdminInvalid},
		{"since is after the year 9999 in UTC", with("2026-12-01T10:00:00Z", "9999-12-31T23:59:59-01:00"), ErrAdminInvalid},
		{"too large", ptr(ok + `,"pad":"` + strings.Repeat("x", MaxAdminBytes) + `"}`), ErrAdminInvalid},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := t.TempDir()
			if tc.content != nil {
				if err := os.WriteFile(filepath.Join(root, AdminFile), []byte(*tc.content), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			a, err := ReadAdminAt(root)
			switch {
			case tc.want == nil:
				if err != nil || len(a.Addresses) != 1 || a.Addresses[0].String() != "127.0.0.1:9901" {
					t.Fatalf("ReadAdminAt = %+v, %v", a, err)
				}
			case !errors.Is(err, tc.want) || errors.Is(err, fs.ErrNotExist) != errors.Is(tc.want, ErrNoAdmin):
				t.Fatalf("ReadAdminAt = %+v, %v; want %v", a, err, tc.want)
			}
		})
	}
}

// FuzzReadAdmin checks that any admin.json bytes either decode to a valid record
// that encodes and decodes to itself, or fail with ErrAdminInvalid; never a
// panic.
func FuzzReadAdmin(f *testing.F) {
	f.Add(adminGolden(f))
	f.Add([]byte(`{"format":"ruralz.admin.v1","addresses":["[fe80::1%eth0]:1"],"since":"0001-01-01T00:00:00.000000001Z"}`))
	f.Add([]byte(`{}`))
	f.Add([]byte(`null`))
	f.Fuzz(func(t *testing.T, data []byte) {
		a, err := DecodeAdmin(data)
		if err != nil {
			if !errors.Is(err, ErrAdminInvalid) {
				t.Fatalf("err = %v, want ErrAdminInvalid", err)
			}
			return
		}
		enc, err := a.Encode()
		if err != nil {
			t.Fatalf("valid record does not encode: %v", err)
		}
		if back, err := DecodeAdmin(enc); err != nil || !back.Equal(a) {
			t.Fatalf("re-decode = %+v, %v; want %+v", back, err, a)
		}
	})
}
