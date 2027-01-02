// Copyright 2027 Revington
// SPDX-License-Identifier: Apache-2.0

package signing

import (
	"context"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/ravindu-rev/ruralz/internal/config/revision"
	"github.com/ravindu-rev/ruralz/internal/goroutine/goroutinetest"
)

// Tests of panics on the goroutines of a pull and of a sequence lookup
// (docs/architecture/03-data-plane.md "Goroutines").

// transport answers the requests to a registry.
type transport func(*http.Request) (*http.Response, error)

func (f transport) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

// faultAmong is work of which one piece panics once others others wait for the end of
// their context.
type faultAmong struct {
	others int
	begun  chan struct{}
	ended  atomic.Int64
}

// do is one piece.
func (f *faultAmong) do(ctx context.Context, panics bool) error {
	if panics {
		for range f.others {
			<-f.begun
		}
		goroutinetest.Panic()
	}
	f.begun <- struct{}{}
	<-ctx.Done()
	f.ended.Add(1)
	return ctx.Err()
}

// TestPullFilesFault checks a panic in the fetch of one pinned file: the fetches of the
// others end, those still to come never start, and it goes on in the pull.
func TestPullFilesFault(t *testing.T) {
	f := &faultAmong{others: maxFileFetches - 1, begun: make(chan struct{}, maxFileFetches)}
	files := [][2]string{{"a", "broken"}, {"b", "b"}, {"c", "c"}, {"d", "d"}, {"e", "e"}, {"f", "f"}, {"g", "g"}}
	var layers []LayerDescriptor
	for _, file := range files {
		layers = append(layers, LayerDescriptor{Descriptor: Descriptor{
			MediaType: MediaTypePinned, Digest: revision.Sum([]byte(file[1])), Size: int64(len(file[1])),
		}})
	}
	r, err := NewRepository(Reference{Registry: "registry.test", Repository: "acme/config"}, RegistryOptions{
		Transport: transport(func(r *http.Request) (*http.Response, error) {
			return nil, f.do(r.Context(), strings.HasSuffix(r.URL.Path, layers[0].Digest.String()))
		}),
	})
	if err != nil {
		t.Fatal(err)
	}
	pull := goroutinetest.Run(t, "the pull", func() { _, _ = pullFiles(t.Context(), r, pinning(files...), layers) })
	goroutinetest.Check(t, pull())
	if n := f.ended.Load(); n != int64(f.others) {
		t.Errorf("%d other fetches ended, want the %d that had begun", n, f.others)
	}
}

// TestEachFault checks a panic in one of the calls of a sequence lookup: the other calls
// end, no further one starts, and it goes on in the lookup.
func TestEachFault(t *testing.T) {
	f := &faultAmong{others: sequenceWorkers - 1, begun: make(chan struct{}, sequenceWorkers)}
	lookup := goroutinetest.Run(t, "the lookup", func() {
		_ = each(t.Context(), 100, func(ctx context.Context, i int) error { return f.do(ctx, i == 0) })
	})
	goroutinetest.Check(t, lookup())
	if n := f.ended.Load(); n != int64(f.others) {
		t.Errorf("%d other calls ended, want the %d that had begun", n, f.others)
	}
}
