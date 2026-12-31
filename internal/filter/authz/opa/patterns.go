// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package opa

import (
	"errors"
	"math"
	"regexp"
	"regexp/syntax"
	"strconv"
	"strings"
	"sync"
	"unicode/utf8"

	"github.com/open-policy-agent/opa/v1/ast"

	"github.com/ravindu-rev/ruralz/internal/filter/authz/opa/check"
)

// The regular expressions of Rego are those of Go: a search takes at most a time that grows
// with the length of the text and with the size of the expression. A Node counts that
// before a search.

// source is what a pattern was made of.
type source struct {
	// kind is 'r' for a regular expression, 't' for a template of regex.template_match
	// with its two delimiters, and 'g' for a glob with its separators.
	kind       rune
	with, text string
}

// pattern is a compiled regular expression, with what tells how long a search takes.
type pattern struct {
	re *regexp.Regexp
	// insts is how many instructions Go makes of it, groups how many groups it has, and
	// size how many bytes it takes, each at most.
	insts, groups, size int
	// longest is the most characters of a match, or endless.
	longest int
	// prefix is a text with which each match begins.
	prefix string
	// start says that a match begins where the text does. insts and longest are then those
	// of what follows prefix.
	start bool
	// In a text of long bytes or more, Go remembers for each instruction where the groups
	// begin and end. places is the steps to make room for that.
	long, places int
}

// endless is more than the length of any text.
const endless = 1 << 40

const (
	// maxKept is how many bytes the patterns in one half of patterns take at most (target).
	maxKept = 2 << 20
	// regoSteps is how many steps the patterns that stand in the Rego of a Policy may take
	// together before its first evaluation (target).
	regoSteps = 8 * maxSteps
)

// patterns keeps compiled patterns. Those that stand in the Rego are always there. What the
// evaluations of a query compile is in two halves. What is found in the old one goes into
// the new one, and a new one that is full takes the place of the old one. So a pattern that
// each request needs stays, and one of a single request goes.
type patterns struct {
	rego     map[source]*pattern // It does not change.
	mu       sync.Mutex
	now, old map[source]*pattern
	size     int // Of now.
	room     int // How large each half may be.
}

// newPatterns returns patterns with those that are constants in the calls of rego, which
// are compiled modules and queries. Each may take as many steps as an evaluation has, and
// then takes none of any evaluation. One for which too few of regoSteps are left counts like
// that of a request.
func newPatterns(rego ...any) *patterns {
	constants, left := &patterns{now: map[source]*pattern{}, room: math.MaxInt}, regoSteps
	compilers, counted := map[string]compiler{}, check.Counted()
	for name, compile := range patternCompilers() {
		compilers[counted[name].Name] = compile
	}
	for _, x := range rego {
		ast.WalkExprs(x, func(e *ast.Expr) bool {
			if !e.IsCall() || compilers[e.Operator().String()] == nil {
				return false
			}
			b := newBudget(constants)
			b.left = min(left, maxSteps)
			left -= b.left
			compilers[e.Operator().String()](b, e.Operands())
			left += b.left
			return false
		})
	}
	return &patterns{rego: constants.now, now: map[source]*pattern{}, room: maxKept}
}

// find returns the pattern of a source, or nil.
func (ps *patterns) find(of source) *pattern {
	if p := ps.rego[of]; p != nil {
		return p
	}
	ps.mu.Lock()
	defer ps.mu.Unlock()
	if p := ps.now[of]; p != nil {
		return p
	}
	p := ps.old[of]
	if p != nil {
		ps.put(of, p)
	}
	return p
}

// keep keeps the pattern of a source, unless a half has no room for it.
func (ps *patterns) keep(of source, p *pattern) {
	ps.mu.Lock()
	defer ps.mu.Unlock()
	ps.put(of, p)
}

// put puts the pattern of a source into the new half. The caller holds the lock.
func (ps *patterns) put(of source, p *pattern) {
	if p.size > ps.room {
		return
	}
	if ps.size+p.size > ps.room {
		ps.now, ps.old, ps.size = map[source]*pattern{}, ps.now, 0
	}
	ps.now[of] = p
	ps.size += p.size
}

// pattern returns the pattern of a source, whose regular expression translate returns, and
// nil where it has none. It returns nil as well once the budget has ended.
func (b *budget) pattern(of source, translate func() (string, bool)) *pattern {
	if !b.spend(copySteps(len(of.text))) {
		return nil
	}
	if p := b.patterns.find(of); p != nil {
		return p
	}
	text, ok := translate()
	if !ok {
		return nil
	}
	p := b.compile(text)
	if p != nil {
		b.patterns.keep(of, p)
	}
	return p
}

const (
	// instSteps is what Go takes to make an instruction, and visitSteps to come to one for
	// its table. runesPerStep is how many characters of a table it copies in a step.
	instSteps, visitSteps, runesPerStep = 10, 8, 4
	// patternBytes is what a pattern takes. It takes instBytes more for an instruction,
	// nodeBytes for a text or a class in it, and tableBytes for a character in a table.
	patternBytes, instBytes, nodeBytes, tableBytes = 1 << 10, 144, 128, 12
	// tableSteps is how many steps the tables of an expression may take (target).
	tableSteps = 1 << 13
)

// compile returns the pattern of a regular expression, or nil where it is none or the
// budget has ended. How much Go makes of an expression its length does not tell, so
// compile counts that once Go has read it, and before Go makes it, for which it reads the
// expression again.
func (b *budget) compile(text string) *pattern {
	if !b.spend(2 * parseSteps(text)) {
		return nil
	}
	tree, err := syntax.Parse(text, syntax.Perl)
	if err != nil {
		return nil
	}
	s := shapeOf(tree)
	insts := s.insts + 2 // Two are for the end of a search, with a match or without one.
	if !b.spend(times(insts, instSteps)) {
		return nil
	}
	p := &pattern{insts: s.insts, longest: s.longest, size: patternBytes + 2*len(text) + s.bytes + times(insts, instBytes)}
	if s.begins && b.spend(times(insts, instSteps)) {
		characters, ok := b.tables(tree)
		if !ok {
			text = "(?:)" + text // Go makes tables only for one that begins with ^ itself.
		}
		p.size += tableBytes * characters
	}
	if !b.spend(0) {
		return nil
	}
	if p.re, err = regexp.Compile(text); err != nil {
		return nil
	}
	p.groups = p.re.NumSubexp()
	if !b.spend(times(sharedBy(insts), p.groups+1) / 2) {
		return nil
	}
	if insts <= 500 {
		p.long = 1 << 18 / insts
	}
	p.places = times(insts, p.groups+1) / 2
	if tree.Op == syntax.OpConcat {
		p.anchor(tree.Sub[0], tree.Sub[1])
	} else {
		p.anchor(tree, tree)
	}
	if !p.start {
		p.prefix, _ = p.re.LiteralPrefix()
	}
	return p
}

// sharedBy returns how many instructions the largest expression has that shares the memory
// of its searches with one of n instructions. Go takes the memory of a search again for the
// next one of an expression of a like size.
func sharedBy(n int) int {
	for _, most := range []int{128, 512, 2048, 16384} {
		if n <= most {
			return most
		}
	}
	return maxSteps / instSteps
}

// tables counts what Go does for an expression that begins with ^ to tell by the next
// character where a search goes on. Each instruction gets a table of the characters that it
// can go on with, made of those of the instructions that follow it, and gets it anew for
// each character of the expression after which a search comes there. tables goes the same
// way with the lengths of the tables alone. It returns how many characters they have in the
// end, or false where they take more than tableSteps steps. Go gives up where a character is
// in two of them, and tables does not.
func (b *budget) tables(tree *syntax.Regexp) (characters int, ok bool) {
	prog, err := syntax.Compile(tree.Simplify())
	if err != nil {
		return 0, true
	}
	first := prog.Inst[prog.Start]
	if len(prog.Inst) >= 1000 || first.Op != syntax.InstEmptyWidth || first.Arg&uint32(syntax.EmptyBeginText) == 0 {
		return 0, true // Go makes no tables.
	}
	sizes, rounds, queued := make([]int, len(prog.Inst)), make([]int, len(prog.Inst)), make([]bool, len(prog.Inst))
	most := 0
	for i, inst := range prog.Inst {
		switch inst.Op {
		case syntax.InstRune1:
			sizes[i] = 2
		case syntax.InstRune, syntax.InstRuneAny, syntax.InstRuneAnyNotNL:
			sizes[i] = max(8, len(inst.Rune)) // A letter has up to four forms.
		default:
		}
		most += sizes[i]
	}
	steps, starts := 0, []int{prog.Start}
	var visit func(at, round int) int
	visit = func(at, round int) int {
		if rounds[at] == round {
			return sizes[at]
		}
		rounds[at] = round
		switch inst := &prog.Inst[at]; inst.Op {
		case syntax.InstAlt, syntax.InstAltMatch:
			sizes[at] = min(most, visit(int(inst.Out), round)+visit(int(inst.Arg), round))
			steps += sizes[at]
		case syntax.InstCapture, syntax.InstNop, syntax.InstEmptyWidth:
			sizes[at] = visit(int(inst.Out), round)
		case syntax.InstMatch, syntax.InstFail:
		default: // It takes a character.
			if next := int(inst.Out); !queued[next] {
				queued[next] = true
				starts = append(starts, next)
			}
		}
		steps += visitSteps + sizes[at]/runesPerStep
		return sizes[at]
	}
	for i := 0; i < len(starts) && steps <= tableSteps; i++ {
		visit(starts[i], i+1)
	}
	b.spend(min(steps, tableSteps))
	if steps > tableSteps {
		return 0, false
	}
	for _, n := range sizes {
		characters += n
	}
	return characters, true
}

// anchor looks at the first two parts of an expression. One that begins with ^ is tried
// at the beginning of a text only, and up to its first special character it can match in
// one way only.
func (p *pattern) anchor(first, second *syntax.Regexp) {
	p.start = first.Op == syntax.OpBeginText
	if p.start && second.Op == syntax.OpLiteral && second.Flags&syntax.FoldCase == 0 {
		// A byte that is no UTF-8 is U+FFFD for Go's regexp, and not for strings.
		p.prefix, _, _ = strings.Cut(string(second.Rune), string(utf8.RuneError))
		n := utf8.RuneCountInString(p.prefix)
		p.insts -= n
		p.longest -= n
	}
}

// parseSteps returns the steps to read a regular expression. A class such as \pL brings a
// table with it. Where case does not matter, Go looks at each character of a range.
func parseSteps(text string) int {
	steps := 5 + 5*len(text) + 3000*(strings.Count(text, `\p`)+strings.Count(text, `\P`))
	if foldsCase(text) {
		for i := range len(text) {
			if text[i] == '-' {
				steps += foldSteps(text[i+1:])
			}
		}
	}
	return steps
}

// foldsCase reports whether a regular expression has the flag i.
func foldsCase(text string) bool {
	for {
		_, rest, ok := strings.Cut(text, "(?")
		if !ok {
			return false
		}
		text = strings.TrimLeft(rest, "imsU-")
		if strings.Contains(rest[:len(rest)-len(text)], "i") {
			return true
		}
	}
}

// foldSteps returns the steps for a range that ends with the first character of text. No
// character after U+1E943 has another case.
func foldSteps(text string) int {
	last, _ := utf8.DecodeRuneInString(text)
	if hex, ok := strings.CutPrefix(text, `\x{`); ok {
		hex, _, _ = strings.Cut(hex, "}")
		n, _ := strconv.ParseInt(hex, 16, 32)
		last = rune(n)
	}
	return max(0, int(min(last, 0x1E943))-'A')
}

// shape is what Go makes of a regular expression, each at most: how many instructions, and
// how many bytes for its texts and classes. longest is the most characters that the
// expression matches, and begins says that a ^ is in it.
type shape struct {
	insts, bytes, longest int
	begins                bool
}

// shapeOf returns the shape of a regular expression.
func shapeOf(re *syntax.Regexp) shape {
	var s shape
	for _, sub := range re.Sub {
		of := shapeOf(sub)
		s.insts += of.insts
		s.bytes += of.bytes
		s.begins = s.begins || of.begins
		if re.Op == syntax.OpAlternate {
			s.insts++
			s.longest = max(s.longest, of.longest)
		} else {
			s.longest += of.longest
		}
	}
	switch re.Op {
	case syntax.OpLiteral:
		s = shape{insts: len(re.Rune), bytes: nodeBytes + 4*cap(re.Rune), longest: len(re.Rune)}
	case syntax.OpCharClass, syntax.OpAnyChar, syntax.OpAnyCharNotNL:
		s = shape{insts: 1, bytes: nodeBytes + 4*cap(re.Rune), longest: 1}
	case syntax.OpBeginText:
		s = shape{insts: 1, begins: true}
	case syntax.OpStar, syntax.OpPlus:
		s.insts, s.longest = s.insts+2, endless
	case syntax.OpRepeat:
		most := max(1, re.Max)
		if re.Max < 0 {
			most, s.longest = max(1, re.Min)+1, endless
		}
		s.insts, s.longest = times(s.insts+1, most), times(s.longest, most)
	case syntax.OpConcat, syntax.OpAlternate:
	default:
		s.insts += 2
	}
	s.insts, s.longest = min(s.insts, endless), min(s.longest, endless)
	return s
}

// steps returns the steps of one search of the pattern in s, or of all, where none reads on
// for long after its match. groups is how many groups it has to find.
func (p *pattern) steps(s string, groups int) int {
	each, places := 1+times(p.insts, 8+groups)/32, 0
	if len(s) >= p.long {
		places = p.places
	}
	switch {
	case p.start && !strings.HasPrefix(s, p.prefix):
		return textSteps(len(p.prefix))
	case p.start:
		return places + len(p.prefix) + times(min(len(s)-len(p.prefix), p.longest)+1, each)
	case p.prefix == "":
		return places + times(len(s)+1, each)
	}
	// Go looks for the prefix as strings.Index does.
	n := strings.Count(s, p.prefix)
	if n == 0 {
		return searchSteps(s, p.prefix)
	}
	read := min(times(n, p.longest+len(p.prefix)), len(s)-strings.Index(s, p.prefix))
	return places + searchSteps(s, p.prefix) + times(read, each)
}

// errEnough is the panic that ends matches.
var errEnough = errors.New("no more matches")

// matches calls f with the beginning and the end of each match of p in s, those that Go's
// FindAll finds, until f returns false. How far a search reads its match does not tell, so
// matches looks for the deadline after each one. Of Go's functions only ReplaceAllFunc
// tells of a match before it looks for the next, and only a panic ends it.
func (b *budget) matches(p *pattern, s string, f func(from, to int) bool) {
	if !b.spend(p.steps(s, 0) + copySteps(2*len(s))) {
		return
	}
	defer func() {
		r := recover()
		if err, _ := r.(error); r != nil && !errors.Is(err, errEnough) {
			panic(r)
		}
	}()
	src, steps := []byte(s), p.restartSteps(s)
	p.re.ReplaceAllFunc(src, func(match []byte) []byte {
		from := cap(src) - cap(match) // match is a part of src.
		if !b.spend(steps) || !f(from, from+len(match)) {
			panic(errEnough)
		}
		return nil
	})
}

// restartSteps returns the steps to begin a search for the next match. For a text that is
// not too long, Go clears a table for it.
func (p *pattern) restartSteps(s string) int {
	n := times(len(s)+1, p.insts)
	if n > 1<<18 {
		n = 0
	}
	return 15 + n/5000
}

// regexes returns the functions that take the place of OPA's own ones for patterns. They
// find what a pattern compiles to in patterns.
func regexes() map[string]own {
	return map[string]own{
		"re_match":                         matchRegex,
		"regex.find_all_string_submatch_n": findGroups,
		"regex.find_n":                     findRegex,
		"regex.match":                      matchRegex,
		"regex.replace":                    replaceRegex,
		"regex.split":                      splitRegex,
		"regex.template_match":             matchTemplate,
	}
}

// compiler returns the pattern of a call, or nil where an operand is no constant.
type compiler func(b *budget, ops []*ast.Term) *pattern

// patternCompilers returns the compiler of each built-in that takes a pattern, by its name.
func patternCompilers() map[string]compiler {
	first := func(b *budget, ops []*ast.Term) *pattern { return b.regex(ops[0]) }
	return map[string]compiler{
		"glob.match":                       func(b *budget, ops []*ast.Term) *pattern { p, _ := b.glob(ops[0], ops[1]); return p },
		"re_match":                         first,
		"regex.find_all_string_submatch_n": first,
		"regex.find_n":                     first,
		"regex.match":                      first,
		"regex.replace":                    func(b *budget, ops []*ast.Term) *pattern { return b.regex(ops[1]) },
		"regex.split":                      first,
		"regex.template_match":             func(b *budget, ops []*ast.Term) *pattern { return b.template(ops[0], ops[2], ops[3]) },
	}
}

// allTexts reports whether all operands are texts.
func allTexts(ops ...*ast.Term) bool {
	for _, op := range ops {
		if _, ok := op.Value.(ast.String); !ok {
			return false
		}
	}
	return true
}

// regex returns the pattern of an operand that is a regular expression, or nil.
func (b *budget) regex(op *ast.Term) *pattern {
	if !allTexts(op) {
		return nil
	}
	return b.pattern(source{kind: 'r', text: text(op)}, func() (string, bool) { return text(op), true })
}

// matchRegex is regex.match, and re_match with its old name.
func matchRegex(b *budget, ops []*ast.Term) *ast.Term {
	if !allTexts(ops...) {
		return nil
	}
	return b.match(b.regex(ops[0]), ops[1])
}

// match returns whether p matches in an operand, or nil where p is nil.
func (b *budget) match(p *pattern, op *ast.Term) *ast.Term {
	if p == nil || !b.spend(p.steps(text(op), 0)) {
		return nil
	}
	return ast.InternedTerm(p.re.MatchString(text(op)))
}

// matchTemplate is regex.template_match.
func matchTemplate(b *budget, ops []*ast.Term) *ast.Term {
	if !allTexts(ops...) {
		return nil
	}
	return b.match(b.template(ops[0], ops[2], ops[3]), ops[1])
}

// template returns the pattern of a template with its two delimiters, or nil.
func (b *budget) template(op, first, last *ast.Term) *pattern {
	if !allTexts(op, first, last) || len(text(first)) != 1 || len(text(last)) != 1 {
		return nil
	}
	return b.pattern(source{kind: 't', with: text(first) + text(last), text: text(op)}, func() (string, bool) {
		return b.templateRegex(text(op), text(first)[0], text(last)[0])
	})
}

// validRegex counts regex.is_valid.
func validRegex(b *budget, ops []*ast.Term) { b.spend(parseSteps(text(ops[0]))) }

// templateRegex returns the regular expression that OPA makes of a template: what stands between
// the delimiters is one on its own, and the rest is a text.
func (b *budget) templateRegex(text string, first, last byte) (string, bool) {
	if !b.spend(parseSteps(text)) {
		return "", false
	}
	var out strings.Builder
	out.WriteByte('^')
	level, from := 0, 0
	for i := range len(text) {
		switch text[i] {
		case first:
			if level++; level == 1 {
				out.WriteString(regexp.QuoteMeta(text[from:i]))
				from = i + 1
			}
		case last:
			if level--; level < 0 {
				return "", false
			}
			if level == 0 {
				if _, err := syntax.Parse("^"+text[from:i]+"$", syntax.Perl); err != nil {
					return "", false
				}
				out.WriteString("(" + text[from:i] + ")")
				from = i + 1
			}
		}
	}
	out.WriteString(regexp.QuoteMeta(text[from:]) + "$")
	return out.String(), level == 0
}

// findRegex is regex.find_n. A negative number asks for all matches.
func findRegex(b *budget, ops []*ast.Term) *ast.Term {
	n, ok := ops[2].Value.(ast.Number)
	most, whole := n.Int()
	if !ok || !whole || !allTexts(ops[:2]...) {
		return nil
	}
	p, s := b.regex(ops[0]), text(ops[1])
	if p == nil {
		return nil
	}
	var out []*ast.Term
	if most != 0 {
		b.matches(p, s, func(from, to int) bool {
			out = append(out, ast.StringTerm(s[from:to]))
			return b.spend(partSteps+copySteps(to-from)) && len(out) != most
		})
	}
	return ast.ArrayTerm(out...)
}

// splitRegex is regex.split.
func splitRegex(b *budget, ops []*ast.Term) *ast.Term {
	if !allTexts(ops...) {
		return nil
	}
	p, s := b.regex(ops[0]), text(ops[1])
	switch {
	case p == nil:
		return nil
	case s == "" && text(ops[0]) != "":
		return ast.ArrayTerm(ops[1])
	}
	var out []*ast.Term
	begin, end := 0, 0
	b.matches(p, s, func(from, to int) bool {
		part := s[begin:from]
		if to != 0 {
			out = append(out, ast.StringTerm(part))
		}
		begin, end = to, from
		return b.spend(partSteps + copySteps(len(part)))
	})
	if end != len(s) {
		out = append(out, ast.StringTerm(s[begin:]))
	}
	return ast.ArrayTerm(out...)
}

// replaceRegex is regex.replace.
func replaceRegex(b *budget, ops []*ast.Term) *ast.Term {
	if !allTexts(ops...) {
		return nil
	}
	s, p, to := text(ops[0]), b.regex(ops[1]), text(ops[2])
	if p == nil {
		return nil
	}
	var out strings.Builder
	last := 0
	if n := strings.Count(to, "$"); n > 0 { // The new text may name groups of a match.
		if !b.allGroups(p, s, -1, func(length int) int { return (p.groups+1)/2 + textSteps(len(to)+times(n, length)) }) {
			return nil
		}
		for _, match := range p.re.FindAllStringSubmatchIndex(s, -1) {
			out.WriteString(s[last:match[0]])
			out.Write(p.re.ExpandString(nil, to, s, match))
			last = match[1]
		}
		out.WriteString(s[last:])
		return ast.StringTerm(out.String())
	}
	b.matches(p, s, func(from, end int) bool {
		out.WriteString(s[last:from])
		out.WriteString(to)
		steps := textSteps(from - last + len(to))
		last = end
		return b.spend(steps)
	})
	out.WriteString(s[last:])
	return ast.StringTerm(out.String())
}

// findGroups is regex.find_all_string_submatch_n. A negative number asks for all matches.
func findGroups(b *budget, ops []*ast.Term) *ast.Term {
	n, ok := ops[2].Value.(ast.Number)
	most, whole := n.Int()
	if !ok || !whole || !allTexts(ops[:2]...) {
		return nil
	}
	p, s := b.regex(ops[0]), text(ops[1])
	if p == nil {
		return nil
	}
	var out []*ast.Term
	if most != 0 {
		if !b.allGroups(p, s, most, func(length int) int { return times(p.groups+1, partSteps+copySteps(length)) }) {
			return nil
		}
		for _, match := range p.re.FindAllStringSubmatch(s, most) {
			groups := make([]*ast.Term, len(match))
			for i, group := range match {
				groups[i] = ast.StringTerm(group)
			}
			out = append(out, ast.ArrayTerm(groups...))
		}
	}
	return ast.ArrayTerm(out...)
}

// allGroups counts how Go finds the matches of p in s with their groups, at most most
// where that is not negative, and reports whether there are steps for it. each returns the
// steps for a match of a length. Go does not look for the deadline then, so matches runs
// first: where it comes to an end in time, Go does so as well.
func (b *budget) allGroups(p *pattern, s string, most int, each func(length int) int) bool {
	b.spend(p.steps(s, p.groups) + p.groups)
	n, steps := 0, p.restartSteps(s)
	b.matches(p, s, func(from, to int) bool {
		n++
		return b.spend(steps+each(to-from)) && n != most
	})
	return b.err() == nil
}
