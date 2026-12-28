// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package planner

import (
	"fmt"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/wundergraph/graphql-go-tools/v2/pkg/engine/resolve"
)

// asRequests returns requests as the engine has them, one for each line: its
// number, the numbers of those that it waits for, the way to the objects that
// it is for, and its operation, as in "3 after 0 1 at a<X|Y>.b.@: {c}". An @
// says that the field before it is a list, and the types between < and > are
// those of the objects that the way leads on from.
func asRequests(t *testing.T, lines ...string) []*resolve.FetchItem {
	t.Helper()
	form := regexp.MustCompile(`^(\d+)(?: after ([\d ]+))?(?: at (\S+))?: (.*)$`)
	step := regexp.MustCompile(`(\w+)(\.@)?(?:<([\w|]+)>)?`)
	var out []*resolve.FetchItem
	for _, line := range lines {
		m := form.FindStringSubmatch(line)
		if m == nil {
			t.Fatalf("no request: %s", line)
		}
		f := &resolve.SingleFetch{}
		f.FetchID = mustNumber(t, m[1])
		for id := range strings.FieldsSeq(m[2]) {
			f.DependsOnFetchIDs = append(f.DependsOnFetchIDs, mustNumber(t, id))
		}
		f.Input = fmt.Sprintf(`{"method":"POST","url":"http://0.subgraph.invalid/","body":{"query":%q}}`, m[4])
		item := &resolve.FetchItem{Fetch: f}
		for _, s := range step.FindAllStringSubmatch(m[3], -1) {
			e := resolve.FetchItemPathElement{Kind: resolve.FetchItemPathElementKindObject, Path: []string{s[1]}}
			if s[2] != "" {
				e.Kind = resolve.FetchItemPathElementKindArray
			}
			if s[3] != "" {
				e.TypeNames = strings.Split(s[3], "|")
			}
			item.FetchPath = append(item.FetchPath, e)
		}
		out = append(out, item)
	}
	return out
}

func mustNumber(t *testing.T, text string) int {
	t.Helper()
	n, err := strconv.Atoi(text)
	if err != nil {
		t.Fatal(err)
	}
	return n
}

// asLines is the reverse of asRequests.
func asLines(t *testing.T, items []*resolve.FetchItem) string {
	t.Helper()
	var out strings.Builder
	for _, item := range items {
		d := item.Fetch.Dependencies()
		out.WriteString(strconv.Itoa(d.FetchID))
		ids := slices.Compact(slices.Sorted(slices.Values(d.DependsOnFetchIDs)))
		for i, id := range ids {
			if i == 0 {
				out.WriteString(" after")
			}
			fmt.Fprintf(&out, " %d", id)
		}
		for i, e := range item.FetchPath {
			out.WriteString(map[bool]string{true: " at ", false: "."}[i == 0] + strings.Join(e.Path, "."))
			if e.Kind == resolve.FetchItemPathElementKindArray {
				out.WriteString(".@")
			}
			if len(e.TypeNames) > 0 {
				out.WriteString("<" + strings.Join(e.TypeNames, "|") + ">")
			}
		}
		f, ok := item.Fetch.(*resolve.SingleFetch)
		if !ok {
			t.Fatalf("a request of the kind %T", item.Fetch)
		}
		text, err := queryIn([]byte(f.Input))
		if err != nil {
			t.Fatal(err)
		}
		out.WriteString(": " + text + "\n")
	}
	return out.String()
}

// TestJoin joins the requests that ask a subgraph for the same at one place.
func TestJoin(t *testing.T) {
	for _, tc := range []struct {
		name      string
		all, want []string
	}{
		{
			"for the objects of two types",
			[]string{"0: {a}", "1 after 0 at a<X>: {q}", "2 after 0 at a<Y>: {q}"},
			[]string{"0: {a}", "1 after 0 at a<X|Y>: {q}"},
		},
		{
			"for all objects, and for those of a type",
			[]string{"0: {a}", "1 after 0 at a.@: {q}", "2 after 0 at a.@<Y>: {q}"},
			[]string{"0: {a}", "1 after 0 at a.@: {q}"},
		},
		{
			"three with types on the way in different places",
			[]string{"0: {a}", "1 after 0 at a<X>.b: {q}", "2 after 0 at a<Y>.b: {q}", "3 after 0 at a<X>.b: {q}"},
			[]string{"0: {a}", "1 after 0 at a<X|Y>.b: {q}"},
		},
		{
			"that wait for others",
			[]string{"0: {a}", "1 after 0 at a: {p}", "2 after 0 at a<X>: {q}", "3 after 1 at a<Y>: {q}"},
			[]string{"0: {a}", "1 after 0 at a: {p}", "2 after 0 1 at a<X|Y>: {q}"},
		},
		{
			"that others wait for",
			[]string{"0: {a}", "1 after 0 at a<X>: {q}", "2 after 0 at a<Y>: {q}", "3 after 2 at a: {r}", "4 after 1 2 at a: {s}"},
			[]string{"0: {a}", "1 after 0 at a<X|Y>: {q}", "3 after 1 at a: {r}", "4 after 1 at a: {s}"},
		},
		{
			"of which the second comes after the first",
			[]string{"0: {a}", "1 after 0 at a<X>: {q}", "2 after 1 at a: {p}", "3 after 2 at a<Y>: {q}"},
			[]string{"0: {a}", "1 after 0 at a<X>: {q}", "2 after 1 at a: {p}", "3 after 2 at a<Y>: {q}"},
		},
		{
			"of which the first comes after the second",
			[]string{"0: {a}", "1 after 2 at a<X>: {q}", "2 after 3 at a: {p}", "3 after 0 at a<Y>: {q}"},
			[]string{"0: {a}", "1 after 2 at a<X>: {q}", "2 after 3 at a: {p}", "3 after 0 at a<Y>: {q}"},
		},
		{
			"of which one comes after the other because two between them were joined",
			[]string{"0: {a}", "1 after 0 at a<X>: {q}", "2 after 1 at a<X>: {p}", "3 after 0 at a<Y>: {p}", "4 after 3 at a<Y>: {q}"},
			[]string{"0: {a}", "1 after 0 at a<X>: {q}", "2 after 0 1 at a<X|Y>: {p}", "4 after 2 at a<Y>: {q}"},
		},
		{
			"of two operations, places or kinds",
			[]string{"0: {a}", "1 after 0 at a: {q}", "2 after 0 at a: {p}", "3 after 0 at b: {q}", "4 after 0 at a.@: {q}", "5 after 0 at a.b: {q}"},
			[]string{"0: {a}", "1 after 0 at a: {q}", "2 after 0 at a: {p}", "3 after 0 at b: {q}", "4 after 0 at a.@: {q}", "5 after 0 at a.b: {q}"},
		},
		{
			"of which one says nothing of what it waits for",
			[]string{"0: {a}", "1 at a.q: {q}", "2 after 0 at a.q: {q}"},
			[]string{"0: {a}", "1 at a.q: {q}", "2 after 0 at a.q: {q}"},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got, want := asLines(t, join(asRequests(t, tc.all...))), strings.Join(tc.want, "\n")+"\n"; got != want {
				t.Errorf("join gives\n%swant\n%s", got, want)
			}
		})
	}
}

// TestOrder holds what the requests wait for beside what the engine says.
func TestOrder(t *testing.T) {
	for _, tc := range []struct {
		name      string
		mutation  bool
		all, want []string
	}{
		{
			"fields of a mutation", true,
			[]string{"0: {a}", "1 after 0: {b}", "2 after 0 at a: {x}", "3 after 2 at a.c.@: {y}", "4 after 1 at b: {x}", "5 after 1: {c: b}"},
			[]string{"0: {a}", "1 after 0 2 3: {b}", "2 after 0 at a: {x}", "3 after 2 at a.c.@: {y}", "4 after 1 at b: {x}", "5 after 1 2 3 4: {c: b}"},
		},
		{
			"fields of a query", false,
			[]string{"0: {a}", "1: {b}", "2 after 0 at a: {x}", "3 after 1 at b: {x}"},
			[]string{"0: {a}", "1: {b}", "2 after 0 at a: {x}", "3 after 1 at b: {x}"},
		},
		{
			"fields of the query below an object", false,
			[]string{"0: {a z}", "1: {b}", "2 at a.c.q: {x}", "3 after 0 at a: {y}", "4 after 3 at a.c: {y}", "5 after 3 at a.d: {y}", "6 after 3 at a.c.q: {y}", "7 after 1 at b: {y}"},
			[]string{"0: {a z}", "1: {b}", "2 after 0 3 4 at a.c.q: {x}", "3 after 0 at a: {y}", "4 after 3 at a.c: {y}", "5 after 3 at a.d: {y}", "6 after 3 at a.c.q: {y}", "7 after 1 at b: {y}"},
		},
		{
			"those below an object that two requests give", false,
			[]string{"0: {k: a}", "1: {k: a}", "2 at k.q: {x}"},
			[]string{"0: {k: a}", "1: {k: a}", "2 after 0 1 at k.q: {x}"},
		},
		{
			"those below the first field of a mutation", true,
			[]string{"0: {a}", "1 at a.q: {x}", "2 after 0: {b}"},
			[]string{"0: {a}", "1 after 0 at a.q: {x}", "2 after 0 1: {b}"},
		},
		{
			"what a subscription delivers", false,
			[]string{"1 after 0 at s: {x}", "2 after 0 1 at s.t: {y}", "3 after 0 at s: {z}"},
			[]string{"1 at s: {x}", "2 after 1 at s.t: {y}", "3 at s: {z}"},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			items := asRequests(t, tc.all...)
			if err := order(items, tc.mutation); err != nil {
				t.Fatal(err)
			}
			if got, want := asLines(t, items), strings.Join(tc.want, "\n")+"\n"; got != want {
				t.Errorf("order gives\n%swant\n%s", got, want)
			}
		})
	}
}

// TestOrderRefuses says what order cannot make anything of.
func TestOrderRefuses(t *testing.T) {
	at := func(path ...string) []resolve.FetchItemPathElement {
		return []resolve.FetchItemPathElement{{Kind: resolve.FetchItemPathElementKindObject, Path: path}}
	}
	single := func(input string) resolve.Fetch {
		f := &resolve.SingleFetch{}
		f.Input = input
		return f
	}
	for _, tc := range []struct {
		name string
		item *resolve.FetchItem
		want string
	}{
		{"a request for entities at the top", &resolve.FetchItem{Fetch: &resolve.EntityFetch{}}, "the engine has a request of the kind *resolve.EntityFetch"},
		{"one without an operation", &resolve.FetchItem{Fetch: single(`{"body":{"variables":{"query":"{a}"}}}`)}, "the engine has a request without an operation"},
		{"one that is no JSON", &resolve.FetchItem{Fetch: single(`{"body"`)}, "the engine has a request without an operation"},
		{"one whose operation is none", &resolve.FetchItem{Fetch: single(`{"body":{"query":"{"}}`)}, "graphql: expected a selection, found the end of the document at offset 1"},
		{"one for objects nowhere", &resolve.FetchItem{Fetch: single(`{}`), FetchPath: at()}, "the engine has a request for objects nowhere"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if err := order([]*resolve.FetchItem{tc.item}, true); err == nil || err.Error() != tc.want {
				t.Errorf("order = %v, want %s", err, tc.want)
			}
		})
	}
}
