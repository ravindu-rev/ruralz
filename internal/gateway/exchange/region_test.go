// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package exchange

import (
	"net/http"
	"testing"

	"github.com/ravindu-rev/ruralz/internal/cel/celtest"
	"github.com/ravindu-rev/ruralz/internal/expr"
	"github.com/ravindu-rev/ruralz/internal/gateway/body"
	"github.com/ravindu-rev/ruralz/internal/gateway/snapshot"
)

// TestRegionVariable checks the CEL variable region, which the when of an
// AIModel's candidate reads: the Region of the Node, the same for every
// request, for a pooled one again and for each of its legs, and empty on a
// Node without one.
func TestRegionVariable(t *testing.T) {
	inRegion := celtest.Program(t, celtest.At(expr.PlaceCandidateWhen), `region == "eu-central-1"`)
	hasRegion := celtest.Program(t, celtest.At(expr.PlaceCandidateWhen), `region != ""`)
	for _, c := range []struct {
		name, region string
		in, has      bool
	}{
		{"the Region the expression names", "eu-central-1", true, true},
		{"another Region", "us-east-1", false, true},
		{"no Region", "", false, false},
	} {
		t.Run(c.name, func(t *testing.T) {
			pool := NewPool(Deps{Budget: body.NewBudget(1<<20, nil), Region: c.region})
			check := func(what string, v *expr.Vars) {
				t.Helper()
				for prg, want := range map[expr.Program]bool{inRegion: c.in, hasRegion: c.has} {
					if got, err := prg.EvalBool(v); err != nil || got != want {
						t.Errorf("%s: %s = %v, %v, want %v", what, prg.Source(), got, err, want)
					}
				}
			}
			for _, what := range []string{"a request", "the request that takes its memory"} {
				x := pool.Get()
				x.Begin(serverRequest(http.MethodPost, "/v1/chat/completions", "", nil), start("/v1/chat/completions"))
				check(what+" before routing", x.Exchange().Vars())
				x.SetRoute(testRoute("chat", snapshot.BodyNeeds{}), nil)
				check(what, x.Exchange().Vars())
				l := x.Leg("openai", "")
				check(what+"'s leg", l.Exchange().Vars())
				l.Release()
				pool.Put(x)
			}
		})
	}
}
