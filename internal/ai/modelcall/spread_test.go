// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package modelcall

import (
	"slices"
	"strings"
	"testing"
)

// TestSpread gives a run other content over the pieces that it has.
func TestSpread(t *testing.T) {
	const same = "\x00" // a piece that stays as it is
	for _, c := range []struct {
		name   string
		pieces []string
		after  string
		want   []string
	}{
		{"nothing changes", []string{"ab", "cd"}, "abcd", []string{same, same}},
		{"inside of one piece", []string{"ab", "cxd", "ef"}, "abc█def", []string{same, "c█d", same}},
		{"over the end of a piece", []string{"abx", "ycd"}, "ab█cd", []string{"ab", "█cd"}},
		{"a whole piece in the middle", []string{"a", "xyz", "b"}, "ab", []string{same, "", same}},
		{"over many pieces", []string{"a1", "23", "4b"}, "a----b", []string{"a-", "--", "-b"}},
		{"longer than before", []string{"a1", "23", "4b"}, "a--------b", []string{"a-", "--", "-----b"}},
		{"shorter than before", []string{"a1", "23", "4b"}, "a-b", []string{"a-", "", "b"}},
		{"put in between two pieces", []string{"ab", "cd"}, "ab-cd", []string{"ab-", same}},
		{"put in front", []string{"ab", "cd"}, "-abcd", []string{"-ab", same}},
		{"put behind", []string{"ab", "cd"}, "abcd-", []string{same, "cd-"}},
		{"taken out in front", []string{"ab", "cd"}, "bcd", []string{"b", same}},
		{"taken out at the end", []string{"ab", "cd"}, "abc", []string{same, "c"}},
		{"all of it", []string{"ab", "cd"}, "", []string{"", ""}},
		{"from nothing", []string{"", ""}, "ab", []string{"ab", same}},
		{"an empty piece in between", []string{"ab", "", "cd"}, "abXd", []string{same, same, "Xd"}},
		{"characters that share their first byte", []string{"é", "x"}, "èx", []string{"è", same}},
		{"characters that share their last byte", []string{"xé", "y"}, "x\u0129y", []string{"x\u0129", same}},
		{"no cut inside of a character", []string{"a1", "2b"}, "aééb", []string{"a", "ééb"}},
	} {
		t.Run(c.name, func(t *testing.T) {
			before := strings.Join(c.pieces, "")
			s := newSpread([]byte(before), []byte(c.after))
			var got []string
			whole := ""
			for _, p := range c.pieces {
				cut, changed := s.next(len(p))
				if !changed {
					got, whole = append(got, same), whole+p
					continue
				}
				with := string(cut.apply([]byte(p)))
				if len(with) != cut.size(len(p)) {
					t.Errorf("%q has %d bytes, and the cut says %d", with, len(with), cut.size(len(p)))
				}
				got, whole = append(got, with), whole+with
			}
			if whole != c.after {
				t.Errorf("the pieces make %q, want %q", whole, c.after)
			}
			if !slices.Equal(got, c.want) {
				t.Errorf("the pieces are %q, want %q", got, c.want)
			}
		})
	}
}

// FuzzSpread cuts a text anywhere: the new pieces make the new text, and a piece
// that nothing of the change is in stays.
func FuzzSpread(f *testing.F) {
	f.Add("the code is 1234", "the code is █", uint8(3))
	f.Add("aaaa", "aa", uint8(1))
	f.Add("é\u0129ü", "éü", uint8(2))
	f.Fuzz(func(t *testing.T, before, after string, step uint8) {
		before, after = strings.ToValidUTF8(before, "?"), strings.ToValidUTF8(after, "?")
		s := newSpread([]byte(before), []byte(after))
		whole := ""
		for rest := before; ; {
			n := min(int(step%16)+1, len(rest))
			for n < len(rest) && !starts([]byte(rest), n) {
				n++
			}
			if cut, changed := s.next(n); changed {
				whole += string(cut.apply([]byte(rest[:n])))
			} else {
				whole += rest[:n]
			}
			if rest = rest[n:]; rest == "" {
				break
			}
		}
		if whole != after {
			t.Errorf("%q cut every %d bytes became %q, want %q", before, step%16+1, whole, after)
		}
	})
}
