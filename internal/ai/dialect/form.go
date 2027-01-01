// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package dialect

import (
	"bytes"
	"crypto/sha256"
	"hash"
	"hash/maphash"
	"math"
	"strconv"
	"unicode/utf8"

	"github.com/ravindu-rev/ruralz/internal/jsonval"
	"github.com/ravindu-rev/ruralz/pkg/config/v1alpha1"
)

// form is a request to the façade, of Chat Completions or of Responses, in the
// terms that every dialect shares: the one internal form between the decoder of
// the façade and the encoders of the dialects
// (docs/architecture/06-ai-llm-gateway.md "OpenAI-compatible façade").
//
// Its positions are those of the index of the body, so an encoder copies the
// strings of the client as they are. A position of 0 is that of the body
// itself and stands for a field that the client did not send, as null does.
//
// Everything in the body is in the form, or is one of the fields that the
// design leaves out since the answer is the same without them. A member that
// OpenAI does not define, or that the dialect of the candidate has nothing
// for, is refused, and nothing is sent.
//
// The lists of a form take their memory at once, as formSize says it, and
// nothing else of a form depends on the size of a request: an encoder reads a
// string where it stands and writes it piece by piece, be it text in base64.
type form struct {
	walker
	// api is that of the client, APIChat or APIResponses.
	api API
	// to is the operation of the provider, target its own name of the model,
	// and can what its dialect has fields for.
	to     Endpoint
	target string
	can    abilities
	// limit is C, or nil, cacheKey the prompt_cache_key to send, or "", and guardrail the
	// one that the header names.
	limit     *int64
	cacheKey  string
	guardrail Guardrail

	// size counts the entries of the lists. With counting set the form has
	// nothing but these numbers.
	size     formSize
	counting bool
	// checked is set once an encoder has been through the whole request, which
	// finds nothing more to refuse in its media then.
	checked bool

	// turns are the messages in their order. What each of them holds is a
	// range of pieces and of calls.
	turns  []turn
	pieces []piece
	calls  []toolCall
	// callAt finds the last call with an ID among those read so far.
	callAt table

	// tools are the functions that the client offers, which offered finds by
	// their names.
	tools   []toolDef
	offered table
	// With limited set the model may call those in only and no others.
	limited bool
	only    table
	choice  toolChoice
	// chosen is the name of the one function that choiceNamed asks for.
	chosen jsonval.Pos
	// serial asks for one call at a time.
	serial bool
	// legacy reports the functions that OpenAI had before it had tools.
	legacy bool

	temperature, topP, presence, frequency jsonval.Pos
	seed, topLogprobs                      *int64
	logprobs                               bool
	effort, metadata                       jsonval.Pos
	stops                                  []jsonval.Pos
	answer                                 answerForm

	// marker is the cache_control of the request itself. marked counts all
	// explicit markers of the Prompt Cache, and kept those that the provider
	// gets. With unmarked none are sent, by the configuration of the model.
	marker       jsonval.Pos
	marked, kept int
	unmarked     bool

	// recall is what a Responses request says about reasoning, that of the
	// conversation and that of the answer.
	recall

	// head is what the data URL at hand has in front of its data.
	head [maxMediaType + utf8.UTFMax]byte
	// arguments checks those of the calls.
	arguments jsonval.ObjectChecker
	// old is the ID of a call that has none, for callID. sum, text and made
	// serve fit, for the hash of an ID, for reading the ID and for the one that
	// takes its place.
	old  [len("call_") + 20]byte
	sum  hash.Hash
	text jsonval.Unescaper
	made [sha256.Size]byte
}

// formSize is what the lists of a form for one body have room for.
type formSize struct {
	// entries is the number of values and names in the body.
	entries                                  int
	turns, pieces, calls, tools, stops, only int
	// names bounds the member names in the arguments of any one call.
	names int
}

// The sizes of the entries of a form, in bytes.
const (
	turnSize      = 32
	pieceSize     = 20
	toolCallSize  = 28
	toolDefSize   = 20
	posSize       = 4
	tableSlotSize = 8
)

// cost returns the memory that a form of the size takes for its lists.
func (s formSize) cost() int64 {
	n := int64(0)
	for _, l := range [...]struct{ entries, size int }{
		{s.entries, jsonval.IndexEntryBytes},
		{s.turns, turnSize},
		{s.pieces, pieceSize},
		{s.calls, toolCallSize},
		{tableSlots * s.calls, tableSlotSize},
		{s.tools, toolDefSize},
		{tableSlots * s.tools, tableSlotSize},
		{s.stops, posSize},
		{tableSlots * s.only, tableSlotSize},
		{s.names, jsonval.NameBytes},
	} {
		n += taken(int64(l.entries) * int64(l.size))
	}
	return n
}

// turn is one message.
type turn struct {
	at            jsonval.Pos
	role          Role
	pieces, calls run
	// For a message of RoleTool, call is the position of the call whose result
	// it has, and tool the name of the function, where it says that. Any other
	// has a call of -1.
	call int32
	tool jsonval.Pos
}

// run is a range of positions in a slice of a form.
type run struct{ from, to int32 }

// piece is one text or one medium of a message.
type piece struct {
	kind pieceKind
	at   jsonval.Pos
	// value is the string with the text, the URL or the data. For reasoning it is
	// the encrypted_content.
	value jsonval.Pos
	// note is the name of a file, the format of a sound or the detail of an
	// image. For reasoning it is the text that the client has of it, and for a
	// text the reasoning that Gemini has signed it with, or 0.
	note jsonval.Pos
	// marker is its cache_control.
	marker jsonval.Pos
}

// pieceKind says what a piece is.
type pieceKind uint8

const (
	pieceText pieceKind = iota
	// pieceImage is an image, in a data URL or elsewhere.
	pieceImage
	// pieceAudio is a sound in base64, and pieceClip one in a data URL.
	pieceAudio
	pieceClip
	// pieceFile is a file in a data URL, and pieceLink one that is elsewhere.
	pieceFile
	pieceLink
	// pieceThought is reasoning that goes back to the model that it is from.
	pieceThought
	// pieceKept is reasoning that has its place beside a call or a text.
	pieceKept
	// The provider gets none of the reasoning of the last three kinds: another
	// candidate has made it, or it is bound to another conversation than this
	// one, or nothing comes behind it.
	pieceForeign
	pieceChanged
	pieceCut
)

// silent reports whether a message has nothing from the piece itself.
func (k pieceKind) silent() bool { return k >= pieceKept }

// toolCall is one call of a function in a message of the model.
type toolCall struct {
	at, id, name, args jsonval.Pos
	// signature is the thought signature that a call of Gemini came with.
	signature jsonval.Pos
	// turn is the position of the message, which names a call without an ID.
	turn int32
	// answered reports that a message has its result.
	answered bool
}

// toolDef is one function that the client offers.
type toolDef struct {
	at, name, description, parameters jsonval.Pos
	strict                            bool
}

// toolChoice says whether the model has to call a tool.
type toolChoice uint8

const (
	choiceAuto toolChoice = iota
	choiceNone
	choiceRequired
	choiceNamed
)

// answerForm is the response_format.
type answerForm struct {
	// kind is json_object, json_schema or "" for plain text.
	kind                          string
	at, name, description, schema jsonval.Pos
	strict                        bool
}

// abilities say which fields of the façade a dialect has a counterpart for,
// among those that not all of them have.
type abilities struct {
	// temperature is the largest one that the dialect takes.
	temperature float64
	// penalties are frequency_penalty and presence_penalty.
	penalties, logprobs bool
	// seed is the largest seed that the dialect takes, and lowSeed the
	// smallest one. Both are 0 where it takes none.
	lowSeed, seed int64
	// jsonObject is the response_format json_object, any JSON at all.
	jsonObject bool
	// audio is a sound in a message of the user.
	audio bool
	// strict is a function whose arguments must follow its schema, forced a
	// tool_choice of required or of one function, and serial a
	// parallel_tool_calls of false.
	strict, forced, serial bool
}

// abilitiesOf returns the abilities of dialect d, as the documents of its API
// have them. The encoders say the rest.
func abilitiesOf(d v1alpha1.AIDialect) abilities {
	switch d {
	case v1alpha1.AIDialectAnthropic:
		return abilities{temperature: 1, strict: true, forced: true, serial: true}
	case v1alpha1.AIDialectGemini:
		return abilities{
			temperature: 2, penalties: true, lowSeed: math.MinInt32, seed: math.MaxInt32, logprobs: true,
			jsonObject: true, audio: true, strict: true, forced: true,
		}
	case v1alpha1.AIDialectBedrock:
		return abilities{temperature: 1, audio: true, strict: true, forced: true}
	case v1alpha1.AIDialectMistral:
		return abilities{
			temperature: 1.5, penalties: true, seed: math.MaxInt64, logprobs: true,
			jsonObject: true, audio: true, strict: true, forced: true, serial: true,
		}
	default:
		// Ollama leaves out what it does not know without a word, so a field
		// that it ignores is one that it does not have.
		return abilities{
			temperature: 2, penalties: true, lowSeed: math.MinInt64, seed: math.MaxInt64, logprobs: true,
			jsonObject: true, audio: true,
		}
	}
}

// measure returns the size of a form for the body that x is of, a request of the
// API a, whichever the dialect: what the same reading of the body counts that
// newForm does for one.
func measure(x *jsonval.Index, a API) formSize {
	f := &form{walker: walker{x: x, lenient: true}, api: a, counting: true, can: abilities{audio: true}}
	f.fields()
	f.size.entries = x.Entries()
	return f.size
}

// newForm returns a form for the attempt a at the operation to, with the index
// of the body of r and nothing else of it. The decoder has read the body under
// the strict rules.
func newForm(r *Request, to Endpoint, a Attempt) (*form, error) {
	x := new(jsonval.Index)
	if err := x.Reset(r.Body, jsonval.IndexOptions{Entries: r.size.entries, AllowDuplicateNames: true}); err != nil {
		return nil, refuseBody(err)
	}
	f := &form{
		walker: walker{x: x}, api: r.API, to: to, target: a.Model, can: abilitiesOf(to.Dialect),
		limit: a.OutputCap, cacheKey: a.PromptCacheKey, unmarked: a.DisablePromptCache, guardrail: r.guardrail,
	}
	if f.cacheKey == "" {
		f.cacheKey = r.PromptCacheKey
	}
	if a.Guardrail != nil {
		f.guardrail = *a.Guardrail
	}
	if r.API == APIResponses {
		f.maker = makerOf(a.Account, to.Dialect, a.Model)
	}
	return f, nil
}

// read reads the body, whose lists are of size n.
func (f *form) read(n formSize) {
	f.turns = make([]turn, 0, n.turns)
	f.pieces = make([]piece, 0, n.pieces)
	f.calls, f.callAt = make([]toolCall, 0, n.calls), newTable(f.x, n.calls)
	f.tools, f.offered = make([]toolDef, 0, n.tools), newTable(f.x, n.tools)
	f.stops, f.only = make([]jsonval.Pos, 0, n.stops), newTable(f.x, n.only)
	f.arguments.Grow(n.names)
	if f.fields(); f.err != nil {
		return
	}
	if len(f.turns) == 0 {
		f.missing("messages", "is missing")
	}
	f.check()
	f.remember()
}

// cannot refuses what the dialect of the candidate has nothing for.
func (f *form) cannot(p jsonval.Pos) {
	if !f.lenient {
		f.refuse(p, "has no counterpart in dialect "+string(f.to.Dialect))
	}
}

// missing refuses a request for a field that it does not have, or for several of
// them together. The field has the name that Chat Completions gives it.
func (f *form) missing(field, reason string) {
	if f.err == nil {
		f.err = refuse(f.named(field), reason)
	}
}

// named returns the name that the API of the client has for a field of Chat
// Completions.
func (f *form) named(field string) string {
	if f.api != APIResponses {
		return field
	}
	switch field {
	case "messages":
		return "input"
	case "max_completion_tokens":
		return "max_output_tokens"
	case "tool_choice.allowed_tools":
		return "tool_choice.tools"
	default:
		return field
	}
}

// fields reads the members of the body.
func (f *form) fields() {
	if f.api == APIResponses {
		f.responses()
		return
	}
	for k, v := range f.members(0) {
		if f.present(v) {
			f.field(k, v)
		}
	}
}

// field reads the member k of the body with the value v.
func (f *form) field(k, v jsonval.Pos) {
	switch string(f.word(k)) {
	case "model", "stream", "max_tokens", "max_completion_tokens", "n", "prompt_cache_key":
		// The decoder has read them, and the Attempt says what is sent.
	case "stream_options":
		if f.object(v) {
			f.known(v, "include_usage include_obfuscation")
		}
	case "messages":
		if f.array(v) {
			for _, m := range f.elements(v) {
				if f.object(m) {
					f.message(m)
				}
			}
		}
	case "tools":
		if f.array(v) {
			for _, t := range f.elements(v) {
				if f.object(t) {
					f.tool(t)
				}
			}
		}
	case "functions":
		if f.legacy = true; f.array(v) {
			for _, t := range f.elements(v) {
				if f.object(t) {
					f.function(t)
				}
			}
		}
	case "tool_choice":
		f.toolChoice(v)
	case "function_call":
		if f.legacy = true; f.x.Kind(v) == jsonval.KindString {
			f.choiceWord(v)
		} else if f.object(v) {
			f.known(v, "name")
			f.choice, f.chosen = choiceNamed, f.x.Get(v, "name")
		}
	case "parallel_tool_calls":
		f.serial = !f.bool(v) || f.serial
	case "temperature":
		if f.temperature = v; f.number(v) > f.can.temperature && !f.lenient {
			f.refuse(v, "is above the highest one of dialect "+string(f.to.Dialect))
		}
	case "top_p":
		f.number(v)
		f.topP = v
	case "presence_penalty":
		f.presence = f.penalty(k, v)
	case "frequency_penalty":
		f.frequency = f.penalty(k, v)
	case "seed":
		f.seed = f.counted(v)
		if f.lenient {
			break
		}
		if f.can.seed == 0 {
			f.cannot(k)
		} else if *f.seed < f.can.lowSeed || *f.seed > f.can.seed {
			f.refuse(v, "is outside of the range of dialect "+string(f.to.Dialect))
		}
	case "logprobs":
		if f.logprobs = f.bool(v); f.logprobs && !f.can.logprobs {
			f.cannot(k)
		}
	case "top_logprobs":
		f.topLogprobs = f.counted(v)
	case "stop":
		if f.x.Kind(v) == jsonval.KindString {
			f.stop(v)
		} else if f.array(v) {
			for _, s := range f.elements(v) {
				if f.string(s) {
					f.stop(s)
				}
			}
		}
	case "reasoning_effort":
		if f.string(v) {
			f.effort = v
		}
	case "response_format":
		if f.object(v) {
			f.responseFormat(v)
		}
	case "verbosity":
		if !f.x.Is(v, "medium") {
			f.cannot(v)
		}
	case "modalities":
		if f.array(v) {
			for _, m := range f.elements(v) {
				if !f.x.Is(m, "text") {
					f.cannot(m)
				}
			}
		}
	case "logit_bias":
		if f.object(v) && f.x.Len(v) > 0 {
			f.cannot(k)
		}
	case "metadata":
		if f.object(v) {
			f.metadata = v
		}
	case "cache_control":
		if f.object(v) {
			f.marker = v
			f.marked++
		}
	case "audio", "prediction", "prompt_cache_options", "prompt_cache_retention", "safety_identifier",
		"service_tier", "store", "user":
		// None of them changes what the model answers: audio does only with
		// the modality, which is refused above.
	default:
		f.cannot(k)
	}
}

// known refuses every member of the object at p that is not in names.
func (f *form) known(p jsonval.Pos, names string) {
	for k, v := range f.members(p) {
		if f.present(v) && !has(names, f.word(k)) {
			f.cannot(k)
		}
	}
}

// number returns the number at p.
func (f *form) number(p jsonval.Pos) float64 {
	if !f.is(p, jsonval.KindNumber, "is not a number") {
		return 0
	}
	v, ok := f.x.Float(p)
	if !ok {
		f.refuse(p, "is not a number in range")
	}
	return v
}

// counted returns the integer at v.
func (f *form) counted(v jsonval.Pos) *int64 {
	n, _ := f.integer(v, false)
	return &n
}

// penalty returns the position v of the penalty k, or 0 for one of 0, which is
// none.
func (f *form) penalty(k, v jsonval.Pos) jsonval.Pos {
	if f.number(v) == 0 {
		return 0
	}
	if !f.can.penalties {
		f.cannot(k)
	}
	return v
}

// stop adds a stop sequence.
func (f *form) stop(s jsonval.Pos) {
	if f.size.stops++; !f.counting {
		f.stops = append(f.stops, s)
	}
}

// message reads one entry of messages.
func (f *form) message(m jsonval.Pos) {
	t := turn{at: m, role: chatRole(f.word(f.x.Get(m, "role"))), call: -1}
	known := "role content"
	switch t.role {
	case RoleNone:
		f.refuse(m, "has no role that OpenAI defines")
		return
	case RoleAssistant:
		// The annotations are what an answer of OpenAI says about its own text,
		// which the model does not read again.
		known = "role content refusal tool_calls function_call annotations"
	case RoleTool:
		known = "role content tool_call_id name"
	default:
	}
	f.turn(&t, func() {
		answers := jsonval.Pos(0)
		for k, v := range f.members(m) {
			if !f.present(v) {
				continue
			}
			switch pick(known, f.word(k)) {
			case "role", "annotations":
			case "content":
				f.content(v, t.role)
			case "refusal":
				if f.string(v) {
					f.says(piece{at: v, value: v})
				}
			case "tool_calls":
				if f.array(v) {
					for _, c := range f.elements(v) {
						if f.object(c) {
							f.toolCall(c)
						}
					}
				}
			case "function_call":
				if f.object(v) {
					f.functionCall(toolCall{at: v}, v)
				}
			case "tool_call_id":
				if f.string(v) {
					answers = v
				}
			case "name":
				if f.string(v) {
					t.tool = v
				}
			default:
				f.cannot(k)
			}
		}
		if t.role == RoleTool && !f.counting {
			t.call = f.answered(m, answers)
		}
	})
}

// turn adds the turn t with the pieces and the calls that read adds.
func (f *form) turn(t *turn, read func()) {
	t.pieces.from, t.calls.from = pos32(f.size.pieces), pos32(f.size.calls)
	read()
	t.pieces.to, t.calls.to = pos32(f.size.pieces), pos32(f.size.calls)
	if f.size.turns++; !f.counting {
		f.turns = append(f.turns, *t)
	}
}

// says adds what the message at hand says.
func (f *form) says(c piece) {
	if f.size.pieces++; !f.counting {
		f.pieces = append(f.pieces, c)
	}
}

// answered returns the position of the call whose result the message at m has:
// the last one before it with the ID at id. A message from before OpenAI had
// tools has no ID and answers the call right before it.
//
// A call has one result, as at every provider. So what a dialect says of the
// call once more beside its result, such as its name, is in the body that it
// gets no more than twice.
func (f *form) answered(m, id jsonval.Pos) int32 {
	at := int32(-1)
	if id != 0 {
		if last, ok := f.callAt.get(id); ok {
			at = last
		}
	} else if last := pos32(len(f.calls)) - 1; last >= 0 && f.calls[last].id == 0 {
		at = last
	}
	switch {
	case at < 0:
		f.refuse(m, "names no call before it that it answers")
	case f.calls[at].answered:
		f.refuse(m, "answers a call that has a result before it")
	default:
		f.calls[at].answered = true
	}
	return at
}

// pos32 returns the length of a slice of a form, which has less elements than
// the body has bytes.
func pos32(n int) int32 { return int32(n) } //nolint:gosec // an Index takes a body of at most MaxInt32 bytes

// content reads a content: a string or a list of parts.
func (f *form) content(v jsonval.Pos, role Role) {
	if f.x.Kind(v) == jsonval.KindString {
		f.says(piece{at: v, value: v})
		return
	}
	if !f.array(v) {
		return
	}
	for _, p := range f.elements(v) {
		switch {
		case !f.object(p):
		case f.api == APIResponses:
			f.itemPart(p, role)
		default:
			f.part(p, role)
		}
	}
}

// part reads one content part. Only a user can show the model something, and
// all other messages are text.
func (f *form) part(p jsonval.Pos, role Role) {
	c := piece{at: p}
	typ := pick("text refusal image_url input_audio file", f.word(f.x.Get(p, "type")))
	switch {
	case typ == "text", typ == "refusal" && role == RoleAssistant:
	case typ == "image_url" && role == RoleUser:
		c.kind = pieceImage
	case typ == "input_audio" && role == RoleUser && f.can.audio:
		c.kind = pieceAudio
	case typ == "file" && role == RoleUser:
		c.kind = pieceFile
	default:
		f.cannot(p)
		return
	}
	for k, v := range f.members(p) {
		if !f.present(v) {
			continue
		}
		switch name := f.word(k); {
		case string(name) == "type":
		case string(name) == typ:
			f.value(&c, v)
		case string(name) == "cache_control":
			if f.object(v) {
				c.marker = v
				f.marked++
			}
		case string(name) == "prompt_cache_breakpoint":
			f.marked++
		default:
			f.cannot(k)
		}
	}
	if c.value != 0 {
		f.says(c)
	} else if c.kind != pieceText {
		f.refuse(p, "holds nothing")
	}
}

// value reads what the part c holds: the member of its type.
func (f *form) value(c *piece, v jsonval.Pos) {
	known, value, note := "", "", ""
	switch c.kind {
	case pieceImage:
		known, value, note = "url detail", "url", "detail"
	case pieceAudio:
		known, value, note = "data format", "data", "format"
	case pieceFile:
		// A file_id names what another provider has in store.
		known, value, note = "file_data filename", "file_data", "filename"
	default:
		if f.string(v) {
			c.value = v
		}
		return
	}
	if !f.object(v) {
		return
	}
	f.known(v, known)
	if s := f.x.Get(v, value); f.string(s) {
		c.value = s
	}
	if s := f.x.Get(v, note); f.string(s) {
		c.note = s
	}
}

// toolCall reads one entry of tool_calls.
func (f *form) toolCall(t jsonval.Pos) {
	c := toolCall{at: t}
	function := jsonval.Pos(0)
	for k, v := range f.members(t) {
		if !f.present(v) {
			continue
		}
		switch string(f.word(k)) {
		case "id":
			if f.string(v) {
				c.id = v
			}
		case "type":
			if !f.x.Is(v, "function") {
				f.cannot(v)
			}
		case "index":
			// The number that the call had in the stream it came from.
		case "function":
			if f.object(v) {
				function = v
			}
		case "extra_content":
			if s := f.x.Get(v, "google", "thought_signature"); f.string(s) {
				c.signature = s
			}
		default:
			f.cannot(k)
		}
	}
	if c.id == 0 || function == 0 {
		f.refuse(t, "is not a call with an id and a function")
		return
	}
	f.functionCall(c, function)
}

// functionCall adds the call c of the function that the object at v names,
// with its arguments.
func (f *form) functionCall(c toolCall, v jsonval.Pos) {
	f.known(v, "name arguments")
	f.call(c, v)
}

// call is functionCall for an object that has other members too.
func (f *form) call(c toolCall, v jsonval.Pos) {
	if name := f.x.Get(v, "name"); f.string(name) {
		c.name = name
	} else {
		f.refuse(v, "names no function")
	}
	if args := f.x.Get(v, "arguments"); f.string(args) {
		c.args = args
	}
	c.turn = pos32(f.size.turns)
	f.size.calls++
	switch {
	case !f.counting:
		if c.id != 0 {
			f.callAt.put(c.id, pos32(len(f.calls)))
		}
		f.calls = append(f.calls, c)
	case c.args != 0:
		f.size.names = max(f.size.names, jsonval.MemberNames(f.inside(c.args)))
	}
}

// tool reads one entry of tools.
func (f *form) tool(t jsonval.Pos) {
	if v := f.x.Get(t, "type"); !f.x.Is(v, "function") {
		f.cannot(t)
		return
	}
	f.known(t, "type function")
	if v := f.x.Get(t, "function"); f.object(v) {
		f.function(v)
	} else {
		f.refuse(t, "defines no function")
	}
}

// function reads the definition of a function at t.
func (f *form) function(t jsonval.Pos) {
	d := toolDef{at: t}
	for k, v := range f.members(t) {
		if !f.present(v) {
			continue
		}
		switch string(f.word(k)) {
		case "name":
			if f.string(v) {
				d.name = v
			}
		case "description":
			if f.string(v) {
				d.description = v
			}
		case "parameters":
			if f.object(v) {
				d.parameters = v
			}
		case "strict":
			if d.strict = f.bool(v); d.strict && !f.can.strict {
				f.cannot(k)
			}
		default:
			if f.api != APIResponses || !f.toolMember(k, v) {
				f.cannot(k)
			}
		}
	}
	if d.name == 0 {
		f.refuse(t, "has no name")
		return
	}
	if f.size.tools++; !f.counting {
		f.offered.put(d.name, pos32(len(f.tools)))
		f.tools = append(f.tools, d)
	}
}

// toolChoice reads tool_choice.
func (f *form) toolChoice(v jsonval.Pos) {
	if f.x.Kind(v) == jsonval.KindString {
		f.choiceWord(v)
		return
	}
	if !f.object(v) {
		return
	}
	switch string(f.word(f.x.Get(v, "type"))) {
	case "function":
		f.known(v, "type function")
		one := f.x.Get(v, "function")
		if f.object(one) {
			f.known(one, "name")
		}
		f.choice, f.chosen = choiceNamed, f.x.Get(one, "name")
	case "allowed_tools":
		f.known(v, "type allowed_tools")
		list := f.x.Get(v, "allowed_tools")
		if !f.object(list) {
			f.refuse(v, "allows no tools")
			return
		}
		f.known(list, "mode tools")
		mode := f.x.Get(list, "mode")
		if f.choiceWord(mode); f.choice == choiceNone {
			f.refuse(mode, "is no choice that OpenAI defines")
		}
		f.limited = true
		for _, t := range f.elements(f.x.Get(list, "tools")) {
			f.known(t, "type function")
			f.allow(t, f.x.Get(t, "function", "name"))
		}
	default:
		f.cannot(v)
	}
}

// allow adds the function to those that the model may call, which the object at t
// gives the name.
func (f *form) allow(t, name jsonval.Pos) {
	if !f.string(name) {
		f.cannot(t)
	} else if f.size.only++; !f.counting {
		f.only.put(name, 0)
	}
}

// choiceWord reads a choice that is a word.
func (f *form) choiceWord(v jsonval.Pos) {
	switch string(f.word(v)) {
	case "auto":
	case "none":
		f.choice = choiceNone
	case "required":
		f.choice = choiceRequired
	default:
		f.refuse(v, "is no choice that OpenAI defines")
	}
}

// responseFormat reads response_format.
func (f *form) responseFormat(v jsonval.Pos) {
	a := &f.answer
	switch a.at = v; string(f.word(f.x.Get(v, "type"))) {
	case "text":
		f.known(v, "type")
	case "json_object":
		f.known(v, "type")
		if a.kind = "json_object"; !f.can.jsonObject {
			f.cannot(v)
		}
	case "json_schema":
		f.known(v, "type json_schema")
		s := f.x.Get(v, "json_schema")
		f.known(s, "name description schema strict")
		f.answerSchema(v, s)
	default:
		f.cannot(v)
	}
}

// answerSchema reads the schema of the answer format at v, which the object at s
// has.
func (f *form) answerSchema(v, s jsonval.Pos) {
	a := &f.answer
	a.kind = "json_schema"
	if a.schema = f.x.Get(s, "schema"); !f.object(a.schema) {
		f.refuse(v, "has no schema")
		return
	}
	if n := f.x.Get(s, "name"); f.string(n) {
		a.name = n
	} else {
		f.refuse(v, "has no name")
		return
	}
	if d := f.x.Get(s, "description"); f.string(d) {
		a.description = d
	}
	a.strict = f.bool(f.x.Get(s, "strict"))
}

// check looks at what several fields say together.
func (f *form) check() {
	if f.legacy {
		// The functions of old were called one at a time.
		f.serial = true
	}
	if f.limited && f.size.only == 0 {
		if f.choice == choiceRequired {
			f.missing("tool_choice.allowed_tools", "asks for a tool and allows none")
		}
		f.choice, f.limited = choiceNone, false
	}
	for _, s := range f.only.slots {
		if s.key == 0 {
			continue
		}
		if _, ok := f.offered.get(s.key); !ok {
			f.missing("tool_choice.allowed_tools", "has a tool that the request does not offer")
		}
	}
	if f.choice == choiceNamed {
		if _, ok := f.offered.get(f.chosen); !ok {
			f.missing(f.choiceField(), "is a tool that the request does not offer")
		}
	}
	if f.topLogprobs != nil && *f.topLogprobs > 0 && !f.logprobs {
		f.missing("top_logprobs", "needs logprobs")
	}
	switch {
	case len(f.tools) == 0:
		if f.choice == choiceRequired {
			f.missing(f.choiceField(), "asks for a tool, and the request offers none")
		}
	case f.choice >= choiceRequired && !f.can.forced:
		f.missing(f.choiceField(), "has no counterpart in dialect "+string(f.to.Dialect))
	case f.serial && !f.can.serial && f.choice != choiceNone:
		field := "parallel_tool_calls"
		if f.legacy {
			field = "functions"
		}
		f.missing(field, "has no counterpart in dialect "+string(f.to.Dialect))
	}
}

// choiceField returns the name of the field that has the choice of a tool.
func (f *form) choiceField() string {
	if f.legacy {
		return "function_call"
	}
	return "tool_choice"
}

// mayCall reports whether the choice allows the function d.
func (f *form) mayCall(d *toolDef) bool {
	if !f.limited {
		return true
	}
	_, ok := f.only.get(d.name)
	return ok
}

// table finds a number by a string of a body, in room that it takes at once.
type table struct {
	x    *jsonval.Index
	seed maphash.Seed
	// slots has the entries where the hashes of their keys put them, or in the
	// next free place. The key 0 marks one that is free.
	slots []tableSlot
}

type tableSlot struct {
	key   jsonval.Pos
	value int32
}

// tableSlots is the number of slots that a table has for each entry.
const tableSlots = 2

// newTable returns a table for at most n strings of the body that x is of.
func newTable(x *jsonval.Index, n int) table {
	return table{x: x, seed: maphash.MakeSeed(), slots: make([]tableSlot, tableSlots*n)}
}

// slot returns the slot of the string at key, or the free one that it would go
// to.
func (t *table) slot(key jsonval.Pos) *tableSlot {
	n := uint64(len(t.slots))
	for i := t.x.Hash(t.seed, key) % n; ; i = (i + 1) % n {
		if s := &t.slots[i]; s.key == 0 || t.x.Same(s.key, key) {
			return s
		}
	}
}

// put gives the string at key the value v, in the place of the one that a
// string which reads the same has.
func (t *table) put(key jsonval.Pos, v int32) { *t.slot(key) = tableSlot{key, v} }

// get returns the value of the string at key, if it has one.
func (t *table) get(key jsonval.Pos) (v int32, ok bool) {
	if len(t.slots) == 0 {
		return 0, false
	}
	s := t.slot(key)
	return s.value, s.key != 0
}

// more reports whether a loop over the n entries of a list goes on with the one
// at i: not once anything has failed, a refusal or the limit of w. So a request
// costs nothing more when it is clear that it is not sent. A failure of w is
// one of the request from there on, since nothing that the loop would have
// found can refuse it any more.
func (f *form) more(w *writer, i, n int) bool {
	if f.err == nil {
		f.err = w.err
	}
	return i < n && f.err == nil
}

// piecesOf returns what the message t says.
func (f *form) piecesOf(t *turn) []piece { return f.pieces[t.pieces.from:t.pieces.to] }

// callsOf returns the calls in the message t.
func (f *form) callsOf(t *turn) []toolCall { return f.calls[t.calls.from:t.calls.to] }

// callID writes the ID of the call c. One from before OpenAI had tools gets it
// from the position of its message, which stays the same as long as the
// conversation goes on.
func (f *form) callID(w *writer, c *toolCall) {
	id := strconv.AppendInt(append(f.old[:0], "call_"...), int64(c.turn), 10)
	if c.id != 0 {
		id = f.inside(c.id)
	}
	id = f.fit(id)
	w.text(func() { put(w, id) })
}

// fit returns the ID of a tool call in a form that the dialect takes, as id is
// one: the text of a JSON string. One of another provider may not be, and then
// gives way to one that its hash makes, so a call and its result name each
// other still, in this request and in every later one of the conversation. The
// next call overwrites what this one returns.
func (f *form) fit(id []byte) []byte {
	start, size := "call_", 24
	switch f.to.Dialect {
	case v1alpha1.AIDialectAnthropic, v1alpha1.AIDialectBedrock:
		if madeOf(id, alphanumeric+"_-", 1, 64) {
			return id
		}
	case v1alpha1.AIDialectMistral:
		// https://github.com/mistralai/mistral-common/blob/main/src/mistral_common/protocol/instruct/validator.py
		if madeOf(id, alphanumeric, mistralCallID, mistralCallID) {
			return id
		}
		start, size = "", mistralCallID
	default:
		return id
	}
	if f.sum == nil {
		f.sum = sha256.New()
	}
	f.sum.Reset()
	f.text = jsonval.Unescaper{Raw: id}
	for piece := f.text.Next(); piece != nil; piece = f.text.Next() {
		_, _ = f.sum.Write(piece)
	}
	var sum [sha256.Size]byte
	copy(sum[:], f.sum.Sum(f.made[:0]))
	made := append(f.made[:0], start...)
	for _, c := range sum[:size] {
		made = append(made, alphanumeric[int(c)%len(alphanumeric)])
	}
	return made
}

// mistralCallID is the length of the ID of a tool call at Mistral, which has
// letters and digits only.
const mistralCallID = 9

// blank reports whether there is no string at p, or one with nothing but space in it.
func (f *form) blank(p jsonval.Pos) bool {
	return p == 0 || spaced(f.inside(p))
}

// spaced reports whether the text raw of a JSON string has nothing but space in it. It
// looks no further than at the first character that is none.
func spaced(raw []byte) bool {
	u := jsonval.Unescaper{Raw: raw}
	for piece := u.Next(); piece != nil; piece = u.Next() {
		if len(bytes.TrimSpace(piece)) > 0 {
			return false
		}
	}
	return true
}

// void reports whether the text at p is one that the dialect does not take and
// that says nothing: an empty one, and for anthropic and bedrock one of nothing
// but space. Such a text is left out.
func (f *form) void(p jsonval.Pos) bool {
	if f.to.Dialect == v1alpha1.AIDialectGemini {
		return len(f.x.Raw(p)) == len(`""`)
	}
	return f.blank(p)
}

// argumentsOf writes the arguments of the call c as the JSON object that they
// are, and with quoted as the string that holds it. They become a part of a
// body, or are read by the template of a model, so they are strict JSON. That
// is looked at where the body has them, once it is written: there is no other
// place in which they stand as they read.
func (f *form) argumentsOf(w *writer, c *toolCall, quoted bool) {
	switch {
	case !f.blank(c.args):
	case quoted:
		w.string("{}")
		return
	default:
		w.object(func() {})
		return
	}
	w.next()
	if w.counts && quoted {
		put(w, f.x.Raw(c.args))
		return
	}
	at := len(w.buf)
	w.unescaped(f.inside(c.args))
	if w.counts || w.err != nil {
		return
	}
	if f.arguments.Check(w.buf[at:]) != nil {
		f.refuse(c.args, "is not the strict JSON of an object")
	}
	if quoted {
		// The client's own spelling of the string is as good as another one, and
		// no shorter than what it reads as.
		w.buf = w.buf[:at]
		put(w, f.x.Raw(c.args))
	}
}

// schema writes the JSON Schema of the arguments of a function. They are an
// object, whether the client has said so or not.
func (f *form) schema(w *writer, p jsonval.Pos) {
	if p == 0 {
		w.next()
		put(w, `{"type":"object","properties":{}}`)
		return
	}
	f.extended(w, p, "type", func() { w.string("object") })
}

// extended writes the object at p, with the member name in front of its own
// where it has none of that name.
func (f *form) extended(w *writer, p jsonval.Pos, name string, value func()) {
	raw := f.x.Raw(p)
	if f.x.Get(p, name) != jsonval.NoPos {
		w.raw(raw)
		return
	}
	w.next()
	put(w, "{")
	w.more = false
	w.field(name)
	value()
	if f.x.Len(p) > 0 {
		put(w, ",")
	}
	put(w, raw[1:])
	w.more = true
}

// described writes the schema that the answer has to follow, for a dialect
// that has no place of its own for the description beside it.
func (f *form) described(w *writer) {
	if f.answer.description == 0 {
		w.raw(f.x.Raw(f.answer.schema))
		return
	}
	f.extended(w, f.answer.schema, "description", func() { w.raw(f.x.Raw(f.answer.description)) })
}

// media is what a data URL holds.
type media struct {
	// typ is its media type in lower case, a plain word, until the form reads
	// the next data URL.
	typ []byte
	// data is the text of its base64 as the body writes it.
	data []byte
}

// url writes the data URL of m in the one spelling that every provider reads,
// since one that a provider takes for no data URL is one that it may fetch.
func (m media) url(w *writer) {
	w.text(func() {
		put(w, "data:")
		put(w, m.typ)
		put(w, ";base64,")
		w.unescaped(m.data)
	})
}

// maxMediaType bounds what a data URL has in front of its data.
const maxMediaType = 256

// dataURL takes the URL at p apart, and reports false for one that names what
// is elsewhere. It reads the start of the string only, up to the data.
func (f *form) dataURL(p jsonval.Pos) (m media, ok bool) {
	const scheme = "data:"
	raw, head := f.inside(p), f.head[:0]
	for len(raw) > 0 && len(head) < len(scheme) {
		n := unitLen(raw)
		head, raw = jsonval.AppendUnescaped(head, raw[:n]), raw[n:]
	}
	if pickFold(scheme, head) == "" {
		return media{}, false
	}
	for head = head[:0]; len(raw) > 0 && len(head) <= maxMediaType; {
		n := unitLen(raw)
		head, raw = jsonval.AppendUnescaped(head, raw[:n]), raw[n:]
		if head[len(head)-1] == ',' {
			reason := m.read(head[:len(head)-1], raw)
			if reason == "" && !f.checked && !base64Text(raw, "") {
				reason = notBase64
			}
			if reason != "" {
				f.refuse(p, reason)
			}
			return m, true
		}
	}
	f.refuse(p, notBase64)
	return m, true
}

const notBase64 = "is a data URL that holds no base64"

// read takes what a data URL has between its scheme and its comma, and the text
// behind that. It returns what is wrong with them, or "".
func (m *media) read(head, data []byte) string {
	lower(head)
	typ, params, _ := bytes.Cut(head, []byte(";"))
	m.typ, m.data = bytes.TrimSpace(typ), data
	switch last := params[bytes.LastIndexByte(params, ';')+1:]; {
	case string(last) != "base64" || len(data) == 0:
		return notBase64
	case len(m.typ) == 0 || !plainWord(m.typ):
		return "is a data URL without a media type"
	}
	for len(params) > 0 {
		var param []byte
		param, params, _ = bytes.Cut(params, []byte(";"))
		// No dialect has a field for it.
		name, value, _ := bytes.Cut(param, []byte("="))
		if string(bytes.TrimSpace(name)) == "charset" && !has("utf-8 us-ascii", bytes.Trim(value, ` "`)) {
			return "is a data URL of a character set other than UTF-8"
		}
	}
	return ""
}

// image takes the URL of the image c apart. One that is no data URL has to
// name what a provider can get from the web.
func (f *form) image(c piece) (m media, inline bool) {
	if m, inline = f.dataURL(c.value); !inline && !has("http https", f.scheme(c.value)) {
		f.refuse(c.value, "is neither a data URL nor one of the web")
	}
	return m, inline
}

// imageType returns which of types, separated by spaces, the media type of an
// image is, and "" for none of them. Many clients write a JPEG one after the
// extension of its files.
func imageType(types string, typ []byte) string {
	if string(typ) == "image/jpg" {
		return pick(types, "image/jpeg")
	}
	return pick(types, typ)
}

// file takes the file_data of the file c apart, which OpenAI has as a data URL
// only. A provider could fetch any other URL.
func (f *form) file(c piece) media {
	m, inline := f.dataURL(c.value)
	if !inline {
		f.refuse(c.value, "is no data URL")
	}
	return m
}

// link checks the URL of the file c, which a provider gets from the web itself.
func (f *form) link(c piece) {
	if !has("http https", f.scheme(c.value)) {
		f.refuse(c.value, "is no URL of the web")
	}
}

// sound takes the sound c apart: its format, one of formats, in the word that
// OpenAI has for it and that the dialects share, and the text of its data as the
// body writes it, which is base64. A provider could fetch a URL in its place. With
// no formats nobody asks for one, and any passes.
func (f *form) sound(c piece, formats string) (format string, data []byte) {
	word := f.word(c.note)
	if c.kind == pieceClip {
		m, inline := f.dataURL(c.value)
		if !inline {
			f.refuse(c.value, "is no data URL")
			return "", nil
		}
		if data = m.data; c.note == 0 {
			word = m.typ
		}
		if format = clipFormat(word); format == "" {
			f.refuse(c.at, "is a sound of a format that dialect "+string(f.to.Dialect)+" does not take")
			return "", nil
		}
		word = append(f.head[:0], format...)
	} else if data = f.inside(c.value); len(data) == 0 || !f.checked && !base64Text(data, "") {
		f.refuse(c.value, "is no base64")
	}
	if formats == "" {
		return format, data
	}
	if format = pickFold(formats, word); format == "" {
		f.refuse(c.at, "is a sound of a format that dialect "+string(f.to.Dialect)+" does not take")
	}
	return format, data
}

// clipFormat returns the word of OpenAI for a sound of the media type typ, and ""
// for one that has none. Raw samples are among these: they do not say their rate,
// for which no dialect has a field.
func clipFormat(typ []byte) string {
	switch string(typ) {
	case "audio/wav", "audio/x-wav", "audio/wave", "audio/vnd.wave":
		return "wav"
	case "audio/mpeg", "audio/mp3":
		return "mp3"
	case "audio/mp4", "audio/m4a", "audio/x-m4a":
		return "m4a"
	case "audio/webm":
		return "webm"
	case "audio/ogg":
		return "ogg"
	case "audio/aac":
		return "aac"
	case "audio/flac", "audio/x-flac":
		return "flac"
	case "audio/aiff", "audio/x-aiff":
		return "aiff"
	default:
		return ""
	}
}

// sent notes that the provider gets the marker at p, and reports whether it
// does.
func (f *form) sent(p jsonval.Pos) bool {
	if p == 0 || f.unmarked {
		return false
	}
	f.kept++
	return true
}

// dropped returns the number of markers that got lost.
func (f *form) dropped() int {
	if f.unmarked {
		return 0
	}
	return f.marked - f.kept
}
