// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package opa

import (
	"strings"

	"github.com/open-policy-agent/opa/v1/ast"
)

// The work of the built-ins for GraphQL. The rules of GraphQL compare the fields of a query
// that have one name with each other, and follow a fragment from each operation and each
// fragment that leads to it. So the time for a query does not tell from its length, and a
// Node reads the query and the schema before OPA does, as far as it has to for counting
// what OPA will do with them.

// graphqls returns the costs of the built-ins for GraphQL.
func graphqls() map[string]cost {
	verify := func(trees bool) cost {
		return func(b *budget, ops []*ast.Term) {
			query, schema := newGQLReader(b, ops[0].Value, "query", trees), newGQLReader(b, ops[1].Value, "schema", trees)
			parts, types := query.query(), schema.schema()
			if !query.broken && !schema.broken {
				types.check(b)
				(&gqlCheck{b: b, schema: types}).query(parts)
			}
		}
	}
	return map[string]cost{
		"graphql.is_valid":         verify(false),
		"graphql.parse":            verify(true),
		"graphql.parse_and_verify": verify(true),
		"graphql.parse_query":      func(b *budget, ops []*ast.Term) { newGQLReader(b, ast.String(text(ops[0])), "query", true).query() },
		"graphql.parse_schema":     func(b *budget, ops []*ast.Term) { newGQLReader(b, ast.String(text(ops[0])), "schema", true).schema() },
		"graphql.schema_is_valid":  func(b *budget, ops []*ast.Term) { newGQLReader(b, ops[0].Value, "schema", false).schema().check(b) },
	}
}

// The steps for GraphQL.
const (
	// gqlWordSteps is what a name or a value of a text takes to read, and gqlTreeSteps what
	// OPA takes beside that to make a value of it.
	gqlWordSteps, gqlTreeSteps = 20, 500
	// gqlSchemaSteps is what each check against a schema takes: OPA reads the definitions
	// that GraphQL itself has.
	gqlSchemaSteps = 15_000
	// gqlFieldSteps is what the rules take for a field or a fragment, and gqlWrongSteps what
	// they take for a wrong one, whose message OPA writes.
	gqlFieldSteps, gqlWrongSteps = 50, 200
	// gqlSameSteps is what it takes to compare a field with itself, and gqlPairSteps with
	// another one, which may end with a message.
	gqlSameSteps, gqlPairSteps = 20, 100
	// gqlOptionSteps is what a name takes that OPA looks at for the one that a wrong name
	// may have been meant for.
	gqlOptionSteps = 15
	// gqlDepth is the most levels that a Node follows, more than OPA takes.
	gqlDepth = 10_000
)

// gqlReader yields the tokens of a query or of a schema: a name, a number, a text with its
// first quote, or a sign.
type gqlReader struct {
	b *budget
	// text is what is left of a text, and tokens of a syntax tree (gqlTree).
	text   string
	tokens []string
	// length is the length of the text, and trees says that OPA makes values of it.
	length int
	trees  bool
	// broken is set where a bracket has no end, or something else stands in the place of a
	// field. OPA stops there.
	broken bool
}

// newGQLReader returns the reader of v, a query or a schema that is a text or a syntax tree.
func newGQLReader(b *budget, v ast.Value, kind string, trees bool) *gqlReader {
	r := &gqlReader{b: b, trees: trees}
	switch v := v.(type) {
	case ast.String:
		r.text, r.length = string(v), len(v)
	case ast.Object:
		t := gqlTree{b: b, kinds: gqlKinds()}
		t.object(v, kind, 1)
		r.tokens = t.tokens
	}
	return r
}

// next returns the next token, or "" at the end and where no steps are left.
func (r *gqlReader) next() string {
	if len(r.tokens) > 0 {
		token := r.tokens[0]
		r.tokens = r.tokens[1:]
		return r.count(token, 0)
	}
	for r.text != "" {
		c, n := r.text[0], 1
		switch {
		case c == '#':
			n = gqlEnd(r.text, func(c byte) bool { return c >= ' ' || c == '\t' })
			// The value of a comment has the whole text in it.
			steps := 10 + n/readBytes
			if r.trees {
				steps += 2*gqlTreeSteps + r.length/3
			}
			r.text = r.text[n:]
			if !r.b.spend(steps) {
				return ""
			}
			continue
		case strings.HasPrefix(r.text, `"""`):
			n = gqlBlock(r.text)
		case c == '"':
			for n < len(r.text) && r.text[n] != '"' && r.text[n] != '\n' && r.text[n] != '\r' {
				if r.text[n] == '\\' {
					n++
				}
				n++
			}
			n = min(n+1, len(r.text))
		case gqlDigit(c) || c == '-':
			n = gqlNumber(r.text)
		case gqlLetter(c):
			n = gqlEnd(r.text, func(c byte) bool { return gqlLetter(c) || gqlDigit(c) })
		case strings.HasPrefix(r.text, "..."):
			n = 3
		case strings.IndexByte("!$&():=@[]{}|", c) < 0: // Space, a comma, or what is no GraphQL.
			r.text = r.text[1:]
			continue
		}
		token := r.text[:n]
		r.text = r.text[n:]
		return r.count(token, 1)
	}
	return ""
}

// count takes the steps for a token, and returns it, or "" where they are not left.
func (r *gqlReader) count(token string, bytes int) string {
	steps := 3
	if strings.IndexByte("!$&():=@]}|.", token[0]) < 0 {
		steps = gqlWordSteps + 2*bytes*len(token)
		if r.trees {
			steps += gqlTreeSteps
		}
	}
	if !r.b.spend(steps) {
		return ""
	}
	return token
}

// gqlEnd returns the length of the characters that s begins with of which in is true, its
// first one aside.
func gqlEnd(s string, in func(byte) bool) int {
	n := 1
	for n < len(s) && in(s[n]) {
		n++
	}
	return n
}

// gqlDigit reports whether c is a digit.
func gqlDigit(c byte) bool { return c >= '0' && c <= '9' }

// gqlLetter reports whether c is a letter, or the underscore, which names begin with too.
func gqlLetter(c byte) bool { return c|' ' >= 'a' && c|' ' <= 'z' || c == '_' }

// gqlName reports whether a token is a name.
func gqlName(token string) bool { return token != "" && (gqlLetter(token[0]) || token[0] == '\'') }

// gqlNumber returns the length of the number that s begins with.
func gqlNumber(s string) int {
	n := gqlEnd(s, gqlDigit)
	if n < len(s) && s[n] == '.' {
		n += gqlEnd(s[n:], gqlDigit)
	}
	if n < len(s) && s[n]|' ' == 'e' {
		n++
		if n < len(s) && (s[n] == '+' || s[n] == '-') {
			n++
		}
		for n < len(s) && gqlDigit(s[n]) {
			n++
		}
	}
	return n
}

// gqlBlock returns the length of the block of text between three quotes that s begins with.
func gqlBlock(s string) int {
	n := 3
	for n < len(s) && !strings.HasPrefix(s[n:], `"""`) {
		if strings.HasPrefix(s[n:], `\"""`) {
			n += 3
		}
		n++
	}
	for n < len(s) && s[n] == '"' {
		n++
	}
	return min(n, len(s))
}

// gqlType is a definition of a schema, with its extensions.
type gqlType struct {
	// kind is the word that begins it.
	kind string
	// fields holds the type of each field, and "" for each value of an enum. size is how
	// many these are, bytes how long their names are, and args how many arguments they have.
	fields            map[string]string
	size, bytes, args int
	// links are the interfaces of a type, the members of a union and the places of a
	// directive.
	links []string
	// objects is how many types an interface or a union stands for, and suggest the steps
	// to look for one name in all of them.
	objects, suggest int
}

// gqlSchema is a schema.
type gqlSchema struct {
	types map[string]*gqlType
	// uses is how many directives and arguments of directives are in it, most the largest
	// number of names among which OPA looks for that of an argument or of a value, and bytes
	// the length of these names. args is the largest number of arguments of one field or
	// directive, objects of types that one stands for, and nested the depth of the lists.
	uses, most, bytes, args, objects, nested int
	// names is the length of the names of all types.
	names int
}

// directiveKey is what the name of a directive has before it among the types of a schema.
const directiveKey = "@"

// schema reads a schema.
func (r *gqlReader) schema() *gqlSchema {
	s := &gqlSchema{types: map[string]*gqlType{}}
	for token := r.next(); token != ""; {
		if token[0] == '"' || token == "extend" {
			token = r.next()
			continue
		}
		kind, name := token, "" // The definition called schema has no name.
		switch kind {
		case "schema":
		case "directive":
			r.next()
			name = directiveKey + r.next()
		default:
			name = r.next()
		}
		t := s.types[name]
		if t == nil {
			t = &gqlType{kind: kind, fields: map[string]string{}}
			s.types[name] = t
			s.names += len(name)
		}
		token = r.definition(s, t)
	}
	return s
}

// definition reads a definition after its name, and returns the token after it.
func (r *gqlReader) definition(s *gqlSchema, t *gqlType) string {
	directive := false
	for {
		token := r.next()
		switch token {
		case "implements", "=", "on", "&", "|":
			if token = r.next(); token == "&" || token == "|" {
				token = r.next()
			}
			t.links = append(t.links, token)
		case "@":
			r.next()
			directive = true
			s.uses++
		case "(":
			if directive {
				s.uses += r.values().nodes
			} else {
				r.arguments(s, t)
			}
		case "{":
			r.members(s, t)
			if t.kind == "enum" || t.kind == "input" {
				s.most, s.bytes = max(s.most, t.size), max(s.bytes, t.bytes)
			}
		case "repeatable":
		default:
			return token
		}
	}
}

// members reads the fields of a type, the values of an enum or the arguments of a field, up
// to the bracket after them.
func (r *gqlReader) members(s *gqlSchema, t *gqlType) {
	name, directive := "", false
	for {
		token := r.next()
		switch token {
		case "":
			r.broken = true
			return
		case "}", ")":
			return
		case "!", "]":
		case ":":
			nested := 0
			for token = r.next(); token == "["; token = r.next() {
				nested++
			}
			t.fields[name] = token
			s.nested = max(s.nested, nested)
		case "=":
			if token = r.next(); token == "[" || token == "{" {
				s.uses += r.values().nodes
			}
		case "@":
			r.next()
			directive = true
			s.uses++
		case "(":
			if directive {
				s.uses += r.values().nodes
			} else {
				r.arguments(s, t)
			}
		default:
			if token[0] == '"' {
				continue // A description.
			}
			name, directive = token, false
			t.fields[name] = ""
			t.size++
			t.bytes += len(name)
		}
	}
}

// arguments reads the arguments of a field or a directive, which OPA compares with each
// other.
func (r *gqlReader) arguments(s *gqlSchema, t *gqlType) {
	args := &gqlType{fields: map[string]string{}}
	r.members(s, args)
	t.args += args.size
	s.args = max(s.args, args.size)
	s.most, s.bytes = max(s.most, args.size), max(s.bytes, args.bytes)
	r.b.spend(args.pairs())
}

// pairs returns the steps to compare the names of t with each other.
func (t *gqlType) pairs() int { return times(t.size, t.size+t.bytes/copyBytes) / 4 }

// possible returns how many types t stands for.
func (t *gqlType) possible() int {
	switch {
	case t == nil:
		return 0
	case t.kind == "interface":
		return t.objects
	case t.kind == "union":
		return len(t.links)
	default:
		return 1
	}
}

// check counts the checks of a schema.
func (s *gqlSchema) check(b *budget) {
	b.spend(gqlSchemaSteps + times(s.uses, 5+s.args))
	for _, t := range s.types {
		for _, link := range t.links {
			if of := s.types[link]; of != nil {
				of.objects++
				s.objects = max(s.objects, of.objects)
			}
		}
	}
	for _, t := range s.types {
		n := len(t.links)
		s.objects = max(s.objects, t.possible())
		if !b.spend(20 + t.pairs() + times(n, n)/4) {
			return
		}
		look := t.size/2 + gqlOptionSteps // The steps to look for a name in t and in its interfaces.
		for _, link := range t.links {
			of := s.types[link]
			if of == nil {
				continue
			}
			look += of.size/2 + gqlOptionSteps
			steps := 5
			if of.kind == "interface" {
				steps += times(of.size, t.size+s.objects+s.nested)/2 + times(of.args, s.args)/2 + times(len(of.links), n)/4
			}
			if !b.spend(steps) {
				return
			}
			if t.kind == "union" {
				t.suggest += of.size/2 + times(len(of.links), gqlOptionSteps) + gqlOptionSteps
			}
		}
		for _, link := range t.links {
			if of := s.types[link]; of != nil && of.kind == "interface" {
				of.suggest += look
			}
		}
	}
}

// gqlField is a field of a query, or a fragment in the place of one.
type gqlField struct {
	// key is the name that a field has in an answer, and name its own. A fragment has none.
	key, name string
	// spread is the name of a fragment that stands elsewhere, and on the type of another one.
	spread, on string
	gqlValues
	set *gqlSet
	// parent is the type that has the field, and below the type of what stands in it
	// (gqlCheck.place).
	parent, below *gqlType
}

// gqlValues is what stands in arguments and directives: how many names and values, how many
// values OPA goes through for each value and all that it stands in, how often it does so for
// a variable, and how many of the names and values are in the defaults of variables.
type gqlValues struct{ nodes, deep, variables, defaults int }

// add adds what stands in others.
func (v *gqlValues) add(o gqlValues) {
	v.nodes += o.nodes
	v.deep += o.deep
	v.variables += o.variables
	v.defaults += o.defaults
}

// gqlSet is a selection set of a query.
type gqlSet struct {
	items []*gqlField
	// fields holds the fields of the set and of the fragments that are written in it, by
	// their keys, and spreads the names of the other fragments (gqlCheck.collect).
	fields  map[string][]*gqlField
	spreads []string
}

// gqlPart is an operation or a fragment of a query.
type gqlPart struct {
	kind, name, on string
	gqlValues
	set *gqlSet
	// spreads are the names of the fragments in it, at any depth.
	spreads []string
	// steps is what the rules take each time that they come to it.
	steps int
}

// query reads a query.
func (r *gqlReader) query() []*gqlPart {
	var out []*gqlPart
	for token := r.next(); token != ""; token = r.next() {
		if token[0] == '"' {
			continue // A description.
		}
		p := &gqlPart{kind: "query"}
		for i := 0; token != "{" && token != ""; i++ {
			switch {
			case i == 0:
				p.kind = token
			case token == "(":
				p.add(r.values())
			case token == "@":
				r.next()
				p.nodes++
			case token == "on" && i > 1:
				p.on = r.next()
			default:
				p.name = token
			}
			token = r.next()
		}
		p.set = r.selections(p, 1)
		out = append(out, p)
	}
	return out
}

// selections reads a selection set after its first bracket.
func (r *gqlReader) selections(p *gqlPart, depth int) *gqlSet {
	set := &gqlSet{}
	for token := r.next(); token != "}"; {
		f := &gqlField{}
		if depth > gqlDepth || token != "..." && !gqlName(token) {
			r.broken = true
			return set
		}
		if token == "..." {
			switch token = r.next(); {
			case token == "on":
				f.on = r.next()
				token = r.next()
			case gqlName(token):
				f.spread = token
				p.spreads = append(p.spreads, token)
				token = r.next()
			}
		} else {
			f.key, f.name = token, token
			if token = r.next(); token == ":" {
				f.name = r.next()
				token = r.next()
			}
		}
		for ; token == "(" || token == "@"; token = r.next() {
			if token == "@" {
				r.next()
				f.nodes++
			} else {
				f.add(r.values())
			}
		}
		if token == "{" {
			if f.set = r.selections(p, depth+1); r.broken {
				return set
			}
			token = r.next()
		}
		set.items = append(set.items, f)
	}
	return set
}

// values reads what stands in brackets, after the first of these.
func (r *gqlReader) values() (v gqlValues) {
	constant := 0 // 1 within a default.
	for depth := 1; depth > 0; {
		token := r.next()
		switch token {
		case "":
			r.broken = true
			return v
		case ")", "]", "}":
			depth--
		case ":", "!", "@":
		case "=":
			constant = 1
		case "$":
			v.variables += depth
			constant = 0
		case "(", "[", "{":
			v.nodes++
			v.defaults += constant
			v.deep += depth
			depth++
		default:
			v.nodes++
			v.defaults += constant
			v.deep += depth + times(depth, depth, len(token))/copyBytes
		}
	}
	return v
}

// gqlCheck counts the rules for a query. It goes through the query as they do.
type gqlCheck struct {
	b      *budget
	schema *gqlSchema
	// fragments holds the fragments of the query by their names.
	fragments map[string]*gqlPart
	// variables is how many variables an operation has at most, and defaults how many names
	// and values are in their defaults.
	variables, defaults int
	// compared holds the pairs of fragments, and of selection sets and fragments, whose
	// fields have been compared. OPA does so once. once is what these comparisons took, and
	// inside says that one of them is going on.
	compared map[gqlPair]struct{}
	once     int
	inside   bool
}

// gqlPair is a fragment and another one, or a selection set.
type gqlPair struct {
	set  *gqlSet
	a, b string
}

// query counts the rules for all parts of a query.
func (c *gqlCheck) query(parts []*gqlPart) {
	c.fragments, c.compared = map[string]*gqlPart{}, map[gqlPair]struct{}{}
	for _, p := range parts {
		on := c.schema.types[p.on]
		if p.kind != "fragment" {
			on = c.schema.root(p.kind)
			c.variables, c.defaults = max(c.variables, p.variables), max(c.defaults, p.defaults)
		} else if c.fragments[p.name] == nil {
			c.fragments[p.name] = p
		}
		c.place(p.set, on)
	}
	for _, p := range parts {
		c.b.spend(gqlWrongSteps + c.values(p.gqlValues))
		before := c.b.left + c.once
		if !c.visit(p.set, 0) {
			return
		}
		p.steps = before - c.b.left - c.once
	}
	cycle := false
	for _, p := range parts {
		if p.kind == "fragment" && c.schema.types[p.on] == nil {
			// OPA looks for the type that was meant.
			c.b.spend(times(len(c.schema.types), gqlOptionSteps) + times(len(p.on), c.schema.names)/8)
		}
		seen := map[string]bool{}
		if !c.follow(p, seen) {
			return
		}
		cycle = cycle || p.kind == "fragment" && seen[p.name]
	}
	each := len(c.fragments) / 4
	if cycle {
		each = times(len(c.fragments), gqlOptionSteps) // A message has the way back.
	}
	for _, p := range parts {
		c.b.spend(times(len(p.spreads), each))
	}
}

// root returns the type of an operation of that kind.
func (s *gqlSchema) root(kind string) *gqlType {
	name := map[string]string{"mutation": "Mutation", "subscription": "Subscription"}[kind]
	if name == "" {
		kind, name = "query", "Query"
	}
	if t := s.types[""]; t != nil {
		name = t.fields[kind]
	}
	return s.types[name]
}

// follow counts the fragments to which p leads, each once, and adds their names to seen.
func (c *gqlCheck) follow(p *gqlPart, seen map[string]bool) bool {
	for _, name := range p.spreads {
		if !c.b.spend(3) {
			return false
		}
		f := c.fragments[name]
		if f == nil || seen[name] {
			continue
		}
		seen[name] = true
		if !c.b.spend(f.steps) || !c.follow(f, seen) {
			return false
		}
	}
	return true
}

// place notes the types for the fields of set, which are fields of on, and for all below.
func (c *gqlCheck) place(set *gqlSet, on *gqlType) {
	if set == nil {
		return
	}
	for _, f := range set.items {
		f.parent, f.below = on, on
		switch {
		case f.on != "":
			f.below = c.schema.types[f.on]
		case f.key != "" && on != nil:
			f.below = c.schema.types[on.fields[f.name]]
		}
		c.place(f.set, f.below)
	}
}

// visit counts the rules for the fields of set and all below. above is how many fields for
// the schema itself the set stands in.
func (c *gqlCheck) visit(set *gqlSet, above int) bool {
	if set == nil {
		return true
	}
	if !c.within(set) {
		return false
	}
	for _, f := range set.items {
		steps, above := gqlFieldSteps, above
		switch {
		case f.key != "":
			steps += above + c.field(f.parent, f.name)
			if (f.set != nil) != f.below.composite() {
				steps += gqlWrongSteps
			}
			if strings.HasPrefix(f.name, "__") {
				above++
			}
		case f.spread != "":
			if p := c.fragments[f.spread]; p != nil {
				steps += c.fragmentOn(f.parent, c.schema.types[p.on])
			} else {
				steps += gqlWrongSteps
			}
		case f.on != "":
			steps += c.fragmentOn(f.parent, f.below)
		}
		if !c.b.spend(steps+c.values(f.gqlValues)) || !c.visit(f.set, above) {
			return false
		}
	}
	return true
}

// composite reports whether t has fields or stands for types that have some.
func (t *gqlType) composite() bool {
	return t != nil && (t.kind == "type" || t.kind == "interface" || t.kind == "union")
}

// fragmentOn returns the steps to find out whether an object of the type on may be one of t.
func (c *gqlCheck) fragmentOn(on, t *gqlType) int {
	if on == t && t != nil {
		return 0
	}
	return gqlWrongSteps + times(on.possible(), t.possible())/2
}

// field returns the steps to look for the field name of the type t, and for those that may
// have been meant if there is none. A type that is not in the schema is one that GraphQL
// itself has.
func (c *gqlCheck) field(t *gqlType, name string) int {
	size, bytes, suggest := 13, 130, 0
	if t != nil {
		size, bytes, suggest = t.size, t.bytes, t.suggest
		if _, ok := t.fields[name]; ok || name == "__typename" {
			return size/4 + c.schema.args/4 + 2*c.schema.nested + times(c.schema.nested, c.schema.nested)/readBytes
		}
	}
	return gqlWrongSteps + times(size, gqlOptionSteps) + times(len(name), bytes)/8 + suggest
}

// values returns the steps for the values of arguments.
func (c *gqlCheck) values(v gqlValues) int {
	if v.nodes == 0 {
		return 0
	}
	return times(v.nodes, gqlWrongSteps+times(c.schema.most, gqlOptionSteps)) + times(v.deep, 30+c.schema.bytes/8) + times(v.variables, 5+c.variables/2+5*c.defaults)
}

// collect finds the fields of set. A rule does so once for each set.
func (c *gqlCheck) collect(set *gqlSet) bool {
	if set.fields != nil {
		return true
	}
	set.fields = map[string][]*gqlField{}
	var add func(items []*gqlField) bool
	add = func(items []*gqlField) bool {
		for _, f := range items {
			if !c.b.spend(10) {
				return false
			}
			switch {
			case f.key != "":
				set.fields[f.key] = append(set.fields[f.key], f)
			case f.spread != "":
				set.spreads = append(set.spreads, f.spread)
			case f.set != nil && !add(f.set.items):
				return false
			}
		}
		return true
	}
	return add(set.items)
}

// within counts the comparison of the fields of set with each other and with those of the
// fragments in it, and of these with each other.
func (c *gqlCheck) within(set *gqlSet) bool {
	if !c.collect(set) {
		return false
	}
	for _, all := range set.fields {
		for i, x := range all {
			for _, y := range all[i+1:] {
				if !c.pair(x, y) {
					return false
				}
			}
		}
	}
	for i, a := range set.spreads {
		if !c.fragment(set, a) {
			return false
		}
		for _, b := range set.spreads[i+1:] {
			if !c.both(a, b) {
				return false
			}
		}
	}
	return true
}

// between counts the comparison of the fields of x with those of y.
func (c *gqlCheck) between(x, y *gqlSet) bool {
	if !c.collect(x) || !c.collect(y) || !c.spend(4*len(x.fields)) {
		return false
	}
	for key, all := range x.fields {
		for _, f := range all {
			for _, g := range y.fields[key] {
				if !c.pair(f, g) {
					return false
				}
			}
		}
	}
	return true
}

// spend takes the steps of a comparison. One that OPA makes once may be made twice: for
// fields that can be in one answer, and for others.
func (c *gqlCheck) spend(steps int) bool {
	if c.inside {
		steps *= 2
		c.once += steps
	}
	return c.b.spend(steps)
}

// pair counts the comparison of two fields with one key, and of what stands in them.
func (c *gqlCheck) pair(x, y *gqlField) bool {
	steps := gqlPairSteps + c.schema.nested + times(x.nodes, y.nodes) + 2*(x.nodes+y.nodes)
	if x.name == y.name && x.nodes+y.nodes == 0 && x.parent == y.parent && x.parent != nil {
		steps = gqlSameSteps + c.schema.nested
	}
	if !c.spend(steps) {
		return false
	}
	if x.set == nil || y.set == nil {
		return true
	}
	if !c.between(x.set, y.set) {
		return false
	}
	for _, name := range y.set.spreads {
		if !c.fragment(x.set, name) {
			return false
		}
	}
	for _, a := range x.set.spreads {
		if !c.fragment(y.set, a) {
			return false
		}
		for _, b := range y.set.spreads {
			if !c.both(a, b) {
				return false
			}
		}
	}
	return true
}

// first reports whether a pair was not compared before, and notes that it is now.
func (c *gqlCheck) first(p gqlPair) bool {
	if _, ok := c.compared[p]; ok {
		return false
	}
	c.compared[p] = struct{}{}
	return true
}

// fragment counts the comparison of the fields of set with those of the fragment name, and
// of the fragments in this one.
func (c *gqlCheck) fragment(set *gqlSet, name string) bool {
	if !c.spend(10) {
		return false
	}
	p := c.fragments[name]
	if !c.first(gqlPair{set: set, a: name}) || p == nil || p.set == set {
		return true
	}
	defer func(inside bool) { c.inside = inside }(c.inside)
	c.inside = true
	if !c.between(set, p.set) {
		return false
	}
	for _, name := range p.set.spreads {
		if !c.fragment(set, name) {
			return false
		}
	}
	return true
}

// both counts the comparison of the fields of two fragments, and of the fragments in each
// with the other one.
func (c *gqlCheck) both(a, b string) bool {
	if a > b {
		a, b = b, a
	}
	if !c.spend(10) {
		return false
	}
	x, y := c.fragments[a], c.fragments[b]
	if a == b || !c.first(gqlPair{a: a, b: b}) || x == nil || y == nil {
		return true
	}
	defer func(inside bool) { c.inside = inside }(c.inside)
	c.inside = true
	if !c.between(x.set, y.set) {
		return false
	}
	for _, name := range y.set.spreads {
		if !c.both(a, name) {
			return false
		}
	}
	for _, name := range x.set.spreads {
		if !c.both(name, b) {
			return false
		}
	}
	return true
}
