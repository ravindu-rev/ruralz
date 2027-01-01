// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package semanticcache

import (
	"errors"
	"maps"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/ravindu-rev/ruralz/internal/ai"
	"github.com/ravindu-rev/ruralz/internal/ai/dialect"
	"github.com/ravindu-rev/ruralz/internal/ai/modelcall"
	"github.com/ravindu-rev/ruralz/internal/ai/modelcall/modelcalltest"
	"github.com/ravindu-rev/ruralz/internal/ai/usage"
	"github.com/ravindu-rev/ruralz/internal/filter"
	"github.com/ravindu-rev/ruralz/internal/filter/filtertest"
	"github.com/ravindu-rev/ruralz/internal/phase"
	"github.com/ravindu-rev/ruralz/internal/statestore"
	"github.com/ravindu-rev/ruralz/internal/statestore/statestoretest"
	"github.com/ravindu-rev/ruralz/pkg/config/v1alpha1"
)

// refused is an attempt that its provider refused for the content policy, and overloaded
// one that it did not answer.
func refused() modelcall.End {
	return modelcall.End{Settlement: usage.SettlementFailed, Failure: &modelcall.Failure{Class: dialect.FailureContentPolicy, Status: http.StatusBadRequest}}
}

func overloaded() modelcall.End {
	return modelcall.End{Settlement: usage.SettlementFailed, Failure: &modelcall.Failure{Class: dialect.FailureServer, Status: http.StatusServiceUnavailable}}
}

// stopped is an attempt that the provider answered, and ended for the reason.
func stopped(s dialect.Stop) modelcall.End {
	return modelcall.End{Settlement: usage.SettlementReported, Usage: ai.Usage{Input: 3, Output: 2}, Stop: s}
}

// decided is a decision of a guardrail.
func decided(p phase.Phase, action usage.GuardrailAction) []usage.Guardrail {
	return []usage.Guardrail{{Policy: "pii", Phase: p, Action: action}}
}

// TestStored: the entry of a miss is the answer as its client got it, with what it used
// and cost, for the ttl of the AIModel, and it is as old as the answer.
func TestStored(t *testing.T) {
	paris := facade().doc("Paris.")
	priced := statestore.SemanticEntry{Usage: ai.Usage{Input: 3, Output: 2}, Cost: 26, Currency: "USD"}
	for _, c := range []struct {
		name      string
		rewritten bool
		stream    bool
		end       ending
		// want is the document, paris for "", and entry what else there is, priced for
		// the zero value.
		want  string
		entry *statestore.SemanticEntry
	}{
		{name: "a document", end: ending{doc: paris}},
		{name: "a stream", stream: true, end: ending{doc: paris}},
		{name: "a document with white space", end: ending{wire: "\n" + strings.ReplaceAll(paris, ",", " ,\n\t")}},
		{name: "an answer at the cap on its output", end: ending{doc: strings.Replace(paris, `"stop"`, `"length"`, 1), end: stopped(dialect.StopLength)}, want: strings.Replace(paris, `"stop"`, `"length"`, 1)},
		{name: "an answer that a guardrail has redacted", end: ending{wire: facade().doc("[REDACTED]"), decided: decided(phase.OnResponse, usage.GuardrailRedact)}, want: facade().doc("[REDACTED]")},
		{name: "an answer that a guardrail has flagged", end: ending{doc: paris, decided: decided(phase.OnResponse, usage.GuardrailFlag)}},
		{name: "a stream that no moderation detector has read", stream: true, end: ending{doc: paris, decided: decided(phase.OnChunk, usage.GuardrailSkip)}},
		{name: "the answer to a request that a guardrail has redacted", end: ending{doc: paris, decided: decided(phase.OnRequestBody, usage.GuardrailRedact)}},
		{name: "what the provider wrote, on a Route that rewrites it", rewritten: true, end: ending{leg: paris, wire: `<answer>Paris.</answer>`}},
		{name: "the answer of another candidate after a refusal", end: ending{doc: paris, before: []modelcall.End{refused()}}},
		{name: "the answer of another try", end: ending{doc: paris, before: []modelcall.End{overloaded(), overloaded()}}},
		{
			name: "an answer whose usage was not reported", end: ending{doc: paris, end: modelcall.End{Settlement: usage.SettlementNoneReported, Usage: ai.Usage{Input: 3}}},
			entry: &statestore.SemanticEntry{},
		},
	} {
		t.Run(c.name, func(t *testing.T) {
			fx := newFixture(t, Options{})
			r := facade().request(france, c.stream)
			r.Options.Rewritten = c.rewritten
			fx.embedder.means(france, statestoretest.Embedding("france", dimensions))
			tr := fx.begin(t, fx.build(t, config()), r)
			if n := tr.Budget.Reserved - tr.before; n != 4*dimensions {
				t.Errorf("%d bytes are reserved while the model writes, want those of the vector", n)
			}
			// The model takes its time, and so does the queue.
			fx.clk.Advance(3 * time.Second)
			ended := fx.clk.Now()
			tr.answer(t, c.end)
			fx.clk.Advance(time.Second)
			stored := fx.flush(t)
			if len(stored) != 1 {
				t.Fatalf("%d entries are stored, want 1; skipped %v", len(stored), fx.route.skipped())
			}
			s := stored[0]
			want, entry := c.want, priced
			if want == "" {
				want = paris
			}
			if c.entry != nil {
				entry = *c.entry
			}
			if got := string(s.Entry.Completion); !sameJSON(t, got, want) {
				t.Errorf("the entry is\n%s\nwant\n%s", got, want)
			}
			if s.Entry.Usage != entry.Usage || s.Entry.Cost != entry.Cost || s.Entry.Currency != entry.Currency {
				t.Errorf("the entry has %+v, %d %s, want %+v, %d %s", s.Entry.Usage, s.Entry.Cost, s.Entry.Currency, entry.Usage, entry.Cost, entry.Currency)
			}
			if s.TTL != ttl || !s.Received.Equal(ended) || s.Outcome != statestore.SemanticStored {
				t.Errorf("the entry is one of %v for %v, %v, want one of %v for %v", s.Received, s.TTL, s.Outcome, ended, ttl)
			}
			if got := fx.route.skipped(); len(got) != 0 {
				t.Errorf("the Route counts the skipped stores %v, want none", got)
			}
		})
	}
}

// TestNotStored: an answer that no client should get again, or that the cache has no
// room for, is counted once with the reason, and the debug log has that too. The
// questions after it are misses.
func TestNotStored(t *testing.T) {
	paris := facade().doc("Paris.")
	long := facade().doc(strings.Repeat("Paris. ", statestore.MaxSemanticCompletion/7))
	for _, c := range []struct {
		name      string
		rewritten bool
		stream    bool
		prepare   func(*fixture)
		// room is what limits.maxBufferedBytes leaves for the copy of the answer.
		room int64
		end  ending
		want string
	}{
		{name: "an error of the provider", end: ending{doc: paris, end: overloaded(), status: http.StatusBadGateway}, want: "error"},
		{name: "an error of the provider that a Policy has put into words", end: ending{doc: paris, end: overloaded(), own: true}, want: "error"},
		{name: "a request that no model could be asked for", end: ending{doc: paris, untried: true, own: true, status: http.StatusServiceUnavailable, code: "RZ-UP-005"}, want: "error"},
		{name: "an answer in whose place the client got an error", end: ending{doc: paris, own: true, status: http.StatusBadGateway, code: "RZ-RT-012"}, want: "error"},
		{name: "an answer that ended with an error", end: ending{doc: paris, end: stopped(dialect.StopError)}, want: "error"},
		{name: "one that ended for a reason nobody knows", end: ending{doc: paris, end: stopped(dialect.StopOther)}, want: "error"},
		{name: "an answer that breaks the rules of its API", end: ending{wire: `{"id":"c1"}`}, want: "error"},
		{name: "a stream that reports an error", stream: true, end: ending{wire: `data: {"error":{"message":"overloaded"}}` + "\n\n"}, want: "error"},

		{name: "a client that left before the answer", end: ending{doc: paris, gone: true}, want: "truncated"},
		{name: "a client that left before any attempt", end: ending{doc: paris, untried: true, gone: true}, want: "truncated"},
		{name: "a client that left in the middle", stream: true, end: ending{doc: paris, cut: 60}, want: "truncated"},
		{name: "a client that left in the middle, on a Route that rewrites the answer", rewritten: true, end: ending{leg: paris, wire: `<answer>Paris.</answer>`, cut: 8}, want: "truncated"},
		{name: "a turn that the model has only paused", end: ending{doc: paris, end: stopped(dialect.StopPause)}, want: "truncated"},

		{name: "an answer that a guardrail has blocked", end: ending{doc: paris, status: http.StatusForbidden, decided: decided(phase.OnResponse, usage.GuardrailBlock)}, want: "blocked"},
		{name: "a stream that a guardrail has ended", stream: true, end: ending{doc: paris, decided: decided(phase.OnChunk, usage.GuardrailBlock)}, want: "blocked"},
		{name: "a redacted answer on a Route that rewrites it", rewritten: true, end: ending{leg: paris, wire: "[REDACTED]", decided: decided(phase.OnChunk, usage.GuardrailRedact)}, want: "blocked"},
		{name: "an answer in whose place a Policy has put its own", end: ending{doc: paris, own: true}, want: "blocked"},
		{name: "one on a Route that rewrites answers", rewritten: true, end: ending{leg: paris, wire: `<answer>Paris.</answer>`, own: true}, want: "blocked"},
		{name: "an answer that a Policy refuses with a status of its own", end: ending{doc: paris, own: true, status: http.StatusForbidden}, want: "blocked"},
		{name: "a request that a later Policy has answered", end: ending{doc: paris, untried: true, own: true}, want: "blocked"},
		{name: "a request that a later Policy has refused", end: ending{doc: paris, untried: true, own: true, status: http.StatusForbidden}, want: "blocked"},
		{name: "a refusal of the provider with an error status", end: ending{doc: paris, end: refused(), status: http.StatusBadRequest}, want: "blocked"},
		{name: "a refusal before another candidate that failed", end: ending{doc: paris, before: []modelcall.End{refused()}, end: overloaded(), status: http.StatusBadRequest}, want: "blocked"},
		{name: "an answer that ends for the content policy", end: ending{doc: paris, end: stopped(dialect.StopPolicy)}, want: "blocked"},
		{name: "one that ends for a guardrail of the provider", end: ending{doc: paris, end: stopped(dialect.StopGuardrail)}, want: "blocked"},

		{name: "an answer over the limit of an entry", end: ending{doc: long}, want: "size_limit"},
		{name: "a stream over it", stream: true, end: ending{doc: long}, want: "size_limit"},
		{name: "a buffer budget without room for the copy", room: 1, end: ending{doc: paris}, want: "buffer_budget"},
		{name: "one without room for the replay that is tried", room: 3 << 10, end: ending{doc: paris}, want: "buffer_budget"},
		{name: "a State Store without memory for it", prepare: func(fx *fixture) { fx.store.full = true }, end: ending{doc: paris}, want: "memory"},
		{name: "a full queue", prepare: func(fx *fixture) { fx.queue.full = true }, end: ending{doc: paris}, want: "queue_full"},
	} {
		t.Run(c.name, func(t *testing.T) {
			fx := newFixture(t, Options{})
			if c.prepare != nil {
				c.prepare(fx)
			}
			r := facade().request(france, c.stream)
			r.Options.Rewritten = c.rewritten
			flt := fx.build(t, config())
			tr := fx.begin(t, flt, r)
			if c.room > 0 {
				tr.Budget.Limit = tr.Budget.Reserved + c.room
			}
			fx.log.lines(t)
			tr.answer(t, c.end)
			if got, want := fx.route.skipped(), map[string]uint64{c.want: 1}; !maps.Equal(got, want) {
				t.Errorf("the Route counts the skipped stores %v, want %v", got, want)
			}
			if lines := fx.log.lines(t); len(lines) != 1 || lines[0]["reason"] != c.want || lines[0]["policy"] != "answers" {
				t.Errorf("the debug log has %v, want one line with the reason", lines)
			}
			if stored := fx.flush(t); len(stored) != 0 {
				t.Errorf("%d answers are stored", len(stored))
			}
			if got := fx.begin(t, flt, facade().request(france, false)).verdict(); got != "miss" {
				t.Errorf("the next question: %s, want a miss", got)
			}
		})
	}
}

// TestBrokenToolInput: an answer whose tool has got an input that ends too early, as one
// at the cap on its output may, is no document, so nobody else gets it.
func TestBrokenToolInput(t *testing.T) {
	for _, a := range apis() {
		if a.dialect != v1alpha1.AIDialectAnthropic && a.dialect != v1alpha1.AIDialectBedrock {
			continue
		}
		for name, c := range map[string]struct {
			input string
			want  map[string]uint64
		}{
			"a brace":             {`{`, map[string]uint64{"error": 1}},
			"a bracket":           {`[`, map[string]uint64{"error": 1}},
			"a brace and a space": {`{ `, map[string]uint64{"error": 1}},
			"a cut string":        {`{\"city\":\"Por`, map[string]uint64{"error": 1}},
			"half a character":    {`{\"city\":\"\ud83d`, map[string]uint64{"error": 1}},
			"a whole input":       {`{\"city\":\"Porto\"}`, map[string]uint64{}},
		} {
			t.Run(a.name+", "+name, func(t *testing.T) {
				fx := newFixture(t, Options{})
				flt := fx.build(t, config())
				tr := fx.begin(t, flt, a.request(france, true))
				tr.answer(t, ending{wire: toolInput(t, tr.Format().API, c.input), end: stopped(dialect.StopLength)})
				if stored, got := fx.flush(t), fx.route.skipped(); !maps.Equal(got, c.want) || len(stored) != 1-len(c.want) {
					t.Errorf("%d answers are stored and %v skipped, want %v", len(stored), got, c.want)
				}
			})
		}
	}
}

// TestLengthOfAnEntry: an answer may be as long as an entry can be, without the white
// space between its values, and no byte longer.
func TestLengthOfAnEntry(t *testing.T) {
	empty := len(facade().doc(""))
	for _, c := range []struct {
		name string
		n    int
		want map[string]uint64
	}{
		{"at the limit", statestore.MaxSemanticCompletion, map[string]uint64{}},
		{"one byte over it", statestore.MaxSemanticCompletion + 1, map[string]uint64{"size_limit": 1}},
	} {
		doc := facade().doc(strings.Repeat("a", c.n-empty))
		for _, wire := range []string{doc, "  " + strings.Replace(doc, `,"usage"`, "\n\t,\n\t\"usage\" ", 1)} {
			fx := newFixture(t, Options{})
			flt := fx.build(t, config())
			tr := fx.begin(t, flt, facade().request(france, false))
			tr.answer(t, ending{wire: wire})
			stored := fx.flush(t)
			if got := fx.route.skipped(); !maps.Equal(got, c.want) || len(stored) != 1-len(c.want) {
				t.Fatalf("%s: %d entries, skipped %v, want %v", c.name, len(stored), got, c.want)
			}
			if len(stored) > 0 {
				if len(stored[0].Entry.Completion) != c.n {
					t.Errorf("%s: the entry has %d bytes", c.name, len(stored[0].Entry.Completion))
				}
				for _, stream := range []bool{false, true} {
					x := fx.begin(t, flt, facade().request(france, stream))
					x.hit(t)
					x.end(t)
				}
			}
		}
	}
}

// TestNoStreamForm: an answer with an event that limits.maxChunkBytes does not let a
// stream have is not stored, since a client may ask for a stream of it.
func TestNoStreamForm(t *testing.T) {
	call := strings.Replace(facade().doc(""), `"content":""`,
		`"content":null,"tool_calls":[{"id":"c","type":"function","function":{"name":"f","arguments":"`+strings.Repeat("a", 1<<10)+`"}}]`, 1)
	for limit, want := range map[int64]map[string]uint64{1 << 10: {"size_limit": 1}, 1 << 12: {}} {
		fx := newFixture(t, Options{})
		r := facade().request(france, false)
		r.Options.Limits = modelcalltest.Limits()
		r.Options.Limits.Chunk = limit
		tr := fx.begin(t, fx.build(t, config()), r)
		tr.answer(t, ending{wire: call, end: stopped(dialect.StopTool)})
		if stored, got := fx.flush(t), fx.route.skipped(); len(stored) != 1-len(want) || !maps.Equal(got, want) {
			t.Errorf("events of at most %d bytes: %d entries, skipped %v, want %v", limit, len(stored), got, want)
		}
	}
}

// TestCaps: a store that the State Store stops at a cap counts as skipped once it has
// said so. One that fails there, or comes too late, does not: neither is a decision of
// the cache.
func TestCaps(t *testing.T) {
	fx := newFixture(t, Options{})
	fx.store.Semantic = statestoretest.NewSemanticModel(statestore.Limits{SemanticPartitionEntries: 1})
	flt := fx.build(t, config())
	fx.learn(t, flt, facade(), france, "Paris.")
	ask := func(question string) {
		fx.begin(t, flt, facade().request(question, false)).answer(t, ending{doc: facade().doc("Madrid.")})
	}
	ask("What is the capital of Spain?")
	if got := fx.route.skipped(); len(got) != 0 {
		t.Errorf("before the State Store has said anything %v is counted", got)
	}
	if stored := fx.flush(t); len(stored) != 1 || !stored[0].Outcome.AtCap() {
		t.Fatalf("stored %v, want one at a cap", stored)
	}
	if got, want := fx.route.skipped(), map[string]uint64{"cap": 1}; !maps.Equal(got, want) {
		t.Errorf("the Route counts %v, want %v", got, want)
	}
	ask("What is the capital of Italy?")
	fx.clk.Advance(ttl)
	if stored := fx.flush(t); len(stored) != 1 || stored[0].Outcome != statestore.SemanticLate {
		t.Fatalf("stored %v, want one that is late", stored)
	}
	ask("What is the capital of Greece?")
	fx.store.Semantic = nil
	fx.flush(t)
	if got, want := fx.route.skipped(), map[string]uint64{"cap": 1}; !maps.Equal(got, want) {
		t.Errorf("the Route counts %v after a late store and a failed one, want %v", got, want)
	}
}

// TestEntryIsItsOwn: the queue has an entry for longer than the request lives, whose
// memory another request takes over.
func TestEntryIsItsOwn(t *testing.T) {
	fx := newFixture(t, Options{})
	flt := fx.build(t, config())
	questions := []string{france, "What is the capital of Spain?", "What is the capital of Italy?"}
	for _, q := range questions {
		fx.begin(t, flt, facade().request(q, false)).answer(t, ending{doc: facade().doc("The answer to: " + q)})
	}
	stored := fx.flush(t)
	if len(stored) != len(questions) {
		t.Fatalf("%d entries, want %d", len(stored), len(questions))
	}
	for i, q := range questions {
		if !strings.Contains(string(stored[i].Entry.Completion), q) {
			t.Errorf("the entry of %q is %s", q, stored[i].Entry.Completion)
		}
		x := fx.begin(t, flt, facade().request(q, false))
		if body := string(x.hit(t).Body); !strings.Contains(body, q) {
			t.Errorf("the answer to %q is %s", q, body)
		}
		x.end(t)
	}
}

// TestNoResponsePhase: a request that ends before onResponse, or whose response the cache
// has no copy of, stores nothing and gives everything back.
func TestNoResponsePhase(t *testing.T) {
	fx := newFixture(t, Options{})
	flt := fx.build(t, config())
	tr := fx.begin(t, flt, facade().request(france, false))
	tr.FinalV = filter.Final{Status: http.StatusTooManyRequests}
	tr.end(t)
	if got, want := fx.route.skipped(), map[string]uint64{"error": 1}; !maps.Equal(got, want) {
		t.Errorf("the Route counts %v, want %v", got, want)
	}
	// A Policy that has seen nothing of a request has nothing to finish.
	x := &filtertest.Exchange{}
	if flt.Finish(t.Context(), x); x.State != nil || x.Budget.Reserved != 0 {
		t.Errorf("Finish leaves %v and %d bytes", x.State, x.Budget.Reserved)
	}
}

// TestUnmade: what keeps an answer from being a document, or a stream, is the reason
// that is counted.
func TestUnmade(t *testing.T) {
	if got := unmade(errors.New("a fault")); got != unmade(dialect.ErrMalformed) {
		t.Errorf("an error that nobody knows counts as %d, want the one of an answer that breaks the rules", got)
	}
}
