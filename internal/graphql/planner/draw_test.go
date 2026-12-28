// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package planner

import (
	"encoding/json"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/wundergraph/graphql-go-tools/v2/pkg/engine/resolve"
)

// draw writes the plan p as lines: one for each request, with its turn, the
// subgraph, the objects that it is for, its operation and the variables of
// that, and one for the result.
func draw(t testing.TB, p *Plan, of *engine) string {
	t.Helper()
	d := &drawing{t: t, of: of, turn: 1}
	if o := p.opening; o != nil {
		d.request("opens", nil, o.from.graph, o.parts)
	}
	d.tree(p.response.Fetches)
	fmt.Fprintf(&d.out, "gives %s\n", drawn(p.response.Data))
	return d.out.String()
}

type drawing struct {
	t    testing.TB
	of   *engine
	turn int
	out  strings.Builder
}

// tree draws the requests below n.
func (d *drawing) tree(n *resolve.FetchTreeNode) {
	switch {
	case n == nil:
	case n.Kind == resolve.FetchTreeNodeKindSequence:
		for _, child := range n.ChildNodes {
			d.tree(child)
		}
	case n.Kind == resolve.FetchTreeNodeKindParallel:
		for _, child := range n.ChildNodes {
			d.fetch(child.Item)
		}
		d.turn++
	case isLookout(n.Item):
	default:
		d.fetch(n.Item)
		d.turn++
	}
}

// isLookout reports whether item is what is behind the requests.
func isLookout(item *resolve.FetchItem) bool {
	f, ok := item.Fetch.(*resolve.EntityFetch)
	return ok && f.DataSource == nil
}

func (d *drawing) fetch(item *resolve.FetchItem) {
	turn := strconv.Itoa(d.turn)
	switch f := item.Fetch.(type) {
	case *resolve.SingleFetch:
		s := f.DataSource.(*source)
		d.request(turn, item.FetchPath, s.graph, s.head)
	case *resolve.EntityFetch:
		d.entities(turn, item.FetchPath, f.DataSource.(*source), f.Input.Item)
	case *resolve.BatchEntityFetch:
		d.entities(turn, item.FetchPath, f.DataSource.(*source), f.Input.Items[0])
	default:
		d.t.Fatalf("a request of the kind %T", f)
	}
}

// entities draws the request s for the objects that the engine writes by item.
func (d *drawing) entities(turn string, path []resolve.FetchItemPathElement, s *source, item resolve.InputTemplate) {
	d.t.Helper()
	by := item.Segments[0].Renderer.(*counted).VariableRenderer.(*resolve.GraphQLVariableResolveRenderer)
	object := part{text: []byte(strconv.Quote(drawn(by.Node)))}
	d.request(turn, path, s.graph, slices.Concat(s.head, []part{object}, s.foot))
}

// request draws a request to the subgraph at the place graph, whose body the
// parts write.
func (d *drawing) request(turn string, path []resolve.FetchItemPathElement, graph int, parts []part) {
	d.t.Helper()
	names := map[string][]byte{}
	for _, p := range parts {
		if p.given == nil {
			continue
		}
		for _, m := range p.given.members {
			names[m.variable] = []byte(strconv.Quote("$" + m.variable))
		}
	}
	text := write(nil, parts, names)
	var body struct {
		Query     string
		Variables json.RawMessage
	}
	if err := json.Unmarshal(text, &body); err != nil {
		d.t.Fatalf("a request has the body %s: %v", text, err)
	}
	at := ""
	for i, e := range path {
		if i == 0 {
			at = " at "
		} else {
			at += "."
		}
		at += strings.Join(e.Path, ".")
		if e.Kind == resolve.FetchItemPathElementKindArray {
			at += ".@"
		}
		if len(e.TypeNames) > 0 {
			at += "<" + strings.Join(e.TypeNames, "|") + ">"
		}
	}
	variables := ""
	if len(body.Variables) > 0 && string(body.Variables) != "{}" {
		variables = " " + strings.NewReplacer(`\"`, `"`, `"$`, `$`, `"`, ``).Replace(string(body.Variables))
	}
	fmt.Fprintf(&d.out, "%s %s%s: %s%s\n", turn, d.of.of.Subgraphs[graph].Name, at, body.Query, variables)
}

// drawn returns a value of a result or of an entity: the name of each field,
// the types that it is for after a slash, an exclamation mark where it cannot
// be null, and what is under it.
func drawn(n resolve.Node) string {
	switch n := n.(type) {
	case *resolve.Object:
		var fields []string
		for _, f := range n.Fields {
			text := string(f.Name)
			if s, ok := f.Value.(*resolve.StaticString); ok {
				text += "=" + strings.Replace(s.Value, schemaMark, "the value of ", 1)
			} else if path := strings.Join(f.Value.NodePath(), "."); path != text {
				text = path + " as " + text
			}
			for i, name := range f.OnTypeNames {
				text += map[bool]string{true: "/", false: "|"}[i == 0] + string(name)
			}
			if !f.Value.NodeNullable() {
				text += "!"
			}
			fields = append(fields, text+drawn(f.Value))
		}
		return "{" + strings.Join(fields, " ") + "}"
	case *resolve.Array:
		if !n.Item.NodeNullable() {
			return "[" + drawn(n.Item) + "!]"
		}
		return "[" + drawn(n.Item) + "]"
	default:
		return ""
	}
}
