// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package transcode_test

import (
	"net/url"
	"slices"
	"strings"
	"testing"

	"github.com/ravindu-rev/ruralz/internal/grpc/argschema"
	"github.com/ravindu-rev/ruralz/internal/grpc/descriptor"
	"github.com/ravindu-rev/ruralz/internal/grpc/httprule"
)

// sample returns a text that a value with a schema of argschema may have in a path or a
// query.
func sample(tb testing.TB, types *argschema.Types, schema map[string]any) string {
	tb.Helper()
	if ref, ok := schema["$ref"].(string); ok {
		return types.Schemas()[ref]["enum"].([]any)[0].(string)
	}
	if items, ok := schema["items"].(map[string]any); ok {
		return sample(tb, types, items)
	}
	pattern, _ := schema["pattern"].(string)
	switch typ := schema["type"]; {
	case typ == "boolean":
		return "true"
	case typ != "string":
		return "1"
	case schema["format"] == "date-time":
		return "2026-01-02T03:04:05Z"
	case strings.HasSuffix(pattern, "s$"):
		return "1s"
	case schema["contentEncoding"] == "base64":
		return "YWI="
	default:
		return "a"
	}
}

// partsOf returns the parts of the requests of b, those with the HTTP method of the rule or
// POST for one of every method, and one of its paths.
func partsOf(tb testing.TB, types *argschema.Types, b *httprule.Binding) (p *argschema.Parts, method, path string) {
	tb.Helper()
	if method = b.HTTPMethod(); method == httprule.AnyMethod {
		method = "POST"
	}
	segments := slices.Clone(b.Template().Segments())
	for i := range segments {
		if segments[i].Kind == httprule.Rest {
			segments[i].Kind = httprule.One
		}
	}
	p, err := types.Parts(b, method, segments)
	if err != nil {
		tb.Fatal(err)
	}
	var text strings.Builder
	values := p.Path
	for _, s := range segments {
		text.WriteByte('/')
		if s.Kind == httprule.Literal {
			text.WriteString(s.Text)
			continue
		}
		text.WriteString(url.PathEscape(sample(tb, types, values[0])))
		values = values[1:]
	}
	if len(segments) == 0 {
		text.WriteByte('/')
	}
	if verb := b.Template().Verb(); verb != "" {
		text.WriteString(":" + verb)
	}
	return p, method, text.String()
}

// again reports whether the names of a parameter lead into a message type that is around
// them already.
func again(m *descriptor.Message, name string) bool {
	entered := []*descriptor.Message{m}
	for part := range strings.SplitSeq(name, ".") {
		f := m.ByJSON([]byte(part))
		if f == nil || !f.IsMessage() {
			return false
		}
		if m = f.Message(); slices.Contains(entered, m) {
			return true
		}
		entered = append(entered, m)
	}
	return false
}

// TestPartsAreThoseOfRequests: a Node reads each parameter that argschema tells of the
// requests of a rule, and the requests of a message have no other one but those that lead
// into a type inside itself.
func TestPartsAreThoseOfRequests(t *testing.T) {
	read, sent := 0, 0
	for seed := range uint64(200) {
		s := randomService(t, seed)
		r := newRandomCalls(s, seed)
		for _, b := range s.t.Bindings() {
			types := argschema.NewTypes("")
			p, method, path := partsOf(t, types, b)
			// Only a required field that one parameter leaves out may be missing.
			fits := func(line string) error {
				_, err := readRequest(t, s.t, nil, b, request(t, line, ""), noLimit)
				if err != nil && strings.Contains(err.Error(), "is required") {
					return nil
				}
				return err
			}
			if fits(method+" "+path) != nil {
				// Several segments are the value of a number: no path is one of the rule.
				p.Query = nil
			}
			for _, q := range p.Query {
				line := method + " " + path + "?" + url.QueryEscape(q.Name) + "=" + url.QueryEscape(sample(t, types, q.Schema))
				if err := fits(line); err != nil {
					t.Fatalf("seed %d: %s of the rule %s: %v", seed, line, b.Template(), err)
				}
				read++
			}
			for range 6 {
				rule, req, err := writeRequest(t, s.t, b.Method(), r.message(t, b.Method().Input()), noLimit)
				if err != nil {
					continue
				}
				told, _, _ := partsOf(t, types, rule)
				for part := range strings.SplitSeq(req.Query, "&") {
					if part == "" {
						continue
					}
					name, _, _ := strings.Cut(part, "=")
					if name, err = url.QueryUnescape(name); err != nil {
						t.Fatal(err)
					}
					sent++
					if !slices.ContainsFunc(told.Query, func(q argschema.Parameter) bool { return q.Name == name }) && !again(b.Method().Input(), name) {
						t.Fatalf("seed %d: a request of the rule %s has the parameter %s, and it is told of %+v", seed, rule.Template(), name, told.Query)
					}
				}
			}
		}
	}
	if read < 1000 || sent < 1000 {
		t.Errorf("%d and %d parameters show little", read, sent)
	}
}
