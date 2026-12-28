// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package planner

import (
	"errors"
	"math/rand/v2"
	"slices"
	"strings"
	"testing"

	"github.com/wundergraph/graphql-go-tools/v2/pkg/engine/resolve"

	"github.com/ravindu-rev/ruralz/internal/graphql"
	"github.com/ravindu-rev/ruralz/internal/graphql/supergraph"
	"github.com/ravindu-rev/ruralz/internal/graphql/syntax"
)

// generated calls do with operations that an asker makes up over supergraphs
// that a draft makes up: per operations for each of the seeds. With alone, one
// subgraph alone resolves each field that has an interface or a union.
func generated(t *testing.T, seeds, per int, alone bool, do func(w *world, p *Planner, document string)) {
	t.Helper()
	for seed := range seeds {
		sdl := newDraft(rand.New(rand.NewPCG(uint64(seed), 1)), alone).sdl() //nolint:gosec // The seeds are fixed, so that each run has the same supergraphs.
		s := mustRead(t, sdl)
		w := newWorld(t, s)
		p := mustPlanner(t, s, w, nil)
		for i := range per {
			a := &asker{r: rand.New(rand.NewPCG(uint64(seed), uint64(i)+2)), types: w.whole} //nolint:gosec // The seeds are fixed, so that each run has the same operations.
			do(w, p, a.document(4))
			if t.Failed() {
				t.Fatalf("the operation %d of the supergraph %d:\n%s", i, seed, sdl)
			}
		}
	}
}

// TestPlansAnswer checks the plans of generated operations on generated
// supergraphs by running them: the subgraphs are asked only for what they
// know, the response is the one of a service that has the whole graph, and the
// fields of a mutation run once and in their order. An operation without such
// a plan is refused, and few are.
func TestPlansAnswer(t *testing.T) {
	r := newResolver(t)
	_, values := variables()
	var all int
	var refused []string
	generated(t, 100, 10, false, func(w *world, p *Planner, document string) {
		all++
		c, err := p.Plan(t.Context(), mustOperation(t, document), []byte(values), wide(), memory())
		var e *graphql.Error
		if errors.As(err, &e) && e.Code == graphql.CodeRefused && e.Message == messageNoPlan {
			refused = append(refused, explained(err))
			return
		}
		if err != nil {
			t.Errorf("Plan(%s) = %v", document, explained(err))
			return
		}
		mustAnswer(t, r, w, c, document, values)
		if c.Type == syntax.Mutation {
			var keys []string
			for _, f := range c.response.Data.Fields {
				if _, of := f.Value.(*resolve.StaticString); !of {
					keys = append(keys, string(f.Name))
				}
			}
			if !slices.Equal(w.ran, keys) {
				t.Errorf("%s runs %q, want %q", document, w.ran, keys)
			}
		}
	})
	if len(refused) > all*3/100 {
		t.Errorf("%d of %d operations are refused:\n%s", len(refused), all, strings.Join(refused, "\n"))
	}
}

// TestMeasureIsEnough holds the count of fields that bounds the work on an
// operation to what the engine has of the operation, with all that is written
// for each object type and the fragments in it that are written out again: it
// never has more.
func TestMeasureIsEnough(t *testing.T) {
	_, values := variables()
	for _, alone := range []bool{false, true} {
		generated(t, 60, 10, alone, func(_ *world, p *Planner, document string) {
			_, with := mustMeasure(t, p, document, values)
			raw, err := p.engine.raw(with, &meter{})
			if err != nil {
				return
			}
			if got := fieldsOf(responseOf(raw).Data) + strings.Count(with.Text, placeholder); got > with.Fields {
				t.Errorf("the engine has %d fields of %s, and the measure is %d", got, document, with.Fields)
			}
		})
	}
}

// TestMeasureIsNear holds the same count to the fields of a plan that is
// right. Where one subgraph alone resolves each field that has an interface or
// a union, it is at most 3 times what the engine has, be it of the text that
// is written for each object type or of the operation, when it writes that out
// by itself. It can be more where several subgraphs resolve one, since it is
// taken with the object types of all that may be asked, and the engine asks
// one.
func TestMeasureIsNear(t *testing.T) {
	const most = 3
	_, values := variables()
	compared := 0
	generated(t, 60, 10, true, func(_ *world, p *Planner, document string) {
		prepared, with := mustMeasure(t, p, document, values)
		for _, text := range []string{with.Text, prepared.Text} {
			as := with
			as.Text = text
			if _, err := p.engine.attempt(prepared, as, &meter{}); err != nil {
				continue
			}
			raw, err := p.engine.raw(as, &meter{})
			if err != nil {
				t.Fatal(err)
			}
			compared++
			if got := fieldsOf(responseOf(raw).Data); with.Fields > most*max(got, 1) {
				t.Errorf("the measure of %s is %d, and the engine has %d fields of %s", document, with.Fields, got, text)
			}
		}
	})
	if compared < 900 {
		t.Errorf("only %d texts have a plan", compared)
	}
}

// mustMeasure returns a document as it is prepared with the values of its
// variables, "" for none, and what it is planned with first.
func mustMeasure(t testing.TB, p *Planner, document, values string) (*supergraph.Prepared, supergraph.Participants) {
	t.Helper()
	var given []byte
	if values != "" {
		given = []byte(values)
	}
	prepared, err := p.engine.of.Prepare(mustOperation(t, document), given, wide(), memory())
	if err != nil {
		t.Fatalf("Prepare(%s) = %v", document, explained(err))
	}
	with, err := prepared.Participants()
	if err != nil {
		t.Fatalf("Participants of %s = %v", document, explained(err))
	}
	return prepared, with
}

// fieldsOf returns the number of the fields in n.
func fieldsOf(n resolve.Node) int {
	switch n := n.(type) {
	case *resolve.Object:
		all := len(n.Fields)
		for _, f := range n.Fields {
			all += fieldsOf(f.Value)
		}
		return all
	case *resolve.Array:
		return fieldsOf(n.Item)
	default:
		return 0
	}
}
