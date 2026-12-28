// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package celtypes

import (
	"bytes"
	"errors"
	"math"
	"runtime"
	"strconv"
	"strings"
	"testing"

	"cel.dev/cel-go/common/types"
	"cel.dev/cel-go/common/types/ref"
	"cel.dev/cel-go/common/types/traits"

	"github.com/ravindu-rev/ruralz/internal/expr"
	"github.com/ravindu-rev/ruralz/internal/testkit/allocs"
)

// objectOf returns an object of n members, each with value.
func objectOf(n int, value func(i int) any) map[string]any {
	m := make(map[string]any, n)
	for i := range n {
		m["member "+strconv.Itoa(i)] = value(i)
	}
	return m
}

// TestPutTellsTheLength checks that PutBody and PutJSON return how long a text is
// whatever room they get, that they write the start of it at least where it does
// not fit and all of it where it does, that they never write behind dst, and that
// they take no memory for the text.
func TestPutTellsTheLength(t *testing.T) {
	list := celList(types.String("quote \" "+strings.Repeat("é", 3000)), types.Bytes(bytes.Repeat([]byte{1, 2}, 4000)), types.Double(1.5), types.True, types.Int(-7), types.Uint(7))
	for name, tc := range map[string]struct {
		v     *Value
		plain bool
	}{
		"object":           {FromNative(objectOf(40, func(i int) any { return []any{strings.Repeat("\n", i), nil, false} })), false},
		"CEL list":         {FromVal(list), false},
		"CEL map":          {FromVal(celMap(types.String("a"), list, types.Int(3), types.Duration{Duration: 5})), false},
		"top-level string": {FromNative("line\n" + strings.Repeat("x", 9000)), true},
		"top-level bytes":  {FromVal(types.Bytes(bytes.Repeat([]byte{0xff}, 9000))), true},
	} {
		body, err := tc.v.AppendBody(nil)
		if err != nil {
			t.Fatal(err)
		}
		for form, write := range map[string]func([]byte, int, expr.Budget) (int, error){"PutBody": tc.v.PutBody, "PutJSON": tc.v.PutJSON} {
			whole, err := put(write)
			if err != nil || bytes.Equal(whole, body) == (tc.plain && form == "PutJSON") {
				t.Fatalf("%s: %s = %d bytes, %v; AppendBody writes %d", name, form, len(whole), err, len(body))
			}
			for _, room := range []int{0, 1, 5, len(whole) / 2, len(whole) - 1, len(whole), len(whole) + 3} {
				array := bytes.Repeat([]byte("."), len(whole)+8)
				n, err := write(array[:room], math.MaxInt, nil)
				if n != len(whole) || err != nil {
					t.Fatalf("%s: %s into %d bytes = %d, %v; want %d", name, form, room, n, err, len(whole))
				}
				if rest := array[min(room, n):]; len(bytes.Trim(rest, ".")) != 0 {
					t.Errorf("%s: %s wrote behind the %d bytes that it got", name, form, room)
				}
				if room >= n && !bytes.Equal(array[:n], whole) {
					t.Errorf("%s: %s into %d bytes writes another text", name, form, room)
				}
			}
			if took := allocs.Least(5, func() { _, _ = write(nil, math.MaxInt, nil) }); !raceEnabled && took > 4<<10 {
				t.Errorf("%s: %s takes %d bytes to count %d", name, form, took, len(whole))
			}
		}
	}
}

// TestPutStopsAtTheMost checks that a text over the most ends the walk through the
// value there, with a number over the most and no error, and that one of just the
// most does not.
func TestPutStopsAtTheMost(t *testing.T) {
	seen := 0
	long := FromVal(countedList{celList().(traits.Lister), 1 << 40, &seen})
	n, err := long.PutBody(nil, 1000, nil)
	if err != nil || n <= 1000 || seen > 1000 {
		t.Errorf("PutBody of an endless list = %d, %v, after %d elements", n, err, seen)
	}
	v := FromNative([]any{"abc", "def"})
	for _, tc := range []struct{ most, want int }{{13, 13}, {12, 13}, {1, 7}} {
		if n, err := v.PutJSON(nil, tc.most, nil); n != tc.want || err != nil {
			t.Errorf("PutJSON with at most %d bytes = %d, %v; want %d", tc.most, n, err, tc.want)
		}
	}
}

// countedList is a list that says that it has size elements, all 1, and counts
// those that are read.
type countedList struct {
	traits.Lister
	size int64
	seen *int
}

func (l countedList) Size() ref.Val { return types.Int(l.size) }

func (l countedList) Get(ref.Val) ref.Val {
	*l.seen++
	return types.IntOne
}

// TestPutReservesTheNames checks that the lists of the names of all objects that
// the writer is in come from the budget before they are made, that a budget
// without room for them ends the writing with its own error, and that nothing stays
// reserved after either.
func TestPutReservesTheNames(t *testing.T) {
	errNoRoom := errors.New("no room")
	const names, levels = 3000, 4
	var deep any = "leaf"
	for range levels {
		inner := deep
		deep = objectOf(names, func(i int) any {
			if i == 0 {
				return inner
			}
			return nil
		})
	}
	entries := []ref.Val{}
	for i := range names {
		entries = append(entries, types.Int(i), types.True)
	}
	for name, tc := range map[string]struct {
		v     *Value
		lists int64
	}{
		"objects": {FromNative(deep), levels * names * nameBytes},
		"CEL map": {FromVal(celMap(entries...)), names * entryBytes},
	} {
		l := &allocs.Ledger{Refusal: errNoRoom}
		want, err := tc.v.PutJSON(nil, math.MaxInt, l)
		if err != nil || l.Reserved != 0 || l.Peak < tc.lists-freeLists || l.Peak > tc.lists*9/8+freeLists {
			t.Errorf("%s: %v, at most %d bytes were reserved and %d still are, for lists of %d", name, err, l.Peak, l.Reserved, tc.lists)
		}
		for _, room := range []int64{1, l.Peak / 2, l.Peak - 1} {
			small := &allocs.Ledger{Limit: room, Refusal: errNoRoom}
			if n, err := tc.v.PutJSON(nil, math.MaxInt, small); n != 0 || err != errNoRoom || small.Reserved != 0 { //nolint:errorlint // the error of the budget itself, not one that wraps it
				t.Errorf("%s with %d bytes of %d: %d, %v, %d stay reserved", name, room, l.Peak, n, err, small.Reserved)
			}
		}
		small := &allocs.Ledger{Limit: 1, Refusal: errNoRoom}
		if n, err := tc.v.PutJSON(nil, 10, small); err != errNoRoom { //nolint:errorlint // the error of the budget itself, not one that wraps it
			t.Errorf("%s: with too little room and too long a text: %d, %v", name, n, err)
		}
		if n, err := tc.v.PutJSON(nil, math.MaxInt, nil); n != want || err != nil {
			t.Errorf("%s without a budget: %d, %v, want %d", name, n, err, want)
		}
	}
	small := &allocs.Ledger{Limit: 1, Refusal: errNoRoom}
	if _, err := FromNative(objectOf(100, func(int) any { return nil })).PutJSON(nil, math.MaxInt, small); err != nil || small.Calls != 0 {
		t.Errorf("an object of a hundred members asks the budget %d times: %v", small.Calls, err)
	}
}

// TestPutHoldsWhatItReserves checks that the heap in use never passes what is
// reserved but for freeLists while an object is written.
func TestPutHoldsWhatItReserves(t *testing.T) {
	if raceEnabled {
		t.Skip("the race detector changes what small allocations take")
	}
	defer runtime.GOMAXPROCS(runtime.GOMAXPROCS(1))
	v := FromNative(objectOf(5000, func(i int) any {
		if i%1000 == 0 {
			return objectOf(5000, func(int) any { return "x" })
		}
		return nil
	}))
	l := &allocs.Ledger{Heap: allocs.Watch()}
	if _, err := v.PutJSON(nil, math.MaxInt, l); err != nil {
		t.Fatal(err)
	}
	if l.Heap.Over > freeLists+1<<10 {
		t.Errorf("the heap was %d bytes above what was reserved", l.Heap.Over)
	}
	runtime.KeepAlive(v)
}
