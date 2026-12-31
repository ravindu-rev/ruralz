// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

// Package check is the offline side of the authz.opa Policy type
// (docs/architecture/08-security-and-identity.md "OPA and Cedar schemas",
// docs/adr/0019-expressions-authorization-comprehension-stop.md): the Rego
// compile every binary runs, under the built-in allowlist and the Policy's
// caps, at stage J for an inline module and at the online stage and the
// Node's activation for a policy artifact; the analysis of what the Rego
// reads of a request, which places the Policy in its Phase; and the stage H
// config rules. It links OPA's ast package alone, never the evaluator, so the
// CLI and Ruralz Control validate Rego without linking what the evaluator
// links, while the authz.opa Filter, which only ruralzd links, evaluates what
// this package compiled
// (docs/engineering/01-tech-stack-and-libraries.md "Dependency graph").
//
// # Compile
//
// Modules parse as Rego v1 and compile under Capabilities: a module that
// fails to parse or compile, calls a built-in outside Allowed, or defines
// a rule at a path the data document holds is RZ-CFG-053. The data
// document is at most MaxDataBytes of canonical JSON per Policy, else
// RZ-CFG-046. An engine is keyed by the digest of its canonical content,
// its modules by name and its data, so identical engines compile once and
// count once toward the Revision-wide ceiling (hub.UsageTotal), each
// estimated at its canonical bytes times hub.EngineMemoryFactor.
//
// # Policy artifacts
//
// A policy artifact's Rego module layers compile together, each named by
// its title; its data layers follow OPA's bundle convention: a layer titled
// a/b/data.json holds a JSON object placed at data.a.b, data.json one at
// the root, and two layers that define one path are RZ-CFG-053. A Cedar
// layer, a layer of another media type, or a missing, malformed or
// repeated title is RZ-CFG-054.
//
// # Input
//
// What the modules and the query refer to under input, once they are compiled, is all that
// they can read of it: a member that a reference names by constant names, with everything
// in it, and the whole of a value that a reference takes a key of that is computed at
// evaluation, or that is used as it is, as in walk(input.request.body, x). A Node makes no
// more of the input for them (Program.Reads).
//
// So Rego reads the request body when it refers to input.request.body, or to input or
// input.request whole or by a key computed at evaluation, which may be body. A Policy that
// might read the body decides in onRequestBody, where the body exists. An inline module is
// analyzed; a bundle declares it with readsBody, and Rego that reads the body of a bundle
// without that declaration is RZ-CFG-053, since it would read null.
//
// # Built-ins
//
// A Node counts the work of the built-ins whose work grows with the values of a call
// (docs/architecture/08-security-and-identity.md "Authorization"). So once the modules
// or a query have compiled, each call of such a built-in, and each with that names it, gets
// the name of the function that counts in the place of OPA's (Counted). What Rego may say
// and what a message says of it is the same as without that.
package check

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"path"
	"slices"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/open-policy-agent/opa/v1/ast"

	"github.com/ravindu-rev/ruralz/internal/config/diag"
	"github.com/ravindu-rev/ruralz/internal/config/hub"
	"github.com/ravindu-rev/ruralz/internal/expr"
	"github.com/ravindu-rev/ruralz/pkg/config/v1alpha1"
)

// Type is the Policy type this package checks.
const Type = v1alpha1.PolicyTypeAuthzOPA

// CodeConfig is RZ-CFG-005: a query that is no Rego reference into data,
// or a config that breaks its presence rules.
const CodeConfig = "RZ-CFG-005"

// MaxDataBytes is the most data one Policy serves, in canonical JSON
// bytes: 16 MiB (target).
const MaxDataBytes = 16 << 20

// inlineModule names an inline module in Rego's messages.
const inlineModule = "module"

// keyPrefix starts the canonical content an engine key hashes.
const keyPrefix = "ruralz.authz.opa.v1\n"

// Program is one compiled authz.opa engine: hub.CompiledEngine.Value.
type Program struct {
	// Compiler holds the modules compiled under Capabilities, which call the Counted
	// built-ins by the names there. It is read only: the Filter compiles queries on it.
	Compiler *ast.Compiler
	// Data is the data document, an object.
	Data ast.Object
	// Key is the engine key, as hub.EngineUsage.Key.
	Key string
}

// Reads returns the part of the input that query can read, by itself and through the
// modules (package documentation, "Input").
func (p *Program) Reads(query string) *expr.Excerpt { return reads(p.Compiler, query) }

// ReadsBody reports whether query can read input.request.body.
func (p *Program) ReadsBody(query string) bool { return readsBody(p.Reads(query)) }

// Query is a compiled query, as an evaluator runs it. It is read only.
type Query struct {
	// Compiler compiled the query, and Body is what it made of it. Like the Program,
	// it calls the Counted built-ins by the names there.
	Compiler ast.QueryCompiler
	Body     ast.Body
	// Value is the variable that holds the value of the query in a result of Body. A
	// value that is not defined or false has no result.
	Value ast.Var
}

// Query compiles query, a Rego reference into data (QueryProblem).
func (p *Program) Query(query string) (*Query, error) {
	ref, err := ast.ParseRef(query)
	if err != nil {
		return nil, err
	}
	value := ast.VarTerm(ast.WildcardPrefix + "value")
	q := &Query{
		Compiler: p.Compiler.QueryCompiler().WithContext(ast.NewQueryContext()).WithEnablePrintStatements(false),
		Value:    value.Value.(ast.Var),
	}
	q.Body, err = q.Compiler.Compile(ast.NewBody(ast.Equality.Expr(ast.NewTerm(ref), value), ast.NewExpr(value)))
	if err != nil {
		return nil, err
	}
	count(q.Body, countedNames())
	return q, nil
}

// Engine is the authz.opa hub.Engine. Build it with New; it is immutable
// and safe for concurrent use.
type Engine struct {
	// caps are Capabilities and the declarations of the Counted built-ins.
	caps *ast.Capabilities
	// counted is countedNames.
	counted map[string]*ast.Term
}

var _ hub.Engine = (*Engine)(nil)

// New returns the authz.opa Engine.
func New() *Engine {
	caps := Capabilities()
	for _, b := range Counted() {
		caps.Builtins = append(caps.Builtins, b)
	}
	return &Engine{caps: caps, counted: countedNames()}
}

// countedNames returns the name under which a Program calls each Counted built-in, by the
// name that Rego has for it.
func countedNames() map[string]*ast.Term {
	out := map[string]*ast.Term{}
	for name, b := range Counted() {
		out[name] = ast.NewTerm(b.Ref())
	}
	return out
}

// count gives the Counted built-ins the names of countedNames in x, a compiled module or
// query: where it calls one, and where a with replaces one or puts one in the place of
// a function.
func count(x any, names map[string]*ast.Term) {
	rename := func(t **ast.Term) {
		if ref, ok := (*t).Value.(ast.Ref); ok {
			if name := names[ref.String()]; name != nil {
				*t = name
			}
		}
	}
	ast.WalkExprs(x, func(e *ast.Expr) bool {
		if e.IsCall() {
			rename(&e.Terms.([]*ast.Term)[0])
		}
		for _, w := range e.With {
			rename(&w.Target)
			rename(&w.Value)
		}
		return false
	})
}

// module is one Rego module: its name in messages and its source.
type module struct {
	name, src string
}

// config returns cfg as an authz.opa config, nil for any other value.
func config(cfg any) *v1alpha1.AuthzOPAConfig {
	switch c := cfg.(type) {
	case *v1alpha1.AuthzOPAConfig:
		return c
	case v1alpha1.AuthzOPAConfig:
		return &c
	default:
		return nil
	}
}

// ReadsRequestBody reports whether cfg's query over its inline module may
// read the request body; a module that does not compile reads none, as stage
// J reports it. A config naming a bundle, or of another type, reads none
// here: readsBody declares a bundle's.
func (e *Engine) ReadsRequestBody(cfg any) (bool, error) {
	c := config(cfg)
	if c == nil || c.Bundle != "" || c.Module == "" {
		return false, nil
	}
	compiler, errs := e.compileModules([]module{{name: inlineModule, src: c.Module}}, nil)
	if len(errs) > 0 {
		return false, nil
	}
	return readsBody(reads(compiler, c.Query)), nil
}

// Inline compiles cfg's inline module and data (package documentation,
// "Compile"): nil without findings for a config naming a bundle.
func (e *Engine) Inline(ctx context.Context, cfg any) (*hub.CompiledEngine, []hub.EngineFinding, error) {
	if err := ctx.Err(); err != nil {
		return nil, nil, err
	}
	c := config(cfg)
	if c == nil || c.Bundle != "" || c.Module == "" {
		return nil, nil, nil
	}
	data := c.Data
	if data == nil {
		data = map[string]any{}
	}
	doc, err := canonicalJSON(data)
	if err != nil {
		return nil, []hub.EngineFinding{{Code: hub.CodeEngineCompile, Path: field("data"), Message: "data is not JSON: " + err.Error()}}, nil //nolint:nilerr // the error is the finding
	}
	if len(doc) > MaxDataBytes {
		return nil, []hub.EngineFinding{{
			Code: hub.CodeEngineLimit, Path: field("data"),
			Message: fmt.Sprintf("data holds %d bytes of canonical JSON, more than the %d an authz.opa Policy serves", len(doc), MaxDataBytes),
		}}, nil
	}
	ce, fs, err := e.compile(ctx, []module{{name: inlineModule, src: c.Module}}, data, doc, func(_ string, line string) hub.EngineFinding {
		return hub.EngineFinding{Code: hub.CodeEngineCompile, Path: field("module"), Message: line}
	})
	return ce, fs, err
}

// Artifact compiles the layers of cfg's bundle (package documentation,
// "Policy artifacts").
func (e *Engine) Artifact(ctx context.Context, cfg any, layers []hub.PolicyLayer) (*hub.CompiledEngine, []hub.EngineFinding, error) {
	if err := ctx.Err(); err != nil {
		return nil, nil, err
	}
	c := config(cfg)
	if c == nil || c.Bundle == "" {
		return nil, nil, nil
	}
	bundle := field("bundle")
	layoutFinding := func(msg string) []hub.EngineFinding {
		return []hub.EngineFinding{{
			Code: hub.CodeEngineArtifact, Path: bundle, Message: "policy artifact " + c.Bundle + ": " + msg,
			Hint: "an authz.opa artifact holds Rego module layers and data layers titled data.json or <path>/data.json",
		}}
	}
	if len(layers) == 0 {
		return nil, layoutFinding("it holds no layer"), nil
	}
	var mods []module
	data := map[string]any{}
	var fs []hub.EngineFinding
	seen := map[string]bool{}
	for _, l := range layers {
		if why := titleProblem(l.Title); why != "" {
			return nil, layoutFinding(fmt.Sprintf("a %s layer %s", l.MediaType, why)), nil
		}
		if seen[l.Title] {
			return nil, layoutFinding("two layers are titled " + strconv.Quote(l.Title)), nil
		}
		seen[l.Title] = true
		switch l.MediaType {
		case hub.MediaTypeRego:
			if !utf8.Valid(l.Data) {
				fs = append(fs, hub.EngineFinding{Code: hub.CodeEngineCompile, Path: bundle, Message: "Rego module " + l.Title + " is not UTF-8"})
				continue
			}
			mods = append(mods, module{name: l.Title, src: string(l.Data)})
		case hub.MediaTypePolicyData:
			dir, ok := dataDir(l.Title)
			if !ok {
				return nil, layoutFinding("data layer " + strconv.Quote(l.Title) + " is not titled data.json or <path>/data.json"), nil
			}
			if f, ok := mergeData(data, dir, l); !ok {
				fs = append(fs, hub.EngineFinding{Code: hub.CodeEngineCompile, Path: bundle, Message: f})
			}
		case hub.MediaTypeCedar:
			return nil, layoutFinding("layer " + strconv.Quote(l.Title) + " is a Cedar policy file, which authz.opa cannot read"), nil
		default:
			return nil, layoutFinding("layer " + strconv.Quote(l.Title) + " has media type " + strconv.Quote(l.MediaType) + ", which is no policy layer"), nil
		}
	}
	if len(fs) > 0 {
		return nil, fs, nil
	}
	doc, err := canonicalJSON(data)
	if err != nil {
		return nil, []hub.EngineFinding{{Code: hub.CodeEngineCompile, Path: bundle, Message: "data is not JSON: " + err.Error()}}, nil //nolint:nilerr // the error is the finding
	}
	if len(doc) > MaxDataBytes {
		return nil, []hub.EngineFinding{{
			Code: hub.CodeEngineLimit, Path: bundle,
			Message: fmt.Sprintf("policy artifact %s holds %d bytes of canonical JSON data, more than the %d an authz.opa Policy serves", c.Bundle, len(doc), MaxDataBytes),
		}}, nil
	}
	ce, fs, err := e.compile(ctx, mods, data, doc, func(_ string, line string) hub.EngineFinding {
		return hub.EngineFinding{Code: hub.CodeEngineCompile, Path: bundle, Message: "policy artifact " + c.Bundle + ": " + line}
	})
	if err != nil || ce == nil {
		return ce, fs, err
	}
	if ce.Value.(*Program).ReadsBody(c.Query) && (c.ReadsBody == nil || !*c.ReadsBody) {
		return nil, []hub.EngineFinding{{
			Code: hub.CodeEngineCompile, Path: bundle,
			Message: "policy artifact " + c.Bundle + ": its Rego or the query reads input.request.body, which readsBody does not declare",
			Hint:    "set readsBody: true, so the Policy decides in onRequestBody, where the body exists",
		}}, nil
	}
	return ce, nil, nil
}

// compile compiles mods over data, whose canonical JSON is doc, into an
// engine; finding turns each Rego error line into a finding.
func (e *Engine) compile(ctx context.Context, mods []module, data map[string]any, doc []byte,
	finding func(name, line string) hub.EngineFinding,
) (*hub.CompiledEngine, []hub.EngineFinding, error) {
	value, err := ast.InterfaceToValue(data)
	if err != nil {
		return nil, []hub.EngineFinding{finding("", "data: "+err.Error())}, nil //nolint:nilerr // the error is the finding
	}
	obj, ok := value.(ast.Object)
	if !ok {
		return nil, []hub.EngineFinding{finding("", "data is not an object")}, nil
	}
	compiler, errs := e.compileModules(mods, obj)
	if err := ctx.Err(); err != nil {
		return nil, nil, err
	}
	if len(errs) > 0 {
		fs := make([]hub.EngineFinding, 0, len(errs))
		for _, line := range errs {
			fs = append(fs, finding("", line))
		}
		return nil, fs, nil
	}
	key, size := engineKey(mods, doc)
	return &hub.CompiledEngine{
		Usage: hub.EngineUsage{Key: key, MemoryBytes: size * hub.EngineMemoryFactor},
		Value: &Program{Compiler: compiler, Data: obj, Key: key},
	}, nil, nil
}

// compileModules parses and compiles mods under the allowlist, checking
// rule paths against data when it is set, and returns the compiler or each
// error as one line, in Rego's order.
func (e *Engine) compileModules(mods []module, data ast.Object) (*ast.Compiler, []string) {
	parsed := make(map[string]*ast.Module, len(mods))
	var errs []string
	opts := ast.ParserOptions{Capabilities: e.caps, RegoVersion: ast.RegoV1}
	for _, m := range mods {
		pm, err := ast.ParseModuleWithOpts(m.name, m.src, opts)
		if err != nil {
			errs = append(errs, errorLines(err)...)
			continue
		}
		errs = append(errs, outputCalls(pm)...)
		parsed[m.name] = pm
	}
	if len(errs) > 0 {
		return nil, errs
	}
	c := ast.NewCompiler().WithCapabilities(e.caps).WithEnablePrintStatements(false)
	if data != nil {
		c = c.WithPathConflictsCheck(func(p []string) (bool, error) { return holds(data, p), nil })
	}
	c.Compile(parsed)
	if c.Failed() {
		return nil, errorLines(c.Errors)
	}
	for _, m := range c.Modules {
		count(m, e.counted)
	}
	return c, nil
}

// outputCalls returns an error line for each call of a debugging-output
// built-in in m, print and trace, which are Excluded: OPA's compiler
// erases print calls when print statements are off, so the exclusion
// would otherwise let a module calling print compile.
func outputCalls(m *ast.Module) []string {
	var out []string
	excluded := map[string]bool{ast.Print.Name: true, ast.InternalPrint.Name: true, ast.Trace.Name: true}
	check := func(op ast.Ref, loc *ast.Location) {
		if name := op.String(); excluded[name] {
			at := m.Package.Location
			if loc != nil {
				at = loc
			}
			out = append(out, fmt.Sprintf("%s: rego_type_error: %s is not allowed: %s", at, name, Excluded()[name]))
		}
	}
	ast.NewGenericVisitor(func(x any) bool {
		switch v := x.(type) {
		case *ast.Expr:
			if v.IsCall() {
				check(v.Operator(), v.Location)
			}
		case ast.Call:
			if len(v) > 0 {
				if op, ok := v[0].Value.(ast.Ref); ok {
					check(op, v[0].Location)
				}
			}
		}
		return false
	}).Walk(m)
	return out
}

// errorLines renders a Rego error as lines: one per ast.Error, as
// "<file>:<row>: <code>: <message>", or the error's text.
func errorLines(err error) []string {
	var es ast.Errors
	var one *ast.Error
	switch {
	case errors.As(err, &es):
	case errors.As(err, &one):
		es = ast.Errors{one}
	default:
		return []string{err.Error()}
	}
	out := make([]string, 0, len(es))
	for _, e := range es {
		out = append(out, e.Error())
	}
	return out
}

// holds reports whether data holds a document at p, or a value that is no
// object at a prefix of p, either of which a rule at p would conflict
// with.
func holds(data ast.Object, p []string) bool {
	var cur ast.Value = data
	for _, k := range p {
		obj, ok := cur.(ast.Object)
		if !ok {
			return true
		}
		t := obj.Get(ast.StringTerm(k))
		if t == nil {
			return false
		}
		cur = t.Value
	}
	return true
}

// reads returns the part of the input that query can read, by itself and through the
// modules of c (package documentation, "Input").
func reads(c *ast.Compiler, query string) *expr.Excerpt {
	p := &expr.Excerpt{}
	var visit func(x any) bool
	walk := func(x any) { ast.NewGenericVisitor(visit).Walk(x) }
	visit = func(x any) bool {
		switch v := x.(type) {
		case ast.Ref:
			if v.HasPrefix(ast.InputRootRef) {
				p.Add(names(v[1:]), true)
				v = v[1:] // The head is no use of input as a whole.
			}
			for _, t := range v {
				walk(t)
			}
			return true
		case ast.Var:
			if v.Equal(ast.InputRootDocument.Value) {
				p.Add(nil, true)
			}
		}
		return false
	}
	for _, m := range c.Modules {
		walk(m)
	}
	if ref, err := ast.ParseRef(query); err == nil {
		walk(ref)
	}
	return p
}

// names returns the constant names that the keys of a reference start with.
func names(keys ast.Ref) []string {
	var out []string
	for _, key := range keys {
		name, ok := key.Value.(ast.String)
		if !ok {
			break
		}
		out = append(out, string(name))
	}
	return out
}

// readsBody reports whether the part p of the input holds something of the request body.
func readsBody(p *expr.Excerpt) bool { return p.Has("request", "body") }

// engineKey returns the engine key of mods over the canonical data doc,
// and the canonical bytes the estimate counts: the sources and the data.
func engineKey(mods []module, doc []byte) (string, int64) {
	sorted := slices.Clone(mods)
	slices.SortFunc(sorted, func(a, b module) int { return strings.Compare(a.name, b.name) })
	h := sha256.New()
	_, _ = h.Write([]byte(keyPrefix))
	size := int64(len(doc))
	for _, m := range sorted {
		_, _ = fmt.Fprintf(h, "module %d %s\n%d\n", len(m.name), m.name, len(m.src))
		_, _ = h.Write([]byte(m.src))
		size += int64(len(m.src))
	}
	_, _ = fmt.Fprintf(h, "data %d\n", len(doc))
	_, _ = h.Write(doc)
	return "sha256:" + hex.EncodeToString(h.Sum(nil)), size
}

// canonicalJSON returns v as JSON with object members sorted, numbers as
// written.
func canonicalJSON(v any) ([]byte, error) {
	var b bytes.Buffer
	enc := json.NewEncoder(&b)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(v); err != nil {
		return nil, err
	}
	return bytes.TrimSuffix(b.Bytes(), []byte("\n")), nil
}

// titleProblem returns why title cannot name a layer, or "": it is a
// clean relative slash path of non-empty segments, none "." or "..".
func titleProblem(title string) string {
	switch {
	case title == "":
		return "has no org.opencontainers.image.title"
	case !utf8.ValidString(title), strings.ContainsAny(title, "\\\x00"), strings.HasPrefix(title, "/"),
		path.Clean(title) != title, title == ".", strings.HasPrefix(title, "../"), title == "..":
		return "is titled " + strconv.Quote(title) + ", which is no clean relative path"
	default:
		return ""
	}
}

// dataDir returns the data path of a data layer titled title, by OPA's
// bundle convention, and whether title follows it.
func dataDir(title string) ([]string, bool) {
	if title == "data.json" {
		return nil, true
	}
	dir, ok := strings.CutSuffix(title, "/data.json")
	if !ok || dir == "" {
		return nil, false
	}
	return strings.Split(dir, "/"), true
}

// mergeData places the JSON object of layer l at dir in data, returning a
// finding and false when the layer is no JSON object or defines a path
// another layer defined.
func mergeData(data map[string]any, dir []string, l hub.PolicyLayer) (string, bool) {
	dec := json.NewDecoder(bytes.NewReader(l.Data))
	dec.UseNumber()
	var doc any
	if err := dec.Decode(&doc); err != nil {
		return "data layer " + l.Title + " is not JSON: " + err.Error(), false
	}
	if dec.More() {
		return "data layer " + l.Title + " holds more than one JSON value", false
	}
	obj, ok := doc.(map[string]any)
	if !ok {
		return "data layer " + l.Title + " is not a JSON object", false
	}
	cur := data
	for i, k := range dir {
		next, exists := cur[k]
		if !exists {
			m := map[string]any{}
			cur[k], cur = m, m
			continue
		}
		m, isObj := next.(map[string]any)
		if !isObj {
			return "data layer " + l.Title + " defines data." + strings.Join(dir[:i+1], ".") + ", which another layer defines", false
		}
		cur = m
	}
	for k, v := range obj {
		if _, exists := cur[k]; exists {
			return "data layer " + l.Title + " defines data." + strings.Join(append(slices.Clone(dir), k), ".") + ", which another layer defines", false
		}
		cur[k] = v
	}
	return "", true
}

// field returns the path of a field of spec.config, relative to it.
func field(name string) diag.Path { return diag.Path{diag.Field(name)} }

var _ hub.PolicyCheck = Check

// ConfigProblem returns the field and why cfg breaks the presence rules
// of an authz.opa config, or "" and "": exactly one of module and bundle,
// data beside module only and readsBody beside bundle only. The schema
// states them at stage F; Check and the Filter's Build repeat them for a
// config that reaches them another way.
func ConfigProblem(cfg *v1alpha1.AuthzOPAConfig) (string, string) {
	switch {
	case cfg.Module == "" && cfg.Bundle == "":
		return "module", "neither module nor bundle is set"
	case cfg.Module != "" && cfg.Bundle != "":
		return "bundle", "module and bundle are both set"
	case cfg.Data != nil && cfg.Bundle != "":
		return "data", "data is set beside bundle, whose artifact holds the data"
	case cfg.ReadsBody != nil && cfg.Module != "":
		return "readsBody", "readsBody is set beside module, which is analyzed instead"
	default:
		return "", ""
	}
}

// Check is the stage H check of an authz.opa Policy, run in every binary:
// query must be a Rego reference into data and the config must keep its
// presence rules (ConfigProblem), each else RZ-CFG-005. The schema's
// pattern requires bundle's sha256 digest at stage F, as a Plugin image's
// is required; the reference itself is parsed where it is fetched, a
// malformed one being RZ-CFG-054.
func Check(r *hub.Resource, loc func(diag.Path) diag.Location, add func(diag.Diagnostic)) {
	if r == nil || add == nil {
		return
	}
	c := config(r.Config)
	if c == nil {
		return
	}
	report := func(name, msg, hint string) {
		p := diag.Path{diag.Field("spec"), diag.Field("config"), diag.Field(name)}
		var l diag.Location
		if loc != nil {
			l = loc(p)
		}
		add(diag.Diagnostic{Code: CodeConfig, Severity: diag.SeverityError, Location: l, Resource: r.ResourceID(), Path: p, Message: msg, Hint: hint})
	}
	if f, why := ConfigProblem(c); why != "" {
		report(f, why, "set exactly one of module and bundle, data only beside module and readsBody only beside bundle")
	}
	if c.Query != "" {
		if why := QueryProblem(c.Query); why != "" {
			report("query", "query "+strconv.Quote(c.Query)+" "+why, "name the rule that decides, such as data.ruralz.allow")
		}
	}
}

// QueryProblem returns why query is no Rego reference into data, or "".
func QueryProblem(query string) string {
	ref, err := ast.ParseRef(query)
	if err != nil {
		return "is not a Rego reference"
	}
	if !ref[0].Equal(ast.DefaultRootDocument) {
		return "does not refer into data"
	}
	return ""
}
