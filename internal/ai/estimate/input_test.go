// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package estimate

import (
	"encoding/json"
	"errors"
	"math"
	"strings"
	"sync"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/ravindu-rev/ruralz/internal/clock"
	"github.com/ravindu-rev/ruralz/internal/clock/clocktest"
	"github.com/ravindu-rev/ruralz/internal/errcode"
	"github.com/ravindu-rev/ruralz/internal/jsonval"
)

// epoch is when every test starts.
func epoch() time.Time { return time.Date(2026, 12, 26, 9, 0, 0, 0, time.UTC) }

// newEstimator returns an Estimator on the shared vocabulary.
func newEstimator(c clock.Clock) *Estimator {
	return &Estimator{clock: c, vocabulary: testVocabulary(), classes: testClasses()}
}

// feed gives a part to an Input.
type feed func(*Input) error

func text(s string) feed     { return func(in *Input) error { return in.Text([]byte(s)) } }
func jsonText(s string) feed { return func(in *Input) error { return in.JSONText([]byte(s)) } }
func media() feed            { return (*Input).Media }
func reference() feed        { return (*Input).Reference }
func tokenIDs(n int64) feed  { return func(in *Input) error { return in.TokenIDs(n) } }
func unread(n int64) feed    { return func(in *Input) error { return in.Unread(n) } }

// the returns n tokens of 4 bytes each, " the".
func the(n int) string { return strings.Repeat(" the", n) }

// TestInput: hand-computed estimates by every rule of
// docs/architecture/06-ai-llm-gateway.md "Authoritative usage and
// estimates".
func TestInput(t *testing.T) {
	const sonnet Ratio = 1_150_000_000 // 1.15
	for _, tt := range []struct {
		name    string
		options InputOptions
		parts   []feed
		want    int64
	}{
		{"a request without input", InputOptions{}, nil, 0},
		{"the o200k_base count of a text", InputOptions{}, []feed{text("Hello, world!")}, 4},
		{"times the ratio", InputOptions{Ratio: sonnet}, []feed{text(the(100))}, 115},
		{"rounded up", InputOptions{Ratio: sonnet}, []feed{text(the(101))}, 117},                                          // 116.15
		{"once for all parts together", InputOptions{Ratio: sonnet}, []feed{text(the(1)), text(the(1)), text(the(1))}, 4}, // 3.45
		{"at a ratio below one", InputOptions{Ratio: One / 2}, []feed{text(the(3))}, 2},                                   // 1.5
		{"parts are counted apart", InputOptions{}, []feed{text("Hel"), text("lo")}, 2},
		{"an empty part counts nothing", InputOptions{}, []feed{text(""), jsonText("")}, 0},
		{"the escapes of a JSON string count as what they stand for", InputOptions{}, []feed{jsonText(`Hello\u002c\u0020world\u0021`)}, 4},
		{"a piece of 1 KiB is encoded", InputOptions{}, []feed{text(strings.Repeat("a", 1_024))}, 128},
		{"a longer one counts as bytes divided by 3", InputOptions{}, []feed{text(strings.Repeat("a", 1_025))}, 342}, // 341.67
		{"among other text", InputOptions{}, []feed{text(the(10) + " " + strings.Repeat("a", 2_999) + the(10))}, 1_020},
		{"and is scaled too", InputOptions{Ratio: sonnet}, []feed{text(strings.Repeat("a", 3_000))}, 1_150},
		{"thirds add up before they are rounded", InputOptions{}, []feed{text(strings.Repeat("a", 1_027)), text(strings.Repeat("b", 1_027))}, 685}, // 684.67
		{"text up to 256 KiB is encoded", InputOptions{}, []feed{text(the(65_536))}, 65_536},
		{"text after that counts as bytes divided by 3", InputOptions{}, []feed{text(the(65_536 + 750))}, 66_536},                                                // + 3,000 / 3
		{"over all parts together", InputOptions{}, []feed{text(the(40_000)), jsonText(the(25_536)), text(the(750)), jsonText(the(750))}, 67_536},                // + 2 × 3,000 / 3
		{"the length of an escape is that of its text", InputOptions{}, []feed{text(the(65_536)), jsonText(strings.Repeat(`\u65e5\n\"!`, 500))}, 68_536 - 2_000}, // + 500 × 6 / 3
		{"bytes in no part count divided by 3, and are scaled too", InputOptions{Ratio: sonnet}, []feed{unread(1_000), unread(2_000)}, 1_150},
		{"and leave all text encoded", InputOptions{}, []feed{unread(300_000), text(the(65_536))}, 165_536},
		{"an inline media part counts 1,500 tokens, at any ratio", InputOptions{Ratio: sonnet}, []feed{text(the(100)), media(), media()}, 3_115},
		{"a part by reference counts limits.maxInputTokens", InputOptions{MaxTokens: 200_000}, []feed{text(the(100)), reference(), media()}, 200_000},
		{"in any order", InputOptions{MaxTokens: 200_000, Budgeted: true}, []feed{reference(), text(the(100))}, 200_000},
		{"and nothing without that limit where nothing is budgeted", InputOptions{}, []feed{text(the(100)), reference()}, 100},
		{"an estimate may reach limits.maxInputTokens", InputOptions{Ratio: sonnet, MaxTokens: 1_615}, []feed{text(the(100)), media()}, 1_615},
	} {
		t.Run(tt.name, func(t *testing.T) {
			in := newEstimator(clocktest.New(epoch())).Input(tt.options)
			for _, part := range tt.parts {
				if err := part(in); err != nil {
					t.Fatal(err)
				}
			}
			if got := in.Tokens(); got != tt.want {
				t.Errorf("Tokens() = %d, want %d", got, tt.want)
			}
		})
	}
}

// TestInputRefuses: an estimate over limits.maxInputTokens refuses the
// request, whichever part takes it there, and a part by reference does
// where a Token Budget has no bound to reserve for it.
func TestInputRefuses(t *testing.T) {
	const limit = 1_600
	limited := InputOptions{Ratio: One, MaxTokens: limit}
	for _, tt := range []struct {
		name    string
		options InputOptions
		parts   []feed
		want    *Error
		code    string
	}{
		{"text", limited, []feed{text(the(limit + 1))}, ErrInput, "RZ-AI-003"},
		{"text in JSON", limited, []feed{jsonText(the(limit + 1))}, ErrInput, "RZ-AI-003"},
		{"text after media", limited, []feed{media(), text(the(101))}, ErrInput, "RZ-AI-003"},
		{"media after text", limited, []feed{text(the(101)), media()}, ErrInput, "RZ-AI-003"},
		{"media alone", limited, []feed{media(), media()}, ErrInput, "RZ-AI-003"},
		{"a scaled count", InputOptions{Ratio: 1_150_000_000, MaxTokens: 114}, []feed{text(the(100))}, ErrInput, "RZ-AI-003"},
		{"bytes that are not encoded", limited, []feed{text(strings.Repeat("a", 3*limit+1))}, ErrInput, "RZ-AI-003"},
		{"bytes in no part", limited, []feed{unread(3 * limit), unread(1)}, ErrInput, "RZ-AI-003"},
		{"text beside a part by reference", limited, []feed{reference(), text(the(limit + 1))}, ErrInput, "RZ-AI-003"},
		{"a part by reference without a limit", InputOptions{Ratio: One, Budgeted: true}, []feed{text("a"), reference()}, ErrReference, "RZ-AI-002"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			in := newEstimator(clocktest.New(epoch())).Input(tt.options)
			for i, part := range tt.parts {
				err := part(in)
				if last := i == len(tt.parts)-1; last != errors.Is(err, tt.want) || !last && err != nil {
					t.Fatalf("part %d: %v, want %v from the last one", i+1, err, tt.want)
				}
			}
			for name, part := range map[string]feed{"text": text("a"), "media": media(), "reference": reference(), "bytes in no part": unread(1)} {
				if err := part(in); !errors.Is(err, tt.want) {
					t.Errorf("%s after the refusal: %v", name, err)
				}
			}
			if tt.want.Code() != tt.code {
				t.Errorf("Code() = %s, want %s", tt.want.Code(), tt.code)
			}
		})
	}
}

// TestInputPiece: a part counts the same however it is cut, and only its last
// piece ends it.
func TestInputPiece(t *testing.T) {
	count := func(t *testing.T, parts ...feed) int64 {
		t.Helper()
		in := newEstimator(clocktest.New(epoch())).Input(InputOptions{Ratio: 1_150_000_000})
		for _, part := range parts {
			if err := part(in); err != nil {
				t.Fatal(err)
			}
		}
		return in.Tokens()
	}
	piece := func(s string, end bool) feed { return func(in *Input) error { return in.Piece([]byte(s), end) } }

	const part = "Hello, w\u00f6rld!  It's 12345 \u65e5\u672c\u8a9e \U0001f600\r\n// end"
	want := count(t, text(part), text(part))
	for cut := range len(part) + 1 {
		if got := count(t, piece(part[:cut], false), piece(part[cut:], true), piece(part, true)); got != want {
			t.Errorf("cut after %d bytes: %d tokens, want %d", cut, got, want)
		}
	}
	for name, long := range map[string]string{
		"a piece that is too long to encode": strings.Repeat("a", 5_000),
		"more text than is encoded":          the(65_536 + 750),
	} {
		want := count(t, text(long))
		var cut []feed
		for rest := long; ; {
			if n := 4_099; n < len(rest) {
				cut, rest = append(cut, piece(rest[:n], false)), rest[n:]
				continue
			}
			cut = append(cut, piece(rest, true))
			break
		}
		if got := count(t, cut...); got != want {
			t.Errorf("%s, cut every 4,099 bytes: %d tokens, want %d", name, got, want)
		}
	}
}

// TestErrorCodes: every code of the package is a registered one.
func TestErrorCodes(t *testing.T) {
	registered := map[string]bool{}
	for _, e := range errcode.All() {
		registered[e.ID] = true
	}
	for _, e := range []*Error{ErrInput, ErrReference, ErrOutput} {
		if !registered[e.Code()] {
			t.Errorf("%s (%v) is not registered", e.Code(), e)
		}
	}
}

// TestInputStopsEarly: once an estimate exceeds limits.maxInputTokens, the
// rest of a long text is not read, encoded or not.
func TestInputStopsEarly(t *testing.T) {
	in := newEstimator(clocktest.New(epoch())).Input(InputOptions{Ratio: One, MaxTokens: 1_000})
	if err := in.Text([]byte(the(65_536))); !errors.Is(err, ErrInput) {
		t.Fatal(err)
	}
	if read := maxPrefix - in.prefix; read > 5*step {
		t.Errorf("read %d bytes for 1,000 tokens of 4 bytes", read)
	}
	in = newEstimator(clocktest.New(epoch())).Input(InputOptions{Ratio: One, MaxTokens: 100_000})
	if err := in.Text([]byte(strings.Repeat("a", 10<<20))); !errors.Is(err, ErrInput) {
		t.Fatal(err)
	}
	if counted := in.units; counted > 3*100_000+step {
		t.Errorf("counted %d bytes for a limit of 100,000 tokens", counted)
	}
}

// ticking is a clock on which time passes only as it is read.
type ticking struct {
	*clocktest.Fake
	tick  time.Duration
	reads int
}

func (c *ticking) Now() time.Time {
	c.reads++
	c.Advance(c.tick)
	return c.Fake.Now()
}

func (c *ticking) Since(t time.Time) time.Duration { return c.Now().Sub(t) }

// TestInputCPUBudget: a request whose text takes longer to encode than its
// CPU budget has the rest of it counted as bytes divided by 3, and so are
// all its later parts, while time between its parts is not counted.
func TestInputCPUBudget(t *testing.T) {
	c := &ticking{Fake: clocktest.New(epoch()), tick: cpuBudget / 10}
	in := newEstimator(c).Input(InputOptions{Ratio: One})
	// The clock is read after every KiB, so ten of them are encoded.
	if err := in.Text([]byte(the(20 * step / 4))); err != nil {
		t.Fatal(err)
	}
	if got, want := in.Tokens(), int64(2_560+3_414); got != want { // 10,240 bytes / 3
		t.Errorf("Tokens() = %d, want %d", got, want)
	}
	c.tick = 0
	if err := in.JSONText([]byte(the(300))); err != nil {
		t.Fatal(err)
	}
	if got, want := in.Tokens(), int64(2_560+3_814); got != want { // 11,440 bytes / 3
		t.Errorf("Tokens() after another part = %d, want %d", got, want)
	}

	c = &ticking{Fake: clocktest.New(epoch()), tick: cpuBudget / 10}
	in = newEstimator(c).Input(InputOptions{Ratio: One})
	for range 9 {
		// Two readings, one tick apart, for each short part.
		if err := in.Text([]byte(the(3))); err != nil {
			t.Fatal(err)
		}
		c.Advance(time.Hour)
	}
	if got := in.Tokens(); got != 27 {
		t.Errorf("Tokens() of nine short parts = %d, want 27", got)
	}
	for range 2 {
		if err := in.Text([]byte(the(3))); err != nil {
			t.Fatal(err)
		}
	}
	if got := in.Tokens(); got != 34 { // the tenth is encoded, 12 bytes / 3 after it
		t.Errorf("Tokens() past the CPU budget = %d, want 34", got)
	}
}

// TestInputTokensAt: a composition reads its request once and has, for each
// of its steps, the estimate or the refusal of that step's own ratio and
// limits.maxInputTokens, which say nothing about its other steps.
func TestInputTokensAt(t *testing.T) {
	const sonnet Ratio = 1_150_000_000
	type step struct {
		name    string
		options InputOptions
		want    int64
		err     error
	}
	for _, tt := range []struct {
		name    string
		options InputOptions
		parts   []feed
		steps   []step
	}{
		{"text and inline media", InputOptions{}, []feed{text(the(100)), media()}, []step{
			{"at a ratio nobody set", InputOptions{}, 1_600, nil},
			{"at another ratio, which leaves media alone", InputOptions{Ratio: sonnet}, 1_615, nil},
			{"up to the step's own limit", InputOptions{Ratio: sonnet, MaxTokens: 1_615, Budgeted: true}, 1_615, nil},
			{"over the step's own limit", InputOptions{Ratio: sonnet, MaxTokens: 1_614, Budgeted: true}, 0, ErrInput},
			{"over a limit that a step before it exceeded too", InputOptions{MaxTokens: 1_599}, 0, ErrInput},
			{"without a limit after those refusals", InputOptions{Budgeted: true}, 1_600, nil},
		}},
		{"after a part by reference", InputOptions{}, []feed{text(the(100)), reference(), media()}, []step{
			{"the step's own limit", InputOptions{Ratio: sonnet, MaxTokens: 32_000, Budgeted: true}, 32_000, nil},
			{"another step's limit", InputOptions{MaxTokens: 200_000}, 200_000, nil},
			{"over the step's own limit without that part", InputOptions{MaxTokens: 1_599, Budgeted: true}, 0, ErrInput},
			{"a budgeted step without a limit", InputOptions{Ratio: sonnet, Budgeted: true}, 0, ErrReference},
			{"a step without a limit or a budget", InputOptions{Ratio: sonnet}, 1_615, nil},
		}},
		{"token IDs", InputOptions{}, []feed{text(the(100)), tokenIDs(50)}, []step{
			{"at another ratio, which leaves them alone", InputOptions{Ratio: sonnet}, 165, nil},
			{"over the step's own limit", InputOptions{MaxTokens: 149}, 0, ErrInput},
		}},
		{"more token IDs than a budget holds", InputOptions{}, []feed{tokenIDs(math.MaxInt64), tokenIDs(1)}, []step{
			{"at any ratio", InputOptions{Ratio: sonnet}, jsonval.MaxSafeInteger, nil},
		}},
		{"a request with a limit of its own", InputOptions{MaxTokens: 2_000, Budgeted: true}, []feed{text(the(1_000)), reference()}, []step{
			{"a step with a lower one", InputOptions{MaxTokens: 1_000}, 1_000, nil},
			{"a step with one that is too low", InputOptions{MaxTokens: 999}, 0, ErrInput},
			{"a step with a higher one", InputOptions{MaxTokens: 5_000}, 5_000, nil},
			{"a budgeted step with none", InputOptions{Budgeted: true}, 0, ErrReference},
		}},
		{"a count beyond what a budget holds", InputOptions{}, []feed{text(strings.Repeat("a", 10<<20))}, []step{
			{"at the largest ratio", InputOptions{Ratio: math.MaxInt64}, jsonval.MaxSafeInteger, nil},
		}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			in := newEstimator(clocktest.New(epoch())).Input(tt.options)
			for _, part := range tt.parts {
				if err := part(in); err != nil {
					t.Fatal(err)
				}
			}
			before := in.Tokens()
			for _, s := range tt.steps {
				if got, err := in.TokensAt(s.options); got != s.want || !errors.Is(err, s.err) {
					t.Errorf("%s: %d, %v; want %d, %v", s.name, got, err, s.want, s.err)
				}
			}
			if err := in.Text(nil); err != nil || in.Tokens() != before {
				t.Errorf("the request after its steps: %d tokens, %v; want %d", in.Tokens(), err, before)
			}
		})
	}
}

// TestInputTokensAtAfterRefusal: once the request itself is refused, the
// rest of it is not counted, so no step gets an estimate of what was.
func TestInputTokensAtAfterRefusal(t *testing.T) {
	in := newEstimator(clocktest.New(epoch())).Input(InputOptions{MaxTokens: 100})
	if err := in.Text([]byte(the(65_536))); !errors.Is(err, ErrInput) {
		t.Fatal(err)
	}
	if got, err := in.TokensAt(InputOptions{MaxTokens: 1_000_000, Budgeted: true}); got != 0 || !errors.Is(err, ErrInput) {
		t.Errorf("TokensAt a higher limit = %d, %v; want %v", got, err, ErrInput)
	}
}

// FuzzInputTokensAt: whatever the parts and the options, a request that is
// read once has at each step what an Input with the options of that step
// says of the same parts.
func FuzzInputTokensAt(f *testing.F) {
	f.Add([]byte{0, 1, 2, 0, 3}, int64(One), int64(0), true)
	f.Add([]byte{0, 0, 2, 2, 0}, int64(1_150_000_000), int64(3_200), true)
	f.Add([]byte{3, 0, 1}, int64(0), int64(1_000), false)
	parts := []feed{text(the(120)), jsonText(strings.Repeat(`\u65e5 x\n`, 90)), media(), reference(), text(strings.Repeat("a", 1_100))}
	f.Fuzz(func(t *testing.T, picks []byte, ratio, limit int64, budgeted bool) {
		if ratio < 0 || limit < 0 || len(picks) > 16 {
			t.Skip()
		}
		e, step := newEstimator(clocktest.New(epoch())), InputOptions{Ratio: Ratio(ratio), MaxTokens: limit % 20_000, Budgeted: budgeted}
		shared, own := e.Input(InputOptions{}), e.Input(step)
		var refused error
		for _, pick := range picks {
			part := parts[int(pick)%len(parts)]
			if err := part(shared); err != nil {
				t.Fatalf("the zero options refuse a request: %v", err)
			}
			refused = part(own)
		}
		got, err := shared.TokensAt(step)
		if !errors.Is(err, refused) || got != own.Tokens() {
			t.Errorf("TokensAt(%+v) after the parts %v = %d, %v; an Input of its own says %d, %v", step, picks, got, err, own.Tokens(), refused)
		}
	})
}

// TestInputAllocates: an estimate allocates for its state and the piece it
// holds, never by the length of the text.
func TestInputAllocates(t *testing.T) {
	e := newEstimator(clocktest.New(epoch()))
	allocs := func(n int) float64 {
		b := []byte(strings.Repeat("The quick brown fox, 123456 times: getHTTPServer().\n\n", n))
		return testing.AllocsPerRun(10, func() {
			in := e.Input(InputOptions{Ratio: One})
			if err := in.Text(b); err != nil {
				t.Fatal(err)
			}
		})
	}
	if short, long := allocs(1), allocs(2_000); long > short {
		t.Errorf("%v allocations for a short text, %v for a long one", short, long)
	}
}

// FuzzInput: a JSON string counts as its text does, and a longer text never
// counts less.
func FuzzInput(f *testing.F) {
	f.Add("Hello,\u0020world!\n\t\"日本語\" \\u0041 😀", "it's", 10)
	f.Fuzz(func(t *testing.T, a, b string, n int) {
		if !utf8.ValidString(a) || n < 0 {
			t.Skip()
		}
		raw, err := json.Marshal(a)
		if err != nil {
			t.Fatal(err)
		}
		e := newEstimator(clocktest.New(epoch()))
		one, two := e.Input(InputOptions{Ratio: One}), e.Input(InputOptions{Ratio: One})
		if err := errors.Join(one.Text([]byte(a)), two.JSONText(raw[1:len(raw)-1])); err != nil {
			t.Fatal(err)
		}
		if one.Tokens() != two.Tokens() {
			t.Errorf("%q counts %d, its JSON string %s counts %d", a, one.Tokens(), raw, two.Tokens())
		}
		before := one.Tokens()
		if err := one.Text([]byte(b)); err != nil {
			t.Fatal(err)
		}
		if one.Tokens() < before {
			t.Errorf("%d tokens after another part, %d before", one.Tokens(), before)
		}
	})
}

// TestEstimatorIsShared: requests that estimate at once do not disturb each
// other.
func TestEstimatorIsShared(t *testing.T) {
	e, err := New(clocktest.New(epoch()))
	if err != nil {
		t.Fatal(err)
	}
	var wg sync.WaitGroup
	for i := range 8 {
		wg.Go(func() {
			in := e.Input(InputOptions{Ratio: One})
			g := e.Guard(One, 1_000_000)
			for range 50 {
				if err := errors.Join(in.Text([]byte(the(10*i))), g.Text([]byte(the(10*i)))); err != nil {
					t.Error(err)
				}
			}
			if got, want := in.Tokens(), int64(500*i); got != want {
				t.Errorf("Tokens() = %d, want %d", got, want)
			}
		})
	}
	wg.Wait()
}

// TestCount: the count that ruralz ai calibrate divides by is of the whole
// text, longer than what a request has encoded, and in whole tokens.
func TestCount(t *testing.T) {
	e := newEstimator(&ticking{Fake: clocktest.New(epoch()), tick: time.Hour})
	for _, tt := range []struct {
		text string
		want int64
	}{
		{"", 0},
		{"Hello, world!", 4},
		{the(100_000), 100_000},
		{strings.Repeat("a", 1_025), 342},
	} {
		if got := e.Count([]byte(tt.text)); got != tt.want {
			t.Errorf("Count of %d bytes = %d, want %d", len(tt.text), got, tt.want)
		}
	}
}
