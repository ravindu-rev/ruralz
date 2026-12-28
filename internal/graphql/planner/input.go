// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package planner

import (
	"bytes"
	"errors"
	"slices"

	"github.com/wundergraph/graphql-go-tools/v2/pkg/engine/resolve"

	"github.com/ravindu-rev/ruralz/internal/jsonval"
)

// part is a piece of a request to a subgraph: a text, or the variables of a
// given.
type part struct {
	text  []byte
	given *given
}

// given stands for the variables of an operation that are side by side in a
// request: those that have a value, with their names. Ruralz writes them, and
// not the engine. That reads the values from a tree, which takes some forty
// times the memory of their text, and writes null for a variable without a
// value, to take it out again before a query is sent, by a search through all
// of the text for each. From a request that opens a subscription it does not
// take it out, though null and nothing are not the same.
type given struct {
	members []member
	// before and after say on which side of each member a comma stands, for
	// there are other members on that side. With neither there are commas
	// between those that have a value.
	before, after bool
}

// member is a variable of the operation, and the text before its value, the
// name that the request has for it.
type member struct {
	name     []byte
	variable string
}

// write adds what the parts write with the values of the variables to dst.
func write(dst []byte, parts []part, values map[string][]byte) []byte {
	for i := range parts {
		dst = append(dst, parts[i].text...)
		if g := parts[i].given; g != nil {
			dst = g.write(dst, values)
		}
	}
	return dst
}

func (g *given) write(dst []byte, values map[string][]byte) []byte {
	comma := g.before
	for _, m := range g.members {
		value, ok := values[m.variable]
		if !ok {
			continue
		}
		if comma {
			dst = append(dst, ',')
		}
		dst = append(append(dst, m.name...), value...)
		if g.after {
			dst = append(dst, ',')
		} else {
			comma = true
		}
	}
	return dst
}

// lengthOf returns how many bytes write adds, or some more, one for each
// variable at most.
func lengthOf(parts []part, values map[string][]byte) int64 {
	n := 0
	for i := range parts {
		n += len(parts[i].text)
		if parts[i].given == nil {
			continue
		}
		for _, m := range parts[i].given.members {
			if value, ok := values[m.variable]; ok {
				n += len(m.name) + len(value) + 1
			}
		}
	}
	return int64(n)
}

// errInput is why a plan is refused whose requests are not in the form that
// the engine gives them.
var errInput = errors.New("the engine has a request of another form")

// partsOf returns the parts of what the engine would write by the segments of
// a request: the variables of the operation that stand side by side there, each
// after its name, are one.
func partsOf(segments []resolve.TemplateSegment) ([]part, error) {
	var out []part
	for i := range segments {
		s := &segments[i]
		if s.SegmentType == resolve.StaticSegmentType {
			out = append(out, part{text: s.Data})
			continue
		}
		if s.VariableKind != resolve.ContextVariableKind || len(s.VariableSourcePath) != 1 || len(out) == 0 || out[len(out)-1].given != nil {
			return nil, errInput
		}
		before := &out[len(out)-1]
		text, named := bytes.CutSuffix(before.text, []byte(`":`))
		start := bytes.LastIndexByte(text, '"')
		if !named || start < 1 {
			return nil, errInput
		}
		m := member{name: before.text[start:], variable: s.VariableSourcePath[0]}
		rest := before.text[:start]
		if string(rest) == "," && len(out) > 1 && out[len(out)-2].given != nil {
			out = out[:len(out)-1]
			run := out[len(out)-1].given
			run.members = append(run.members, m)
			continue
		}
		run := &given{members: []member{m}}
		switch rest[start-1] {
		case ',':
			run.before = true
			rest = rest[:start-1]
		case '{':
		default:
			return nil, errInput
		}
		before.text = rest
		out = append(out, part{given: run})
	}
	for i := range out {
		run := out[i].given
		if run == nil {
			continue
		}
		if i+1 == len(out) || len(out[i+1].text) == 0 {
			return nil, errInput
		}
		if next := &out[i+1]; next.text[0] == ',' && !run.before {
			run.after = true
			next.text = next.text[1:]
		}
	}
	return out, nil
}

// opening is the request that opens a subscription. The errors of an event are
// those of its answer.
type opening struct {
	from  *source
	parts []part
}

// request returns the request with the values of the variables.
func (o *opening) request(values map[string][]byte) []byte {
	return write(make([]byte, 0, lengthOf(o.parts, values)), o.parts, values)
}

// bodyOf returns what of the parts of a request writes its body: the engine
// has that in an object with the URL and more. The entities that a request
// asks for stand between two of the parts.
func bodyOf(all []part) ([]part, error) {
	var text []byte
	for i := range all {
		text = append(text, all[i].text...)
	}
	s := jsonval.NewScanner(text, jsonval.ScanOptions{MaxDepth: jsonval.MaxDepthLimit})
	for {
		name, err := s.Next()
		if err != nil {
			return nil, errInput
		}
		if name.Kind != jsonval.KindName || s.Depth() != 1 || s.Text(name) != "body" {
			continue
		}
		body, err := s.Next()
		for err == nil && s.Depth() > 1 {
			_, err = s.Next()
		}
		parts := slices.Clone(all)
		first, last, rest := &parts[0], &parts[len(parts)-1], len(text)-s.Offset()
		// Both brackets of the body are in the outer parts, so no variable is
		// beside it.
		if err != nil || body.Kind != jsonval.KindObjectStart || len(last.text) <= rest || len(first.text) <= body.Offset {
			return nil, errInput
		}
		// There may be one part alone, so its end goes first.
		last.text = last.text[:len(last.text)-rest]
		first.text = first.text[body.Offset:]
		return parts, nil
	}
}
