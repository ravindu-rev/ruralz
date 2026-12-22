// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package revocation

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/ravindu-rev/ruralz/internal/clock/clocktest"
	"github.com/ravindu-rev/ruralz/internal/telemetry/catalog"
)

// fileOf returns the content of a revocation file that refuses users.
func fileOf(users ...int) string {
	entries := make([]string, len(users))
	for i, u := range users {
		entries[i] = fmt.Sprintf(`{"item":{"type":"basic","username":"u%d"},"reason":"left"}`, u)
	}
	return `{"entries":[` + strings.Join(entries, ",") + `]}`
}

// fileNode is a file-mode Node's list over a file the test writes.
type fileNode struct {
	t      *testing.T
	clk    *clocktest.Fake
	path   string
	status *status
	logs   *bytes.Buffer
	*File
}

// newFileNode opens the list of a file with content.
func newFileNode(t *testing.T, content string) *fileNode {
	t.Helper()
	n := &fileNode{t: t, clk: clocktest.New(t0()), path: filepath.Join(t.TempDir(), "revocations.json"), status: &status{}, logs: &bytes.Buffer{}}
	n.write(content)
	f, err := n.open()
	if err != nil {
		t.Fatal(err)
	}
	n.File = f
	return n
}

// open opens the list as a start does.
func (n *fileNode) open() (*File, error) {
	return OpenFile(n.t.Context(), FileOptions{Path: n.path, Clock: n.clk, Logger: slog.New(slog.NewTextHandler(n.logs, nil)), Status: n.status})
}

// write writes the file in place, its modification time the fake clock's.
func (n *fileNode) write(content string) {
	n.t.Helper()
	if err := os.WriteFile(n.path, []byte(content), 0o600); err != nil {
		n.t.Fatal(err)
	}
	n.touch(n.path)
}

// touch sets a file's modification time to the fake clock's.
func (n *fileNode) touch(path string) {
	n.t.Helper()
	if err := os.Chtimes(path, n.clk.Now(), n.clk.Now()); err != nil {
		n.t.Fatal(err)
	}
}

// replaceFile renames a new file with content into place.
func (n *fileNode) replaceFile(content string) {
	n.t.Helper()
	tmp := n.path + ".new"
	if err := os.WriteFile(tmp, []byte(content), 0o600); err != nil {
		n.t.Fatal(err)
	}
	n.touch(tmp)
	if err := os.Rename(tmp, n.path); err != nil {
		n.t.Fatal(err)
	}
}

// next lets the time of a poll pass, and polls.
func (n *fileNode) next() {
	n.t.Helper()
	n.clk.Advance(pollInterval)
	n.poll(n.t.Context())
}

// refusesUsers asserts exactly which of the users u1 to u9 are refused.
func (n *fileNode) refusesUsers(want ...int) {
	n.t.Helper()
	var got []int
	for i := 1; i <= 9; i++ {
		if n.RevokedBasic("u" + strconv.Itoa(i)) {
			got = append(got, i)
		}
	}
	if !slices.Equal(got, want) {
		n.t.Fatalf("refused users = %v, want %v", got, want)
	}
}

// stale reports whether revocation_file_stale is raised.
func (n *fileNode) stale() bool { return n.status.raised(catalog.ReasonRevocationFileStale) }

// TestFileEntries covers a file with an entry of every type, in the form
// the REST API takes.
func TestFileEntries(t *testing.T) {
	n := newFileNode(t, `{
  "entries": [
    {"item": {"type": "jwt", "issuer": "https://idp.example", "jti": "id-1", "exp": "2026-09-26T13:00:00Z"}, "reason": "stolen laptop"},
    {"item": {"type": "subject", "issuer": "https://idp.example", "subject": "alice", "cutOff": "2026-09-26T12:00:00Z"}},
    {"item": {"type": "key", "issuer": "https://idp.example", "kid": "2026-09"}},
    {"item": {"type": "api-key", "hash": "`+hashOf("A")+`"}},
    {"item": {"type": "basic", "username": "bob"}},
    {"item": {"type": "certificate", "issuer": "CN = Example CA", "serial": "1A:2B", "notAfter": "2026-09-27T12:00:00Z"}}
  ]
}`)
	for _, i := range []Item{
		{Type: TypeJWT, Issuer: "https://idp.example", JTI: "id-1"},
		{Type: TypeSubject, Issuer: "https://idp.example", Subject: "alice", CutOff: t0()},
		{Type: TypeKey, Issuer: "https://idp.example", KID: "2026-09"},
		{Type: TypeAPIKey, Hash: hashOf("a")},
		{Type: TypeBasic, Username: "bob"},
		{Type: TypeCertificate, Issuer: "CN=Example CA", Serial: "1a2b"},
	} {
		if !refuses(t, n.List, i) {
			t.Errorf("%+v is not refused", i)
		}
	}
	if n.Len() != 6 || n.stale() {
		t.Errorf("Len = %d, stale %v", n.Len(), n.stale())
	}
}

// TestParseFileRefuses covers every way the file can be wrong; the error
// names the entry.
func TestParseFileRefuses(t *testing.T) {
	many := `{"entries":[` + strings.TrimSuffix(strings.Repeat(`{"item":{"type":"basic","username":"bob"}},`, MaxEntries+1), ",") + `]}`
	for _, tt := range []struct{ name, in, want string }{
		{"empty", ``, ""},
		{"no JSON", `entries: []`, ""},
		{"a bare list", `[{"item":{"type":"basic","username":"bob"}}]`, "not a JSON object"},
		{"null", `null`, "not a JSON object"},
		{"no entries", `{}`, "entries is a required array"},
		{"null entries", `{"entries":null}`, "entries is a required array"},
		{"entries that are no array", `{"entries":{}}`, "entries is a required array"},
		{"an unknown member", `{"entries":[],"version":1}`, `unknown member "version"`},
		{"a long unknown member", `{"entries":[],"` + strings.Repeat("x", 1<<20) + `":1}`, "unknown member "},
		{"a member in another case", `{"Entries":[]}`, `unknown member "Entries"`},
		{"entries twice", `{"entries":[],"entries":[]}`, ""},
		{"an entry that is no object", `{"entries":["bob"]}`, "entries[0]: not a JSON object"},
		{"an entry without an item", `{"entries":[{"item":{"type":"basic","username":"bob"}},{"reason":"x"}]}`, "entries[1]: item is a required object"},
		{"an item beside the entry", `{"entries":[{"type":"basic","username":"bob"}]}`, `entries[0]: unknown member "type"`},
		{"an unknown member of an entry", `{"entries":[{"item":{"type":"basic","username":"bob"},"cluster":"eu-1"}]}`, `entries[0]: unknown member "cluster"`},
		{"a reason that is no text", `{"entries":[{"item":{"type":"basic","username":"bob"},"reason":1}]}`, "entries[0]: reason is a string"},
		{"a reason too long", `{"entries":[{"item":{"type":"basic","username":"bob"},"reason":"` + strings.Repeat("x", MaxText+1) + `"}]}`, "entries[0]: reason is a string"},
		{"an item that is not valid", `{"entries":[{"item":{"type":"basic","username":"bob"}},{"item":{"type":"jwt","issuer":"iss","jti":"x"}}]}`, "entries[1]: revocation: invalid item: type jwt needs member exp"},
		{"housekeeping", `{"entries":[{"item":{"type":"collected","through":9}}]}`, "entries[0]: revocation: invalid item: only Ruralz Control writes"},
		{"too many entries", many, "100001 entries, over the most of 100000"},
		{"too many bytes", strings.Repeat(" ", MaxFileBytes+1), "holds more than 67108864 bytes"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			items, err := ParseFile([]byte(tt.in))
			if !errors.Is(err, ErrFile) || !strings.Contains(err.Error(), tt.want) {
				t.Fatalf("ParseFile = %d items, %.999v; want ErrFile with %q", len(items), err, tt.want)
			}
			if n := len(err.Error()); n > 512 {
				t.Errorf("ParseFile fails with a message of %d bytes", n)
			}
		})
	}
	if items, err := ParseFile([]byte(`{"entries":[]}`)); err != nil || len(items) != 0 {
		t.Errorf("an empty list: %v, %v", items, err)
	}
}

// TestFileAtStart: a file that cannot be used at the start is an error,
// since the Node would run without the revocations it holds.
func TestFileAtStart(t *testing.T) {
	n := newFileNode(t, fileOf(1))
	for name, spoil := range map[string]func(){
		"invalid":     func() { n.write(`{"entries":[`) },
		"missing":     func() { _ = os.Remove(n.path) },
		"a directory": func() { _ = os.Mkdir(n.path, 0o700) },
	} {
		_ = os.Remove(n.path)
		spoil()
		if _, err := n.open(); !errors.Is(err, ErrFile) {
			t.Errorf("%s: %v, want ErrFile", name, err)
		}
	}
}

// TestFileReload covers changes to the file while the Node runs: a file
// renamed into place counts at the next poll, one written in place once it
// settled, and the entries it no longer names end.
func TestFileReload(t *testing.T) {
	n := newFileNode(t, fileOf(1, 2))
	n.refusesUsers(1, 2)
	n.clk.Advance(time.Minute)
	n.replaceFile(fileOf(2, 3))
	n.refusesUsers(1, 2)
	n.next()
	n.refusesUsers(2, 3)

	n.clk.Advance(time.Minute)
	n.next()
	n.write(fileOf(4))
	n.next()
	n.refusesUsers(2, 3) // It may still be changing.
	n.next()
	n.refusesUsers(4)

	// A change of the same size right after a read, its modification time
	// the same: the read was too close to trust the stamp.
	at := n.clk.Now()
	n.replaceFile(fileOf(5))
	n.poll(t.Context())
	n.refusesUsers(5)
	if err := os.WriteFile(n.path, []byte(fileOf(6)), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(n.path, at, at); err != nil {
		t.Fatal(err)
	}
	n.next()
	n.refusesUsers(6)
	loads := strings.Count(n.logs.String(), msgFileLoaded)
	for range 5 {
		n.next()
	}
	if got := strings.Count(n.logs.String(), msgFileLoaded); got != loads {
		t.Errorf("an unchanged file was loaded %d times more", got-loads)
	}

	// Through a symbolic link, as a mounted Kubernetes Secret changes.
	other := filepath.Join(filepath.Dir(n.path), "other.json")
	if err := os.WriteFile(other, []byte(fileOf(7)), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(n.path); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(other, n.path); err != nil {
		t.Skipf("no symbolic links: %v", err)
	}
	n.next()
	n.refusesUsers(7)
}

// TestFileChangesWhileRead: a file that changes while it is read is not
// used half way, and is read once it settled.
func TestFileChangesWhileRead(t *testing.T) {
	n := newFileNode(t, fileOf(1))
	n.clk.Advance(time.Minute)
	n.replaceFile(fileOf(2))
	n.afterRead = func() {
		n.afterRead = nil
		n.clk.Advance(time.Millisecond)
		n.write(fileOf(3))
	}
	n.next()
	n.refusesUsers(1)
	n.next()
	n.refusesUsers(3)
	if n.stale() {
		t.Error("a file that settled is stale")
	}
}

// TestFileStale covers a file that stops being usable: the last valid list
// stays enforced, revocation_file_stale tells, each reason is logged once,
// and a good file ends it.
func TestFileStale(t *testing.T) {
	n := newFileNode(t, fileOf(1, 2))
	for name, spoil := range map[string]func(){
		"not valid": func() { n.replaceFile(`{"entries":[{"item":{"type":"basic"}}]}`) },
		"missing":   func() { _ = os.Remove(n.path) },
		"a directory": func() {
			_ = os.Remove(n.path)
			_ = os.Mkdir(n.path, 0o700)
		},
	} {
		t.Run(name, func(t *testing.T) {
			n.clk.Advance(time.Minute)
			n.logs.Reset()
			n.status.changes()
			spoil()
			for range 5 {
				n.next()
			}
			n.refusesUsers(1, 2)
			if !n.stale() {
				t.Fatal("revocation_file_stale is not raised")
			}
			if got := strings.Count(n.logs.String(), msgFileStale); got != 1 {
				t.Errorf("logged %d times, want once: %s", got, n.logs)
			}
			_ = os.Remove(n.path)
			n.replaceFile(fileOf(1, 2))
			n.next()
			n.next() // The new file may have the inode of the one removed.
			n.refusesUsers(1, 2)
			want := []string{"revocation_file_stale by revocation file raised", "revocation_file_stale by revocation file cleared"}
			if got := n.status.changes(); !slices.Equal(got, want) {
				t.Errorf("changes = %q, want %q", got, want)
			}
		})
	}
}

// TestFileRun covers the loop: it polls every second and ends with its
// context.
func TestFileRun(t *testing.T) {
	n := newFileNode(t, fileOf(1))
	polled := make(chan struct{}, 8)
	n.polled = func() { polled <- struct{}{} }
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- n.Run(ctx) }()
	n.replaceFile(fileOf(2))
	if err := n.clk.BlockUntil(ctx, 1); err != nil {
		t.Fatal(err)
	}
	n.clk.Advance(pollInterval)
	<-polled
	n.refusesUsers(2)
	cancel()
	if err := <-done; err != nil {
		t.Errorf("Run = %v", err)
	}
	if n.Name() != FileName {
		t.Errorf("Name = %q", n.Name())
	}
}
