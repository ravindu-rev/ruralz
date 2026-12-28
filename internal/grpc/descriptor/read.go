// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package descriptor

import (
	"bytes"
	"context"
	"errors"
	"strings"
	"unicode/utf8"

	"google.golang.org/protobuf/encoding/protowire"
	"google.golang.org/protobuf/reflect/protoreflect"

	"github.com/ravindu-rev/ruralz/internal/grpc/wire"
)

// The wire types the reader compares with. A record of a known number under
// another wire type is an unknown field, as it is to every protobuf reader.
const (
	varint    = protowire.VarintType
	delimited = protowire.BytesType
)

// buildHint says how to make a set that holds its imports.
const buildHint = "build the set with protoc --include_imports --descriptor_set_out=<file>, or with buf build --as-file-descriptor-set"

// Parse reads and links the binary FileDescriptorSet data under the limits l.
// A set it cannot use gives an [*Error] under [CodeUnusable], and a ctx that
// ends stops it with the error of ctx. The Set keeps no reference to data.
func Parse(ctx context.Context, data []byte, l Limits) (*Set, error) {
	set, _, err := parse(ctx, data, l)
	return set, err
}

// parse is [Parse]. It returns what the set cost as well, whether it can be
// used or not.
func parse(ctx context.Context, data []byte, l Limits) (*Set, *ledger, error) {
	l = l.or(DefaultLimits())
	g := newLedger(len(data), l)
	if len(data) > l.Bytes {
		return nil, g, fail(ReasonLimit, "the FileDescriptorSet has %d bytes, more than %d", len(data), l.Bytes)
	}
	p := newParser(l, g)
	err := p.split(ctx, data)
	if err == nil {
		err = p.checkImports(ctx)
	}
	if err == nil {
		err = p.readFiles(ctx)
	}
	if err == nil {
		err = p.link(ctx)
	}
	if err != nil {
		return nil, g, err
	}
	p.set.size = g.held + sizeOf[Set]()
	return p.set, g, nil
}

// parser holds what is known of a set while it is read.
type parser struct {
	*ledger
	limits Limits
	// The numbers that count against limits.
	importCount, messageCount, fieldCount, valueCount, methodCount, ruleCount int

	files   []file
	imports blocks[importRef]

	// What the set keeps.
	text     text
	messages blocks[Message]
	enums    blocks[Enum]
	services blocks[Service]
	fields   blocks[Field]
	oneofs   blocks[string]
	values   blocks[enumValue]
	methods  blocks[Method]
	rules    blocks[HTTPRule]
	names    blocks[nameRef]
	numbers  blocks[int32]

	// What the linker still has to settle.
	refs       blocks[typeRef]
	extensions blocks[extension]
	ranges     blocks[extensionRange]
	scratch    []nameRef
	path       []byte
	sees       visibility

	set *Set
}

// newParser returns a parser that charges g.
func newParser(l Limits, g *ledger) *parser {
	return &parser{
		ledger: g, limits: l, set: &Set{},
		imports:  blocks[importRef]{ledger: g},
		text:     text{ledger: g},
		messages: blocks[Message]{ledger: g, kept: true},
		enums:    blocks[Enum]{ledger: g, kept: true},
		services: blocks[Service]{ledger: g, kept: true},
		fields:   blocks[Field]{ledger: g, kept: true},
		oneofs:   blocks[string]{ledger: g, kept: true},
		values:   blocks[enumValue]{ledger: g, kept: true},
		methods:  blocks[Method]{ledger: g, kept: true},
		rules:    blocks[HTTPRule]{ledger: g, kept: true},
		names:    blocks[nameRef]{ledger: g, kept: true},
		numbers:  blocks[int32]{ledger: g, kept: true},

		refs:       blocks[typeRef]{ledger: g},
		extensions: blocks[extension]{ledger: g},
		ranges:     blocks[extensionRange]{ledger: g},
	}
}

// next reads the next record of r. The bytes of a group are read to find its
// end, and those of every other record are not.
func (p *parser) next(ctx context.Context, r *wire.Reader, rec *wire.Record) (bool, error) {
	ok, err := r.Next(rec)
	if err != nil || !ok {
		return ok, err
	}
	n := 1
	if rec.Type == protowire.StartGroupType {
		n += len(rec.Data)
	}
	return true, p.spend(ctx, n)
}

// file is a file of the set.
type file struct {
	name     string
	pkg      string
	body     []byte
	imports  []importRef
	edition  int32
	features features
}

// importRef is an import of a file.
type importRef struct {
	file   int32
	public bool
}

// place is where a declaration stands.
type place struct {
	file int32
	// prefix is the full name of the package, message or service around the
	// place.
	prefix   string
	features features
	// depth counts the messages around the place.
	depth int
}

// Field numbers of google.protobuf.FileDescriptorSet and FileDescriptorProto.
const (
	setFile         = 1
	fileName        = 1
	filePackage     = 2
	fileDependency  = 3
	fileMessage     = 4
	fileEnum        = 5
	fileService     = 6
	fileExtension   = 7
	fileOptions     = 8
	filePublic      = 10
	fileSyntax      = 12
	fileEdition     = 14
	optionsFeatures = 50
)

// split finds the files of the set and reads what each says about itself.
func (p *parser) split(ctx context.Context, data []byte) error {
	count := 0
	r := wire.NewReader(data)
	var rec wire.Record
	for {
		ok, err := p.next(ctx, &r, &rec)
		if errors.Is(err, wire.ErrMalformed) {
			// The files before the break say which one is the last.
			break
		}
		if err != nil {
			return err
		}
		if !ok {
			break
		}
		if rec.Number == setFile && rec.Type == delimited {
			count++
		}
	}
	if count > p.limits.Files {
		return fail(ReasonLimit, "the FileDescriptorSet holds more than %d files", p.limits.Files)
	}
	if err := p.charge(int64(count)*sizeOf[file](), false); err != nil {
		return err
	}
	p.files = make([]file, 0, count)
	r = wire.NewReader(data)
	for {
		ok, err := p.next(ctx, &r, &rec)
		switch {
		case errors.Is(err, wire.ErrMalformed) && len(p.files) == 0:
			return notASet(data)
		case errors.Is(err, wire.ErrMalformed):
			return fail(ReasonMalformed, "the FileDescriptorSet %s after file %s", broken(err), Quote(p.files[len(p.files)-1].name))
		case err != nil:
			return err
		case !ok && len(p.files) == 0:
			return notASet(data)
		case !ok:
			return nil
		}
		if rec.Number != setFile || rec.Type != delimited {
			continue
		}
		f, err := p.header(ctx, rec.Data)
		switch {
		case errors.Is(err, wire.ErrMalformed) && len(p.files) == 0:
			return notASet(data)
		case errors.Is(err, wire.ErrMalformed):
			return fail(ReasonMalformed, "file %d of the FileDescriptorSet %s", len(p.files)+1, broken(err))
		case err != nil:
			return err
		}
		p.files = append(p.files, f)
	}
}

// notASet returns the error of content without a single file.
func notASet(data []byte) error {
	const hint = "protoc --include_imports --descriptor_set_out=<file> writes one"
	what := "the content is no binary FileDescriptorSet"
	switch {
	case len(data) == 0:
		what = "the content is empty, not a binary FileDescriptorSet"
	case bytes.HasPrefix(data, []byte{0x1F, 0x8B}):
		what = "the content is compressed with gzip, not a binary FileDescriptorSet"
	}
	return failHint(ReasonNotASet, hint, "%s", what)
}

// broken says what is wrong with the bytes of a message.
func broken(err error) string {
	if errors.Is(err, wire.ErrTruncated) {
		return "breaks off"
	}
	return "is malformed"
}

// header reads the name, package, edition and features of a file and counts
// its imports.
func (p *parser) header(ctx context.Context, b []byte) (file, error) {
	f := file{body: b}
	var name, pkg, syntax []byte
	var edition int32
	imports := 0
	r := wire.NewReader(b)
	var rec wire.Record
	for {
		ok, err := p.next(ctx, &r, &rec)
		if err != nil {
			return file{}, err
		}
		if !ok {
			break
		}
		switch {
		case rec.Type == delimited && rec.Number == fileName:
			name = rec.Data
		case rec.Type == delimited && rec.Number == filePackage:
			pkg = rec.Data
		case rec.Type == delimited && rec.Number == fileDependency:
			imports++
		case rec.Type == delimited && rec.Number == fileSyntax:
			syntax = rec.Data
		case rec.Type == varint && rec.Number == fileEdition:
			edition = wire.Int32(rec.Value)
		}
	}
	if len(name) == 0 {
		return file{}, fail(ReasonLink, "file %d of the FileDescriptorSet has no name", len(p.files)+1)
	}
	if err := p.charge(int64(len(name)), false); err != nil {
		return file{}, err
	}
	f.name = string(name)
	if p.importCount += imports; p.importCount > p.limits.Imports {
		return file{}, fail(ReasonLimit, "the FileDescriptorSet holds more than %d imports", p.limits.Imports)
	}
	var err error
	if f.imports, err = p.imports.take(imports); err != nil {
		return file{}, err
	}
	switch {
	case len(syntax) == 0, string(syntax) == "proto2":
		f.edition = editionProto2
	case string(syntax) == "proto3":
		f.edition = editionProto3
	case string(syntax) == "editions":
		if edition < editionProto2 || edition > edition2024 {
			return file{}, fail(ReasonLink, "file %s uses the edition %d of protobuf, and only 2023 (1000) and 2024 (1001) are known",
				Quote(f.name), edition)
		}
		f.edition = edition
	default:
		return file{}, fail(ReasonLink, "file %s has the unknown syntax %s", Quote(f.name), quoteBytes(syntax))
	}
	if f.pkg, err = p.packageName(&f, pkg); err != nil {
		return file{}, err
	}
	f.features = defaults(f.edition)
	r = wire.NewReader(b)
	for {
		ok, err := p.next(ctx, &r, &rec)
		if err != nil || !ok {
			return f, err
		}
		if rec.Type == delimited && rec.Number == fileOptions {
			if err := p.mergeFeatures(ctx, &f.features, rec.Data, optionsFeatures); err != nil {
				return file{}, err
			}
		}
	}
}

// packageName returns the package b of f. A package is nothing but the start
// of the full names of its types: it is not declared, and nothing is kept
// for its parts.
func (p *parser) packageName(f *file, b []byte) (string, error) {
	if len(b) > maxName {
		return "", fail(ReasonLimit, "file %s declares the name %s of more than %d bytes", Quote(f.name), quoteBytes(b), maxName)
	}
	if err := p.charge(int64(len(b)), false); err != nil {
		return "", err
	}
	pkg := string(b)
	if pkg == "" {
		return "", nil
	}
	for part := range strings.SplitSeq(pkg, ".") {
		if !validName(part) {
			return "", fail(ReasonLink, "file %s has the package %s, which is no package name", Quote(f.name), Quote(pkg))
		}
	}
	return pkg, nil
}

// checkImports checks that every file has a name of its own and imports only
// files of the set, never itself through others.
func (p *parser) checkImports(ctx context.Context) error {
	index, err := table[int32](p.ledger, len(p.files), false)
	if err != nil {
		return err
	}
	for i := range p.files {
		name := p.files[i].name
		if err := p.spend(ctx, len(name)); err != nil {
			return err
		}
		if _, ok := index[name]; ok {
			return failHint(ReasonDuplicate, "build one set from all files at once",
				"file %s is in the FileDescriptorSet twice", Quote(name))
		}
		index[name] = position(i)
	}
	for i := range p.files {
		if err := p.readImports(ctx, &p.files[i], index); err != nil {
			return err
		}
	}
	return p.checkCycles(ctx)
}

// readImports looks up the imports of f, which split has read once, in the
// index of the files.
func (p *parser) readImports(ctx context.Context, f *file, index map[string]int32) error {
	r := wire.NewReader(f.body)
	var rec wire.Record
	for {
		ok, err := p.next(ctx, &r, &rec)
		if err != nil {
			return err
		}
		if !ok {
			break
		}
		if rec.Type != delimited || rec.Number != fileDependency {
			continue
		}
		if err := p.spend(ctx, len(rec.Data)); err != nil {
			return err
		}
		i, ok := index[string(rec.Data)]
		if !ok {
			return failHint(ReasonImport, buildHint, "file %s imports %s, which the FileDescriptorSet does not hold",
				Quote(f.name), quoteBytes(rec.Data))
		}
		f.imports = append(f.imports, importRef{file: i})
	}
	// public_dependency holds positions in the list of imports.
	r = wire.NewReader(f.body)
	for {
		ok, err := p.next(ctx, &r, &rec)
		if err != nil || !ok {
			return err
		}
		if rec.Number != filePublic {
			continue
		}
		if rec.Type == varint {
			f.public(rec.Value)
			continue
		}
		for b := rec.Data; rec.Type == delimited && len(b) > 0; {
			v, n := protowire.ConsumeVarint(b)
			if n < 0 {
				break
			}
			if err := p.spend(ctx, n); err != nil {
				return err
			}
			f.public(v)
			b = b[n:]
		}
	}
}

// public marks import i of f as public.
func (f *file) public(i uint64) {
	if i < uint64(len(f.imports)) {
		f.imports[i].public = true
	}
}

// checkCycles checks that no file imports itself, through others or not.
func (p *parser) checkCycles(ctx context.Context) error {
	// Each file waits on the stack for the files it imports. next is the
	// import to follow next, one past the end once the file is done.
	type visit struct {
		next  int32
		state uint8
	}
	const waiting, done = 1, 2
	if err := p.charge(int64(len(p.files))*(sizeOf[visit]()+4), false); err != nil {
		return err
	}
	visits := make([]visit, len(p.files))
	stack := make([]int32, 0, len(p.files))
	for i := range p.files {
		if visits[i].state != 0 {
			continue
		}
		stack = append(stack[:0], position(i))
		visits[i].state = waiting
		for len(stack) > 0 {
			if err := p.spend(ctx, 1); err != nil {
				return err
			}
			at := stack[len(stack)-1]
			f, v := &p.files[at], &visits[at]
			if int(v.next) == len(f.imports) {
				v.state = done
				stack = stack[:len(stack)-1]
				continue
			}
			to := f.imports[v.next].file
			v.next++
			switch visits[to].state {
			case waiting:
				if to == at {
					return fail(ReasonImport, "file %s imports itself", Quote(f.name))
				}
				return fail(ReasonImport, "file %s imports itself through %s", Quote(p.files[to].name), Quote(f.name))
			case done:
			default:
				visits[to].state = waiting
				stack = append(stack, to)
			}
		}
	}
	return nil
}

// readFiles reads the declarations of every file.
func (p *parser) readFiles(ctx context.Context) error {
	for i := range p.files {
		f := &p.files[i]
		err := p.fileBody(ctx, place{file: position(i), prefix: f.pkg, features: f.features}, f.body)
		if errors.Is(err, wire.ErrMalformed) {
			return fail(ReasonMalformed, "file %s of the FileDescriptorSet %s", Quote(f.name), broken(err))
		}
		if err != nil {
			return err
		}
	}
	return nil
}

// fileBody reads the messages, enums, services and extensions of a file.
func (p *parser) fileBody(ctx context.Context, at place, b []byte) error {
	r := wire.NewReader(b)
	var rec wire.Record
	for {
		ok, err := p.next(ctx, &r, &rec)
		if err != nil || !ok {
			return err
		}
		if rec.Type != delimited {
			continue
		}
		switch rec.Number {
		case fileMessage:
			err = p.readMessage(ctx, at, rec.Data)
		case fileEnum:
			err = p.readEnum(ctx, at, rec.Data)
		case fileService:
			err = p.readService(ctx, at, rec.Data)
		case fileExtension:
			err = p.readExtension(ctx, at, rec.Data)
		default:
		}
		if err != nil {
			return err
		}
	}
}

// Field numbers of google.protobuf.DescriptorProto, its extension ranges and
// MessageOptions.
const (
	messageName      = 1
	messageField     = 2
	messageNested    = 3
	messageEnum      = 4
	messageRange     = 5
	messageExtension = 6
	messageOptions   = 7
	messageOneof     = 8
	oneofName        = 1
	rangeStart       = 1
	rangeEnd         = 2
	optionMessageSet = 1
	optionMapEntry   = 7
	optionFeatures12 = 12
)

// readMessage reads a message type and what it declares.
func (p *parser) readMessage(ctx context.Context, at place, b []byte) error {
	if at.depth == p.limits.Nesting {
		return fail(ReasonLimit, "message %s declares messages more than %d levels deep", Quote(at.prefix), p.limits.Nesting)
	}
	if p.messageCount++; p.messageCount > p.limits.Messages {
		return fail(ReasonLimit, "the FileDescriptorSet holds more than %d message types", p.limits.Messages)
	}
	// The name and the options may follow what they apply to.
	var name []byte
	fields, oneofs := 0, 0
	m := Message{file: at.file, id: position(p.messages.n)}
	scope := at.features
	messageSet := false
	r := wire.NewReader(b)
	var rec wire.Record
	for {
		ok, err := p.next(ctx, &r, &rec)
		if err != nil {
			return err
		}
		if !ok {
			break
		}
		if rec.Type != delimited {
			continue
		}
		switch rec.Number {
		case messageName:
			name = rec.Data
		case messageField:
			fields++
		case messageOneof:
			oneofs++
		case messageOptions:
			if err := p.messageOption(ctx, rec.Data, &m, &messageSet, &scope); err != nil {
				return err
			}
		default:
		}
	}
	if err := p.countFields(fields + oneofs); err != nil {
		return err
	}
	if err := p.checkName(at, "message", name); err != nil {
		return err
	}
	if messageSet {
		return fail(ReasonLink, "message %s is a MessageSet, which has no JSON form", Quote(join(at.prefix, name)))
	}
	var err error
	if m.name, err = p.text.full(ctx, "", at.prefix, name, ""); err != nil {
		return err
	}
	if m.fields, err = p.fields.take(fields); err != nil {
		return err
	}
	if m.oneofs, err = p.oneofs.take(oneofs); err != nil {
		return err
	}
	kept, err := p.messages.add(m)
	if err != nil {
		return err
	}
	return p.messageBody(ctx, place{file: at.file, prefix: m.name, features: scope, depth: at.depth + 1}, kept, b)
}

// messageBody reads what the message m declares.
func (p *parser) messageBody(ctx context.Context, at place, m *Message, b []byte) error {
	r := wire.NewReader(b)
	var rec wire.Record
	for {
		ok, err := p.next(ctx, &r, &rec)
		if err != nil {
			return err
		}
		if !ok {
			break
		}
		if rec.Type != delimited {
			continue
		}
		switch rec.Number {
		case messageField:
			err = p.readField(ctx, at, m, rec.Data)
		case messageNested:
			err = p.readMessage(ctx, at, rec.Data)
		case messageEnum:
			err = p.readEnum(ctx, at, rec.Data)
		case messageRange:
			err = p.readRange(ctx, m, rec.Data)
		case messageExtension:
			err = p.readExtension(ctx, at, rec.Data)
		case messageOneof:
			err = p.readOneof(ctx, at, m, rec.Data)
		default:
		}
		if err != nil {
			return err
		}
	}
	for i := range m.fields {
		if f := &m.fields[i]; int(f.oneof) >= len(m.oneofs) {
			return fail(ReasonLink, "field %s belongs to a oneof that its message does not declare", Quote(m.name+"."+f.name))
		}
	}
	return nil
}

// messageOption reads the options of a message type.
func (p *parser) messageOption(ctx context.Context, b []byte, m *Message, messageSet *bool, f *features) error {
	r := wire.NewReader(b)
	var rec wire.Record
	for {
		ok, err := p.next(ctx, &r, &rec)
		if err != nil || !ok {
			return err
		}
		switch {
		case rec.Type == varint && rec.Number == optionMessageSet:
			*messageSet = rec.Value != 0
		case rec.Type == varint && rec.Number == optionMapEntry:
			m.mapEntry = rec.Value != 0
		case rec.Type == delimited && rec.Number == optionFeatures12:
			if err := p.mergeFeatureSet(ctx, f, rec.Data); err != nil {
				return err
			}
		}
	}
}

// readOneof reads the name of a oneof.
func (p *parser) readOneof(ctx context.Context, at place, m *Message, b []byte) error {
	var name []byte
	r := wire.NewReader(b)
	var rec wire.Record
	for {
		ok, err := p.next(ctx, &r, &rec)
		if err != nil {
			return err
		}
		if !ok {
			break
		}
		if rec.Type == delimited && rec.Number == oneofName {
			name = rec.Data
		}
	}
	if err := p.checkName(at, "oneof", name); err != nil {
		return err
	}
	own, err := p.text.copy(ctx, name)
	if err != nil {
		return err
	}
	m.oneofs = append(m.oneofs, own)
	return nil
}

// readRange reads an extension range of m.
func (p *parser) readRange(ctx context.Context, m *Message, b []byte) error {
	var start, end int32
	r := wire.NewReader(b)
	var rec wire.Record
	for {
		ok, err := p.next(ctx, &r, &rec)
		if err != nil {
			return err
		}
		if !ok {
			break
		}
		switch {
		case rec.Type == varint && rec.Number == rangeStart:
			start = wire.Int32(rec.Value)
		case rec.Type == varint && rec.Number == rangeEnd:
			end = wire.Int32(rec.Value)
		}
	}
	if err := p.countFields(1); err != nil {
		return err
	}
	if start < 1 || end <= start {
		return fail(ReasonLink, "message %s declares an extension range that holds no field number", Quote(m.name))
	}
	_, err := p.ranges.add(extensionRange{message: m.id, start: start, end: end})
	return err
}

// Field numbers of google.protobuf.FieldDescriptorProto and FieldOptions.
const (
	fieldName        = 1
	fieldExtendee    = 2
	fieldNumber      = 3
	fieldLabel       = 4
	fieldType        = 5
	fieldTypeName    = 6
	fieldOptions     = 8
	fieldOneof       = 9
	fieldJSONName    = 10
	optionPacked     = 2
	optionFeatures21 = 21
)

// rawField is a field as its descriptor states it.
type rawField struct {
	name, json, typeName, extendee []byte
	number, oneof                  int32
	label, kind                    int32
	features                       features
}

// field reads the descriptor of a field or an extension, declared where the
// features f hold.
func (p *parser) field(ctx context.Context, b []byte, f features) (rawField, error) {
	v := rawField{oneof: -1, label: int32(protoreflect.Optional), features: f}
	r := wire.NewReader(b)
	var rec wire.Record
	for {
		ok, err := p.next(ctx, &r, &rec)
		if err != nil || !ok {
			return v, err
		}
		switch {
		case rec.Type == delimited && rec.Number == fieldName:
			v.name = rec.Data
		case rec.Type == delimited && rec.Number == fieldExtendee:
			v.extendee = rec.Data
		case rec.Type == varint && rec.Number == fieldNumber:
			v.number = wire.Int32(rec.Value)
		case rec.Type == varint && rec.Number == fieldLabel:
			v.label = wire.Int32(rec.Value)
		case rec.Type == varint && rec.Number == fieldType:
			v.kind = wire.Int32(rec.Value)
		case rec.Type == delimited && rec.Number == fieldTypeName:
			v.typeName = rec.Data
		case rec.Type == varint && rec.Number == fieldOneof:
			v.oneof = wire.Int32(rec.Value)
		case rec.Type == delimited && rec.Number == fieldJSONName:
			v.json = rec.Data
		case rec.Type == delimited && rec.Number == fieldOptions:
			if err := p.fieldOption(ctx, rec.Data, &v.features); err != nil {
				return v, err
			}
		}
	}
}

// fieldOption reads the options of a field: its features, and packed, which
// outranks them.
func (p *parser) fieldOption(ctx context.Context, b []byte, f *features) error {
	if err := p.mergeFeatures(ctx, f, b, optionFeatures21); err != nil {
		return err
	}
	r := wire.NewReader(b)
	var rec wire.Record
	for {
		ok, err := p.next(ctx, &r, &rec)
		if err != nil || !ok {
			return err
		}
		if rec.Type == varint && rec.Number == optionPacked {
			f.packed = rec.Value != 0
		}
	}
}

// readField reads a field of m.
func (p *parser) readField(ctx context.Context, at place, m *Message, b []byte) error {
	raw, err := p.field(ctx, b, at.features)
	if err != nil {
		return err
	}
	if err := p.checkName(at, "field", raw.name); err != nil {
		return err
	}
	f, err := p.compile(at, "field", &raw)
	if err != nil {
		return err
	}
	if len(raw.extendee) > 0 {
		return fail(ReasonLink, "field %s of a message names a type it extends", Quote(join(at.prefix, raw.name)))
	}
	if f.name, err = p.text.copy(ctx, raw.name); err != nil {
		return err
	}
	if f.json, err = p.jsonName(ctx, at, f.name, raw.json); err != nil {
		return err
	}
	f.index = position(len(m.fields))
	m.fields = append(m.fields, f)
	if f.kind != 0 && !named(f.kind) {
		return nil
	}
	_, err = p.refs.add(typeRef{
		field: &m.fields[f.index], owner: m, name: raw.typeName, scope: m.name, file: at.file, delimited: raw.features.delimited,
	})
	return err
}

// jsonName returns the JSON name of the field name: json, or the
// lowerCamelCase form of the name.
func (p *parser) jsonName(ctx context.Context, at place, name string, json []byte) (string, error) {
	switch {
	case string(json) == name:
		return name, nil
	case len(json) > maxName || !utf8.Valid(json):
		return "", fail(ReasonLink, "field %s has a json_name that is no text of at most %d bytes", Quote(join(at.prefix, name)), maxName)
	case len(json) > 0:
		return p.text.copy(ctx, json)
	case !strings.Contains(name, "_"):
		return name, nil
	}
	if err := p.charge(int64(len(name)), false); err != nil {
		return "", err
	}
	return p.text.copy(ctx, camelCase(name))
}

// readExtension reads an extension. It becomes a field of the message it
// extends once all types are known.
func (p *parser) readExtension(ctx context.Context, at place, b []byte) error {
	if err := p.countFields(1); err != nil {
		return err
	}
	raw, err := p.field(ctx, b, at.features)
	if err != nil {
		return err
	}
	if err := p.checkName(at, "extension", raw.name); err != nil {
		return err
	}
	f, err := p.compile(at, "extension", &raw)
	if err != nil {
		return err
	}
	switch {
	case f.oneof >= 0:
		return fail(ReasonLink, "extension %s belongs to a oneof", Quote(join(at.prefix, raw.name)))
	case f.Required():
		return fail(ReasonLink, "extension %s is required", Quote(join(at.prefix, raw.name)))
	case len(raw.extendee) > maxName+1:
		return p.longType(at, "extension", &raw)
	}
	if f.name, err = p.text.full(ctx, "[", at.prefix, raw.name, "]"); err != nil {
		return err
	}
	f.json = f.name
	f.flags |= flagExtension
	x, err := p.extensions.add(extension{field: f, extendee: raw.extendee, scope: at.prefix, file: at.file})
	if err != nil || (f.kind != 0 && !named(f.kind)) {
		return err
	}
	_, err = p.refs.add(typeRef{
		field: &x.field, name: raw.typeName, scope: at.prefix, file: at.file, delimited: raw.features.delimited,
	})
	return err
}

// maxNumber is the largest field number. The numbers from 19000 to 19999,
// which protoc keeps for protobuf itself, are fields on the wire as any other.
const maxNumber = 1<<29 - 1

// compile checks what a field's descriptor says and turns it into a Field
// that lacks its names, and its type when that has a name.
func (p *parser) compile(at place, what string, raw *rawField) (Field, error) {
	f := Field{number: raw.number, oneof: raw.oneof}
	wrong := func(format string, args ...any) (Field, error) {
		return Field{}, fail(ReasonLink, "%s %s "+format, append([]any{what, Quote(join(at.prefix, raw.name))}, args...)...)
	}
	if raw.number < 1 || raw.number > maxNumber {
		return wrong("has the number %d, which no field can have", raw.number)
	}
	if raw.oneof < -1 {
		return wrong("belongs to a oneof that its message does not declare")
	}
	switch raw.label {
	case int32(protoreflect.Optional):
		if raw.features.required {
			f.flags |= flagRequired
		}
	case int32(protoreflect.Required):
		f.flags |= flagRequired
	case int32(protoreflect.Repeated):
		f.flags |= flagRepeated
	default:
		return wrong("has the unknown label %d", raw.label)
	}
	if f.Required() && p.files[at.file].edition == editionProto3 {
		return wrong("is required, which proto3 does not have")
	}
	if f.oneof >= 0 && f.flags&(flagRepeated|flagRequired) != 0 {
		return wrong("of a oneof is repeated or required")
	}
	known := kinds()
	if raw.kind < 0 || int(raw.kind) >= len(known) {
		return wrong("has the unknown type %d", raw.kind)
	}
	f.kind = known[raw.kind]
	if len(raw.typeName) > maxName+1 {
		return Field{}, p.longType(at, what, raw)
	}
	if raw.features.packed {
		f.flags |= flagPacked
	}
	if raw.features.presence {
		f.flags |= flagPresence
	}
	if f.kind != 0 && !named(f.kind) {
		if len(raw.typeName) > 0 {
			return wrong("is a scalar that names the type %s", quoteBytes(bytes.TrimPrefix(raw.typeName, []byte("."))))
		}
		f.settle(what == "extension")
	}
	return f, nil
}

// longType is the error of a field whose type, or the type it extends, has a
// name that no type can have.
func (p *parser) longType(at place, what string, raw *rawField) error {
	return fail(ReasonLimit, "%s %s in file %s names a type of more than %d bytes",
		what, Quote(join(at.prefix, raw.name)), Quote(p.files[at.file].name), maxName)
}

// settle fixes the properties of a field that depend on its type.
func (f *Field) settle(extension bool) {
	if extension || f.oneof >= 0 || f.message != nil {
		f.flags |= flagPresence
	}
	if f.Repeated() {
		f.flags &^= flagPresence
	}
	if !f.Repeated() || !packable(f.kind) {
		f.flags &^= flagPacked
	}
}

// named reports whether a type of the kind has a name.
func named(k protoreflect.Kind) bool {
	return k == protoreflect.MessageKind || k == protoreflect.GroupKind || k == protoreflect.EnumKind
}

// packable reports whether a list of the kind can be packed.
func packable(k protoreflect.Kind) bool {
	switch k {
	case protoreflect.StringKind, protoreflect.BytesKind, protoreflect.MessageKind, protoreflect.GroupKind:
		return false
	default:
		return true
	}
}

// kinds returns the kinds by their number in FieldDescriptorProto.Type. 0 is
// a type that is not set.
func kinds() [19]protoreflect.Kind {
	return [...]protoreflect.Kind{
		0,
		protoreflect.DoubleKind, protoreflect.FloatKind, protoreflect.Int64Kind, protoreflect.Uint64Kind,
		protoreflect.Int32Kind, protoreflect.Fixed64Kind, protoreflect.Fixed32Kind, protoreflect.BoolKind,
		protoreflect.StringKind, protoreflect.GroupKind, protoreflect.MessageKind, protoreflect.BytesKind,
		protoreflect.Uint32Kind, protoreflect.EnumKind, protoreflect.Sfixed32Kind, protoreflect.Sfixed64Kind,
		protoreflect.Sint32Kind, protoreflect.Sint64Kind,
	}
}

// position returns an index into something that Limits keeps far below 2^31
// entries.
func position(i int) int32 {
	return int32(i) //nolint:gosec // G115: Limits bounds every list.
}

// Field numbers of google.protobuf.EnumDescriptorProto, EnumOptions and
// EnumValueDescriptorProto.
const (
	enumName        = 1
	enumValueNumber = 2
	enumOptions     = 3
	optionFeatures7 = 7
	valueName       = 1
	valueNumber     = 2
)

// readEnum reads an enum.
func (p *parser) readEnum(ctx context.Context, at place, b []byte) error {
	var name []byte
	values := 0
	f := at.features
	r := wire.NewReader(b)
	var rec wire.Record
	for {
		ok, err := p.next(ctx, &r, &rec)
		if err != nil {
			return err
		}
		if !ok {
			break
		}
		if rec.Type != delimited {
			continue
		}
		switch rec.Number {
		case enumName:
			name = rec.Data
		case enumValueNumber:
			values++
		case enumOptions:
			if err := p.mergeFeatures(ctx, &f, rec.Data, optionFeatures7); err != nil {
				return err
			}
		default:
		}
	}
	if p.valueCount += values + 1; p.valueCount > p.limits.EnumValues {
		return fail(ReasonLimit, "the FileDescriptorSet holds more than %d enums and enum values", p.limits.EnumValues)
	}
	if err := p.checkName(at, "enum", name); err != nil {
		return err
	}
	e := Enum{file: at.file}
	var err error
	if e.name, err = p.text.full(ctx, "", at.prefix, name, ""); err != nil {
		return err
	}
	e.null = e.name == nullValue
	if values == 0 {
		return fail(ReasonLink, "enum %s has no value", Quote(e.name))
	}
	if e.values, err = p.values.take(values); err != nil {
		return err
	}
	if e.byName, err = p.names.take(values); err != nil {
		return err
	}
	r = wire.NewReader(b)
	for {
		ok, err := p.next(ctx, &r, &rec)
		if err != nil {
			return err
		}
		if !ok {
			break
		}
		if rec.Number != enumValueNumber || rec.Type != delimited {
			continue
		}
		v, err := p.readValue(ctx, at, rec.Data)
		if err != nil {
			return err
		}
		v.order = position(len(e.values))
		e.values = append(e.values, v)
		e.byName = append(e.byName, nameRef{name: v.name, index: v.number})
	}
	if f.open && e.values[0].number != 0 {
		return fail(ReasonLink, "enum %s is open, and its first value is not 0", Quote(e.name))
	}
	if err := p.indexEnum(ctx, &e); err != nil {
		return err
	}
	_, err = p.enums.add(e)
	return err
}

// readValue reads a value of an enum that is declared at at.
func (p *parser) readValue(ctx context.Context, at place, b []byte) (enumValue, error) {
	var name []byte
	var v enumValue
	numbered := false
	r := wire.NewReader(b)
	var rec wire.Record
	for {
		ok, err := p.next(ctx, &r, &rec)
		if err != nil {
			return v, err
		}
		if !ok {
			break
		}
		switch {
		case rec.Type == delimited && rec.Number == valueName:
			name = rec.Data
		case rec.Type == varint && rec.Number == valueNumber:
			v.number, numbered = wire.Int32(rec.Value), true
		}
	}
	if err := p.checkName(at, "enum value", name); err != nil {
		return v, err
	}
	if !numbered {
		return v, fail(ReasonLink, "enum value %s has no number", Quote(join(at.prefix, name)))
	}
	var err error
	v.name, err = p.text.copy(ctx, name)
	return v, err
}

// Field numbers of google.protobuf.ServiceDescriptorProto,
// MethodDescriptorProto and MethodOptions.
const (
	serviceName       = 1
	serviceMethod     = 2
	methodName        = 1
	methodInput       = 2
	methodOutput      = 3
	methodOptions     = 4
	methodClient      = 5
	methodServer      = 6
	optionIdempotency = 34
	// optionHTTP is the extension google.api.http.
	optionHTTP = 72295728
)

// readService reads a service and its methods.
func (p *parser) readService(ctx context.Context, at place, b []byte) error {
	var name []byte
	methods := 0
	r := wire.NewReader(b)
	var rec wire.Record
	for {
		ok, err := p.next(ctx, &r, &rec)
		if err != nil {
			return err
		}
		if !ok {
			break
		}
		if rec.Type != delimited {
			continue
		}
		switch rec.Number {
		case serviceName:
			name = rec.Data
		case serviceMethod:
			methods++
		default:
		}
	}
	if p.methodCount += methods + 1; p.methodCount > p.limits.Methods {
		return fail(ReasonLimit, "the FileDescriptorSet holds more than %d services and methods", p.limits.Methods)
	}
	if err := p.checkName(at, "service", name); err != nil {
		return err
	}
	full, err := p.text.full(ctx, "", at.prefix, name, "")
	if err != nil {
		return err
	}
	s, err := p.services.add(Service{name: full, file: at.file})
	if err != nil {
		return err
	}
	if s.methods, err = p.methods.take(methods); err != nil {
		return err
	}
	inner := place{file: at.file, prefix: full}
	r = wire.NewReader(b)
	for {
		ok, err := p.next(ctx, &r, &rec)
		if err != nil {
			return err
		}
		if !ok {
			return p.indexService(ctx, s)
		}
		if rec.Number != serviceMethod || rec.Type != delimited {
			continue
		}
		if err := p.readMethod(ctx, inner, s, rec.Data); err != nil {
			return err
		}
	}
}

// readMethod reads a method of s.
func (p *parser) readMethod(ctx context.Context, at place, s *Service, b []byte) error {
	var name, input, output []byte
	var a annotation
	client, server := false, false
	m := Method{service: s}
	r := wire.NewReader(b)
	var rec wire.Record
	for {
		ok, err := p.next(ctx, &r, &rec)
		if err != nil {
			return err
		}
		if !ok {
			break
		}
		switch {
		case rec.Type == delimited && rec.Number == methodName:
			name = rec.Data
		case rec.Type == delimited && rec.Number == methodInput:
			input = rec.Data
		case rec.Type == delimited && rec.Number == methodOutput:
			output = rec.Data
		case rec.Type == varint && rec.Number == methodClient:
			client = rec.Value != 0
		case rec.Type == varint && rec.Number == methodServer:
			server = rec.Value != 0
		case rec.Type == delimited && rec.Number == methodOptions:
			if err := p.methodOption(ctx, rec.Data, &m, &a); err != nil {
				return err
			}
		}
	}
	if err := p.checkName(at, "method", name); err != nil {
		return err
	}
	if len(input) > maxName+1 || len(output) > maxName+1 {
		return fail(ReasonLimit, "method %s in file %s names a type of more than %d bytes",
			Quote(join(at.prefix, name)), Quote(p.files[at.file].name), maxName)
	}
	var err error
	if m.name, err = p.text.copy(ctx, name); err != nil {
		return err
	}
	switch {
	case client && server:
		m.kind = Bidirectional
	case client:
		m.kind = ClientStream
	case server:
		m.kind = ServerStream
	default:
		m.kind = Unary
	}
	if a.parts > 0 {
		m.rule, err = p.readAnnotation(ctx, &a, b)
		if errors.Is(err, wire.ErrMalformed) {
			return fail(ReasonMalformed, "method %s has a google.api.http annotation that is no HttpRule", Quote(join(at.prefix, name)))
		}
		if err != nil {
			return err
		}
	}
	s.methods = append(s.methods, m)
	kept := &s.methods[len(s.methods)-1]
	if _, err := p.refs.add(typeRef{method: kept, input: true, name: input, scope: at.prefix, file: at.file}); err != nil {
		return err
	}
	_, err = p.refs.add(typeRef{method: kept, name: output, scope: at.prefix, file: at.file})
	return err
}

// annotation is a google.api.http extension of a method, which may come in
// parts: protobuf merges a message in parts by reading them as one.
type annotation struct {
	first        []byte
	parts, bytes int
}

// methodOption reads the options of a method.
func (p *parser) methodOption(ctx context.Context, b []byte, m *Method, a *annotation) error {
	r := wire.NewReader(b)
	var rec wire.Record
	for {
		ok, err := p.next(ctx, &r, &rec)
		if err != nil || !ok {
			return err
		}
		switch {
		case rec.Type == varint && rec.Number == optionIdempotency:
			switch rec.Value {
			case uint64(NoSideEffects):
				m.idempotency = NoSideEffects
			case uint64(Idempotent):
				m.idempotency = Idempotent
			default:
				m.idempotency = IdempotencyUnknown
			}
		case rec.Type == delimited && rec.Number == optionHTTP:
			if a.parts == 0 {
				a.first = rec.Data
			}
			a.parts++
			a.bytes += len(rec.Data)
		}
	}
}

// readAnnotation reads the rule a of the method whose descriptor is method.
func (p *parser) readAnnotation(ctx context.Context, a *annotation, method []byte) (*HTTPRule, error) {
	b := a.first
	if a.parts > 1 {
		var err error
		if b, err = p.joinAnnotation(ctx, a, method); err != nil {
			return nil, err
		}
	}
	p.ruleCount++
	h, err := p.readRule(ctx, b, false)
	if err != nil {
		return nil, err
	}
	return p.rules.add(h)
}

// joinAnnotation joins the parts of the rule a.
func (p *parser) joinAnnotation(ctx context.Context, a *annotation, method []byte) ([]byte, error) {
	if err := p.charge(int64(a.bytes), false); err != nil {
		return nil, err
	}
	whole := make([]byte, 0, a.bytes)
	r := wire.NewReader(method)
	var rec wire.Record
	for {
		ok, err := p.next(ctx, &r, &rec)
		if err != nil || !ok {
			return whole, err
		}
		if rec.Type != delimited || rec.Number != methodOptions {
			continue
		}
		options := wire.NewReader(rec.Data)
		for {
			ok, err := p.next(ctx, &options, &rec)
			if err != nil {
				return nil, err
			}
			if !ok {
				break
			}
			if rec.Type == delimited && rec.Number == optionHTTP {
				if err := p.spend(ctx, len(rec.Data)); err != nil {
					return nil, err
				}
				whole = append(whole, rec.Data...)
			}
		}
	}
}

// Field numbers of google.api.HttpRule and CustomHttpPattern.
const (
	ruleGet          = 2
	rulePut          = 3
	rulePost         = 4
	ruleDelete       = 5
	rulePatch        = 6
	ruleBody         = 7
	ruleCustom       = 8
	ruleAdditional   = 11
	ruleResponseBody = 12
	customKind       = 1
	customPath       = 2
)

// readRule reads an HttpRule, or one of its additional_bindings. The caller
// has counted it.
func (p *parser) readRule(ctx context.Context, b []byte, additional bool) (HTTPRule, error) {
	var h HTTPRule
	var method, path, body, response []byte
	// verb is the method of the pattern when no custom pattern holds it.
	verb := ""
	custom, more := false, 0
	r := wire.NewReader(b)
	var rec wire.Record
	for {
		ok, err := p.next(ctx, &r, &rec)
		if err != nil {
			return h, err
		}
		if !ok {
			break
		}
		if rec.Type != delimited {
			continue
		}
		switch rec.Number {
		case ruleGet, rulePut, rulePost, ruleDelete, rulePatch:
			verb, path, custom = patternMethod(rec.Number), rec.Data, false
		case ruleCustom:
			if !custom {
				verb, method, path, custom = "", nil, nil, true
			}
			if method, path, err = p.readCustom(ctx, rec.Data, method, path); err != nil {
				return h, err
			}
		case ruleBody:
			body = rec.Data
		case ruleResponseBody:
			response = rec.Data
		case ruleAdditional:
			more++
		default:
		}
	}
	h.Method = verb
	for _, v := range []struct {
		to   *string
		from []byte
	}{{&h.Path, path}, {&h.Body, body}, {&h.ResponseBody, response}, {&h.Method, method}} {
		if v.to == &h.Method && !custom {
			continue
		}
		s, err := p.text.copy(ctx, v.from)
		if err != nil {
			return h, err
		}
		*v.to = s
	}
	if additional || more == 0 {
		h.Nested = more > 0
		return h, nil
	}
	if p.ruleCount += more; p.ruleCount > p.limits.Rules {
		return h, fail(ReasonLimit, "the FileDescriptorSet holds more than %d HTTP bindings", p.limits.Rules)
	}
	var err error
	if h.Additional, err = p.rules.take(more); err != nil {
		return h, err
	}
	r = wire.NewReader(b)
	for {
		ok, err := p.next(ctx, &r, &rec)
		if err != nil || !ok {
			return h, err
		}
		if rec.Type == delimited && rec.Number == ruleAdditional {
			a, err := p.readRule(ctx, rec.Data, true)
			if err != nil {
				return h, err
			}
			h.Additional = append(h.Additional, a)
		}
	}
}

// patternMethod returns the HTTP method of a field of HttpRule.pattern.
func patternMethod(n protowire.Number) string {
	switch n {
	case ruleGet:
		return "GET"
	case rulePut:
		return "PUT"
	case rulePost:
		return "POST"
	case ruleDelete:
		return "DELETE"
	default:
		return "PATCH"
	}
}

// readCustom reads the method and the path template of a custom pattern over
// those that an earlier part of it set.
func (p *parser) readCustom(ctx context.Context, b, method, path []byte) (kind, template []byte, err error) {
	r := wire.NewReader(b)
	var rec wire.Record
	for {
		ok, err := p.next(ctx, &r, &rec)
		if err != nil || !ok {
			return method, path, err
		}
		switch {
		case rec.Type == delimited && rec.Number == customKind:
			method = rec.Data
		case rec.Type == delimited && rec.Number == customPath:
			path = rec.Data
		}
	}
}

// countFields counts n fields, extensions, extension ranges and oneofs.
func (p *parser) countFields(n int) error {
	if p.fieldCount += n; p.fieldCount > p.limits.Fields {
		return fail(ReasonLimit, "the FileDescriptorSet holds more than %d fields, oneofs and extensions", p.limits.Fields)
	}
	return nil
}

// checkName checks the name of the kind of thing that is declared at at.
func (p *parser) checkName(at place, kind string, name []byte) error {
	long := len(at.prefix)+1+len(name) > maxName
	if !long && validName(name) {
		return nil
	}
	file := Quote(p.files[at.file].name)
	switch {
	case len(name) == 0 && at.prefix == "":
		return fail(ReasonLink, "file %s declares %s without a name", file, article(kind))
	case len(name) == 0:
		return fail(ReasonLink, "file %s declares %s without a name in %s", file, article(kind), Quote(at.prefix))
	case long:
		return fail(ReasonLimit, "file %s declares %s in %s under the name %s, more than %d bytes in full",
			file, article(kind), Quote(at.prefix), quoteBytes(name), maxName)
	default:
		return fail(ReasonLink, "file %s declares %s under the name %s, which is no identifier", file, article(kind), quoteBytes(name))
	}
}

// article returns kind with its article.
func article(kind string) string {
	switch kind[0] {
	case 'a', 'e', 'i', 'o', 'u':
		return "an " + kind
	default:
		return "a " + kind
	}
}

// join returns the full name of a name in a scope, for a message.
func join[T string | []byte](scope string, name T) string {
	if scope == "" {
		return string(name)
	}
	return scope + "." + string(name)
}

// validName reports whether s is an identifier of the protobuf language.
func validName[T string | []byte](s T) bool {
	if len(s) == 0 {
		return false
	}
	for i := range len(s) {
		c := s[i]
		letter := 'a' <= c && c <= 'z' || 'A' <= c && c <= 'Z' || c == '_'
		if !letter && (i == 0 || c < '0' || c > '9') {
			return false
		}
	}
	return true
}

// camelCase returns the lowerCamelCase form that protobuf gives a field name
// in JSON: underscores go, and a lower-case letter after one is raised.
func camelCase(s string) []byte {
	b := make([]byte, 0, len(s))
	raise := false
	for i := range len(s) {
		c := s[i]
		if c != '_' {
			if raise && 'a' <= c && c <= 'z' {
				c -= 'a' - 'A'
			}
			b = append(b, c)
		}
		raise = c == '_'
	}
	return b
}
