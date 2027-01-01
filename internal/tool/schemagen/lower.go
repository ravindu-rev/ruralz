// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strconv"
	"strings"
)

// lowering rewrites definitions of the rendered view of a version as the
// Kubernetes structural schema of that version of one
// CustomResourceDefinition
// (docs/engineering/02-repository-layout-and-conventions.md, "Schema
// generation from Go types"). What has no structural form and is a rule
// over the fields of one object becomes a validation rule; what neither
// form holds goes to checks.
type lowering struct {
	// defs are the $defs of the rendered view.
	defs map[string]any
	// inside names the definitions being inlined, the innermost last.
	inside []string
	// spent is the estimated cost of the rules written so far.
	spent uint64
	// levels is the apiVersion whose schema levels go to checks, "" for
	// none: a Revision has those of the hub, whichever version its objects
	// were written in.
	levels string
	// level is the highest schema level of the field being lowered and of
	// those around it: what stands in it needs no level below that.
	level int
	// checks collects what the API server cannot check.
	checks *checks
}

// check is one row of the control-only list: a check of the rendered view,
// the fields it covers, and why admission cannot run it.
type check struct {
	what, why string
	fields    []string
}

// checks are the control-only checks, one row per check and reason.
type checks struct {
	rows []*check
}

// add records a check of field, once: a field inside one the same check
// already names adds nothing.
func (c *checks) add(what, field, why string) {
	for _, r := range c.rows {
		if r.what != what || r.why != why {
			continue
		}
		for _, f := range r.fields {
			if rest, ok := strings.CutPrefix(field, f); ok && (rest == "" || strings.ContainsAny(rest[:1], ".[{")) {
				return
			}
		}
		r.fields = append(r.fields, field)
		return
	}
	c.rows = append(c.rows, &check{what: what, why: why, fields: []string{field}})
}

// value lowers the schema node n of the field at. count is how many values
// n describes in one object at most, 0 when a list or map without a
// maximum holds them.
func (l *lowering) value(n map[string]any, at string, count uint64) (map[string]any, error) {
	depth := len(l.inside)
	defer func() { l.inside = l.inside[:depth] }()
	n, err := l.inline(n)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", at, err)
	}
	out := map[string]any{}
	var rules []any
	for _, k := range sortedKeys(n) {
		v := n[k]
		switch k {
		case "description", "type", "enum", "pattern", "minLength", "maxLength", "minimum", "maximum",
			"minItems", "maxItems", "minProperties", "maxProperties", "required":
			out[k] = v
		case "default":
			// Stage G materializes defaults for every source, so a stored
			// object keeps what its author wrote.
		case "x-ruralz-impact", "x-ruralz-secret":
			// They drive diffs and rendering. That a secret field takes only
			// a secretRef is the schema of its value.
		case "x-ruralz-ref":
			l.checks.add(fmt.Sprintf("The `%s` the field names exists", v), at,
				"Admission sees one object, and related objects arrive in any order")
		case "x-ruralz-cel":
			l.checks.add("The CEL expression compiles to its result type", at,
				"It reads variables only Ruralz has, such as `request` and `consumer`")
		case "x-ruralz-since", "x-ruralz-since-values", "x-ruralz-since-variables":
			// Below, the level of the field before those of its values and variables.
		case "x-ruralz-validations":
			rules, _ = v.([]any)
		case "properties", "items", "additionalProperties", "allOf", "anyOf", "x-ruralz-list":
			// Lowered below, by type.
		default:
			return nil, fmt.Errorf("%s: the keyword %s has no form in a CustomResourceDefinition", at, k)
		}
	}
	around := l.level
	defer func() { l.level = around }()
	if err := l.since(n, at); err != nil {
		return nil, fmt.Errorf("%s: %w", at, err)
	}
	if d, ok := n["default"]; ok {
		out["description"] = describeDefault(out["description"], d)
	}
	switch t := n["type"]; t {
	case "object":
		err = l.object(n, out, at, count)
	case "array":
		err = l.array(n, out, at, count)
	case "string", "integer", "number", "boolean":
		if n["anyOf"] != nil {
			err = errors.New("a value of a type takes no alternatives")
		}
	case nil:
		if n["anyOf"] == nil {
			err = errors.New("a value without a type")
			break
		}
		// inline moved what the two alternatives demand to n itself.
		out["x-kubernetes-int-or-string"] = true
		out["anyOf"] = []any{map[string]any{"type": "integer"}, map[string]any{"type": "string"}}
	default:
		err = fmt.Errorf("the type %v has no form in a CustomResourceDefinition", t)
	}
	if err != nil {
		return nil, fmt.Errorf("%s: %w", at, err)
	}
	if err := l.combinations(n, out, at, count); err != nil {
		return nil, fmt.Errorf("%s: %w", at, err)
	}
	for _, r := range rules {
		entry, _ := r.(map[string]any)
		rule, _ := entry["rule"].(string)
		message, _ := entry["message"].(string)
		what := fmt.Sprintf("The rule `%s` holds", rule)
		if err := l.rule(out, at, count, rule, message, what); err != nil {
			return nil, fmt.Errorf("%s: %w", at, err)
		}
	}
	return out, nil
}

// since adds the schema levels of the field n, of its enum values and of the
// variables of its expression to the checks, each only where it is above the
// level of what stands around it.
func (l *lowering) since(n map[string]any, at string) error {
	need := func(v any, what string) (int, error) {
		level, err := strconv.Atoi(fmt.Sprint(v))
		if err != nil {
			return 0, fmt.Errorf("the schema level %v is no number", v)
		}
		if level > l.level && l.levels != "" {
			l.checks.add(fmt.Sprintf("Every Node of a target Cluster serves schema level %d of `%s`, which added the %s", level, l.levels, what), at,
				"The API server does not know the schema level of the Nodes")
		}
		return level, nil
	}
	if v, ok := n["x-ruralz-since"]; ok {
		level, err := need(v, "field")
		if err != nil {
			return err
		}
		l.level = max(l.level, level)
	}
	for _, of := range [...]struct{ keyword, what string }{
		{"x-ruralz-since-values", "value"},
		{"x-ruralz-since-variables", "variable"},
	} {
		levels, _ := n[of.keyword].(map[string]any)
		for _, name := range sortedKeys(levels) {
			if _, err := need(levels[name], of.what+" `"+name+"`"); err != nil {
				return err
			}
		}
	}
	return nil
}

// inline replaces the $ref of n by the definition it names. A keyword
// beside the $ref joins the definition's own, as draft 2020-12 applies
// both. A definition reached from inside itself fails: a structural schema
// is a finite tree.
func (l *lowering) inline(n map[string]any) (map[string]any, error) {
	for n["$ref"] != nil {
		name := strings.TrimPrefix(fmt.Sprint(n["$ref"]), defsPrefix)
		def, ok := l.defs[name].(map[string]any)
		if !ok {
			return nil, fmt.Errorf("no definition %s", name)
		}
		if i := slices.Index(l.inside, name); i >= 0 {
			return nil, fmt.Errorf("the definition %s holds itself (%s), and a CustomResourceDefinition has no recursive schema",
				name, strings.Join(append(slices.Clone(l.inside[i:]), name), " > "))
		}
		l.inside = append(l.inside, name)
		beside := shallowCopy(n)
		delete(beside, "$ref")
		var err error
		if n, err = join(def, beside); err != nil {
			return nil, err
		}
	}
	return intOrString(n)
}

// join returns a schema whose values satisfy both a and b. The text of b
// wins: it says what this field holds, a what its type does.
func join(a, b map[string]any) (map[string]any, error) {
	out := shallowCopy(a)
	for _, k := range sortedKeys(b) {
		v := b[k]
		prev, both := out[k]
		if !both || k == "description" || k == "default" {
			out[k] = v
			continue
		}
		switch k {
		case "pattern":
			out["allOf"] = append(slices.Clone(asList(out["allOf"])), map[string]any{"pattern": v})
		case "allOf", "x-ruralz-validations":
			out[k] = append(slices.Clone(asList(prev)), asList(v)...)
		case "minimum", "minLength", "minItems", "minProperties", "maximum", "maxLength", "maxItems", "maxProperties":
			x, errX := strconv.ParseFloat(fmt.Sprint(prev), 64)
			y, errY := strconv.ParseFloat(fmt.Sprint(v), 64)
			if errX != nil || errY != nil {
				return nil, fmt.Errorf("%s is no number", k)
			}
			if strings.HasPrefix(k, "min") == (y > x) {
				out[k] = v
			}
		default:
			return nil, fmt.Errorf("%s is set on a definition and beside its $ref", k)
		}
	}
	return out, nil
}

// intOrString rewrites the anyOf of an integer and a string, the form of a
// byte size and of a port, as one schema without a type: Kubernetes takes
// the two alternatives only bare, beside what they demand, and a number
// keyword never applies to a string nor a string keyword to a number.
func intOrString(n map[string]any) (map[string]any, error) {
	alternatives := asList(n["anyOf"])
	if len(alternatives) == 0 {
		return n, nil
	}
	out := shallowCopy(n)
	delete(out, "anyOf")
	var types []string
	for _, a := range alternatives {
		branch := shallowCopy(a.(map[string]any))
		t, _ := branch["type"].(string)
		types = append(types, t)
		delete(branch, "type")
		allowed := []string{"minimum", "maximum"}
		if t == "string" {
			allowed = []string{"pattern", "minLength", "maxLength"}
		}
		for _, k := range sortedKeys(branch) {
			if !slices.Contains(allowed, k) {
				return nil, fmt.Errorf("the keyword %s of an alternative has no form in a CustomResourceDefinition", k)
			}
		}
		var err error
		if out, err = join(out, branch); err != nil {
			return nil, err
		}
	}
	if !slices.Equal(types, []string{"integer", "string"}) {
		return nil, fmt.Errorf("the alternatives of %s have no form in a CustomResourceDefinition", strings.Join(types, " and "))
	}
	out["anyOf"] = n["anyOf"]
	return out, nil
}

// object lowers the fields of an object. An object the view leaves open is
// stored whole, since the API server drops what a schema does not name.
func (l *lowering) object(n, out map[string]any, at string, count uint64) error {
	props, _ := n["properties"].(map[string]any)
	switch extra := n["additionalProperties"].(type) {
	case map[string]any:
		if len(props) > 0 {
			return errors.New("an object has named fields and a schema for the others")
		}
		values, err := l.value(extra, at+"{}", 0)
		if err != nil {
			return err
		}
		out["additionalProperties"] = values
		return nil
	case nil:
		out["x-kubernetes-preserve-unknown-fields"] = true
		l.checks.add("The content of the field is valid", at, "The CRD stores the field without a schema")
	}
	if len(props) == 0 {
		return nil
	}
	fields := map[string]any{}
	for _, name := range sortedKeys(props) {
		f, err := l.value(props[name].(map[string]any), at+"."+name, count)
		if err != nil {
			return err
		}
		fields[name] = f
	}
	out["properties"] = fields
	return nil
}

// array lowers a list and how it merges in a server-side apply, as it does in
// an overlay: a map or an orderedMap list by its key, in the order applied,
// and any other list whole. A set does not become the list type set, which
// merges by value and loses the field when an apply empties it.
func (l *lowering) array(n, out map[string]any, at string, count uint64) error {
	items, ok := n["items"].(map[string]any)
	if !ok {
		return errors.New("a list without items")
	}
	if most, bounded := number(n["maxItems"]); bounded && count > 0 {
		count = mulCost(count, most)
	} else {
		count = 0
	}
	item, err := l.value(items, at+"[]", count)
	if err != nil {
		return err
	}
	out["items"] = item
	list, _ := n["x-ruralz-list"].(map[string]any)
	switch list["type"] {
	case "map", "orderedMap":
		key, _ := list["key"].(string)
		props, _ := item["properties"].(map[string]any)
		field, _ := props[key].(map[string]any)
		if !slices.Contains(stringList(item["required"]), key) || !scalar(field) {
			return fmt.Errorf("the list key %s is no required scalar of its entries", key)
		}
		out["x-kubernetes-list-type"] = "map"
		out["x-kubernetes-list-map-keys"] = []any{key}
	case "set":
		l.checks.add("No value stands in the list twice", at,
			"The API server looks for a repeated value only in a list it merges by value, and this one is replaced whole")
		out["x-kubernetes-list-type"] = "atomic"
	default:
		out["x-kubernetes-list-type"] = "atomic"
	}
	return nil
}

// scalar reports whether n has one scalar type.
func scalar(n map[string]any) bool {
	return slices.Contains([]any{"string", "integer", "number", "boolean"}, n["type"])
}

// combinations lowers the allOf of n: a further pattern stays, a rule on
// which fields go together becomes a validation rule, whose message says
// what a structural oneOf leaves the author to guess, and the choice of a
// field's schema by another field's value is a check of the content of a
// field stored whole, which object lists.
func (l *lowering) combinations(n, out map[string]any, at string, count uint64) error {
	var patterns []any
	for _, e := range asList(n["allOf"]) {
		entry, _ := e.(map[string]any)
		if entry["pattern"] != nil && len(entry) == 1 {
			patterns = append(patterns, entry)
			continue
		}
		if field, ok := dispatch(entry); ok {
			fields, _ := out["properties"].(map[string]any)
			target, _ := fields[field].(map[string]any)
			if target["x-kubernetes-preserve-unknown-fields"] != true {
				return fmt.Errorf("the schema of %s depends on another field, and only a field stored whole may do so", field)
			}
			continue
		}
		rule, message, err := presence(entry)
		if err != nil {
			return err
		}
		if err := l.rule(out, at, count, rule, message, message); err != nil {
			return err
		}
	}
	if patterns != nil {
		out["allOf"] = patterns
	}
	return nil
}

// rule adds a validation rule to out, or a control-only check named what
// when the API server cannot run the rule or refuses its cost.
func (l *lowering) rule(out map[string]any, at string, count uint64, rule, message, what string) error {
	lowered, cost, err := lowerRule(rule, out)
	var why controlOnlyError
	switch {
	case errors.As(err, &why):
		l.checks.add(what, at, "The rule "+string(why))
		return nil
	case err != nil:
		return fmt.Errorf("rule %q: %w", rule, err)
	}
	if count == 0 {
		count = celRequestBytes / (celMin(out) + 1)
	}
	cost = mulCost(cost, count)
	switch {
	case cost > celRuleBudget:
		l.checks.add(what, at, fmt.Sprintf("The estimated cost %d of the rule is over the API server's limit of %d for one rule", cost, uint64(celRuleBudget)))
		return nil
	case addCost(l.spent, cost) > celCRDBudget:
		l.checks.add(what, at, fmt.Sprintf("The rules of the CRD would cost %d together, over the API server's limit of %d", addCost(l.spent, cost), uint64(celCRDBudget)))
		return nil
	}
	l.spent += cost
	entry := map[string]any{"rule": lowered}
	if message != "" {
		entry["message"] = message
	}
	out["x-kubernetes-validations"] = append(asList(out["x-kubernetes-validations"]), entry)
	return nil
}

// dispatch reads an allOf entry that gives a field its schema when a
// sibling has a value, as the type of a Policy does for its config, and
// returns the field.
func dispatch(entry map[string]any) (field string, ok bool) {
	then, _ := entry["then"].(map[string]any)
	props, _ := then["properties"].(map[string]any)
	if _, _, ok := ifMember(entry["if"]); !ok || len(props) != 1 {
		return "", false
	}
	return sortedKeys(props)[0], true
}

// ifMember reads the if of an allOf entry: one member with one value.
func ifMember(v any) (member string, value any, ok bool) {
	cond, _ := v.(map[string]any)
	props, _ := cond["properties"].(map[string]any)
	if len(props) != 1 {
		return "", nil, false
	}
	member = sortedKeys(props)[0]
	p, _ := props[member].(map[string]any)
	value, ok = p["const"]
	return member, value, ok
}

// What the message of a rule begins with that requires one field of several.
const (
	oneOfThese  = "exactly one of "
	someOfThese = "at least one of "
)

// presence returns the validation rule of an allOf entry that says which
// fields go together, one of the forms fieldCombination and requiredIf
// write, and a message in the words of Ruralz's own schema validation.
func presence(entry map[string]any) (rule, message string, err error) {
	has := func(field string) string {
		name, ok := celName(field)
		if !ok && err == nil {
			err = fmt.Errorf("no rule can name the field %s", field)
		}
		return "has(self." + name + ")"
	}
	count := func(fields []string) string {
		terms := make([]string, len(fields))
		for i, f := range fields {
			terms[i] = "(" + has(f) + " ? 1 : 0)"
		}
		return strings.Join(terms, " + ")
	}
	switch {
	case entry["oneOf"] != nil:
		fields := requiredFields(asList(entry["oneOf"]), 1)
		message = oneOfThese + strings.Join(fields, ", ") + " is required"
		if len(fields) == 2 {
			rule = has(fields[0]) + " != " + has(fields[1])
		} else {
			rule = count(fields) + " == 1"
		}
		if len(fields) < 2 {
			err = errors.New("a oneOf that is no choice of fields")
		}
	case entry["anyOf"] != nil:
		fields := requiredFields(asList(entry["anyOf"]), 1)
		message = someOfThese + strings.Join(fields, ", ") + " is required"
		terms := make([]string, len(fields))
		for i, f := range fields {
			terms[i] = has(f)
		}
		rule = strings.Join(terms, " || ")
		if len(fields) < 2 {
			err = errors.New("an anyOf that is no choice of fields")
		}
	case entry["not"] != nil:
		not, _ := entry["not"].(map[string]any)
		pairs := []any{not}
		if not["anyOf"] != nil {
			pairs = asList(not["anyOf"])
		}
		fields := requiredFields(pairs, 2)
		message = "at most one of " + strings.Join(fields, ", ") + " is allowed"
		if len(fields) == 2 {
			rule = "!(" + has(fields[0]) + " && " + has(fields[1]) + ")"
		} else {
			rule = count(fields) + " <= 1"
		}
		if len(fields) < 2 {
			err = errors.New("a not that is no pair of fields")
		}
	case entry["if"] != nil:
		member, value, ok := ifMember(entry["if"])
		fields := requiredFields([]any{entry["then"]}, 1)
		if !ok || len(fields) != 1 {
			return "", "", errors.New("an if that requires no field")
		}
		name, _ := celName(member)
		equal := "self." + name + " == " + celLiteral(value)
		switch value {
		case true:
			equal = "self." + name
		case false:
			equal = "!self." + name
		}
		rule = "!(" + has(member) + " && " + equal + ") || " + has(fields[0])
		message = fmt.Sprintf("%s is required when %s is %v", fields[0], member, value)
	default:
		err = fmt.Errorf("the allOf entry %v has no form in a CustomResourceDefinition", sortedKeys(entry))
	}
	return rule, message, err
}

// requiredFields returns the fields that branches of only
// {"required": [n names]} name, in order, or nil for any other branch.
func requiredFields(branches []any, n int) []string {
	var out []string
	for _, b := range branches {
		branch, _ := b.(map[string]any)
		names := stringList(branch["required"])
		if len(branch) != 1 || len(names) != n {
			return nil
		}
		for _, name := range names {
			if !slices.Contains(out, name) {
				out = append(out, name)
			}
		}
	}
	return out
}

// celLiteral writes a const of the schema as a CEL literal, single-quoted
// where that needs no escape, which reads better inside YAML.
func celLiteral(v any) string {
	s, ok := v.(string)
	if !ok {
		return fmt.Sprint(v)
	}
	if q := strconv.Quote(s); q == `"`+s+`"` && !strings.Contains(s, "'") {
		return "'" + s + "'"
	}
	return strconv.Quote(s)
}

// describeDefault adds the default to a description, the only place a CRD
// states it.
func describeDefault(description, value any) string {
	text, err := json.Marshal(value)
	if err != nil {
		text = []byte(fmt.Sprint(value))
	}
	d, _ := description.(string)
	return strings.TrimSpace(d + " Default: " + string(text) + ".")
}

// number returns the keyword value v, a json.Number, as a count.
func number(v any) (uint64, bool) {
	n, ok := v.(json.Number)
	if !ok {
		return 0, false
	}
	u, err := strconv.ParseUint(n.String(), 10, 64)
	return u, err == nil
}

// stringList returns the strings of a JSON array.
func stringList(v any) []string {
	var out []string
	for _, e := range asList(v) {
		if s, ok := e.(string); ok {
			out = append(out, s)
		}
	}
	return out
}

func sortedKeys[V any](m map[string]V) []string { return slices.Sorted(maps.Keys(m)) }
