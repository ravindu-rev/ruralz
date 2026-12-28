// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package relay

import (
	"context"
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ravindu-rev/ruralz/internal/config/revision"
	"github.com/ravindu-rev/ruralz/internal/controlstore"
	"github.com/ravindu-rev/ruralz/internal/relayref"
	"github.com/ravindu-rev/ruralz/internal/signing"
)

// maxPinned is the limit a Node pulls the test files with.
const maxPinned = 1 << 20

// pinnedPath is the relay's path of a pinned file.
func pinnedPath(kind string, d revision.Digest) string {
	return Prefix + relayref.Pinned + "/" + kind + "/" + d.String()
}

// TestNodePullsAPinnedFile serves a Node the files that Revisions of its
// Environment pin, each a blob of the repository pinned, from the content
// store and never from a registry: nothing that only another Environment
// pins, and nothing else the content store holds.
func TestNodePullsAPinnedFile(t *testing.T) {
	h := newHarness(t)
	h.store.pin("prod", "cart descriptors", "shared")
	h.store.pin("staging", "stock descriptors", "shared")
	const other = "canonical content of a Revision"
	h.store.objects[controlstore.Sum([]byte(other))] = other
	repo := h.client(h.relay, relayref.Pinned)
	for _, tc := range []struct {
		environment, file string
		served            bool
	}{
		{"prod", "cart descriptors", true},
		{"prod", "shared", true},
		{"prod", "stock descriptors", false},
		{"prod", other, false},
		{"staging", "stock descriptors", true},
		{"staging", "shared", true},
		{"staging", "cart descriptors", false},
		{"dev", "shared", false},
	} {
		h.in(tc.environment)
		got, err := repo.FetchBlob(t.Context(), signing.Descriptor{Digest: revision.Sum([]byte(tc.file))}, maxPinned)
		if tc.served && (err != nil || string(got) != tc.file) || !tc.served && !errors.Is(err, signing.ErrNotFound) {
			t.Errorf("a Node of %s pulls %q: %q, %v, want it served: %v", tc.environment, tc.file, got, err, tc.served)
		}
	}
	if n := len(h.upstream.Requests()); n != 0 {
		t.Errorf("the pinned files made %d registry requests", n)
	}
	for name, n := range h.meter.values() {
		if strings.HasPrefix(name, "ruralz_control_relay_fetches_total") {
			t.Errorf("%s = %d counts a read of the content store as a registry request", name, n)
		}
	}
}

// TestPinnedAPI answers for the repository pinned as for any other: blobs by
// digest with ranges and entity tags, and no manifest, since no artifact
// lives there.
func TestPinnedAPI(t *testing.T) {
	h := newHarness(t)
	h.store.pin("prod", "descriptors")
	d, unknown := revision.Sum([]byte("descriptors")), revision.Sum([]byte("unknown"))
	for _, tc := range []struct {
		name, method, path string
		header             []string
		status             int
		body               string
	}{
		{"blob", http.MethodGet, pinnedPath("blobs", d), nil, 200, "descriptors"},
		{"head", http.MethodHead, pinnedPath("blobs", d), nil, 200, ""},
		{"range", http.MethodGet, pinnedPath("blobs", d), []string{"Range", "bytes=8-"}, 206, "ors"},
		{"unchanged", http.MethodGet, pinnedPath("blobs", d), []string{"If-None-Match", `"` + d.String() + `"`}, 304, ""},
		{"unknown blob", http.MethodGet, pinnedPath("blobs", unknown), nil, 404, "BLOB_UNKNOWN"},
		{"its digest as a manifest", http.MethodGet, pinnedPath("manifests", d), nil, 404, "MANIFEST_UNKNOWN"},
		{"its digest in another repository", http.MethodGet, Prefix + "ghcr.io/acme/geo/blobs/" + d.String(), nil, 404, "NAME_UNKNOWN"},
		{"its referrers", http.MethodGet, pinnedPath("referrers", d), nil, 503, "UNAVAILABLE"},
		{"push", http.MethodPut, pinnedPath("blobs", d), nil, 405, "UNSUPPORTED"},
	} {
		got := do(t, h.relay, tc.method, tc.path, tc.header...)
		if got.StatusCode != tc.status || !strings.Contains(got.body, tc.body) {
			t.Errorf("%s: %d %s, want %d %s", tc.name, got.StatusCode, got.body, tc.status, tc.body)
		}
		if got.StatusCode == http.StatusOK && (got.Header.Get(headerDigest) != d.String() || got.Header.Get("Content-Type") != "application/octet-stream") {
			t.Errorf("%s: the header is %v", tc.name, got.Header)
		}
	}
	h.in("dev")
	if got := do(t, h.relay, http.MethodGet, pinnedPath("blobs", d)); got.StatusCode != http.StatusNotFound || !strings.Contains(got.body, "NAME_UNKNOWN") {
		t.Errorf("an Environment that pins nothing: %d %s, want 404 NAME_UNKNOWN", got.StatusCode, got.body)
	}
}

// TestPinnedFileNotThereYet: a replica that lacks a file its Revisions pin
// answers that it is unavailable, never unknown, asks its content store again
// once the hold passed and then serves the file, without another read for the
// Nodes after the first.
func TestPinnedFileNotThereYet(t *testing.T) {
	h := newHarness(t)
	h.store.pin("prod", "descriptors")
	d := revision.Sum([]byte("descriptors"))
	var reads atomic.Int32
	away := errors.New("no peer answers")
	h.store.onRead(func(context.Context) error { reads.Add(1); return away })
	repo := h.client(h.relay, relayref.Pinned)
	for range 2 {
		if _, err := repo.FetchBlob(t.Context(), signing.Descriptor{Digest: d}, maxPinned); !errors.Is(err, signing.ErrUnavailable) {
			t.Errorf("while the content store fails: %v, want ErrUnavailable", err)
		}
	}
	h.store.onRead(func(context.Context) error { reads.Add(1); return nil })
	h.clk.Advance(FailureHold - time.Nanosecond)
	if got := do(t, h.relay, http.MethodGet, pinnedPath("blobs", d)).StatusCode; got != http.StatusServiceUnavailable || reads.Load() != 1 {
		t.Errorf("within the hold: %d after %d reads, want 503 after one", got, reads.Load())
	}
	h.clk.Advance(time.Nanosecond)
	for range 3 {
		if got := do(t, h.relay, http.MethodGet, pinnedPath("blobs", d)); got.StatusCode != http.StatusOK || got.body != "descriptors" {
			t.Errorf("after the hold: %d %s, want the file", got.StatusCode, got.body)
		}
	}
	if n := reads.Load(); n != 2 {
		t.Errorf("the content store was read %d times, want twice", n)
	}
}

// TestPinnedFilesInTheCache: the cache serves a pinned file after a restart
// while the content store is away, never one whose bytes changed on disk, and
// gives it up once no recorded Revision pins it.
func TestPinnedFilesInTheCache(t *testing.T) {
	h := newHarness(t)
	gone := h.store.pin("prod", "gone", "shared")
	h.store.pin("staging", "shared")
	get := func(r *Relay, file string) answered {
		t.Helper()
		return do(t, r, http.MethodGet, pinnedPath("blobs", revision.Sum([]byte(file))))
	}
	for _, f := range []string{"gone", "shared"} {
		if got := get(h.relay, f); got.body != f {
			t.Fatalf("%s: %d %s", f, got.StatusCode, got.body)
		}
	}
	h.relay.stop()
	h.store.onRead(func(context.Context) error { return errors.New("away") })
	if err := os.WriteFile(filepath.Join(h.dir, contentDir, revision.Sum([]byte("gone")).Hex()), []byte("evil"), 0o600); err != nil {
		t.Fatal(err)
	}
	next := h.start()
	if got := get(next, "shared"); got.body != "shared" {
		t.Errorf("from the cache of an earlier process: %d %s", got.StatusCode, got.body)
	}
	if got := get(next, "gone"); got.StatusCode != http.StatusServiceUnavailable {
		t.Errorf("a changed file: %d %s, want 503 while the content store is away", got.StatusCode, got.body)
	}
	h.store.onRead(nil)
	h.clk.Advance(FailureHold)
	if got := get(next, "gone"); got.body != "gone" {
		t.Errorf("a changed file: %d %s, want it read again", got.StatusCode, got.body)
	}

	h.store.retire("prod", gone)
	if err := next.evict(); err != nil {
		t.Fatal(err)
	}
	if next.cache.check(revision.Sum([]byte("gone"))) || !next.cache.check(revision.Sum([]byte("shared"))) {
		t.Error("the sweep kept a file nothing pins, or took one that a Revision pins")
	}
	if got := get(next, "gone"); got.StatusCode != http.StatusNotFound {
		t.Errorf("a file no Revision pins any more: %d, want 404", got.StatusCode)
	}
}

// TestPinnedFileOfOtherContent: what the content store returns under the
// digest of a pinned file and does not hash to it reaches neither a Node nor
// the cache, which hands out what it took in without hashing it again.
func TestPinnedFileOfOtherContent(t *testing.T) {
	h := newHarness(t)
	h.store.pin("prod", "descriptors")
	d := revision.Sum([]byte("descriptors"))
	stored := controlstore.Sum([]byte("descriptors"))
	h.store.objects[stored] = "Descriptors"
	if _, err := h.client(h.relay, relayref.Pinned).FetchBlob(t.Context(), signing.Descriptor{Digest: d}, maxPinned); !errors.Is(err, signing.ErrMismatch) {
		t.Errorf("a pull = %v, want ErrMismatch", err)
	}
	for _, method := range []string{http.MethodGet, http.MethodHead} {
		if got := do(t, h.relay, method, pinnedPath("blobs", d)); got.StatusCode != http.StatusBadGateway || strings.Contains(got.body, "Descriptors") {
			t.Errorf("%s = %d %s, want 502", method, got.StatusCode, got.body)
		}
	}
	if entries, err := os.ReadDir(filepath.Join(h.dir, contentDir)); err != nil || len(entries) != 0 {
		t.Errorf("the cache holds %v, %v, want nothing", entries, err)
	}
	h.store.objects[stored] = "descriptors"
	h.clk.Advance(FailureHold)
	if got := do(t, h.relay, http.MethodGet, pinnedPath("blobs", d)); got.StatusCode != http.StatusOK || got.body != "descriptors" {
		t.Errorf("once the content store is whole: %d %s, want the file", got.StatusCode, got.body)
	}
}

// TestPinnedReadsAreBounded holds at most MaxReads pinned files in memory,
// and reads each once however many Nodes ask for it at once.
func TestPinnedReadsAreBounded(t *testing.T) {
	h := newHarness(t)
	files := []string{"a", "b", "c", "d", "e"}
	h.store.pin("prod", files...)
	var in, most, reads atomic.Int32
	entered, release := make(chan struct{}, len(files)), make(chan struct{})
	h.store.onRead(func(context.Context) error {
		reads.Add(1)
		n := in.Add(1)
		defer in.Add(-1)
		for {
			m := most.Load()
			if n <= m || most.CompareAndSwap(m, n) {
				break
			}
		}
		entered <- struct{}{}
		<-release
		return nil
	})
	var wg sync.WaitGroup
	for range 4 {
		for _, f := range files {
			wg.Go(func() {
				if got := do(t, h.relay, http.MethodGet, pinnedPath("blobs", revision.Sum([]byte(f)))); got.body != f {
					t.Errorf("%s: %d %s", f, got.StatusCode, got.body)
				}
			})
		}
	}
	for range MaxReads {
		wait(t, "a read of the content store", entered)
	}
	close(release)
	wg.Wait()
	if most.Load() != MaxReads || int(reads.Load()) != len(files) {
		t.Errorf("%d reads, at most %d at once, want %d and %d", reads.Load(), most.Load(), len(files), MaxReads)
	}
}

// TestAStoppedRelayEndsItsReads ends a read of the content store with the
// relay, and the requests that wait for it.
func TestAStoppedRelayEndsItsReads(t *testing.T) {
	h := newHarness(t)
	h.store.pin("prod", "a", "b", "c")
	entered := make(chan struct{}, 3)
	h.store.onRead(func(ctx context.Context) error {
		entered <- struct{}{}
		<-ctx.Done()
		return ctx.Err()
	})
	got := make(chan int, 3)
	for _, f := range []string{"a", "b", "c"} {
		go func() { got <- do(t, h.relay, http.MethodGet, pinnedPath("blobs", revision.Sum([]byte(f)))).StatusCode }()
	}
	for range MaxReads {
		wait(t, "a read of the content store", entered)
	}
	h.relay.stop()
	for range 3 {
		if status := <-got; status != http.StatusServiceUnavailable {
			t.Errorf("a pull the relay's end cut = %d, want 503", status)
		}
	}
}

// TestPinnedFilesOfAnUnreadableRecord: the digests of the pinned files stand
// in the record itself, so they are served although its metadata names what
// this replica cannot read.
func TestPinnedFilesOfAnUnreadableRecord(t *testing.T) {
	h := newHarness(t)
	h.store.pin("staging", "descriptors")
	h.store.apply(controlstore.RecordRevision{Revision: controlstore.RevisionRecord{
		Environment: "prod", Digest: controlstore.Sum([]byte("newer")), Meta: []byte("x"), Pinned: []controlstore.Digest{controlstore.Sum([]byte("descriptors"))},
	}})
	if got := do(t, h.relay, http.MethodGet, pinnedPath("blobs", revision.Sum([]byte("descriptors")))); got.body != "descriptors" {
		t.Errorf("GET = %d %s, want the file", got.StatusCode, got.body)
	}
	if err := h.relay.evict(); err == nil {
		t.Error("evict succeeded although a record cannot be read")
	}
}
