// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package semanticcache

import (
	"context"
	"errors"
	"maps"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/ravindu-rev/ruralz/internal/ai/modelcall/modelcalltest"
	"github.com/ravindu-rev/ruralz/internal/ai/usage"
	"github.com/ravindu-rev/ruralz/internal/errcode"
	"github.com/ravindu-rev/ruralz/internal/filter"
	"github.com/ravindu-rev/ruralz/internal/filter/filtertest"
	"github.com/ravindu-rev/ruralz/internal/statestore"
	"github.com/ravindu-rev/ruralz/internal/statestore/statestoretest"
)

// directed returns the request that asks the question with these lines of Cache-Control.
func directed(question string, lines ...string) modelcalltest.Request {
	r := facade().request(question, false)
	r.Header = http.Header{"Content-Type": {"application/json"}, "Cache-Control": lines}
	return r
}

// refuse ends a request that the Policy has refused, as the data plane does.
func (tr *trip) refuse(tb testing.TB) {
	tb.Helper()
	r := tr.result.Response
	if tr.result.Outcome != filter.Respond || r == nil {
		tb.Fatalf("the Policy says %s, want an error", tr.verdict())
	}
	tr.Msg = &filtertest.Message{Code: r.Status, Gen: true}
	tr.FinalV = filter.Final{Status: r.Status, Code: r.Code, Committed: true}
	tr.end(tb)
}

// TestCacheControl: a client says with the Cache-Control of its request how old an answer
// of the cache may be and for how long it must live yet, that a model is to answer anew,
// and that nothing of the request is to be stored, by the rules of the Response Cache.
// The entry here is 10 minutes old and lives for an hour. Whatever a client asks for, the
// answer to it lives for as long as the AIModel says.
func TestCacheControl(t *testing.T) {
	const age = 10 * time.Minute
	for _, c := range []struct {
		name  string
		lines []string
		want  string
	}{
		{"nothing", nil, "hit"},
		{"an empty field", []string{""}, "hit"},
		{"an age that the entry has", []string{"max-age=600"}, "hit"},
		{"a lower one", []string{"max-age=599"}, "miss"},
		{"a time that the entry lives yet", []string{"min-fresh=3000"}, "hit"},
		{"a longer one", []string{"min-fresh=3001"}, "miss"},
		{"both", []string{"max-age=600, min-fresh=3000"}, "hit"},
		{"both, and the entry is too old", []string{"max-age=599, min-fresh=3000"}, "miss"},
		{"both, and it lives too short", []string{"max-age=600, min-fresh=3001"}, "miss"},
		{"an age over the ttl", []string{"max-age=99999999999"}, "hit"},
		{"stale answers", []string{"max-stale"}, "hit"},
		{"stale answers of some age", []string{"max-stale=60, stale-if-error=60"}, "hit"},
		{"directives for others", []string{"no-transform, private, must-revalidate, s-maxage=0, greeting=\"no-cache\""}, "hit"},
		{"an age that is no number", []string{"max-age=x"}, "hit"},
		{"an age without a number", []string{"max-age"}, "hit"},
		{"two ages", []string{"max-age=1, max-age=2"}, "hit"},
		{"a time that is no number", []string{"min-fresh=-1"}, "hit"},

		{"a new answer", []string{"no-cache"}, "miss no_cache"},
		{"one in capitals", []string{"NO-CACHE"}, "miss no_cache"},
		{"one in the second line", []string{"max-age=600", "no-transform, no-cache"}, "miss no_cache"},
		{"one with an argument", []string{`no-cache="x-a"`}, "miss no_cache"},
		{"no age at all", []string{"max-age=0"}, "miss no_cache"},
		{"a time as long as the ttl", []string{"min-fresh=3600"}, "miss no_cache"},
		{"a longer one than that", []string{"min-fresh=99999999999"}, "miss no_cache"},

		{"nothing stored", []string{"no-store"}, "bypass no_store"},
		{"nothing stored, in the second line", []string{"max-age=600", "No-Store"}, "bypass no_store"},
		{"nothing stored and a new answer", []string{"no-cache, no-store"}, "bypass no_store"},
	} {
		t.Run(c.name, func(t *testing.T) {
			fx := newFixture(t, Options{})
			flt := fx.build(t, config())
			fx.learn(t, flt, facade(), france, "Paris.")
			fx.clk.Advance(age)
			calls, lookups := len(fx.embedder.calls), fx.store.lookups.Load()
			tr := fx.begin(t, flt, directed(france, c.lines...))
			if got := tr.verdict(); got != c.want {
				t.Fatalf("the Policy says %s, want %s", got, c.want)
			}
			embedded, looked := len(fx.embedder.calls)-calls, fx.store.lookups.Load()-lookups
			// next is what the next client gets who says nothing about caches.
			next := "Paris."
			switch result, reason, _ := strings.Cut(c.want, " "); result {
			case "hit":
				if got := tr.hit(t).Header["Cache-Status"]; !slices.Equal(got, []string{"ruralz;hit;ttl=3000"}) {
					t.Errorf("Cache-Status %q, want the 3,000 seconds that the entry has left", got)
				}
				tr.end(t)
			case "miss":
				if embedded != 1 || (looked == 0) != (reason != "") {
					t.Errorf("%d questions are embedded and %d lookups made, want a vector, and a lookup unless no entry would do", embedded, looked)
				}
				next = "Lutetia."
				tr.answer(t, ending{doc: facade().doc(next)})
				if stored := fx.flush(t); len(stored) != 1 || stored[0].TTL != ttl || stored[0].Outcome != statestore.SemanticStored {
					t.Errorf("stored %v, want the answer for the ttl of the AIModel", stored)
				}
			case "bypass":
				if embedded != 0 || looked != 0 {
					t.Errorf("%d questions are embedded and %d lookups made, want none", embedded, looked)
				}
				tr.answer(t, ending{doc: facade().doc("Lutetia.")})
				if stored := fx.flush(t); len(stored) != 0 {
					t.Errorf("%d answers are stored, want none", len(stored))
				}
			}
			if got := fx.route.skipped(); len(got) != 0 {
				t.Errorf("the Route counts the skipped stores %v, want none", got)
			}
			x := fx.begin(t, flt, facade().request(france, false))
			if body := string(x.hit(t).Body); !strings.Contains(body, next) {
				t.Errorf("the next client gets %s, want %s", body, next)
			}
			x.end(t)
		})
	}
}

// TestNoStaleAnswer: an entry past its ttl answers nobody, also not a client that takes
// stale answers.
func TestNoStaleAnswer(t *testing.T) {
	fx := newFixture(t, Options{})
	flt := fx.build(t, config())
	fx.learn(t, flt, facade(), france, "Paris.")
	fx.clk.Advance(ttl + time.Millisecond)
	for _, line := range []string{"max-stale", "max-stale=60", "stale-if-error=60", "max-age=7200"} {
		x := fx.begin(t, flt, directed(france, line))
		if got := x.verdict(); got != "miss" {
			t.Errorf("%s: %s, want a miss", line, got)
		}
		x.end(t)
	}
}

// TestNewAnswerFails: a client that asks for a new answer is told as any other where the
// question cannot be embedded, or the answer has no place in the State Store, for which
// nobody pays a provider.
func TestNewAnswerFails(t *testing.T) {
	for _, c := range []struct {
		name    string
		prepare func(*fixture)
		want    string
		paid    bool
	}{
		{"a provider that fails", func(fx *fixture) { fx.embedder.err = errcode.Wrap(CodeEmbedding, errors.New("no provider")) }, `bypass failure undecided "RZ-AI-014"`, true},
		{"a vector without a direction", func(fx *fixture) { fx.embedder.means(france, zeros()) }, `bypass failure undecided "RZ-AI-014"`, true},
		{"a State Store without vector search", func(fx *fixture) { fx.store.Semantic = nil }, `bypass failure undecided "RZ-STS-005"`, false},
		{"a State Store behind an open breaker", func(fx *fixture) { fx.store.hopeless = statestore.ErrBreakerOpen }, `bypass failure undecided "RZ-STS-003"`, false},
	} {
		t.Run(c.name, func(t *testing.T) {
			fx := newFixture(t, Options{})
			c.prepare(fx)
			tr := fx.begin(t, fx.build(t, config()), directed(france, "no-cache"))
			if got := tr.verdict(); got != c.want {
				t.Errorf("the Policy says %s, want %s", got, c.want)
			}
			if paid := len(fx.embedder.calls) > 0; paid != c.paid {
				t.Errorf("a provider is asked for a vector: %v, want %v", paid, c.paid)
			}
			tr.end(t)
		})
	}
}

// only is the Cache-Control of a client that wants no answer but one of the cache.
const only = "only-if-cached"

// refuses checks that the Policy ends the request with the error 504 of only-if-cached
// alone, with result in the usage record, and ends the request.
func (tr *trip) refuses(tb testing.TB, result string) {
	tb.Helper()
	want := filter.Response{Status: http.StatusGatewayTimeout, Code: CodeOnlyIfCached}
	if r := tr.result.Response; tr.result.Outcome != filter.Respond || r.Status != want.Status || r.Code != want.Code || r.Header != nil || r.Body != nil || r.Cached {
		tb.Errorf("the Policy answers %+v, want the error %+v alone", tr.result, want)
	}
	if tr.Call.Hit() != nil || tr.Call.Record().Cache != usage.CacheResult(result) {
		tb.Errorf("the usage record is %+v, want a %s", tr.Call.Record(), result)
	}
	tr.refuse(tb)
}

// TestOnlyIfCached: a client that wants no answer but one of the cache gets that, or the
// error 504 where the cache has none for it, whatever keeps the request from the cache. A
// request that ends so is counted as any other, and nothing of it is stored.
func TestOnlyIfCached(t *testing.T) {
	for _, c := range []struct {
		name     string
		question string
		lines    []string
		edit     func(*modelcalltest.Request)
		who      func(*modelcalltest.Exchange)
		want     string
		// embedded is how many questions a provider has embedded.
		embedded int
	}{
		{name: "an entry", lines: []string{only}, want: "hit", embedded: 1},
		{name: "one that is young enough", lines: []string{only + ", max-age=600"}, want: "hit", embedded: 1},
		{name: "another question", question: "What does it cost?", lines: []string{only}, want: "miss", embedded: 1},
		{name: "an entry that is too old", lines: []string{"max-age=599", "Only-If-Cached"}, want: "miss", embedded: 1},
		{name: "no entry that would do", lines: []string{only + ", no-cache"}, want: "miss no_cache"},
		{name: "no age at all", lines: []string{only + ", max-age=0"}, want: "miss no_cache"},
		{name: "nothing stored", lines: []string{only + ", no-store"}, want: "bypass no_store"},
		{name: "a Route without an auth-class Policy", lines: []string{only}, who: func(x *modelcalltest.Exchange) { x.Ident = nil }, want: "bypass principal"},
		{name: "an AIModel without cache.semantic", lines: []string{only}, edit: func(r *modelcalltest.Request) { r.Models = models(t, model{}) }, want: "bypass model"},
		{name: "a parameter off the grid", lines: []string{only}, edit: body(`{`, `{"temperature":0.123,`), want: "bypass parameter"},
		{name: "a buffer budget without room", lines: []string{only}, who: func(x *modelcalltest.Exchange) { x.Budget.Limit = x.Budget.Reserved + 1 }, want: "bypass buffer_budget"},
	} {
		t.Run(c.name, func(t *testing.T) {
			fx := newFixture(t, Options{})
			flt := fx.build(t, config())
			fx.learn(t, flt, facade(), france, "Paris.")
			fx.clk.Advance(10 * time.Minute)
			if c.question == "" {
				c.question = france
			}
			r := directed(c.question, c.lines...)
			if c.edit != nil {
				c.edit(&r)
			}
			edits := []func(*modelcalltest.Exchange){}
			if c.who != nil {
				edits = append(edits, c.who)
			}
			calls, before := len(fx.embedder.calls), fx.route.results()
			tr := fx.begin(t, flt, r, edits...)
			if got := tr.verdict(); got != c.want {
				t.Fatalf("the Policy says %s, want %s", got, c.want)
			}
			if got := len(fx.embedder.calls) - calls; got != c.embedded {
				t.Errorf("%d questions are embedded, want %d", got, c.embedded)
			}
			result, _, _ := strings.Cut(c.want, " ")
			skipped := map[string]uint64{}
			if result == "hit" {
				tr.hit(t)
				tr.end(t)
			} else {
				tr.refuses(t, result)
			}
			if result == "miss" {
				skipped["error"] = 1
			}
			if stored := fx.flush(t); len(stored) != 0 {
				t.Errorf("%d answers are stored, want none", len(stored))
			}
			if got := fx.route.skipped(); !maps.Equal(got, skipped) {
				t.Errorf("the Route counts the skipped stores %v, want %v", got, skipped)
			}
			before[result]++
			if got := fx.route.results(); !maps.Equal(got, before) {
				t.Errorf("the Route counts %v, want %v", got, before)
			}
		})
	}
}

// TestOnlyIfCachedUnderFailure: a client that wants no answer but one of the cache gets the
// error 504 also where the provider or the State Store fails, or has not answered when the
// request ends. The Policy has decided then, so failureMode, open or closed, has no say. The
// signals still tell the failure from a miss, and the cache does not count it as one.
func TestOnlyIfCachedUnderFailure(t *testing.T) {
	for _, c := range failures() {
		t.Run(c.name, func(t *testing.T) {
			fx := newFixture(t, Options{})
			flt := fx.build(t, config())
			fx.learn(t, flt, facade(), france, "Paris.")
			before := fx.route.results()
			fx.log.lines(t)
			tr := c.begin(t, fx, flt, only)
			if got, want := tr.verdict(), "bypass "+c.reason; got != want {
				t.Errorf("the Policy says %s, want %s", got, want)
			}
			if lines := fx.log.lines(t); len(lines) != 1 || lines[0]["reason"] != c.reason || lines[0]["error"] == nil {
				t.Errorf("the debug log has %v, want one line with the reason and the error", lines)
			}
			tr.refuses(t, "bypass")
			if stored := fx.flush(t); len(stored) != 0 || len(fx.route.skipped()) != 0 {
				t.Errorf("%d answers are stored and %v skipped, want none of either", len(stored), fx.route.skipped())
			}
			before["bypass"]++
			if got := fx.route.results(); !maps.Equal(got, before) {
				t.Errorf("the Route counts %v, want %v", got, before)
			}
		})
	}
}

// oversized is a request whose body a Policy has made too large for the Node.
type oversized struct{ filter.Message }

// Body implements filter.Message.
func (oversized) Body(context.Context) ([]byte, error) { return nil, filter.ErrTooLarge }

// TestOnlyIfCachedBodyTooLarge: a body that is too large for the Node is refused as such,
// whatever the client asks of the cache.
func TestOnlyIfCachedBodyTooLarge(t *testing.T) {
	fx := newFixture(t, Options{})
	tr := fx.begin(t, fx.build(t, config()), directed(france, only), func(x *modelcalltest.Exchange) { x.Msg = oversized{x.Msg} })
	if tr.result.Outcome != filter.CannotDecide || !errors.Is(tr.result.Err, filter.ErrTooLarge) {
		t.Errorf("the Policy says %+v, want that the body is too large", tr.result)
	}
	tr.end(t)
}

// TestNewAnswerOfOtherWords: a client that asks for a new answer in other words than those
// of the entry gets one, and from then on each of the two has the answer to its own words.
func TestNewAnswerOfOtherWords(t *testing.T) {
	const other = "France's capital, please?"
	fx := newFixture(t, Options{})
	flt := fx.build(t, config())
	v := statestoretest.Embedding(france, dimensions)
	fx.embedder.means(france, v)
	fx.embedder.means(other, statestoretest.Leaning(v, 0.95, other))
	fx.learn(t, flt, facade(), france, "Paris.")
	x := fx.begin(t, flt, facade().request(other, false))
	if body := string(x.hit(t).Body); !strings.Contains(body, "Paris.") {
		t.Errorf("the other words get %s, want the answer to the first ones", body)
	}
	x.end(t)
	x = fx.begin(t, flt, directed(other, "no-cache"))
	x.answer(t, ending{doc: facade().doc("Lutetia.")})
	if stored := fx.flush(t); len(stored) != 1 {
		t.Fatalf("%d answers are stored, want 1", len(stored))
	}
	for question, want := range map[string]string{france: "Paris.", other: "Lutetia."} {
		x := fx.begin(t, flt, facade().request(question, false))
		if body := string(x.hit(t).Body); !strings.Contains(body, want) {
			t.Errorf("%s gets %s, want %s", question, body, want)
		}
		x.end(t)
	}
}

// TestDirectivesInEveryAPI: the rules hold for whoever asks, in every API and for a stream
// too.
func TestDirectivesInEveryAPI(t *testing.T) {
	for _, a := range apis() {
		t.Run(a.name, func(t *testing.T) {
			fx := newFixture(t, Options{})
			flt := fx.build(t, config())
			fx.learn(t, flt, a, france, "Paris.")
			ask := func(line string) *trip {
				r := a.request(france, true)
				r.Header = http.Header{"Content-Type": {"application/json"}, "Cache-Control": {line}}
				return fx.begin(t, flt, r)
			}
			for line, want := range map[string]string{"no-store": "bypass no_store", "no-cache": "miss no_cache"} {
				x := ask(line)
				if got := x.verdict(); got != want {
					t.Errorf("%s: the Policy says %s, want %s", line, got, want)
				}
				x.end(t)
			}
		})
	}
}
