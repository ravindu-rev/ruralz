// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"errors"
	"fmt"
	"math"
	"slices"
	"strings"
)

// The Kubernetes API server refuses a CustomResourceDefinition whose
// validation rules it estimates above a budget, so the generator bounds
// each rule first (docs/adr/0016-kubernetes-helm-and-crds.md). The bound
// follows the API server's estimate and rounds up: a string takes a tenth
// of its longest length to read, a loop runs once per element its list can
// hold, and a list or map without a maximum holds what fits in a request.
const (
	// celRequestBytes is the largest request the estimates assume.
	celRequestBytes = 3 << 20
	// celRuleBudget is the largest estimate of one rule over every value
	// it runs on, and celCRDBudget the largest sum over the rules of one
	// version of a CustomResourceDefinition.
	celRuleBudget = 10_000_000
	celCRDBudget  = 100_000_000

	// celListCost is what building a list costs, beside its elements.
	celListCost = 10
	// celTestCost and celCollectCost bound what one round of a loop costs
	// beside its body, for the macros that yield a bool and for filter and
	// map, which build a list.
	celTestCost    = 5
	celCollectCost = 14
)

// controlOnlyError reports a rule the API server cannot run, or one whose
// cost there the generator cannot bound. Its text is the reason the list
// of control-only checks gives.
type controlOnlyError string

func (e controlOnlyError) Error() string { return string(e) }

// celVal is what the bound knows of an expression.
type celVal struct {
	// cost is what evaluating the expression once costs at most.
	cost uint64
	// size is the most elements of a list or map, or bytes of a string,
	// the value holds, and 1 for any other scalar.
	size uint64
	// node is the lowered schema of the value, nil when an operator, a
	// literal or a macro made it.
	node map[string]any
	// elem is the element of a list an expression built, nil otherwise.
	elem *celVal
}

// celOf is the value a schema node describes, reached at cost.
func celOf(node map[string]any, cost uint64) celVal {
	return celVal{cost: cost, size: celSize(node), node: node}
}

// celScalar is a bool or a number computed at cost.
func celScalar(cost uint64) celVal { return celVal{cost: cost, size: 1} }

// element is what one round of a loop over v, or an index into it, yields.
// key selects the keys of a map, which a macro iterates, over its values.
func (v celVal) element(key bool) (celVal, error) {
	if v.elem != nil {
		return celVal{cost: 1, size: v.elem.size, node: v.elem.node, elem: v.elem.elem}, nil
	}
	if items, ok := v.node["items"].(map[string]any); ok {
		return celOf(items, 1), nil
	}
	if values, ok := v.node["additionalProperties"].(map[string]any); ok {
		if key {
			return celVal{cost: 1, size: celRequestBytes}, nil
		}
		return celOf(values, 1), nil
	}
	return celVal{}, errors.New("reads an element of a value that is no list or map")
}

// addCost and mulCost saturate, so an estimate past any budget stays there.
func addCost(terms ...uint64) uint64 {
	var sum uint64
	for _, t := range terms {
		if sum > math.MaxUint64-t {
			return math.MaxUint64
		}
		sum += t
	}
	return sum
}

func mulCost(a, b uint64) uint64 {
	if a != 0 && b > math.MaxUint64/a {
		return math.MaxUint64
	}
	return a * b
}

// celRead is what reading size bytes of a string costs.
func celRead(size uint64) uint64 { return max(1, size/10+min(1, size%10)) }

// celTyped reports whether the API server's CEL has a type for node: a
// value of any type is no field of its parent there.
func celTyped(node map[string]any) bool {
	return node["type"] != nil || node["x-kubernetes-int-or-string"] == true
}

// celMin is the fewest bytes a value of node takes in a request.
func celMin(node map[string]any) uint64 {
	switch node["type"] {
	case "object":
		size := uint64(2)
		props, _ := node["properties"].(map[string]any)
		for _, name := range stringList(node["required"]) {
			if child, ok := props[name].(map[string]any); ok && celTyped(child) {
				size += uint64(len(name)) + 4 + celMin(child)
			}
		}
		return size
	case "array", "string":
		return 2
	case "boolean":
		return 4
	default:
		return 1
	}
}

// celSize is the most elements or bytes a value of node holds.
func celSize(node map[string]any) uint64 {
	limit := func(keyword string, unit, unbounded uint64) uint64 {
		if n, ok := number(node[keyword]); ok {
			return mulCost(n, unit)
		}
		return unbounded
	}
	switch {
	case node["type"] == "string" && node["enum"] != nil:
		longest := uint64(1)
		for _, v := range stringList(node["enum"]) {
			longest = max(longest, uint64(len(v)))
		}
		return longest
	case node["type"] == "string", node["x-kubernetes-int-or-string"] == true:
		// maxLength counts characters of up to four bytes.
		return limit("maxLength", 4, celRequestBytes)
	case node["type"] == "array":
		items, _ := node["items"].(map[string]any)
		return limit("maxItems", 1, celRequestBytes/(celMin(items)+1))
	case node["type"] == "object":
		if values, ok := node["additionalProperties"].(map[string]any); ok {
			return limit("maxProperties", 1, celRequestBytes/(celMin(values)+6))
		}
		return math.MaxUint64
	default:
		return 1
	}
}

// lowerRule returns rule, a CEL rule over a value of the lowered schema
// self, as the API server reads it, and the most one evaluation costs in
// its estimate. The text changes only where a field has a name Kubernetes
// escapes (celName). It fails with a controlOnlyError when the API server
// cannot run the rule, because it reads a variable other than self or a
// value the schema does not type, or calls what the bound does not know,
// and with any other error when the rule is not valid CEL over self.
func lowerRule(rule string, self map[string]any) (lowered string, cost uint64, err error) {
	toks, err := celTokens(rule)
	if err != nil {
		return "", 0, err
	}
	p := &celParser{toks: toks, vars: []celVar{{name: "self", val: celOf(self, 1)}}}
	v := p.expr()
	if p.err == nil && p.toks[p.at].kind != celEnd {
		p.unexpected()
	}
	if p.err != nil {
		return "", 0, p.err
	}
	var b strings.Builder
	from := 0
	for _, r := range p.renames {
		b.WriteString(rule[from:r.pos])
		b.WriteString(r.text)
		from = r.pos + r.size
	}
	b.WriteString(rule[from:])
	return b.String(), v.cost, nil
}

// celVar is a variable in scope: self, or the one a macro binds.
type celVar struct {
	name string
	val  celVal
}

// celRename replaces the size bytes of a field's name at pos by text.
type celRename struct {
	pos, size int
	text      string
}

// celParser walks a rule once, bounding each expression as it reads it.
// The first error sticks and ends the token stream.
type celParser struct {
	toks []celToken
	at   int
	vars []celVar
	// renames are the escaped field names in rule order.
	renames []celRename
	err     error
}

func (p *celParser) fail(err error) celVal {
	if p.err == nil {
		p.err = err
	}
	p.at = len(p.toks) - 1
	return celVal{}
}

func (p *celParser) unexpected() celVal {
	if t := p.toks[p.at]; t.kind != celEnd {
		return p.fail(fmt.Errorf("unexpected %q in a rule", t.text))
	}
	return p.fail(errors.New("a rule ends early"))
}

// take consumes the next token when it is one of the operators ops.
func (p *celParser) take(ops ...string) bool {
	if t := p.toks[p.at]; t.kind != celOp || !slices.Contains(ops, t.text) {
		return false
	}
	p.at++
	return true
}

func (p *celParser) want(op string) {
	if !p.take(op) {
		p.unexpected()
	}
}

// ident consumes an identifier.
func (p *celParser) ident() string {
	t := p.toks[p.at]
	if t.kind != celIdent {
		p.unexpected()
		return ""
	}
	p.at++
	return t.text
}

// expr reads a condition, "a ? b : c", or what binds tighter.
func (p *celParser) expr() celVal {
	c := p.or()
	if !p.take("?") {
		return c
	}
	a := p.or()
	p.want(":")
	b := p.expr()
	return celVal{cost: addCost(c.cost, max(a.cost, b.cost)), size: max(a.size, b.size), node: a.node, elem: a.elem}
}

func (p *celParser) or() celVal { return p.logic("||", p.and) }

func (p *celParser) and() celVal { return p.logic("&&", p.relation) }

// logic reads operands joined by || or &&, whose estimate counts both
// sides.
func (p *celParser) logic(op string, operand func() celVal) celVal {
	v := operand()
	for p.take(op) {
		v = celScalar(addCost(v.cost, operand().cost))
	}
	return v
}

func (p *celParser) relation() celVal {
	a := p.sum()
	for {
		switch {
		case p.take("in"):
			b := p.sum()
			tries := b.size
			if b.node["additionalProperties"] != nil {
				tries = 1 // a key of a map is looked up, not searched for
			}
			a = celScalar(addCost(a.cost, b.cost, tries))
		case p.take("==", "!=", "<=", ">=", "<", ">"):
			b := p.sum()
			for _, v := range []celVal{a, b} {
				if t := v.node["type"]; t == "object" || t == "array" || v.elem != nil {
					return p.fail(controlOnlyError("compares whole lists or objects, whose cost the generator does not bound"))
				}
			}
			a = celScalar(addCost(a.cost, b.cost, celRead(min(a.size, b.size))))
		default:
			return a
		}
	}
}

func (p *celParser) sum() celVal {
	a := p.product()
	for {
		switch {
		case p.take("+"):
			b := p.product()
			joined := celVal{size: addCost(a.size, b.size)}
			x, errX := a.element(false)
			y, errY := b.element(false)
			if errX == nil && errY == nil {
				// Two lists join in one step.
				joined.cost = addCost(a.cost, b.cost, 1)
				joined.elem = &celVal{size: max(x.size, y.size), node: x.node, elem: x.elem}
			} else {
				// Two strings are copied, and the sum of two numbers stays
				// within the same bound.
				joined.cost = addCost(a.cost, b.cost, celRead(joined.size))
			}
			a = joined
		case p.take("-"):
			a = celScalar(addCost(a.cost, p.product().cost, 1))
		default:
			return a
		}
	}
}

func (p *celParser) product() celVal {
	a := p.unary()
	for p.take("*", "/", "%") {
		a = celScalar(addCost(a.cost, p.unary().cost, 1))
	}
	return a
}

func (p *celParser) unary() celVal {
	if p.take("!", "-") {
		return celScalar(addCost(p.unary().cost, 1))
	}
	return p.member()
}

// member reads a value and the selections, indexes and method calls that
// follow it.
func (p *celParser) member() celVal {
	v := p.primary()
	for {
		switch {
		case p.take("."):
			name := p.toks[p.at]
			p.ident()
			if p.take("(") {
				v = p.method(v, name.text)
			} else {
				v = p.field(v, name)
			}
		case p.take("["):
			i := p.expr()
			p.want("]")
			e, err := v.element(false)
			if err != nil {
				return p.fail(err)
			}
			e.cost = addCost(v.cost, i.cost, 1)
			v = e
		default:
			return v
		}
	}
}

// field reads the field t names of v, or the value under that key of a map.
func (p *celParser) field(v celVal, t celToken) celVal {
	if p.err != nil {
		return v
	}
	if props, ok := v.node["properties"].(map[string]any); ok {
		for _, prop := range sortedKeys(props) {
			name, ok := celName(prop)
			if !ok || t.text != name && t.text != prop {
				continue
			}
			child, _ := props[prop].(map[string]any)
			if !celTyped(child) {
				return p.fail(controlOnlyError("reads " + prop + ", a value of any type, which the API server's CEL does not type"))
			}
			if t.text != name {
				p.renames = append(p.renames, celRename{pos: t.pos, size: len(t.text), text: name})
			}
			return celOf(child, addCost(v.cost, 1))
		}
	}
	if values, ok := v.node["additionalProperties"].(map[string]any); ok {
		return celOf(values, addCost(v.cost, 1))
	}
	if v.node["x-kubernetes-preserve-unknown-fields"] == true {
		return p.fail(controlOnlyError("reads " + t.text + " inside a value the CRD stores without a schema"))
	}
	return p.fail(fmt.Errorf("a rule reads the field %s, which its schema does not have", t.text))
}

func (p *celParser) primary() celVal {
	t := p.toks[p.at]
	switch {
	case t.kind == celNumber:
		p.at++
		return celVal{size: 1}
	case t.kind == celString:
		p.at++
		return celVal{size: max(1, uint64(len(t.text)))}
	case p.take("("):
		v := p.expr()
		p.want(")")
		return v
	case p.take("["):
		return p.list()
	case p.take("{"):
		return p.fail(controlOnlyError("builds a map, whose cost the generator does not bound"))
	case t.kind == celIdent:
		p.at++
		return p.name(t.text)
	default:
		return p.unexpected()
	}
}

// list reads the elements of a list literal after its "[".
func (p *celParser) list() celVal {
	out := celVal{cost: celListCost, elem: &celVal{size: 1}}
	for p.err == nil && !p.take("]") {
		e := p.expr()
		if out.size == 0 {
			out.elem = &celVal{size: e.size, node: e.node, elem: e.elem}
		}
		out.elem.size = max(out.elem.size, e.size)
		out.cost = addCost(out.cost, e.cost)
		out.size++
		if !p.take(",") {
			p.want("]")
			break
		}
	}
	return out
}

// name reads what an identifier starts: a constant, has or size, or a
// variable.
func (p *celParser) name(name string) celVal {
	if p.take("(") {
		if name != "has" && name != "size" {
			return p.fail(controlOnlyError("calls " + name + "(), whose cost the generator does not bound"))
		}
		v := p.expr()
		p.want(")")
		return celScalar(addCost(v.cost, 1))
	}
	switch name {
	case "true", "false", "null":
		return celVal{size: 1}
	}
	for _, v := range slices.Backward(p.vars) {
		if v.name == name {
			return v.val
		}
	}
	return p.fail(controlOnlyError("reads the variable " + name + ", which only Ruralz has"))
}

// method reads the arguments of a call of name on v after its "(".
func (p *celParser) method(v celVal, name string) celVal {
	switch name {
	case "size":
		p.want(")")
		return celScalar(addCost(v.cost, 1))
	case "startsWith", "endsWith", "contains", "matches":
		a := p.expr()
		p.want(")")
		cost := celRead(a.size)
		switch name {
		case "contains":
			cost = mulCost(celRead(v.size), cost)
		case "matches":
			// A regular expression costs a quarter of its length for each
			// tenth of the text.
			cost = mulCost(celRead(addCost(v.size, 1)), max(1, a.size/4+min(1, a.size%4)))
		}
		return celScalar(addCost(v.cost, a.cost, cost))
	case "all", "exists", "exists_one", "filter", "map":
		return p.loop(v, name)
	default:
		return p.fail(controlOnlyError("calls " + name + "(), whose cost the generator does not bound"))
	}
}

// loop reads the arguments of a macro over v after its "(".
func (p *celParser) loop(v celVal, name string) celVal {
	x := p.ident()
	p.want(",")
	if p.err != nil {
		return celVal{}
	}
	e, err := v.element(true)
	if err != nil {
		return p.fail(err)
	}
	p.vars = append(p.vars, celVar{name: x, val: e})
	body := p.expr()
	cost := body.cost
	if name == "map" && p.take(",") {
		// map with a condition: the first body filters, the second maps.
		body = p.expr()
		cost = addCost(cost, body.cost)
	}
	p.vars = p.vars[:len(p.vars)-1]
	p.want(")")
	switch name {
	case "filter":
		return celVal{cost: addCost(v.cost, celListCost+1, mulCost(v.size, addCost(cost, celCollectCost))), size: v.size, node: v.node, elem: v.elem}
	case "map":
		return celVal{
			cost: addCost(v.cost, celListCost+1, mulCost(v.size, addCost(cost, celCollectCost))), size: v.size,
			elem: &celVal{size: body.size, node: body.node, elem: body.elem},
		}
	default:
		return celScalar(addCost(v.cost, 2, mulCost(v.size, addCost(cost, celTestCost))))
	}
}

// celKind is the kind of a token.
type celKind int

const (
	celIdent celKind = iota
	celNumber
	celString
	celOp
	celEnd
)

// celToken is one token of a rule. The text of a string is its source
// between the quotes, which is never shorter than its value, and pos the
// byte the token starts at.
type celToken struct {
	kind celKind
	text string
	pos  int
}

// celTokens splits a rule into tokens, the last of kind celEnd.
func celTokens(src string) ([]celToken, error) {
	var out []celToken
	for i := 0; i < len(src); {
		c := src[i]
		rest := src[i:]
		switch {
		case strings.IndexByte(" \t\r\n\f", c) >= 0:
			i++
		case strings.HasPrefix(rest, "//"):
			end := strings.IndexByte(rest, '\n')
			if end < 0 {
				end = len(rest)
			}
			i += end
		case celLetter(c):
			n := 1
			for n < len(rest) && (celLetter(rest[n]) || celDigit(rest[n])) {
				n++
			}
			word := rest[:n]
			if n < len(rest) && (rest[n] == '"' || rest[n] == '\'') && strings.Trim(strings.ToLower(word), "rb") == "" {
				text, size, err := celQuoted(rest[n:], strings.ContainsAny(word, "rR"))
				if err != nil {
					return nil, err
				}
				out = append(out, celToken{celString, text, i})
				i += n + size
				continue
			}
			kind := celIdent
			if word == "in" {
				kind = celOp
			}
			out = append(out, celToken{kind, word, i})
			i += n
		case celDigit(c), c == '.' && len(rest) > 1 && celDigit(rest[1]):
			n := 1
			for n < len(rest) && (celLetter(rest[n]) || celDigit(rest[n]) || rest[n] == '.' ||
				(rest[n] == '+' || rest[n] == '-') && (rest[n-1] == 'e' || rest[n-1] == 'E') && !strings.HasPrefix(rest, "0x")) {
				n++
			}
			out = append(out, celToken{celNumber, rest[:n], i})
			i += n
		case c == '"', c == '\'':
			text, size, err := celQuoted(rest, false)
			if err != nil {
				return nil, err
			}
			out = append(out, celToken{celString, text, i})
			i += size
		default:
			op := rest[:1]
			if len(rest) > 1 && slices.Contains([]string{"&&", "||", "==", "!=", "<=", ">="}, rest[:2]) {
				op = rest[:2]
			} else if !strings.ContainsAny(op, "+-*/%!<>?:.,()[]{}") {
				return nil, fmt.Errorf("unexpected %q in a rule", op)
			}
			out = append(out, celToken{celOp, op, i})
			i += len(op)
		}
	}
	return append(out, celToken{kind: celEnd}), nil
}

// celQuoted reads the string literal src starts with and returns its
// source between the quotes and the bytes it takes with them.
func celQuoted(src string, raw bool) (text string, size int, err error) {
	quote := src[:1]
	if triple := strings.Repeat(quote, 3); strings.HasPrefix(src, triple) {
		quote = triple
	}
	for i := len(quote); i < len(src); i++ {
		switch {
		case strings.HasPrefix(src[i:], quote):
			return src[len(quote):i], i + len(quote), nil
		case src[i] == '\\' && !raw:
			i++
		}
	}
	return "", 0, errors.New("a string in a rule has no end")
}

func celLetter(c byte) bool { return c == '_' || c|0x20 >= 'a' && c|0x20 <= 'z' }

func celDigit(c byte) bool { return c >= '0' && c <= '9' }

// celName returns the name of the property prop in a Kubernetes validation
// rule: "__", ".", "-" and "/" are escaped, and so is a name that is a
// reserved word of CEL. ok is false for a property no rule can name.
func celName(prop string) (name string, ok bool) {
	switch prop {
	case "true", "false", "null", "in", "as", "break", "const", "continue", "else", "for", "function", "if",
		"import", "let", "loop", "package", "namespace", "return":
		return "__" + prop + "__", true
	}
	name = strings.NewReplacer("__", "__underscores__", ".", "__dot__", "-", "__dash__", "/", "__slash__").Replace(prop)
	for i := range len(name) {
		if !celLetter(name[i]) && (i == 0 || !celDigit(name[i])) {
			return "", false
		}
	}
	return name, name != ""
}
