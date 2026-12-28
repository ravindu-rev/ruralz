// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package supergraph

import (
	"fmt"
	"maps"
	"math/rand/v2"
	"slices"
	"strings"
	"testing"

	"github.com/wundergraph/graphql-go-tools/v2/pkg/engine/plan"
)

// keyed returns subgraphs with the type T, one for each text of stops, which
// lists the keys: "id" for one that the subgraph returns and resolves the
// entity by, "id-" for one it only returns, and "id?" and "id-?" for these
// where only a @provides gives it the fields. A number before a text repeats
// it, as in "3 * id, sku".
func keyed(t *testing.T, stops ...string) []Subgraph {
	t.Helper()
	var gs []Subgraph
	for _, stop := range stops {
		n := 1
		if count, rest, ok := strings.Cut(stop, " * "); ok {
			if _, err := fmt.Sscan(count, &n); err != nil {
				t.Fatal(err)
			}
			stop = rest
		}
		for range n {
			g := Subgraph{Name: fmt.Sprintf("s%d", len(gs))}
			for key := range strings.SplitSeq(stop, ", ") {
				if key == "" {
					continue
				}
				key, sometimes := strings.CutSuffix(key, "?")
				key, only := strings.CutSuffix(key, "-")
				g.Keys = append(g.Keys, FieldSet{Type: "T", Set: key, SourceOnly: only, Conditional: sometimes})
			}
			gs = append(gs, g)
		}
	}
	return gs
}

// stops is the reverse of keyed: the keys of each subgraph, with a number
// before those that follow each other.
func stops(gs []Subgraph) []string {
	var out []string
	last, n := "", 0
	flush := func() {
		switch {
		case n == 1:
			out = append(out, last)
		case n > 1:
			out = append(out, fmt.Sprintf("%d * %s", n, last))
		default:
		}
	}
	for i := range gs {
		var keys []string
		for _, k := range gs[i].Keys {
			key := k.Set
			if k.SourceOnly {
				key += "-"
			}
			if k.Conditional {
				key += "?"
			}
			keys = append(keys, key)
		}
		if at := strings.Join(keys, ", "); n == 0 || at != last {
			flush()
			last, n = at, 1
		} else {
			n++
		}
	}
	flush()
	return out
}

// jumpsAt returns the jumps that the planner lists between the subgraphs gs
// at a place where the one called at returns the conditional key more too, or
// none of them returns one where that is empty.
func jumpsAt(gs []Subgraph, at int, more string) *plan.DataSourceJumpsGraph {
	var sources []plan.DSHash
	keys := map[plan.DSHash][]plan.KeyInfo{}
	for i := range gs {
		hash := plan.DSHash(i + 1)
		sources = append(sources, hash)
		for _, k := range gs[i].Keys {
			info := plan.KeyInfo{DSHash: hash, TypeName: "T", SelectionSet: k.Set, Source: !k.Conditional || i == at && k.Set == more, Target: !k.SourceOnly}
			for _, path := range slices.Sorted(maps.Keys(pathsOf(k.Set))) {
				info.FieldPaths = append(info.FieldPaths, plan.KeyInfoFieldPath{Path: "query.t" + path})
			}
			if info.Source || info.Target {
				keys[hash] = append(keys[hash], info)
			}
		}
	}
	return plan.NewDataSourceJumpsGraph(sources, keys, "T")
}

// search goes through the jumps of g from the subgraph from to the subgraph
// to as the planner does: through every order of subgraphs, with no key twice
// in a row and at most ten jumps. It returns how many steps that takes, one
// more than most where it takes more. The jumps to longer keys count only with
// fallback set.
func search(g *plan.DataSourceJumpsGraph, from, to, most int, fallback bool) int {
	target, steps := plan.DSHash(to+1), 0 //nolint:gosec // G115: the index of a subgraph.
	visited := map[plan.DSHash]bool{}
	var walk func(at plan.DSHash, by string, jumped int)
	walk = func(at plan.DSHash, by string, jumped int) {
		if steps > most || jumped > 10 {
			return
		}
		if steps++; at == target {
			return
		}
		visited[at] = true
		for _, j := range g.Jumps[at] {
			if j.SelectionSet != by && !visited[j.To] && (fallback || !j.Fallback) {
				walk(j.To, j.SelectionSet, jumped+1)
			}
		}
		visited[at] = false
	}
	walk(plan.DSHash(from+1), "", 0) //nolint:gosec // G115: the index of a subgraph.
	return steps
}

// shortest returns how many jumps the shortest way has that the planner finds
// in g from the subgraph from to each of n subgraphs, 0 for none. The jumps to
// longer keys count only with fallback set.
func shortest(g *plan.DataSourceJumpsGraph, from, n int, fallback bool) []int {
	type end struct {
		at plan.DSHash
		by string
	}
	out := make([]int, n)
	ends := []end{{at: plan.DSHash(from + 1)}} //nolint:gosec // G115: the index of a subgraph.
	seen := map[end]bool{}
	for jumped := 1; jumped <= 10; jumped++ {
		var next []end
		for _, e := range ends {
			for _, j := range g.Jumps[e.at] {
				to := end{j.To, j.SelectionSet}
				if !fallback && j.Fallback || j.SelectionSet == e.by || seen[to] {
					continue
				}
				seen[to] = true
				next = append(next, to)
				if i := int(j.To) - 1; i != from && out[i] == 0 { //nolint:gosec // jumpsAt numbers the subgraphs.
					out[i] = jumped
				}
			}
		}
		ends = next
	}
	return out
}

// random returns subgraphs whose keys of T are chosen by r.
func random(r *rand.Rand) []Subgraph {
	sets := []string{"a", "b", "c", "d", "a b", "b c", "o { x }", "o { x y }", "a o { x }"}
	r.Shuffle(len(sets), func(i, j int) { sets[i], sets[j] = sets[j], sets[i] })
	sets = sets[:1+r.IntN(5)]
	gs := make([]Subgraph, 2+r.IntN(7))
	often := r.Float64()
	for i := range gs {
		for _, set := range sets {
			if r.Float64() > often {
				continue
			}
			k := FieldSet{Type: "T", Set: set, SourceOnly: r.IntN(4) == 0, Conditional: r.IntN(6) == 0}
			gs[i].Keys = append(gs[i].Keys, k)
		}
	}
	return gs
}

// waysIn returns the ways between all the subgraphs gs by the keys of T.
func waysIn(gs []Subgraph) *ways {
	with := make([]int, len(gs))
	for i := range gs {
		with[i] = i
	}
	return waysOf(gs, "T", with)
}

// without returns the subgraphs gs without what the planner is not told of.
func without(gs []Subgraph, unused []UnusedKey) []Subgraph {
	out := slices.Clone(gs)
	for i := range out {
		out[i].Keys = nil
		for key, k := range gs[i].Keys {
			at := slices.IndexFunc(unused, func(u UnusedKey) bool { return u.Subgraph == i && u.Key == key })
			if at >= 0 && !unused[at].Returned {
				continue
			}
			k.SourceOnly = k.SourceOnly || at >= 0
			out[i].Keys = append(out[i].Keys, k)
		}
	}
	return out
}

// TestWays checks for random keys of random subgraphs what is worked out of
// the ways between them against the jumps that the planner lists, and what is
// left once keys are left out: a way wherever there was one, each no longer
// than it may be, and searches that end.
func TestWays(t *testing.T) {
	var long, detoured, refused int
	for seed := range uint64(4000) {
		r := rand.New(rand.NewPCG(seed, 1)) //nolint:gosec // The seeds are fixed, so that each run checks the same keys.
		gs := random(r)
		w := waysIn(gs)
		what := func() string { return fmt.Sprintf("seed %d, %q", seed, stops(gs)) }
		checkLengths(t, what(), gs, w)
		checkHubs(t, what(), w)
		asked := make([]bool, len(gs))
		for i := range asked {
			asked[i] = r.IntN(2) == 0
		}
		longer := checkExactly(t, what(), gs, w, asked)
		if _, ok := w.cost(longer); ok {
			checkCost(t, what(), gs, w, longer)
			continue
		}
		long++
		left := w.among(slices.Repeat([]bool{true}, len(gs)))
		left.cover()
		checkLeft(t, what()+" covered", w, left, 0)
		effort := maxDetours
		if _, ok := left.cost(longer); !ok {
			detoured++
			if _, ok = left.detour(longer, &effort); !ok {
				refused++
				continue
			}
			checkLeft(t, what()+" with detours", w, left, nearJumps)
		}
		fewer := without(gs, left.unused(w))
		checkCost(t, fmt.Sprintf("%s, left %q", what(), stops(fewer)), fewer, left, longer)
		checkLengths(t, fmt.Sprintf("%s, left %q", what(), stops(fewer)), fewer, left)
	}
	if long < 200 || detoured < 50 || refused > detoured/20 {
		t.Errorf("%d of the searches are long, %d need detours and %d are refused", long, detoured, refused)
	}
	t.Logf("%d of the searches are long, %d need detours and %d are refused", long, detoured, refused)
}

// TestDetoursGiveUp looks for detours with less work than it takes, and with
// one step more.
func TestDetoursGiveUp(t *testing.T) {
	w := func() *ways { return waysIn(keyed(t, "7 * id, sku", "2 * sku", "2 * id")) }
	enough := maxDetours
	if _, ok := w().shorten(false, &enough); !ok || enough == maxDetours {
		t.Fatalf("shorten = %v with %d of %d steps left, want true", ok, enough, maxDetours)
	}
	for _, tc := range []struct {
		effort int
		want   bool
	}{{maxDetours - enough, true}, {1, false}} {
		effort := tc.effort
		if _, ok := w().shorten(false, &effort); ok != tc.want {
			t.Errorf("shorten with %d steps = %v, want %v", tc.effort, ok, tc.want)
		}
	}
}

// checkLengths compares the shortest ways of w with those the planner finds
// between the subgraphs gs, from each and at each place.
func checkLengths(t *testing.T, what string, gs []Subgraph, w *ways) {
	t.Helper()
	for _, s := range w.sources() {
		more := ""
		if s.more >= 0 {
			more = w.sets[s.more].text
		}
		from := w.stops[s.at].graph
		for _, exact := range []bool{true, false} {
			got, want := w.lengths(s, exact, nil), shortest(jumpsAt(gs, from, more), from, len(gs), !exact)
			for to, end := range w.stops {
				if got[to] != want[end.graph] {
					t.Errorf("%s: %d jumps from %d to %d with %q, exact %v, want %d", what, got[to], s.at, to, more, exact, want[end.graph])
				}
			}
		}
	}
}

// checkHubs checks that the ways of w are as short with its hubs alone between
// them, and that there is none where each way is a single jump.
func checkHubs(t *testing.T, what string, w *ways) {
	t.Helper()
	hubs, longer := w.hubs()
	direct, exactly := true, true
	for _, s := range w.sources() {
		for _, exact := range []bool{true, false} {
			all, got := w.lengths(s, exact, nil), w.lengths(s, exact, hubs)
			if !slices.Equal(got, all) {
				t.Errorf("%s: %d jumps from %d with %d through the hubs %v, exact %v, want %d", what, got, s.at, s.more, hubs, exact, all)
			}
			for to, jumped := range all {
				direct = direct && jumped <= 1
				exactly = exactly && (jumped == 0 || w.lengths(s, true, nil)[to] != 0)
			}
		}
	}
	if direct && slices.Contains(hubs, true) || longer == exactly {
		t.Errorf("%s: the hubs are %v, and longer is %v; all ways are direct: %v, all are exact: %v", what, hubs, longer, direct, exactly)
	}
}

// checkExactly checks whether the planner finds a way by the same keys from
// each of the subgraphs gs to each of asked, and returns whether it looks for
// one with jumps to longer keys after it.
func checkExactly(t *testing.T, what string, gs []Subgraph, w *ways, asked []bool) (longer bool) {
	t.Helper()
	g := jumpsAt(gs, -1, "")
	for from := range gs {
		jumped := shortest(g, from, len(gs), false)
		for to, is := range asked {
			longer = longer || is && to != from && jumped[to] == 0
		}
	}
	if w.exactly(asked) == longer {
		t.Errorf("%s: a way by the same keys to each of %v: %v, want %v", what, asked, !longer, longer)
	}
	return longer
}

// checkCost checks that no search of the planner between the subgraphs gs
// takes more steps than it may where the cost of w is no more than that, and
// that the cost has the steps from each.
func checkCost(t *testing.T, what string, gs []Subgraph, w *ways, longer bool) {
	t.Helper()
	cost, ok := w.cost(longer)
	if !ok {
		t.Errorf("%s: the search is still long", what)
	}
	// There are the most jumps at a place where every key is returned.
	g := jumpsAt(always(gs), -1, "")
	jumps, steps := 0, 0
	for from := range gs {
		if len(gs[from].Keys) == 0 {
			continue
		}
		jumps += len(g.Jumps[plan.DSHash(from+1)])
		most := 0
		for to := range gs {
			if from == to {
				continue
			}
			n := search(g, from, to, w.most(), false)
			if longer {
				n = max(n, search(g, from, to, w.most(), true))
			}
			if most = max(most, n); n > w.most() {
				t.Errorf("%s: the ways from %d to %d take more than %d steps", what, from, to, w.most())
			}
		}
		steps += most
	}
	if cost < int64(jumps+steps) {
		t.Errorf("%s: the cost is %d, with %d jumps and %d steps", what, cost, jumps, steps)
	}
}

// always returns the subgraphs gs with each conditional key returned at every
// place.
func always(gs []Subgraph) []Subgraph {
	out := slices.Clone(gs)
	for i := range out {
		out[i].Keys = slices.Clone(out[i].Keys)
		for j := range out[i].Keys {
			out[i].Keys[j].Conditional = false
		}
	}
	return out
}

// checkLeft compares the ways that are left with those there were. A way by
// the same keys stays as long as it was, or gets most jumps.
func checkLeft(t *testing.T, what string, was, left *ways, most int) {
	t.Helper()
	for i, s := range left.stops {
		home, kept, asked := false, false, false
		for key, as := range s.roles {
			had := was.stops[i].roles[key]
			if as&^had != 0 {
				t.Errorf("%s: the subgraph %d has the role %b for the key %q, and had %b", what, i, as, left.sets[key].text, had)
			}
			// What the planner enters by a key it leaves by it.
			if as&enters != 0 && as != had {
				t.Errorf("%s: the subgraph %d resolves %q and does not return it", what, i, left.sets[key].text)
			}
			home = home || had == leaves|enters
			kept = kept || as == leaves|enters
			asked = asked || as != 0
		}
		if home && !kept || !asked {
			t.Errorf("%s: the subgraph %d has no key to be asked by again", what, i)
		}
	}
	for _, s := range was.sources() {
		before, after := was.lengths(s, true, nil), left.lengths(s, true, nil)
		for to, jumped := range before {
			if jumped > 0 && (after[to] == 0 || after[to] > max(jumped, most)) || jumped == 0 && after[to] != 0 {
				t.Errorf("%s: %d jumps from %d to %d, and there were %d", what, after[to], s.at, to, jumped)
			}
		}
		// A way to a key of more fields may go by other ways than it did.
		before, after = was.lengths(s, false, nil), left.lengths(s, false, nil)
		for to, jumped := range before {
			if (jumped == 0) != (after[to] == 0) {
				t.Errorf("%s: %d jumps from %d to %d by longer keys, and there were %d", what, after[to], s.at, to, jumped)
			}
		}
	}
}
