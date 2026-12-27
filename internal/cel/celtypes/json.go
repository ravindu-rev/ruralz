// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package celtypes

import (
	"encoding/base64"
	"encoding/json"
	"fmt"
	"math"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"cel.dev/cel-go/common/types"
	"cel.dev/cel-go/common/types/ref"
	"cel.dev/cel-go/common/types/traits"
)

// maxDepth bounds the nesting that a writer and Native walk (the jsonval
// decoder's own ceiling); CEL results and decoded bodies stay far below it.
const maxDepth = 10_000

// errDepth is the error of a value nested deeper than maxDepth.
func errDepth() error { return fmt.Errorf("%w: nested deeper than %d", ErrNotJSON, maxDepth) }

// mapEntry is one map key and its JSON member name.
type mapEntry struct {
	name string
	key  ref.Val
}

// entryBytes is the size of a mapEntry.
const entryBytes = 32

// sortedEntries returns the keys of m with their member names in ascending
// byte order; two keys with one name wrap ErrNotJSON.
func sortedEntries(m traits.Mapper) ([]mapEntry, error) {
	entries := make([]mapEntry, 0, lengthOf(m))
	it := m.Iterator()
	for it.HasNext() == types.True {
		k := it.Next()
		name, err := keyName(k)
		if err != nil {
			return nil, err
		}
		entries = append(entries, mapEntry{name, k})
	}
	slices.SortFunc(entries, func(a, b mapEntry) int { return strings.Compare(a.name, b.name) })
	for i := 1; i < len(entries); i++ {
		if entries[i].name == entries[i-1].name {
			return nil, fmt.Errorf("%w: two map keys write the same member name", ErrNotJSON)
		}
	}
	return entries, nil
}

// lengthOf returns how many entries a CEL map or list has.
func lengthOf(x traits.Sizer) int {
	n, _ := x.Size().(types.Int)
	return int(n)
}

// keyName is the JSON member name of a map key: a string as it is, an int,
// uint or bool in its CEL text form (the proto3 JSON map key rule).
func keyName(k ref.Val) (string, error) {
	switch x := k.(type) {
	case types.String:
		return string(x), nil
	case types.Int:
		return strconv.FormatInt(int64(x), 10), nil
	case types.Uint:
		return strconv.FormatUint(uint64(x), 10), nil
	case types.Bool:
		return strconv.FormatBool(bool(x)), nil
	case *types.Err:
		return "", x
	}
	return "", fmt.Errorf("%w: map key of type %s", ErrNotJSON, k.Type().TypeName())
}

// appendDouble appends f as a JSON number in the form encoding/json writes:
// shortest round-trip digits, exponent notation below 1e-6 and from 1e21.
// NaN and infinities wrap ErrNotJSON.
func appendDouble(dst []byte, f float64) ([]byte, error) {
	if math.IsNaN(f) || math.IsInf(f, 0) {
		return dst, fmt.Errorf("%w: %v is not a JSON number", ErrNotJSON, f)
	}
	format := byte('f')
	if abs := math.Abs(f); abs != 0 && (abs < 1e-6 || abs >= 1e21) {
		format = 'e'
	}
	dst = strconv.AppendFloat(dst, f, format, -1, 64)
	if format == 'e' {
		// Shorten e-09 to e-9, as encoding/json does.
		if n := len(dst); n >= 4 && dst[n-4] == 'e' && dst[n-3] == '-' && dst[n-2] == '0' {
			dst[n-2] = dst[n-1]
			dst = dst[:n-1]
		}
	}
	return dst, nil
}

// appendTimestamp appends t in RFC 3339 form, UTC ("Z"), with the shortest
// fraction: what CEL's string(timestamp) gives for a UTC time.
func appendTimestamp(dst []byte, t time.Time) []byte {
	return t.UTC().AppendFormat(dst, time.RFC3339Nano)
}

// appendDuration appends d in proto3 JSON form: seconds with the shortest
// exact fraction and the suffix "s" ("1.5s", "-0.000000001s").
func appendDuration(dst []byte, d time.Duration) []byte {
	// Truncating division keeps both parts within int64, even for
	// math.MinInt64, so negating them cannot overflow.
	secs, frac := int64(d)/1e9, int64(d)%1e9
	if d < 0 {
		dst = append(dst, '-')
		secs, frac = -secs, -frac
	}
	dst = strconv.AppendInt(dst, secs, 10)
	if frac != 0 {
		var digits [9]byte
		for i := 8; i >= 0; i-- {
			digits[i] = byte('0' + frac%10)
			frac /= 10
		}
		n := 9
		for digits[n-1] == '0' {
			n--
		}
		dst = append(dst, '.')
		dst = append(dst, digits[:n]...)
	}
	return append(dst, 's')
}

// toNative returns a new JSON tree equal to the JSON text that a writer writes
// for v.
func toNative(v ref.Val, depth int) (any, error) {
	if depth > maxDepth {
		return nil, errDepth()
	}
	switch x := v.(type) {
	case types.Null:
		return nil, nil
	case types.Bool:
		return bool(x), nil
	case types.Int:
		return json.Number(strconv.FormatInt(int64(x), 10)), nil
	case types.Uint:
		return json.Number(strconv.FormatUint(uint64(x), 10)), nil
	case types.Double:
		b, err := appendDouble(nil, float64(x))
		if err != nil {
			return nil, err
		}
		return json.Number(b), nil
	case types.String:
		if !utf8.ValidString(string(x)) {
			return nil, fmt.Errorf("%w: invalid UTF-8 in a string", ErrNotJSON)
		}
		return string(x), nil
	case types.Bytes:
		return base64.StdEncoding.EncodeToString(x), nil
	case types.Timestamp:
		return string(appendTimestamp(nil, x.Time)), nil
	case types.Duration:
		return string(appendDuration(nil, x.Duration)), nil
	case mapView[*jsonObject]:
		if x.s.tree() == nil {
			return map[string]any{}, nil
		}
		return cloneNative(x.s.m, depth)
	case listView[*jsonArray]:
		return cloneNative(x.s.l, depth)
	case traits.Mapper:
		return mapToTree(x, depth)
	case traits.Lister:
		out := make([]any, lengthOf(x))
		for i := range out {
			e, err := toNative(x.Get(types.Int(i)), depth+1)
			if err != nil {
				return nil, err
			}
			out[i] = e
		}
		return out, nil
	case *types.Err:
		return nil, x
	case nil:
		return nil, fmt.Errorf("%w: missing value", ErrNotJSON)
	}
	return nil, fmt.Errorf("%w: %s", ErrNotJSON, v.Type().TypeName())
}

// mapToTree returns a CEL map as map[string]any.
func mapToTree(m traits.Mapper, depth int) (any, error) {
	entries, err := sortedEntries(m)
	if err != nil {
		return nil, err
	}
	out := make(map[string]any, len(entries))
	for _, e := range entries {
		v, err := toNative(m.Get(e.key), depth+1)
		if err != nil {
			return nil, err
		}
		out[e.name] = v
	}
	return out, nil
}

// cloneNative deep-copies a JSON tree value, checking it as a writer does.
func cloneNative(n any, depth int) (any, error) {
	if depth > maxDepth {
		return nil, errDepth()
	}
	switch x := n.(type) {
	case nil, bool:
		return x, nil
	case string:
		if !utf8.ValidString(x) {
			return nil, fmt.Errorf("%w: invalid UTF-8 in a string", ErrNotJSON)
		}
		return x, nil
	case json.Number:
		if !validNumber(string(x)) {
			return nil, fmt.Errorf("%w: malformed JSON number", ErrUnsupported)
		}
		return x, nil
	case map[string]any:
		if x == nil {
			return nil, nil
		}
		out := make(map[string]any, len(x))
		for k, e := range x {
			if !utf8.ValidString(k) {
				return nil, fmt.Errorf("%w: invalid UTF-8 in a member name", ErrNotJSON)
			}
			c, err := cloneNative(e, depth+1)
			if err != nil {
				return nil, err
			}
			out[k] = c
		}
		return out, nil
	case []any:
		if x == nil {
			return nil, nil
		}
		out := make([]any, len(x))
		for i, e := range x {
			c, err := cloneNative(e, depth+1)
			if err != nil {
				return nil, err
			}
			out[i] = c
		}
		return out, nil
	}
	return nil, fmt.Errorf("%w: %T in a JSON tree", ErrUnsupported, n)
}
