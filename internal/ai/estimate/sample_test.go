// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package estimate

import (
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"math"
	"math/rand/v2"
	"slices"
	"strings"
	"testing"
	"testing/iotest"
	"time"
	"unicode/utf8"

	"github.com/ravindu-rev/ruralz/internal/clock/clocktest"
	"github.com/ravindu-rev/ruralz/internal/testkit/allocs"
)

// lot returns a source of random bytes for the places of samples, another one for each
// seed.
func lot(seed uint64) *rand.ChaCha8 {
	var b [32]byte
	for i := range 8 {
		b[i] = byte(seed >> (8 * i)) //nolint:gosec // G115: one byte of eight.
	}
	return rand.NewChaCha8(b)
}

// writers write some text of the kinds that requests have.
func writers() map[string]func(*rand.Rand, *strings.Builder) {
	words := strings.Fields(`the of and a to in is that it was for on are with as at be this have from or had by not but what all were
		when we there can an your which their said if do will each about how up out them then she many some so these would other
		into has more her two like him see time could no make than first been its who now people my made over did down only way
		find use may water long little very after words called just where most know honeybee colony temperature approximately
		pollination winter hive keeper inspection equipment government international understanding`)
	names := strings.Fields(`ctx err request response buffer index value key count limit reader writer handler config options client
		server token budget policy route upstream node cluster parse encode decode next size offset start end`)
	const hanzi = "的一是在不了有和人这中大为上个国我以要他时来用们生到作地于出就分对成会可主发年动同工也能下过子说产种面而方后多定行学法所民得经十三之进着等部度家电力里如水化高自二理起小物现实加量都两体制机当使点从业本去把性好应开它合还因由其些然前外天政四日那社义事平形相全表间样与关各重新线内数正心反你明看原又么利比或但质气第向道命此变条只没结解问意建月公无系军很情者最立代想已通并提直题党程展五果料象员革位入常文总次品式活设及管特件长求老头基资边流路级少图山统接知较将组见计别她手角期根论运农指几九区强放决西被干做必战先回则任取据处队南给色光门即保治北造百规热领七海口东导器压志世金增争济阶油思术极交受联什认六共权收证改清己美再采转更单风切打白教速花带安场身车例真务具万每目至达走积示议声报斗完类八离华名确才科张信马节话米整空元况今集温传土许步群广石记需段研界拉林律叫且究观越织装影算低持音众书布复容儿须际商非验连断深难近矿千周委素技备半办青省列习响约支般史感劳便团往酸历市克何除消构府称太准精值号率族维划选标写存候毛亲快效斯院查江型眼王按格养易置派层片始却专状育厂京识适属圆包火住调满县局照参红细引听该铁价严"
	runes := []rune(hanzi)
	pick := func(r *rand.Rand, from []string) string { return from[r.IntN(len(from))] }
	return map[string]func(*rand.Rand, *strings.Builder){
		"prose": func(r *rand.Rand, b *strings.Builder) {
			for i := range 4 + r.IntN(16) {
				if i > 0 {
					b.WriteByte(' ')
				}
				b.WriteString(pick(r, words))
			}
			b.WriteString([]string{". ", ", ", "? ", ".\n\n"}[r.IntN(4)])
		},
		"code": func(r *rand.Rand, b *strings.Builder) {
			indent := strings.Repeat("\t", 1+r.IntN(3))
			fmt.Fprintf(b, "%s%s, err := %s.%s(%s, %d)\n%sif err != nil {\n%s\treturn nil, err\n%s}\n",
				indent, pick(r, names), pick(r, names), strings.ToTitle(pick(r, names)), pick(r, names), r.IntN(5000), indent, indent, indent)
		},
		"JSON": func(r *rand.Rand, b *strings.Builder) {
			fmt.Fprintf(b, `{"id":%d,"name":"%s-%s","score":%.4f,"tags":["%s","%s"],"active":%t},`,
				r.IntN(1_000_000), pick(r, words), pick(r, words), r.Float64(), pick(r, names), pick(r, names), r.IntN(2) == 0)
		},
		"base64": func(r *rand.Rand, b *strings.Builder) {
			var raw [57]byte
			for i := range raw {
				raw[i] = byte(r.IntN(256)) //nolint:gosec // G115: below 256.
			}
			b.WriteString(base64.StdEncoding.EncodeToString(raw[:]) + "\n")
		},
		"Chinese": func(r *rand.Rand, b *strings.Builder) {
			for range 5 + r.IntN(20) {
				b.WriteRune(runes[r.IntN(len(runes))])
			}
			b.WriteString([]string{"。", "，", "？"}[r.IntN(3)])
		},
	}
}

// written returns a text of the writer w that has n bytes or a little more.
func written(w func(*rand.Rand, *strings.Builder), n int) string {
	r := rand.New(rand.NewPCG(7, 11)) //nolint:gosec // G404: reproducible test data
	var b strings.Builder
	for b.Len() < n {
		w(r, &b)
	}
	return b.String()
}

// mixed is a text of parts of every kind, some 500 bytes to 6,500 long each.
func mixed(n int) string {
	of := writers()
	kinds := slices.Sorted(maps.Keys(of))
	return written(func(r *rand.Rand, b *strings.Builder) {
		w, end := of[kinds[r.IntN(len(kinds))]], b.Len()+500+r.IntN(6_000)
		for b.Len() < end {
			w(r, b)
		}
	}, n)
}

// sampled returns an Input that encodes only n more bytes whole, and draws the places of
// its samples by the seed.
func sampled(e *Estimator, seed uint64, n int) *Input {
	in := e.Input(InputOptions{Random: lot(seed)})
	in.encoded = maxPrefix - n
	return in
}

// TestSamplesComeClose: the estimate of a request with 1 MiB of text is 3% from its count
// on average at most, and as much above it as below, also where the text is of many kinds.
func TestSamplesComeClose(t *testing.T) {
	const seeds = 40
	texts := map[string]string{"many kinds": mixed(1 << 20)}
	for name, w := range writers() {
		texts[name] = written(w, 1<<20)
	}
	e := newEstimator(clocktest.New(epoch()))
	for name, body := range texts {
		t.Run(name, func(t *testing.T) {
			rest := []byte(body[maxPrefix:])
			all, want := float64(e.Count([]byte(body))), e.Count(rest)
			off, bias := 0.0, 0.0
			for seed := range uint64(seeds) {
				in := sampled(e, seed, 0)
				if err := in.Text(rest); err != nil {
					t.Fatal(err)
				}
				by := float64(tokensOf(t, in)-want) / all
				off, bias = off+math.Abs(by)/seeds, bias+by/seeds
			}
			if off > 0.03 || math.Abs(bias) > 0.02 {
				t.Errorf("an estimate is %.1f%% from the count, and the mean of them %.1f%%", 100*off, 100*bias)
			}
		})
	}
}

// TestSamplesFallAnywhere: every KiB of a block has the same chance to be its sample,
// wherever the block ends, and the sample counts for all of the block.
func TestSamplesFallAnywhere(t *testing.T) {
	const draws = 100
	e := newEstimator(clocktest.New(epoch()))
	for _, tt := range []struct{ windows, more int }{{1, 0}, {1, 1_023}, {2, 0}, {3, 500}, {16, 0}} {
		t.Run(fmt.Sprintf("%d KiB and %d bytes", tt.windows, tt.more), func(t *testing.T) {
			// Each KiB has another number of tokens, which tells it in the count.
			var body strings.Builder
			fallen := map[int64]int{}
			for i := range tt.windows {
				window := the(256-2*i) + strings.Repeat("1 2 3 4 ", i)
				body.WriteString(window)
				tokens := e.Count([]byte(window))
				fallen[(tokens*int64(tt.windows*step+tt.more)+step-1)/step] = 0
			}
			body.WriteString(strings.Repeat("~", tt.more))
			if len(fallen) != tt.windows {
				t.Fatalf("only %d of the counts differ", len(fallen))
			}
			for seed := range uint64(draws * tt.windows) { //nolint:gosec // G115: a few thousand draws.
				in := sampled(e, seed, 0)
				if err := in.Text([]byte(body.String())); err != nil {
					t.Fatal(err)
				}
				n := tokensOf(t, in)
				if _, ok := fallen[n]; !ok {
					t.Fatalf("%d tokens, which is what no KiB stands for", n)
				}
				fallen[n]++
			}
			for n, times := range fallen {
				if tt.windows > 1 && (times < draws*6/10 || times > draws*14/10) {
					t.Errorf("the KiB that makes %d tokens is the sample %d times of %d, want about %d", n, times, draws*tt.windows, draws)
				}
			}
		})
	}
}

// reading counts what is read of a source of random bytes.
type reading struct {
	from io.Reader
	n    int
}

func (r *reading) Read(p []byte) (int, error) {
	n, err := r.from.Read(p)
	r.n += n
	return n, err
}

// TestSamplesAreDrawnAnew: the places of the samples are other ones for each request, by
// random bytes that only a request with samples takes, and nobody else draws them where no
// source of these is named.
func TestSamplesAreDrawnAnew(t *testing.T) {
	e, long := newEstimator(clocktest.New(epoch())), []byte(mixed(maxPrefix+600<<10))
	count := func(o InputOptions, text []byte) int64 {
		in := e.Input(o)
		if err := in.Text(text); err != nil {
			t.Fatal(err)
		}
		return tokensOf(t, in)
	}
	random := &reading{from: lot(1)}
	if count(InputOptions{Random: random}, long[:maxPrefix]); random.n != 0 {
		t.Errorf("a request without samples takes %d random bytes", random.n)
	}
	one := count(InputOptions{Random: random}, long)
	if random.n != 32 {
		t.Errorf("a request with samples takes %d random bytes, want 32", random.n)
	}
	if two := count(InputOptions{Random: random}, long); two == one {
		t.Errorf("two requests with the same text count %d tokens each, want other samples", one)
	}
	if again := count(InputOptions{Random: lot(1)}, long); again != one {
		t.Errorf("the same random bytes make %d tokens, and %d before", again, one)
	}
	if one, two := count(InputOptions{}, long), count(InputOptions{}, long); one == two {
		t.Errorf("without a source of random bytes two requests count %d tokens each, want other samples", one)
	}
}

// TestSamplesWithoutRandomBytes: no request is estimated by samples at places that someone
// could know, and that no limit is exceeded says the error.
func TestSamplesWithoutRandomBytes(t *testing.T) {
	broken := errors.New("no random bytes")
	in := newEstimator(clocktest.New(epoch())).Input(InputOptions{Random: iotest.ErrReader(broken)})
	if err := in.Text([]byte(the(65_536))); err != nil {
		t.Fatalf("a text without samples: %v", err)
	}
	var refused *Error
	if err := in.Text([]byte("a")); !errors.Is(err, broken) || errors.As(err, &refused) {
		t.Errorf("a text with samples: %v, want %v", err, broken)
	}
	if n, err := in.Tokens(); n != 0 || !errors.Is(err, broken) {
		t.Errorf("Tokens() = %d, %v, want %v", n, err, broken)
	}
}

// TestSamplesOfPieces: a long text counts the same however it is cut and as a JSON string,
// with the samples at the same places.
func TestSamplesOfPieces(t *testing.T) {
	e, body := newEstimator(clocktest.New(epoch())), mixed(300<<10)
	const seed, whole = 3, 10_001
	count := func(feed func(*Input) error) int64 {
		in := sampled(e, seed, whole)
		if err := feed(in); err != nil {
			t.Fatal(err)
		}
		return tokensOf(t, in)
	}
	want := count(text(body))
	for _, size := range []int{1, 7, 1_000, 4_099} {
		got := count(func(in *Input) error {
			for piece := range slices.Chunk([]byte(body), size) {
				if err := in.Piece(piece, false); err != nil {
					return err
				}
			}
			return in.Piece(nil, true)
		})
		if got != want {
			t.Errorf("cut every %d bytes: %d tokens, want %d", size, got, want)
		}
	}
	raw, err := json.Marshal(body)
	if err != nil {
		t.Fatal(err)
	}
	if got := count(jsonText(string(raw[1 : len(raw)-1]))); got != want {
		t.Errorf("as a JSON string: %d tokens, want %d", got, want)
	}
}

// TestSamplesKeepPartsApart: in a sample too no token goes over the end of a part.
func TestSamplesKeepPartsApart(t *testing.T) {
	e := newEstimator(clocktest.New(epoch()))
	for _, part := range []string{"a", "ab", "abcd", the(16)} {
		in, n := sampled(e, 5, 0), int64(40_000/len(part))
		for range n {
			if err := in.Text([]byte(part)); err != nil {
				t.Fatal(err)
			}
		}
		if got, want := tokensOf(t, in), n*e.Count([]byte(part)); got != want {
			t.Errorf("%d parts of %d bytes count %d tokens, want %d", n, len(part), got, want)
		}
	}
}

// TestWindowCharacters: a sample is counted without the pieces of the characters that its
// ends cut, and bytes that are no UTF-8 stay.
func TestWindowCharacters(t *testing.T) {
	for _, tt := range []struct {
		name, start, end string
		from, to         int
	}{
		{"letters", "a", "z", 0, step},
		{"whole characters", "\u65e5", "\U0001f600", 0, step},
		{"the last byte of one", "\xa9", "z", 1, step},
		{"the last two bytes of one", "\x97\xa5", "z", 2, step},
		{"the last three bytes of one", "\x9f\x98\x80", "z", 3, step},
		{"the first byte of two", "a", "\xc3", 0, step - 1},
		{"the first byte of three", "a", "\xe6", 0, step - 1},
		{"the first two bytes of three", "a", "\xe6\x97", 0, step - 2},
		{"the first three bytes of four", "a", "\xf0\x9f\x98", 0, step - 3},
		{"both ends", "\xa5", "\xf0\x9f", 1, step - 2},
		{"a byte that no character has", "\xff", "\xff", 0, step},
		{"more bytes than a character has behind its first", "\x80\x80\x80\x80", "\x80\x80\x80\x80", 3, step},
	} {
		t.Run(tt.name, func(t *testing.T) {
			w := new(window)
			copy(w.text[:], tt.start+strings.Repeat("-", step-len(tt.start)-len(tt.end))+tt.end)
			if from, to := w.characters(); from != tt.from || to != tt.to {
				t.Errorf("the characters are at %d to %d, want %d to %d", from, to, tt.from, tt.to)
			}
		})
	}
}

// TestSamplesRefuse: a sample may take the estimate over limits.maxInputTokens, the last
// one too, which only Tokens encodes, and then the request stays refused.
func TestSamplesRefuse(t *testing.T) {
	e := newEstimator(clocktest.New(epoch()))
	in := e.Input(InputOptions{MaxTokens: 66_535})
	if err := in.Text([]byte(the(66_536))); err != nil {
		t.Fatalf("before the last sample: %v", err)
	}
	if n, err := in.Tokens(); n != 0 || !errors.Is(err, ErrInput) {
		t.Errorf("Tokens() = %d, %v, want %v", n, err, ErrInput)
	}
	if err := in.Text([]byte("a")); !errors.Is(err, ErrInput) {
		t.Errorf("a text after the refusal: %v", err)
	}
	if n, err := in.TokensAt(InputOptions{}); n != 0 || !errors.Is(err, ErrInput) {
		t.Errorf("TokensAt no limit after the refusal = %d, %v", n, err)
	}
	in = e.Input(InputOptions{MaxTokens: 66_536})
	if err := in.Text([]byte(the(66_536))); err != nil || tokensOf(t, in) != 66_536 {
		t.Errorf("an estimate at the limit = %d, %v", tokensOf(t, in), err)
	}
}

// TestSamplesGoOn: a caller may ask for the tokens, at any options, and drop the memory
// between two texts, and the count goes on where it was.
func TestSamplesGoOn(t *testing.T) {
	in := newEstimator(clocktest.New(epoch())).Input(InputOptions{})
	for i := range int64(4) {
		if err := in.Text([]byte(the(65_536 + 1_000))); err != nil {
			t.Fatal(err)
		}
		if i%2 == 1 {
			in.Drop()
		}
		want := (i + 1) * 66_536
		for range 2 {
			if got := tokensOf(t, in); got != want {
				t.Errorf("Tokens() after %d texts = %d, want %d", i+1, got, want)
			}
		}
		if got, err := in.TokensAt(InputOptions{Ratio: 2 * One, MaxTokens: 1 << 40}); got != 2*want || err != nil {
			t.Errorf("TokensAt twice the ratio after %d texts = %d, %v, want %d", i+1, got, err, 2*want)
		}
	}
}

// TestSamplesReachTheEnd: where the time is short, its samples are spread over all of a
// text whose size is known, however much longer one of them takes than the text before.
func TestSamplesReachTheEnd(t *testing.T) {
	const half = 4 << 20
	// The second half has four times the tokens of the first.
	front, back := []byte(the(half/4)), []byte(strings.Repeat("1 2 3 4 ", half/8))
	want := float64(half/4 + half)
	for _, tt := range []struct {
		name string
		// one is how long the first MiB of the text takes for a KiB, and then the rest.
		one, then time.Duration
	}{
		{"slow text", 100 * time.Microsecond, 100 * time.Microsecond},
		{"slow text behind a fast one", 5 * time.Microsecond, 400 * time.Microsecond},
	} {
		t.Run(tt.name, func(t *testing.T) {
			for seed := range uint64(10) {
				c := &ticking{Fake: clocktest.New(epoch()), tick: tt.one}
				in := newEstimator(c).Input(InputOptions{Size: 2 * half, Random: lot(seed)})
				err := in.Piece(front[:1<<20], false)
				c.tick = tt.then
				if err = errors.Join(err, in.Piece(front[1<<20:], false), in.Piece(back, true)); err != nil {
					t.Fatal(err)
				}
				if got := float64(tokensOf(t, in)); math.Abs(got-want) > want/8 {
					t.Errorf("%.0f tokens with the seed %d, want about %.0f", got, seed, want)
				}
				if spent := cpuBudget - in.cpu; spent > cpuBudget+2*tt.then {
					t.Errorf("the encoding took %v", spent)
				}
			}
		})
	}
}

// TestSamplesTakeLittle: whatever the text is, the count of a request takes no more than
// MaxBytes, its samples included, and holds next to nothing after Drop.
func TestSamplesTakeLittle(t *testing.T) {
	const small = 1 << 10
	e := newEstimator(clocktest.New(epoch()))
	for name, part := range map[string]string{
		"words":                    the(2_000),
		"a long word":              strings.Repeat("qzxj", maxPiece/4) + " end",
		"a word that is longer":    strings.Repeat("qzxj", maxPiece),
		"words that grow":          growing("qzxj", 400),
		"spaces":                   strings.Repeat(strings.Repeat(" \t", maxPiece/2-1)+"a", 10),
		"characters of four bytes": strings.Repeat(strings.Repeat("\U0001f600", maxPiece/4), 4),
	} {
		body := []byte(strings.Repeat(part, maxPrefix/len(part)+20))
		var in *Input
		count := func() any {
			in = e.Input(InputOptions{Random: lot(1)})
			if err := in.Text(body); err != nil {
				t.Fatal(err)
			}
			tokensOf(t, in)
			return in
		}
		if held := allocs.Held(count); held > MaxBytes || in.samples == nil {
			t.Errorf("%s: the count holds %d bytes, want %d at most, and samples: %t", name, held, MaxBytes, in.samples != nil)
		}
		if held := allocs.Held(func() any { count(); in.Drop(); return in }); held > small {
			t.Errorf("%s: the count holds %d bytes behind Drop", name, held)
		}
	}
}

// FuzzSamples: a block counts as one of its KiB does, each part of the request there on its
// own and without the pieces of characters at the ends, whatever the text is and however it
// is cut.
func FuzzSamples(f *testing.F) {
	f.Add("Hello, world! \u65e5\u672c\u8a9e \U0001f600\r\n// end", uint64(1), 700, 9_000)
	f.Add("a", uint64(2), 1, 2_048)
	f.Add("{\"a\": [1, 2, 3]} \u00e9", uint64(3), 40, 16_384)
	e := newEstimator(clocktest.New(epoch()))
	f.Fuzz(func(t *testing.T, of string, seed uint64, part, size int) {
		if of == "" || !utf8.ValidString(of) || part <= 0 || size < step || size > blockBytes {
			t.Skip()
		}
		body := strings.ToValidUTF8(strings.Repeat(of, size/len(of)+1)[:size], "")
		var texts []string // One for each part of the request.
		for rest := body; rest != ""; {
			n := min(part, len(rest))
			texts, rest = append(texts, rest[:n]), rest[n:]
		}
		in := sampled(e, seed, 0)
		for _, s := range texts {
			if err := in.Text([]byte(s)); err != nil {
				t.Fatal(err)
			}
		}
		got, may := tokensOf(t, in), map[int64]bool{}
		for at := 0; at+step <= len(body); at += step {
			// What the window has of the characters at its ends is no UTF-8.
			window := strings.ToValidUTF8(body[at:at+step], "")
			from := at + strings.Index(body[at:at+step], window)
			c := newCounter(e.vocabulary, e.classes)
			for i := range len(window) {
				c.write([]byte{window[i]})
				if (from+i+1)%part == 0 {
					c.flush()
				}
			}
			c.flush()
			may[One.tokens((c.units*int64(len(body))+int64(len(window))-1)/int64(len(window)))] = true
		}
		if len(body) < step {
			t.Skip()
		}
		if !may[got] {
			t.Errorf("%d bytes of %q in parts of %d count %d tokens, want one of %v", len(body), of, part, got, slices.Sorted(maps.Keys(may)))
		}
	})
}
