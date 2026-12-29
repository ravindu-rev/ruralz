// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package ai

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strconv"

	"github.com/ravindu-rev/ruralz/internal/ai/usage"
	"github.com/ravindu-rev/ruralz/internal/jsonval"
	"github.com/ravindu-rev/ruralz/internal/telemetry/accesslog"
)

// Bounds of what the reader of an access log holds, however long the log,
// one of its lines or one of its records is.
const (
	// maxMemberBytes is the longest text of a member of a record that is
	// read. A Node writes at most a few KiB into any of them.
	maxMemberBytes = usage.MaxListBytes
	// maxMemberCost bounds what such a text becomes once it is decoded.
	maxMemberCost = 16 << 20
	// maxScalarBytes is the longest number that is taken for one.
	maxScalarBytes = 1 << 10
)

// Reasons for which a line or a record is damaged.
var (
	errBroken = errors.New("it is not valid JSON")
	errTwice  = errors.New("it is there twice")
	errLong   = fmt.Errorf("it is longer than %d bytes", maxMemberBytes)
	errName   = errors.New("it is not a string")
	errNames  = errors.New("it is not a list of strings")
	errValue  = errors.New("it is not an OTLP value")
)

// Names of the members of an access record that are read.
const (
	memberMsg       = "msg"
	memberAI        = "ai"
	memberConsumer  = "consumer"
	memberTier      = "tier"
	memberRoute     = "route"
	memberTruncated = "truncated"
)

// Names of the members of an OTLP log record that are read.
const (
	memberEventName  = "eventName"
	memberBody       = "body"
	memberAttributes = "attributes"
)

// accessRecord is what ruralz ai cost reads of the access record of one
// request that called an AIProvider.
type accessRecord struct {
	// consumer, tier and route are empty when the record has none.
	consumer, tier, route string
	// cut names the members of the record that a Node cut short.
	cut []string
	// calls holds what each model call of the request used.
	calls []usage.Record
}

// accessLog reads the access records of any number of logs, each a file or
// standard input, and counts what it leaves out.
type accessLog struct {
	// skipped counts the lines, and the records of OTLP batches, that are no
	// access record.
	skipped int64
	// damaged counts the access records that cannot be read, and the batches
	// that break off. first says where the first of them is and what is
	// wrong with it.
	damaged int64
	first   error
}

// read reads src, the log called name, to its end and calls record with
// each access record that holds usage records. A line is one of two things
// (docs/reference/01-cli-and-api-surface.md "Plugin, AI and development
// verbs"): an access record as a Node writes it to standard output, or a
// batch of log records in OTLP JSON as the Collector's file exporter writes
// it. A line of a kubelet's log file is read without its prefix, and one that
// is in parts as a whole (readLines). Whatever else a line or a batch holds
// is skipped. A log that is compressed with gzip is unpacked as it is read.
// The error is that of src, the cause of ctx once it is done, or that src is
// no text or no whole gzip data.
func (l *accessLog) read(ctx context.Context, name string, src io.Reader, record func(*accessRecord)) error {
	w := &window{buf: make([]byte, windowBytes), src: readerFunc(func(p []byte) (int, error) {
		if ctx.Err() != nil {
			return 0, context.Cause(ctx)
		}
		return src.Read(p)
	})}
	if err := w.start(); err != nil {
		return err
	}
	readLines(w, func() *lineReader {
		return &lineReader{
			log: l, name: name, record: record,
			access: newTexts(memberMsg, memberAI, memberConsumer, memberTier, memberRoute, memberTruncated),
			event:  newTexts(memberEventName, memberBody, memberAttributes),
		}
	})
	if !errors.Is(w.err, io.EOF) {
		return w.err
	}
	return nil
}

// readerFunc is a function that reads as an io.Reader does.
type readerFunc func(p []byte) (int, error)

// Read calls f.
func (f readerFunc) Read(p []byte) (int, error) { return f(p) }

// lineReader reads one line of a log after another. Its methods read JSON
// text piece by piece, so neither a line nor a batch is ever held whole: only
// the texts of the members that ruralz ai cost needs are kept, those of one
// record at a time. They check what tells a damaged text from a whole one,
// its brackets, separators, strings, numbers and literals, and leave the rest
// to the strict decoder that the kept texts go through.
type lineReader struct {
	log    *accessLog
	name   string
	record func(*accessRecord)

	// next returns the next piece of the line, or nil after the last one. buf
	// is the piece being read, up to pos.
	next func() []byte
	buf  []byte
	pos  int
	// line is the number of the line, from 1, or of the first of its parts.
	line int64

	// kept takes what is read from mark on, while it is not nil.
	kept *text
	mark int
	// member is the name of the member being read.
	member text
	// access and event are the members that are read of an access record and
	// of an OTLP log record.
	access, event texts
	// scratch holds a number that two pieces share.
	scratch []byte
}

// text is the JSON text of the member name of a record.
type text struct {
	name string
	b    []byte
	// seen says that the record has the member, and long that its text is
	// too long to be kept.
	seen, long bool
}

// add appends p, or gives the text up once it is too long.
func (t *text) add(p []byte) {
	if t.long || len(t.b)+len(p) > maxMemberBytes {
		t.long, t.b = true, t.b[:0]
		return
	}
	t.b = append(t.b, p...)
}

// is reports whether the member is the string s, which needs no escapes.
func (t *text) is(s string) bool {
	return !t.long && len(t.b) == len(s)+2 && t.b[0] == '"' && string(t.b[1:len(t.b)-1]) == s
}

// value returns the member as a tree, and whether the record has it.
func (t *text) value() (v any, ok bool, err error) {
	switch {
	case !t.seen:
		return nil, false, nil
	case t.long:
		return nil, true, fmt.Errorf("%s: %w", t.name, errLong)
	}
	v, _, err = jsonval.Decode(t.b, jsonval.Options{MaxCost: maxMemberCost})
	if e, ok := errors.AsType[*jsonval.Error](err); ok {
		return nil, true, fmt.Errorf("%s: %w: %s", t.name, errBroken, e.Msg)
	}
	return v, true, err
}

// texts are the members that are read of a record.
type texts []text

// newTexts returns the members names, none of them seen.
func newTexts(names ...string) texts {
	ts := make(texts, len(names))
	for i, name := range names {
		ts[i].name = name
	}
	return ts
}

// reset forgets the members of the last record.
func (ts texts) reset() {
	for i := range ts {
		ts[i] = text{name: ts[i].name, b: ts[i].b[:0]}
	}
}

// of returns the member name, or nil when that is not read.
func (ts texts) of(name string) *text {
	for i := range ts {
		if ts[i].name == name {
			return &ts[i]
		}
	}
	return nil
}

// value returns the member name as a tree, and whether the record has it.
func (ts texts) value(name string) (any, bool, error) { return ts.of(name).value() }

// fill goes on to the next piece of the line and reports whether there is
// one.
func (r *lineReader) fill() bool {
	if r.kept != nil {
		r.kept.add(r.buf[r.mark:])
	}
	r.buf, r.pos, r.mark = r.next(), 0, 0
	return r.buf != nil
}

// peek returns the next byte of the line, or false at its end.
func (r *lineReader) peek() (byte, bool) {
	if r.pos == len(r.buf) && !r.fill() {
		return 0, false
	}
	return r.buf[r.pos], true
}

// space passes over white space and returns the byte that follows it in the
// line, or false at the line's end.
func (r *lineReader) space() (byte, bool) {
	for {
		c, ok := r.peek()
		if !ok || (c != ' ' && c != '\t' && c != '\r') {
			return c, ok
		}
		r.pos++
	}
}

// damage counts a record that cannot be read, or a batch that breaks off,
// for the reason err.
func (r *lineReader) damage(err error) {
	r.log.damaged++
	if r.log.first == nil {
		r.log.first = fmt.Errorf("%s:%d: %w", r.name, r.line, err)
	}
}

// read reads one line, whose pieces next returns, none of them empty and nil
// after the last one. An empty line is nothing at all.
func (r *lineReader) read(next func() []byte) {
	r.next, r.buf, r.pos = next, nil, 0
	c, ok := r.space()
	if !ok {
		return
	}
	if c != '{' {
		r.log.skipped++
		return
	}
	r.access.reset()
	batch, records := false, 0
	err := r.members(func(name []byte) error {
		if string(name) != "resourceLogs" {
			return r.keepOne(r.access, name)
		}
		batch = true
		return r.objects(r.descend("scopeLogs", r.descend("logRecords", func() error {
			records++
			return r.logRecord(records)
		})))
	})
	if err == nil {
		if _, more := r.space(); more {
			err = errBroken
		}
	}
	switch {
	case batch && err != nil:
		// The records before the break are read by now.
		r.damage(err)
	case batch:
	case !r.access.of(memberMsg).is(accesslog.Message):
		r.log.skipped++
	case err != nil:
		r.damage(err)
	default:
		r.emit(r.access.value, "")
	}
}

// logRecord reads record number n of an OTLP batch. The access record of a
// Node has the event name accesslog.EventName, or none when it passed a
// Collector that does not know event names; its body tells it then. The
// error is that the batch breaks off inside the record.
func (r *lineReader) logRecord(n int) error {
	at := "log record " + strconv.Itoa(n) + ": "
	r.event.reset()
	if err := r.members(func(name []byte) error { return r.keepOne(r.event, name) }); err != nil {
		return fmt.Errorf("%s%w", at, err)
	}
	if !isAccessEvent(r.event) {
		r.log.skipped++
		return nil
	}
	switch v, ok, err := r.event.value(memberAttributes); {
	case err != nil:
		r.damage(fmt.Errorf("%s%w", at, err))
	case ok:
		r.emit(attributeValues(v), at)
	}
	return nil
}

// isAccessEvent reports whether the OTLP log record of event is an access
// record.
func isAccessEvent(event texts) bool {
	if name := event.of(memberEventName); name.seen && !name.is("") {
		return name.is(accesslog.EventName)
	}
	body, _, err := event.value(memberBody)
	if err != nil {
		return false
	}
	s, err := anyValue(body)
	return err == nil && s == accesslog.Message
}

// emit makes an access record of the members that value returns, and hands
// it on unless it holds no usage record. at names the record in its line,
// for the reason of one that cannot be read.
func (r *lineReader) emit(value memberFunc, at string) {
	a, err := newAccessRecord(value)
	switch {
	case err != nil:
		r.damage(fmt.Errorf("%s%w", at, err))
	case a != nil:
		r.record(a)
	}
}

// memberFunc returns the member name of an access record as a tree, and
// whether the record has it.
type memberFunc func(name string) (v any, ok bool, err error)

// newAccessRecord returns the access record that has the members value
// returns, or nil when it holds no usage record.
func newAccessRecord(value memberFunc) (*accessRecord, error) {
	v, ok, err := value(memberAI)
	if err != nil || !ok {
		return nil, err
	}
	a := &accessRecord{}
	if a.calls, err = usage.DecodeValue(v); err != nil || len(a.calls) == 0 {
		return nil, err
	}
	for _, m := range []struct {
		name string
		to   *string
	}{{memberConsumer, &a.consumer}, {memberTier, &a.tier}, {memberRoute, &a.route}} {
		if v, _, err = value(m.name); err != nil {
			return nil, err
		}
		if *m.to, ok = v.(string); !ok && v != nil {
			return nil, fmt.Errorf("%s: %w", m.name, errName)
		}
	}
	if v, ok, err = value(memberTruncated); err != nil || !ok {
		return a, err
	}
	names, ok := v.([]any)
	for _, n := range names {
		s, isText := n.(string)
		a.cut, ok = append(a.cut, s), ok && isText
	}
	if !ok {
		return nil, fmt.Errorf("%s: %w", memberTruncated, errNames)
	}
	return a, nil
}

// keepOne reads the value of the member name and keeps its text when it is
// one of ts.
func (r *lineReader) keepOne(ts texts, name []byte) error {
	t := ts.of(string(name))
	switch {
	case t == nil:
		return r.value(0)
	case t.seen:
		return fmt.Errorf("%s: %w", t.name, errTwice)
	}
	t.seen = true
	return r.keep(t, func() error { return r.value(0) })
}

// keep runs read and keeps the text that it reads in t.
func (r *lineReader) keep(t *text, read func() error) error {
	r.kept, r.mark = t, r.pos
	err := read()
	t.add(r.buf[r.mark:r.pos])
	r.kept = nil
	return err
}

// members reads the object that is next: member reads the value of each
// member, whose name it gets for as long as it reads no other name.
func (r *lineReader) members(member func(name []byte) error) error {
	return r.sequence('}', func() error {
		if c, _ := r.peek(); c != '"' {
			return errBroken
		}
		r.member = text{b: r.member.b[:0]}
		if err := r.keep(&r.member, r.str); err != nil {
			return err
		}
		if err := r.colon(); err != nil {
			return err
		}
		return member(r.member.unquote())
	})
}

// unquote returns the string that t, a JSON string, stands for, or nothing
// for one that is too long to be a name the command knows.
func (t *text) unquote() []byte {
	switch {
	case t.long:
		return nil
	case bytes.IndexByte(t.b, '\\') < 0:
		return t.b[1 : len(t.b)-1]
	}
	v, _, _ := jsonval.Decode(t.b, jsonval.Options{})
	s, _ := v.(string)
	return []byte(s)
}

// descend returns the reader of an object that calls one for each object in
// the list which is its member name.
func (r *lineReader) descend(name string, one func() error) func() error {
	return func() error {
		return r.members(func(n []byte) error {
			if string(n) != name {
				return r.value(0)
			}
			return r.objects(one)
		})
	}
}

// objects reads the list that is next and calls one for each object in it.
// Another value is passed over: null stands for an empty list.
func (r *lineReader) objects(one func() error) error {
	if c, _ := r.peek(); c != '[' {
		return r.value(0)
	}
	return r.sequence(']', func() error {
		if c, _ := r.peek(); c != '{' {
			return r.value(0)
		}
		return one()
	})
}

// sequence reads the list or the object that is next up to its closing
// bracket, each of its entries by one.
func (r *lineReader) sequence(closing byte, one func() error) error {
	r.pos++
	if c, _ := r.space(); c == closing {
		r.pos++
		return nil
	}
	for {
		if err := one(); err != nil {
			return err
		}
		c, _ := r.space()
		if c != ',' && c != closing {
			return errBroken
		}
		r.pos++
		if c == closing {
			return nil
		}
		_, _ = r.space()
	}
}

// colon reads the colon between a name and its value, and the white space
// around it.
func (r *lineReader) colon() error {
	if c, _ := r.space(); c != ':' {
		return errBroken
	}
	r.pos++
	_, _ = r.space()
	return nil
}

// value reads the value that is next, which depth lists and objects are
// around.
func (r *lineReader) value(depth int) error {
	c, _ := r.peek()
	switch {
	case c == '"':
		return r.str()
	case c != '[' && c != '{':
		return r.scalar()
	case depth == jsonval.MaxDepthLimit:
		return errBroken
	case c == '[':
		return r.sequence(']', func() error { return r.value(depth + 1) })
	default:
		return r.sequence('}', func() error {
			if c, _ := r.peek(); c != '"' {
				return errBroken
			}
			if err := r.str(); err != nil {
				return err
			}
			if err := r.colon(); err != nil {
				return err
			}
			return r.value(depth + 1)
		})
	}
}

// str reads the string that is next.
func (r *lineReader) str() error {
	r.pos++
	for {
		i := r.pos
		for i < len(r.buf) && r.buf[i] >= ' ' && r.buf[i] != '"' && r.buf[i] != '\\' {
			i++
		}
		r.pos = i
		if i == len(r.buf) {
			if !r.fill() {
				return errBroken
			}
			continue
		}
		switch r.buf[i] {
		case '"':
			r.pos++
			return nil
		case '\\':
			r.pos++
			if c, _ := r.peek(); bytes.IndexByte([]byte(`"\/bfnrtu`), c) < 0 {
				return errBroken
			}
			r.pos++
		default:
			// A control character.
			return errBroken
		}
	}
}

// scalar reads the number, true, false or null that is next.
func (r *lineReader) scalar() error {
	r.scratch = r.scratch[:0]
	for {
		i := r.pos
		for i < len(r.buf) && isScalarByte(r.buf[i]) {
			i++
		}
		part := r.buf[r.pos:i]
		r.pos = i
		if len(r.scratch)+len(part) > maxScalarBytes {
			return errBroken
		}
		r.scratch = append(r.scratch, part...)
		if i < len(r.buf) || !r.fill() {
			break
		}
	}
	switch s := string(r.scratch); s {
	case "true", "false", "null":
		return nil
	default:
		if !jsonval.ValidNumber(s) {
			return errBroken
		}
		return nil
	}
}

// isScalarByte reports whether c may be part of a number or a literal.
func isScalarByte(c byte) bool {
	return (c >= '0' && c <= '9') || (c >= 'a' && c <= 'z') || c == '-' || c == '+' || c == '.' || c == 'E'
}

// attributeValues returns the members of the access record that has the
// attributes v, a decoded list of OTLP KeyValue objects.
func attributeValues(v any) memberFunc {
	return func(name string) (any, bool, error) {
		list, ok := v.([]any)
		if !ok {
			return nil, true, fmt.Errorf("%s: %w", memberAttributes, errValue)
		}
		var found any
		seen := false
		for _, e := range list {
			key, raw := keyValue(e)
			if key != name {
				continue
			}
			if seen {
				return nil, true, fmt.Errorf("%s: %w", name, errTwice)
			}
			value, err := anyValue(raw)
			if err != nil {
				return nil, true, fmt.Errorf("%s: %w", name, err)
			}
			found, seen = value, true
		}
		return found, seen, nil
	}
}

// keyValue returns the key and the undecoded value of v, an OTLP KeyValue
// object.
func keyValue(v any) (key, value any) {
	kv, _ := v.(*jsonval.Object)
	key, _ = kv.Get("key")
	value, _ = kv.Get("value")
	return key, value
}

// anyValue returns the tree that v, a decoded OTLP AnyValue in its JSON form
// (https://opentelemetry.io/docs/specs/otlp/#json-protobuf-encoding), stands
// for: what a Node made it of. A value without a member is null.
func anyValue(v any) (any, error) {
	o, ok := v.(*jsonval.Object)
	switch {
	case !ok, o.Len() > 1:
		return nil, errValue
	case o.Len() == 0:
		return nil, nil
	}
	m := o.At(0)
	ok = false
	switch m.Name {
	case "stringValue":
		_, ok = m.Value.(string)
	case "boolValue":
		_, ok = m.Value.(bool)
	case "doubleValue":
		_, ok = m.Value.(json.Number)
	case "intValue":
		return intValue(m.Value)
	case "arrayValue":
		return arrayValue(m.Value)
	case "kvlistValue":
		return kvlistValue(m.Value)
	}
	if !ok {
		return nil, errValue
	}
	return m.Value, nil
}

// intValue returns the number of an intValue: a decimal string, as 64-bit
// integers are in this form, or a number.
func intValue(v any) (any, error) {
	s, ok := v.(string)
	if n, isNumber := v.(json.Number); isNumber {
		s, ok = string(n), true
	}
	n, err := strconv.ParseInt(s, 10, 64)
	if !ok || err != nil {
		return nil, errValue
	}
	return json.Number(strconv.FormatInt(n, 10)), nil
}

// entries returns the values of an arrayValue or a kvlistValue, which one
// without any may leave out.
func entries(v any) ([]any, error) {
	o, ok := v.(*jsonval.Object)
	if !ok {
		return nil, errValue
	}
	list, ok := o.Get("values")
	if !ok || list == nil {
		return nil, nil
	}
	values, ok := list.([]any)
	if !ok {
		return nil, errValue
	}
	return values, nil
}

// arrayValue returns the list of an arrayValue.
func arrayValue(v any) (any, error) {
	values, err := entries(v)
	if err != nil {
		return nil, err
	}
	out := make([]any, len(values))
	for i := range values {
		if out[i], err = anyValue(values[i]); err != nil {
			return nil, err
		}
	}
	return out, nil
}

// kvlistValue returns the object of a kvlistValue.
func kvlistValue(v any) (any, error) {
	values, err := entries(v)
	if err != nil {
		return nil, err
	}
	out := jsonval.NewObject(len(values))
	for _, e := range values {
		key, raw := keyValue(e)
		name, ok := key.(string)
		if !ok || out.Has(name) {
			return nil, errValue
		}
		value, err := anyValue(raw)
		if err != nil {
			return nil, err
		}
		out.Set(name, value)
	}
	return out, nil
}
