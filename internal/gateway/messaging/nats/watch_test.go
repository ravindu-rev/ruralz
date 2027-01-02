// Copyright 2027 Revington
// SPDX-License-Identifier: Apache-2.0

package nats

import (
	"errors"
	"fmt"
	"math"
	"runtime"
	"slices"
	"strings"
	"testing"
	"testing/synctest"

	"github.com/nats-io/nats.go"
)

// watched feeds s to a watch in pieces of n bytes and returns what it told.
func watched(s string, n, largest int) (told []string, err error) {
	w := &watch{
		largest: largest,
		info:    func(text []byte) error { told = append(told, "info "+string(text)); return nil },
		complain: func(text string) error {
			told = append(told, "error "+text)
			if text == "end" {
				return errors.New("ended")
			}
			return nil
		},
		pong: func() { told = append(told, "pong") },
	}
	for p := range slices.Chunk([]byte(s), n) {
		if err := w.see(p); err != nil {
			return told, err
		}
	}
	return told, nil
}

func TestWatch(t *testing.T) {
	for _, tc := range []struct {
		name, says string
		told       []string
		ok         bool
	}{
		{"what a server says all the time", "PING\r\n+OK\r\nping\r\n", nil, true},
		{"the answers to two pings", "PONG\r\nPING\r\npong\r\n", []string{"pong", "pong"}, true},
		{"an INFO", "INFO {\"a\":1}\r\n", []string{`info {"a":1}`}, true},
		{"an error that goes on", "-ERR 'Permissions Violation'\r\n", []string{"error Permissions Violation"}, true},
		{"an error without quotes", "-ERR end\r\nINFO {}\r\n", []string{"error end"}, false},
		{"a message that looks like an error", "MSG a 1 12\r\n-ERR 'end'\r\n\r\n-ERR 'x'\r\n", []string{"error x"}, true},
		{"a message with headers", "HMSG a 1 b 12 14\r\nNATS/1.0\r\n\r\nhi\r\nPING\r\n", nil, true},
		{"an empty message", "MSG a 1 0\r\n\r\nINFO {}\r\n", []string{"info {}"}, true},
		{"the largest message", "MSG a 1 100\r\n" + strings.Repeat("x", 100) + "\r\nINFO {}\r\n", []string{"info {}"}, true},
		{"a larger message", "MSG a 1 101\r\n", nil, false},
		{"a message of more than an int", "MSG a 1 99999999999999999999\r\n", nil, false},
		{"a message of a negative size", "MSG a 1 -3\r\n", nil, false},
		{"a message without a size", "MSG\r\n", nil, false},
		{"headers of a negative size", "HMSG a 1 b -12 14\r\n", nil, false},
		{"headers without a size", "HMSG 14\r\n", nil, false},
		{"headers of more than an int", "HMSG a 1 b 99999999999999999999 14\r\n", nil, false},
		{"another verb", "OOPS\r\n", nil, false},
		{"an empty line", "\r\n", nil, false},
		{"the longest line", "INFO " + strings.Repeat("x", longestLine-len("INFO \r\n")) + "\r\n", []string{"info " + strings.Repeat("x", longestLine-len("INFO \r\n"))}, true},
		{"a longer line", "INFO " + strings.Repeat("x", longestLine-len("INFO \r\n")+1) + "\r\n", nil, false},
		{"a longer line that never ends", strings.Repeat("x", longestLine+1), nil, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				for _, n := range []int{1, 7, 1 << 20} {
					told, err := watched(tc.says, n, 100)
					if (err == nil) != tc.ok || !slices.Equal(told, tc.told) {
						t.Errorf("in pieces of %d: told %.200q, %v", n, told, err)
					}
				}
			})
		})
	}
}

// The library makes much more of the headers of a message than they have bytes, so a watch
// ends the connection for too many of them, however large a message may be.
func TestWatchBoundsTheHeaders(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		for _, tc := range []struct {
			name, line string
			ok         bool
		}{
			{"the largest headers", "HMSG a 1 131072 1000000", true},
			{"the largest headers, with a reply", "HMSG a 1 b 131072 131072", true},
			{"larger ones", "HMSG a 1 131073 1000000", false},
			{"larger ones, with a reply", "HMSG a 1 b 131073 131073", false},
			{"a reply that looks like a size", "MSG a 1 131073 5", true},
		} {
			if _, err := watched(tc.line+"\r\n", 1<<20, largestMessage); (err == nil) != tc.ok {
				t.Errorf("%s: %v", tc.name, err)
			}
		}
	})
}

// The package comment says what the library makes at most of the headers of a message,
// before the client gets it. It is the most where the names are short and all different. No
// other test runs beside this one, which counts what the process makes room for.
func TestWhatTheLibraryMakesOfHeaders(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var letters []byte
		for b := byte('!'); b < 0xFF; b++ {
			if b != ':' {
				letters = append(letters, b)
			}
		}
		for _, tc := range []struct {
			name string
			size int
			most uint64
		}{
			{"as many as a stream takes", math.MaxUint16, 4 << 20},
			{"as many as the client takes", largestHeaders, 8 << 20},
		} {
			block := append(make([]byte, 0, tc.size), "NATS/1.0\r\n"...)
			names := 0
			for ; len(block) <= tc.size-len("ab:\n\r\n"); names++ {
				block = append(block, letters[names/len(letters)], letters[names%len(letters)], ':', '\n')
			}
			block = append(block, "\r\n"...)
			var before, after runtime.MemStats
			runtime.ReadMemStats(&before)
			h, err := nats.DecodeHeadersMsg(block)
			runtime.ReadMemStats(&after)
			if err != nil || len(h) != names {
				t.Fatalf("%s: the library reads %d of %d headers, and says %v", tc.name, len(h), names, err)
			}
			if n := after.TotalAlloc - before.TotalAlloc; n > tc.most {
				t.Errorf("%s: the library makes room for %d bytes, want %d at most", tc.name, n, tc.most)
			}
		}
	})
}

// Whatever a server sends, the watch sees the same in any pieces and never more
// than it may hold.
func FuzzWatch(f *testing.F) {
	for _, s := range []string{
		greeting + "\r\nPING\r\n", "MSG a 1 2\r\nhi\r\n", "HMSG a 1 b 12 14\r\nNATS/1.0\r\n\r\nhi\r\n",
		"-ERR 'Permissions Violation for Publish to \"a\"'\r\n", "MSG a 1 -1\r\n", "MSG a 1 200\r\n", "\n\r\n",
		"HMSG a 1 200 14\r\n", "HMSG a 1 131073 14\r\n",
	} {
		f.Add(s, uint8(1))
		f.Add(s, uint8(3))
	}
	f.Fuzz(func(t *testing.T, s string, n uint8) {
		told, err := watched(s, int(n)+1, 100)
		all, same := watched(s, len(s)+1, 100)
		if !slices.Equal(told, all) || fmt.Sprint(err) != fmt.Sprint(same) {
			t.Errorf("in pieces of %d: %q, %v; at once %q, %v", int(n)+1, told, err, all, same)
		}
	})
}
