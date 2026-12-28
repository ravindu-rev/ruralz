// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package modelcall

import (
	"fmt"
	"maps"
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
		{reflect.TypeFor[dialect.Rewrite](), rewriteSize},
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
// than stays reserved for them, and not much less. Nothing of an event stays with a
// short text of it.
func TestStreamKeepsWhatItSays(t *testing.T) {
	if RaceEnabled {
		t.Skip("small allocations take more under the race detector")
	}
	for name, payloads := range heldStreams() {
		a := answerOf(t, payloads)
		a.budget = new(allocs.Ledger)
		held := allocs.Held(func() any {
			if err := a.read(1 << 30); err != nil {
				t.Fatal(name, err)
			}
			return a
		})
		if held > a.kept || a.kept > held+held/2+4<<10 {
			t.Errorf("%s: the texts of %d bytes take %d, and %d stay reserved", name, len(a.body), held, a.kept)
		}
	}
}

// TestStreamReservesFirst: reading the texts of a stream reserves what it takes before
// it does, be they in one event or in many, and gives back all but what stays. Without
// room for that nothing stays reserved.
func TestStreamReservesFirst(t *testing.T) {
	long := strings.Repeat("x", 200<<10)
	streams := heldStreams()
	maps.Copy(streams, map[string][]string{
		"a long piece with escape sequences": {delta(0, strings.Repeat(`a\"b\u00e9`, 20<<10))},
		"a long text":                        {`{"added":["` + long + ` a"]}`},
		"many texts":                         {`{"added":[` + strings.Repeat(`"a b",`, 5000) + `1]}`},
		"a payload in two lines":             {`{"added":["` + long + ` a",` + "\ndata: 1]}"},
		"an end that is no JSON":             {delta(0, long), `{"added":["a b",`},
	})
	var works []allocs.Work
	for name, payloads := range streams {
		of := answerOf(t, payloads)
		works = append(works, allocs.Work{
			Name: name, Refused: strings.HasSuffix(payloads[len(payloads)-1], ","),
			// The Reader is there before the first event.
			Beside: 1 << 10,
			Do: func(b *allocs.Ledger) (any, int64, error) {
				a := &Answer{budget: b, body: of.body, format: of.format, framing: of.framing}
				err := a.read(1 << 30)
				return a, a.kept, err
			},
		})
	}
	allocs.CheckRefusals(t, works...)
	allocs.CheckFirst(t, works...)
}
