// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

// Package schemaview is stage F of the configuration pipeline: it compiles
// the rendered JSON Schema view of each apiVersion it is given once per process
// with github.com/santhosh-tekuri/jsonschema/v6 (draft 2020-12, formats
// not asserted, a loader that refuses every URL, and the Ruralz vocabulary
// asserting the seven x-ruralz-* keyword shapes), validates resource trees
// after substitution, and maps every validation error to a diag.Diagnostic
// at a key-aware diag.Path with RZ-CFG-005, RZ-CFG-006 or RZ-CFG-012 and a
// nearest-name hint.
//
// Schema navigation (lookup by instance path, keywords, defaults,
// dispatch) belongs to internal/config/schemaidx; this package uses it to
// turn instance locations into key-aware paths, to find x-ruralz-secret
// positions and to name allowed fields in hints. It is the only package
// besides validation.json-schema that imports jsonschema/v6, and no
// jsonschema type appears in its API.
//
// A finding about a value that substitution (stage E) wrote variables
// into names the variables, in a clause that never contains a value; a
// duplicate keyed-list key or set element is quoted in its message as
// its path shows it, substituted or not.
//
// Views and Sets are immutable after construction and safe for concurrent
// use; Validate allocates per call and starts no goroutine, and
// ValidateWith calls Options.Yield every 256 units of its own work, so a
// loader worker can yield inside one resource between the spans
// Options.Yield lists, the jsonschema/v6 call the longest. The mapping
// resolves each instance position once and shares its key-aware path with
// every diagnostic at or below it: a large path element, such as a keyed
// entry's key or a set element's canonical JSON, is held and rendered
// once, and diagnostics are deduplicated and sorted by interned path
// text, never by rendering their paths; the common prefix of two long
// sibling elements is read once however many diagnostics lie below them
// when it reaches 1 KiB, and otherwise at most once per comparison, with
// every pair answered again from either element's last comparison.
// Mapping work is therefore linear in the resource size plus the number
// of validation errors times their location depth, up to the logarithmic
// factor of sorting them, and Validate returns at most the cap plus one
// diagnostics, the first in sorted order, the extra one telling the
// caller the cap was reached (Options.MaxDiagnostics). What the mapping
// holds grows with the cap and the resource, not with the errors:
// memoized positions and path texts that no kept diagnostic needs are
// swept (sweep.go), pending secret findings are pruned to the cap, and
// each validation error is released once mapped. The validator's own
// error tree still grows with the errors (Options.MaxDiagnostics).
//
// A nil member value or list element is null, as the validator reads it:
// the mapping and the checks after the validator read a copy of the tree
// with a null node in its place, so it is reported exactly as a null
// value, at its nearest positioned ancestor.
//
// The validator's cost for a number does not grow with the literal: every
// number reaches jsonschema/v6 as a text of bounded length and exponent
// with the same integrality, order against the view's numbers, multipleOf
// divisibility and equality as the literal (numbers.go), so no literal,
// however long or whatever its exponent, zeros included, makes it slow or
// crashes it, and the diagnostics are those of the literal itself; a
// panic inside it is reported as a finding (validate), never raised.
// Rendering the returned paths (diag.Path.String, diag.List.Sort) still
// writes such an element once per diagnostic below it, which the path
// contract does not bound. The package never logs, reads files or the
// network, or uses the clock.
package schemaview

import (
	"bytes"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"path"
	"slices"
	"strings"

	"github.com/santhosh-tekuri/jsonschema/v6"

	"github.com/ravindu-rev/ruralz/api/schema"
	"github.com/ravindu-rev/ruralz/internal/config/diag"
	"github.com/ravindu-rev/ruralz/internal/config/schemaidx"
	"github.com/ravindu-rev/ruralz/internal/config/tree"
)

// Diagnostic codes of stage F, each registered in internal/errcode.
const (
	// CodeSchema is a JSON Schema violation, a duplicate keyed-list entry or
	// set element, or a reserved label or annotation key.
	CodeSchema = "RZ-CFG-005"
	// CodeUnknownField is an unknown member of a closed object.
	CodeUnknownField = "RZ-CFG-006"
	// CodeLiteral is a non-conforming value at an x-ruralz-secret
	// position; its message never contains the value.
	CodeLiteral = "RZ-CFG-012"
)

// ErrSchema marks every error Compile returns for a schema it refuses:
// invalid JSON; a draft 2020-12 or vocabulary keyword violation; an
// unresolvable or remote reference; a schema that disagrees with its
// index (a kind the root does not dispatch, a dispatched kind or a
// $defs definition the index lacks); and a number the number model
// cannot bound (numbers.go): one that needs more than maxViewDigits
// integer or fraction digits, multipleOf values whose period needs more
// than maxPeriodDigits digits, or a zero whose exponent lies outside
// int64.
var ErrSchema = errors.New("schemaview: schema does not compile")

// View is the compiled rendered view of one apiVersion. It is immutable
// and safe for concurrent use.
type View struct {
	idx *schemaidx.Index
	// base is the URL the document was compiled under; schema locations in
	// validation errors start with it.
	base string
	// doc is the decoded schema document, read to word messages by schema
	// location (combination keywords, type order, scalar definitions).
	doc any
	// root validates a resource of an unknown kind (the root dispatches on
	// kind); kinds holds each kind's definition, compiled once.
	root  *jsonschema.Schema
	kinds map[string]*jsonschema.Schema
	// nums bounds the number literals handed to the validator.
	nums *numberModel
}

// baseURL returns the URL a view of apiVersion is compiled under. It is a
// name only: every reference in a view is a local fragment, and the loader
// refuses every URL.
func baseURL(apiVersion string) string {
	return "urn:ruralz:schema:" + strings.ReplaceAll(apiVersion, "/", ":")
}

// Compile compiles rendered, the rendered view that idx indexes, once:
// the whole document (so every $ref resolves) and the definition of every
// kind the root dispatches. idx must have been loaded from the same
// bytes: the mapping reads dispatch, list types, secret marks and the
// names of hints from it. Compile checks that the index has every $defs
// definition of rendered and the root's kind dispatch, which refuses an
// index of a view with fewer definitions, such as the rendered view's
// index paired with the authoring view; it cannot tell an index of
// another view with the same definitions and dispatch, which no caller
// may pass. Compile refuses (ErrSchema) a view with a number that needs
// more than maxViewDigits (400) integer or fraction digits, multipleOf
// values whose period needs more than maxPeriodDigits (400) digits, or a
// zero whose exponent lies outside int64: the number model keeps every
// text it hands the validator short, and the compiler could not parse
// such a zero (numbers.go).
func Compile(rendered []byte, idx *schemaidx.Index) (*View, error) {
	if idx == nil {
		return nil, fmt.Errorf("%w: nil schema index", ErrSchema)
	}
	doc, err := jsonschema.UnmarshalJSON(bytes.NewReader(rendered))
	if err != nil {
		return nil, fmt.Errorf("%w: %w", ErrSchema, err)
	}
	if name, ok := missingDef(doc, idx); !ok {
		return nil, fmt.Errorf("%w: definition %q is not in the schema index", ErrSchema, name)
	}
	// The number model first: it refuses a view whose numbers would make
	// the compiler's own big.Rat parsing slow (numbers.go).
	nums, err := newNumberModel(doc, gridDigits)
	if err != nil {
		return nil, fmt.Errorf("%w: %w", ErrSchema, err)
	}
	c, err := newCompiler()
	if err != nil {
		return nil, fmt.Errorf("%w: %w", ErrSchema, err)
	}
	v := &View{idx: idx, base: baseURL(idx.APIVersion()), doc: doc, kinds: map[string]*jsonschema.Schema{}, nums: nums}
	if err := c.AddResource(v.base, doc); err != nil {
		return nil, fmt.Errorf("%w: %w", ErrSchema, err)
	}
	if v.root, err = c.Compile(v.base); err != nil {
		return nil, compileError(err)
	}
	refs := kindRefs(doc)
	for _, kind := range idx.Kinds() {
		ref, ok := refs[kind]
		if !ok {
			return nil, fmt.Errorf("%w: kind %q has no definition in the root dispatch", ErrSchema, kind)
		}
		sch, err := c.Compile(v.base + ref)
		if err != nil {
			return nil, fmt.Errorf("kind %s: %w", kind, compileError(err))
		}
		v.kinds[kind] = sch
	}
	if len(refs) != len(v.kinds) {
		return nil, fmt.Errorf("%w: the root dispatches %d kinds, the index %d", ErrSchema, len(refs), len(v.kinds))
	}
	return v, nil
}

// compileError wraps a compiler error in ErrSchema. A refused load keeps
// ErrRemoteReference in the chain (jsonschema's LoadURLError does not
// unwrap).
func compileError(err error) error {
	var load *jsonschema.LoadURLError
	if errors.As(err, &load) {
		return fmt.Errorf("%w: %w", ErrSchema, load.Err)
	}
	return fmt.Errorf("%w: %w", ErrSchema, err)
}

// missingDef returns the first $defs name of doc, in name order, that idx
// has no definition for, and false; true when idx has them all. Compile
// uses it to refuse a view paired with another view's index, such as the
// authoring view with the rendered view's index.
func missingDef(doc any, idx *schemaidx.Index) (string, bool) {
	root, _ := doc.(map[string]any)
	defs, _ := root["$defs"].(map[string]any)
	for _, name := range slices.Sorted(maps.Keys(defs)) {
		if _, ok := idx.Def(name); !ok {
			return name, false
		}
	}
	return "", true
}

// kindRefs reads the root dispatch the generator emits,
// allOf[{"if": {"properties": {"kind": {"const": K}}}, "then": {"$ref": R}}],
// as a map from kind K to the local reference R.
func kindRefs(doc any) map[string]string {
	out := map[string]string{}
	root, _ := doc.(map[string]any)
	all, _ := root["allOf"].([]any)
	for _, e := range all {
		rule, _ := e.(map[string]any)
		cond, _ := rule["if"].(map[string]any)
		props, _ := cond["properties"].(map[string]any)
		kindSchema, _ := props["kind"].(map[string]any)
		kind, _ := kindSchema["const"].(string)
		then, _ := rule["then"].(map[string]any)
		ref, _ := then["$ref"].(string)
		if kind != "" && strings.HasPrefix(ref, "#") {
			out[kind] = ref
		}
	}
	return out
}

// APIVersion returns the apiVersion the view validates.
func (v *View) APIVersion() string { return v.idx.APIVersion() }

// Index returns the schema index the view navigates by.
func (v *View) Index() *schemaidx.Index { return v.idx }

// Kinds returns the kinds the view has a compiled definition for, in the
// index's schema order.
func (v *View) Kinds() []string { return v.idx.Kinds() }

// Set holds one View per apiVersion it serves. It is immutable. A resource is
// validated with the view of its own apiVersion, so the bounds of this package
// hold for each resource of a Bundle that mixes versions.
type Set struct {
	views  map[string]*View
	served []string
}

// NewSet returns a Set of views; two views of one apiVersion are an error.
func NewSet(views ...*View) (*Set, error) {
	s := &Set{views: map[string]*View{}}
	for _, v := range views {
		if v == nil {
			return nil, errors.New("schemaview: nil view")
		}
		if _, dup := s.views[v.APIVersion()]; dup {
			return nil, fmt.Errorf("schemaview: two views for apiVersion %q", v.APIVersion())
		}
		s.views[v.APIVersion()] = v
		s.served = append(s.served, v.APIVersion())
	}
	slices.Sort(s.served)
	return s, nil
}

// Embedded compiles the rendered view of every apiVersion idx has from the
// schemas embedded in api/schema (ruralz/<version>/rendered.schema.json
// serves ruralz/<version>). Call it once per process, for the apiVersions the
// process reads (schemaidx.EmbeddedOf), and share the Set.
func Embedded(idx *schemaidx.Set) (*Set, error) {
	return compileFS(schema.FS(), idx)
}

func compileFS(fsys fs.FS, idx *schemaidx.Set) (*Set, error) {
	if idx == nil {
		return nil, errors.New("schemaview: nil schema index set")
	}
	var views []*View
	for _, version := range idx.Served() {
		x, _ := idx.Index(version)
		file := path.Join(version, "rendered.schema.json")
		data, err := fs.ReadFile(fsys, file)
		if err != nil {
			return nil, fmt.Errorf("schemaview: %w", err)
		}
		v, err := Compile(data, x)
		if err != nil {
			return nil, fmt.Errorf("%s: %w", file, err)
		}
		views = append(views, v)
	}
	return NewSet(views...)
}

// View returns the view of apiVersion; false for an unserved apiVersion,
// which stage C reports as RZ-CFG-007 before validation.
func (s *Set) View(apiVersion string) (*View, bool) {
	v, ok := s.views[apiVersion]
	return v, ok
}

// Served returns the apiVersions the set has a view of, sorted.
func (s *Set) Served() []string { return slices.Clone(s.served) }

// Validate validates res with the view of its apiVersion (View.Validate).
// ok is false, with no diagnostics, for an unserved apiVersion, which
// stage C reports as RZ-CFG-007 before validation.
func (s *Set) Validate(res *tree.Resource, files *tree.FileTable) (_ diag.List, ok bool) {
	return s.ValidateWith(res, files, Options{})
}

// ValidateWith is Validate with options (View.ValidateWith).
func (s *Set) ValidateWith(res *tree.Resource, files *tree.FileTable, opts Options) (_ diag.List, ok bool) {
	if res == nil {
		return nil, false
	}
	v, ok := s.views[res.APIVersion]
	if !ok {
		return nil, false
	}
	return v.ValidateWith(res, files, opts), true
}
