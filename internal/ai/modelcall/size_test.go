// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package modelcall

import (
	"fmt"
	"reflect"
	"strings"
	"testing"

	"github.com/ravindu-rev/ruralz/internal/ai/dialect"
	"github.com/ravindu-rev/ruralz/internal/testkit/allocs"
	"github.com/ravindu-rev/ruralz/pkg/config/v1alpha1"
)

// TestSizes: what is counted for an entry of each list is what it takes.
func TestSizes(t *testing.T) {
	for _, c := range []struct {
		of   reflect.Type
		size int
	}{
		{reflect.TypeFor[change](), changeSize},
		{reflect.TypeFor[dialect.Rewrite](), changeSize},
		{reflect.TypeFor[item](), itemSize},
		{reflect.TypeFor[spread](), spreadSize},
		{reflect.TypeFor[struct {
			run dialect.Run
			at  int
		}](), runSize},
	} {
		if got := int(c.of.Size()); got != c.size {
			t.Errorf("%s takes %d bytes, and %d are counted", c.of, got, c.size)
		}
	}
}

// delta is an event of a stream of Chat Completions with a piece of the answer.
func delta(choice int, text string) string {
	return fmt.Sprintf(`{"choices":[{"index":%d,"delta":{"content":"%s"}}]}`, choice, text)
}

// heldStreams are streams that are nothing but what the texts of one take most memory
// for, each of some 200 KiB, as the payloads of server-sent events.
func heldStreams() map[string][]string {
	repeat := func(n int, event func(i int) string) []string {
		out := make([]string, n)
		for i := range out {
			out[i] = event(i)
		}
		return out
	}
	long := strings.Repeat("x", 1<<10)
	return map[string][]string{
		"one run over many events":      repeat(200, func(int) string { return delta(0, long) }),
		"one run in one event":          {delta(0, strings.Repeat(long, 200))},
		"a run with escape sequences":   repeat(200, func(int) string { return delta(0, strings.Repeat(`a\"b\u00e9`, 100)) }),
		"many runs":                     repeat(3000, func(i int) string { return delta(i%1000, "a") }),
		"many texts that are no pieces": repeat(100, func(int) string { return `{"added":[` + strings.Repeat(`"a b",`, 100) + `"\n\"c"]}` }),
		"short texts in long events":    repeat(100, func(int) string { return `{"added":["a b",` + "\ndata: " + strings.Repeat(" ", 2<<10) + `1]}` }),
		"broken characters":             repeat(100, func(int) string { return `{"added":["` + strings.Repeat("a\xff", 1<<9) + `","b c"]}` }),
		"nothing":                       {`{}`},
	}
}

// answerOf returns an answer with these events.
func answerOf(tb testing.TB, payloads []string) *Answer {
	tb.Helper()
	in := dialect.Input{Method: "POST", Path: "/v1/chat/completions", Body: []byte(`{"model":"m","stream":true,"messages":[{"role":"user","content":"a"}]}`)}
	r, err := dialect.Decode(v1alpha1.AIDialectOpenAI, in, dialect.Options{})
	if err != nil {
		tb.Fatal(err)
	}
	body := "data: " + strings.Join(payloads, "\n\ndata: ") + "\n\n"
	return &Answer{body: []byte(body), format: r.Format(), framing: dialect.FramingSSE}
}

// TestStreamKeepsWhatItSays: the texts of a stream that the Node holds take no more
// than is counted for them, and not much less. Nothing of an event stays with a short
// text of it.
func TestStreamKeepsWhatItSays(t *testing.T) {
	if RaceEnabled {
		t.Skip("small allocations take more under the race detector")
	}
	const most = 1 << 30
	for name, payloads := range heldStreams() {
		a := answerOf(t, payloads)
		kept := int64(0)
		held := allocs.Held(func() any {
			var err error
			if kept, err = a.readStream(most, most); err != nil {
				t.Fatal(name, err)
			}
			return a
		})
		if held > kept || kept > held+held/2+4<<10 {
			t.Errorf("%s: the texts of %d bytes take %d, and %d are counted", name, len(a.body), held, kept)
		}
	}
}

// TestStreamTakesWhatItMay: reading the texts of a stream takes no more than its
// bound at any time: with the least one that it needs, all that it allocates for a
// single event is within that.
func TestStreamTakesWhatItMay(t *testing.T) {
	if RaceEnabled {
		t.Skip("small allocations take more under the race detector")
	}
	long := strings.Repeat("x", 200<<10)
	for name, payload := range map[string]string{
		"a long piece":                       delta(0, long),
		"a long piece with escape sequences": delta(0, strings.Repeat(`a\"b\u00e9`, 20<<10)),
		"a long text":                        `{"added":["` + long + ` a"]}`,
		"many texts":                         `{"added":[` + strings.Repeat(`"a b",`, 5000) + `1]}`,
		"a payload in two lines":             `{"added":["` + long + ` a",` + "\ndata: 1]}",
	} {
		a := answerOf(t, []string{payload})
		read := func(bound int64) error {
			_, err := a.readStream(bound, 1<<30)
			return err
		}
		low, high := int64(0), int64(64<<20)
		for low+1 < high {
			if bound := (low + high) / 2; read(bound) != nil {
				low = bound
			} else {
				high = bound
			}
		}
		took := int64(allocs.Bytes(func() { //nolint:gosec // G115: a test allocates less than 2^63 bytes.
			if err := read(high); err != nil {
				t.Fatal(name, err)
			}
		}))
		// The lists of many texts grow a few times, and each time the old one goes.
		if most := high + high/2 + 16<<10; took > most {
			t.Errorf("%s: an event of %d bytes takes %d with a bound of %d", name, len(payload), took, high)
		}
	}
}
