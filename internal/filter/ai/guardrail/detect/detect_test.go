// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package detect

import (
	"errors"
	"fmt"
	"math/rand/v2"
	"reflect"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ravindu-rev/ruralz/internal/errcode"
	"github.com/ravindu-rev/ruralz/internal/filter/ai/guardrail/check"
	"github.com/ravindu-rev/ruralz/internal/jsonval"
	"github.com/ravindu-rev/ruralz/pkg/config/v1alpha1"
)

// TestCompileRefuses: Compile refuses what the offline check refuses, with
// the same error, and takes what it takes.
func TestCompileRefuses(t *testing.T) {
	kib := strings.Repeat("a", 1<<10)
	mib := strings.Repeat(kib+"|", 1<<10-1) + kib
	many := func(n int, detector string) []string { return slices.Repeat([]string{detector}, n) }
	moderation := v1alpha1.GuardrailDetector{Name: "mod", Moderation: &v1alpha1.GuardrailModeration{Provider: "openai", Model: "m"}}
	for _, tt := range []struct {
		name      string
		detectors []string
		refused   bool
	}{
		{"a pattern of 1 KiB", []string{"~" + kib}, false},
		{"a longer one", []string{"~" + kib + "a"}, true},
		{"a pattern RE2 has no syntax for", []string{"~(?=a)"}, true},
		{"a phrase of 1 KiB", []string{kib}, false},
		{"a longer phrase", []string{kib + "a"}, true},
		{"an empty phrase", []string{"a|"}, true},
		{"1 MiB of phrases", []string{mib}, false},
		{"a byte more", []string{mib, "a"}, true},
		{"1,000 detectors", many(1_000, "~a"), false},
		{"one more", many(1_001, "~a"), true},
		{"patterns of 32,768 instructions", many(32, "~a{1000}a{22}"), false},
		{"of more", many(32, "~a{1000}a{23}"), true},
	} {
		cfg := config(redact, tt.detectors...)
		s, err := Compile(cfg)
		if (err != nil) != tt.refused || (s == nil) != tt.refused || fmt.Sprint(err) != fmt.Sprint(check.Problem(cfg)) {
			t.Errorf("%s: Compile = %v, the check %v", tt.name, err, check.Problem(cfg))
		}
		if code, _ := errcode.CodeOf(err); tt.refused && code != check.CodeConfig {
			t.Errorf("%s: Compile = %v without the code %s", tt.name, err, check.CodeConfig)
		}
	}
	cfg := config(redact)
	cfg.Detectors = append(cfg.Detectors, moderation)
	if _, err := Compile(cfg); err == nil || err.Error() != check.Problem(cfg).Error() {
		t.Errorf("redact beside a moderation: Compile = %v", err)
	}
}

// TestModerations: a Set hands out the detectors that ask a provider and
// finds nothing for them itself.
func TestModerations(t *testing.T) {
	timeout := v1alpha1.Duration(time.Second)
	first := v1alpha1.GuardrailDetector{Name: "first", Moderation: &v1alpha1.GuardrailModeration{Provider: "openai", Model: "m", Timeout: &timeout}}
	second := v1alpha1.GuardrailDetector{Name: "second", Moderation: &v1alpha1.GuardrailModeration{Provider: "mistral", Model: "n"}}
	cfg := config(flag, "nightjar", "~[0-9]+")
	cfg.Detectors = slices.Insert(cfg.Detectors, 1, first)
	cfg.Detectors = append(cfg.Detectors, second)
	s, err := Compile(cfg)
	if err != nil {
		t.Fatal(err)
	}
	if got, want := s.Moderations(), []v1alpha1.GuardrailDetector{first, second}; !reflect.DeepEqual(got, want) {
		t.Errorf("Moderations() = %+v, want %+v", got, want)
	}
	if _, found := scanned(t, s, "nightjar 12"); !slices.Equal(found, []Finding{{"d0", 0, 0, 8}, {"d1", 0, 9, 11}}) {
		t.Errorf("Findings() = %+v", found)
	}

	s, err = Compile(&v1alpha1.AIGuardrailConfig{Detectors: []v1alpha1.GuardrailDetector{first}})
	if err != nil {
		t.Fatal(err)
	}
	if !s.Scan().Done() || s.Window() != 0 {
		t.Errorf("a moderation alone: Done() = %v, Window() = %d, want nothing to look for in a text", s.Scan().Done(), s.Window())
	}
	if out, _, err := streamed(t, s, maxWindow, "any ", "text"); out != "any text" || err != nil {
		t.Errorf("a moderation alone: a stream lets %q go on, %v", out, err)
	}
	if n := len(compiled(t, block, "a").Moderations()); n != 0 {
		t.Errorf("%d moderations without one in config", n)
	}
}

// TestActionDefault: without an action a finding ends the stream.
func TestActionDefault(t *testing.T) {
	cfg := config(block, "nightjar")
	cfg.Action = nil
	s, err := Compile(cfg)
	if err != nil {
		t.Fatal(err)
	}
	if out, _, err := streamed(t, s, maxWindow, "a nightjar"); out != "a " || !errors.Is(err, ErrBlocked) {
		t.Errorf("a stream lets %q go on, %v", out, err)
	}
}

// TestWindow: a Stream holds back as much as the longest match has, and no
// more than 4 KiB. TestStreamAnyCut and every other test of a stream check
// that it keeps to that.
func TestWindow(t *testing.T) {
	for _, tt := range []struct {
		name      string
		detectors []string
		want      int
	}{
		{"a phrase", []string{"nothing"}, 7},
		{"a phrase whose letters fold to longer ones", []string{"risk"}, 1 + 1 + 2 + 3},
		{"the longest phrase", []string{"abc|d", "abcde"}, 5},
		{"a literal", []string{"~risk"}, 4},
		{"a literal that folds", []string{"~(?i)risk"}, 1 + 1 + 2 + 3},
		{"a class", []string{`~[a-c]\d[é-ü][世-丗]`}, 1 + 1 + 2 + 3},
		{"a class of everything else", []string{"~[^a]"}, 4},
		{"any character", []string{"~.(?s:.)"}, 8},
		{"assertions", []string{`~^\ba\B$`}, 1},
		{"repetitions", []string{"~a{2,5}(?:bc){3}d?"}, 5 + 6 + 1},
		{"a capture and alternatives", []string{"~(a|bcd|ef)g"}, 4},
		{"nothing at all", []string{"~(?:)", "~(?:^)*", "~(?:$){3,}"}, 0},
		{"no end", []string{"~ab*"}, maxWindow},
		{"no end after a least number", []string{"~a{3,}"}, maxWindow},
		{"longer than the window", []string{"~.{1000}.{1000}"}, maxWindow},
		{"the longest of all", []string{card, "~[0-9]{3}-[0-9]{4}", "project nightjar"}, 32},
	} {
		for _, action := range []v1alpha1.GuardrailAction{block, redact} {
			if got := compiled(t, action, tt.detectors...).Window(); got != tt.want {
				t.Errorf("%s: %s: Window() = %d, want %d", action, tt.name, got, tt.want)
			}
		}
		if got := compiled(t, flag, tt.detectors...).Window(); got != 0 {
			t.Errorf("%s: %s: Window() = %d, want 0", flag, tt.name, got)
		}
	}
}

// TestSetMemory: a Set takes at most 32 MiB, at every limit of the offline
// check at once.
func TestSetMemory(t *testing.T) {
	r := rand.New(rand.NewPCG(5, 6)) //nolint:gosec // G404: reproducible test data.
	letters := func(n int) string {
		text := make([]rune, n)
		for i := range text {
			text[i] = 'a' + r.Int32N(26)
		}
		return string(text)
	}
	phrases := make([]string, check.MaxPhrasesBytes/8)
	for i := range phrases {
		phrases[i] = letters(8)
	}
	for name, pattern := range map[string]func(i int) string{
		"many patterns":     func(i int) string { return letters(4) + "[a-z]+" + strconv.Itoa(i) },
		"many states":       func(int) string { return ".{0,300}" + letters(4) + ".{0,300}" + letters(4) },
		"many instructions": func(int) string { return "(?:" + letters(20) + "|" + letters(20) + "){20}" },
		"many characters":   func(i int) string { return `\pL\p{Lu}\p{Greek}[^\pN]\pP` + strconv.Itoa(i) },
	} {
		detectors := []v1alpha1.GuardrailDetector{{Name: "phrases", DenyList: phrases}}
		for i := range check.MaxDetectors - 1 {
			detectors = append(detectors, v1alpha1.GuardrailDetector{Name: name, Pattern: pattern(i)})
		}
		cfg := config(redact)
		n := sort.Search(len(detectors), func(n int) bool {
			cfg.Detectors = detectors[1 : n+1]
			return check.Problem(cfg) != nil
		})
		cfg.Detectors = detectors[:n]
		s, err := Compile(cfg)
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		if size := footprint(reflect.ValueOf(s)); size > 32<<20 {
			t.Errorf("%s: a Set of %d detectors takes %d KiB", name, len(cfg.Detectors), size>>10)
		} else {
			t.Logf("%s: a Set of %d detectors takes %d KiB", name, len(cfg.Detectors), size>>10)
		}
	}
}

// TestCost: what a Scan, a Stream and a fork of one take stays within Cost,
// whatever the detectors are and the text does to them, and grows with the text
// by what says where the matches are alone.
func TestCost(t *testing.T) {
	many := make([]string, check.MaxDetectors)
	for i := range many {
		many[i] = "~" + strconv.Itoa(i) + "|[0-9]"
	}
	for _, tt := range []struct {
		name      string
		detectors []string
		tables    budget
		text      string
	}{
		{"typical ones", typical(100), tables(), prose(1 << 14)},
		{"typical ones without tables", typical(100), budget{}, prose(1 << 14)},
		{"as many as there may be", many, tables(), strings.Repeat("0123456789 ", 100)},
		{"phrases", []string{strings.Repeat("a", 1<<10), "a", "ab|b"}, tables(), strings.Repeat("a", 3<<10) + "b"},
		{"a thread for each instruction", []string{"~(?s).{0,1000}b.{0,1000}c", "~(?s)(?:.{0,30}a){20}.{300}d"}, tables(), strings.Repeat("a", 3<<10)},
		{"a match at every other character", []string{"~a"}, tables(), strings.Repeat("a ", 1<<18)},
		{"nothing", []string{Marker}, tables(), prose(1 << 10)},
	} {
		for _, action := range []v1alpha1.GuardrailAction{block, redact, flag} {
			s, err := compile(config(action, tt.detectors...), tt.tables)
			if err != nil {
				t.Fatal(err)
			}
			took := func(tr *tracker) int64 {
				own := *tr
				own.set, own.phrases = nil, nil
				m, _ := s.movers.Get().(*mover)
				return int64(footprint(reflect.ValueOf(&own)) + footprint(reflect.ValueOf(m)))
			}
			scan, stream := s.Scan(), s.reader()
			if err := scan.Text(t.Context(), []byte(tt.text)); err != nil {
				t.Fatal(err)
			}
			if got, most := took(scan.t), s.Cost(len(tt.text)); got > most {
				t.Errorf("%s: %s: a scan takes %d bytes, more than %d", action, tt.name, got, most)
			}
			longest := 0
			for piece := range slices.Chunk([]byte(tt.text), 700) {
				longest = max(longest, len(stream.held)+len(piece))
				if _, err := stream.write(t.Context(), nil, piece); err != nil {
					break
				}
				if got, most := took(stream.t), s.Cost(longest); got > most {
					t.Fatalf("%s: %s: a stream takes %d bytes, more than %d", action, tt.name, got, most)
				}
				fork := stream.Fork()
				if _, err := fork.Read(t.Context(), append(slices.Clone(stream.held), piece...), false); err != nil {
					break
				}
				if got, most := took(fork.t), s.Cost(longest); got > most {
					t.Fatalf("%s: %s: a fork of a stream takes %d bytes, more than %d", action, tt.name, got, most)
				}
			}
			// A quarter of the text, in two lists of whole pages.
			if grows := s.Cost(1<<20) - s.Cost(0); action == redact && grows > 1<<18+2*8<<10 || action != redact && grows != 0 {
				t.Errorf("%s: %s: 1 MiB of text takes %d bytes", action, tt.name, grows)
			}
		}
	}
	if n := compiled(t, redact, typical(10)...).Cost(0); n > 32<<10 {
		t.Errorf("ten typical detectors take %d bytes", n)
	}
}

// TestCoverCost: while the list of the matched bytes gets longer, what it has and what it
// moves to are within coverCost, for a text that is there at once and for one that
// arrives byte by byte, and it moves once for every 1 KiB of that at most. The bits stay
// what they were.
func TestCoverCost(t *testing.T) {
	size := func(c *cover) int64 { return jsonval.AllocSize(8*int64(cap(c.bits)), false) }
	for _, n := range []int{1, 63, 64, 65, 700, 1 << 10, 5000, 1 << 16, 1<<20 + 1} {
		var c cover
		c.holds(n)
		c.add(n-1, n)
		if got, most := size(&c), coverCost(n)/2; got > most {
			t.Errorf("the bits of a text of %d bytes take %d, more than %d", n, got, most)
		}
		had := cap(c.bits)
		for at := range min(n, 1<<16) {
			c.add(at, at+1)
		}
		if cap(c.bits) != had {
			t.Errorf("the bits of a text of %d bytes move from a list of %d words to one of %d", n, had, cap(c.bits))
		}
	}
	const text = 20_000
	for _, from := range []int{0, 1, 63} {
		// The first bytes have gone on.
		c, moves := cover{floor: from}, 0
		for at := from; at < text; at++ {
			c.holds(at + 1 - from)
			had := size(&c)
			if at%3 > 0 {
				c.add(at, at+1)
			}
			if got := size(&c); got != had {
				moves++
				if most := coverCost(at + 1 - from); had+got > most {
					t.Fatalf("the bits of %d bytes move from a list of %d bytes to one of %d, more than %d together", at+1-from, had, got, most)
				}
			}
		}
		if moves > text>>10+1 {
			t.Errorf("the bits of %d bytes move %d times", text, moves)
		}
		at := from
		for r := range c.ranges(from, text) {
			for ; at-from < r.From; at++ {
				if at%3 > 0 {
					t.Fatalf("byte %d has no bit", at)
				}
			}
			for ; at-from < r.To; at++ {
				if at%3 == 0 {
					t.Fatalf("byte %d has a bit", at)
				}
			}
		}
		if at < text-2 {
			t.Errorf("the last bit is that of byte %d of %d", at, text)
		}
	}
}

// footprint returns about how many bytes what v refers to takes, for the
// types that a Set is made of.
func footprint(v reflect.Value) int {
	n := 0
	switch v.Kind() {
	case reflect.Pointer:
		if !v.IsNil() {
			n = int(v.Type().Elem().Size()) + footprint(v.Elem())
		}
	case reflect.String:
		n = v.Len()
	case reflect.Slice:
		n = v.Cap() * int(v.Type().Elem().Size())
		fallthrough
	case reflect.Array:
		if k := v.Type().Elem().Kind(); k < reflect.Bool || k > reflect.Complex128 {
			for i := range v.Len() {
				n += footprint(v.Index(i))
			}
		}
	case reflect.Map:
		// A map is at least 7/16 full once it has grown.
		n = v.Len() * int(v.Type().Key().Size()+v.Type().Elem().Size()+1) * 16 / 7
		for i := v.MapRange(); i.Next(); {
			n += footprint(i.Key()) + footprint(i.Value())
		}
	case reflect.Struct:
		for i := range v.NumField() {
			n += footprint(v.Field(i))
		}
	default:
	}
	return n
}

// TestSetServesManyAtOnce: requests share a Set, also where their work is
// outside its tables.
func TestSetServesManyAtOnce(t *testing.T) {
	cfg := config(redact, typical(12)...)
	s, err := compile(cfg, budget{all: 1 << 12, each: 1 << 10, visits: 1 << 12})
	if err != nil {
		t.Fatal(err)
	}
	var wg sync.WaitGroup
	for seed := range uint64(8) {
		wg.Go(func() {
			r := rand.New(rand.NewPCG(seed, 4)) //nolint:gosec // G404: reproducible test data.
			for range 20 {
				text := prose(200) + pick(r, "4111 1111 1111 1111", "jo@example.com", "Project Nightjar") + prose(100)
				want := redacted(text, matches(cfg, text))
				if got, _ := scanned(t, s, text); got != want {
					t.Errorf("Text(%q) = %q, want %q", text, got, want)
				}
				if got, _, err := streamed(t, s, maxWindow, cuts(r, text, 40)...); got != want || err != nil {
					t.Errorf("a stream of %q leaves %q, %v, want %q", text, got, err, want)
				}
			}
		})
	}
	wg.Wait()
}

// TestNothingFoundLeaves: neither a finding nor an error holds what was
// found, nor the phrase that found it.
func TestNothingFoundLeaves(t *testing.T) {
	const secret = "nightjar"
	s := compiled(t, block, secret, "~night[a-z]+")
	_, found, err := streamed(t, s, maxWindow, "the "+secret+" project")
	if len(found) != 1 || err == nil {
		t.Fatalf("found %+v, %v", found, err)
	}
	_, all := scanned(t, s, "the "+secret+" project")
	_, long := Compile(config(redact, strings.Repeat(secret, check.MaxPhraseBytes)))
	_, invalid := Compile(config(redact, secret, "~("))
	for _, text := range []string{fmt.Sprintf("%#v %#v", found, all), err.Error(), fmt.Sprintf("%#v", err), long.Error(), invalid.Error()} {
		if strings.Contains(text, secret) || strings.Contains(text, "night") {
			t.Errorf("%q holds what was found", text)
		}
	}
}

// TestSearchAllocatesNothing: text without a match, piece by piece or whole,
// takes no memory of its own, also where a move is outside the tables.
func TestSearchAllocatesNothing(t *testing.T) {
	if raceEnabled {
		t.Skip("a sync.Pool drops movers at random under the race detector")
	}
	text := []byte(strings.Repeat("Order 48213 of naïve 2026-12 customers (at 10.0) is confident. ", 200))
	for _, b := range []budget{tables(), {}} {
		for _, action := range []v1alpha1.GuardrailAction{block, redact, flag} {
			s, err := compile(config(action, typical(20)...), b)
			if err != nil {
				t.Fatal(err)
			}
			scan := s.Scan()
			whole := func() {
				if err := scan.Text(t.Context(), text); err != nil {
					t.Fatalf("%s: %v", action, err)
				}
				for r := range scan.Ranges() {
					t.Fatalf("%s: a range %+v", action, r)
				}
			}
			whole()
			if n := testing.AllocsPerRun(10, whole); n != 0 {
				t.Errorf("%s with tables of up to %d bytes: Text allocates %v times", action, b.all, n)
			}

			stream, dst, at := s.reader(), make([]byte, 0, 1<<14), 0
			piece := func() {
				var err error
				if dst, err = stream.write(t.Context(), dst[:0], text[at:at+7]); err != nil {
					t.Fatalf("%s: %v", action, err)
				}
				at = (at + 7) % (len(text) - 7)
			}
			for range len(text) {
				piece()
			}
			if n := testing.AllocsPerRun(1_000, piece); n != 0 {
				t.Errorf("%s with tables of up to %d bytes: Read allocates %v times", action, b.all, n)
			}
			if len(scan.Findings())+len(stream.Findings()) != 0 {
				t.Errorf("%s: found %+v and %+v in a text without a match", action, scan.Findings(), stream.Findings())
			}
		}
	}
}
