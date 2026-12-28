// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package jsonval

import (
	"math"
	"reflect"
	"slices"
)

// The memory of decoded values, as the allocator of Go 1.27 on a 64-bit machine
// hands it out. It is what a decode reserves from its Budget, and it is more
// than the cost model counts (CostValue): the bytes of a string are rounded up
// to the size of their allocation, and a map holds whole groups of slots,
// however few of them it fills. A value takes, beside the slot of the array or
// object that holds it:
//
//   - null, true, false, and an empty string: nothing;
//   - a string or number: boxBytes for its header and StringSize for its bytes;
//   - an array: ArraySize;
//   - an object: ObjectSize or, as a map, MapSize, and StringSize for each of
//     its names.
//
// So one byte of a text takes 67 of them at most, for maps of one member whose
// name is empty, one in the other: 336 bytes where the cost model counts 80. As
// Objects they take 64, and no byte of any text takes more than 20.

const (
	// boxBytes is what a string or a number takes to stand in an interface: its
	// header.
	boxBytes = 16
	// listBytes is the same for an array: its slice header.
	listBytes = 24
	// slotBytes is an element in its array.
	slotBytes = 16
	// memberBytes is a Member in its Object.
	memberBytes = 32
	// objectBytes is an Object.
	objectBytes = 32
)

const (
	// smallBytes is the largest allocation that has a size class. One that is
	// larger takes whole pages.
	smallBytes, pageBytes = 32<<10 - headerBytes, 8 << 10
	// headerBytes is what the allocator puts before an allocation that holds
	// pointers and is of a size class past plainBytes.
	headerBytes, plainBytes = 8, 512
	// tinyBytes is the block in which the allocator places allocations that are
	// shorter and hold no pointers, one behind the other. A block that it leaves
	// holds tinyFill bytes of them at least, when none is of one byte.
	tinyBytes, tinyFill = 16, 8
)

// largeClasses returns the size classes past 2,304 bytes.
func largeClasses() [27]uint16 {
	return [27]uint16{
		2688, 3072, 3200, 3456, 4096, 4864, 5376, 6144, 6528, 6784, 6912, 8192, 9472, 9728, 10240, 10880, 12288, 13568,
		14336, 16384, 18432, 19072, 20480, 21760, 24576, 27264, 28672,
	}
}

// AllocSize returns what one allocation of n bytes takes of the heap: its size
// class, or whole pages past 32 KiB. pointers says whether it holds any; without
// them one of less than 16 bytes shares its block with others, and takes the
// whole of it at most.
func AllocSize(n int64, pointers bool) int64 {
	if n <= 0 {
		return 0
	}
	if n > smallBytes {
		if n > math.MaxInt64-pageBytes {
			return math.MaxInt64
		}
		return (n + pageBytes - 1) &^ (pageBytes - 1)
	}
	if pointers {
		if n <= 8 {
			return 8
		}
		if n > plainBytes {
			n += headerBytes
		}
	}
	// Up to 2,304 bytes the classes are a fixed step apart in each range.
	step := int64(16)
	switch {
	case n > 16 && n <= 24:
		return 24
	case n <= 256:
	case n <= 512:
		step = 32
	case n <= 768:
		step = 64
	case n <= 1536:
		step = 128
	case n <= 2304:
		step = 256
	default:
		classes := largeClasses()
		// n is at most 32 KiB, which a uint16 holds.
		if i, _ := slices.BinarySearch(classes[:], uint16(n)); i < len(classes) {
			return int64(classes[i])
		}
		return smallBytes + headerBytes
	}
	return (n + step - 1) &^ (step - 1)
}

// StringSize returns what the bytes of a string of n bytes take at most: one byte
// nothing, as Go has every such string already, and up to 15 bytes their share
// of the blocks that the allocator puts them in.
func StringSize(n int64) int64 {
	switch {
	case n <= 1:
		return 0
	case n <= tinyFill:
		return n * (tinyBytes / tinyFill)
	case n <= tinyBytes:
		return tinyBytes
	case n <= 256 && n > 24:
		// Most strings are short: this is what AllocSize says for them.
		return (n + 15) &^ 15
	}
	return AllocSize(n, false)
}

// ArraySize returns what an array of n elements takes that Decode built, without
// what the elements hold.
func ArraySize(n int64) int64 {
	if n <= 16 {
		return listBytes + n*slotBytes
	}
	return plus(listBytes, AllocSize(times(n, slotBytes), true))
}

// ObjectSize returns what an *Object of n members takes at most that Decode
// built, without their names and what their values hold.
func ObjectSize(n int64) int64 {
	size := plus(objectBytes, AllocSize(times(n, memberBytes), true))
	if n > indexedMembers {
		size = plus(size, tableSize(n, indexSlotBytes))
	}
	return size
}

// splitBytes returns what the index of an Object of more than mapTableFull members
// takes for a moment while it gets its names (MapSpare).
func splitBytes() int64 { return MapSpare(mapTableFull+1, indexSlotBytes) }

// MapSize returns what a map[string]any of n members takes at most, whether it was
// made for them or grew with them, without their names and what their values
// hold.
func MapSize(n int64) int64 {
	if 0 < n && n <= mapGroup {
		return smallMapBytes
	}
	return MapSizeOf(n, mapSlotBytes)
}

// MapSizeOf returns the same for any map of n entries of which each takes entry
// bytes, its key and its value together. For code that turns decoded values into
// those of another library.
func MapSizeOf(n, entry int64) int64 {
	switch {
	case n <= 0:
		return mapHeadBytes
	case n <= mapGroup:
		return mapHeadBytes + groupsSize(mapGroup, entry)
	}
	return tableSize(n, entry)
}

// MapSpare returns what a map of n entries, made for them, takes at most beside
// MapSizeOf while it gets them: one of its tables at a time is still there when the
// larger one, or the two, that take its place are.
func MapSpare(n, entry int64) int64 {
	if n <= mapTableFull {
		return 0
	}
	return groupsSize(mapTable, entry)
}

// MapGrowth is for a map that gets its entries one by one, each of entry bytes, its
// key and its value together. It returns for how many of them the map has room next
// that has room for so many and gets one more, none at first, and what it takes then
// at most, until it has as many. While its entries move into a larger table they stand
// in both: moved is what the smaller one takes, until the new entry is in. A map that
// needs more than one table adds to those that it has.
func MapGrowth(room int, entry int64) (more int, size, moved int64) {
	switch {
	case room == 0:
		return mapGroup, MapSizeOf(mapGroup, entry), 0
	case room == mapGroup:
		more = 2 * mapGroup * 7 / 8
	case room < mapTableFull:
		more = 2 * room
	default:
		more = room + room/8
		return more, MapSizeOf(int64(more), entry) + groupsSize(mapTable, entry), 0
	}
	return more, MapSizeOf(int64(more), entry), MapSizeOf(int64(room), entry)
}

// ListSize returns what the array of a list takes that has room for n elements of
// the type T, without what these refer to.
func ListSize[T any](n int) int64 { return AllocSize(times(int64(n), SizeOf[T]()), true) }

// SizeOf returns how many bytes a T has.
func SizeOf[T any]() int64 { return int64(reflect.TypeFor[T]().Size()) } //nolint:gosec // G115: the size of a type.

// A Go map holds its entries in groups of mapGroup slots, with a byte for each
// slot. One group serves a map of so many entries. A larger one has tables of a power
// of two of slots, up to mapTable, of which each takes mapTableFull entries at
// most, 7/8 of its slots. An entry goes to one of the tables by its hash, so that
// some get more than others: one that gets more than it takes is split in two.
const (
	mapGroup, mapTable, mapTableFull = 8, 1024, mapTable * 7 / 8
	// mapHeadBytes is a map without its tables, and tableHeadBytes a table
	// without its groups. The map refers to each table once or, when one was
	// split, twice.
	mapHeadBytes, tableHeadBytes, tableRefBytes = 48, 32, 8
	// smallMapBytes is a map[string]any of one group.
	smallMapBytes = mapHeadBytes + 288
	// mapSlotBytes is a slot of a map[string]any, a name and a value, and
	// indexSlotBytes one of the index of an Object, a name and a position.
	mapSlotBytes, indexSlotBytes = 32, 24
)

// tableSize returns what a map of n entries takes at most, more than mapGroup,
// whose slots are of slot bytes.
func tableSize(n, slot int64) int64 {
	if n > math.MaxInt64/mapTable {
		return math.MaxInt64
	}
	slots := n * 8 / 7
	tables := powerOfTwo((slots + mapTable - 1) / mapTable)
	if tables == 1 {
		return mapHeadBytes + tableRefBytes + tableHeadBytes + groupsSize(powerOfTwo(slots), slot)
	}
	return mapHeadBytes + 2*AllocSize(tables*tableRefBytes, true) + (tables+splits(n, tables))*(tableHeadBytes+groupsSize(mapTable, slot))
}

// groupsSize returns what so many slots of a table take, of slot bytes each.
func groupsSize(slots, slot int64) int64 {
	return AllocSize(slots/mapGroup*(mapGroup+mapGroup*slot), true)
}

// splits returns how many of the tables of a map get more of its n entries than
// they take, at most: the hash spreads them as a throw of dice does, so the
// count of a table strays from the mean as the normal distribution says. More
// are split once in 10^9 maps.
func splits(n, tables int64) int64 {
	const rare = 1e-9
	mean := float64(n) / float64(tables)
	// The share of the tables that lie so far above the mean, in tables.
	expected := math.Erfc((mapTableFull-mean)/math.Sqrt(2*mean)) / 2 * float64(tables)
	split := int64(expected + 6*math.Sqrt(expected) + 14)
	if expected <= 10 {
		split = 0
		for more := expected; more > rare && split < tables; split++ {
			more *= expected / float64(split+2)
		}
	}
	return min(split, tables, n/(mapTableFull+1))
}

// powerOfTwo returns the least power of two that is not below n, which is at
// least 1.
func powerOfTwo(n int64) int64 {
	p := int64(1)
	for p < n {
		p <<= 1
	}
	return p
}

// plus returns a+b for numbers from 0 on, or the largest number there is.
func plus(a, b int64) int64 {
	if a > math.MaxInt64-b {
		return math.MaxInt64
	}
	return a + b
}

// times returns n*size for numbers from 0 on, or the largest number there is.
func times(n, size int64) int64 {
	// Only a product of a large number takes a division to see whether it is too large.
	if n > math.MaxInt32 && n > math.MaxInt64/size {
		return math.MaxInt64
	}
	return max(n, 0) * size
}
