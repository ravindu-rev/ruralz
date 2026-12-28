// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package jsonval

import (
	"strconv"
	"strings"
	"testing"
)

// shape is a kind of body whose memory, once decoded, stands in a ratio of its
// own to its bytes.
type shape struct {
	name string
	// text returns a body of the shape of about size bytes, and of more only
	// where the smallest one takes more.
	text func(size int) string
}

// order is a typical element of what an API answers, without a space between its
// values.
const order = `{"id":"ord_81723","customer":{"id":"cus_112","email":"a.person@example.com","vip":false},"lines":[{"sku":"SKU-1","quantity":2,"price":19.95}],"total":44.9,"note":"Leave the parcel with the neighbor on the second floor, please."}`

// shapes returns the shapes that the memory and the speed of decoding are
// measured with: the ones that take most for their bytes, and typical ones.
func shapes(tb testing.TB) []shape {
	tb.Helper()
	orders := strings.TrimSpace(string(readOrders(tb)))
	// list returns element after element, until they take size bytes.
	list := func(open, end string, element func(i int) string) func(int) string {
		return func(size int) string {
			var b strings.Builder
			b.WriteString(open)
			for i := 0; ; i++ {
				e := element(i)
				if i > 0 {
					if b.Len()+len(e)+len(end) >= size {
						break
					}
					b.WriteByte(',')
				}
				b.WriteString(e)
			}
			return b.String() + end
		}
	}
	return []shape{
		{"API document", func(int) string { return orders }},
		{"API documents", list("[", "]", func(int) string { return orders })},
		{"object of short names", list("{", "}", func(i int) string { return `"` + strconv.FormatInt(int64(i), 36) + `":1` })},
		{"one-member objects", list("[", "]", func(int) string { return `{"a":1}` })},
		{"one-digit numbers", list("[", "]", func(int) string { return "0" })},
		{"two-digit numbers", list("[", "]", func(i int) string { return strconv.Itoa(10 + i%90) })},
		{"empty objects", list("[", "]", func(int) string { return "{}" })},
		{"empty arrays", list("[", "]", func(int) string { return "[]" })},
		{"nested arrays", list("[", "]", func(int) string { return strings.Repeat("[", 60) + strings.Repeat("]", 60) })},
		{"nested objects", list("[", "]", func(int) string { return strings.Repeat(`{"":`, 60) + "0" + strings.Repeat("}", 60) })},
		{"long strings", list("[", "]", func(i int) string { return `"` + strings.Repeat("lorem ipsum ", 300+i%40) + `"` })},
		{"short strings", list("[", "]", func(i int) string { return `"` + strings.Repeat("x", 1+i%24) + `"` })},
		{"strings of another script", list("[", "]", func(i int) string { return `"` + strings.Repeat("世界, ", 1+i%40) + `"` })},
		{"escaped strings", list("[", "]", func(i int) string { return `"` + strings.Repeat(`\u00e9\n`, 1+i%40) + `"` })},
		{"escaped names", list("{", "}", func(i int) string { return `"\u0061` + strconv.Itoa(i) + `":"\t"` })},
		{"objects of ten members", list("[", "]", func(int) string {
			return `{"a":1,"b":2,"c":3,"d":4,"e":5,"f":6,"g":7,"h":8,"i":9,"j":0}`
		})},
	}
}
