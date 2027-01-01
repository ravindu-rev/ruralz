// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package planner

import (
	"errors"
	"fmt"
	"maps"
	"slices"
	"strconv"
	"strings"

	"github.com/wundergraph/graphql-go-tools/v2/pkg/engine/plan"
	"github.com/wundergraph/graphql-go-tools/v2/pkg/engine/resolve"

	"github.com/ravindu-rev/ruralz/internal/graphql/supergraph"
	"github.com/ravindu-rev/ruralz/internal/graphql/syntax"
	"github.com/ravindu-rev/ruralz/internal/jsonval"
)

// finish makes a Plan of what the engine planned for p, and shows that it is
// right.
func (e *engine) finish(p *supergraph.Prepared, raw plan.Plan) (*Plan, error) {
	f, err := e.collect(p, raw)
	if err != nil {
		return nil, err
	}
	data := responseOf(raw).Data
	if err := f.prove(data); err != nil {
		return nil, err
	}
	f.renames = make(map[string][]byte, len(p.Renames))
	for _, r := range p.Renames {
		f.renames[r.Key] = []byte(r.Client)
		f.size += nameBytes + int64(len(r.Client))
	}
	f.node(data)
	reads := map[string]bool{}
	for _, field := range p.Introspected {
		reads[field.Key] = true
	}
	for _, field := range data.Fields {
		// The plan has the name of the root type for each __schema and
		// __type, whose values come with the request.
		if s, ok := field.Value.(*resolve.StaticString); ok && len(s.Path) == 1 && reads[s.Path[0]] {
			field.Value = &resolve.StaticString{Path: s.Path, Value: schemaMark + s.Path[0]}
		}
	}
	top := &spot{values: []resolve.Node{data}}
	for _, s := range f.out.sources {
		s.fault = top.fault(s)
	}
	f.out.response.Fetches = behind(f.out.response.Fetches, data)
	f.out.size = f.size + fetchBytes
	return f.out, nil
}

// collect returns the requests that the engine planned for p, in a finisher.
func (e *engine) collect(p *supergraph.Prepared, raw plan.Plan) (*finisher, error) {
	response := responseOf(raw)
	f := &finisher{e: e, p: p, out: &Plan{Type: p.Type, response: response}, numbers: map[int]int{}, seen: map[*resolve.Object]bool{}}
	if s, ok := raw.(*plan.SubscriptionResponsePlan); ok {
		if err := f.open(&s.Response.Trigger); err != nil {
			return nil, err
		}
		f.turn++
	}
	if err := f.fetches(response.Fetches); err != nil {
		return nil, err
	}
	slices.Sort(f.out.Subgraphs)
	return f, nil
}

// prove shows that the requests give what the operation selects, in data.
func (f *finisher) prove(data *resolve.Object) error {
	operation, err := syntax.ParseExecutable(f.p.Text, 0)
	if err != nil {
		return err
	}
	proof := &proof{whole: f.e.whole, graphs: f.e.facts}
	err = proof.prove(rootOf(f.p.Type), operation.Operations[0].Selections, data, f.requests)
	if errors.Is(err, errLongProof) {
		return &refused{messageWork, err}
	}
	return err
}

// rootOf returns the name of the root type for operations of the type t, which
// is the same in every schema that the engine gets.
func rootOf(t syntax.OperationType) string {
	switch t {
	case syntax.Mutation:
		return "Mutation"
	case syntax.Subscription:
		return "Subscription"
	default:
		return "Query"
	}
}

// finisher goes through what the engine planned.
type finisher struct {
	e   *engine
	p   *supergraph.Prepared
	out *Plan
	// requests are those of the plan so far, and turn that of the next.
	requests []*request
	turn     int
	// numbers are those of the requests for a result by what the engine calls
	// them.
	numbers map[int]int
	// renames are the response keys that clients know by other names.
	renames map[string][]byte
	// size is what the plan takes, in bytes, with the objects that were seen.
	size int64
	seen map[*resolve.Object]bool
}

// fetches goes through the requests of the tree n: those of a sequence run one
// after the other, and those of a parallel node at one time.
func (f *finisher) fetches(n *resolve.FetchTreeNode) error {
	if n == nil {
		return nil
	}
	f.size += fetchBytes
	switch n.Kind {
	case resolve.FetchTreeNodeKindSequence:
		for _, child := range n.ChildNodes {
			if err := f.fetches(child); err != nil {
				return err
			}
		}
		return nil
	case resolve.FetchTreeNodeKindParallel:
		for _, child := range n.ChildNodes {
			if child.Kind != resolve.FetchTreeNodeKindSingle {
				return fmt.Errorf("the engine runs a %s in parallel", child.Kind)
			}
			f.size += fetchBytes
			if err := f.fetch(child.Item); err != nil {
				return err
			}
		}
	case resolve.FetchTreeNodeKindSingle:
		if err := f.fetch(n.Item); err != nil {
			return err
		}
	default:
		return fmt.Errorf("the engine has a %s among the requests", n.Kind)
	}
	f.turn++
	return nil
}

// open goes through the request that opens a subscription, and keeps it in the
// form that the Leg of the subgraph takes. The engine's own way to open one,
// which operations can share, is no part of the plan.
func (f *finisher) open(t *resolve.GraphQLSubscriptionTrigger) error {
	if err := f.request(t.SourceID, nil, &t.InputTemplate, nil); err != nil {
		return err
	}
	parts, err := partsOf(t.InputTemplate.Segments)
	if err != nil {
		return err
	}
	if parts, err = bodyOf(parts); err != nil {
		return err
	}
	f.parts(parts)
	asked := f.requests[0]
	f.out.opening = &opening{from: &source{graph: asked.graph, gives: keysOf(asked.selects)}, parts: parts}
	return nil
}

// keysOf returns the response keys of the fields that selects has, in fragments
// too.
func keysOf(selects []syntax.Selection) []string {
	var out []string
	for i := range selects {
		if s := &selects[i]; s.Kind == syntax.Field {
			out = append(out, s.ResponseKey())
		} else {
			out = append(out, keysOf(s.Selections)...)
		}
	}
	slices.Sort(out)
	return slices.Compact(out)
}

// fetch goes through one request, and has Ruralz write and send it in the
// place of the engine. That writes the objects that the request is for alone,
// where it asks for entities.
func (f *finisher) fetch(item *resolve.FetchItem) error {
	s := &source{number: f.out.Requests}
	f.out.Requests++
	f.out.sources = append(f.out.sources, s)
	var head, entity *resolve.InputTemplate
	foot := &resolve.InputTemplate{}
	switch fetch := item.Fetch.(type) {
	case *resolve.SingleFetch:
		head = &fetch.InputTemplate
		fetch.DataSource = s
	case *resolve.EntityFetch:
		head, entity, foot = &fetch.Input.Header, &fetch.Input.Item, &fetch.Input.Footer
		fetch.DataSource = s
	case *resolve.BatchEntityFetch:
		if len(fetch.Input.Items) != 1 {
			return fmt.Errorf("the engine asks for %d kinds of entities at once", len(fetch.Input.Items))
		}
		head, entity, foot = &fetch.Input.Header, &fetch.Input.Items[0], &fetch.Input.Footer
		fetch.DataSource = s
	default:
		return fmt.Errorf("the engine has a request of the kind %T", fetch)
	}
	info := item.Fetch.FetchInfo()
	if info == nil {
		return errors.New("the engine does not say which subgraph a request is for")
	}
	for i := range item.FetchPath {
		e := &item.FetchPath[i]
		e.TypeNames = f.called(e.TypeNames)
		f.size += nameBytes * int64(len(e.TypeNames)+len(e.Path))
		for j, key := range e.Path {
			s.at = append(s.at, level{key, j == len(e.Path)-1 && e.Kind == resolve.FetchItemPathElementKindArray})
		}
	}
	if err := f.request(info.DataSourceID, item.FetchPath, head, entity); err != nil {
		return err
	}
	asked := f.requests[len(f.requests)-1]
	s.graph, s.gives, s.entities, s.mutates = asked.graph, keysOf(asked.selects), entity != nil, asked.on == rootOf(syntax.Mutation)
	waits := item.Fetch.Dependencies()
	f.numbers[waits.FetchID] = s.number
	if s.entities {
		// Any other waits for its turn alone.
		s.needs = f.needs(waits.DependsOnFetchIDs)
	}
	for _, key := range s.gives {
		f.size += nameBytes + int64(len(key))
	}
	f.size += numberBytes * int64(len(s.needs))
	// The engine names the source of an answer that it cannot use.
	info.DataSourceName = markOf(s.number)
	before, err := partsOf(head.Segments)
	if err != nil {
		return err
	}
	after, err := partsOf(foot.Segments)
	if err != nil {
		return err
	}
	parts, err := bodyOf(slices.Concat(before, after))
	if err != nil {
		return err
	}
	f.parts(parts)
	s.head, s.foot = parts[:len(before):len(before)], parts[len(before):]
	head.Segments, foot.Segments = nil, nil
	if s.entities {
		head.Segments, foot.Segments = textOnly("["), textOnly("]")
		by := &entity.Segments[0]
		by.Renderer = &counted{by.Renderer, s.number}
	}
	return nil
}

// textOnly returns what has the engine write text and nothing else.
func textOnly(text string) []resolve.TemplateSegment {
	return []resolve.TemplateSegment{{SegmentType: resolve.StaticSegmentType, Data: []byte(text)}}
}

// needs returns the numbers of the requests ids and of those that they need.
// What opened a subscription has no number.
func (f *finisher) needs(ids []int) []int {
	var out []int
	for _, id := range ids {
		if n, ok := f.numbers[id]; ok {
			out = append(append(out, n), f.out.sources[n].needs...)
		}
	}
	slices.Sort(out)
	return slices.Compact(out)
}

// called returns the names that objects of the types have in the data on the
// way to a result: those of the types, and of each interface that a subgraph
// has an object type in place of. The engine looks for the former alone, and
// would send no request for objects whose own names come with a later one.
func (f *finisher) called(types []string) []string {
	out := types[:len(types):len(types)]
	for _, name := range types {
		for _, g := range f.e.facts {
			if as, ok := g.stands[name]; ok && !slices.Contains(out, as) {
				out = append(out, as)
			}
		}
	}
	return out
}

// parts adds what the parts of a request take.
func (f *finisher) parts(all []part) {
	for i := range all {
		f.size += partBytes + int64(len(all[i].text))
		if all[i].given == nil {
			continue
		}
		for _, m := range all[i].given.members {
			f.size += partBytes + int64(len(m.name))
		}
	}
}

// request notes a request to the data source called id for the objects at the
// path. head begins with its operation, and entity writes what it says of an
// entity, nil for one that does not ask for entities.
func (f *finisher) request(id string, path []resolve.FetchItemPathElement, head, entity *resolve.InputTemplate) error {
	i, err := strconv.Atoi(id)
	if err != nil || i < 0 || i >= len(f.e.sources) {
		return fmt.Errorf("the engine asks a subgraph %q", id)
	}
	if !slices.Contains(f.out.Subgraphs, i) {
		f.out.Subgraphs = append(f.out.Subgraphs, i)
	}
	r := &request{graph: i, turn: f.turn}
	for i := range path {
		for j, key := range path[i].Path {
			if j == 0 {
				r.path = append(r.path, hop{key: key, types: path[i].TypeNames, element: &path[i]})
			} else {
				r.path = append(r.path, hop{key: key})
			}
		}
	}
	text, err := queryOf(head)
	if err != nil {
		return err
	}
	d, err := syntax.ParseExecutable(text, 0)
	if err != nil {
		return err
	}
	o := &d.Operations[0]
	r.on, r.selects, r.variables = rootOf(o.Type), o.Selections, variablesOf(head)
	if entity != nil {
		if len(o.Selections) != 1 || o.Selections[0].Name != "_entities" {
			return errors.New("the engine asks for entities by another field than _entities")
		}
		r.selects = o.Selections[0].Selections
		if r.given, err = representation(entity); err != nil {
			return err
		}
		f.node(r.given)
	}
	f.requests = append(f.requests, r)
	return nil
}

// queryOf returns the operation in the request that t begins to write.
func queryOf(t *resolve.InputTemplate) (string, error) {
	var text []byte
	for i := range t.Segments {
		if s := &t.Segments[i]; s.SegmentType == resolve.StaticSegmentType {
			text = append(text, s.Data...)
		} else {
			text = append(text, "null"...)
		}
	}
	return queryIn(text)
}

// queryIn returns the operation in the text of a request, which nothing that
// is no JSON may come before. Those for a query and a mutation begin with it,
// and those that open a subscription have it after the variables.
func queryIn(text []byte) (string, error) {
	s := jsonval.NewScanner(text, jsonval.ScanOptions{MaxDepth: jsonval.MaxDepthLimit, AllowDuplicateNames: true})
	for name := ""; ; {
		token, err := s.Next()
		if err != nil {
			return "", errors.New("the engine has a request without an operation")
		}
		switch {
		case token.Kind == jsonval.KindName && s.Depth() == 2:
			name = s.Text(token)
		case token.Kind == jsonval.KindString && s.Depth() == 2 && name == "query":
			return s.Text(token), nil
		default:
		}
	}
}

// variablesOf returns the variables of the operation behind those of the
// request that t writes. The text before each value ends with the name.
func variablesOf(t *resolve.InputTemplate) map[string]string {
	out := map[string]string{}
	for i := 1; i < len(t.Segments); i++ {
		s := &t.Segments[i]
		if s.VariableKind != resolve.ContextVariableKind || len(s.VariableSourcePath) != 1 {
			continue
		}
		before := strings.TrimSuffix(string(t.Segments[i-1].Data), `":`)
		out[before[strings.LastIndexByte(before, '"')+1:]] = s.VariableSourcePath[0]
	}
	return out
}

// node goes through a value of the result or of an entity, and adds what it
// takes. The fields get the names that clients know them by. What the engine
// knows of where each field comes from has served then, and goes, for it is
// most of what a plan would take in the cache, and the object types that a
// value can have are those that all plans share.
func (f *finisher) node(n resolve.Node) {
	object, is := n.(*resolve.Object)
	if is && f.seen[object] {
		return
	}
	f.size += nodeBytes
	for _, name := range n.NodePath() {
		f.size += nameBytes + int64(len(name))
	}
	switch n := n.(type) {
	case *resolve.Array:
		f.node(n.Item)
	case *resolve.Object:
		f.seen[n] = true
		var shared bool
		if n.PossibleTypes, shared = f.e.share(n.TypeName, n.PossibleTypes); !shared {
			f.names(maps.Keys(n.PossibleTypes))
		}
		f.names(maps.Keys(n.InaccessibleTypes))
		for _, field := range n.Fields {
			field.Info = nil
			f.size += fieldBytes + int64(typeBytes*len(field.OnTypeNames))
			if to, ok := f.renames[string(field.Name)]; ok {
				// All fields have the one text of it: a fragment puts a name
				// that is as long as a request at any number of places.
				field.Name = to
			} else {
				f.size += int64(len(field.Name))
			}
			f.node(field.Value)
		}
	case *resolve.Enum:
		f.names(slices.Values(n.Values))
		f.names(slices.Values(n.InaccessibleValues))
	default:
	}
}
