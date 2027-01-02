// Copyright 2027 Revington
// SPDX-License-Identifier: Apache-2.0

package kafka

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"slices"
	"testing"

	"github.com/twmb/franz-go/pkg/kmsg"
)

// fetchVersions are the versions of a fetch that a broker may answer in.
func fetchVersions() []int16 {
	var all []int16
	for v := int16(4); v <= kmsg.NewPtrFetchRequest().MaxVersion(); v++ {
		all = append(all, v)
	}
	return all
}

// panics is a reader that panics.
type panics struct{}

func (panics) Read([]byte) (int, error) { panic("a fault of the reader") }

// TestTakeBroken checks that an answer that breaks at any point costs nothing: the
// room that the consumer kept for it is free again, that for the transactions that
// were rolled back included, and the next fetch brings every record that is missing,
// and none twice.
func TestTakeBroken(t *testing.T) {
	log := logOf(
		t,
		entry{first: 0, values: []string{"a", "b"}},
		entry{first: 2, values: []string{"rolled", "back"}, producer: 7, transactional: true},
		entry{first: 4, producer: 7, control: true, rollback: true},
		entry{first: 5, values: []string{"c", "d", "e"}, codec: gzipped},
	)
	back := []rolled{{producer: 7, first: 2}, {producer: 8, first: 90}, {producer: 9, first: 95}}
	parts := []slice{{topic: "orders", part: 0, rolled: back, data: log}, {topic: "orders", part: 1, rolled: back, data: log}}
	for _, version := range fetchVersions() {
		whole := answerOf(version, parts...)
		for _, tc := range []struct {
			name string
			// rest is what comes behind the first bytes of the answer, and size what the
			// broker says that there is for n of them.
			rest io.Reader
			size func(n int) int
		}{
			{"the connection ends", bytes.NewReader(nil), func(int) int { return len(whole) }},
			{"the connection fails", failing{}, func(int) int { return len(whole) }},
			{"the answer ends", bytes.NewReader(nil), func(n int) int { return n }},
			{"the reader panics", panics{}, func(int) int { return len(whole) }},
		} {
			t.Run(fmt.Sprintf("version %d, %s", version, tc.name), func(t *testing.T) {
				for n := range whole {
					b := newBare(t, 64<<10, 2, "orders")
					when := fmt.Sprintf("after %d of %d bytes", n, len(whole))
					if err := b.fetch(t.Context(), version, tc.size(n), io.MultiReader(bytes.NewReader(whole[:n]), tc.rest)); err == nil {
						t.Fatalf("%s: the answer is a good one", when)
					}
					b.balanced(when)
					b.done()
					if used := b.room.used(); used != 0 {
						t.Fatalf("%s: %d bytes are taken once Work is done", when, used)
					}
					b.clk.Advance(answerTimeout)
					if err := b.fetch(t.Context(), version, len(whole), bytes.NewReader(whole)); err != nil {
						t.Fatalf("%s: the next answer: %v", when, err)
					}
					b.done()
					b.balanced(when + " and the next answer")
					for part := range 2 {
						if got, want := b.of(part), counting(8, 2, 3, 4); !slices.Equal(got, want) {
							t.Fatalf("%s: Work got %q of partition %d, want %q", when, got, part, want)
						}
						if got := b.lane(int32(part)).done; got != 8 {
							t.Fatalf("%s: partition %d is done up to %d, want 8", when, part, got)
						}
					}
				}
			})
		}
	}
}

// failing is a reader that fails.
type failing struct{}

var errReset = errors.New("connection reset by peer")

func (failing) Read([]byte) (int, error) { return 0, errReset }
