// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package dialect

import (
	"math"
	"net/http"
	"strings"

	"github.com/ravindu-rev/ruralz/internal/jsonval"
	"github.com/ravindu-rev/ruralz/pkg/config/v1alpha1"
)

// Input is a request as a surface decoder reads it.
type Input struct {
	Method string
	// Path is the escaped path and Query the raw query.
	Path, Query string
	Header      http.Header
	// Body is the whole body after any content coding was undone. The
	// Request aliases it, so nothing may change it afterwards.
	Body []byte
}

// Options bounds a decode.
type Options struct {
	// MaxCost bounds the memory that a decode takes beside the body, in bytes,
	// all that is gone again at its end included; past it Decode fails with an
	// error that matches jsonval.ErrTooLarge and is no Refusal. A few KiB that
	// every decode takes do not count. Zero means no bound.
	MaxCost int64
	// Memory reserves what the decode takes, piece by piece and MaxCost at the most. Of
	// that Request.Cost stays in use with the Request, and nothing with an error. nil is
	// for a caller that has reserved the bound.
	Memory Memory
	// Dialect returns the dialect of the model that a body names, for a caller whose
	// models speak several: openai and mistral have operations at the same path, whose
	// bodies they do not read alike. named reports whether the model has a name. Decode
	// asks before it reads anything else of the body, and keeps to its own dialect for
	// one that has no such operation, "" included. nil keeps to it always.
	Dialect func(named func(model string) bool) v1alpha1.AIDialect
}

// Decode decodes a request of an ai Upstream with surface: native, whose
// candidates all speak dialect d. It checks what
// docs/architecture/06-ai-llm-gateway.md "Surface decoder" and "Native
// APIs, caps and events" ask of the operation, the query and the body. A
// field the API does not know passes, as does one the provider would
// refuse: the Node reads what it has to act on and leaves the rest to the
// provider.
//
// The error is a Refusal unless the body is past o.MaxCost, or o.Memory has none left.
func Decode(d v1alpha1.AIDialect, in Input, o Options) (*Request, error) {
	e, err := Match(d, in.Method, in.Path)
	if err != nil {
		return nil, err
	}
	return decode(e, false, in, o)
}

// DecodeFacade decodes a request of an ai Upstream with surface: openai:
// Chat Completions, embeddings and the model list, as OpenAI defines them,
// with cache_control on content parts and on the request as an extension
// (docs/architecture/06-ai-llm-gateway.md "OpenAI-compatible façade").
func DecodeFacade(in Input, o Options) (*Request, error) {
	e, err := Match(v1alpha1.AIDialectOpenAI, in.Method, in.Path)
	if err != nil {
		return nil, err
	}
	if e.API != APIChat {
		return nil, refuse("path", "names no operation of the façade")
	}
	// The API of the façade is that of openai, whatever a model speaks.
	o.Dialect = nil
	return decode(e, true, in, o)
}

func decode(e Endpoint, facade bool, in Input, o Options) (*Request, error) {
	// The façade has no query: the Node answers its model list itself, and whole.
	var allowed []string
	if !facade {
		allowed = e.params()
	}
	alt, err := e.checkQuery(in.Query, allowed)
	if err != nil {
		return nil, err
	}
	if e.Operation == OpModels {
		return &Request{Endpoint: e, Facade: facade, query: in.Query, alt: alt}, nil
	}
	d, err := newDecoder(e, facade, in, o)
	if err != nil {
		return nil, err
	}
	d.r.query, d.r.alt = in.Query, alt
	return d.request()
}

// newDecoder indexes the body of a request.
func newDecoder(e Endpoint, facade bool, in Input, o Options) (*decoder, error) {
	if c := in.Header.Get("Content-Encoding"); c != "" && !strings.EqualFold(c, "identity") {
		return nil, refuse("header.content-encoding", "names a coding of the body")
	}
	if e.API == APIInvoke {
		if err := checkInvoke(in.Header); err != nil {
			return nil, err
		}
	}
	b := budget{max: o.MaxCost, memory: o.Memory}
	x, err := jsonval.NewIndex(in.Body, b.indexing(jsonval.IndexOptions{}))
	if err != nil {
		return nil, refuseBody(err)
	}
	if x.Kind(0) != jsonval.KindObjectStart {
		return nil, refuse("", "is not a JSON object")
	}
	if o.Dialect != nil && !e.ModelInPath {
		model := x.Get(0, "model")
		named := func(name string) bool { return model != jsonval.NoPos && x.Is(model, name) }
		if to, err := Match(o.Dialect(named), in.Method, in.Path); err == nil {
			e = to
		}
	}
	guardrail := e.namesGuardrail(in.Header)
	if guardrail {
		if err := checkGuardrail(in.Header); err != nil {
			return nil, err
		}
	}
	r := &Request{Endpoint: e, Facade: facade, Model: e.Model, Stream: e.Stream, Content: Content{Body: in.Body}, guardrail: guardrail}
	d := &decoder{walker: walker{x: x, budget: b}, r: r, c: &r.Content, message: -1}
	if d.open(nil); d.err != nil {
		return nil, d.err
	}
	// The index and the accounts are gone once the request is decoded.
	d.scratch = d.cost
	return d, nil
}

// request reads the body.
func (d *decoder) request() (*Request, error) {
	r := d.r
	r.top = d.counted(0)
	switch r.API {
	case APIChat:
		d.chat()
	case APIResponses:
		d.responses()
	case APIMessages:
		d.messages()
	case APIGemini:
		d.gemini()
	case APIConverse:
		d.converse()
	case APIOllama:
		d.ollama()
	case APIInvoke:
		d.invoke()
	default:
		d.err = refuse("path", "names an API that the Node does not read")
	}
	d.sweep(0)
	d.join(new(flow), nil)
	if d.err == nil && r.Model == "" && !d.draft {
		d.err = refuse("model", "is missing")
	}
	if d.err != nil {
		return nil, d.err
	}
	switch {
	case !r.Facade:
	case r.Operation == OpEmbed:
		r.size.entries = d.x.Entries()
	default:
		r.size = measure(d.x)
	}
	r.cost = d.cost - d.scratch
	return r, nil
}

// decoder reads one body, a request's or an answer's, into c.
//
// It accounts for all of it. Whatever it reads as text, records as media, as
// a reference, a tool or a stored ID, or knows to hold no input, it marks in
// known; sweep then reads every string and every member name without a mark
// as text. So a field that nobody thought of is inspected, and one stays out
// of sight of a detector only where the code says so
// (docs/architecture/06-ai-llm-gateway.md "Uninspected input").
//
// Once the walker has failed, get finds nothing and add adds nothing.
type decoder struct {
	walker
	r     *Request
	c     *Content
	known []uint64

	// message, block and role are those of the parts being read, repeat and
	// source their Repeat and their Source. Parts outside every message count in
	// outside.
	message, block int
	outside        int
	role           Role
	repeat, source bool
	// row is the text of the list of parts at hand that the next part may go on with.
	row row

	// caller names the functionCall of Gemini that was read last in a request, and
	// calling says that the next one goes on with it.
	caller  Run
	calling bool

	// brief is set for a reader that has to know no more of the parts than
	// whether one of them is content: only the last one is kept, in last, and
	// no text of any. some reports that one before it was content.
	brief, some bool
	last        Part
}

// open starts the accounts of the text that x holds, in the storage of
// known where that has the room. Where they would go over the budget, there
// are none, and err says so.
func (d *decoder) open(known []uint64) {
	entries := d.x.Entries()
	nodes := int64(entries) * jsonval.IndexEntryBytes
	// What an Index takes beside its entries goes in pieces of any size.
	keys := d.x.Cost() - nodes
	n := (entries + 63) / 64
	if d.charge(taken(nodes) + keys + keys/4 + taken(8*int64(n))); d.err != nil {
		return
	}
	if cap(known) < n {
		known = make([]uint64, n)
	}
	d.known = known[:n]
	clear(d.known)
}

// mark accounts for the one value or member name at p.
func (d *decoder) mark(p jsonval.Pos) { d.known[p>>6] |= 1 << (p & 63) }

// marked reports whether the value or name at p is accounted for.
func (d *decoder) marked(p jsonval.Pos) bool { return d.known[p>>6]&(1<<(p&63)) != 0 }

// claim accounts for the value at p and everything in it. The caller has
// recorded what it is.
func (d *decoder) claim(p jsonval.Pos) {
	for q := range d.all(p) {
		d.mark(q)
	}
}

// setting accounts for the value at p of a field that holds no input: a
// number, a switch, or one of the few words that the API defines for it, or
// an array of those. A string that is no plain word is left to sweep, so no
// text hides in such a field.
func (d *decoder) setting(p jsonval.Pos) {
	switch d.x.Kind(p) {
	case jsonval.KindString:
		if plainWord(d.word(p)) {
			d.mark(p)
		}
	case jsonval.KindNumber:
		d.mark(p)
	case jsonval.KindArrayStart:
		for _, e := range d.elements(p) {
			d.setting(e)
		}
	default:
	}
}

// shape accounts for names of the API at any depth of the value at p: those
// in names, whose values are read or swept, and those in words, which hold
// settings. It is for objects whose members the API names, all of them: in
// a schema or in the arguments of a tool the same names are the client's.
func (d *decoder) shape(p jsonval.Pos, names, words string) {
	for q := range d.all(p) {
		if d.x.Kind(q) != jsonval.KindName {
			continue
		}
		if name := d.word(q); d.names(words, name) {
			d.mark(q)
			d.setting(q + 1)
		} else if d.names(names, name) {
			d.mark(q)
		}
	}
}

// names reports whether name is one of fields, separated by spaces, as the API
// at hand writes it: Gemini takes a field under two names.
func (d *decoder) names(fields string, name []byte) bool {
	if d.r.API != APIGemini {
		return has(fields, name)
	}
	for f := range strings.SplitSeq(fields, " ") {
		if f != "" && protoField(name, f) {
			return true
		}
	}
	return false
}

// opaque accounts for a signature or for content that only the provider can
// read, which is base64.
func (d *decoder) opaque(p jsonval.Pos) {
	if d.x.Kind(p) == jsonval.KindString && madeOf(d.inside(p), wordBytes+"=", 0, math.MaxInt) {
		d.mark(p)
	}
}

// sweep reads what nothing has accounted for in the value at p as text
// beside the content: a member that the API did not have when this release
// was built, with its name, and every string left over elsewhere.
func (d *decoder) sweep(p jsonval.Pos) {
	// The last name in front of an element of an array is that of the
	// array, as long as the array goes on.
	field := jsonval.NoPos
	for q := range d.all(p) {
		kind := d.x.Kind(q)
		if kind == jsonval.KindName {
			field = q
		}
		switch {
		case d.marked(q):
		case kind == jsonval.KindString && field != jsonval.NoPos && d.span(q).End <= d.span(field+1).End:
			d.value(KindOther, d.label(field), q)
		case kind == jsonval.KindString:
			d.value(KindOther, d.nameOf(p), q)
		case kind == jsonval.KindName:
			d.unknown(q)
		}
	}
}

// unknown reads the member with the name at k as one part. Where something
// else has read the value, the part is the name alone.
func (d *decoder) unknown(k jsonval.Pos) {
	plain := plainWord(d.word(k))
	switch d.x.Kind(k + 1) {
	case jsonval.KindNumber, jsonval.KindTrue, jsonval.KindFalse, jsonval.KindNull:
		// Neither the value nor a plain name is text.
		if plain {
			d.mark(k)
			return
		}
	default:
	}
	if d.lenient && plain {
		d.mark(k)
		if d.plain(k + 1); d.unread(k + 1) {
			d.value(KindOther, d.label(k), k+1)
		}
		return
	}
	first := len(d.c.Texts) + 1
	p := d.add(KindOther, d.label(k), k+1)
	d.scalar(k, FormName)
	d.scalars(k + 1)
	if len(d.c.Texts) == first {
		p.Value = d.span(k)
	}
}

// plain accounts for the member names in the value at v of an answer. The
// provider chose them, but for those in the arguments and the results of
// tools, and a redaction must not touch them. One that is no plain word is
// text all the same.
func (d *decoder) plain(v jsonval.Pos) {
	for q := range d.all(v) {
		if d.x.Kind(q) == jsonval.KindName && plainWord(d.word(q)) {
			d.mark(q)
		}
	}
}

// unread reports whether the value at v has a text that nothing has
// accounted for.
func (d *decoder) unread(v jsonval.Pos) bool {
	for q := range d.all(v) {
		switch d.x.Kind(q) {
		case jsonval.KindName, jsonval.KindString, jsonval.KindNumber:
			if !d.marked(q) {
				return true
			}
		default:
		}
	}
	return false
}

// nameOf returns the name of the member with the value at p, and "" for an
// element of an array.
func (d *decoder) nameOf(p jsonval.Pos) string {
	if p == 0 || d.x.Kind(p-1) != jsonval.KindName {
		return ""
	}
	return d.label(p - 1)
}

// get returns the value at the end of a path of member names from p on, as
// Index.Get does.
func (d *decoder) get(p jsonval.Pos, path ...string) jsonval.Pos {
	for _, name := range path {
		if d.err != nil {
			return jsonval.NoPos
		}
		if p = d.x.Get(p, name); p == jsonval.NoPos {
			return p
		}
		d.mark(p - 1)
	}
	return p
}

// counted returns the object p as what an edit adds members to, which has to
// know how many there are.
func (d *decoder) counted(p jsonval.Pos) list {
	in := list{span: d.span(p)}
	if d.err == nil {
		in.n = d.x.Len(p)
	}
	return in
}

// member returns the member of the object at p that has the name k and the
// value v.
func (d *decoder) member(p, k, v jsonval.Pos) slot {
	return slot{Span{d.span(k).Start, d.span(v).End}, d.span(p).Start}
}

// element returns the element at e of the array at p.
func (d *decoder) element(p, e jsonval.Pos) slot { return slot{d.span(e), d.span(p).Start} }

// name returns the member name at k for a switch over the names of an
// object: the one of known, a list separated by spaces, that it is, and "" for
// any other. It refuses one that differs from one of known in case only: some
// parsers read it as that field and others do not
// (docs/architecture/06-ai-llm-gateway.md "Surface decoder").
func (d *decoder) name(k jsonval.Pos, known string) string {
	word := d.word(k)
	if name := pick(known, word); name != "" {
		d.mark(k)
		return name
	}
	if folds(known, word) {
		d.refuse(k, "differs from a field of the API in case only")
	}
	return ""
}

// fields does what name does for every member of the object at p, whose
// values the caller then gets one by one.
func (d *decoder) fields(p jsonval.Pos, known string) {
	for k := range d.members(p) {
		d.name(k, known)
	}
}

// outline does what fields does for an object whose other members are the
// client's, such as the definition of a tool: the names in known are the
// API's and no text, and those in words, which known has too, hold settings.
func (d *decoder) outline(p jsonval.Pos, known, words string) {
	for k, v := range d.members(p) {
		if has(words, d.name(k, known)) {
			d.setting(v)
		}
	}
}

// typeOf returns the type that the object at p says it has, and * for one
// that is no plain word, which no API defines.
func (d *decoder) typeOf(p jsonval.Pos) string {
	t := d.get(p, "type")
	if d.setting(t); d.x.Kind(t) != jsonval.KindString {
		return ""
	}
	return d.label(t)
}

// choices refuses more than one answer to a request: n or candidateCount.
func (d *decoder) choices(p jsonval.Pos) {
	if v, ok := d.integer(p, true); ok && v > 1 {
		d.refuse(p, "asks for more than one choice")
	}
}

// The reasons to refuse what is up to the operator, where several fields have the same.
const (
	otherModels  = "names other models, which is up to the operator"
	otherModel   = "chooses another model, which is up to the operator"
	otherAccount = "names an account, which is up to the operator"
	otherProject = "names a project, which is up to the operator"
	otherStore   = "names where the provider stores the answer, which is up to the operator"
)

// forbid refuses a field with which a request goes around the configuration of the
// operator, so that its usage, its cost or its residency could not be held to that
// (docs/architecture/06-ai-llm-gateway.md "Native passthrough"). One that is null was
// not sent.
func (d *decoder) forbid(p jsonval.Pos, reason string) {
	if d.present(p) {
		d.refuse(p, reason)
	}
}

// model reads the field that names the model. In a draft it is no text either way,
// whatever the client has put there, since the step says which model it calls.
func (d *decoder) model(p jsonval.Pos) {
	if d.draft {
		d.claim(p)
		return
	}
	if d.string(p) {
		d.mark(p)
		d.r.Model, d.r.model = d.copied(p), d.span(p)
		if d.r.Model == "" {
			d.refuse(p, "is empty")
		}
	}
}

// outputCap records the member k of the object at p as a cap on output with
// the value v. A cap below zero is none where unlimited says so.
func (d *decoder) outputCap(p, k, v jsonval.Pos, quoted, unlimited bool) {
	f := capField{d.member(p, k, v), d.span(k), d.span(v)}
	if in := d.r.cap.object.span; in.End > 0 && in.Start == f.in && d.x.Is(k, d.r.cap.name) {
		d.r.cap.value = f.value
	} else {
		d.r.capNames = push(&d.walker, d.r.capNames, f, capFieldSize)
	}
	n, ok := d.integer(v, quoted)
	if !ok || n < 0 && unlimited {
		return
	}
	if n < 0 {
		d.refuse(v, "is below zero")
	}
	if d.r.OutputCap == nil || n < *d.r.OutputCap {
		d.r.OutputCap = new(n)
	}
}

// field says where the member name of the object at p goes or sits, the
// object being the member outer of the body.
func (d *decoder) field(outer string, p jsonval.Pos, name string) place {
	out := place{name: name, outer: outer}
	switch d.x.Kind(p) {
	case jsonval.KindObjectStart:
		out.object = d.counted(p)
		if v := d.get(p, name); v != jsonval.NoPos {
			out.value = d.span(v)
		}
	case jsonval.KindNull:
		out.null = d.span(p)
	default:
	}
	return out
}

// topField says the same of a member of the body itself.
func (d *decoder) topField(name string) place {
	out := place{object: d.r.top, name: name}
	if v := d.get(0, name); v != jsonval.NoPos {
		out.value = d.span(v)
	}
	return out
}

// at returns the number that the next part has in its message or outside of them.
func (d *decoder) at() *int {
	if d.message < 0 {
		return &d.outside
	}
	return &d.block
}

// add appends a part that is the value v, or that no value of its own holds.
// It returns the part until the next one is added.
func (d *decoder) add(k Kind, typ string, v jsonval.Pos) *Part {
	block := d.at()
	p := Part{
		Kind: k, Role: d.role, Repeat: d.repeat, Source: d.source && k.Class() == "", Message: d.message, Block: *block, Type: typ,
	}
	if v != jsonval.NoPos {
		p.Value = d.span(v)
	}
	if d.brief {
		d.some = d.filled()
		d.last = p
		*block++
		return &d.last
	}
	if d.c.Parts = push(&d.walker, d.c.Parts, p, partSize); d.err != nil {
		return new(Part)
	}
	*block++
	return &d.c.Parts[len(d.c.Parts)-1]
}

// filled reports whether a part read so far is content.
func (d *decoder) filled() bool {
	if d.some || d.c.filled(&d.last) {
		return true
	}
	for i := range d.c.Parts {
		if d.c.filled(&d.c.Parts[i]) {
			return true
		}
	}
	return false
}

// uninspected adds the value at p as a part whose content no detector can
// read: media in the body, or input that it only names.
func (d *decoder) uninspected(k Kind, typ string, p jsonval.Pos) {
	if !d.present(p) {
		return
	}
	d.add(k, typ, p)
	if !d.lenient || k == KindMedia {
		// Of an answer, what is not read here is text for sweep to find.
		d.claim(p)
	}
}

// stored adds the value at v as input that the provider has in store, under
// the ID at id.
func (d *decoder) stored(typ string, v, id jsonval.Pos, returned bool) {
	d.uninspected(KindReference, typ, v)
	d.storedID(id, returned)
}

// text adds the string v as a part of its own. A value of another kind is
// refused, a missing or null one is none.
func (d *decoder) text(k Kind, typ string, v jsonval.Pos) {
	if d.string(v) {
		d.add(k, typ, v)
		d.scalar(v, FormString)
	}
}

// value adds v, whatever it is, as one part: every string, member name and
// number in it is a text of its own.
func (d *decoder) value(k Kind, typ string, v jsonval.Pos) *Part {
	if !d.present(v) {
		return nil
	}
	p := d.add(k, typ, v)
	d.scalars(v)
	return p
}

// logprobs adds log probabilities, which repeat the text beside them token by
// token: a list of tokens, or an object that holds such lists. A redaction
// of that text empties the lists, since no detector finds in them what
// several tokens make.
func (d *decoder) logprobs(v jsonval.Pos) {
	kind := d.x.Kind(v)
	if kind != jsonval.KindArrayStart && kind != jsonval.KindObjectStart {
		return
	}
	d.shape(v, "content refusal token top_logprobs chosenCandidates topCandidates candidates",
		"bytes logprob token_id tokenId logProbability logProbabilitySum")
	d.value(KindOther, "logprobs", v).Repeat = true
	if kind == jsonval.KindArrayStart {
		d.logprobList(v)
		return
	}
	for _, e := range d.members(v) {
		d.logprobList(e)
	}
}

// logprobList records the list or the object at v as one that a redaction
// empties.
func (d *decoder) logprobList(v jsonval.Pos) {
	if k := d.x.Kind(v); !d.brief && (k == jsonval.KindArrayStart || k == jsonval.KindObjectStart) {
		d.c.logprobs = push(&d.walker, d.c.logprobs, d.span(v), spanSize)
	}
}

// scalars adds the texts of everything in v that nothing else has accounted
// for to the last part, so that no string is in two texts.
func (d *decoder) scalars(v jsonval.Pos) {
	for q := range d.all(v) {
		if !d.marked(q) {
			d.scalar(q, FormString)
		}
	}
}

// scalar adds the text at p to the last part. A member name and a number
// have a form of their own, and any other value but a string is no text.
func (d *decoder) scalar(p jsonval.Pos, f Form) {
	t := d.x.Token(p)
	switch t.Kind {
	case jsonval.KindString:
	case jsonval.KindName:
		f = FormName
	case jsonval.KindNumber:
		f = FormNumber
	default:
		return
	}
	if d.mark(p); d.brief {
		return
	}
	d.c.Texts = push(&d.walker, d.c.Texts, Text{
		Span: Span{t.Offset, t.End}, Part: int32(len(d.c.Parts) - 1), //nolint:gosec // a part takes more than one byte of a body of at most MaxInt32
		Form: f, Escaped: t.Escaped,
	}, textSize)
}

// call adds a tool call. Its name is a text as well, since the model reads
// it, and so is its ID, which the client chooses; args is the string or the
// value that holds the arguments.
func (d *decoder) call(typ string, id, name, args jsonval.Pos) {
	p := d.add(KindToolCall, typ, args)
	p.ID, p.Name = d.idSpan(id), d.idSpan(name)
	d.callID(id)
	d.scalars(name)
	if d.x.Kind(args) == jsonval.KindString {
		d.scalar(args, FormJSON)
		return
	}
	d.scalars(args)
}

// callID accounts for the ID of a tool call. In a request the client has
// chosen it, so it is a text; in an answer the provider has.
func (d *decoder) callID(id jsonval.Pos) {
	if d.lenient {
		d.setting(id)
	}
	d.scalars(id)
}

// customCall adds the call of a custom tool, whose input is plain text.
func (d *decoder) customCall(typ string, id, name, input jsonval.Pos) {
	p := d.add(KindToolCall, typ, input)
	p.ID, p.Name = d.idSpan(id), d.idSpan(name)
	d.callID(id)
	d.scalars(name)
	d.scalars(input)
}

// result marks the parts from first on as the answer to a tool call. The
// ID and the name of the tool are texts of the last of them, which has to
// be one with text: where the answer is empty or ends in media, a part
// without a value takes them.
func (d *decoder) result(typ string, first int, id, name jsonval.Pos) {
	kind := KindReference
	for i := first; i < len(d.c.Parts); i++ {
		p := &d.c.Parts[i]
		if p.Kind == KindText {
			p.Kind = KindToolResult
		}
		p.ID, p.Name, kind = d.idSpan(id), d.idSpan(name), p.Kind
	}
	if kind != KindToolResult {
		p := d.add(KindToolResult, typ, jsonval.NoPos)
		p.ID, p.Name = d.idSpan(id), d.idSpan(name)
	}
	d.scalars(id)
	d.scalars(name)
}

// idSpan returns the place of a string, and nothing for any other value.
func (d *decoder) idSpan(p jsonval.Pos) Span {
	if d.x.Kind(p) != jsonval.KindString {
		return Span{}
	}
	return d.span(p)
}

// function records the function tool that the object at p defines, under the
// name that the string at name has. The definition is text the model reads, all
// but the names of the API in it, which the caller has marked.
func (d *decoder) function(p, name jsonval.Pos) {
	d.offer(p, d.copied(name), false)
	d.apart(func() { d.value(KindToolDefinition, "tool", p) })
}

// serverTool records the entry at p of the tools that the provider runs, or
// that the API did not have when this release was built.
func (d *decoder) serverTool(p jsonval.Pos, name string) {
	d.offer(p, name, true)
	d.claim(p)
}

func (d *decoder) offer(p jsonval.Pos, name string, server bool) {
	d.r.Tools = push(&d.walker, d.r.Tools, Tool{Name: name, Server: server, Value: d.span(p)}, toolSize)
}

// apart runs add for parts outside the messages.
func (d *decoder) apart(add func()) {
	message, role := d.message, d.role
	d.message, d.role = -1, RoleNone
	add()
	d.message, d.role = message, role
}

// sources runs add for the parts of a document or a search result.
func (d *decoder) sources(add func()) {
	source := d.source
	d.source = true
	add()
	d.source = source
}

// schema adds the form the answer has to have.
func (d *decoder) schema(typ string, v jsonval.Pos) {
	d.apart(func() { d.value(KindSchema, typ, v) })
}

// storedID records the string p as the ID of stored provider state. An ID
// is a plain word; anything else in its place is text as well, unless the
// caller claims it with what it is a part of. An answer has its IDs where
// answer.minted and answer.repeated read them, and nowhere else.
func (d *decoder) storedID(p jsonval.Pos, returned bool) {
	if !d.string(p) {
		return
	}
	if d.setting(p); d.lenient {
		return
	}
	id := StoredID{ID: d.copied(p), Returned: returned, Value: d.span(p)}
	d.r.StoredIDs = push(&d.walker, d.r.StoredIDs, id, storedIDSize)
}

// state records the IDs of stored state at any depth of v outside skip: the
// strings under the member names in returned, a list separated by spaces,
// as IDs that an answer of the Node has given the client, and those under
// the names in foreign, alone or in an array, as IDs it never saw. It is for
// a request, in which every ID has to be found. An answer repeats what the
// client, a model or a tool has written, so nothing in it is an ID for its
// name alone.
func (d *decoder) state(v, skip jsonval.Pos, returned, foreign string) {
	if d.lenient {
		return
	}
	x := d.x
	var out Span
	if skip != jsonval.NoPos {
		out = d.span(skip)
	}
	for p := range d.all(v) {
		if x.Kind(p) != jsonval.KindName {
			continue
		}
		if at := d.span(p).Start; at >= out.Start && at < out.End {
			continue
		}
		mine := has(returned, d.word(p))
		switch {
		case !mine && !has(foreign, d.word(p)):
		case x.Kind(p+1) == jsonval.KindString:
			d.mark(p)
			d.storedID(p+1, mine)
		case x.Kind(p+1) == jsonval.KindArrayStart && !mine:
			for _, e := range d.elements(p + 1) {
				if x.Kind(e) == jsonval.KindString {
					d.storedID(e, false)
				}
			}
		}
	}
}

// marker records the explicit Prompt Cache marker at v, and s as what goes
// away with it.
func (d *decoder) marker(s slot, v jsonval.Pos) {
	d.shape(v, "", "type ttl mode")
	d.r.CacheMarkers++
	d.r.markers = push(&d.walker, d.r.markers, s, slotSize)
}

// memberMarker records the member name of the object at p as a marker, if
// it is there, and returns what it took for one.
func (d *decoder) memberMarker(p jsonval.Pos, name string) (s slot, v jsonval.Pos, ok bool) {
	if v = d.get(p, name); !d.present(v) {
		return slot{}, v, false
	}
	s = d.member(p, v-1, v)
	d.marker(s, v)
	return s, v, true
}

// speaker reads the role of a message. Any other than those the APIs define
// is text, which the template of a model may print.
func (d *decoder) speaker(p jsonval.Pos) {
	if d.string(p) {
		if d.role = chatRole(d.word(p)); d.role != RoleNone {
			d.mark(p)
		}
	}
}

// union returns the member of the object at p that is there, for an object
// that takes one of several, and no name when there is none. Bedrock takes
// an object with two for a mistake, and so does the Node: which of them
// counts would depend on who reads it.
func (d *decoder) union(p jsonval.Pos, known string) (name string, v jsonval.Pos) {
	v = jsonval.NoPos
	for k, e := range d.members(p) {
		n := d.name(k, known)
		if !d.present(e) {
			continue
		}
		if v != jsonval.NoPos {
			d.refuse(k, "is a second member of an object that takes one")
			break
		}
		if name, v = n, e; name == "" {
			name = "*"
			if l := d.label(k); l != "" {
				name = l
			}
		}
	}
	return name, v
}
