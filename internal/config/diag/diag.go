// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

// Package diag is the diagnostics model shared by ruralz, ruralz-control
// and ruralzd: one Diagnostic type, key-aware paths, the text and JSON
// forms of docs/architecture/02-configuration-model.md "Diagnostics and
// source map", deterministic sorting and nearest-match hints. It imports
// only the standard library, so every configuration stage and both
// binaries emit byte-identical output for the same input.
package diag

import (
	"bytes"
	"cmp"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"slices"
	"strconv"
	"strings"
	"sync"
)

// Severity is error or warning. Warnings, such as RZ-CFG-013 and RZ-CFG-025,
// never change a command's exit code, whatever their number (List.Cut).
// RZ-CFG-040 is an error on a Node and a warning in ruralz. Every Severity
// other than SeverityWarning, including the zero value, is an error: String
// prints it as "error" and HasErrors and FirstErrorCode count it, so a
// Diagnostic built without a Severity blocks a Revision rather than printing
// as an error and passing.
type Severity uint8

// Severities.
const (
	// SeverityError blocks a Revision.
	SeverityError Severity = iota + 1
	// SeverityWarning is reported only.
	SeverityWarning
)

// String returns "warning" for SeverityWarning and "error" otherwise.
func (s Severity) String() string {
	if s == SeverityWarning {
		return "warning"
	}
	return "error"
}

// MarshalText encodes the severity name.
func (s Severity) MarshalText() ([]byte, error) { return []byte(s.String()), nil }

// Compare orders errors before warnings: the order in which a list that is
// bounded keeps its diagnostics (List.Cut).
func (s Severity) Compare(o Severity) int {
	switch a, b := s == SeverityWarning, o == SeverityWarning; {
	case a == b:
		return 0
	case b:
		return -1
	default:
		return 1
	}
}

// ResourceID names the resource a diagnostic is about.
type ResourceID struct {
	// Kind is the resource kind, such as Route.
	Kind string `json:"kind"`
	// Name is metadata.name.
	Name string `json:"name"`
}

// Location is a source position. Line and Column are 1-based; Column
// counts Unicode code points; 0 means unknown.
type Location struct {
	// File is the slash path relative to the Bundle root, or as given.
	File string
	// Line is the 1-based line; 0 when unknown.
	Line int
	// Column is the 1-based column in code points; 0 when unknown.
	Column int
}

// ElemKind selects the form of a path element.
type ElemKind uint8

// Path element kinds.
const (
	// ElemField is an object member.
	ElemField ElemKind = iota
	// ElemIndex is a position in an atomic list.
	ElemIndex
	// ElemKeyed is an entry of a map or orderedMap list.
	ElemKeyed
	// ElemItem is an element of a set list.
	ElemItem
)

// PathElem is one step of a key-aware path.
type PathElem struct {
	// Kind selects which other fields are set.
	Kind ElemKind
	// Name is the member name (ElemField).
	Name string
	// Index is the list position (ElemIndex).
	Index int
	// KeyField is the key member, such as "name" (ElemKeyed).
	KeyField string
	// Key is the key value (ElemKeyed).
	Key string
	// Item is the element value (ElemItem): a string, json.Number, bool or
	// a canonical JSON value (json.RawMessage) for object elements.
	Item any
}

// Field returns an object member element.
func Field(name string) PathElem { return PathElem{Kind: ElemField, Name: name} }

// Index returns an atomic list element.
func Index(i int) PathElem { return PathElem{Kind: ElemIndex, Index: i} }

// Keyed returns a map or orderedMap entry element.
func Keyed(keyField, key string) PathElem {
	return PathElem{Kind: ElemKeyed, KeyField: keyField, Key: key}
}

// Item returns a set element.
func Item(v any) PathElem { return PathElem{Kind: ElemItem, Item: v} }

// Path is a key-aware path from a resource root, such as
// spec.composition.steps[name=stock].upstream.
type Path []PathElem

// Append returns a new path with elems appended; p is not modified.
func (p Path) Append(elems ...PathElem) Path {
	out := make(Path, 0, len(p)+len(elems))
	return append(append(out, p...), elems...)
}

// PointerPath converts an RFC 6901 JSON Pointer into doc, a decoded JSON
// tree, to a key-aware path: a token that steps into an array is an
// index, every other a member name, so a member named "0" stays a name.
// A pointer that leaves doc keeps naming members.
func PointerPath(doc any, ptr string) Path {
	if ptr == "" {
		return nil
	}
	var out Path
	cur := doc
	for _, tok := range strings.Split(strings.TrimPrefix(ptr, "/"), "/") {
		tok = strings.ReplaceAll(strings.ReplaceAll(tok, "~1", "/"), "~0", "~")
		switch c := cur.(type) {
		case []any:
			if i, err := strconv.Atoi(tok); err == nil && i >= 0 && i < len(c) {
				out = append(out, Index(i))
				cur = c[i]
				continue
			}
			out = append(out, Field(tok))
			cur = nil
		case map[string]any:
			out = append(out, Field(tok))
			cur = c[tok]
		default:
			out = append(out, Field(tok))
			cur = nil
		}
	}
	return out
}

// InstancePath converts an instance path of doc, member names and decimal
// array indexes, to a key-aware path as PointerPath does.
func InstancePath(doc any, at []string) Path {
	if len(at) == 0 {
		return nil
	}
	var b strings.Builder
	for _, tok := range at {
		b.WriteByte('/')
		b.WriteString(strings.ReplaceAll(strings.ReplaceAll(tok, "~", "~0"), "/", "~1"))
	}
	return PointerPath(doc, b.String())
}

// isFieldName reports whether s matches [A-Za-z_$][A-Za-z0-9_$-]*.
func isFieldName(s string) bool {
	if s == "" {
		return false
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		ok := c == '_' || c == '$' || (c|0x20 >= 'a' && c|0x20 <= 'z') || (i > 0 && (c == '-' || (c >= '0' && c <= '9')))
		if !ok {
			return false
		}
	}
	return true
}

// isBare reports whether s matches [A-Za-z0-9_./:@*-]+.
func isBare(s string) bool {
	if s == "" {
		return false
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		letter := c|0x20 >= 'a' && c|0x20 <= 'z'
		digit := c >= '0' && c <= '9'
		if !letter && !digit && !strings.ContainsRune("_./:@*-", rune(c)) {
			return false
		}
	}
	return true
}

// String returns the human form: fields joined by ".", a field not
// matching [A-Za-z_$][A-Za-z0-9_$-]* written ["<json string>"], keyed
// entries [<keyField>=<key>], set elements [item=<value>], atomic entries
// [<n>]; a key or item not matching [A-Za-z0-9_./:@*-]+ is JSON-quoted and
// object items print as canonical JSON. Field names, keys and items are
// quoted by one JSON encoder without HTML escaping, so every quoted string
// is valid JSON (invalid UTF-8 becomes U+FFFD) and quotes alike in both
// forms.
func (p Path) String() string {
	var b strings.Builder
	for i, e := range p {
		switch e.Kind {
		case ElemField:
			if isFieldName(e.Name) {
				if i > 0 {
					b.WriteByte('.')
				}
				b.WriteString(e.Name)
			} else {
				q, _ := marshal(e.Name)
				b.WriteByte('[')
				b.Write(q)
				b.WriteByte(']')
			}
		case ElemIndex:
			b.WriteByte('[')
			b.WriteString(strconv.Itoa(e.Index))
			b.WriteByte(']')
		case ElemKeyed:
			b.WriteByte('[')
			b.WriteString(e.KeyField)
			b.WriteByte('=')
			b.WriteString(quoteValue(e.Key))
			b.WriteByte(']')
		case ElemItem:
			b.WriteString("[item=")
			b.WriteString(itemText(e.Item))
			b.WriteByte(']')
		}
	}
	return b.String()
}

func quoteValue(s string) string {
	if isBare(s) {
		return s
	}
	q, _ := marshal(s)
	return string(q)
}

func itemText(v any) string {
	switch t := v.(type) {
	case string:
		return quoteValue(t)
	case json.RawMessage:
		return string(t)
	default:
		b, err := marshal(t)
		if err != nil {
			return "?"
		}
		return string(b)
	}
}

// marshal is json.Marshal without HTML escaping, so paths print "<" and
// "&" as authored in both forms, like every other member of WriteJSON.
func marshal(v any) ([]byte, error) {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(v); err != nil {
		return nil, err
	}
	return bytes.TrimSuffix(buf.Bytes(), []byte("\n")), nil
}

// MarshalJSON returns the JSON form: an array of strings (fields), integers
// (atomic indexes) and single-member objects ({"name":"stock"},
// {"item":"GET"}).
func (p Path) MarshalJSON() ([]byte, error) {
	out := make([]any, 0, len(p))
	for _, e := range p {
		switch e.Kind {
		case ElemField:
			out = append(out, e.Name)
		case ElemIndex:
			out = append(out, e.Index)
		case ElemKeyed:
			out = append(out, map[string]string{e.KeyField: e.Key})
		case ElemItem:
			out = append(out, map[string]any{"item": e.Item})
		}
	}
	return marshal(out)
}

// Related is a secondary location, such as the first of two duplicates.
type Related struct {
	Location
	// Message describes the location, such as "declared in".
	Message string
}

// Diagnostic is one configuration finding.
type Diagnostic struct {
	// Code is a registered RZ-CFG-NNN code.
	Code string
	// Severity is error or warning.
	Severity Severity
	Location
	// Resource is the resource the finding is about, when known.
	Resource *ResourceID
	// Path is the key-aware path inside the resource.
	Path Path
	// Message is one line; it never contains a secret value.
	Message string
	// Hint is optional, such as a nearest match.
	Hint string
	// Related lists secondary locations.
	Related []Related
	// Environment names the Environment of a multi-Environment run.
	Environment string
	// SignatureFailed is set when the signature of an artifact does not pass,
	// which the audit log records and Code does not say of every artifact.
	// Neither the text nor the JSON form shows it.
	SignatureFailed bool
}

// List is an ordered set of diagnostics.
type List []Diagnostic

// HasErrors reports whether any diagnostic has error severity: any
// Severity but SeverityWarning, matching Severity.String.
func (l List) HasErrors() bool {
	return slices.ContainsFunc(l, Diagnostic.isError)
}

// isError reports whether d blocks a Revision.
func (d Diagnostic) isError() bool { return d.Severity != SeverityWarning }

// Sort orders l by Compare.
func (l List) Sort() { slices.SortStableFunc(l, Compare) }

// Compare orders diagnostics as every run reports them: by (environment, file,
// line, column, code, path, message).
func Compare(a, b Diagnostic) int {
	return cmp.Or(
		cmp.Compare(a.Environment, b.Environment),
		cmp.Compare(a.File, b.File),
		cmp.Compare(a.Line, b.Line),
		cmp.Compare(a.Column, b.Column),
		cmp.Compare(a.Code, b.Code),
		cmp.Compare(a.Path.String(), b.Path.String()),
		cmp.Compare(a.Message, b.Message),
	)
}

// Without returns the diagnostics of l that shared does not hold, counting
// duplicates: one that l holds twice and shared once stays once. Runs that
// share an input repeat its findings, which their caller reports once.
func (l List) Without(shared List) List {
	if len(shared) == 0 {
		return l
	}
	count := make(map[string]int, len(shared))
	for _, d := range shared {
		count[string(d.AppendText(nil))]++
	}
	out := make(List, 0, len(l))
	for _, d := range l {
		k := string(d.AppendText(nil))
		if count[k] > 0 {
			count[k]--
			continue
		}
		out = append(out, d)
	}
	return out
}

// FirstError returns the first error of a list, which after Sort is the first
// by position; errors are counted as HasErrors counts them.
func (l List) FirstError() (Diagnostic, bool) {
	if i := slices.IndexFunc(l, Diagnostic.isError); i >= 0 {
		return l[i], true
	}
	return Diagnostic{}, false
}

// FirstErrorCode returns the code of FirstError, or "".
func (l List) FirstErrorCode() string {
	d, _ := l.FirstError()
	return d.Code
}

// AppendText appends the one-line text form:
// <file>:<line>:<column> <severity> <code> <Kind>/<name> <path>: <message>
// then " (<hint>)", " (<related message> <file>:<line>:<column>)" per
// related location and " [environment=<name>]". "-" stands for no file.
func (d Diagnostic) AppendText(dst []byte) []byte {
	dst = appendLocation(dst, d.Location)
	dst = append(dst, ' ')
	dst = append(dst, d.Severity.String()...)
	dst = append(dst, ' ')
	dst = append(dst, d.Code...)
	if d.Resource != nil {
		dst = append(dst, ' ')
		dst = append(dst, d.Resource.Kind...)
		dst = append(dst, '/')
		dst = append(dst, d.Resource.Name...)
	}
	if len(d.Path) > 0 {
		dst = append(dst, ' ')
		dst = append(dst, d.Path.String()...)
	}
	dst = append(dst, ": "...)
	dst = append(dst, oneLine(d.Message)...)
	if d.Hint != "" {
		dst = append(dst, " ("...)
		dst = append(dst, oneLine(d.Hint)...)
		dst = append(dst, ')')
	}
	for _, r := range d.Related {
		dst = append(dst, " ("...)
		dst = append(dst, oneLine(r.Message)...)
		dst = append(dst, ' ')
		dst = appendLocation(dst, r.Location)
		dst = append(dst, ')')
	}
	if d.Environment != "" {
		dst = append(dst, " [environment="...)
		dst = append(dst, d.Environment...)
		dst = append(dst, ']')
	}
	return dst
}

func appendLocation(dst []byte, l Location) []byte {
	if l.File == "" {
		return append(dst, '-')
	}
	dst = append(dst, l.File...)
	if l.Line > 0 {
		dst = append(dst, ':')
		dst = strconv.AppendInt(dst, int64(l.Line), 10)
		if l.Column > 0 {
			dst = append(dst, ':')
			dst = strconv.AppendInt(dst, int64(l.Column), 10)
		}
	}
	return dst
}

func oneLine(s string) string {
	if !strings.ContainsAny(s, "\r\n") {
		return s
	}
	return strings.NewReplacer("\r", `\r`, "\n", `\n`).Replace(s)
}

// WriteText writes one line per diagnostic, in list order.
func WriteText(w io.Writer, l List) error {
	buf := make([]byte, 0, 256)
	for _, d := range l {
		buf = append(d.AppendText(buf[:0]), '\n')
		if _, err := w.Write(buf); err != nil {
			return err
		}
	}
	return nil
}

type jsonRelated struct {
	File    string `json:"file,omitempty"`
	Line    int    `json:"line,omitempty"`
	Column  int    `json:"column,omitempty"`
	Message string `json:"message,omitempty"`
}

type jsonDiagnostic struct {
	Code        string        `json:"code"`
	Severity    Severity      `json:"severity"`
	File        string        `json:"file,omitempty"`
	Line        int           `json:"line,omitempty"`
	Column      int           `json:"column,omitempty"`
	Resource    *ResourceID   `json:"resource,omitempty"`
	Path        Path          `json:"path,omitempty"`
	Message     string        `json:"message"`
	Hint        string        `json:"hint,omitempty"`
	Related     []jsonRelated `json:"related,omitempty"`
	Environment string        `json:"environment,omitempty"`
}

// jsonForm returns d's member of the JSON form.
func (d Diagnostic) jsonForm() jsonDiagnostic {
	jd := jsonDiagnostic{
		Code: d.Code, Severity: d.Severity, File: d.File, Line: d.Line, Column: d.Column,
		Resource: d.Resource, Path: d.Path, Message: d.Message, Hint: d.Hint, Environment: d.Environment,
	}
	for _, r := range d.Related {
		jd.Related = append(jd.Related, jsonRelated{File: r.File, Line: r.Line, Column: r.Column, Message: r.Message})
	}
	return jd
}

// WriteJSON writes a bare JSON array ("[]" when empty) with members in the
// order code, severity, file, line, column, resource, path, message, hint,
// related, environment; two-space indent, no HTML escaping, final newline.
func WriteJSON(w io.Writer, l List) error {
	out := make([]jsonDiagnostic, 0, len(l))
	for _, d := range l {
		out = append(out, d.jsonForm())
	}
	enc := json.NewEncoder(w)
	enc.SetIndent("", "  ")
	enc.SetEscapeHTML(false)
	return enc.Encode(out)
}

// MarshalJSON returns d's member of the JSON form on one line: the object
// WriteJSON writes for d, without its indent. ruralzd's rejection and
// activation-warning records carry each finding so
// (docs/architecture/03-data-plane.md "Activation"), and UnmarshalJSON
// reads it back.
func (d Diagnostic) MarshalJSON() ([]byte, error) { return marshal(d.jsonForm()) }

// codeLimit is RZ-CFG-001, the code of every limit a run passes.
const codeLimit = "RZ-CFG-001"

// Compact returns l as WriteJSON's array on one line, for a record of
// Ruralz Control: nil for an empty list. The findings keep their order.
// Those past maxBytes are left out, warnings before errors, and a last
// RZ-CFG-001 says how many: an error when an error is among them, so the
// record has an error exactly when l does.
func (l List) Compact(maxBytes int) (json.RawMessage, error) {
	if len(l) == 0 {
		return nil, nil
	}
	// A finding that is left out keeps a nil text.
	texts, size, left := make([][]byte, len(l)), len("[]"), len(l)
	var cut Severity
	for _, severity := range []Severity{SeverityError, SeverityWarning} {
		for i, d := range l {
			if cut != 0 || d.Severity.Compare(severity) != 0 {
				continue
			}
			b, err := d.MarshalJSON()
			if err != nil {
				return nil, err
			}
			if size += len(b) + len(","); size > maxBytes {
				cut = severity
				continue
			}
			texts[i] = b
			left--
		}
	}
	if cut != 0 {
		last := Diagnostic{Code: codeLimit, Severity: cut, Message: fmt.Sprintf("too many diagnostics to record: %d of %d are left out", left, len(l))}
		b, err := last.MarshalJSON()
		if err != nil {
			return nil, err
		}
		texts = append(texts, b)
	}
	texts = slices.DeleteFunc(texts, func(b []byte) bool { return b == nil })
	return slices.Concat([]byte{'['}, bytes.Join(texts, []byte{','}), []byte{']'}), nil
}

// UnmarshalJSON reads one member of the JSON form, as WriteJSON and
// MarshalJSON write it. A member the form never holds, a severity other
// than error or warning, or a path element of no form Path.MarshalJSON
// writes is an error. The JSON form is lossless: the diagnostic read back
// writes the same bytes in the text and JSON forms as the one written, as
// long as its strings are valid UTF-8, which the JSON form requires.
func (d *Diagnostic) UnmarshalJSON(data []byte) error {
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.DisallowUnknownFields()
	var jd jsonDiagnostic
	if err := dec.Decode(&jd); err != nil {
		return fmt.Errorf("diag: %w", err)
	}
	if jd.Severity == 0 {
		return errors.New("diag: a diagnostic without a severity")
	}
	out := Diagnostic{
		Code: jd.Code, Severity: jd.Severity, Location: Location{File: jd.File, Line: jd.Line, Column: jd.Column},
		Resource: jd.Resource, Path: jd.Path, Message: jd.Message, Hint: jd.Hint, Environment: jd.Environment,
	}
	for _, r := range jd.Related {
		out.Related = append(out.Related, Related{Location: Location{File: r.File, Line: r.Line, Column: r.Column}, Message: r.Message})
	}
	*d = out
	return nil
}

// UnmarshalText reads the severity names MarshalText writes.
func (s *Severity) UnmarshalText(text []byte) error {
	switch string(text) {
	case "error":
		*s = SeverityError
	case "warning":
		*s = SeverityWarning
	default:
		return fmt.Errorf("diag: severity %q", text)
	}
	return nil
}

// UnmarshalJSON reads the JSON form of a path, as MarshalJSON writes it: a
// string is a field, an integer an index, {"item": v} a set element and
// any other one-member object a keyed entry, whose key is a string.
func (p *Path) UnmarshalJSON(data []byte) error {
	var elems []json.RawMessage
	if err := json.Unmarshal(data, &elems); err != nil {
		return fmt.Errorf("diag: path: %w", err)
	}
	if elems == nil {
		*p = nil
		return nil
	}
	out := make(Path, 0, len(elems))
	for _, raw := range elems {
		e, err := decodeElem(raw)
		if err != nil {
			return fmt.Errorf("diag: path element %s: %w", raw, err)
		}
		out = append(out, e)
	}
	*p = out
	return nil
}

// decodeElem reads one path element of the JSON form.
func decodeElem(raw json.RawMessage) (PathElem, error) {
	raw = bytes.TrimSpace(raw)
	if len(raw) == 0 {
		return PathElem{}, errors.New("empty element")
	}
	switch c := raw[0]; {
	case c == '"':
		var name string
		err := json.Unmarshal(raw, &name)
		return Field(name), err
	case c == '{':
		var m map[string]json.RawMessage
		if err := json.Unmarshal(raw, &m); err != nil {
			return PathElem{}, err
		}
		if len(m) != 1 {
			return PathElem{}, errors.New("not a one-member object")
		}
		for k, v := range m {
			if k == "item" {
				item, err := decodeItem(v)
				return Item(item), err
			}
			var key string
			err := json.Unmarshal(v, &key)
			return Keyed(k, key), err
		}
	case c == '-' || c >= '0' && c <= '9':
		var i int
		err := json.Unmarshal(raw, &i)
		return Index(i), err
	}
	return PathElem{}, errors.New("neither a string, an integer nor a one-member object")
}

// decodeItem reads a set element's value as Item takes it: a string,
// json.Number or bool, else its compact JSON.
func decodeItem(raw json.RawMessage) (any, error) {
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	var v any
	if err := dec.Decode(&v); err != nil {
		return nil, err
	}
	switch v.(type) {
	case string, json.Number, bool:
		return v, nil
	default:
		var b bytes.Buffer
		err := json.Compact(&b, raw)
		return json.RawMessage(b.Bytes()), err
	}
}

// Cut returns the diagnostics of a run in Sort order, at most its cap of
// maxDiags: past it, the first of them, errors before warnings, and one
// RZ-CFG-001 "too many diagnostics" for the rest
// (docs/architecture/02-configuration-model.md "Restricted YAML profile").
// That one is an error when an error is left out, which ends the run, and
// a warning when only warnings are, which no number of them does. The
// RZ-CFG-001 of a list that the same cap cut before takes no place and
// stands once. A maxDiags below 1 cuts nothing.
func (l List) Cut(maxDiags int) List {
	out := slices.Clone(l)
	out.Sort()
	if maxDiags < 1 {
		return out
	}
	var cut Severity
	errs := 0
	out = slices.DeleteFunc(out, func(d Diagnostic) bool {
		if d.isCut(maxDiags) {
			if cut != SeverityError {
				cut = d.Severity
			}
			return true
		}
		if d.isError() {
			errs++
		}
		return false
	})
	if len(out) > maxDiags {
		if errs > maxDiags {
			cut = SeverityError
		} else if cut == 0 {
			cut = SeverityWarning
		}
		errs = min(errs, maxDiags)
		warnings := maxDiags - errs
		out = slices.DeleteFunc(out, func(d Diagnostic) bool {
			left := &warnings
			if d.isError() {
				left = &errs
			}
			*left--
			return *left < 0
		})
	}
	if cut != 0 {
		out = append(out, cutAt(maxDiags, cut))
		out.Sort()
	}
	return out
}

// cutAt returns the RZ-CFG-001 of a list that Cut cut to maxDiags, leaving
// out diagnostics of severity s.
func cutAt(maxDiags int, s Severity) Diagnostic {
	message := "too many diagnostics; stopped after " + strconv.Itoa(maxDiags)
	if s == SeverityWarning {
		message = "too many diagnostics; warnings past " + strconv.Itoa(maxDiags) + " diagnostics are left out"
	}
	return Diagnostic{Code: codeLimit, Severity: s, Message: message}
}

// isCut reports the RZ-CFG-001 of a list that Cut cut to maxDiags.
func (d Diagnostic) isCut(maxDiags int) bool {
	return d.Code == codeLimit && d.Resource == nil && d.Location == (Location{}) && d.Message == cutAt(maxDiags, d.Severity).Message
}

// Collector gathers diagnostics from concurrent workers and enforces the
// per-run cap (10,000) as List.Cut does: the first error past it makes the
// Collector full, which ends the run, and warnings never do.
type Collector struct {
	mu   sync.Mutex
	list List
	max  int
	// errs and warnings count what list holds: of each at most one more
	// than the cap, which tells List that the cap was passed.
	errs, warnings int
}

// NewCollector returns a Collector holding at most maxDiags diagnostics;
// below 1 it has no cap.
func NewCollector(maxDiags int) *Collector { return &Collector{max: maxDiags} }

// Add records d; it returns false once more errors than the cap were added.
func (c *Collector) Add(d Diagnostic) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	n := &c.warnings
	if d.isError() {
		n = &c.errs
	}
	if c.max < 1 || *n <= c.max {
		*n++
		c.list = append(c.list, d)
	}
	return !c.full()
}

// AddAll records every diagnostic of l.
func (c *Collector) AddAll(l List) bool {
	for _, d := range l {
		if !c.Add(d) {
			return false
		}
	}
	return true
}

// Full reports whether more errors than the cap were added.
func (c *Collector) Full() bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.full()
}

func (c *Collector) full() bool { return c.max > 0 && c.errs > c.max }

// List returns a sorted copy, cut to the cap (List.Cut).
func (c *Collector) List() List {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.list.Cut(c.max)
}

// Nearest returns the best candidate by optimal string alignment distance:
// an exact case-insensitive match first, else the smallest distance at most
// max(1, min(3, len(input)/3)), ties broken by byte order. Candidates whose
// length differs by more than 3 are skipped; at most 64 are compared.
func Nearest(input string, candidates []string) (string, bool) {
	for _, c := range candidates {
		if strings.EqualFold(c, input) {
			return c, true
		}
	}
	limit := max(1, min(3, len(input)/3))
	best, bestD, compared := "", limit+1, 0
	for _, c := range candidates {
		if abs(len(c)-len(input)) > 3 {
			continue
		}
		if compared++; compared > 64 {
			break
		}
		d := osa(strings.ToLower(input), strings.ToLower(c))
		if d < bestD || (d == bestD && c < best) {
			best, bestD = c, d
		}
	}
	return best, bestD <= limit
}

func abs(x int) int {
	if x < 0 {
		return -x
	}
	return x
}

// osa is the optimal string alignment distance over bytes.
func osa(a, b string) int {
	d := make([][]int, len(a)+1)
	for i := range d {
		d[i] = make([]int, len(b)+1)
		d[i][0] = i
	}
	for j := range d[0] {
		d[0][j] = j
	}
	for i := 1; i <= len(a); i++ {
		for j := 1; j <= len(b); j++ {
			cost := 1
			if a[i-1] == b[j-1] {
				cost = 0
			}
			d[i][j] = min(d[i-1][j]+1, d[i][j-1]+1, d[i-1][j-1]+cost)
			if i > 1 && j > 1 && a[i-1] == b[j-2] && a[i-2] == b[j-1] {
				d[i][j] = min(d[i][j], d[i-2][j-2]+1)
			}
		}
	}
	return d[len(a)][len(b)]
}
