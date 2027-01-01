// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package configschema

import (
	"errors"
	"fmt"
	"slices"
	"sort"
	"strconv"
	"strings"

	"github.com/ravindu-rev/ruralz/internal/expr"
	"github.com/ravindu-rev/ruralz/pkg/config/v1alpha1"
)

// KeywordValidations is the keyword of a configSchema's CEL rules
// (docs/architecture/02-configuration-model.md "Plugin").
const KeywordValidations = "x-ruralz-validations"

// KeywordRaw marks the one field of a proxy-wasm filter's config whose text is the
// whole configuration that the filter gets
// (docs/architecture/05-wasm-plugin-system.md "proxy-wasm adapter", Start).
const KeywordRaw = "x-ruralz-raw"

// keywordPrefix starts every Ruralz schema keyword.
const keywordPrefix = "x-ruralz-"

// known reports whether k is a keyword of the configSchema vocabulary.
func known(k string) bool {
	return k == KeywordSecret || k == KeywordKey || k == KeywordValidations || k == KeywordRaw
}

// ErrPlacement reports an x-ruralz-* keyword where the host does not honor
// it, or one the configSchema vocabulary does not have.
var ErrPlacement = errors.New("misplaced keyword")

// ErrRule reports an x-ruralz-validations value of the wrong shape.
var ErrRule = errors.New("malformed rule")

// Rule is one x-ruralz-validations entry of a configSchema: a CEL rule
// over self, the config value at Path.
type Rule struct {
	// Path is the config path of the value the rule validates, as
	// Field.Path writes it; nil is the whole config.
	Path []string
	// Pointer is the RFC 6901 JSON Pointer of the entry in the
	// configSchema.
	Pointer string
	// Rule is the CEL source; Message is the authored message, "" when
	// none.
	Rule, Message string
}

// Layout is what a configSchema states beyond JSON Schema: its secret and
// key fields and its CEL rules.
type Layout struct {
	// Fields are the marked fields in path order.
	Fields []Field
	// Rules are the rules in schema order: a schema object's rules before
	// those of its properties, in name order, its items and its
	// additionalProperties.
	Rules []Rule
	// Raw names the field of the config that KeywordRaw marks, "" for none.
	Raw string
}

// Text returns the whole configuration that the resolved config doc holds in the
// field that KeywordRaw marks, empty when doc leaves it out; ok is false without such
// a field. The configSchema has accepted doc, in which the field is a string.
func (l *Layout) Text(doc any) (text string, ok bool) {
	if l.Raw == "" {
		return "", false
	}
	m, _ := doc.(map[string]any)
	text, _ = m[l.Raw].(string)
	return text, true
}

// Fits returns why a Plugin of abi cannot have the configSchema: a guest of Plugin ABI
// v1 gets its config as JSON always, and the proxy-wasm ABI has no function that would
// use a key of the host.
func (l *Layout) Fits(abi v1alpha1.PluginABI) error {
	if abi != v1alpha1.PluginABIProxyWasm {
		if l.Raw == "" {
			return nil
		}
		return fmt.Errorf("%s at %s: %w: only a Plugin of abi %s takes its config as a text",
			KeywordRaw, PathText([]string{l.Raw}), ErrPlacement, v1alpha1.PluginABIProxyWasm)
	}
	for _, f := range l.Fields {
		if f.Key {
			return fmt.Errorf("%s at %s: %w: abi %s has no function that uses a key",
				KeywordKey, PathText(f.Path), ErrPlacement, v1alpha1.PluginABIProxyWasm)
		}
	}
	return nil
}

// Read returns the Layout of a configSchema. The host honors the
// keywords of the configSchema vocabulary, x-ruralz-secret, x-ruralz-key,
// x-ruralz-validations and x-ruralz-raw, only where it can tell which config
// values they name: on the schema root and under properties, items and
// additionalProperties, at any depth, as Kubernetes honors validation
// rules only in a structural schema. Anywhere else, inside allOf or a
// $defs entry a $ref reaches, a marker would leave its field unprotected
// and a rule would never run, so Read refuses every keyword there
// (ErrPlacement), as it does an x-ruralz-* keyword outside the
// vocabulary, a marker on the root, a field marked both secret and key,
// and any keyword inside a marked field, whose value the guest receives
// whole (a rule on the marked schema itself validates that value).
// Malformed markers fail with ErrMarker: an x-ruralz-secret other than
// true, which would leave a mistyped secret field unprotected, or an
// x-ruralz-key whose algorithm is outside Algorithms or whose operations
// its keys do not support. An x-ruralz-validations that is no array of
// {rule, message} entries, rule a non-empty string, fails with ErrRule.
// x-ruralz-raw has a place on a property of the root alone (raw), and a field
// that it marks may be secret.
func Read(schema map[string]any) (*Layout, error) {
	l := &Layout{}
	if schema == nil {
		return l, nil
	}
	if _, ok := schema[KeywordSecret]; ok {
		return nil, fmt.Errorf("%s at the configSchema root: %w: config is an object, so only its fields can be secret", KeywordSecret, ErrPlacement)
	}
	if _, ok := schema[KeywordKey]; ok {
		return nil, fmt.Errorf("%s at the configSchema root: %w: config is an object, so only its fields can be keys", KeywordKey, ErrPlacement)
	}
	if err := l.walk(schema, nil, ""); err != nil {
		return nil, err
	}
	if err := l.raw(schema); err != nil {
		return nil, err
	}
	sort.SliceStable(l.Fields, func(i, j int) bool {
		return strings.Join(l.Fields[i].Path, ".") < strings.Join(l.Fields[j].Path, ".")
	})
	return l, nil
}

// raw reads x-ruralz-raw: true from the properties of the configSchema's root. The
// text of the field that it marks is the whole configuration of the filter, so the
// config can have no other member, and the configSchema has to say so: that field,
// of type string, is its only property, and additionalProperties is false.
func (l *Layout) raw(schema map[string]any) error {
	props, _ := schema["properties"].(map[string]any)
	for _, name := range sortedKeys(props) {
		field, _ := props[name].(map[string]any)
		v, marked := field[KeywordRaw]
		if !marked {
			continue
		}
		at := PathText([]string{name})
		if on, _ := v.(bool); !on {
			return fmt.Errorf("%s at %s: %w: the value is not true", KeywordRaw, at, ErrMarker)
		}
		if _, key := field[KeywordKey]; key {
			return fmt.Errorf("%s and %s at %s: %w: a key stays in the host", KeywordRaw, KeywordKey, at, ErrMarker)
		}
		if field["type"] != "string" {
			return fmt.Errorf("%s at %s: %w: the field is not of type string", KeywordRaw, at, ErrMarker)
		}
		if more, ok := schema["additionalProperties"].(bool); len(props) > 1 || !ok || more {
			return fmt.Errorf("%s at %s: %w: the field is the whole config, so it is the only property, and additionalProperties is false", KeywordRaw, at, ErrPlacement)
		}
		l.Raw = name
	}
	return nil
}

// walk reads the structural schema object node, the schema of the config
// values at path, whose pointer in the configSchema is ptr.
func (l *Layout) walk(node map[string]any, path []string, ptr string) error {
	for _, k := range sortedKeys(node) {
		switch {
		case !strings.HasPrefix(k, keywordPrefix):
		case !known(k):
			return fmt.Errorf("%s at %s: %w: a configSchema holds only %s, %s, %s and %s",
				clip(k), pointerText(ptr), ErrPlacement, KeywordSecret, KeywordKey, KeywordValidations, KeywordRaw)
		case k == KeywordRaw && (!strings.HasPrefix(ptr, "/properties/") || strings.Count(ptr, "/") != 2):
			return fmt.Errorf("%s at %s: %w: it marks a property of the configSchema root", KeywordRaw, pointerText(ptr), ErrPlacement)
		}
	}
	_, secret := node[KeywordSecret]
	_, key := node[KeywordKey]
	if secret && key {
		return fmt.Errorf("%s and %s at %s: %w: a field is a secret or a key, not both", KeywordSecret, KeywordKey, PathText(path), ErrMarker)
	}
	if err := l.rules(node, path, ptr); err != nil {
		return err
	}
	switch {
	case secret:
		if b, _ := node[KeywordSecret].(bool); !b {
			return fmt.Errorf("%s at %s: %w: the value is not true", KeywordSecret, PathText(path), ErrMarker)
		}
		l.Fields = append(l.Fields, Field{Path: slices.Clone(path)})
		return refuseBelow(node, ptr, "inside the field "+PathText(path)+" that "+KeywordSecret+" marks, whose value the guest receives whole")
	case key:
		f, err := keyField(node[KeywordKey])
		if err != nil {
			return fmt.Errorf("%s at %s: %w", KeywordKey, PathText(path), err)
		}
		f.Path = slices.Clone(path)
		l.Fields = append(l.Fields, f)
		return refuseBelow(node, ptr, "inside the field "+PathText(path)+" that "+KeywordKey+" marks, whose key the host holds")
	}
	if props, ok := node["properties"].(map[string]any); ok {
		for _, n := range sortedKeys(props) {
			if sub, ok := props[n].(map[string]any); ok {
				if err := l.walk(sub, append(slices.Clone(path), n), ptr+"/properties/"+escapeToken(n)); err != nil {
					return err
				}
			}
		}
	}
	if sub, ok := node["items"].(map[string]any); ok {
		if err := l.walk(sub, append(slices.Clone(path), "[]"), ptr+"/items"); err != nil {
			return err
		}
	}
	if sub, ok := node["additionalProperties"].(map[string]any); ok {
		if err := l.walk(sub, append(slices.Clone(path), "{}"), ptr+"/additionalProperties"); err != nil {
			return err
		}
	}
	const why = "honored only on the configSchema root and under properties, items and additionalProperties"
	for _, k := range sortedKeys(node) {
		switch k {
		case "properties", "additionalProperties":
			continue
		case "items":
			if _, ok := node[k].(map[string]any); ok {
				continue
			}
		}
		if err := refuseSchemas(k, node[k], ptr+"/"+escapeToken(k), why); err != nil {
			return err
		}
	}
	return nil
}

// rules reads the x-ruralz-validations of node, the schema of the values
// at path.
func (l *Layout) rules(node map[string]any, path []string, ptr string) error {
	v, ok := node[KeywordValidations]
	if !ok {
		return nil
	}
	at := ptr + "/" + KeywordValidations
	list, ok := v.([]any)
	if !ok {
		return fmt.Errorf("%s at %s: %w: the value is not an array", KeywordValidations, pointerText(at), ErrRule)
	}
	for i, e := range list {
		ep := at + "/" + strconv.Itoa(i)
		m, ok := e.(map[string]any)
		if !ok {
			return fmt.Errorf("%s at %s: %w: the entry is not an object", KeywordValidations, pointerText(ep), ErrRule)
		}
		r := Rule{Path: slices.Clone(path), Pointer: ep}
		for _, k := range sortedKeys(m) {
			switch k {
			case "rule":
				s, ok := m[k].(string)
				if !ok || s == "" {
					return fmt.Errorf("%s at %s: %w: rule is not a non-empty string", KeywordValidations, pointerText(ep), ErrRule)
				}
				r.Rule = s
			case "message":
				s, ok := m[k].(string)
				if !ok {
					return fmt.Errorf("%s at %s: %w: message is not a string", KeywordValidations, pointerText(ep), ErrRule)
				}
				r.Message = s
			default:
				return fmt.Errorf("%s at %s: %w: an entry holds only rule and message, not %q", KeywordValidations, pointerText(ep), ErrRule, clip(k))
			}
		}
		if r.Rule == "" {
			return fmt.Errorf("%s at %s: %w: the entry has no rule", KeywordValidations, pointerText(ep), ErrRule)
		}
		l.Rules = append(l.Rules, r)
	}
	return nil
}

// refuseBelow refuses every x-ruralz-* keyword in the subschemas of node,
// whose pointer is ptr, for the reason why.
func refuseBelow(node map[string]any, ptr, why string) error {
	for _, k := range sortedKeys(node) {
		if err := refuseSchemas(k, node[k], ptr+"/"+escapeToken(k), why); err != nil {
			return err
		}
	}
	return nil
}

// refuseSchemas refuses every x-ruralz-* keyword in the subschemas that the
// keyword k holds as v, at pointer ptr. Only the keywords whose values are
// schemas are searched: the values of const, enum, default and examples
// are data, whatever members they hold.
func refuseSchemas(k string, v any, ptr, why string) error {
	switch k {
	case "items", "additionalItems", "additionalProperties", "not", "if", "then", "else", "contains",
		"propertyNames", "unevaluatedItems", "unevaluatedProperties", "contentSchema":
		if list, ok := v.([]any); ok && k == "items" {
			return refuseList(list, ptr, why)
		}
		return refuseSchema(v, ptr, why)
	case "allOf", "anyOf", "oneOf", "prefixItems":
		list, _ := v.([]any)
		return refuseList(list, ptr, why)
	case "properties", "patternProperties", "$defs", "definitions", "dependentSchemas", "dependencies":
		m, _ := v.(map[string]any)
		for _, n := range sortedKeys(m) {
			if err := refuseSchema(m[n], ptr+"/"+escapeToken(n), why); err != nil {
				return err
			}
		}
	}
	return nil
}

// refuseList refuses every x-ruralz-* keyword in the schemas of list.
func refuseList(list []any, ptr, why string) error {
	for i, e := range list {
		if err := refuseSchema(e, ptr+"/"+strconv.Itoa(i), why); err != nil {
			return err
		}
	}
	return nil
}

// refuseSchema refuses an x-ruralz-* keyword in the schema v, at pointer
// ptr, or in any of its subschemas.
func refuseSchema(v any, ptr, why string) error {
	m, ok := v.(map[string]any)
	if !ok {
		return nil
	}
	for _, k := range sortedKeys(m) {
		if strings.HasPrefix(k, keywordPrefix) {
			return fmt.Errorf("%s at %s: %w: %s", clip(k), pointerText(ptr), ErrPlacement, why)
		}
	}
	return refuseBelow(m, ptr, why)
}

// sortedKeys returns the member names of m in byte order.
func sortedKeys(m map[string]any) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

// escapeToken escapes a member name as an RFC 6901 reference token.
func escapeToken(s string) string {
	return strings.ReplaceAll(strings.ReplaceAll(s, "~", "~0"), "/", "~1")
}

// pointerText writes a configSchema pointer for messages.
func pointerText(ptr string) string {
	if ptr == "" {
		return "the configSchema root"
	}
	return "configSchema" + clip(ptr)
}

// Waive returns a copy of schema in which the schema of each field of
// fields is true, so JSON Schema validation accepts whatever value the
// field holds: offline a field holds its {secretRef: ...}, and on a Node
// a key field holds the handle rz_configure receives
// (docs/architecture/05-wasm-plugin-system.md "Host Function rules").
// The fields are those Read returned for schema.
func Waive(schema map[string]any, fields []Field) map[string]any {
	out, _ := deepCopy(schema).(map[string]any)
	for _, f := range fields {
		if out != nil {
			waiveAt(out, f.Path)
		}
	}
	return out
}

// waiveAt sets the schema of the config path p under node to true.
func waiveAt(node map[string]any, p []string) {
	if len(p) == 0 {
		return
	}
	var holder map[string]any
	var name string
	switch p[0] {
	case "[]":
		holder, name = node, "items"
	case "{}":
		holder, name = node, "additionalProperties"
	default:
		props, ok := node["properties"].(map[string]any)
		if !ok {
			return
		}
		holder, name = props, p[0]
	}
	if len(p) == 1 {
		holder[name] = true
		return
	}
	if sub, ok := holder[name].(map[string]any); ok {
		waiveAt(sub, p[1:])
	}
}

// deepCopy copies a decoded JSON tree.
func deepCopy(v any) any {
	switch x := v.(type) {
	case map[string]any:
		if x == nil {
			return x
		}
		out := make(map[string]any, len(x))
		for k, e := range x {
			out[k] = deepCopy(e)
		}
		return out
	case []any:
		if x == nil {
			return x
		}
		out := make([]any, len(x))
		for i, e := range x {
			out[i] = deepCopy(e)
		}
		return out
	default:
		return v
	}
}

// Mask returns a copy of cfg in which the value of each field of fields is
// expr.Unknown: what an x-ruralz-validations rule cannot see, so a rule
// that depends on it waits for whoever sees the value.
func Mask(cfg map[string]any, fields []Field) map[string]any {
	out, _ := deepCopy(cfg).(map[string]any)
	for _, f := range fields {
		var ats [][]string
		visit(out, f.Path, nil, func(_ any, at []string) { ats = append(ats, slices.Clone(at)) })
		for _, at := range ats {
			if len(at) > 0 {
				setValue(out, at, expr.Unknown{})
			}
		}
	}
	return out
}

// setValue replaces the value at the instance path at of doc.
func setValue(doc any, at []string, v any) {
	switch d := doc.(type) {
	case map[string]any:
		if len(at) == 1 {
			d[at[0]] = v
			return
		}
		setValue(d[at[0]], at[1:], v)
	case []any:
		i, err := strconv.Atoi(at[0])
		if err != nil || i < 0 || i >= len(d) {
			return
		}
		if len(at) == 1 {
			d[i] = v
			return
		}
		setValue(d[i], at[1:], v)
	}
}

// Violation is a rule a config value fails.
type Violation struct {
	// Rule is the rule.
	Rule Rule
	// At is the instance path of the value it fails.
	At []string
	// Err is the runtime failure; nil when the rule yields false.
	Err error
}

// Decide runs the rules of l over cfg, each compiled[i] the program of
// l.Rules[i], on every value at its path, and returns the failures in rule
// and instance order. A rule that waits on an expr.Unknown is no failure.
func (l *Layout) Decide(compiled []expr.Rule, cfg any) []Violation {
	var out []Violation
	for i, r := range l.Rules {
		if i >= len(compiled) || compiled[i] == nil {
			continue
		}
		visit(cfg, r.Path, nil, func(v any, at []string) {
			if o, err := compiled[i].Decide(v); o == expr.RuleFails {
				out = append(out, Violation{Rule: r, At: slices.Clone(at), Err: err})
			}
		})
	}
	return out
}
