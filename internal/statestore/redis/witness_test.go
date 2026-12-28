// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package redis

import (
	"math"
	"strconv"
	"testing"
	"time"

	"github.com/ravindu-rev/ruralz/internal/statestore"
	"github.com/ravindu-rev/ruralz/internal/statestore/keys"
	"github.com/ravindu-rev/ruralz/internal/statestore/statestoretest"
)

// What the entry MAC covers of a Semantic Cache entry, and what a Node
// believes of a server without it (docs/architecture/08-security-and-
// identity.md "Secrets" rule 9).

// peaked is an embedding one value of which is share of the vector's length,
// as some embedding models give every vector.
func peaked(name string, dims int, share float64) []float32 {
	v := statestoretest.Embedding(name, dims)
	square := 0.0
	for i, f := range v {
		if i != dims/3 {
			square += float64(f) * float64(f)
		}
	}
	v[dims/3] = float32(share * math.Sqrt(square/(1-share*share)))
	return v
}

// TestNodeCosineDecides: a server only proposes an entry to a Node with a MAC
// key. Whatever it claims of the similarity, the Node's own cosine makes the
// hit or the miss, and is the similarity of the hit.
func TestNodeCosineDecides(t *testing.T) {
	onEngines(t, func(t *testing.T, id fakeIdentity) {
		const dims, cos = 1536, 0.9
		f := newSemantic(t, dims, fixtureOptions{fake: fakeOptions{identity: id}, mac: macKey()})
		stored := peaked("stored", dims, 0.5)
		asked := statestoretest.Leaning(stored, cos, "asked")
		f.keep(stored, "x")
		own := f.look(asked, cos-statestoretest.SemanticAccuracy).Similarity
		if math.Abs(own-cos) > statestoretest.SemanticAccuracy {
			t.Fatalf("similarity %v of an entry at %v", own, cos)
		}
		for _, tc := range []struct {
			name           string
			least, claimed float64
			want           bool
		}{
			{"just below the threshold, claimed just above it", cos + 0.005, cos + 0.008, false},
			{"far below the threshold, claimed equal", 0.99, 1, false},
			{"just above the threshold, claimed nearer", cos - 0.005, cos + 0.008, true},
			{"above the threshold, claimed equal", 0.5, 1, true},
			{"above the threshold, claimed farther", 0.5, 0.6, true},
			{"claimed infinitely near", 0.5, math.Inf(1), true},
			{"claimed below the threshold", cos - 0.005, 0.5, false},
			{"claimed to be no number", 0.5, math.NaN(), false},
		} {
			t.Run(tc.name, func(t *testing.T) {
				f.srv.claim(func(float64) float64 { return tc.claimed })
				l := f.look(asked, tc.least)
				switch {
				case tc.want && (!l.Found || l.Similarity != own || string(l.Entry.Completion) != "x"):
					t.Errorf("at a threshold of %v, claimed to be at %v: found %v, similarity %v; want the entry at %v", tc.least, tc.claimed, l.Found, l.Similarity, own)
				case !tc.want && !empty(l):
					t.Errorf("at a threshold of %v, claimed to be at %v: %+v; want a miss that shows nothing", tc.least, tc.claimed, *l)
				}
			})
		}
		for name, v := range map[string][]float32{
			"one large value": stored, "even values": statestoretest.Embedding("even", dims), "a huge value": peaked("huge", dims, 0.95),
		} {
			t.Run("equal vector, "+name, func(t *testing.T) {
				f.srv.claim(nil)
				f.keep(v, name)
				f.srv.claim(func(cos float64) float64 { return cos - 0.03 })
				if l := f.look(v, 0.95); !l.Found || l.Similarity != 1 || string(l.Entry.Completion) != name {
					t.Errorf("found %v, similarity %v, %q; want the entry of the same vector at exactly 1", l.Found, l.Similarity, l.Entry.Completion)
				}
			})
		}
		if text := f.logs.text(); f.logs.count(f.d.mac.Refusal([]byte{keys.MarkTagged})) != 0 {
			t.Errorf("a claim that is off was logged as an entry that failed its check:\n%s", text)
		}
	})
}

// TestServerScoreStandsWithoutKey: without a MAC key the server's score is
// the similarity, as nothing tells the Node of another.
func TestServerScoreStandsWithoutKey(t *testing.T) {
	onEngines(t, func(t *testing.T, id fakeIdentity) {
		f := newSemantic(t, 8, fixtureOptions{fake: fakeOptions{identity: id}})
		v := statestoretest.Embedding("stored", 8)
		f.keep(v, "x")
		f.srv.claim(func(float64) float64 { return 0.75 })
		if l := f.look(v, 0.75); !l.Found || l.Similarity != 0.75 {
			t.Errorf("found %v at %v, want the claimed 0.75", l.Found, l.Similarity)
		}
		if l := f.look(v, 0.75001); !empty(l) {
			t.Errorf("above the claimed similarity: %+v", *l)
		}
	})
}

// TestSketchCosine: the cosine that a Node computes from the 8-bit copy of a
// vector is within statestoretest.SemanticAccuracy of the exact one, whatever
// share of the vector one value has, and of an equal vector it is 1.
func TestSketchCosine(t *testing.T) {
	for _, dims := range []int{256, 384, 768, 1536, 3072, statestore.MaxSemanticDimensions} {
		for _, share := range []float64{0, 0.3, 0.5, 0.7, 0.9} {
			for i := range 6 {
				name := strconv.Itoa(dims) + "/" + strconv.FormatFloat(share, 'g', -1, 64) + "/" + strconv.Itoa(i)
				v := statestoretest.Embedding(name, dims)
				if share > 0 {
					v = peaked(name, dims, share)
				}
				sketch := appendSketch(nil, unitVector(v))
				if len(sketch) != sketchHead+dims {
					t.Fatalf("%s: a sketch of %d bytes, want %d", name, len(sketch), sketchHead+dims)
				}
				if got := sketchCosine(sketch, unitVector(v)); statestore.SemanticSimilarity(got) != 1 {
					t.Errorf("%s: cosine %v of the vector itself", name, got)
				}
				for _, cos := range []float64{0.8, 0.85, 0.9, 0.95, 0.99, -1} {
					w := statestoretest.Leaning(v, cos, name+"/asked")
					exact := statestoretest.Cosine(v, w)
					if got := sketchCosine(sketch, unitVector(w)); math.Abs(got-exact) > statestoretest.SemanticAccuracy {
						t.Errorf("%s: cosine %v, want %v", name, got, exact)
					}
				}
			}
		}
	}
	// A vector along one axis, and one of the smallest and the largest values
	// a float32 has.
	for _, v := range [][]float32{{0, 0, -1}, {math.SmallestNonzeroFloat32, 0}, {math.MaxFloat32, -math.MaxFloat32, math.SmallestNonzeroFloat32}} {
		if got := sketchCosine(appendSketch(nil, unitVector(v)), unitVector(v)); statestore.SemanticSimilarity(got) != 1 {
			t.Errorf("%v: cosine %v of the vector itself", v, got)
		}
	}
}

// TestRefusedEntryWarns: an entry that this Node did not write as it stands,
// and a clock that disagrees, are misses that show nothing and that the log
// tells, at most once in 10 s.
func TestRefusedEntryWarns(t *testing.T) {
	onEngines(t, func(t *testing.T, id fakeIdentity) {
		v := statestoretest.Embedding("stored", 64)
		failed := (*keys.MAC)(nil).Refusal(nil)
		// forge makes the server tell a time by later than its own.
		forge := func(f *semanticFixture, by time.Duration) {
			f.srv.clearFaults()
			at := f.clk.Now().Add(by)
			sec, usec := strconv.FormatInt(at.Unix(), 10), strconv.Itoa(at.Nanosecond()/1000)
			f.srv.inject(&fault{cmd: "TIME", raw: array(bulk(sec), bulk(usec))})
		}
		for _, tc := range []struct {
			name, warning string
			mac           []byte
			change        func(f *semanticFixture, r *statestoretest.SemanticRecord)
		}{
			{"another tag", failed, macKey(), func(_ *semanticFixture, r *statestoretest.SemanticRecord) { r.Sealed[len(r.Sealed)-1] ^= 1 }},
			{"no tag", failed, macKey(), func(_ *semanticFixture, r *statestoretest.SemanticRecord) {
				r.Sealed = append([]byte{keys.MarkUntagged}, r.Sealed[1:len(r.Sealed)-keys.TagSize]...)
			}},
			{"another time", failed, macKey(), func(_ *semanticFixture, r *statestoretest.SemanticRecord) {
				r.At += statestore.ClockSkew.Milliseconds() + 1
			}},
			{"a server whose clock was set back", keys.ClockWarning, macKey(), func(f *semanticFixture, _ *statestoretest.SemanticRecord) {
				forge(f, -statestore.ClockSkew-time.Millisecond)
			}},
			{"a server whose clock is ahead", keys.ClockWarning, macKey(), func(f *semanticFixture, _ *statestoretest.SemanticRecord) {
				forge(f, statestore.ClockSkew+time.Millisecond)
			}},
		} {
			t.Run(tc.name, func(t *testing.T) {
				f := newSemantic(t, 64, fixtureOptions{fake: fakeOptions{identity: id}, mac: tc.mac})
				f.keep(v, "x")
				r, ok := f.srv.record(f.key, v)
				if !ok {
					t.Fatal("no entry to change")
				}
				tc.change(f, &r)
				f.srv.put(r)
				for range 3 {
					if l := f.look(v, 0.5); !empty(l) {
						t.Fatalf("%+v; want a miss that shows nothing", *l)
					}
				}
				if n := f.logs.count(tc.warning); n != 1 {
					t.Fatalf("%q logged %d times for three lookups, want once:\n%s", tc.warning, n, f.logs.text())
				}
				f.clk.Advance(10 * time.Second)
				if tc.warning == keys.ClockWarning {
					// The forged clock runs on with the Node's.
					tc.change(f, &r)
				}
				f.look(v, 0.5)
				if n := f.logs.count(tc.warning); n != 2 {
					t.Fatalf("%q logged %d times after 10 s, want twice", tc.warning, n)
				}
			})
		}
		t.Run("tagged, on a Node without a key", func(t *testing.T) {
			f := newSemantic(t, 64, fixtureOptions{fake: fakeOptions{identity: id}})
			f.keep(v, "x")
			r, _ := f.srv.record(f.key, v)
			r.Sealed[0] = keys.MarkTagged
			f.srv.put(r)
			if l := f.look(v, 0.5); !empty(l) {
				t.Fatalf("%+v; want a miss that shows nothing", *l)
			}
			if warning := (*keys.MAC)(nil).Refusal([]byte{keys.MarkTagged}); f.logs.count(warning) != 1 {
				t.Fatalf("%q not logged:\n%s", warning, f.logs.text())
			}
		})
	})
}

// TestAnotherVectorWarns: on valkey-search a hash whose vector is not the one
// its name stands for is an entry that failed its check. A Vector Set does
// not return its vectors, so there the entry is as near as its own is.
func TestAnotherVectorWarns(t *testing.T) {
	onEngines(t, func(t *testing.T, id fakeIdentity) {
		f := newSemantic(t, 64, fixtureOptions{fake: fakeOptions{identity: id}, mac: macKey()})
		v, w := statestoretest.Embedding("stored", 64), statestoretest.Embedding("victim", 64)
		f.keep(v, "x")
		r, _ := f.srv.record(f.key, v)
		r.Vector, _ = statestoretest.UnitVector(w)
		f.srv.put(r)
		if l := f.look(w, 0.5); !empty(l) {
			t.Fatalf("the entry of another vector: %+v; want a miss that shows nothing", *l)
		}
		want := 0
		if id.ft {
			want = 1
		}
		if n := f.logs.count(f.d.mac.Refusal([]byte{keys.MarkTagged})); n != want {
			t.Errorf("%d warnings, want %d:\n%s", n, want, f.logs.text())
		}
	})
}

// TestStoreOnSkewedClock: a Node with a MAC key whose clock is more than 60 s
// off the server's, on either side, stores nothing, as every Node would
// refuse the entry. One that is 60 s off stores and hits, and so does a Node
// without a key, however far off it is.
func TestStoreOnSkewedClock(t *testing.T) {
	const skew = statestore.ClockSkew
	onEngines(t, func(t *testing.T, id fakeIdentity) {
		v := statestoretest.Embedding("stored", 64)
		for _, tc := range []struct {
			name   string
			ahead  time.Duration
			mac    []byte
			stores bool
		}{
			{"a server 60 s behind", -skew, macKey(), true},
			{"a server 60 s ahead", skew, macKey(), true},
			{"a server further behind", -skew - time.Millisecond, macKey(), false},
			{"a server further ahead", skew + time.Millisecond, macKey(), false},
			{"a server a day behind, without a key", -24 * time.Hour, nil, true},
			{"a server a day ahead, without a key", 24 * time.Hour, nil, true},
		} {
			t.Run(tc.name, func(t *testing.T) {
				f := newSemantic(t, 64, fixtureOptions{fake: fakeOptions{identity: id, ahead: tc.ahead}, mac: tc.mac})
				if l := f.look(v, 0.5); !empty(l) {
					t.Fatalf("a hit in an empty cache: %+v", *l)
				}
				w := f.store(v, "x")
				f.write(w)
				if tc.stores {
					if w.Err != nil || !w.Applied {
						t.Fatalf("store: Err %v, Applied %v", w.Err, w.Applied)
					}
					if l := f.look(v, 0.5); !l.Found || string(l.Entry.Completion) != "x" {
						t.Fatalf("lookup: %+v, want the entry", *l)
					}
					return
				}
				if w.Err != statestore.ErrFailed || w.Applied || f.srv.count("EVALSHA") != 0 {
					t.Fatalf("store: Err %v, Applied %v, %d scripts; want RZ-STS-002 without a call", w.Err, w.Applied, f.srv.count("EVALSHA"))
				}
				if f.logs.count(keys.ClockWarning) != 1 {
					t.Fatalf("%q not logged:\n%s", keys.ClockWarning, f.logs.text())
				}
			})
		}
	})
}

// TestSealedSize: what the tag and the witness add to a stored entry is what
// the caps and the memory rules count for them.
func TestSealedSize(t *testing.T) {
	onEngines(t, func(t *testing.T, id fakeIdentity) {
		for _, dims := range []int{1, 2, 3, 4, 256, 1536, 3072} {
			v := statestoretest.Embedding("stored", dims)
			// The payload as the server holds it, and the size beside it.
			stored := func(mac []byte) (payload int) {
				f := newSemantic(t, dims, fixtureOptions{fake: fakeOptions{identity: id}, mac: mac})
				st := f.keep(v, "xyz")
				e := engineVectorSets
				if id.ft {
					e = engineSearch
				}
				if n := f.d.sealedSize(e, dims); (n == 0) != (mac == nil) {
					t.Fatalf("%d values: %d bytes for the tag, with a key: %v", dims, n, mac != nil)
				}
				key, _ := place(e, &f.key, func() keys.EntryID { _, name := statestoretest.UnitVector(v); return name }())
				f.srv.mu.Lock()
				defer f.srv.mu.Unlock()
				size := ""
				if id.ft {
					h := f.srv.hash(string(key)).f
					payload, size = len(h[keys.FieldPayload]), h[keys.FieldSize]
				} else {
					for _, e := range f.srv.vset(string(key)).m {
						m := libAttrRE().FindStringSubmatch(e.attr)
						payload, size = len(e.attr)-len(m[0]), m[2]
					}
				}
				if want := strconv.Itoa(st.Size() + f.d.sealedSize(e, dims)); size != want {
					t.Errorf("%d values: the entry counts for %s bytes, want %s", dims, size, want)
				}
				return payload
			}
			plain := stored(nil)
			keyed := stored(macKey())
			want := 8 + 32
			if !id.ft {
				want = (8 + 4 + dims + 32 + 2) / 3 * 4
			}
			// Base64 rounds both payloads up to 4 bytes for every 3.
			if more := keyed - plain; more > want || more < want-4 {
				t.Errorf("%d values: the tag and the witness take %d bytes, want %d", dims, more, want)
			}
		}
	})
}
