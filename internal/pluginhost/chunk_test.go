// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package pluginhost

import (
	"testing"

	"github.com/ravindu-rev/ruralz/internal/filter"
	"github.com/ravindu-rev/ruralz/internal/filter/filtertest"
	"github.com/ravindu-rev/ruralz/internal/phase"
	ht "github.com/ravindu-rev/ruralz/internal/pluginhost/pluginhosttest"
	"github.com/ravindu-rev/ruralz/pkg/config/v1alpha1"
)

// chunkFilter builds a Policy whose Plugin runs body in onChunk, with
// chunk_read and chunk_replace.
func chunkFilter(h *harness, body func(g *ht.Guest) [][]byte) *Filter {
	h.t.Helper()
	g := ht.NewGuest("chunk_read", "chunk_replace")
	g.Phase("rz_on_chunk", nil, body(g)...)
	return h.one(pluginOpts{
		bin: g.Encode(), phases: []v1alpha1.Phase{v1alpha1.PhaseOnChunk},
		caps: []v1alpha1.Capability{v1alpha1.CapabilityStreamRead, v1alpha1.CapabilityStreamWrite},
	}, buildOpts{})
}

// readChunk calls chunk_read with n bytes of room at Scratch and the
// direction at 200, and checks what it returns.
func readChunk(g *ht.Guest, n int, want string, dir int32) []byte {
	return ht.Code(
		ht.Check(g.Call("chunk_read", ht.Addr(ht.Scratch), ht.I32Const(ht.Size(n)), ht.I32Const(200)), ht.Size(len(want))),
		ht.CheckMem(ht.Scratch, []byte(want)),
		ht.Check(ht.Code(ht.I32Const(200), ht.I32Load(0)), dir),
	)
}

// TestChunkReadReplaceEnd: a guest reads its chunk in parts and learns the
// direction, puts something in its place, and ends the stream after it. Its
// reads go on with the chunk the call got, whatever it replaced it with
// meanwhile.
func TestChunkReadReplaceEnd(t *testing.T) {
	for _, tc := range []struct {
		name     string
		toClient bool
		dir      int32
	}{{"to the client", true, directionToClient}, {"to the Upstream", false, directionToUpstream}} {
		t.Run(tc.name, func(t *testing.T) {
			h := newHarness(t)
			f := chunkFilter(h, func(g *ht.Guest) [][]byte {
				return [][]byte{
					readChunk(g, 4, "data", tc.dir),
					ht.Check(g.Call("chunk_replace", g.Str("mine")), 0),
					readChunk(g, 4, ": on", tc.dir),
					readChunk(g, 4, "e", tc.dir),
					readChunk(g, 4, "", tc.dir),
					ht.I32Const(resultEndStream),
				}
			})
			x := exchange(nil)
			c := &filtertest.Chunk{Bytes: []byte("data: one"), Client: tc.toClient}
			x.ChunkV = c
			if r := handle(f, phase.OnChunk, x); r.Outcome != filter.Continue {
				t.Fatalf("Handle = %+v, want Continue", r)
			}
			if string(c.Bytes) != "mine" || !c.Ended || c.Code != "" {
				t.Errorf("the chunk became %q, ended %v with code %q", c.Bytes, c.Ended, c.Code)
			}
		})
	}
}

// TestChunkReadAfterReplace: a first chunk_read after a chunk_replace reads
// the chunk the call got, and an empty replacement takes the chunk out.
func TestChunkReadAfterReplace(t *testing.T) {
	h := newHarness(t)
	f := chunkFilter(h, func(g *ht.Guest) [][]byte {
		return [][]byte{
			ht.Check(g.Call("chunk_replace", ht.I32Const(0), ht.I32Const(0)), 0),
			readChunk(g, 16, "data: one", directionToClient),
			ht.I32Const(0),
		}
	})
	x := exchange(nil)
	c := &filtertest.Chunk{Bytes: []byte("data: one"), Client: true}
	x.ChunkV = c
	if r := handle(f, phase.OnChunk, x); r.Outcome != filter.Continue {
		t.Fatalf("Handle = %+v, want Continue", r)
	}
	if !c.Replaced || len(c.Bytes) != 0 || c.Ended {
		t.Errorf("the chunk became %q, ended %v", c.Bytes, c.Ended)
	}
}

// TestChunkReplaceRefused: a replacement the stream refuses, over
// limits.maxChunkBytes or what the buffer budget has free, is ERR_LIMIT to
// the guest, which decides what follows, and leaves the chunk as it was.
func TestChunkReplaceRefused(t *testing.T) {
	for _, refuse := range []error{filter.ErrTooLarge, filter.ErrBudget} {
		h := newHarness(t)
		f := chunkFilter(h, func(g *ht.Guest) [][]byte {
			return [][]byte{ht.Check(g.Call("chunk_replace", g.Str("mine")), errLimit), ht.I32Const(0)}
		})
		x := exchange(nil)
		c := &filtertest.Chunk{Bytes: []byte("data: one"), Client: true, Refuse: refuse}
		x.ChunkV = c
		if r := handle(f, phase.OnChunk, x); r.Outcome != filter.Continue || string(c.Bytes) != "data: one" {
			t.Errorf("%v: Handle = %+v, chunk %q", refuse, r, c.Bytes)
		}
	}
}
