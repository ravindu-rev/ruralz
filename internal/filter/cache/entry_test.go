// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package cache

import (
	"bytes"
	"encoding/hex"
	"errors"
	"flag"
	"net/http"
	"os"
	"path/filepath"
	"reflect"
	"testing"
	"time"

	"github.com/ravindu-rev/ruralz/internal/statestore"
	"github.com/ravindu-rev/ruralz/internal/statestore/keys"
)

// update rewrites the golden files.
var update = flag.Bool("update", false, "rewrite the golden files under testdata")

// goldenEntry is the entry pinned by testdata/entry.golden.
func goldenEntry() *entry {
	return &entry{
		token:      statestore.Token{0, 1, 2, 3, 4, 5, 6, 7, 8, 9, 10, 11, 12, 13, 14, 15},
		flags:      flagCredentialed | flagAuthorized,
		status:     http.StatusOK,
		initialAge: 1500 * time.Millisecond,
		route:      "catalog", upstream: "catalog-svc",
		method: http.MethodGet, target: "https://shop.example/v1/catalog?page=2",
		reqHeader: http.Header{"Accept": {"application/json"}, "X-B": {"1", "2"}},
		header: http.Header{
			"Cache-Control": {"max-age=60"},
			"Date":          {"Fri, 30 Oct 2026 09:00:00 GMT"},
			"Etag":          {`"v1"`},
		},
		body: []byte("hello"),
	}
}

// goldenStepEntry is the entry pinned by testdata/entry-step.golden: the response of
// a composition step, which it names in the place of an Upstream.
func goldenStepEntry() *entry {
	e := goldenEntry()
	e.flags, e.upstream, e.step = flagComposition, "", "inventory"
	return e
}

// TestEntryGolden pins the formats of "Response Cache layout", e:<V> row:
// format byte, token, flags, status, initial age in milliseconds, Route,
// Upstream or composition step, the saved request's method, target and header
// block, the response header block, then the body to the end. Nodes of two
// releases share them, so a change here is a layout change.
func TestEntryGolden(t *testing.T) {
	for file, e := range map[string]*entry{"entry.golden": goldenEntry(), "entry-step.golden": goldenStepEntry()} {
		got := hex.EncodeToString(encodeEntry(e)) + "\n"
		path := filepath.Join("testdata", file)
		if *update {
			if err := os.WriteFile(path, []byte(got), 0o600); err != nil {
				t.Fatal(err)
			}
		}
		want, err := os.ReadFile(path) //nolint:gosec // G304: a golden file under testdata.
		if err != nil {
			t.Fatal(err)
		}
		if got != string(want) {
			t.Errorf("%s: the encoding changed:\n got %s\nwant %s", file, got, want)
		}
	}
}

// TestEntryFormats checks which format an entry gets. Only one with a composition
// step has format 3, which a Node that reads format 1 alone takes for a miss, so it
// never takes the step for an Upstream. Behind its first byte that format is format
// 1, with the name of the step where that one has the name of the Upstream.
func TestEntryFormats(t *testing.T) {
	merged := goldenStepEntry()
	merged.step = ""
	for _, tt := range []struct {
		name string
		e    *entry
		want byte
	}{
		{"of an Upstream", goldenEntry(), 1},
		{"of a composition that merged it", merged, 1},
		{"of a composition step", goldenStepEntry(), 3},
	} {
		if got := encodeEntry(tt.e)[0]; got != tt.want {
			t.Errorf("an entry %s has the format %d, want %d", tt.name, got, tt.want)
		}
	}
	as := goldenStepEntry()
	as.upstream, as.step = as.step, ""
	if step, upstream := encodeEntry(goldenStepEntry()), encodeEntry(as); !bytes.Equal(step[1:], upstream[1:]) {
		t.Errorf("behind the format byte an entry of a step is\n% x, want\n% x", step[1:], upstream[1:])
	}
}

// TestEntryLayout checks the fields of the pinned encoding byte by byte at
// its start: format 1, then the raw token, flags 5, status 200 and the
// 1500 ms age as varints.
func TestEntryLayout(t *testing.T) {
	b := encodeEntry(goldenEntry())
	want := append([]byte{formatV1}, goldenEntry().token[:]...)
	want = append(want, 5, 0xc8, 0x01, 0xdc, 0x0b, 7)
	want = append(want, "catalog"...)
	if !bytes.HasPrefix(b, want) {
		t.Errorf("entry starts % x, want % x", b[:len(want)], want)
	}
	if !bytes.HasSuffix(b, []byte("hello")) {
		t.Error("the body is not the end of the entry")
	}
	if n := len(appendPrefix(nil, goldenEntry())); n != len(b)-len("hello") {
		t.Errorf("prefix length %d, want the entry without its body", n)
	}
}

// TestEntryRoundTrip checks that decoding returns every field, header
// lines in order, and that the body aliases the bytes.
func TestEntryRoundTrip(t *testing.T) {
	for _, in := range []*entry{goldenEntry(), goldenStepEntry()} {
		b := encodeEntry(in)
		var out entry
		if err := decodeEntry(&out, b); err != nil {
			t.Fatal(err)
		}
		if !reflect.DeepEqual(&out, in) {
			t.Errorf("decoded %+v, want %+v", out, *in)
		}
		if &out.body[0] != &b[len(b)-len(in.body)] {
			t.Error("the decoded body does not alias the entry bytes")
		}
		if want := in.flags&flagCredentialed != 0; out.credentialed() != want || out.authorized() != want {
			t.Error("flags lost")
		}
	}
}

// TestSealedHeadIsNoFormat: what a driver with a MAC key puts before an entry
// (keys.MAC.SealEntry) opens with no format of an entry. A Node that knows of
// no head takes it for the start of the entry and misses, as for any format it
// does not know.
func TestSealedHeadIsNoFormat(t *testing.T) {
	mac, err := keys.NewMAC(bytes.Repeat([]byte{1}, keys.MinMACKeySize))
	if err != nil {
		t.Fatal(err)
	}
	var k statestore.CacheKey
	var v statestore.Digest
	stored := mac.SealEntry(k, v, 1_790_000_000_000, encodeEntry(goldenEntry()))
	payload, ok := mac.Open(keys.AppendCachePartition(nil, k), keys.AppendField(nil, keys.FieldEntry, v), stored)
	var e entry
	if err := decodeEntry(&e, payload); !ok || !errors.Is(err, errFormat) {
		t.Errorf("right tag %v, decoded with %v; want an unknown format", ok, err)
	}
}

// TestEntryDecodeErrors checks that an unknown format, every truncation and an
// entry of a step without its name fail, so the lookup misses.
func TestEntryDecodeErrors(t *testing.T) {
	var e entry
	if err := decodeEntry(&e, nil); !errors.Is(err, errCorrupt) {
		t.Errorf("empty entry: %v", err)
	}
	for _, format := range []byte{0, 2, 4} {
		other := append([]byte{format}, encodeEntry(goldenEntry())[1:]...)
		if err := decodeEntry(&e, other); !errors.Is(err, errFormat) {
			t.Errorf("format %d: %v, want errFormat", format, err)
		}
	}
	nameless := goldenStepEntry()
	nameless.step = ""
	b := append([]byte{formatStep}, encodeEntry(nameless)[1:]...)
	if err := decodeEntry(&e, b); !errors.Is(err, errCorrupt) {
		t.Errorf("a step without a name: %v, want errCorrupt", err)
	}
	for _, whole := range []*entry{goldenEntry(), goldenStepEntry()} {
		b := appendPrefix(nil, whole)
		for n := 1; n < len(b); n++ {
			if err := decodeEntry(&e, b[:n]); !errors.Is(err, errCorrupt) {
				t.Fatalf("entry cut at %d of %d bytes decoded: %v", n, len(b), err)
			}
			if e.status != 0 || e.header != nil {
				t.Fatalf("a failed decode left fields set: %+v", e)
			}
		}
	}
}
