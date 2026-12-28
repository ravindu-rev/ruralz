// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

// Package lru keeps values in a fixed amount of memory and forgets the ones
// that were not used for the longest time. It holds what a Node can always
// make or be sent again: the documents of automatic persisted queries and
// the plans of federated operations (docs/architecture/07-multi-protocol.md
// "Depth, complexity and persisted queries").
//
// A Cache is safe for concurrent use. The values it returns are shared by
// everyone who asked for them.
package lru

import (
	"container/list"
	"sync"
)

// overhead is the memory charged per entry beyond what its caller counts:
// the map entry, the list element and the item.
const overhead = 160

// Cache maps keys to values, whose sizes together stay within a bound.
type Cache[K comparable, V any] struct {
	max int64

	mu   sync.Mutex
	used int64
	// order lists the entries, the most recently used first.
	order   list.List
	entries map[K]*list.Element
}

// item is what an element of the order holds.
type item[K comparable, V any] struct {
	key   K
	value V
	size  int64
}

// New returns an empty Cache of at most maxBytes.
func New[K comparable, V any](maxBytes int64) *Cache[K, V] {
	return &Cache[K, V]{max: maxBytes, entries: map[K]*list.Element{}}
}

// Get returns the value of k and whether there is one, which it marks as
// just used.
func (c *Cache[K, V]) Get(k K) (V, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	e, ok := c.entries[k]
	if !ok {
		var none V
		return none, false
	}
	c.order.MoveToFront(e)
	return e.Value.(*item[K, V]).value, true
}

// Add stores v, which takes size bytes, as the value of k, in place of any
// other, and forgets the values used the longest ago until what is left fits
// the bound. A value that does not fit alone is not stored.
func (c *Cache[K, V]) Add(k K, v V, size int64) {
	size = max(size, 0) + overhead
	c.mu.Lock()
	defer c.mu.Unlock()
	if e, ok := c.entries[k]; ok {
		c.remove(e)
	}
	if size > c.max {
		return
	}
	for c.used+size > c.max {
		c.remove(c.order.Back())
	}
	c.entries[k] = c.order.PushFront(&item[K, V]{key: k, value: v, size: size})
	c.used += size
}

// DeleteFunc forgets the values whose keys drop returns true for.
func (c *Cache[K, V]) DeleteFunc(drop func(k K) bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	for k, e := range c.entries {
		if drop(k) {
			c.remove(e)
		}
	}
}

// remove forgets the entry of e; c.mu is held.
func (c *Cache[K, V]) remove(e *list.Element) {
	it := c.order.Remove(e).(*item[K, V])
	delete(c.entries, it.key)
	c.used -= it.size
}

// Len returns how many values c holds.
func (c *Cache[K, V]) Len() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return len(c.entries)
}

// Bytes returns how much of the bound the values of c take.
func (c *Cache[K, V]) Bytes() int64 {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.used
}
