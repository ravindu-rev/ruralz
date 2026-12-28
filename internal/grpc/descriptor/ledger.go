// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package descriptor

import (
	"context"
	"iter"
	"reflect"
	"strings"
)

// What reading a set may cost: so much for each of its bytes, and a base that
// a set of any size has. Limits.Memory bounds the memory beside it.
const (
	memoryPerByte = 64
	memoryBase    = 1 << 20
	stepsPerByte  = 64
	stepsBase     = 1 << 20
	// stepsPerCheck is how much work goes by between two looks at the context.
	stepsPerCheck = 1 << 16
)

// ledger counts what reading a set costs against what a set of its size may
// cost. Everything that the reader and the linker allocate comes from the
// blocks, the text and the tables below, which charge it before they
// allocate it, and everything whose cost grows with the input is charged as
// steps where it is done. So a set costs memory and time in proportion to its
// bytes whatever it declares, and a part of the reader that is added later
// has no way around the ledger.
type ledger struct {
	// input is the size of the set.
	input int
	// memory is what was allocated, and held the part of it the set keeps.
	memory, maxMemory, held int64
	// steps counts a record read, and a byte copied, hashed or compared.
	steps, maxSteps, nextCheck int64
}

// newLedger returns the ledger of a set of input bytes.
func newLedger(input int, l Limits) *ledger {
	return &ledger{
		input:     input,
		maxMemory: min(int64(l.Memory), memoryBase+memoryPerByte*int64(input)),
		maxSteps:  stepsBase + stepsPerByte*int64(input),
	}
}

// charge counts n bytes before they are allocated. The allocator rounds an
// allocation up, by less than a quarter and never by more than a page.
func (l *ledger) charge(n int64, kept bool) error {
	const page = 8 << 10
	n += min(n/4, page) + 32
	if n > l.maxMemory-l.memory {
		return fail(ReasonLimit, "the FileDescriptorSet of %d bytes takes more than %d bytes of memory to read", l.input, l.maxMemory)
	}
	l.memory += n
	if kept {
		l.held += n
	}
	return nil
}

// spend counts n steps. It gives the error of a ctx that ended.
func (l *ledger) spend(ctx context.Context, n int) error {
	l.steps += int64(n)
	if l.steps > l.maxSteps {
		return failHint(ReasonLimit, "write every type name in full, with a leading dot, as protoc does",
			"the FileDescriptorSet of %d bytes takes more than %d steps to read", l.input, l.maxSteps)
	}
	if l.steps >= l.nextCheck {
		l.nextCheck = l.steps + stepsPerCheck
		return ctx.Err()
	}
	return nil
}

// sizeOf returns the size of a T.
func sizeOf[T any]() int64 {
	return int64(reflect.TypeFor[T]().Size()) //nolint:gosec // G115: the size of a small struct.
}

// blocks hands out values and slices of T from blocks that never move, so
// that the many small parts of a set are few allocations.
type blocks[T any] struct {
	ledger *ledger
	// kept says that the set keeps the blocks.
	kept bool
	all  [][]T
	n    int
}

// The sizes of the first and of the largest blocks, in values.
const (
	firstBlock = 8
	lastBlock  = 1024
)

// take returns an empty slice with room for n values.
func (b *blocks[T]) take(n int) ([]T, error) {
	if n == 0 {
		return nil, nil
	}
	last := len(b.all) - 1
	if last < 0 || cap(b.all[last])-len(b.all[last]) < n {
		size := firstBlock
		if last >= 0 {
			size = min(2*cap(b.all[last]), lastBlock)
		}
		size = max(size, n)
		// The list of blocks grows by one entry, amortized.
		const entry = 128
		if err := b.ledger.charge(int64(size)*sizeOf[T]()+entry, b.kept); err != nil {
			return nil, err
		}
		b.all = append(b.all, make([]T, 0, size))
		last++
	}
	at := len(b.all[last])
	b.all[last] = b.all[last][:at+n]
	b.n += n
	return b.all[last][at : at : at+n], nil
}

// add returns the place of v, which stays where it is.
func (b *blocks[T]) add(v T) (*T, error) {
	s, err := b.take(1)
	if err != nil {
		return nil, err
	}
	s = append(s, v)
	return &s[0], nil
}

// values yields the values in the order they were added.
func (b *blocks[T]) values() iter.Seq[*T] {
	return func(yield func(*T) bool) {
		for _, block := range b.all {
			for i := range block {
				if !yield(&block[i]) {
					return
				}
			}
		}
	}
}

// text holds the names of a set in a few long strings instead of in one
// allocation each.
type text struct {
	ledger *ledger
	b      *strings.Builder
	size   int
}

// The sizes of the first and of the largest strings.
const (
	firstText = 256
	lastText  = 64 << 10
)

// copy returns b as a string of the set.
func (t *text) copy(ctx context.Context, b []byte) (string, error) {
	return t.full(ctx, "", "", b, "")
}

// full returns the full name of name in the scope prefix, between open and
// end. The name alone is a part of the result, not another copy.
func (t *text) full(ctx context.Context, open, prefix string, name []byte, end string) (string, error) {
	n := len(open) + len(prefix) + len(name) + len(end)
	if prefix != "" {
		n++
	}
	if n == 0 {
		return "", nil
	}
	if err := t.ledger.spend(ctx, n); err != nil {
		return "", err
	}
	if t.b == nil || t.b.Cap()-t.b.Len() < n {
		t.size = max(min(2*t.size, lastText), firstText, n)
		if err := t.ledger.charge(int64(t.size), true); err != nil {
			return "", err
		}
		t.b = new(strings.Builder)
		t.b.Grow(t.size)
	}
	at := t.b.Len()
	t.b.WriteString(open)
	t.b.WriteString(prefix)
	if prefix != "" {
		t.b.WriteByte('.')
	}
	t.b.Write(name)
	t.b.WriteString(end)
	return t.b.String()[at:], nil
}

// table makes a map with room for n entries of a string and a V.
func table[V any](l *ledger, n int, kept bool) (map[string]V, error) {
	// A map has at most 16/7 slots for an entry it was made for, in groups of
	// eight slots that share eight bytes, and a small header for every table
	// of 1024 slots.
	slot := sizeOf[struct {
		key   string
		value V
	}]() + 1
	if err := l.charge(512+int64(n)*(slot*16/7+1), kept); err != nil {
		return nil, err
	}
	return make(map[string]V, n), nil
}
