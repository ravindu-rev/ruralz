// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package routing

import (
	"math"
	"net/http"
	"testing"
	"time"

	"github.com/ravindu-rev/ruralz/internal/ai/dialect"
	"github.com/ravindu-rev/ruralz/internal/ai/modelcall"
	"github.com/ravindu-rev/ruralz/internal/ai/modelcall/modelcalltest"
	"github.com/ravindu-rev/ruralz/pkg/config/v1alpha1"
)

// constant is a random source that always draws the same.
type constant uint64

// Uint64 implements rand.Source.
func (c constant) Uint64() uint64 { return uint64(c) }

// lowest draws the first of what there is to draw from, which for the strategy latency
// is the fastest candidate, and highest the last.
const (
	lowest  constant = 1 << 32
	highest constant = math.MaxUint64
)

// firsts returns how often each candidate is the first of count requests with the
// body. The dialects of the candidates in unfit cannot express it.
func (n *node) firsts(t *testing.T, count int, unfit ...string) map[string]int {
	t.Helper()
	x := modelcalltest.New(t, modelcalltest.Request{Body: chat, Models: []*modelcall.Model{n.model}})
	refused := map[string]bool{}
	for _, name := range unfit {
		refused[name] = true
	}
	got := map[string]int{}
	for range count {
		routing := n.router.Route(modelcall.Query{Call: x.Call, Vars: x.Vars(), Open: func(c *modelcall.Candidate) bool { return n.open[c.Name] }})
		c := routing.Next()
		for c != nil && refused[c.Name] {
			x.Call.Unfit(c, dialect.Refuse("seed", "is not for this one"))
			c = routing.Next()
		}
		if c != nil {
			got[c.Name]++
		}
	}
	return got
}

// draws is how many requests checkShares takes got to be of.
const draws = 20000

// checkShares compares how often each candidate was the first with its share of all
// requests. The source is seeded, so the difference is the same in every run.
func checkShares(t *testing.T, got map[string]int, want map[string]float64) {
	t.Helper()
	sum := 0
	for name, n := range got {
		sum += n
		if share := float64(n) / draws; math.Abs(share-want[name]) > 0.01 || want[name] == 0 {
			t.Errorf("%s is the first of %.1f%% of the requests, want %.1f%%", name, 100*share, 100*want[name])
		}
	}
	for name, share := range want {
		if share > 0 && got[name] == 0 {
			t.Errorf("%s is the first of no request, want %.1f%%", name, 100*share)
		}
	}
	if sum != draws {
		t.Errorf("%d of %d requests got a candidate", sum, draws)
	}
}

// TestFallbackOrder: the strategy fallback follows the list.
func TestFallbackOrder(t *testing.T) {
	n := newNode(aimodel(t, v1alpha1.AIModelSpec{Strategy: fallback},
		candidate{name: "a", input: "9", output: "9", weight: ptr(int32(0))}, candidate{name: "b", input: "1", output: "1"}, candidate{name: "c", weight: ptr(int32(9))}))
	n.ask(t, chat).check(t, "a", "a")
	n.down("a", "b", "c")
	n.ask(t, chat).check(t, "a b c", "502 RZ-AI-005")
}

// TestWeighted: the strategy weighted draws the first candidate by weight.
func TestWeighted(t *testing.T) {
	weight := func(w int32) *int32 { return &w }
	for _, c := range []struct {
		name string
		// weights are those of the candidates a, b and so on.
		weights []*int32
		// open and cool are candidates that are passed over, and unfit those whose
		// dialect cannot express the request.
		open, cool, unfit []string
		want              map[string]float64
	}{
		{name: "by weight", weights: []*int32{weight(7), weight(2), weight(1)}, want: map[string]float64{"a": 0.7, "b": 0.2, "c": 0.1}},
		{name: "one without a weight counts as 1", weights: []*int32{nil, weight(3)}, want: map[string]float64{"a": 0.25, "b": 0.75}},
		{name: "none has a weight", weights: []*int32{nil, nil, nil, nil}, want: map[string]float64{"a": 0.25, "b": 0.25, "c": 0.25, "d": 0.25}},
		{name: "a weight of 0 gets nothing while another weighs more", weights: []*int32{weight(0), weight(1), weight(3)}, want: map[string]float64{"b": 0.25, "c": 0.75}},
		{name: "weights that are all 0 are equal", weights: []*int32{weight(0), weight(0)}, want: map[string]float64{"a": 0.5, "b": 0.5}},
		{name: "a weight of 0 beside an open breaker", weights: []*int32{weight(0), weight(1)}, open: []string{"b"}, want: map[string]float64{"a": 1}},
		{name: "a weight of 0 beside a cooldown", weights: []*int32{weight(0), weight(1)}, cool: []string{"b"}, want: map[string]float64{"a": 1}},
		{name: "an open breaker leaves the others their proportion", weights: []*int32{weight(6), weight(1), weight(3)}, open: []string{"a"}, want: map[string]float64{"b": 0.25, "c": 0.75}},
		{name: "drawn again where the first cannot take the request", weights: []*int32{weight(1), weight(3), weight(90)}, unfit: []string{"c"}, want: map[string]float64{"a": 0.25, "b": 0.75}},
		{name: "the largest weights there are", weights: []*int32{weight(math.MaxInt32), weight(math.MaxInt32)}, want: map[string]float64{"a": 0.5, "b": 0.5}},
	} {
		t.Run(c.name, func(t *testing.T) {
			var candidates []candidate
			for i, w := range c.weights {
				candidates = append(candidates, candidate{name: string(rune('a' + i)), weight: w})
			}
			n := newNode(aimodel(t, v1alpha1.AIModelSpec{Strategy: weighted}, candidates...))
			for _, name := range c.cool {
				n.only(t, name, status(http.StatusTooManyRequests, ""))
			}
			for _, name := range c.open {
				n.open[name] = true
			}
			checkShares(t, n.firsts(t, draws, c.unfit...), c.want)
		})
	}
}

// only sends a request of the body chat, or chatStream for a stream, that only the one
// candidate can take, whose provider answers with w.
func (n *node) only(t *testing.T, name string, w answer) {
	t.Helper()
	open, answers := n.open, n.answers
	n.open, n.answers = map[string]bool{}, map[string][]answer{name: {w}}
	for _, c := range n.model.Candidates {
		n.open[c.Name] = c.Name != name
	}
	body := chat
	if w.header.Get("Content-Type") == "text/event-stream" {
		body = chatStream
	}
	if got := n.ask(t, body).asked(); got != name {
		t.Fatalf("asked %q, want %q alone", got, name)
	}
	n.open, n.answers = open, answers
}

// TestWeightedThenTheList: behind the candidate that was drawn, the others follow in
// the order of the list, one of weight 0 among them.
func TestWeightedThenTheList(t *testing.T) {
	n := newNode(aimodel(t, v1alpha1.AIModelSpec{Strategy: weighted},
		candidate{name: "a", weight: ptr(int32(1))}, candidate{name: "b", weight: ptr(int32(0))},
		candidate{name: "c", weight: ptr(int32(5))}, candidate{name: "d", weight: ptr(int32(9))}))
	n.down("a", "b", "c", "d")
	n.state.rand = highest
	n.ask(t, chat).check(t, "d a b c", "502 RZ-AI-005")
	n.state.rand = lowest
	n.ask(t, chat).check(t, "a b c d", "502 RZ-AI-005")
}

// TestLatency: the strategy latency goes by the time to first token that the Node has
// seen, the candidates it knows nothing of behind the others.
func TestLatency(t *testing.T) {
	const ms = time.Millisecond
	type sample struct {
		of string
		answer
	}
	whole := func(of string, after time.Duration) sample { return sample{of, answer{after: after}} }
	streamed := func(of string, after, pace time.Duration) sample {
		w := events(chatOpens, chatContent, chatStops, chatUsage, chatDone)
		w.after, w.pace = after, pace
		return sample{of, w}
	}
	for _, c := range []struct {
		name    string
		samples []sample
		// pause is how long after the last sample the request comes.
		pause time.Duration
		body  string
		want  string
	}{
		{name: "no samples", want: "a b c"},
		{name: "ascending", samples: []sample{whole("a", 300*ms), whole("b", 100*ms), whole("c", 200*ms)}, want: "b c a"},
		{name: "one without samples comes last", samples: []sample{whole("a", 300*ms), whole("c", 100*ms)}, want: "c a b"},
		{name: "equal times keep the order of the list", samples: []sample{whole("c", 100*ms), whole("b", 100*ms), whole("a", 100*ms)}, want: "a b c"},
		{name: "the average of several", samples: []sample{whole("a", 100*ms), whole("a", 600*ms), whole("b", 200*ms), whole("c", 900*ms)}, want: "b a c"},
		{name: "a long pause changes nothing", samples: []sample{whole("a", 300*ms), whole("b", 100*ms), whole("c", 200*ms)}, pause: 1000 * time.Hour, want: "b c a"},
		{
			name:    "a stream by its first content, not by its end",
			samples: []sample{streamed("a", 100*ms, 100*ms), streamed("b", 300*ms, ms), streamed("c", 400*ms, 0)},
			body:    chatStream, want: "a b c",
		},
		{
			name:    "a stream by its first content, not by its first byte",
			samples: []sample{streamed("a", 100*ms, 500*ms), streamed("b", 200*ms, 200*ms), streamed("c", 300*ms, 0)},
			body:    chatStream, want: "c b a",
		},
		{
			name:    "a whole answer says nothing of a stream",
			samples: []sample{whole("a", 100*ms), whole("b", 200*ms), whole("c", 300*ms), streamed("c", 100*ms, 0), streamed("b", 200*ms, 0)},
			body:    chatStream, want: "c b a",
		},
		{
			name:    "a stream says nothing of a whole answer",
			samples: []sample{streamed("a", 300*ms, 0), streamed("b", 200*ms, 0), streamed("c", 100*ms, 0), whole("b", 900*ms)},
			want:    "b a c",
		},
		{
			name:    "a failure is no sample",
			samples: []sample{{"a", answer{after: ms, status: http.StatusInternalServerError}}, whole("b", 200*ms), whole("c", 100*ms)},
			want:    "c b a",
		},
		{
			name: "an answer without any content is none",
			samples: []sample{
				{"a", answer{after: ms, body: `{"id":"c1","object":"chat.completion","created":1,"model":"gpt","choices":[{"index":0,"message":{"role":"assistant","content":""},"finish_reason":"stop"}]}`}},
				whole("b", 200*ms), whole("c", 100*ms),
			},
			want: "c b a",
		},
		{
			name:    "an answer that breaks off behind its content is one",
			samples: []sample{whole("b", 200*ms), {"c", func() answer { w := events(chatOpens, chatContent); w.after, w.cut = 100*ms, true; return w }()}, streamed("a", 300*ms, 0)},
			body:    chatStream, want: "c a b",
		},
	} {
		t.Run(c.name, func(t *testing.T) {
			n := newNode(aimodel(t, v1alpha1.AIModelSpec{Strategy: latency}, named("a", "b", "c")...))
			n.state.rand = lowest
			for _, s := range c.samples {
				n.only(t, s.of, s.answer)
			}
			n.clk.Advance(c.pause)
			n.down("a", "b", "c")
			if c.body == "" {
				c.body = chat
			}
			n.ask(t, c.body).check(t, c.want, "502 RZ-AI-005")
		})
	}
}

// TestLatencyOfALateFirstToken: a stream that was committed without any content counts
// when its first content comes, with the time until then and for streams alone, and one
// that never gets any does not (docs/architecture/06-ai-llm-gateway.md "Model routing").
func TestLatencyOfALateFirstToken(t *testing.T) {
	const ms = time.Millisecond
	early := func(w answer) answer {
		w.after, w.pace, w.early = 100*ms, 500*ms, true
		return w
	}
	cut := events(chatOpens, chatOpens)
	cut.cut = true
	for _, c := range []struct {
		name string
		end  answer
		// want is the average of a afterwards, which had one stream of 200 ms, and order
		// that of the candidates, where b takes 300 ms.
		want  time.Duration
		order string
	}{
		{"content", early(events(chatOpens, chatContent, chatStops, chatUsage, chatDone)), 400 * ms, "b a"},
		{"content in the first event", early(events(chatContent, chatStops, chatUsage, chatDone)), 150 * ms, "a b"},
		{"content behind two events", early(events(chatOpens, chatOpens, chatContent, chatStops, chatUsage, chatDone)), 650 * ms, "b a"},
		{"content, and then a failure", early(events(chatOpens, chatContent, chatBreaks)), 400 * ms, "b a"},
		{"an answer without content", early(events(chatOpens, chatStops, chatUsage, chatDone)), 200 * ms, "a b"},
		{"a failure in the place of content", early(events(chatOpens, chatBreaks)), 200 * ms, "a b"},
		{"a connection that breaks off before any", early(cut), 200 * ms, "a b"},
	} {
		t.Run(c.name, func(t *testing.T) {
			n := newNode(aimodel(t, v1alpha1.AIModelSpec{Strategy: latency}, named("a", "b")...))
			n.state.rand = lowest
			for i, name := range []string{"a", "b"} {
				w := events(chatContent, chatStops, chatUsage, chatDone)
				w.after = time.Duration(2+i) * 100 * ms
				n.only(t, name, w)
			}
			n.only(t, "a", c.end)
			a := n.router.(*router).entries[0]
			// The first stream has lost a little of its weight by then.
			if got, known := a.firstToken(true); !known || (got-c.want).Abs() > ms {
				t.Errorf("the time to first token is %v, %v, want %v", got, known, c.want)
			}
			if got, known := a.firstToken(false); known {
				t.Errorf("the time to first token of a document is %v, want none", got)
			}
			n.down("a", "b")
			n.ask(t, chatStream).check(t, c.order, "502 RZ-AI-005")
		})
	}
}

// TestLatencyOfAHangingCandidate: an attempt that its deadline has ended without a first
// token counts with the time it took, where that is longer than the average of its
// candidate, and for requests of its own kind (docs/architecture/06-ai-llm-gateway.md
// "Model routing"). Nothing else that ends an attempt counts.
func TestLatencyOfAHangingCandidate(t *testing.T) {
	const ms = time.Millisecond
	hangs := func(after time.Duration) answer {
		return answer{after: after, lost: &modelcall.Failure{Class: dialect.FailurePreContent, TimedOut: true}}
	}
	streamed := func(w answer) answer {
		w.header = http.Header{"Content-Type": {"text/event-stream"}}
		return w
	}
	for _, c := range []struct {
		name string
		// of is the candidate whose attempt ends like that. The averages are 150 ms at a
		// and 200 ms at b, for documents and for streams, and nobody knows c.
		of  string
		end answer
		// whole and stream are the orders for a document and for a stream afterwards.
		whole, stream string
	}{
		{name: "longer than the average", of: "a", end: hangs(time.Second), whole: "b a c", stream: "a b c"},
		{name: "a stream", of: "a", end: streamed(hangs(time.Second)), whole: "a b c", stream: "b a c"},
		{name: "shorter than the average", of: "b", end: hangs(10 * ms), whole: "a b c", stream: "a b c"},
		{name: "a candidate that nobody knows stays last", of: "c", end: hangs(10 * ms), whole: "a b c", stream: "a b c"},
		{
			name: "a credential that does not come in time", of: "a", whole: "b a c", stream: "a b c",
			end: answer{after: time.Second, lost: &modelcall.Failure{Class: dialect.FailureCredential, TimedOut: true}},
		},
		{
			name: "a stream that stalls before its first content", of: "a", whole: "a b c", stream: "b a c",
			end: func() answer { w := events(chatOpens); w.after, w.stalls = time.Second, true; return w }(),
		},
		{
			name: "a stream that stalls behind its first content", of: "a", whole: "a b c", stream: "a b c",
			end: func() answer { w := events(chatOpens, chatContent); w.after, w.stalls = time.Second, true; return w }(),
		},
		{name: "a connection that fails late", of: "a", end: answer{after: time.Second, lost: &modelcall.Failure{Class: dialect.FailureConnect}}, whole: "a b c", stream: "a b c"},
		{name: "an error that comes late", of: "a", end: answer{after: time.Second, status: http.StatusInternalServerError}, whole: "a b c", stream: "a b c"},
		{name: "a client that leaves", of: "a", end: answer{after: time.Second, leaves: true}, whole: "a b c", stream: "a b c"},
	} {
		t.Run(c.name, func(t *testing.T) {
			n := newNode(aimodel(t, v1alpha1.AIModelSpec{Strategy: latency}, named("a", "b", "c")...))
			// The Node holds each answer to its end, so one that fails there goes to the next
			// candidate.
			n.state.rand, n.buffered = lowest, true
			for name, d := range map[string]time.Duration{"a": 150 * ms, "b": 200 * ms} {
				w := events(chatOpens, chatContent, chatStops, chatUsage, chatDone)
				w.after = d
				n.only(t, name, w)
				n.only(t, name, answer{after: d})
			}
			n.only(t, c.of, c.end)
			n.down("a", "b", "c")
			n.ask(t, chat).check(t, c.whole, "502 RZ-AI-005")
			n.ask(t, chatStream).check(t, c.stream, "502 RZ-AI-005")
		})
	}
}

// TestLatencyAfterALongPause: what a candidate does counts for more than all that it
// did hours ago.
func TestLatencyAfterALongPause(t *testing.T) {
	n := newNode(aimodel(t, v1alpha1.AIModelSpec{Strategy: latency}, named("a", "b")...))
	n.state.rand = lowest
	for range 100 {
		n.only(t, "a", answer{after: 100 * time.Millisecond})
		n.only(t, "b", answer{after: 200 * time.Millisecond})
	}
	n.ask(t, chat).check(t, "a", "a")
	// At once, a single slow answer among a hundred is an outlier.
	n.only(t, "a", answer{after: time.Second})
	n.ask(t, chat).check(t, "a", "a")
	n.clk.Advance(3 * time.Hour)
	n.ask(t, chat).check(t, "a", "a")
	n.only(t, "a", answer{after: time.Second})
	n.ask(t, chat).check(t, "b", "b")
}

// TestLatencyExplores: 5% of the first picks go to a candidate that is not the
// fastest, which is how the Node learns that it has become so.
func TestLatencyExplores(t *testing.T) {
	measured := func(t *testing.T) *node {
		n := newNode(aimodel(t, v1alpha1.AIModelSpec{Strategy: latency}, named("a", "b", "c")...))
		n.only(t, "a", answer{after: 300 * time.Millisecond})
		n.only(t, "b", answer{after: 100 * time.Millisecond})
		return n
	}
	t.Run("the share of the first picks", func(t *testing.T) {
		checkShares(t, measured(t).firsts(t, draws), map[string]float64{"a": 0.025, "b": 0.95, "c": 0.025})
	})
	t.Run("the share before anything is measured", func(t *testing.T) {
		n := newNode(aimodel(t, v1alpha1.AIModelSpec{Strategy: latency}, named("a", "b", "c")...))
		checkShares(t, n.firsts(t, draws), map[string]float64{"a": 0.95, "b": 0.025, "c": 0.025})
	})
	t.Run("nobody whose breaker is open", func(t *testing.T) {
		n := measured(t)
		n.open["c"] = true
		checkShares(t, n.firsts(t, draws), map[string]float64{"a": 0.05, "b": 0.95})
	})
	t.Run("nobody that cools", func(t *testing.T) {
		n := measured(t)
		n.only(t, "b", status(http.StatusTooManyRequests, ""))
		checkShares(t, n.firsts(t, draws), map[string]float64{"a": 0.95, "c": 0.05})
	})
	t.Run("once, whatever the first pick cannot take", func(t *testing.T) {
		n := measured(t)
		checkShares(t, n.firsts(t, draws, "b"), map[string]float64{"a": 0.975, "c": 0.025})
	})
	t.Run("the first pick alone", func(t *testing.T) {
		n := measured(t)
		n.down("a", "b", "c")
		n.state.rand = highest
		n.ask(t, chat).check(t, "c b a", "502 RZ-AI-005")
	})
	t.Run("a candidate that has become the fastest", func(t *testing.T) {
		n := measured(t)
		n.answers["a"] = []answer{{after: 10 * time.Millisecond}}
		n.answers["b"] = []answer{{after: 100 * time.Millisecond}}
		n.answers["c"] = []answer{{after: 200 * time.Millisecond}}
		for range 2000 {
			n.ask(t, chat)
			n.clk.Advance(time.Second)
		}
		checkShares(t, n.firsts(t, draws), map[string]float64{"a": 0.95, "b": 0.025, "c": 0.025})
	})
}

// TestAverage: each duration has lost half of its weight after every halfLife.
func TestAverage(t *testing.T) {
	const ms = time.Millisecond
	type sample struct {
		at, took time.Duration
	}
	for _, c := range []struct {
		name    string
		samples []sample
		want    time.Duration
	}{
		{"one", []sample{{0, 100 * ms}}, 100 * ms},
		{"two at once", []sample{{0, 100 * ms}, {0, 300 * ms}}, 200 * ms},
		{"the older one after one half-life", []sample{{0, 100 * ms}, {halfLife, 400 * ms}}, 300 * ms},
		{"the older one after two", []sample{{0, 100 * ms}, {2 * halfLife, 600 * ms}}, 500 * ms},
		{"three, one half-life apart", []sample{{0, 400 * ms}, {halfLife, 200 * ms}, {2 * halfLife, 100 * ms}}, 300 * ms * 4 / 7},
		{"many, and one after a long time", append(slicesOf(1000, sample{0, 100 * ms}), sample{100 * halfLife, 900 * ms}), 900 * ms},
		{"one that was measured before the last one", []sample{{halfLife, 100 * ms}, {0, 300 * ms}}, 200 * ms},
		{"a clock that went back", []sample{{halfLife, -ms}}, 0},
	} {
		t.Run(c.name, func(t *testing.T) {
			var a average
			if d, ok := a.value(); ok {
				t.Errorf("value() = %s before anything was measured", d)
			}
			for _, s := range c.samples {
				a.add(s.took, start().Add(s.at))
			}
			if got, ok := a.value(); !ok || (got-c.want).Abs() > time.Microsecond {
				t.Errorf("value() = %s, %v, want %s", got, ok, c.want)
			}
		})
	}
}

// slicesOf returns n times v.
func slicesOf[T any](n int, v T) []T {
	out := make([]T, n)
	for i := range out {
		out[i] = v
	}
	return out
}

// TestCost: the strategy cost goes by what E tokens of input and C of output cost.
func TestCost(t *testing.T) {
	for _, c := range []struct {
		name string
		// a, b and c are the prices for a million tokens of input and of output.
		a, b, c [2]string
		input   int64
		output  *int64
		want    string
	}{
		{"the cheapest first", [2]string{"3", "15"}, [2]string{"1", "2"}, [2]string{"2", "4"}, 1000, ptr(int64(1000)), "b c a"},
		{"a long prompt", [2]string{"1", "100"}, [2]string{"10", "1"}, [2]string{"20", "100"}, 100_000, ptr(int64(10)), "a b c"},
		{"a long answer", [2]string{"1", "100"}, [2]string{"10", "1"}, [2]string{"20", "100"}, 10, ptr(int64(100_000)), "b a c"},
		{"equal costs keep the order of the list", [2]string{"5", "5"}, [2]string{"1", "2"}, [2]string{"2", "1"}, 1000, ptr(int64(1000)), "b c a"},
		{"a cost of nothing", [2]string{"1", "1"}, [2]string{"0", "0"}, [2]string{"0.000001", "0"}, 1, ptr(int64(1)), "b c a"},
		{"one without a price comes last", [2]string{}, [2]string{"100", "100"}, [2]string{"1", "1"}, 1000, ptr(int64(1000)), "c b a"},
		{"those without a price keep the order of the list", [2]string{}, [2]string{}, [2]string{"1", "1"}, 1000, ptr(int64(1000)), "c a b"},
		{"no price at all", [2]string{}, [2]string{}, [2]string{}, 1000, ptr(int64(1000)), "a b c"},
		{"no cap, so the input alone", [2]string{"3", "1"}, [2]string{"2", "9"}, [2]string{"1", "100"}, 1000, nil, "c b a"},
	} {
		t.Run(c.name, func(t *testing.T) {
			n := newNode(aimodel(t, v1alpha1.AIModelSpec{Strategy: cost},
				candidate{name: "a", input: c.a[0], output: c.a[1]}, candidate{name: "b", input: c.b[0], output: c.b[1]}, candidate{name: "c", input: c.c[0], output: c.c[1]}))
			n.down("a", "b", "c")
			n.send(t, modelcalltest.Request{Body: chat, Input: c.input, Output: c.output}, nil).check(t, c.want, "502 RZ-AI-005")
		})
	}
}

// TestPassedOver: a candidate whose circuit breaker is open, or that cools, is passed
// over when its turn comes, and gets one later in the request if that has ended.
func TestPassedOver(t *testing.T) {
	const wait = 10 * time.Second
	cooled := status(http.StatusTooManyRequests, "", "Retry-After", "10")
	for _, strategy := range []v1alpha1.AIModelStrategy{fallback, weighted, latency, cost} {
		t.Run(string(strategy), func(t *testing.T) {
			for _, c := range []struct {
				name          string
				open, cool    []string
				fails         answer
				asked, client string
			}{
				{name: "an open breaker", open: []string{"a"}, asked: "b", client: "b"},
				{name: "a cooldown", cool: []string{"a"}, asked: "b", client: "b"},
				{name: "one of each", open: []string{"a"}, cool: []string{"b"}, asked: "c", client: "c"},
				{name: "all breakers are open", open: []string{"a", "b", "c"}, client: "503 RZ-AI-004"},
				{name: "all cool", cool: []string{"a", "b", "c"}, client: "503 RZ-AI-004"},
				{name: "the rest after a failure", open: []string{"a"}, cool: []string{"c"}, fails: lost(dialect.FailurePreContent), asked: "b", client: "502 RZ-AI-005"},
				{
					name: "a cooldown that ends in the middle of the request", cool: []string{"a"},
					fails: answer{after: wait, lost: &modelcall.Failure{Class: dialect.FailurePreContent}}, asked: "b a", client: "a",
				},
			} {
				t.Run(c.name, func(t *testing.T) {
					n := newNode(aimodel(t, v1alpha1.AIModelSpec{Strategy: strategy}, named("a", "b", "c")...))
					n.state.rand = lowest
					for _, name := range c.cool {
						n.only(t, name, cooled)
					}
					for _, name := range c.open {
						n.open[name] = true
					}
					if c.fails.lost != nil {
						n.answers["b"] = []answer{c.fails}
					}
					n.ask(t, chat).check(t, c.asked, c.client)
				})
			}
			t.Run("a breaker that closes in the middle of the request", func(t *testing.T) {
				n := newNode(aimodel(t, v1alpha1.AIModelSpec{Strategy: strategy}, named("a", "b", "c")...))
				n.state.rand = lowest
				n.open["a"] = true
				n.answers["b"] = []answer{{lost: &modelcall.Failure{Class: dialect.FailurePreContent}, meanwhile: func() { delete(n.open, "a") }}}
				n.ask(t, chat).check(t, "b a", "a")
			})
			t.Run("a breaker that opens in the middle of the request", func(t *testing.T) {
				n := newNode(aimodel(t, v1alpha1.AIModelSpec{Strategy: strategy}, named("a", "b", "c")...))
				n.state.rand = lowest
				n.answers["a"] = []answer{{lost: &modelcall.Failure{Class: dialect.FailurePreContent}, meanwhile: func() { n.open["b"] = true }}}
				n.ask(t, chat).check(t, "a c", "c")
			})
		})
	}
}
