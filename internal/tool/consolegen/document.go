// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strings"

	"github.com/ravindu-rev/ruralz/internal/config/profile"
	"github.com/ravindu-rev/ruralz/internal/config/tree"
)

// api is what the Console needs of the OpenAPI document, in the
// document's order.
type api struct {
	schemas    []schema
	operations []operation
	names      map[string]bool // the component schemas' names
}

// schema is one component schema.
type schema struct {
	name string
	node *tree.Node
}

// operation is one operation with the types of what it takes and gives.
type operation struct {
	name, summary, method, path, role string
	scoped, stepUp, public            bool
	pathParams, queryParams           []param
	// body is the JSON request body's schema, nil without one, and
	// bodyMedia the media type of any other body.
	body      *tree.Node
	bodyMedia string
	// answers are the schemas of the JSON answers, and download the media
	// type of any other answer; an operation without content has neither.
	answers  []*tree.Node
	download string
}

// param is one path or query parameter.
type param struct {
	name, doc string
	required  bool
	schema    *tree.Node
}

// mediaJSON is the media type of the API's bodies and answers.
const mediaJSON = "application/json"

// refSchemas and the other prefixes are the only references the document
// uses.
const (
	refSchemas    = "#/components/schemas/"
	refParameters = "#/components/parameters/"
	refResponses  = "#/components/responses/"
)

// errAt returns an error at a node's line.
func errAt(n *tree.Node, format string, args ...any) error {
	line := int32(0)
	if n != nil {
		line = n.Pos.Line
	}
	return fmt.Errorf("%s:%d: %s", documentName, line, fmt.Sprintf(format, args...))
}

// read parses an OpenAPI document into the model.
func read(ctx context.Context, document []byte) (*api, error) {
	docs, ds, err := profile.Parse(ctx, document, 0, documentName, profile.FormatYAML, profile.Options{})
	if err != nil {
		return nil, err
	}
	if len(ds) > 0 {
		return nil, fmt.Errorf("%s", ds[0].AppendText(nil))
	}
	if len(docs) != 1 {
		return nil, fmt.Errorf("%s holds %d documents, not one", documentName, len(docs))
	}
	r := reader{root: docs[0].Root}
	a := &api{names: map[string]bool{}}
	components, _ := r.root.Get("components")
	schemas, _ := components.Get("schemas")
	if schemas == nil || schemas.Kind != tree.KindMap {
		return nil, errors.New(documentName + ": no component schemas")
	}
	for _, m := range schemas.Members {
		if err := checkSchemaName(m); err != nil {
			return nil, err
		}
		a.names[m.Key] = true
		a.schemas = append(a.schemas, schema{name: m.Key, node: m.Value})
	}
	if !a.names[roleSchema] {
		return nil, fmt.Errorf("%s: no schema %s, the roles x-ruralz-role names", documentName, roleSchema)
	}
	paths, _ := r.root.Get("paths")
	if paths == nil || paths.Kind != tree.KindMap {
		return nil, errors.New(documentName + ": no paths")
	}
	seen := map[string]bool{}
	for _, p := range paths.Members {
		ops, err := r.pathItem(p)
		if err != nil {
			return nil, err
		}
		for _, op := range ops {
			if seen[op.name] {
				return nil, errAt(p.Value, "operation %s is documented twice", op.name)
			}
			seen[op.name] = true
			a.operations = append(a.operations, op)
		}
	}
	return a, nil
}

// roleSchema is the schema that enumerates the built-in roles, and
// keyIncludes its extension that lists the roles each one includes.
// keyOperations, on a request member, lists the only operations a request
// that sets the member may name.
const (
	roleSchema    = "Role"
	keyIncludes   = "x-ruralz-includes"
	keyOperations = "x-ruralz-operations"
)

// reservedNames are the names the generated file declares itself or takes
// from TypeScript, which no schema may have.
func reservedNames() []string {
	return []string{"DateTime", "Operation", "OperationName", "OperationTypes", "Record", "Readonly", "Blob"}
}

// checkSchemaName refuses a schema name that is no TypeScript type name or
// that the generated file already uses.
func checkSchemaName(m tree.Member) error {
	if !regexp.MustCompile(`^[A-Z][A-Za-z0-9]*$`).MatchString(m.Key) || slices.Contains(reservedNames(), m.Key) {
		return errAt(m.Value, "schema name %s does not name a type of the generated file", m.Key)
	}
	return nil
}

// reader reads operations and follows references.
type reader struct{ root *tree.Node }

// text returns a string member, empty when absent.
func text(n *tree.Node, key string) string {
	if v, ok := n.Get(key); ok && v.Kind == tree.KindString {
		return v.Text
	}
	return ""
}

// flagOf returns a boolean member, false when absent.
func flagOf(n *tree.Node, key string) bool {
	v, ok := n.Get(key)
	return ok && v.Kind == tree.KindBool && v.Bool
}

// follow resolves a reference with the given prefix; a node without $ref
// is returned as it is.
func (r reader) follow(n *tree.Node, prefix string) (*tree.Node, error) {
	ref := text(n, "$ref")
	if ref == "" {
		return n, nil
	}
	name, ok := strings.CutPrefix(ref, prefix)
	at := r.root
	for _, key := range append(strings.Split(strings.Trim(strings.TrimPrefix(prefix, "#"), "/"), "/"), name) {
		at, _ = at.Get(key)
	}
	if !ok || at == nil {
		return nil, errAt(n, "reference %s resolves to nothing under %s", ref, prefix)
	}
	return at, nil
}

// methods are the HTTP methods of a path item.
func methods() []string { return []string{"get", "put", "post", "delete", "patch"} }

// pathItem reads the operations of one path.
func (r reader) pathItem(p tree.Member) ([]operation, error) {
	if p.Value.Kind != tree.KindMap {
		return nil, errAt(p.Value, "path %s is not an object", p.Key)
	}
	shared, _ := p.Value.Get("parameters")
	var out []operation
	for _, m := range p.Value.Members {
		switch {
		case slices.Contains(methods(), m.Key):
			op, err := r.operation(p.Key, m.Key, m.Value, shared)
			if err != nil {
				return nil, err
			}
			out = append(out, op)
		case m.Key != "parameters" && m.Key != "summary" && m.Key != "description":
			return nil, errAt(m.Value, "path %s has the member %s, which consolegen does not know", p.Key, m.Key)
		}
	}
	return out, nil
}

// operation reads one operation.
func (r reader) operation(path, method string, n, shared *tree.Node) (operation, error) {
	op := operation{
		name: text(n, "operationId"), summary: text(n, "summary"), method: strings.ToUpper(method), path: path,
		role: text(n, "x-ruralz-role"), scoped: flagOf(n, "x-ruralz-scoped"), stepUp: flagOf(n, "x-ruralz-step-up"),
	}
	if op.name == "" {
		return op, errAt(n, "%s %s has no operationId", op.method, path)
	}
	for _, key := range []string{"x-ruralz-role", "x-ruralz-step-up"} {
		if _, ok := n.Get(key); !ok {
			return op, errAt(n, "%s has no %s", op.name, key)
		}
	}
	if s, ok := n.Get("security"); ok {
		op.public = s.Kind == tree.KindList && len(s.Items) == 0
	}
	if err := r.parameters(&op, shared); err != nil {
		return op, err
	}
	own, _ := n.Get("parameters")
	if err := r.parameters(&op, own); err != nil {
		return op, err
	}
	if err := checkPath(n, op); err != nil {
		return op, err
	}
	if err := r.requestBody(&op, n); err != nil {
		return op, err
	}
	return op, r.responses(&op, n)
}

// parameters adds the path and query parameters of a list; a header
// parameter is the client's, which sets X-Ruralz-TOTP by the step-up flag.
func (r reader) parameters(op *operation, list *tree.Node) error {
	if list == nil {
		return nil
	}
	for _, item := range list.Items {
		n, err := r.follow(item, refParameters)
		if err != nil {
			return err
		}
		s, _ := n.Get("schema")
		p := param{name: text(n, "name"), doc: text(n, "description"), required: flagOf(n, "required"), schema: s}
		if s == nil {
			return errAt(n, "parameter %s of %s has no schema", p.name, op.name)
		}
		switch text(n, "in") {
		case "path":
			op.pathParams = append(op.pathParams, p)
		case "query":
			op.queryParams = append(op.queryParams, p)
		case "header":
		default:
			return errAt(n, "parameter %s of %s is in %q, which consolegen does not know", p.name, op.name, text(n, "in"))
		}
	}
	return nil
}

// checkPath holds the parameters in the path to the documented ones.
func checkPath(n *tree.Node, op operation) error {
	var documented, used []string
	for _, p := range op.pathParams {
		documented = append(documented, p.name)
	}
	for _, m := range regexp.MustCompile(`\{([^}]*)\}`).FindAllStringSubmatch(op.path, -1) {
		used = append(used, m[1])
	}
	slices.Sort(documented)
	slices.Sort(used)
	if !slices.Equal(documented, used) {
		return errAt(n, "%s documents the path parameters %v, and its path %s has %v", op.name, documented, op.path, used)
	}
	return nil
}

// requestBody reads the one media type of a request body.
func (r reader) requestBody(op *operation, n *tree.Node) error {
	b, ok := n.Get("requestBody")
	if !ok {
		return nil
	}
	content, _ := b.Get("content")
	if content == nil || len(content.Members) != 1 {
		return errAt(b, "the body of %s needs one media type", op.name)
	}
	m := content.Members[0]
	if m.Key != mediaJSON {
		op.bodyMedia = m.Key
		return nil
	}
	if op.body, _ = m.Value.Get("schema"); op.body == nil {
		return errAt(b, "the body of %s has no schema", op.name)
	}
	return nil
}

// responses reads the successful answers: JSON ones by their schemas, or
// one download of another media type.
func (r reader) responses(op *operation, n *tree.Node) error {
	all, _ := n.Get("responses")
	successes := 0
	if all != nil {
		for _, m := range all.Members {
			if !strings.HasPrefix(m.Key, "2") {
				continue
			}
			successes++
			resp, err := r.follow(m.Value, refResponses)
			if err != nil {
				return err
			}
			content, ok := resp.Get("content")
			if !ok {
				continue
			}
			for _, media := range content.Members {
				s, _ := media.Value.Get("schema")
				switch {
				case media.Key != mediaJSON && op.download != "" && op.download != media.Key:
					return errAt(resp, "%s answers two media types besides JSON", op.name)
				case media.Key != mediaJSON:
					op.download = media.Key
				case s == nil:
					return errAt(resp, "the answer of %s has no schema", op.name)
				default:
					op.answers = append(op.answers, s)
				}
			}
		}
	}
	switch {
	case successes == 0:
		return errAt(n, "%s documents no successful answer", op.name)
	case op.download != "" && len(op.answers) > 0:
		return errAt(n, "%s answers both JSON and %s", op.name, op.download)
	}
	return nil
}
