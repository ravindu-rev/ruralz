// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package message

import (
	"reflect"

	"github.com/ravindu-rev/ruralz/internal/jsonval"
)

// take reserves n bytes for what the conversion is about to hold beside the result,
// and reports whether it has them. Without them the conversion is over.
func (c *conversion) take(n int64) bool {
	if c.out.Err() != nil {
		return false
	}
	if err := c.out.Reserve(n); err != nil {
		c.out.Fail(err)
		return false
	}
	c.reserved += n
	return true
}

// give gives back n of the bytes that take reserved, for what is gone.
func (c *conversion) give(n int64) {
	c.reserved -= n
	c.out.Release(n)
}

// charge charges c for n more values of type T. It reports whether that is
// within the limit.
func charge[T any](c *conversion, n int) bool {
	c.beside += n * int(reflect.TypeFor[T]().Size())
	return c.room(0)
}

// discharge takes back the charge for n values of type T, which the conversion
// holds no more.
func discharge[T any](c *conversion, n int) {
	c.beside -= n * int(reflect.TypeFor[T]().Size())
}

// use says who reads a stack while it grows.
type use bool

const (
	// alone is a stack of which nobody has a part.
	alone use = false
	// shared is one of which the levels around the value that the conversion is at
	// have parts, which they go on with after it.
	shared use = true
)

// push appends v to s and charges c for what s grows by. It reports whether
// that is within the limit and there is memory for it.
func push[T any](c *conversion, s []T, v T, by use) ([]T, bool) {
	if len(s) == cap(s) {
		var ok bool
		if s, ok = longer(c, s, max(16, 2*cap(s)), by); !ok {
			return s, false
		}
	}
	return append(s, v), true
}

// extend appends n zero values to s and charges c for what s grows by. It
// reports whether that is within the limit and there is memory for it.
func extend[T any](c *conversion, s []T, n int, by use) ([]T, bool) {
	if len(s)+n > cap(s) {
		var ok bool
		if s, ok = longer(c, s, max(16, 2*cap(s), len(s)+n), by); !ok {
			return s, false
		}
	}
	s = s[:len(s)+n]
	clear(s[len(s)-n:])
	return s, true
}

// longer returns s in an array with room for size values, for which it charges c.
// The memory of the array is reserved before it is made. That of the one whose
// place it takes is given back then, or stays reserved until the conversion ends when
// others still read it: all those of a stack are smaller together than its last one.
func longer[T any](c *conversion, s []T, size int, by use) ([]T, bool) {
	if !charge[T](c, size-cap(s)) || !c.take(jsonval.ListSize[T](size)) {
		return s, false
	}
	array := append(make([]T, 0, size), s...)
	if by == alone {
		c.give(jsonval.ListSize[T](cap(s)))
	}
	return array, true
}

// blank makes s a list of n zero values, more than it has room for, and charges c for
// what it grows by. What s had is gone. It reports whether that is within the limit
// and there is memory for it.
func blank[T any](c *conversion, s *[]T, n int) bool {
	was := cap(*s)
	if !charge[T](c, n-was) {
		return false
	}
	*s = nil
	c.give(jsonval.ListSize[T](was))
	if !c.take(jsonval.ListSize[T](n)) {
		return false
	}
	*s = make([]T, n)
	return true
}

// widen returns s, bytes beside the result, with room for n more, and reports whether
// there is memory for them. Their array is as large as append makes it, which is what
// the caller charges c for.
func (c *conversion) widen(s []byte, n int) ([]byte, bool) {
	need, size := len(s)+n, cap(s)
	if need <= size {
		return s, true
	}
	switch {
	case need > 2*size:
		size = need
	case size < 256:
		size *= 2
	default:
		for size < need {
			size += (size + 3*256) / 4
		}
	}
	held := jsonval.AllocSize(int64(size), false)
	if !c.take(held) {
		return s, false
	}
	room := int(held)
	if size <= 8 {
		// The smallest array has 8 bytes, though it may keep 16 in use.
		room = 8
	}
	array := append(make([]byte, 0, room), s...)
	c.give(jsonval.AllocSize(int64(cap(s)), false))
	return array, true
}

// table is a map whose memory is reserved as it grows. The zero table is empty.
type table[K comparable, V any] struct {
	at map[K]V
	// room is for how many entries memory is reserved, and size how much that is.
	room int
	size int64
}

// entry has the size of a key of a map with its value, as the map holds them.
type entry[K comparable, V any] struct {
	_ K
	_ V
}

// set gives the key k the value v, and reports whether there is memory for that.
func (t *table[K, V]) set(c *conversion, k K, v V) bool {
	moved := int64(0)
	if len(t.at) == t.room {
		if _, is := t.at[k]; !is {
			room, size, stays := jsonval.MapGrowth(t.room, jsonval.SizeOf[entry[K, V]]())
			if !c.take(size - t.size + stays) {
				return false
			}
			if t.at == nil {
				t.at = map[K]V{}
			}
			t.room, t.size, moved = room, size, stays
		}
	}
	t.at[k] = v
	c.give(moved)
	return true
}

// drop empties t and gives its memory back.
func (t *table[K, V]) drop(c *conversion) {
	size := t.size
	*t = table[K, V]{}
	c.give(size)
}
