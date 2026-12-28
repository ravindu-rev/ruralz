// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package lru

import (
	"strconv"
	"sync"
	"testing"
)

// TestCacheForgetsTheLeastRecentlyUsed checks the order in which a full
// cache forgets: a value read or stored again outlives those that were not.
func TestCacheForgetsTheLeastRecentlyUsed(t *testing.T) {
	t.Parallel()
	c := New[string, int](3 * (overhead + 10))
	for i, k := range []string{"a", "b", "c"} {
		c.Add(k, i, 10)
	}
	if _, ok := c.Get("a"); !ok {
		t.Fatal("a is gone before the cache is full")
	}
	c.Add("b", 10, 10)
	c.Add("d", 3, 10)
	for k, want := range map[string]int{"a": 0, "b": 10, "d": 3} {
		if v, ok := c.Get(k); !ok || v != want {
			t.Errorf("Get(%q) = %d, %t, want %d, true", k, v, ok, want)
		}
	}
	if _, ok := c.Get("c"); ok {
		t.Error("c, the one not used since, is still there")
	}
}

// TestCacheBound checks that the sizes, each entry's own cost included,
// stay within the bound, that a value of exactly the bound is stored and one
// a byte over it is not, and that a value stored in place of another is
// charged once.
func TestCacheBound(t *testing.T) {
	t.Parallel()
	const bound = 10 * overhead
	c := New[int, int](bound)
	for i := range 100 {
		c.Add(i, i, 0)
		if b := c.Bytes(); b > bound {
			t.Fatalf("after %d values the cache holds %d bytes, over its bound of %d", i+1, b, bound)
		}
	}
	if n := c.Len(); n != 10 {
		t.Errorf("Len() = %d, want 10", n)
	}
	c.Add(1000, 1, bound-overhead)
	if _, ok := c.Get(1000); !ok || c.Len() != 1 || c.Bytes() != bound {
		t.Errorf("a value of the whole bound: held %t beside %d others in %d bytes, want it alone in %d", ok, c.Len()-1, c.Bytes(), bound)
	}
	c.Add(1000, 2, 0)
	if v, _ := c.Get(1000); v != 2 || c.Bytes() != overhead {
		t.Errorf("a value stored again: %d in %d bytes, want 2 in %d", v, c.Bytes(), overhead)
	}
	c.Add(1000, 3, bound-overhead+1)
	if _, ok := c.Get(1000); ok || c.Bytes() != 0 {
		t.Errorf("a value over the bound: held %t in %d bytes, want nothing", ok, c.Bytes())
	}
}

// TestCacheDeleteFunc checks that the cache forgets the values whose keys it
// is told to, with their sizes, and no other one, and that the order of the
// rest stays.
func TestCacheDeleteFunc(t *testing.T) {
	t.Parallel()
	c := New[int, int](5 * (overhead + 10))
	for i := range 5 {
		c.Add(i, i, 10)
	}
	c.DeleteFunc(func(k int) bool { return k%2 == 1 })
	if c.Len() != 3 || c.Bytes() != 3*(overhead+10) {
		t.Errorf("the cache holds %d values in %d bytes, want 3 in %d", c.Len(), c.Bytes(), 3*(overhead+10))
	}
	for i := 5; i < 8; i++ {
		c.Add(i, i, 10)
	}
	for i, want := range []bool{false, false, true, false, true, true, true, true} {
		if _, ok := c.Get(i); ok != want {
			t.Errorf("Get(%d) finds a value: %t, want %t", i, ok, want)
		}
	}
	c.DeleteFunc(func(int) bool { return true })
	if c.Len() != 0 || c.Bytes() != 0 {
		t.Errorf("the cache holds %d values in %d bytes, want none", c.Len(), c.Bytes())
	}
}

// TestCacheConcurrentUse has many goroutines read, store and delete at once,
// for the race detector, and checks the bound at the end.
func TestCacheConcurrentUse(t *testing.T) {
	t.Parallel()
	const bound = 20 * overhead
	c := New[string, int](bound)
	var wg sync.WaitGroup
	for g := range 8 {
		wg.Go(func() {
			for i := range 500 {
				k := strconv.Itoa((g*31 + i) % 40)
				if v, ok := c.Get(k); ok && strconv.Itoa(v) != k {
					t.Errorf("Get(%q) = %d", k, v)
				}
				n, _ := strconv.Atoi(k)
				c.Add(k, n, int64(i%50))
				if i%100 == 0 {
					c.DeleteFunc(func(of string) bool { return of == k })
				}
			}
		})
	}
	wg.Wait()
	if b := c.Bytes(); b > bound {
		t.Errorf("the cache holds %d bytes, over its bound of %d", b, bound)
	}
}
