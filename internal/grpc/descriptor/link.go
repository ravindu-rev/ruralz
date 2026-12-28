// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package descriptor

import (
	"bytes"
	"cmp"
	"context"
	"math/bits"
	"slices"
	"strings"

	"google.golang.org/protobuf/reflect/protoreflect"
)

// typeRef is a type that a field or a method names, resolved once every file
// is read.
type typeRef struct {
	// field is a field of owner, or an extension when owner is nil.
	field *Field
	owner *Message
	// method takes the type as its input, or else gives it as its output.
	method *Method
	name   []byte
	// scope is the full name of what the reference stands in.
	scope string
	file  int32
	input bool
	// delimited is message_encoding DELIMITED.
	delimited bool
}

// subject names what refers to the type.
func (r *typeRef) subject() string {
	switch {
	case r.method != nil && r.input:
		return "the input of method " + Quote(r.method.FullName())
	case r.method != nil:
		return "the output of method " + Quote(r.method.FullName())
	case r.owner != nil:
		return "field " + Quote(join(r.owner.name, r.field.name))
	default:
		return "extension " + Quote(strings.Trim(r.field.name, "[]"))
	}
}

// extension is an extension before it joins the message it extends.
type extension struct {
	field    Field
	extendee []byte
	scope    string
	message  *Message
	file     int32
}

// extensionRange is a range of numbers that a message leaves to extensions,
// its end excluded.
type extensionRange struct {
	message    int32
	start, end int32
}

// link gives every field and method its type, checks what depends on the
// types, and builds the lookup tables.
func (p *parser) link(ctx context.Context) error {
	if err := p.indexTypes(ctx); err != nil {
		return err
	}
	// A reference is looked up under the scopes around it in one buffer.
	const longest = 2*maxName + 2
	if err := p.charge(longest, false); err != nil {
		return err
	}
	p.path = make([]byte, 0, longest)
	for r := range p.refs.values() {
		if err := p.linkRef(ctx, r); err != nil {
			return err
		}
	}
	if err := p.attach(ctx); err != nil {
		return err
	}
	for m := range p.messages.values() {
		if err := p.finish(ctx, m); err != nil {
			return err
		}
	}
	for m := range p.messages.values() {
		if err := p.checkMaps(ctx, m); err != nil {
			return err
		}
	}
	for m := range p.messages.values() {
		if err := p.spend(ctx, 1); err != nil {
			return err
		}
		if err := classify(m); err != nil {
			return err
		}
	}
	return nil
}

// indexTypes builds the tables of the message types, enums and services by
// their full names, none of which is declared twice.
func (p *parser) indexTypes(ctx context.Context) error {
	var err error
	if p.set.messages, err = table[*Message](p.ledger, p.messages.n, true); err != nil {
		return err
	}
	if p.set.enums, err = table[*Enum](p.ledger, p.enums.n, true); err != nil {
		return err
	}
	if p.set.byName, err = table[*Service](p.ledger, p.services.n, true); err != nil {
		return err
	}
	if err := p.charge(int64(p.services.n)*8, true); err != nil {
		return err
	}
	p.set.services = make([]*Service, 0, p.services.n)
	for m := range p.messages.values() {
		if err := p.declare(ctx, m.name, "a message", m.file); err != nil {
			return err
		}
		p.set.messages[m.name] = m
	}
	for e := range p.enums.values() {
		if err := p.declare(ctx, e.name, "an enum", e.file); err != nil {
			return err
		}
		p.set.enums[e.name] = e
	}
	for s := range p.services.values() {
		if err := p.declare(ctx, s.name, "a service", s.file); err != nil {
			return err
		}
		p.set.byName[s.name] = s
		p.set.services = append(p.set.services, s)
	}
	return nil
}

// declare checks that name, which file declares as what, is not declared yet.
func (p *parser) declare(ctx context.Context, name, what string, file int32) error {
	// The name is hashed for three lookups and one insertion.
	if err := p.spend(ctx, 4*len(name)); err != nil {
		return err
	}
	have, first := "", int32(0)
	if m := p.set.messages[name]; m != nil {
		have, first = "a message", m.file
	}
	if e := p.set.enums[name]; e != nil {
		have, first = "an enum", e.file
	}
	if s := p.set.byName[name]; s != nil {
		have, first = "a service", s.file
	}
	switch {
	case have == "":
		return nil
	case have == what && first == file:
		return fail(ReasonDuplicate, "file %s declares %s as %s twice", Quote(p.files[file].name), Quote(name), what)
	default:
		return fail(ReasonDuplicate, "%s is declared twice, as %s in file %s and as %s in file %s",
			Quote(name), have, Quote(p.files[first].name), what, Quote(p.files[file].name))
	}
}

// visibility holds the files whose types one file may name without their full
// names.
type visibility struct {
	// of is the file, plus 1.
	of int32
	// seen holds of for every file that is visible.
	seen  []int32
	stack []int32
}

// visible reports whether file from may name a type of file to: it is the
// same file, one it imports, or one that such a file imports publicly.
func (p *parser) visible(ctx context.Context, from, to int32) (bool, error) {
	if from == to {
		return true, nil
	}
	v := &p.sees
	if v.seen == nil {
		if err := p.charge(int64(len(p.files))*8, false); err != nil {
			return false, err
		}
		v.seen, v.stack = make([]int32, len(p.files)), make([]int32, 0, len(p.files))
	}
	if v.of != from+1 {
		v.of = from + 1
		v.stack = append(v.stack[:0], from)
		v.seen[from] = v.of
		for len(v.stack) > 0 {
			at := v.stack[len(v.stack)-1]
			v.stack = v.stack[:len(v.stack)-1]
			imports := p.files[at].imports
			if err := p.spend(ctx, 1+len(imports)); err != nil {
				return false, err
			}
			for _, i := range imports {
				if (at == from || i.public) && v.seen[i.file] != v.of {
					v.seen[i.file] = v.of
					v.stack = append(v.stack, i.file)
				}
			}
		}
	}
	return v.seen[to] == v.of, nil
}

// find returns the message or enum that name means in scope, to file. A name
// with a leading dot is a full name, as every compiler writes it. Any other
// is looked up from the innermost scope outwards, among the types the file
// can see
// (https://github.com/protocolbuffers/protobuf/blob/main/src/google/protobuf/descriptor.proto,
// FieldDescriptorProto.type_name).
func (p *parser) find(ctx context.Context, scope string, name []byte, file int32) (*Message, *Enum, error) {
	if full, ok := bytes.CutPrefix(name, []byte(".")); ok {
		if err := p.spend(ctx, 2*len(full)); err != nil {
			return nil, nil, err
		}
		return p.set.messages[string(full)], p.set.enums[string(full)], nil
	}
	for {
		p.path = append(p.path[:0], scope...)
		if scope != "" {
			p.path = append(p.path, '.')
		}
		p.path = append(p.path, name...)
		if err := p.spend(ctx, 3*len(p.path)); err != nil {
			return nil, nil, err
		}
		m, e := p.set.messages[string(p.path)], p.set.enums[string(p.path)]
		in := int32(-1)
		if m != nil {
			in = m.file
		} else if e != nil {
			in = e.file
		}
		if in >= 0 {
			ok, err := p.visible(ctx, file, in)
			if err != nil {
				return nil, nil, err
			}
			if ok {
				return m, e, nil
			}
		}
		if scope == "" {
			return nil, nil, nil
		}
		scope = parentName(scope)
	}
}

// parentName returns the full name without its last part.
func parentName(full string) string {
	if i := strings.LastIndexByte(full, '.'); i >= 0 {
		return full[:i]
	}
	return ""
}

// linkRef gives a field, an extension or a method its type.
func (p *parser) linkRef(ctx context.Context, r *typeRef) error {
	m, e, err := p.find(ctx, r.scope, r.name, r.file)
	switch {
	case err != nil:
		return err
	case m == nil && e == nil:
		return p.missing(r.subject()+" in file "+Quote(p.files[r.file].name)+" has the type", r.name)
	case r.method == nil:
		return p.linkField(r, m, e)
	case m == nil:
		return fail(ReasonLink, "%s is the enum %s, not a message", r.subject(), Quote(e.name))
	case r.input:
		r.method.input = m
	default:
		r.method.output = m
	}
	return nil
}

// missing is the error of a type that is not there. what names what refers to
// it, up to the name.
func (*parser) missing(what string, name []byte) error {
	if full, ok := bytes.CutPrefix(name, []byte(".")); ok {
		return failHint(ReasonLink, buildHint, "%s %s, which the FileDescriptorSet does not declare", what, quoteBytes(full))
	}
	return failHint(ReasonLink, buildHint, "%s %s, which neither the file nor what it imports declares", what, quoteBytes(name))
}

// linkField gives the field of r the type m or e.
func (p *parser) linkField(r *typeRef, m *Message, e *Enum) error {
	f := r.field
	switch {
	case m != nil && f.kind == protoreflect.EnumKind:
		return fail(ReasonLink, "%s is an enum field of the message type %s", r.subject(), Quote(m.name))
	case e != nil && f.kind != protoreflect.EnumKind && f.kind != 0:
		return fail(ReasonLink, "%s is a message field of the enum type %s", r.subject(), Quote(e.name))
	case e != nil:
		// A parser that reads one file at a time leaves the kind of a named
		// type open.
		f.enum, f.kind = e, protoreflect.EnumKind
		f.settle(r.owner == nil)
		return nil
	}
	f.message = m
	if f.kind == 0 {
		f.kind = protoreflect.MessageKind
	}
	if r.delimited {
		f.kind = protoreflect.GroupKind
	}
	switch {
	case m.mapEntry:
		// The entry is declared beside the field, and is never between group
		// tags.
		if r.owner == nil || !f.Repeated() || r.owner.name != parentName(m.name) {
			return fail(ReasonLink, "%s has the map entry type %s, which is another field's", r.subject(), Quote(m.name))
		}
		f.flags |= flagMap
		f.kind = protoreflect.MessageKind
	case r.owner != nil && r.owner.mapEntry:
		// The value of a map entry is never between group tags, whatever its
		// file says.
		f.kind = protoreflect.MessageKind
	case f.kind == protoreflect.GroupKind && p.files[r.file].edition == editionProto3:
		return fail(ReasonLink, "%s is a group, which proto3 does not have", r.subject())
	}
	f.settle(r.owner == nil)
	return nil
}

// attach adds the extensions to the messages they extend, by number.
func (p *parser) attach(ctx context.Context) error {
	if p.extensions.n == 0 {
		return nil
	}
	if err := p.charge(int64(p.extensions.n)*8+int64(p.ranges.n)*sizeOf[extensionRange](), false); err != nil {
		return err
	}
	xs := make([]*extension, 0, p.extensions.n)
	for x := range p.extensions.values() {
		m, e, err := p.find(ctx, x.scope, x.extendee, x.file)
		name := strings.Trim(x.field.name, "[]")
		switch {
		case err != nil:
			return err
		case e != nil:
			return fail(ReasonLink, "extension %s extends the enum %s", Quote(name), Quote(e.name))
		case m == nil:
			return p.missing("extension "+Quote(name)+" in file "+Quote(p.files[x.file].name)+" extends", x.extendee)
		}
		x.message = m
		xs = append(xs, x)
	}
	rs := make([]extensionRange, 0, p.ranges.n)
	for r := range p.ranges.values() {
		rs = append(rs, *r)
	}
	if err := p.spend(ctx, sortSteps(len(xs), 0)+sortSteps(len(rs), 0)); err != nil {
		return err
	}
	slices.SortStableFunc(xs, func(a, b *extension) int {
		return cmp.Or(cmp.Compare(a.message.id, b.message.id), cmp.Compare(a.field.number, b.field.number))
	})
	slices.SortFunc(rs, func(a, b extensionRange) int {
		return cmp.Or(cmp.Compare(a.message, b.message), cmp.Compare(a.start, b.start))
	})
	for len(xs) > 0 {
		m := xs[0].message
		n := 1
		for n < len(xs) && xs[n].message == m {
			n++
		}
		if err := p.extend(ctx, m, xs[:n], rs); err != nil {
			return err
		}
		xs = xs[n:]
	}
	return nil
}

// extend adds the extensions xs, ascending by number, to m. rs are the ranges
// of all messages, ascending by message and start.
func (p *parser) extend(ctx context.Context, m *Message, xs []*extension, rs []extensionRange) error {
	fields, err := p.fields.take(len(m.fields) + len(xs))
	if err != nil {
		return err
	}
	if err := p.spend(ctx, len(m.fields)+len(xs)*(1+bits.Len(uint(len(rs))))); err != nil {
		return err
	}
	fields = append(fields, m.fields...)
	for i, x := range xs {
		name := strings.Trim(x.field.name, "[]")
		if !inRanges(rs, m.id, x.field.number) {
			return fail(ReasonLink, "extension %s has the number %d, which message %s does not leave to extensions",
				Quote(name), x.field.number, Quote(m.name))
		}
		if i > 0 && xs[i-1].field.number == x.field.number {
			return fail(ReasonDuplicate, "the extensions %s and %s of message %s share the number %d",
				Quote(strings.Trim(xs[i-1].field.name, "[]")), Quote(name), Quote(m.name), x.field.number)
		}
		x.field.index = position(len(fields))
		fields = append(fields, x.field)
	}
	m.fields = fields
	return nil
}

// inRanges reports whether one of rs, ascending by message and start, holds
// the number n of a message.
func inRanges(rs []extensionRange, message, n int32) bool {
	i, found := slices.BinarySearchFunc(rs, extensionRange{message: message, start: n}, func(r, want extensionRange) int {
		return cmp.Or(cmp.Compare(r.message, want.message), cmp.Compare(r.start, want.start))
	})
	if found {
		return true
	}
	return i > 0 && rs[i-1].message == message && n < rs[i-1].end
}

// sortSteps returns the steps that sorting n values takes, whose comparisons
// read names of size bytes in all.
func sortSteps(n, size int) int { return (n + size) * bits.Len(uint(n)) }

// finish checks the numbers and the names of the fields of m and builds its
// lookup tables.
func (p *parser) finish(ctx context.Context, m *Message) error {
	if err := p.spend(ctx, 1+len(m.fields)); err != nil {
		return err
	}
	dense := true
	for i := range m.fields {
		f := &m.fields[i]
		dense = dense && f.number == f.index+1
		if f.Required() {
			m.required++
		}
	}
	if !dense {
		if err := p.indexNumbers(ctx, m); err != nil {
			return err
		}
	}
	return p.indexNames(ctx, m)
}

// indexNumbers builds byNumber.
func (p *parser) indexNumbers(ctx context.Context, m *Message) error {
	numbers, err := p.numbers.take(len(m.fields))
	if err != nil {
		return err
	}
	if err := p.spend(ctx, sortSteps(len(m.fields), 0)); err != nil {
		return err
	}
	for i := range m.fields {
		numbers = append(numbers, m.fields[i].index)
	}
	slices.SortFunc(numbers, func(a, b int32) int {
		return cmp.Or(cmp.Compare(m.fields[a].number, m.fields[b].number), cmp.Compare(a, b))
	})
	for i := 1; i < len(numbers); i++ {
		a, b := &m.fields[numbers[i-1]], &m.fields[numbers[i]]
		if a.number == b.number {
			return fail(ReasonDuplicate, "the fields %s and %s of message %s share the number %d",
				Quote(a.name), Quote(b.name), Quote(m.name), a.number)
		}
	}
	m.byNumber = numbers
	return nil
}

// indexNames builds byName: the JSON name of every field, and the name in the
// .proto file of every field whose name no JSON name takes. The names that
// the JSON name of another field takes are in hidden. Files with legacy names
// may give two fields one JSON name: the field declared first keeps it, and
// the other is written under its own name.
func (p *parser) indexNames(ctx context.Context, m *Message) error {
	n := len(m.fields)
	if cap(p.scratch) < 2*n {
		if err := p.charge(2*int64(n)*sizeOf[nameRef](), false); err != nil {
			return err
		}
		p.scratch = make([]nameRef, 0, 2*n)
	}
	size := 0
	own, json := p.scratch[:0:n], p.scratch[n:n:2*n]
	for i := range m.fields {
		f := &m.fields[i]
		own = append(own, nameRef{name: f.name, index: f.index})
		json = append(json, nameRef{name: f.json, index: f.index})
		size += len(f.name) + len(f.json)
	}
	// Both lists are sorted, and then merged twice.
	if err := p.spend(ctx, sortSteps(2*n, size)+2*(2*n+size)); err != nil {
		return err
	}
	sortNames(own)
	for i := 1; i < n; i++ {
		if own[i-1].name == own[i].name {
			return fail(ReasonDuplicate, "message %s declares the field %s twice", Quote(m.name), Quote(own[i].name))
		}
	}
	sortNames(json)
	json, err := p.settleNames(m, json)
	if err != nil {
		return err
	}
	var total, hidden int
	mergeNames(json, own, func(nameRef) { total++ }, func(nameRef) { hidden++ })
	names, err := p.names.take(total + hidden)
	if err != nil {
		return err
	}
	m.byName, m.hidden = names[:0:total], names[total:total:total+hidden]
	mergeNames(json, own, func(r nameRef) { m.byName = append(m.byName, r) }, func(r nameRef) { m.hidden = append(m.hidden, r) })
	return nil
}

// settleNames drops from json, which ascends by name and index, every use of
// a name after the first, and gives the fields that lose theirs their own
// name.
func (p *parser) settleNames(m *Message, json []nameRef) ([]nameRef, error) {
	lost := 0
	for i := 1; i < len(json); i++ {
		if json[i-1].name == json[i].name {
			lost++
		}
	}
	if lost == 0 {
		return json, nil
	}
	if err := p.charge(int64(lost)*4, false); err != nil {
		return nil, err
	}
	losers := make([]int32, 0, lost)
	kept := json[:0]
	for _, r := range json {
		if len(kept) > 0 && kept[len(kept)-1].name == r.name {
			losers = append(losers, r.index)
			continue
		}
		kept = append(kept, r)
	}
	for _, i := range losers {
		f := &m.fields[i]
		if find(kept, f.name) >= 0 {
			return nil, fail(ReasonLink, "the fields %s and %s of message %s share the JSON name %s",
				Quote(m.fields[find(kept, f.json)].name), Quote(f.name), Quote(m.name), Quote(f.json))
		}
		f.json = f.name
	}
	return kept, nil
}

// mergeNames calls yield for every name of json and of own in ascending
// order, both of which ascend. Of a name in both it takes that of json, and
// calls hide for that of own when it is the name of another field.
func mergeNames(json, own []nameRef, yield, hide func(nameRef)) {
	for len(json) > 0 || len(own) > 0 {
		switch {
		case len(own) == 0 || (len(json) > 0 && json[0].name < own[0].name):
			yield(json[0])
			json = json[1:]
		case len(json) > 0 && json[0].name == own[0].name:
			if json[0].index != own[0].index {
				hide(own[0])
			}
			own = own[1:]
		default:
			yield(own[0])
			own = own[1:]
		}
	}
}

// sortNames sorts refs by name, then by index.
func sortNames(refs []nameRef) {
	slices.SortFunc(refs, func(a, b nameRef) int {
		return cmp.Or(strings.Compare(a.name, b.name), cmp.Compare(a.index, b.index))
	})
}

// indexEnum sorts the names and the numbers of e. A number keeps the name
// that is declared first.
func (p *parser) indexEnum(ctx context.Context, e *Enum) error {
	size := 0
	for i := range e.byName {
		size += len(e.byName[i].name)
	}
	if err := p.spend(ctx, sortSteps(len(e.byName), size)+sortSteps(len(e.values), 0)); err != nil {
		return err
	}
	sortNames(e.byName)
	for i := 1; i < len(e.byName); i++ {
		if e.byName[i-1].name == e.byName[i].name {
			return fail(ReasonDuplicate, "enum %s declares the value %s twice", Quote(e.name), Quote(e.byName[i].name))
		}
	}
	slices.SortFunc(e.values, func(a, b enumValue) int {
		return cmp.Or(cmp.Compare(a.number, b.number), cmp.Compare(a.order, b.order))
	})
	e.values = slices.CompactFunc(e.values, func(a, b enumValue) bool { return a.number == b.number })
	return nil
}

// indexService sorts the names of the methods of s.
func (p *parser) indexService(ctx context.Context, s *Service) error {
	names, err := p.names.take(len(s.methods))
	if err != nil {
		return err
	}
	size := 0
	for i := range s.methods {
		names = append(names, nameRef{name: s.methods[i].name, index: position(i)})
		size += len(s.methods[i].name)
	}
	if err := p.spend(ctx, sortSteps(len(names), size)); err != nil {
		return err
	}
	sortNames(names)
	for i := 1; i < len(names); i++ {
		if names[i-1].name == names[i].name {
			return fail(ReasonDuplicate, "service %s declares the method %s twice", Quote(s.name), Quote(names[i].name))
		}
	}
	s.byName = names
	return nil
}

// checkMaps checks that the type of every map field of m has the two fields
// of a map entry.
func (p *parser) checkMaps(ctx context.Context, m *Message) error {
	if err := p.spend(ctx, 1+len(m.fields)); err != nil {
		return err
	}
	for i := range m.fields {
		if f := &m.fields[i]; f.Map() {
			if err := f.message.checkEntry(); err != nil {
				return err
			}
		}
	}
	return nil
}

// checkEntry checks that m is the entry type of a map.
func (m *Message) checkEntry() error {
	ok := len(m.fields) == 2 && m.fields[0].number == 1 && m.fields[1].number == 2 &&
		m.fields[0].name == "key" && m.fields[1].name == "value" && !m.fields[1].Extension() &&
		!m.fields[0].Repeated() && !m.fields[1].Repeated() &&
		m.fields[0].oneof < 0 && m.fields[1].oneof < 0 &&
		m.fields[0].flags&flagRequired == 0 && m.fields[1].flags&flagRequired == 0
	if !ok {
		return fail(ReasonLink, "map entry %s does not have the two fields key and value", Quote(m.name))
	}
	switch m.fields[0].kind {
	case protoreflect.FloatKind, protoreflect.DoubleKind, protoreflect.BytesKind, protoreflect.EnumKind,
		protoreflect.MessageKind, protoreflect.GroupKind:
		return fail(ReasonLink, "map entry %s has a key of a type that no map key has", Quote(m.name))
	default:
		return nil
	}
}
