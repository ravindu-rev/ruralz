// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package allocs

import (
	"errors"
	"fmt"
	"runtime"
	"testing"
)

// Work is something that the code under test builds with memory from a budget.
type Work struct {
	// Name is that of its test.
	Name string
	// Do builds it with memory from b, and returns what came of it with how many bytes
	// of b stay reserved for that. It is called many times, and has nothing left of one
	// call at the next.
	Do func(b *Ledger) (result any, held int64, err error)
	// Refused says that the input may be refused however much room b has.
	Refused bool
	// Beside is how many bytes it may hold that are not reserved, since they do not grow
	// with what comes from outside. A few small structures need no mention.
	Beside int64
}

// slack is how many bytes the structures take that need no mention.
const slack = 1 << 10

// CheckFirst checks of each Work that it reserves whatever it builds before that is
// there, and at its end gives back all but what it says is held. It skips the test in a
// build with the race detector, which changes what small allocations take.
func CheckFirst(t *testing.T, works ...Work) {
	t.Helper()
	if raceEnabled {
		t.Skip("the race detector changes what small allocations take")
	}
	defer runtime.GOMAXPROCS(runtime.GOMAXPROCS(1))
	for _, w := range works {
		t.Run(w.Name, func(t *testing.T) {
			// The first time leaves what is made once.
			_, _, _ = w.Do(new(Ledger))
			l := new(Ledger)
			l.Heap = Watch()
			result, held, err := w.Do(l)
			l.Heap.Measure(l.Reserved)
			if l.Heap.Over > slack+w.Beside {
				t.Errorf("the heap was %d bytes above what was reserved, which was %d bytes at most", l.Heap.Over, l.Peak)
			}
			if err != nil && !w.Refused {
				t.Errorf("with all the room there is: %v", err)
			}
			if l.Reserved != held {
				t.Errorf("%d bytes stay reserved, want %d", l.Reserved, held)
			}
			runtime.KeepAlive(result)
		})
	}
}

// CheckRefusals checks of each Work that wherever its memory ends its error is that of
// the budget, and that nothing stays reserved after it. The last memory of all may be for
// a copy of the result that takes less than its array does: without it the array goes with
// the result, and all of that stays reserved.
func CheckRefusals(t *testing.T, works ...Work) {
	t.Helper()
	full := errors.New("no room is left")
	for _, w := range works {
		t.Run(w.Name, func(t *testing.T) {
			whole := new(Ledger)
			_, held, want := w.Do(whole)
			if whole.Reserved != held {
				t.Errorf("%d bytes stay reserved, want %d", whole.Reserved, held)
			}
			for after := 1; after < whole.Calls; after += 1 + after/8 {
				l := &Ledger{After: after, Refusal: full}
				_, held, err := w.Do(l)
				if after == whole.Calls-1 && err == nil && want == nil && held > 0 && l.Reserved == held {
					continue
				}
				if !errors.Is(err, full) {
					t.Errorf("with %d of %d reservations the error is %v, want that of the budget", after, whole.Calls, err)
				}
				if l.Reserved != 0 {
					t.Errorf("with %d of %d reservations %d bytes stay reserved, want none", after, whole.Calls, l.Reserved)
				}
			}
			// A little less than it takes at the most may be enough, where an array gets less
			// room to spare.
			for _, limit := range []int64{whole.Peak - 1, whole.Peak / 2, whole.Peak / 10} {
				if limit <= 0 {
					continue
				}
				l := &Ledger{Limit: limit, Refusal: full}
				_, held, err := w.Do(l)
				if !errors.Is(err, full) && fmt.Sprint(err) != fmt.Sprint(want) {
					t.Errorf("with %d of %d bytes the error is %v, want that of the budget or %v", limit, whole.Peak, err, want)
				}
				if l.Reserved != held {
					t.Errorf("with %d of %d bytes %d stay reserved, want %d", limit, whole.Peak, l.Reserved, held)
				}
			}
		})
	}
}
