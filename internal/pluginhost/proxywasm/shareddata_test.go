// Copyright 2027 Revington
// SPDX-License-Identifier: Apache-2.0

package proxywasm

import (
	"bytes"
	"math"
	"strconv"
	"sync"
	"testing"
)

// TestSharedDataCompareAndSwap follows a key through writes with and without a
// number.
func TestSharedDataCompareAndSwap(t *testing.T) {
	var d SharedData
	key := []byte("k")
	if _, cas, ok := d.Get(key); ok || cas != 0 {
		t.Fatalf("Get() of a missing key = %d, %v, want 0, false", cas, ok)
	}
	if st := d.Set(key, []byte("a"), 7); st != StatusOK {
		t.Fatalf("Set() of a missing key with a number = %d, want OK", st)
	}
	v, first, ok := d.Get(key)
	if !ok || string(v) != "a" || first == 0 {
		t.Fatalf("Get() = %q, %d, %v, want the value with a number other than 0", v, first, ok)
	}
	if st := d.Set(key, []byte("b"), first+1); st != StatusCASMismatch {
		t.Errorf("Set() with another number = %d, want a mismatch", st)
	}
	if v, cas, _ := d.Get(key); string(v) != "a" || cas != first {
		t.Errorf("Get() behind a mismatch = %q, %d, want the value unchanged", v, cas)
	}
	if st := d.Set(key, []byte("b"), first); st != StatusOK {
		t.Errorf("Set() with the number of the value = %d, want OK", st)
	}
	if st := d.Set(key, []byte("a"), 0); st != StatusOK {
		t.Errorf("Set() without a number = %d, want OK", st)
	}
	if _, cas, _ := d.Get(key); cas == first {
		t.Error("a value that is back has the number it had before")
	}
}

// TestSharedDataNumberSkipsZero pins that the numbers go on at 1 behind the
// highest, since 0 asks for a write without a comparison.
func TestSharedDataNumberSkipsZero(t *testing.T) {
	d := SharedData{version: math.MaxUint32}
	d.Set([]byte("k"), nil, 0)
	if _, cas, _ := d.Get([]byte("k")); cas != 1 {
		t.Errorf("the number behind the highest is %d, want 1", cas)
	}
}

// TestSharedDataBytesLimit fills the map to its last byte. What does not fit
// changes nothing, and a value that gets shorter gives room back.
func TestSharedDataBytesLimit(t *testing.T) {
	var d SharedData
	if st := d.Set([]byte("k"), bytes.Repeat([]byte("x"), SharedDataBytes-1), 0); st != StatusOK {
		t.Fatalf("Set() up to the limit = %d, want OK", st)
	}
	if keys, n := d.Len(); keys != 1 || n != SharedDataBytes {
		t.Fatalf("Len() = %d, %d, want one key and %d bytes", keys, n, SharedDataBytes)
	}
	if st := d.Set([]byte("l"), nil, 0); st != StatusInternalFailure {
		t.Errorf("Set() of a key past the limit = %d, want an internal failure", st)
	}
	if st := d.Set([]byte("k"), bytes.Repeat([]byte("x"), SharedDataBytes), 0); st != StatusInternalFailure {
		t.Errorf("Set() of a value past the limit = %d, want an internal failure", st)
	}
	if v, _, _ := d.Get([]byte("k")); len(v) != SharedDataBytes-1 {
		t.Errorf("a refused value left %d bytes, want the ones there were", len(v))
	}
	if st := d.Set([]byte("k"), []byte("short"), 0); st != StatusOK {
		t.Errorf("Set() of a shorter value = %d, want OK", st)
	}
	if st := d.Set([]byte("l"), []byte("fits"), 0); st != StatusOK {
		t.Errorf("Set() of a key into the room that is back = %d, want OK", st)
	}
	if keys, n := d.Len(); keys != 2 || n != len("k")+len("short")+len("l")+len("fits") {
		t.Errorf("Len() = %d, %d, want 2 keys and their bytes", keys, n)
	}
}

// TestSharedDataKeysLimit refuses the key past the limit, and none that is there.
func TestSharedDataKeysLimit(t *testing.T) {
	var d SharedData
	for i := range SharedDataKeys {
		if st := d.Set(strconv.AppendInt(nil, int64(i), 10), nil, 0); st != StatusOK {
			t.Fatalf("Set() of key %d = %d, want OK", i, st)
		}
	}
	if st := d.Set([]byte("one more"), nil, 0); st != StatusInternalFailure {
		t.Errorf("Set() of a key past the limit = %d, want an internal failure", st)
	}
	if st := d.Set([]byte("0"), []byte("v"), 0); st != StatusOK {
		t.Errorf("Set() of a key that is there = %d, want OK", st)
	}
}

// TestSharedDataCountsUnderContention counts with compare-and-swap from several
// goroutines, as the instances of a pool do: no step is lost.
func TestSharedDataCountsUnderContention(t *testing.T) {
	var d SharedData
	const writers, steps = 4, 100
	key := []byte("n")
	d.Set(key, []byte("0"), 0)
	var wg sync.WaitGroup
	for range writers {
		wg.Go(func() {
			for range steps {
				for {
					v, cas, _ := d.Get(key)
					n, err := strconv.Atoi(string(v))
					if err != nil {
						t.Errorf("the counter holds %q", v)
						return
					}
					if d.Set(key, strconv.AppendInt(nil, int64(n+1), 10), cas) == StatusOK {
						break
					}
				}
			}
		})
	}
	wg.Wait()
	if v, _, _ := d.Get(key); string(v) != strconv.Itoa(writers*steps) {
		t.Errorf("the counter is at %s, want %d", v, writers*steps)
	}
}
