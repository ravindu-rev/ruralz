// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
)

// schema is one JSON Schema node. encoding/json sorts map keys, which keeps
// the output deterministic.
type schema = map[string]any

// View selects which of the two published schema views to generate.
type view int

const (
	// authoring lets substitutable non-string scalars, and strings
	// constrained by an enum or a pattern, also be a ${VAR} expression
	// .
	authoring view = iota
	// rendered is strict and validates after substitution.
	rendered
)

func (v view) String() string {
	if v == authoring {
		return "authoring"
	}
	return "rendered"
}

// substitutionPattern matches a value that is exactly one ${VAR} or
// ${VAR:-default} expression (docs/architecture/02-configuration-model.md).
const substitutionPattern = `^\$\{[A-Za-z_][A-Za-z0-9_]*(:-[^}]*)?\}$`

const (
	draft2020    = "https://json-schema.org/draft/2020-12/schema"
	defsPrefix   = "#/$defs/"
	substDefName = "Substitution"
	// securityImpact is the impact class every secret field carries.
	securityImpact = "security"
)

// impactClasses are the x-ruralz-impact classes (docs/architecture/
// 02-configuration-model.md, Schema keywords that drive tooling).
func impactClasses() []string {
	return []string{"routing", "security", "traffic", "plugin", "ai", "metadata"}
}

// input is everything the generator reads of one version: its types and
// what their source says about them.
type input struct {
	version
	source sourceInfo
}

// generator builds one view.
type generator struct {
	in   input
	view view
	pkg  string
	defs map[string]schema
	// building guards against recursion while a definition is built.
	building map[string]bool
}

// wellKnown holds a version's types with a fixed schema or a special role.
type wellKnown struct {
	duration, byteSize, intOrString, rawMessage, jsonSchemaDoc, secretValue, secretRef, policyType reflect.Type
}

// opaque reports whether values of t are JSON documents schemagen does not
// describe field by field: a raw message or an inline JSON Schema.
func (k wellKnown) opaque(t reflect.Type) bool {
	return t == k.rawMessage || t == k.jsonSchemaDoc
}

// generate returns the schema view as JSON bytes.
func generate(in input, v view) ([]byte, error) {
	if len(in.resources) == 0 {
		return nil, errors.New("no resource types")
	}
	g := &generator{
		in:       in,
		view:     v,
		pkg:      in.resources[0].PkgPath(),
		defs:     map[string]schema{},
		building: map[string]bool{},
	}
	root, err := g.root()
	if err != nil {
		return nil, err
	}
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	enc.SetIndent("", "  ")
	if err := enc.Encode(root); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}

func (g *generator) root() (schema, error) {
	var kinds []any
	var dispatch []any
	for _, t := range g.in.resources {
		name, err := g.resource(t)
		if err != nil {
			return nil, err
		}
		kinds = append(kinds, name)
		dispatch = append(dispatch, schema{
			"if":   schema{"properties": schema{"kind": schema{"const": name}}, "required": []any{"kind"}},
			"then": ref(name),
		})
	}
	if err := g.policyDispatch(); err != nil {
		return nil, err
	}
	if g.view == authoring {
		g.defs[substDefName] = schema{
			"description": "A value that is exactly one ${VAR} or ${VAR:-default} expression, substituted before the rendered view validates it.",
			"type":        "string",
			"pattern":     substitutionPattern,
		}
	}
	defs := schema{}
	for name, d := range g.defs {
		defs[name] = d
	}
	return schema{
		"$schema": draft2020,
		"title":   "Ruralz " + g.in.apiVersion + " resource (" + g.view.String() + " view)",
		"description": "One Ruralz configuration resource. Generated from " + g.pkg +
			" by internal/tool/schemagen; do not edit.",
		"type":     "object",
		"required": []any{"apiVersion", "kind", "metadata", "spec"},
		"properties": schema{
			"apiVersion": schema{"const": g.in.apiVersion},
			"kind":       schema{"enum": kinds},
		},
		"allOf": dispatch,
		"$defs": defs,
	}, nil
}

// resource builds the envelope definition of one kind. The envelope fields
// are hard-coded: substitution is forbidden in all of them.
func (g *generator) resource(t reflect.Type) (string, error) {
	name := t.Name()
	info := g.in.source[name]
	if info == nil || !slices.Contains(g.in.source["Kind"].enumOrNil(), name) {
		return "", fmt.Errorf("resource type %s is not a Kind constant", name)
	}
	spec, ok := t.FieldByName("Spec")
	if !ok {
		return "", fmt.Errorf("resource type %s has no Spec field", name)
	}
	specRef, err := g.typeSchema(spec.Type, fieldCtx{})
	if err != nil {
		return "", err
	}
	meta, ok := t.FieldByName("Metadata")
	if !ok {
		return "", fmt.Errorf("resource type %s has no Metadata field", name)
	}
	metaRef, err := g.typeSchema(meta.Type, fieldCtx{noSubst: true})
	if err != nil {
		return "", err
	}
	g.defs[name] = schema{
		"description":          info.doc.description,
		"type":                 "object",
		"additionalProperties": false,
		"required":             []any{"apiVersion", "kind", "metadata", "spec"},
		"properties": schema{
			"apiVersion": schema{"const": g.in.apiVersion},
			"kind":       schema{"const": name},
			"metadata":   metaRef,
			"spec":       specRef,
		},
	}
	return name, nil
}

func (t *typeInfo) enumOrNil() []string {
	if t == nil {
		return nil
	}
	return t.enum
}

// policyDispatch selects PolicySpec.config by PolicySpec.type.
func (g *generator) policyDispatch() error {
	spec, ok := g.defs["PolicySpec"]
	if !ok {
		if len(g.in.configs) > 0 {
			return errors.New("policy config types given but no PolicySpec")
		}
		return nil
	}
	byType := map[string]string{}
	for _, t := range g.in.configs {
		info := g.in.source[t.Name()]
		m, ok := info.docOrZero().get("policyType")
		if !ok {
			return fmt.Errorf("policy config %s lacks +ruralz:policyType", t.Name())
		}
		if prev, dup := byType[m.value]; dup {
			return fmt.Errorf("policy type %s has two configs: %s and %s", m.value, prev, t.Name())
		}
		if _, err := g.typeSchema(t, fieldCtx{}); err != nil {
			return err
		}
		byType[m.value] = t.Name()
	}
	// Every registered type has exactly one config, and every marker names a registered type.
	for name, info := range g.in.source {
		if m, ok := info.doc.get("policyType"); ok && byType[m.value] != name {
			return fmt.Errorf("type %s marks policyType %s but is not in the config table", name, m.value)
		}
	}
	registered := g.in.source[g.in.known.policyType.Name()].enumOrNil()
	var dispatch []any
	for _, pt := range registered {
		cfg, ok := byType[pt]
		if !ok {
			return fmt.Errorf("policy type %s has no config type", pt)
		}
		dispatch = append(dispatch, schema{
			"if":   schema{"properties": schema{"type": schema{"const": pt}}, "required": []any{"type"}},
			"then": schema{"properties": schema{"config": ref(cfg)}},
		})
	}
	if len(byType) != len(registered) {
		return fmt.Errorf("%d policy configs for %d policy types", len(byType), len(registered))
	}
	spec["allOf"] = append(asList(spec["allOf"]), dispatch...)
	return nil
}

func (t *typeInfo) docOrZero() docInfo {
	if t == nil {
		return docInfo{}
	}
	return t.doc
}

func asList(v any) []any {
	if l, ok := v.([]any); ok {
		return l
	}
	return nil
}

func ref(name string) schema {
	return schema{"$ref": defsPrefix + name}
}

// fieldCtx carries what a field's markers and its enclosing definition say
// about its value.
type fieldCtx struct {
	// noSubst is set for envelope, ref, secret and cel fields and inside a
	// secret value: they never accept substitution (RZ-CFG-011).
	noSubst bool
}

// typeSchema returns the schema for a value of type t, registering named
// types as definitions and returning a $ref to them.
func (g *generator) typeSchema(t reflect.Type, ctx fieldCtx) (schema, error) {
	switch t {
	case g.in.known.duration:
		g.defs["Duration"] = schema{
			"description": "A non-negative duration in Go syntax, such as 50ms, 1m30s or 24h.",
			"type":        "string",
			"pattern":     `^(0|(([0-9]+(\.[0-9]*)?|\.[0-9]+)(ns|us|µs|μs|ms|s|m|h))+)$`,
		}
		return ref("Duration"), nil
	case g.in.known.byteSize:
		g.defs["ByteSize"] = schema{
			"description": "A number of bytes: an integer or a Kubernetes quantity such as 64Ki, 10Mi or 1Gi.",
			"anyOf": []any{
				schema{"type": "integer", "minimum": 0},
				schema{"type": "string", "pattern": `^[0-9]+(\.[0-9]+)?(k|M|G|T|P|E|Ki|Mi|Gi|Ti|Pi|Ei)$|^[0-9]+$`},
			},
		}
		return ref("ByteSize"), nil
	case g.in.known.intOrString:
		g.defs["IntOrString"] = schema{
			"description": "An integer or a string, such as a port number or a port name.",
			"anyOf":       []any{schema{"type": "integer"}, schema{"type": "string"}},
		}
		return ref("IntOrString"), nil
	case g.in.known.rawMessage:
		return schema{"type": "object"}, nil
	case g.in.known.jsonSchemaDoc:
		g.defs["JSONSchemaDocument"] = schema{
			"description": "An inline JSON Schema document (draft 2020-12): an object or a boolean. Its keywords are checked when its Policy is validated.",
			"type":        []any{"object", "boolean"},
		}
		return ref("JSONSchemaDocument"), nil
	default:
	}

	switch t.Kind() {
	case reflect.Pointer:
		return g.typeSchema(t.Elem(), ctx)
	case reflect.Slice:
		items, err := g.typeSchema(t.Elem(), ctx)
		if err != nil {
			return nil, err
		}
		return schema{"type": "array", "items": g.substitutable(items, ctx)}, nil
	case reflect.Map:
		if t.Key().Kind() != reflect.String {
			return nil, fmt.Errorf("map key of %s must be a string", t)
		}
		out := schema{"type": "object"}
		if t.Elem().Kind() != reflect.Interface {
			values, err := g.typeSchema(t.Elem(), ctx)
			if err != nil {
				return nil, err
			}
			out["additionalProperties"] = values
		}
		if t.Name() != "" && t.PkgPath() == g.pkg {
			return g.namedDef(t, out)
		}
		return out, nil
	case reflect.Struct:
		if t.PkgPath() != g.pkg {
			return nil, fmt.Errorf("struct %s is outside the schema package", t)
		}
		return g.structDef(t)
	case reflect.String:
		if t.Name() != "" && t.PkgPath() != "" {
			return g.stringDef(t)
		}
		return schema{"type": "string"}, nil
	case reflect.Bool:
		return schema{"type": "boolean"}, nil
	case reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64, reflect.Int,
		reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64, reflect.Uint:
		return schema{"type": "integer"}, nil
	case reflect.Float32, reflect.Float64:
		return schema{"type": "number"}, nil
	default:
		return nil, fmt.Errorf("unsupported type %s", t)
	}
}

// namedDef registers a named non-struct definition with its type markers.
func (g *generator) namedDef(t reflect.Type, s schema) (schema, error) {
	info := g.in.source[t.Name()]
	if info != nil && info.doc.description != "" {
		s["description"] = info.doc.description
	}
	g.defs[t.Name()] = s
	return ref(t.Name()), nil
}

// stringDef registers a named string type: an enum when the source declares
// constants of the type, else a string with the type's markers.
func (g *generator) stringDef(t reflect.Type) (schema, error) {
	name := t.Name()
	if _, done := g.defs[name]; done {
		return ref(name), nil
	}
	info := g.in.source[name]
	if info == nil {
		return nil, fmt.Errorf("no source for type %s", name)
	}
	s := schema{"type": "string"}
	if info.doc.description != "" {
		s["description"] = info.doc.description
	}
	if len(info.enum) > 0 {
		values := make([]any, len(info.enum))
		levels := schema{}
		for i, v := range info.enum {
			values[i] = v
			m, ok := info.consts[v].get("since")
			if !ok {
				continue
			}
			n, err := sinceLevel(m)
			if err != nil {
				return nil, fmt.Errorf("type %s: the constant %q: %w", name, v, err)
			}
			levels[v] = n
		}
		s["enum"] = values
		if len(levels) > 0 {
			s["x-ruralz-since-values"] = levels
		}
	}
	if err := applyValueMarkers(s, info.doc, "type "+name); err != nil {
		return nil, err
	}
	for _, m := range info.doc.markers {
		if !isValueMarker(m.name) {
			return nil, fmt.Errorf("type %s: marker %s is not allowed on a string type", name, m.name)
		}
	}
	g.defs[name] = s
	return ref(name), nil
}

// sinceLevel returns the schema level of the +ruralz:since marker m.
func sinceLevel(m marker) (int, error) {
	n, err := strconv.Atoi(m.value)
	if err != nil || n < 1 {
		return 0, fmt.Errorf("+ruralz:since=%s: want a level of 1 or more", m.value)
	}
	return n, nil
}

// structDef registers a struct definition.
func (g *generator) structDef(t reflect.Type) (schema, error) {
	name := t.Name()
	if name == "" {
		return nil, fmt.Errorf("anonymous struct in %s", g.pkg)
	}
	if _, done := g.defs[name]; done || g.building[name] {
		return ref(name), nil
	}
	g.building[name] = true
	defer delete(g.building, name)
	envelope := name == "ObjectMeta"
	// Substitution is forbidden in the envelope and in the whole subtree of
	// a secret field (RZ-CFG-011), so neither definition offers it.
	base := fieldCtx{noSubst: envelope || t == g.in.known.secretValue || t == g.in.known.secretRef}

	info := g.in.source[name]
	if info == nil {
		return nil, fmt.Errorf("no source for type %s", name)
	}
	props := schema{}
	required, err := g.addFields(t, base, props)
	if err != nil {
		return nil, err
	}
	s := schema{"type": "object", "properties": props}
	if info.doc.description != "" {
		s["description"] = info.doc.description
	}
	if len(required) > 0 {
		s["required"] = required
	}
	open := false
	allOf, err := g.embeddedRules(t, props)
	if err != nil {
		return nil, err
	}
	for _, m := range info.doc.markers {
		rule, isRule, err := g.memberRule(t, m, props)
		if err != nil {
			return nil, err
		}
		if isRule {
			allOf = append(allOf, rule)
			continue
		}
		switch m.name {
		case "policyType":
		case "planned":
			// No schema keyword: a row of the served-feature table
			// (plannedTable), which checks the marker.
		case "open":
			open = true
		case "minProperties":
			n, err := strconv.Atoi(m.value)
			if err != nil {
				return nil, fmt.Errorf("type %s: minProperties: %w", name, err)
			}
			s["minProperties"] = n
		default:
			return nil, fmt.Errorf("type %s: marker %s is not allowed on a struct", name, m.name)
		}
	}
	if !open {
		s["additionalProperties"] = false
	}
	if len(allOf) > 0 {
		s["allOf"] = allOf
	}
	g.defs[name] = s
	return ref(name), nil
}

// addFields adds to props the property of each field of the struct t and returns the
// names of the required ones. The fields of a struct that t embeds are members of the
// same object, as encoding/json has them, with the comments and markers of their own
// declaration. So what embeds a type has its fields without stating them again, and
// the embedded type has none of the fields beside it.
func (g *generator) addFields(t reflect.Type, base fieldCtx, props schema) ([]any, error) {
	info := g.in.source[t.Name()]
	if info == nil {
		return nil, fmt.Errorf("no source for type %s", t.Name())
	}
	var required []any
	for i := range t.NumField() {
		f := t.Field(i)
		where, fd := t.Name()+"."+f.Name, info.fields[f.Name]
		if f.Anonymous {
			if !f.IsExported() || f.Type.Kind() != reflect.Struct || f.Type.PkgPath() != g.pkg || f.Tag != "" {
				return nil, fmt.Errorf("%s: an embedded field is an exported struct of the schema package, by value and without a tag", where)
			}
			if len(fd.markers) > 0 {
				return nil, fmt.Errorf("%s: marker %s is not allowed on an embedded field", where, fd.markers[0].name)
			}
			inner, err := g.addFields(f.Type, base, props)
			if err != nil {
				return nil, err
			}
			required = append(required, inner...)
			continue
		}
		if !f.IsExported() {
			continue
		}
		jsonName, omitempty, err := jsonTag(f)
		if err != nil {
			return nil, fmt.Errorf("%s: %w", where, err)
		}
		if _, twice := props[jsonName]; twice {
			return nil, fmt.Errorf("%s: two fields of one object have the name %q", where, jsonName)
		}
		prop, isRequired, err := g.fieldSchema(t, f, fd, base)
		if err != nil {
			return nil, fmt.Errorf("%s: %w", where, err)
		}
		if !isRequired && !omitempty {
			return nil, fmt.Errorf("%s: optional field needs omitempty", where)
		}
		props[jsonName] = prop
		if isRequired {
			required = append(required, jsonName)
		}
	}
	return required, nil
}

// embeddedRules returns the rules between members (memberRule) of the types that the
// struct t embeds: they hold for the members of t just as well. policyType says whose
// config a type is, which is nothing that t takes over, and no other marker of an
// embedded type has a meaning for t.
func (g *generator) embeddedRules(t reflect.Type, props schema) ([]any, error) {
	var rules []any
	for i := range t.NumField() {
		f := t.Field(i)
		if !f.Anonymous {
			continue
		}
		inner, err := g.embeddedRules(f.Type, props)
		if err != nil {
			return nil, err
		}
		rules = append(rules, inner...)
		for _, m := range g.in.source[f.Type.Name()].docOrZero().markers {
			switch rule, isRule, err := g.memberRule(f.Type, m, props); {
			case err != nil:
				return nil, err
			case isRule:
				rules = append(rules, rule)
			case m.name != "policyType":
				return nil, fmt.Errorf("type %s: marker %s is not allowed on a type that %s embeds", f.Type.Name(), m.name, t.Name())
			}
		}
	}
	return rules, nil
}

// memberRule returns the rule that the type marker m of the struct t states between
// members of the object with props, and whether m is such a marker.
func (g *generator) memberRule(t reflect.Type, m marker, props schema) (rule schema, isRule bool, err error) {
	switch m.name {
	case "exactlyOneOf", "atMostOneOf", "atLeastOneOf":
		fields := strings.Split(m.value, ",")
		for _, fname := range fields {
			if _, ok := props[fname]; !ok {
				return nil, false, fmt.Errorf("type %s: %s names unknown field %q", t.Name(), m.name, fname)
			}
		}
		return fieldCombination(m.name, fields), true, nil
	case "requiredIf":
		if rule, err = g.requiredIf(t, m.value, props); err != nil {
			return nil, false, fmt.Errorf("type %s: %w", t.Name(), err)
		}
		return rule, true, nil
	default:
		return nil, false, nil
	}
}

// requiredIf encodes requiredIf=<field>,<member>=<value> on struct t: field
// is required when member is present and equals value, as an if/then rule
// in the form the schema index reads for dispatch (a member const and its
// required). The const is the string value, or for a bool member the
// boolean true or false, so a step's collection: true can require group.
// A value outside the enum of member's type, or a bool value other than
// true and false, is an error, so the rule cannot silently never apply.
func (g *generator) requiredIf(t reflect.Type, value string, props schema) (schema, error) {
	field, cond, ok := strings.Cut(value, ",")
	member, want, hasValue := strings.Cut(cond, "=")
	if !ok || !hasValue || field == "" || member == "" || want == "" || field == member {
		return nil, fmt.Errorf("requiredIf %q: want <field>,<member>=<value> naming two fields", value)
	}
	for _, f := range []string{field, member} {
		if _, ok := props[f]; !ok {
			return nil, fmt.Errorf("requiredIf names unknown field %q", f)
		}
	}
	var constant any = want
	for _, f := range reflect.VisibleFields(t) {
		if jsonName, _, err := jsonTag(f); err != nil || jsonName != member {
			continue
		}
		mt := f.Type
		if mt.Kind() == reflect.Pointer {
			mt = mt.Elem()
		}
		if mt.Kind() == reflect.Bool {
			switch want {
			case "true":
				constant = true
			case "false":
				constant = false
			default:
				return nil, fmt.Errorf("requiredIf %q: %q is not true or false", value, want)
			}
			continue
		}
		if enum := g.in.source[mt.Name()].enumOrNil(); len(enum) > 0 && !slices.Contains(enum, want) {
			return nil, fmt.Errorf("requiredIf %q: %q is not a %s value", value, want, mt.Name())
		}
	}
	return schema{
		"if":   schema{"properties": schema{member: schema{"const": constant}}, "required": []any{member}},
		"then": schema{"required": []any{field}},
	}, nil
}

// fieldCombination encodes exactlyOneOf, atMostOneOf and atLeastOneOf.
func fieldCombination(kind string, fields []string) schema {
	var each []any
	for _, f := range fields {
		each = append(each, schema{"required": []any{f}})
	}
	switch kind {
	case "exactlyOneOf":
		return schema{"oneOf": each}
	case "atLeastOneOf":
		return schema{"anyOf": each}
	default: // atMostOneOf: no two at once
		var pairs []any
		for i := range fields {
			for j := i + 1; j < len(fields); j++ {
				pairs = append(pairs, schema{"required": []any{fields[i], fields[j]}})
			}
		}
		if len(pairs) == 1 {
			return schema{"not": pairs[0]}
		}
		return schema{"not": schema{"anyOf": pairs}}
	}
}

func jsonTag(f reflect.StructField) (name string, omitempty bool, err error) {
	tag, ok := f.Tag.Lookup("json")
	if !ok {
		return "", false, errors.New("missing json tag")
	}
	name, opts, _ := strings.Cut(tag, ",")
	if name == "" || name == "-" {
		return "", false, fmt.Errorf("json tag %q must name the field", tag)
	}
	return name, slices.Contains(strings.Split(opts, ","), "omitempty"), nil
}

// fieldSchema returns the property schema of one struct field. base carries
// what the enclosing definition says about substitution.
func (g *generator) fieldSchema(parent reflect.Type, f reflect.StructField, d docInfo, base fieldCtx) (schema, bool, error) {
	ctx := base
	_, isRequired := d.get("required")
	annotations := schema{}
	if d.description != "" {
		annotations["description"] = d.description
	}
	isSlice := f.Type.Kind() == reflect.Slice && !g.in.known.opaque(f.Type)
	elem := f.Type
	if elem.Kind() == reflect.Pointer {
		elem = elem.Elem()
	}
	// The secretRef inside SecretValue is the secret value's own shape.
	isSecret := parent != g.in.known.secretValue && (elem == g.in.known.secretValue || elem == g.in.known.secretRef)
	_, secretMarked := d.get("secret")
	if isSecret != secretMarked {
		return nil, false, errors.New("+ruralz:secret must mark exactly the SecretValue and SecretRef fields")
	}
	if !isRequired && f.Type.Kind() != reflect.Pointer && isPresenceSensitive(f.Type) {
		return nil, false, errors.New("an optional bool or number must be a pointer")
	}
	if _, hasDefault := d.get("default"); hasDefault {
		if f.Type.Kind() != reflect.Pointer {
			return nil, false, errors.New("a field with a default must be a pointer")
		}
		if isRequired {
			return nil, false, errors.New("a required field takes no default")
		}
	}
	var impact []string
	var celSpec, celLevels schema
	for _, m := range d.markers {
		switch m.name {
		case "required":
		case "secret":
			annotations["x-ruralz-secret"] = true
			ctx.noSubst = true
		case "ref":
			if !slices.Contains(g.in.source["Kind"].enumOrNil(), m.value) {
				return nil, false, fmt.Errorf("+ruralz:ref=%s is not a kind", m.value)
			}
			annotations["x-ruralz-ref"] = m.value
			ctx.noSubst = true
		case "cel":
			vars, result, ok := strings.Cut(m.value, ":")
			if !ok || vars == "" || !slices.Contains([]string{"bool", "string", "int", "dyn"}, result) {
				return nil, false, fmt.Errorf("+ruralz:cel=%s: want <variables>:<bool|string|int|dyn>", m.value)
			}
			celSpec = schema{"variables": toAny(strings.Split(vars, ",")), "result": result}
			ctx.noSubst = true
		case "celSince":
			var err error
			if celLevels, err = variableLevels(m.value, d); err != nil {
				return nil, false, err
			}
		case "list":
			if !isSlice {
				return nil, false, errors.New("+ruralz:list is only for lists")
			}
			l, err := listKeyword(m.value)
			if err != nil {
				return nil, false, err
			}
			annotations["x-ruralz-list"] = l
		case "impact":
			if impact != nil {
				return nil, false, errors.New("+ruralz:impact given twice; list the classes in one marker")
			}
			classes, err := impactKeyword(m.value)
			if err != nil {
				return nil, false, err
			}
			impact = classes
			annotations["x-ruralz-impact"] = toAny(classes)
		case "since":
			n, err := sinceLevel(m)
			if err != nil {
				return nil, false, err
			}
			annotations["x-ruralz-since"] = n
		case "validation":
			annotations["x-ruralz-validations"] = append(asList(annotations["x-ruralz-validations"]), schema{"rule": m.value})
		case "minProperties":
			// On a field only for a map, the field's own value; a struct
			// takes it as a type marker (structDef).
			if elem.Kind() != reflect.Map {
				return nil, false, errors.New("+ruralz:minProperties on a field is only for maps")
			}
			if n, err := strconv.Atoi(m.value); err != nil || n < 0 {
				return nil, false, fmt.Errorf("+ruralz:minProperties=%s: want a non-negative integer", m.value)
			}
		case "default":
		case "planned":
			// No schema keyword: a row of the served-feature table
			// (plannedTable), which checks the marker.
		default:
			if !isValueMarker(m.name) {
				return nil, false, fmt.Errorf("marker %s is not allowed on a field", m.name)
			}
		}
	}
	// A new or changed secret reference is a security change in diffs
	// (docs/architecture/08-security-and-identity.md, Secrets rule 7).
	if secretMarked && !slices.Contains(impact, securityImpact) {
		return nil, false, errors.New("a +ruralz:secret field needs +ruralz:impact with security")
	}
	if isSlice {
		if _, ok := d.get("list"); !ok {
			return nil, false, errors.New("a list field needs +ruralz:list")
		}
	}

	value, err := g.typeSchema(f.Type, ctx)
	if err != nil {
		return nil, false, err
	}
	value = shallowCopy(value)
	if err := applyValueMarkers(value, d, "field"); err != nil {
		return nil, false, err
	}
	if celSpec != nil {
		// A CEL field holds an expression or is absent: an empty string is
		// RZ-CFG-005 at stage F in every CEL field
		// (docs/architecture/02-configuration-model.md "Allowed places"), so
		// no Node meets one that validation passed. In a map every value is
		// an expression, so the keywords stand on the values.
		if _, set := value["minLength"]; set {
			return nil, false, errors.New("a +ruralz:cel field takes no +ruralz:minLength: its expression is never empty")
		}
		expression := value
		if elem.Kind() == reflect.Map {
			values, ok := value["additionalProperties"].(schema)
			if !ok || values["type"] != "string" {
				return nil, false, errors.New("+ruralz:cel on a map needs string values")
			}
			expression = shallowCopy(values)
			value["additionalProperties"] = expression
		}
		expression["x-ruralz-cel"] = celSpec
		expression["minLength"] = 1
		if celLevels != nil {
			expression["x-ruralz-since-variables"] = celLevels
		}
	}
	if m, ok := d.get("minProperties"); ok {
		n, _ := strconv.Atoi(m.value) // checked with the markers above
		value["minProperties"] = n
	}
	if m, ok := d.get("default"); ok {
		dv, err := g.defaultValue(f.Type, m.value)
		if err != nil {
			return nil, false, fmt.Errorf("+ruralz:default: %w", err)
		}
		if err := g.checkDefault(value, dv); err != nil {
			return nil, false, fmt.Errorf("+ruralz:default=%s: %w", m.value, err)
		}
		annotations["default"] = dv
	}
	if !isSlice {
		value = g.substitutable(value, ctx)
	}
	for k, v := range value {
		if _, clash := annotations[k]; clash {
			return nil, false, fmt.Errorf("keyword %s set twice", k)
		}
		annotations[k] = v
	}
	return annotations, isRequired, nil
}

// variableLevels parses +ruralz:celSince, "<variable>:<level>[,<variable>:<level>...]",
// of a field with the markers d: the schema level of each variable that a later level
// gave to an expression the field had before. The variables that came with the field
// itself have none (docs/architecture/02-configuration-model.md "Schema keywords that
// drive tooling").
func variableLevels(value string, d docInfo) (schema, error) {
	cel, ok := d.get("cel")
	if !ok {
		return nil, errors.New("+ruralz:celSince needs +ruralz:cel beside it")
	}
	vars, _, _ := strings.Cut(cel.value, ":")
	field := 0
	if m, ok := d.get("since"); ok {
		var err error
		if field, err = sinceLevel(m); err != nil {
			return nil, err
		}
	}
	out := schema{}
	for entry := range strings.SplitSeq(value, ",") {
		name, level, ok := strings.Cut(entry, ":")
		n, err := strconv.Atoi(level)
		if !ok || err != nil || n < 1 {
			return nil, fmt.Errorf("+ruralz:celSince=%s: want <variable>:<level>, with a level of 1 or more", value)
		}
		if !slices.Contains(strings.Split(vars, ","), name) {
			return nil, fmt.Errorf("+ruralz:celSince=%s: +ruralz:cel gives the field no variable %q", value, name)
		}
		if _, twice := out[name]; twice {
			return nil, fmt.Errorf("+ruralz:celSince=%s names %s twice", value, name)
		}
		if n <= field {
			return nil, fmt.Errorf("+ruralz:celSince=%s: the field came at level %d, and %s with it", value, field, name)
		}
		out[name] = n
	}
	return out, nil
}

// impactKeyword parses "<class>[,<class>...]": known classes, ascending and
// without repeats, as diffs print them.
func impactKeyword(v string) ([]string, error) {
	classes := strings.Split(v, ",")
	for i, c := range classes {
		if !slices.Contains(impactClasses(), c) {
			return nil, fmt.Errorf("unknown impact class %q", c)
		}
		if i > 0 && c <= classes[i-1] {
			return nil, fmt.Errorf("+ruralz:impact=%s: list the classes once each, in ascending order", v)
		}
	}
	return classes, nil
}

// substitutable adds the ${VAR} alternative in the authoring view to a value
// that permits substitution and whose constraints a ${VAR} expression would
// otherwise fail: a non-string scalar, or a string constrained by an enum or
// a pattern.
func (g *generator) substitutable(value schema, ctx fieldCtx) schema {
	if g.view != authoring || ctx.noSubst || (!g.isNonStringScalar(value) && !g.isConstrainedString(value)) {
		return value
	}
	return schema{"anyOf": []any{value, ref(substDefName)}}
}

// isNonStringScalar reports whether instances are integers, numbers or
// booleans, or a definition that accepts them (ByteSize, IntOrString).
func (g *generator) isNonStringScalar(s schema) bool {
	if r, ok := s["$ref"].(string); ok {
		name := strings.TrimPrefix(r, defsPrefix)
		switch name {
		case "ByteSize", "IntOrString":
			return true
		default:
			return false
		}
	}
	switch s["type"] {
	case "integer", "number", "boolean":
		return true
	default:
		return false
	}
}

// isConstrainedString reports whether s, or the definition it references,
// is a string restricted by an enum or a pattern.
func (g *generator) isConstrainedString(s schema) bool {
	if r, ok := s["$ref"].(string); ok {
		def, ok := g.defs[strings.TrimPrefix(r, defsPrefix)]
		if !ok {
			return false
		}
		s = def
	}
	if s["type"] != "string" {
		return false
	}
	_, hasEnum := s["enum"]
	_, hasPattern := s["pattern"]
	return hasEnum || hasPattern
}

// checkDefault verifies a default value against the value keywords of its
// field, so the generated schema never carries a default it would reject.
func (g *generator) checkDefault(value schema, dv any) error {
	constraints := value
	if r, ok := value["$ref"].(string); ok {
		if def, ok := g.defs[strings.TrimPrefix(r, defsPrefix)]; ok {
			constraints = shallowCopy(def)
			for k, v := range value {
				constraints[k] = v
			}
		}
	}
	switch v := dv.(type) {
	case int64:
		return checkRange(constraints, float64(v))
	case float64:
		return checkRange(constraints, v)
	case string:
		return checkString(constraints, v)
	default:
		return nil
	}
}

// checkRange applies minimum and maximum.
func checkRange(s schema, n float64) error {
	if lo, ok := asNumber(s["minimum"]); ok && n < lo {
		return fmt.Errorf("below the minimum %v", s["minimum"])
	}
	if hi, ok := asNumber(s["maximum"]); ok && n > hi {
		return fmt.Errorf("above the maximum %v", s["maximum"])
	}
	return nil
}

// checkString applies pattern, minLength and maxLength.
func checkString(s schema, v string) error {
	if p, ok := s["pattern"].(string); ok {
		re, err := regexp.Compile(p)
		if err != nil {
			return fmt.Errorf("pattern %q: %w", p, err)
		}
		if !re.MatchString(v) {
			return fmt.Errorf("does not match the pattern %q", p)
		}
	}
	n := len([]rune(v))
	if lo, ok := s["minLength"].(int); ok && n < lo {
		return fmt.Errorf("shorter than minLength %d", lo)
	}
	if hi, ok := s["maxLength"].(int); ok && n > hi {
		return fmt.Errorf("longer than maxLength %d", hi)
	}
	return nil
}

// asNumber converts a minimum or maximum keyword value.
func asNumber(v any) (float64, bool) {
	switch n := v.(type) {
	case int64:
		return float64(n), true
	case float64:
		return n, true
	default:
		return 0, false
	}
}

func isPresenceSensitive(t reflect.Type) bool {
	switch t.Kind() {
	case reflect.Bool, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64, reflect.Int,
		reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64, reflect.Uint,
		reflect.Float32, reflect.Float64:
		return true
	default:
		return false
	}
}

// isValueMarker reports markers that emit standard value keywords.
func isValueMarker(name string) bool {
	switch name {
	case "minItems", "minimum", "maximum", "pattern", "minLength", "maxLength":
		return true
	default:
		return false
	}
}

// applyValueMarkers adds standard value keywords to s.
func applyValueMarkers(s schema, d docInfo, where string) error {
	for _, m := range d.markers {
		if !isValueMarker(m.name) {
			continue
		}
		switch m.name {
		case "pattern":
			s["pattern"] = m.value
		case "minimum", "maximum":
			n, err := strconv.ParseFloat(m.value, 64)
			if err != nil {
				return fmt.Errorf("%s: %s: %w", where, m.name, err)
			}
			if n == float64(int64(n)) {
				s[m.name] = int64(n)
			} else {
				s[m.name] = n
			}
		default: // minItems, minLength, maxLength
			n, err := strconv.Atoi(m.value)
			if err != nil || n < 0 {
				return fmt.Errorf("%s: %s=%s: want a non-negative integer", where, m.name, m.value)
			}
			s[m.name] = n
		}
	}
	return nil
}

// defaultValue parses a +ruralz:default value for the field type.
func (g *generator) defaultValue(t reflect.Type, raw string) (any, error) {
	if t.Kind() == reflect.Pointer {
		t = t.Elem()
	}
	switch t {
	case g.in.known.duration, g.in.known.byteSize:
		// The version's own type reads its text form.
		v := reflect.New(t)
		if err := json.Unmarshal([]byte(strconv.Quote(raw)), v.Interface()); err != nil {
			return nil, err
		}
		if t == g.in.known.duration {
			return time.Duration(v.Elem().Int()).String(), nil
		}
		return v.Elem().Int(), nil
	default:
	}
	switch t.Kind() {
	case reflect.String:
		s := raw
		if unq, err := strconv.Unquote(raw); err == nil {
			s = unq
		}
		if info := g.in.source[t.Name()]; t.Name() != "" && info != nil && len(info.enum) > 0 && !slices.Contains(info.enum, s) {
			return nil, fmt.Errorf("%q is not a %s value", s, t.Name())
		}
		return s, nil
	case reflect.Bool:
		return strconv.ParseBool(raw)
	case reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64, reflect.Int:
		return strconv.ParseInt(raw, 10, 64)
	case reflect.Float32, reflect.Float64:
		return strconv.ParseFloat(raw, 64)
	default:
		return nil, fmt.Errorf("no default syntax for %s", t)
	}
}

// listKeyword parses "<type>[,key=<field>]" into the x-ruralz-list value.
func listKeyword(v string) (schema, error) {
	kind, rest, hasKey := strings.Cut(v, ",")
	switch kind {
	case "map", "orderedMap":
		key, ok := strings.CutPrefix(rest, "key=")
		if !hasKey || !ok || key == "" {
			return nil, fmt.Errorf("+ruralz:list=%s needs key=<field>", kind)
		}
		return schema{"type": kind, "key": key}, nil
	case "set", "atomic":
		if hasKey {
			return nil, fmt.Errorf("+ruralz:list=%s takes no key", kind)
		}
		return schema{"type": kind}, nil
	default:
		return nil, fmt.Errorf("unknown list type %q", kind)
	}
}

func toAny(values []string) []any {
	out := make([]any, len(values))
	for i, v := range values {
		out[i] = v
	}
	return out
}

func shallowCopy(s schema) schema {
	out := make(schema, len(s))
	for k, v := range s {
		out[k] = v
	}
	return out
}
