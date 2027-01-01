// Copyright 2027 Revington
// SPDX-License-Identifier: Apache-2.0

package logsink

import (
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/ravindu-rev/ruralz/internal/clock/clocktest"
	"github.com/ravindu-rev/ruralz/internal/goroutine"
	"github.com/ravindu-rev/ruralz/internal/goroutine/goroutinetest"
)

// TestWords checks what a line keeps of the words of another party: one line of at most
// 256 bytes, without characters that are not for reading and without half a character at
// its end.
func TestWords(t *testing.T) {
	for _, tc := range []struct{ name, text, want string }{
		{"plain", "no such topic", "no such topic"},
		{"lines and controls", "one\r\n\x1b[31mtwo\x00\tthree  four\n", "one [31mtwo three four"},
		{"direction and zero width", "a\u202eb\u200bc", "a b c"},
		{"nothing to read", "\n\r\n", ""},
		{"long", strings.Repeat("ab", 200), strings.Repeat("ab", 128)},
		{"long, with a character over the bound", strings.Repeat("a", 255) + "éb", strings.Repeat("a", 255)},
		{"long, with a space at the bound", strings.Repeat("a", 255) + " b", strings.Repeat("a", 255)},
		{"not UTF-8", "a\xffb", "a\ufffdb"},
	} {
		if got := Words(tc.text); got != tc.want {
			t.Errorf("%s: Words(%q) = %q, want %q", tc.name, tc.text, got, tc.want)
		}
	}
}

// TestRepeats checks the lines about things that come again and again: the first of a
// kind at once, those that follow within a minute in one line at its end, which the next
// minute follows, each kind by itself, and at the end what was only counted.
func TestRepeats(t *testing.T) {
	clk := clocktest.New(time.Date(2027, 1, 1, 0, 0, 0, 0, time.UTC))
	var lines []string
	r := NewRepeats(clk, func(kind, last string, n int) { lines = append(lines, fmt.Sprintf("%s %s %d", kind, last, n)) }, nil)
	logged := func(when string, want ...string) {
		t.Helper()
		if !slices.Equal(lines, want) {
			t.Errorf("%s: the lines are %q, want %q", when, lines, want)
		}
		lines = nil
	}
	r.Add("a", "first")
	logged("the first of a kind", "a first 1")
	r.Add("a", "second")
	r.Add("b", "other")
	r.Add("a", "third")
	logged("more of it, and the first of another kind", "b other 1")
	clk.Advance(RepeatsEvery - time.Nanosecond)
	logged("just before the minute is over")
	clk.Advance(time.Nanosecond)
	logged("after the minute", "a third 2")
	r.Add("a", "fourth")
	r.Add("b", "again")
	logged("in the next minute of the one, and after that of the other", "b again 1")
	clk.Advance(RepeatsEvery)
	logged("after another minute", "a fourth 1")
	clk.Advance(RepeatsEvery)
	logged("after a minute without anything")
	r.Add("a", "fifth")
	logged("the next one", "a fifth 1")
	r.Add("a", "sixth")
	r.Flush()
	logged("the end", "a sixth 1")
	if n := clk.Pending(); n != 0 {
		t.Errorf("%d timers are left", n)
	}
	r.Flush()
	logged("a second end")
}

// TestRepeatsFault checks that a panic of the line at the end of a minute, which nobody waits
// for, goes to the part that uses the Repeats. That part may end the Repeats then, and one
// that does not can go on with it.
func TestRepeatsFault(t *testing.T) {
	clk := clocktest.New(time.Date(2027, 1, 1, 0, 0, 0, 0, time.UTC))
	var lines []string
	var fault *goroutine.Fault
	var r *Repeats[string, string]
	r = NewRepeats(clk, func(kind, last string, n int) {
		if last == "bad" {
			goroutinetest.Panic()
		}
		lines = append(lines, fmt.Sprintf("%s %s %d", kind, last, n))
	}, func(f goroutine.Fault) {
		fault = &f
		r.Flush()
	})
	r.Add("a", "first")
	r.Add("a", "bad")
	r.Add("b", "other")
	r.Add("b", "counted")
	goroutinetest.Within(t, "the end of the minute", func() { clk.Advance(RepeatsEvery) })
	goroutinetest.Check(t, fault)
	r.Add("a", "second")
	r.Flush()
	slices.Sort(lines)
	if want := []string{"a first 1", "a second 1", "b counted 1", "b other 1"}; !slices.Equal(lines, want) {
		t.Errorf("the lines are %q, want %q", lines, want)
	}
	if n := clk.Pending(); n != 0 {
		t.Errorf("%d timers are left", n)
	}
}
