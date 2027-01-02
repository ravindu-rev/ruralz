// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package descriptor

import (
	"cmp"
	"iter"
	"slices"
	"strconv"
	"strings"

	"google.golang.org/protobuf/reflect/protoreflect"
)

// Set is a linked descriptor set.
type Set struct {
	services []*Service
	messages map[string]*Message
	enums    map[string]*Enum
	byName   map[string]*Service
	size     int64
}

// Services yields the services in the order the set declares them.
func (s *Set) Services() iter.Seq[*Service] {
	return func(yield func(*Service) bool) {
		for _, v := range s.services {
			if !yield(v) {
				return
			}
		}
	}
}

// Methods yields the methods of every service, in the order the set declares
// them.
func (s *Set) Methods() iter.Seq[*Method] {
	return func(yield func(*Method) bool) {
		for _, v := range s.services {
			for i := range v.methods {
				if !yield(&v.methods[i]) {
					return
				}
			}
		}
	}
}

// Service returns the service of a full name such as
// "shop.cart.v1.CartService", or nil.
func (s *Set) Service(name string) *Service { return s.byName[name] }

// Method returns the method of a service's full name and its own name, or
// nil.
func (s *Set) Method(service, method string) *Method {
	if v := s.byName[service]; v != nil {
		return v.Method(method)
	}
	return nil
}

// MethodAt returns the method that gRPC calls at the request path
// "/<service>/<method>", or nil.
func (s *Set) MethodAt(path string) *Method {
	rest, ok := strings.CutPrefix(path, "/")
	if !ok {
		return nil
	}
	service, method, ok := strings.Cut(rest, "/")
	if !ok {
		return nil
	}
	return s.Method(service, method)
}

// Message returns the message type of a full name, or nil. A map's entry
// type is one of the set's message types.
func (s *Set) Message(name string) *Message { return s.messages[name] }

// MessageNamed is Message for a name that somebody else wrote, of any length, which
// it does not copy.
func (s *Set) MessageNamed(name []byte) *Message { return s.messages[string(name)] }

// Enum returns the enum of a full name, or nil.
func (s *Set) Enum(name string) *Enum { return s.enums[name] }

// Size returns the memory in bytes that the set holds. It is at least what
// the garbage collector would free with the set.
func (s *Set) Size() int64 { return s.size }

// Service is a gRPC service.
type Service struct {
	name    string
	methods []Method
	byName  []nameRef
	// file is the file that declares the service.
	file int32
}

// Name returns the full name, such as "shop.cart.v1.CartService".
func (s *Service) Name() string { return s.name }

// Methods yields the methods in the order the service declares them.
func (s *Service) Methods() iter.Seq[*Method] {
	return func(yield func(*Method) bool) {
		for i := range s.methods {
			if !yield(&s.methods[i]) {
				return
			}
		}
	}
}

// Len returns the number of methods.
func (s *Service) Len() int { return len(s.methods) }

// Method returns the method of a name, or nil.
func (s *Service) Method(name string) *Method {
	if i := find(s.byName, name); i >= 0 {
		return &s.methods[i]
	}
	return nil
}

// Kind says how many messages each side of a call sends.
type Kind uint8

// The kinds of a [Method].
const (
	// Unary is one request message and one response message.
	Unary Kind = iota
	// ClientStream is any number of request messages and one response message.
	ClientStream
	// ServerStream is one request message and any number of response messages.
	ServerStream
	// Bidirectional is any number of messages both ways.
	Bidirectional
)

// String returns the name of the kind as messages write it.
func (k Kind) String() string {
	switch k {
	case Unary:
		return "unary"
	case ClientStream:
		return "client streaming"
	case ServerStream:
		return "server streaming"
	case Bidirectional:
		return "bidirectional streaming"
	default:
		return "kind " + strconv.Itoa(int(k))
	}
}

// Idempotency is a method's idempotency_level option.
type Idempotency uint8

// The idempotency levels.
const (
	// IdempotencyUnknown is a method that does not say, or that sets a level
	// this package does not know.
	IdempotencyUnknown Idempotency = iota
	// NoSideEffects is a method that reads only (NO_SIDE_EFFECTS).
	NoSideEffects
	// Idempotent is a method that may run again without another effect
	// (IDEMPOTENT).
	Idempotent
)

// String returns the name of the option's value.
func (i Idempotency) String() string {
	switch i {
	case IdempotencyUnknown:
		return "IDEMPOTENCY_UNKNOWN"
	case NoSideEffects:
		return "NO_SIDE_EFFECTS"
	case Idempotent:
		return "IDEMPOTENT"
	default:
		return "level " + strconv.Itoa(int(i))
	}
}

// Method is a method of a gRPC service.
type Method struct {
	service     *Service
	name        string
	input       *Message
	output      *Message
	rule        *HTTPRule
	kind        Kind
	idempotency Idempotency
}

// Service returns the service that declares the method.
func (m *Method) Service() *Service { return m.service }

// Name returns the method's own name, such as "GetCart".
func (m *Method) Name() string { return m.name }

// FullName returns "<service>.<method>", such as
// "shop.cart.v1.CartService.GetCart", the name messages use.
func (m *Method) FullName() string { return m.service.name + "." + m.name }

// Path returns the request path of a gRPC call, "/<service>/<method>".
func (m *Method) Path() string { return "/" + m.service.name + "/" + m.name }

// Kind returns how many messages each side sends.
func (m *Method) Kind() Kind { return m.kind }

// Unary reports whether each side sends one message.
func (m *Method) Unary() bool { return m.kind == Unary }

// Idempotency returns the idempotency_level option.
func (m *Method) Idempotency() Idempotency { return m.idempotency }

// Repeatable reports whether a server may get the same call of the method twice, even at
// the same time: that of a unary method that declares an idempotency level.
func (m *Method) Repeatable() bool { return m.Unary() && m.idempotency != IdempotencyUnknown }

// Input returns the type of the request message.
func (m *Method) Input() *Message { return m.input }

// Output returns the type of the response message.
func (m *Method) Output() *Message { return m.output }

// HTTPRule returns the google.api.http annotation as the set carries it, or
// nil. The caller does not change it.
func (m *Method) HTTPRule() *HTTPRule { return m.rule }

// HTTPRule is a google.api.HttpRule
// (https://github.com/googleapis/googleapis/blob/master/google/api/http.proto).
type HTTPRule struct {
	// Method is the HTTP method of the pattern: GET, PUT, POST, DELETE or
	// PATCH, or the kind of a custom pattern, "*" for any method. It is ""
	// when the rule sets no pattern.
	Method string
	// Path is the path template of the pattern.
	Path string
	// Body is the body field, "*" or "".
	Body string
	// ResponseBody is the response_body field or "".
	ResponseBody string
	// Additional are the additional_bindings.
	Additional []HTTPRule
	// Nested says that the rule, one of the Additional of another, has
	// additional_bindings of its own. The specification forbids them, and they
	// are not read.
	Nested bool
}

// Message is a message type.
type Message struct {
	name string
	// fields are the declared fields in the order of the declaration, then the
	// extensions of the set, by number.
	fields []Field
	// byNumber are the indexes of fields by ascending number, or nil when
	// field i has the number i+1.
	byNumber []int32
	// byName are the names JSON knows the fields by, ascending, and hidden the
	// names in the .proto file that the JSON name of another field takes.
	byName, hidden []nameRef
	oneofs         []string
	// file is the file that declares the message, and id the position among
	// the message types of the set.
	file, id int32
	// required counts the fields that proto2 and editions call required.
	required  int32
	wellKnown WellKnown
	mapEntry  bool
}

// Name returns the full name, such as "shop.cart.v1.Cart".
func (m *Message) Name() string { return m.name }

// WellKnown returns which type with a JSON form of its own m is, if any.
func (m *Message) WellKnown() WellKnown { return m.wellKnown }

// Len returns the number of fields, extensions included.
func (m *Message) Len() int { return len(m.fields) }

// Field returns field i of [Message.Len], in the order of the declaration,
// extensions last.
func (m *Message) Field(i int) *Field { return &m.fields[i] }

// Fields yields the fields in the order of the declaration, then the
// extensions the set declares, by number.
func (m *Message) Fields() iter.Seq[*Field] {
	return func(yield func(*Field) bool) {
		for i := range m.fields {
			if !yield(&m.fields[i]) {
				return
			}
		}
	}
}

// ByNumber returns the field of a number, or nil.
func (m *Message) ByNumber(n int32) *Field {
	if m.byNumber == nil {
		if i := int(n) - 1; i >= 0 && i < len(m.fields) {
			return &m.fields[i]
		}
		return nil
	}
	lo, hi := 0, len(m.byNumber)
	for lo < hi {
		mid := (lo + hi) / 2
		f := &m.fields[m.byNumber[mid]]
		switch {
		case f.number == n:
			return f
		case f.number < n:
			lo = mid + 1
		default:
			hi = mid
		}
	}
	return nil
}

// ByJSON returns the field that a JSON member or a query parameter calls
// name: the field of that JSON name, else the field of that name in the
// .proto file, or nil. An extension is named by its full name in brackets.
func (m *Message) ByJSON(name []byte) *Field {
	if i := find(m.byName, name); i >= 0 {
		return &m.fields[i]
	}
	return nil
}

// ByName returns the declared field of a name in the .proto file, or nil.
func (m *Message) ByName(name string) *Field {
	i := find(m.byName, name)
	if i < 0 {
		return nil
	}
	if m.fields[i].name != name {
		if i = find(m.hidden, name); i < 0 {
			return nil
		}
	}
	if m.fields[i].Extension() {
		return nil
	}
	return &m.fields[i]
}

// Oneofs returns the number of oneofs. A proto3 optional field sits in a
// oneof of its own.
func (m *Message) Oneofs() int { return len(m.oneofs) }

// Oneof returns the name of oneof i.
func (m *Message) Oneof(i int) string { return m.oneofs[i] }

// Required returns the number of required fields.
func (m *Message) Required() int { return int(m.required) }

// fieldFlags are the yes or no properties of a field.
type fieldFlags uint8

const (
	flagRepeated fieldFlags = 1 << iota
	flagPresence
	flagRequired
	flagPacked
	flagMap
	flagExtension
)

// Field is a field of a message type.
type Field struct {
	name    string
	json    string
	message *Message
	enum    *Enum
	number  int32
	index   int32
	oneof   int32
	kind    protoreflect.Kind
	flags   fieldFlags
}

// Name returns the name in the .proto file, or for an extension its full name
// in brackets.
func (f *Field) Name() string { return f.name }

// JSONName returns the name JSON writes: json_name, or the lowerCamelCase
// form of the name. An extension's is its full name in brackets.
func (f *Field) JSONName() string { return f.json }

// Number returns the field number.
func (f *Field) Number() int32 { return f.number }

// Index returns the position of the field in its message.
func (f *Field) Index() int { return int(f.index) }

// Kind returns the type of the field's value, or of one element. It is
// protoreflect.GroupKind for a message between group tags.
func (f *Field) Kind() protoreflect.Kind { return f.kind }

// Message returns the type of a message, group or map field, or nil.
func (f *Field) Message() *Message { return f.message }

// Enum returns the type of an enum field, or nil.
func (f *Field) Enum() *Enum { return f.enum }

// IsMessage reports whether the value is a message, map entries included.
func (f *Field) IsMessage() bool { return f.message != nil }

// Repeated reports whether the field holds a list or a map.
func (f *Field) Repeated() bool { return f.flags&flagRepeated != 0 }

// Map reports whether the field is a map.
func (f *Field) Map() bool { return f.flags&flagMap != 0 }

// MapKey returns the key field of a map field's entry.
func (f *Field) MapKey() *Field { return &f.message.fields[0] }

// MapValue returns the value field of a map field's entry.
func (f *Field) MapValue() *Field { return &f.message.fields[1] }

// Presence reports whether the field tells its zero value from being unset.
func (f *Field) Presence() bool { return f.flags&flagPresence != 0 }

// Required reports whether a message without the field is incomplete.
func (f *Field) Required() bool { return f.flags&flagRequired != 0 }

// Packed reports whether a repeated field is written packed.
func (f *Field) Packed() bool { return f.flags&flagPacked != 0 }

// Extension reports whether the field is an extension of its message.
func (f *Field) Extension() bool { return f.flags&flagExtension != 0 }

// Oneof returns the index of the field's oneof in its message, or -1.
func (f *Field) Oneof() int { return int(f.oneof) }

// Enum is an enum type.
type Enum struct {
	name string
	// values holds one value per number, the first declared, by ascending
	// number.
	values []enumValue
	// byName are the names of all values, ascending, their index being the
	// number of the value.
	byName []nameRef
	// file is the file that declares the enum.
	file int32
	null bool
}

// enumValue is a value of an enum.
type enumValue struct {
	name string
	// order is the position in the declaration.
	number, order int32
}

// Name returns the full name of the enum.
func (e *Enum) Name() string { return e.name }

// Null reports whether the enum is google.protobuf.NullValue, whose value is
// JSON null.
func (e *Enum) Null() bool { return e.null }

// ValueName returns the name of a number, the first declared when several
// values share it.
func (e *Enum) ValueName(n int32) (string, bool) {
	if i := int(n); i >= 0 && i < len(e.values) && e.values[i].number == n {
		return e.values[i].name, true
	}
	lo, hi := 0, len(e.values)
	for lo < hi {
		mid := (lo + hi) / 2
		switch have := e.values[mid].number; {
		case have == n:
			return e.values[mid].name, true
		case have < n:
			lo = mid + 1
		default:
			hi = mid
		}
	}
	return "", false
}

// ValueNumber returns the number of a value's name.
func (e *Enum) ValueNumber(name []byte) (int32, bool) {
	return lookup(e.byName, name)
}

// ValueNames returns the name of each distinct number, the first declared when
// several values share it, in the order of the declaration.
func (e *Enum) ValueNames() []string {
	values := slices.SortedFunc(slices.Values(e.values), func(a, b enumValue) int { return cmp.Compare(a.order, b.order) })
	names := make([]string, len(values))
	for i := range values {
		names[i] = values[i].name
	}
	return names
}

// Numbers returns how many distinct numbers the enum declares.
func (e *Enum) Numbers() int { return len(e.values) }

// nameRef is a name and the index it stands for.
type nameRef struct {
	name  string
	index int32
}

// find returns the index of name in refs, which are ascending, or -1.
func find[T string | []byte](refs []nameRef, name T) int {
	if i, ok := lookup(refs, name); ok {
		return int(i)
	}
	return -1
}

// lookup returns the index of name in refs, which are ascending. It allocates
// nothing.
func lookup[T string | []byte](refs []nameRef, name T) (int32, bool) {
	lo, hi := 0, len(refs)
	for lo < hi {
		mid := (lo + hi) / 2
		switch have := refs[mid].name; {
		case have == string(name):
			return refs[mid].index, true
		case have < string(name):
			lo = mid + 1
		default:
			hi = mid
		}
	}
	return 0, false
}
