// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package dialect

import (
	"bytes"
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/ravindu-rev/ruralz/internal/jsonval"
)

// Scanner reads an answer that is one JSON document while it passes through,
// for the native answer that nothing has to see whole
// (docs/architecture/06-ai-llm-gateway.md "Streaming final-usage chunk"):
// how it ends, what it used, and where the tags of its stored IDs go. What a
// Reader with FramingNone says of the whole body, a Scanner says without
// holding it. It keeps a digest of the body of at most 128 KiB, in which only
// the start of an error is longer than a word, and nothing comes after 64 KiB
// but the counts and the reason to stop; with all else that it keeps it takes
// less than 1 MiB, and as much once more to read the digest, whatever the size
// of the body. The parts of the answer are for a Reader.
type Scanner struct {
	// Outcome is what the answer has said so far. It is whole after Close.
	Outcome
	// Failure is the failure that the answer reports, or nil, after Close.
	Failure *Failure

	r      Reader
	tagger tagger
	err    error
	closed bool

	state lexState
	// levels are the objects and arrays that are open, and path that of the
	// value at hand: the names of its members with a dot between them, and []
	// for the element of an array.
	levels []level
	path   []byte
	// text is the string, the name or the literal at hand, without quotes,
	// and long set when it has not all of it. escaped follows a backslash.
	text          []byte
	long, escaped bool
	// item is the type of the output item at hand of a Response, once the body
	// has said it, if it is one of taggedItems.
	item   string
	digest []byte

	// memory reserves what the piece at hand takes, if there is one. It has
	// reserved kept bytes for the storage of the Scanner, copies for the copy of a
	// piece with its tags, and spare for reading the digest, which each reading of a
	// part of it takes again.
	memory              Memory
	kept, copies, spare int64
}

// level is one open object or array.
type level struct {
	array bool
	// kept reports that the digest has it, filled that something in it, and
	// number that one of the numbers of an array.
	kept, filled, number bool
	// own is the length of its own path, and base that of the path which those
	// of its members start with.
	own, base int
	// start is the length of the digest before it, with the comma and the
	// name, and value the one before its bracket.
	start, value int
}

// lexState is what a Scanner expects next.
type lexState uint8

const (
	// lexValue expects a value, and lexFirst one or the end of the array that
	// has just begun.
	lexValue lexState = iota
	lexFirst
	// lexName expects a member name, and lexFirstName one or the end of the
	// object that has just begun.
	lexName
	lexFirstName
	lexColon
	// lexNext follows a value inside of an object or an array.
	lexNext
	// lexNameText and lexText are inside of a string, lexLiteral inside of a
	// number, true, false or null.
	lexNameText
	lexText
	lexLiteral
	// lexDone follows the document, lexBroken anything that is no JSON. The
	// rest of a broken answer passes unread.
	lexDone
	lexBroken
)

// Bounds of what a Scanner keeps.
const (
	// digestBytes is where the digest leaves out all but what essential
	// names, and digestLimit where it ends.
	digestBytes = 64 << 10
	digestLimit = 2 * digestBytes
	// digestText is the longest string that the digest keeps as it is, the
	// longest that can be a word of the API.
	digestText = 128
	// digestPath bounds a path. No path that means anything is as long.
	digestPath = 256
	// scanText bounds the text at hand: the longest ID that gets a tag, and
	// the start of an error, with room for an escape sequence that goes on
	// behind it.
	scanText = max(MaxIDBytes, errorText) + len(`\ud83d\ude00`)
)

// NewScanner returns a Scanner for an answer in the format f that is one JSON
// document.
func NewScanner(f Format, o AnswerOptions) *Scanner {
	s := &Scanner{tagger: newTagger(o), r: *NewReader(f, FramingNone, AnswerOptions{MaxCost: o.MaxCost})}
	s.Outcome, s.r.brief = s.r.Outcome, true
	return s
}

// Feed reads the next piece of the body, and returns what the client gets for
// it: the piece itself, or a copy with the tag of AnswerOptions behind every
// stored ID that ends in it. The container that an output item of a Response
// ran in gets one if the body has said the type of the item before, as OpenAI
// does.
func (s *Scanner) Feed(p []byte) []byte {
	out, _ := s.FeedWith(p, nil)
	return out
}

// FeedWith is Feed, which has m reserve what the Scanner takes for p: the most
// that it may hold then, less than 2 MiB for an answer of any size, all of which
// stays in use until Close has returned, and the copy with the tags, which is the
// caller's until the next piece. The error is that of m, after which the Scanner is
// not to be used.
func (s *Scanner) FeedWith(p []byte, m Memory) ([]byte, error) {
	if s.format.Operation == OpModels {
		return p, nil
	}
	s.memory = m
	if err := s.reserve(p); err != nil {
		return nil, err
	}
	out := s.feed(p)
	if s.memory = nil; spent(s.err) && !errors.Is(s.err, jsonval.ErrTooLarge) {
		return nil, s.err
	}
	return out, nil
}

// scannerSize is more than a Scanner takes itself, with the text and the path at
// hand and the IDs that it makes a tag for, and levelSize the size of a level.
const (
	scannerSize = 16 << 10
	levelSize   = 40
)

// reserve has the Memory cover what the Scanner holds once it has read p. A list
// that is full takes twice its room at once, and lets go of the old one only then.
func (s *Scanner) reserve(p []byte) error {
	if s.memory == nil {
		return nil
	}
	open := bytes.Count(p, []byte("{")) + bytes.Count(p, []byte("["))
	levels := min(len(s.levels)+open, jsonval.MaxDepthLimit)
	// The digest gets no more than p has, and nothing once it is full, but for
	// what ends its objects and arrays.
	digest := min(len(s.digest)+len(p)+scanText, digestLimit+scanText+digestPath) + levels
	need := scannerSize + 3*(taken(int64(levels)*levelSize)+taken(int64(digest)))
	if n := need - s.kept; n > 0 {
		if err := s.beside(n); err != nil {
			return err
		}
		s.kept = need
	}
	return nil
}

// beside has the Memory of the piece at hand reserve n bytes more.
func (s *Scanner) beside(n int64) error { return (&budget{memory: s.memory}).beside(n) }

func (s *Scanner) feed(p []byte) []byte {
	var out []byte
	sent := 0
	for i := 0; i < len(p) && s.state != lexBroken; {
		switch s.state {
		case lexText, lexNameText:
			n, end := s.string(p[i:])
			if i += n; !end {
				continue
			}
			if tag := s.endString(); tag != "" {
				if out = s.copied(out, len(p)-sent+len(tag)); out == nil {
					return nil
				}
				out = append(append(out, p[sent:i-1]...), tag...)
				sent = i - 1
			}
		case lexLiteral:
			if !isDelimiter(p[i]) {
				s.keep(p[i : i+1])
				i++
				continue
			}
			s.endLiteral()
		default:
			s.byte(p[i])
			i++
		}
	}
	if out == nil {
		return p
	}
	return append(out, p[sent:]...)
}

// copyRoom is the room for more tags in the copy of a piece that has one.
const copyRoom = 64

// copied returns out, the copy of the piece at hand, with room for n bytes more, and
// nil where there is no memory for it. The room doubles, for a piece may be full of
// IDs, and the old copy is there until the new one has what is in it.
func (s *Scanner) copied(out []byte, n int) []byte {
	if out != nil && len(out)+n <= cap(out) {
		return out
	}
	room := max(2*cap(out), len(out)+n+copyRoom)
	need := jsonval.AllocSize(int64(cap(out)), false) + jsonval.AllocSize(int64(room), false)
	if s.memory != nil && need > s.copies {
		if err := s.beside(need - s.copies); err != nil {
			s.err = err
			return nil
		}
		s.copies = need
	}
	return append(make([]byte, 0, room), out...)
}

// byte reads a byte outside of strings and literals.
func (s *Scanner) byte(c byte) {
	if isSpace(c) {
		return
	}
	switch s.state {
	case lexValue, lexFirst:
		switch c {
		case '"':
			s.begin(lexText)
		case '{', '[':
			s.open(c == '[')
		case ']':
			if s.state == lexFirst {
				s.close(c)
				return
			}
			s.broken()
		case ',', ':', '}':
			s.broken()
		default:
			s.begin(lexLiteral)
			s.keep([]byte{c})
		}
	case lexName, lexFirstName:
		switch {
		case c == '"':
			s.begin(lexNameText)
		case c == '}' && s.state == lexFirstName:
			s.close(c)
		default:
			s.broken()
		}
	case lexColon:
		if s.state = lexValue; c != ':' {
			s.broken()
		}
	case lexNext:
		switch c {
		case ']', '}':
			s.close(c)
		case ',':
			if s.state = lexName; s.levels[len(s.levels)-1].array {
				s.state = lexValue
			}
		default:
			s.broken()
		}
	default:
		s.broken()
	}
}

// broken gives up on an answer that is no JSON.
func (s *Scanner) broken() { s.state = lexBroken }

// begin starts a string, a name or a literal.
func (s *Scanner) begin(state lexState) {
	s.state, s.text, s.long, s.escaped = state, s.text[:0], false, false
}

// keep adds p to the text at hand, up to a bound.
func (s *Scanner) keep(p []byte) {
	if room := scanText - len(s.text); len(p) > room {
		p, s.long = p[:room], true
	}
	s.text = append(s.text, p...)
}

// string reads a string up to its closing quote, and reports whether p has
// it.
func (s *Scanner) string(p []byte) (n int, end bool) {
	for n < len(p) && !end {
		if s.escaped {
			s.escaped = false
			n++
			continue
		}
		i := bytes.IndexAny(p[n:], `"\`)
		if i < 0 {
			n = len(p)
			break
		}
		n += i + 1
		end = p[n-1] == '"'
		s.escaped = !end
	}
	if end {
		s.keep(p[:n-1])
	} else {
		s.keep(p)
	}
	return n, end
}

// endString ends a string or a name, and returns the tag that goes in front
// of its closing quote.
func (s *Scanner) endString() (tag string) {
	if s.state == lexNameText {
		s.name()
		return ""
	}
	if stored, repeated := s.stored(); stored && !s.long {
		if id, ok := textOf(s.text); ok {
			var err error
			if tag, err = s.tagger.of(string(id), repeated, s.beside); err != nil {
				s.err = err
			}
		}
	}
	if s.member(false) {
		raw := s.text
		switch {
		case len(s.levels) == 1, s.in("error"):
			// The start of a sentence is all that classifies an error.
			if s.long {
				raw = raw[:cutRaw(raw, errorText)]
			}
		case s.long || len(raw) > digestText:
			raw = []byte(" ")
		}
		s.digest = append(append(append(s.digest, '"'), raw...), '"')
	}
	if string(s.path) == "output[].type" {
		s.item = ""
		if typ, ok := textOf(s.text); ok && !s.long {
			s.item = pick(taggedItems, typ)
		}
	}
	s.value()
	return tag
}

// taggedItems are the output items of a Response that have an ID of stored
// state beside their own.
const taggedItems = "code_interpreter_call shell_call mcp_call mcp_approval_response"

// textOf returns what raw, the text of a string, reads as, and false for one
// that is no JSON. The result may be raw itself.
func textOf(raw []byte) ([]byte, bool) {
	if plainWord(raw) {
		return raw, true
	}
	var x jsonval.Index
	if _, err := openText(&x, concat([]byte{'"'}, raw, []byte{'"'}), new(budget)); err != nil {
		return nil, false
	}
	return x.AppendText(nil, 0), true
}

// endLiteral ends a number, true, false or null.
func (s *Scanner) endLiteral() {
	if number := s.text[0] != 't' && s.text[0] != 'f' && s.text[0] != 'n'; s.member(number) {
		if s.long {
			// No count is a number of that many digits.
			s.text = append(s.text[:0], "null"...)
		}
		s.digest = append(s.digest, s.text...)
	}
	s.value()
}

// value moves on behind a value.
func (s *Scanner) value() {
	if len(s.levels) == 0 {
		s.state = lexDone
		return
	}
	s.state = lexNext
	s.path = s.path[:s.levels[len(s.levels)-1].base]
}

// name takes the text at hand as the name of the next member.
func (s *Scanner) name() {
	s.state = lexColon
	name := []byte("*")
	if len(s.text) <= digestText {
		text, ok := textOf(s.text)
		if !ok {
			s.broken()
			return
		}
		if apiName(text) {
			name = text
		}
	}
	if len(s.path) > digestPath {
		return
	}
	if len(s.path) > 0 {
		s.path = append(s.path, '.')
	}
	s.path = append(s.path, name...)
}

// apiName reports whether name can be one that an API gives a member. Any
// other becomes a * in a path, where a dot in it could look like two names.
func apiName(name []byte) bool {
	return len(name) > 0 && len(bytes.Trim(name, alphanumeric+"_-")) == 0
}

// member puts the comma and the name in front of the next value into the
// digest, and reports whether the value goes there.
func (s *Scanner) member(number bool) bool {
	if len(s.levels) == 0 {
		return true
	}
	in := &s.levels[len(s.levels)-1]
	if !in.kept || in.array && number && in.number || len(s.digest) >= digestLimit || s.skipped() ||
		(len(s.digest) >= digestBytes || s.format.Operation == OpEmbed) && !s.essential() {
		return false
	}
	if in.filled {
		s.digest = append(s.digest, ',')
	}
	in.filled, in.number = true, in.number || number
	if !in.array {
		name := bytes.TrimPrefix(s.path[in.base:], []byte("."))
		if len(name) == 0 {
			name = []byte("*")
		}
		s.digest = append(append(append(s.digest, '"'), name...), `":`...)
	}
	return true
}

// open starts an object or an array.
func (s *Scanner) open(array bool) {
	if len(s.levels) == jsonval.MaxDepthLimit {
		s.broken()
		return
	}
	next := level{array: array, own: len(s.path), base: len(s.path), start: len(s.digest)}
	next.kept = s.member(false)
	next.value = len(s.digest)
	if string(s.path) == "output[]" {
		s.item = ""
	}
	bracket := byte('{')
	if s.state = lexFirstName; array {
		s.state, bracket = lexFirst, '['
		if len(s.path) <= digestPath {
			s.path = append(s.path, "[]"...)
			next.base = len(s.path)
		}
	}
	if next.kept {
		s.digest = append(s.digest, bracket)
	}
	s.levels = append(s.levels, next)
}

// close ends an object or an array.
func (s *Scanner) close(c byte) {
	last := s.levels[len(s.levels)-1]
	if last.array != (c == ']') {
		s.broken()
		return
	}
	if last.kept {
		s.digest = append(s.digest, c)
	}
	s.levels, s.path = s.levels[:len(s.levels)-1], s.path[:last.own]
	if last.kept && s.format.API == APIResponses && string(s.path) == "output[]" {
		s.readItem(last)
	}
	s.value()
}

// readItem reads an output item of a Response that has ended and takes it out
// of the digest, so that all items of a long answer count.
func (s *Scanner) readItem(last level) {
	s.read(concat([]byte(`{"output":[`), s.digest[last.value:], []byte(`]}`)), true)
	s.digest = s.digest[:last.start]
	s.levels[len(s.levels)-1].filled = !bytes.HasSuffix(s.digest, []byte("["))
}

// in reports whether the value at hand is the member of the body at path, or
// in it.
func (s *Scanner) in(path string) bool {
	rest, ok := bytes.CutPrefix(s.path, []byte(path))
	return ok && (len(rest) == 0 || rest[0] == '.' || rest[0] == '[')
}

// The paths of what an answer says about its end and its usage, per API.
const (
	chatEssentials      = "usage error choices[].finish_reason"
	responsesEssentials = "usage tool_usage error status incomplete_details output[].type output[].action.type"
	messagesEssentials  = "usage error stop_reason"
	geminiEssentials    = "usageMetadata error promptFeedback.blockReason candidates[].finishReason"
	converseEssentials  = "usage stopReason"
	invokeEssentials    = messagesEssentials + " " + guardrailAction
	ollamaEssentials    = "error done done_reason prompt_eval_count prompt_eval_cached_count eval_count"
)

// essential reports whether the value at hand is one of these, in one of
// them, or holds one.
func (s *Scanner) essential() bool {
	var paths string
	switch s.format.API {
	case APIChat:
		paths = chatEssentials
	case APIResponses:
		paths = responsesEssentials
	case APIMessages:
		paths = messagesEssentials
	case APIGemini:
		paths = geminiEssentials
	case APIConverse:
		paths = converseEssentials
	case APIOllama:
		paths = ollamaEssentials
	case APIInvoke:
		paths = invokeEssentials
	default:
		// The error of its end says that the Node cannot read it.
		return false
	}
	own := string(s.path)
	for path := range strings.SplitSeq(paths, " ") {
		if s.in(path) {
			return true
		}
		if rest, ok := strings.CutPrefix(path, own); ok && (rest[0] == '.' || rest[0] == '[') {
			return true
		}
	}
	return false
}

// skipped reports whether the value at hand says nothing about the outcome
// and can be so long that the digest would have no room for what does: what
// the answer repeats of its request, its log probabilities, and the trace of a
// guardrail, which quotes the prompt and the answer.
func (s *Scanner) skipped() bool {
	switch path := string(s.path); s.format.API {
	case APIChat:
		return path == "choices[].logprobs" || path == "choices[].prompt_logprobs"
	case APIResponses:
		return has(responsesEchoes, path)
	case APIGemini:
		return path == "candidates[].logprobsResult"
	case APIConverse:
		return path == "trace"
	case APIInvoke:
		return path == guardrailTrace
	case APIOllama:
		return path == "logprobs"
	default:
		return false
	}
}

// stored reports whether the string at hand is an ID of stored state, and
// whether it is one that the answer repeats from its request: at the places
// where answer.minted and answer.repeated read them.
func (s *Scanner) stored() (ok, repeated bool) {
	if s.format.Operation != OpGenerate {
		return false, false
	}
	switch path := string(s.path); s.format.API {
	case APIChat:
		return path == "choices[].message.audio.id", false
	case APIMessages, APIInvoke:
		return path == "id" || path == "container.id", false
	case APIResponses:
		switch path {
		case "id", "output[].id":
			return true, false
		case "output[].container_id":
			return s.item == "code_interpreter_call", false
		case "output[].environment.container_id":
			return s.item == "shell_call", false
		case "output[].approval_request_id":
			return s.item == "mcp_call" || s.item == "mcp_approval_response", true
		case "previous_response_id", "prompt_cache_options.comparison_response_id", "input_transformations[].id",
			"tools[].container", "tools[].environment.container_id":
			return true, true
		}
	default:
		// The other APIs keep no state that an answer names.
	}
	return false, false
}

// read reads a part of the digest, or the end of it.
func (s *Scanner) read(doc []byte, more bool) {
	s.r.more = more
	e := &Event{framed: framed{framing: FramingNone}}
	b := &budget{max: s.r.maxCost, memory: s.memory, reserved: s.spare}
	err := s.r.document(e, doc, b)
	s.Outcome, s.spare = s.r.Outcome, b.reserved
	if e.Failure != nil {
		s.Failure = e.Failure
	}
	if s.err == nil {
		s.err = err
	}
}

// Close ends the answer. The error matches ErrMalformed where the body was no
// JSON or broke off: the client has all of it, and the usage is what the
// answer had said till then, never the final one. Another call says the same
// again.
func (s *Scanner) Close() error { return s.CloseWith(nil) }

// CloseWith is Close, which has m reserve what it takes as FeedWith does. An
// error of m comes out of it, and matches neither of the others.
func (s *Scanner) CloseWith(m Memory) error {
	if s.closed || s.format.Operation == OpModels {
		return s.err
	}
	s.closed, s.memory = true, m
	if s.state == lexLiteral && len(s.levels) == 0 {
		s.endLiteral()
	}
	whole := s.state == lexDone
	for _, l := range slices.Backward(s.levels) {
		switch {
		case !l.kept:
		case l.array:
			s.digest = append(s.digest, ']')
		default:
			s.digest = append(s.digest, '}')
		}
	}
	if len(s.digest) > 0 {
		s.read(s.digest, !whole)
	}
	if !whole {
		s.final, s.Ended = false, s.Failure != nil
		if s.err == nil {
			s.err = fmt.Errorf("%w: the document is not whole", ErrMalformed)
		}
	}
	s.levels, s.digest, s.state = nil, nil, lexBroken
	return s.err
}
