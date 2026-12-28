// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package planner

import (
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/wundergraph/graphql-go-tools/v2/pkg/engine/resolve"

	"github.com/ravindu-rev/ruralz/internal/graphql/syntax"
)

// join makes one request of all that ask a subgraph for the same at the same
// place of the result. The engine has one for each object type of an interface
// above that place, which can wait for different requests. The one that is
// left waits for what any of them waits for. Two stay apart where the one
// comes, by others between them, after the other.
func join(items []*resolve.FetchItem) []*resolve.FetchItem {
	waits := make(map[int]*resolve.FetchDependencies, len(items))
	for _, item := range items {
		d := item.Fetch.Dependencies()
		waits[d.FetchID] = d
	}
	// joined has the request that stands for each that was dropped.
	joined := map[int]int{}
	at := func(id int) int {
		for {
			to, ok := joined[id]
			if !ok {
				return id
			}
			id = to
		}
	}
	after := func(id, other int) bool {
		seen := map[int]bool{}
		var waitsFor func(id int) bool
		waitsFor = func(id int) bool {
			if seen[id] || waits[id] == nil {
				return false
			}
			seen[id] = true
			for _, d := range waits[id].DependsOnFetchIDs {
				if d = at(d); d == other || waitsFor(d) {
					return true
				}
			}
			return false
		}
		return waitsFor(id)
	}
	places := map[string][]*resolve.FetchItem{}
	kept := items[:0]
	for _, item := range items {
		d := item.Fetch.Dependencies()
		place := placeOf(item)
		same := slices.IndexFunc(places[place], func(o *resolve.FetchItem) bool {
			with := o.Fetch.Dependencies()
			return o.EqualSingleFetch(item) && (len(with.DependsOnFetchIDs) == 0) == (len(d.DependsOnFetchIDs) == 0) &&
				!after(d.FetchID, with.FetchID) && !after(with.FetchID, d.FetchID)
		})
		if same < 0 {
			places[place] = append(places[place], item)
			kept = append(kept, item)
			continue
		}
		o := places[place][same]
		for i := range o.FetchPath {
			o.FetchPath[i].TypeNames = either(o.FetchPath[i].TypeNames, item.FetchPath[i].TypeNames)
		}
		with := o.Fetch.Dependencies()
		with.DependsOnFetchIDs = append(slices.Clone(with.DependsOnFetchIDs), d.DependsOnFetchIDs...)
		joined[d.FetchID] = with.FetchID
	}
	for _, item := range kept {
		d := item.Fetch.Dependencies()
		if len(d.DependsOnFetchIDs) == 0 {
			continue
		}
		ids := make([]int, len(d.DependsOnFetchIDs))
		for i, id := range d.DependsOnFetchIDs {
			ids[i] = at(id)
		}
		slices.Sort(ids)
		d.DependsOnFetchIDs = slices.Compact(ids)
	}
	return kept
}

// order sets what the requests wait for where the engine does not say it, or
// not all of it.
//
//   - Those for the fields of a root type below another field say nothing. They
//     wait for all that is asked for on the way to that field.
//   - Each field of a mutation waits for the ones before it alone, and would
//     change things while other subgraphs are still asked for what is below
//     these. It waits for that too.
//   - What a subscription delivers is there when the first request is sent, so
//     none waits for the request that opened it.
func order(items []*resolve.FetchItem, mutation bool) error {
	var top, below []*resolve.FetchItem
	there, asks := map[int]bool{}, mutation
	for _, item := range items {
		d := item.Fetch.Dependencies()
		there[d.FetchID] = true
		if len(item.FetchPath) == 0 {
			top = append(top, item)
		} else {
			below = append(below, item)
			asks = asks || len(d.DependsOnFetchIDs) == 0
		}
	}
	if asks {
		if err := orderBelow(top, below, mutation); err != nil {
			return err
		}
	}
	for _, item := range items {
		d := item.Fetch.Dependencies()
		d.DependsOnFetchIDs = slices.DeleteFunc(slices.Clone(d.DependsOnFetchIDs), func(id int) bool { return !there[id] })
	}
	return nil
}

// orderBelow is order for the requests top for the fields of the operation and
// those for objects below.
func orderBelow(top, below []*resolve.FetchItem, mutation bool) error {
	// gives has the requests for the field of the operation with a key, and
	// under those for objects below it.
	gives, under := map[string][]int{}, map[string][]int{}
	keys := make([][]string, len(top))
	for i, item := range top {
		f, ok := item.Fetch.(*resolve.SingleFetch)
		if !ok {
			return fmt.Errorf("the engine has a request of the kind %T", item.Fetch)
		}
		text, err := queryIn([]byte(f.Input))
		if err != nil {
			return err
		}
		d, err := syntax.ParseExecutable(text, 0)
		if err != nil {
			return err
		}
		for j := range d.Operations[0].Selections {
			key := d.Operations[0].Selections[j].ResponseKey()
			keys[i] = append(keys[i], key)
			gives[key] = append(gives[key], f.FetchID)
		}
	}
	paths := make([][]string, len(below))
	for i, item := range below {
		for _, e := range item.FetchPath {
			paths[i] = append(paths[i], e.Path...)
		}
		if len(paths[i]) == 0 {
			return errors.New("the engine has a request for objects nowhere")
		}
		under[paths[i][0]] = append(under[paths[i][0]], item.Fetch.Dependencies().FetchID)
	}
	for i, item := range below {
		d := item.Fetch.Dependencies()
		if len(d.DependsOnFetchIDs) > 0 {
			continue
		}
		d.DependsOnFetchIDs = slices.Clone(gives[paths[i][0]])
		for j, other := range below {
			if n := len(paths[j]); n < len(paths[i]) && slices.Equal(paths[j], paths[i][:n]) {
				d.DependsOnFetchIDs = append(d.DependsOnFetchIDs, other.Fetch.Dependencies().FetchID)
			}
		}
	}
	var before []int
	for i := 0; mutation && i < len(top); i++ {
		d := top[i].Fetch.Dependencies()
		d.DependsOnFetchIDs = append(slices.Clone(d.DependsOnFetchIDs), before...)
		for _, key := range keys[i] {
			before = append(before, under[key]...)
		}
	}
	return nil
}

// placeOf returns the place that a request is for and its input, but for the
// object types on the way there.
func placeOf(item *resolve.FetchItem) string {
	var b strings.Builder
	for _, e := range item.FetchPath {
		b.WriteString(string(e.Kind))
		for _, p := range e.Path {
			b.WriteString("." + p)
		}
		b.WriteByte('/')
	}
	if f, ok := item.Fetch.(*resolve.SingleFetch); ok {
		b.WriteString(f.Input)
	}
	return b.String()
}

// either returns the object types that a or b lets through, where none lets
// all of them through.
func either(a, b []string) []string {
	if len(a) == 0 || len(b) == 0 {
		return nil
	}
	out := append(slices.Clone(a), b...)
	slices.Sort(out)
	return slices.Compact(out)
}
