// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package dialect

import (
	"cmp"
	"iter"
	"slices"
	"strings"

	"github.com/ravindu-rev/ruralz/internal/jsonval"
)

// Run names one text of a stream that arrives in the pieces of many events: that
// of one choice, of one content block, or the arguments of one tool call. The
// pieces of one Run, one behind the other, are the text
// (docs/architecture/06-ai-llm-gateway.md "Pattern and deny-list detectors").
type Run struct {
	// Message, Block and Kind are those of the parts that the pieces are.
	Message, Block int
	Kind           Kind
	// JSON reports that the pieces make a JSON text, as the arguments of a tool
	// call do: a match in them goes to an Arguments.
	JSON bool
	// Type is what the API calls the text, without the _delta that Anthropic
	// writes behind it. It tells two texts of one kind in one block apart, such
	// as reasoning and reasoning_content, in which some servers behind the openai
	// dialect give the same text twice.
	Type string
	// Place names where in the arguments of a call the string stands that Vertex AI
	// gives in the pieces of partialArgs. Each such string is a text of its own, and
	// every jsonPath that says one place gives it one name, however that is written:
	// what the client gets has the path as it is, which Event.Paths yields. Place is
	// "" for the pieces whose paths say no place, and for any other text.
	Place string
}

// Run returns the run that the text at the position i of Texts is a piece of, and
// false for a text that the event has whole: one in an answer that is one JSON
// document, the name of a tool, what an event that ends a part says again, or one
// that stands where the API gives no text in pieces.
func (e *Event) Run(i int) (Run, bool) {
	if !e.delta {
		return Run{}, false
	}
	return e.run(e.api, i)
}

// run returns the run that the text at the position i of Texts is a piece of, where an
// answer of api may have a text in several strings, be it in the events of a stream or
// in a list of one JSON document. It returns false for any other text, and for a value
// that is no string, wherever it stands.
func (c *Content) run(api API, i int) (Run, bool) {
	t := &c.Texts[i]
	p := &c.Parts[t.Part]
	if p.Repeat || p.Echo || p.Message < 0 || t.Form != FormString && t.Form != FormPartial {
		return Run{}, false
	}
	typ := p.Type
	switch p.Kind {
	case KindText, KindReasoning, KindRefusal:
	case KindToolCall:
		if api == APIGemini || api == APIOllama {
			// Their calls come whole, but for the strings of partialArgs.
			if arg := c.arg(i); arg != nil {
				return arg.run, true
			}
			return Run{}, false
		}
	case KindToolResult:
		// A result may be any value, and few of the strings in one go on in another.
		if typ = t.strand.run(); typ == "" {
			return Run{}, false
		}
		return Run{Message: p.Message, Block: p.Block, Kind: p.Kind, Type: typ}, true
	default:
		return Run{}, false
	}
	if t.Span != p.Value {
		return Run{}, false
	}
	if api.messages() {
		typ = strings.TrimSuffix(typ, "_delta")
	}
	return Run{Message: p.Message, Block: p.Block, Kind: p.Kind, JSON: t.Form == FormPartial, Type: typ}, true
}

// strand says which text a string is a piece of, where the value of its part has several
// or where the part is one of a list. It is set where the string is read, by its place
// alone. So a string without one is a text of its own, such as those further in, in the
// json or the searchResult of a toolResult, whatever the names of their members are.
type strand uint8

const (
	noStrand strand = iota
	// strandText is the text of a block in the content of a toolResult and of a
	// citationsContent of Converse, and in a delta of the former.
	strandText
	// strandStdout and strandStderr are the two outputs of a command that a shell of
	// Responses has run, which one delta may have both.
	strandStdout
	strandStderr
)

// run returns the Type of the Run that the pieces of s make in the result of a tool, and
// "" for noStrand.
func (s strand) run() string {
	switch s {
	case strandText:
		return "toolResult.text"
	case strandStdout:
		return "shell_call_output_content.stdout"
	case strandStderr:
		return "shell_call_output_content.stderr"
	default:
		return ""
	}
}

// strandOf returns the strand whose pieces make a Run of the Type typ.
func strandOf(typ string) strand {
	for s := strandText; s <= strandStderr; s++ {
		if s.run() == typ {
			return s
		}
	}
	return noStrand
}

// strandAt marks the string at v as a piece of s, if it is one. It is one of the texts from
// first on, which are in the order of the body.
func (d *decoder) strandAt(s strand, first int, v jsonval.Pos) {
	texts := d.c.Texts[first:]
	at, ok := slices.BinarySearchFunc(texts, d.span(v).Start, func(t Text, start int) int { return cmp.Compare(t.Start, start) })
	if ok && texts[at].Form == FormString {
		texts[at].strand = s
	}
}

// link finds out which strings of an answer that is one JSON document make one text, for
// Content.Next: those that a stream would give as the pieces of one Run. Three APIs may
// have some in a list, with others in between. That is the content of a choice of Chat
// Completions, which Mistral cuts where it cites, and which has one text of each kind,
// wherever that goes on. It is the parts of a candidate of Gemini, of which those side by
// side are one text, and the citationsContent and the toolResult of Converse. In the
// others a block has its text in one string.
func (a *answer) link() {
	switch a.r.API {
	case APIChat, APIGemini, APIConverse:
	default:
		return
	}
	// turns is how often a piece of another text comes than the one before it, which is no
	// less than the number of texts.
	pieces, turns := 0, 0
	var before Run
	for i := range a.c.Texts {
		if run, ok := a.listed(i); ok {
			if pieces++; run != before {
				turns++
			}
			before = run
		}
	}
	if pieces < 2 {
		return
	}
	// A map with room for a quarter more than all of them does not grow, and takes less
	// than what is counted, as that of join.
	size, kept := taken(3*int64(turns)*runEntrySize), taken(int64(pieces)*textLinkSize)
	if a.charge(size + kept); a.err != nil {
		return
	}
	a.scratch += size
	// last is where in links the last piece of each text is.
	last, links, linked := make(map[Run]int, turns+turns/4), make([]textLink, 0, pieces), false
	for i := range a.c.Texts {
		run, ok := a.listed(i)
		if !ok {
			continue
		}
		l := textLink{text: i, next: -1}
		if at, had := last[run]; had {
			links[at].next, l.later, linked = i, true, true
		}
		last[run] = len(links)
		links = append(links, l)
	}
	if !linked {
		a.scratch += kept
		return
	}
	a.c.links = links
}

// runEntrySize is the size of a Run with a number, in bytes.
const runEntrySize = 64

// listed is Content.run for the texts of an answer that is one JSON document. It returns
// false for one that nothing in the document goes on with, whatever it is.
func (a *answer) listed(i int) (Run, bool) {
	run, ok := a.c.run(a.r.API, i)
	switch {
	case run.Kind == KindToolCall:
		// The strings of partialArgs are for join, and any other call has its arguments
		// in one value.
		return Run{}, false
	case a.r.API == APIChat:
		// A document gives each part of a content a number, and a stream does not.
		run.Block = 0
	case a.r.API == APIConverse && a.c.Texts[i].strand == noStrand:
		// It is all the text of its block, or stands further in than the list there.
		return Run{}, false
	}
	return run, ok
}

// Ends yields the runs that end with the event, in the order in which they began:
// those of which no later event has a piece. It yields none without
// AnswerOptions.Runs. Whoever holds back the end of a run
// gives it out here, in the last piece of the run that the event itself has, or
// else in an event of its own in front of this one, which Late makes.
//
// A run of Chat Completions ends with its choice, for the texts and the calls of
// a choice may go on side by side. Those of the other APIs end with their block,
// or with the message, the thinking of Anthropic Messages with its signature, behind
// which the API gives no more of it, and a string of partialArgs with the piece that
// says its place and promises no other. An event that reports a failure ends none, and
// neither does a stream that breaks off: what was held back goes nowhere then.
func (e *Event) Ends() iter.Seq[Run] {
	return func(yield func(Run) bool) {
		for i := range e.ending {
			if !yield(e.ending[i].run) {
				return
			}
		}
	}
}

// Paths yields the jsonPath that Late writes for each run of Ends, in the same order:
// that of the last piece of a string of partialArgs which says the place of the
// string, as it is written there. It is "" for a run that has none.
func (e *Event) Paths() iter.Seq[string] {
	return func(yield func(string) bool) {
		for i := range e.ending {
			if !yield(e.ending[i].path) {
				return
			}
		}
	}
}

// openRun is what a Reader remembers of a run until it ends.
type openRun struct {
	run Run
	// path is the jsonPath that Event.Paths yields for it.
	path string
	// began is its number among the runs of the stream.
	began int
	// address are the members beside a piece of it that say what it belongs to,
	// as the client gets them.
	address []byte
	// done says that its last piece in the frame at hand ends it.
	done bool
}

// extra returns how many entries of a Reader a run counts as beside itself for its
// path: one for each time that this is as long as an address may be.
func extra(path string) int { return len(path) / maxAddress }

// The bounds of what a Reader keeps to write an event of its own: of the members
// that name the answer in each chunk, and of those beside the pieces of a run.
const (
	maxHead    = 1 << 10
	maxAddress = 320
)

// openRunSize is the size of an openRun, in bytes.
const openRunSize = 112

// runs records the runs that the frame has pieces of, and finds out which ones
// end with it.
func (a *answer) runs() {
	r, e := a.out, a.e
	if !r.follows || e.Failure != nil || a.whole {
		return
	}
	for i := range e.Texts {
		run, ok := e.Run(i)
		if !ok {
			continue
		}
		arg := e.arg(i)
		done := arg != nil && !arg.more
		o, open := r.runs[run]
		path := a.path(arg, o.path)
		if open && o.done == done && o.path == path {
			continue
		}
		more := extra(path) - extra(o.path)
		if !open && len(r.runs) >= maxEntries || r.entries+more > maxEntries {
			a.tooMany()
			return
		}
		r.entries += more
		if open {
			o.path, o.done = path, done
			// The run of o is the one that is kept.
			r.runs[o.run] = o
			continue
		}
		// The map has a key and a value for each, and as much room again.
		a.charge(4 * openRunSize)
		a.aside(runBytes)
		if r.runs == nil {
			r.runs = map[Run]openRun{}
		}
		if r.head == nil {
			r.head = a.head()
		}
		if a.err != nil {
			return
		}
		r.runs[run] = openRun{run: run, path: path, began: r.began, address: a.address(), done: done}
		r.began++
	}
	if over := a.ending(); over != nil && len(r.runs) > 0 && a.err == nil {
		a.err = r.endRuns(e, over, &a.budget)
	}
}

// path returns the jsonPath of the piece p of a run where that says the place of the
// run, and otherwise the one that it had.
func (a *answer) path(p *argPiece, had string) string {
	switch {
	case p == nil || p.loose && p.run.Place != "":
		return had
	case p.path < 0:
		return ""
	}
	raw := a.c.inside(a.c.Texts[p.path].Span)
	if jsonval.TextIs(raw, had) {
		return had
	}
	if a.charge(taken(int64(jsonval.UnescapedLen(raw)))); a.err != nil {
		return had
	}
	return jsonval.Unescaped(raw)
}

// endRuns moves the open runs that over takes from the Reader to the event.
func (r *Reader) endRuns(e *Event, over func(Run) bool, b *budget) (err error) {
	for run, o := range r.runs {
		if !over(run) {
			continue
		}
		if e.ending, err = grow(b, e.ending, 1, openRunSize); err != nil {
			return err
		}
		e.ending = append(e.ending, o)
		delete(r.runs, run)
		r.entries -= extra(o.path)
	}
	slices.SortFunc(e.ending, func(a, b openRun) int { return cmp.Compare(a.began, b.began) })
	e.head = r.head
	return nil
}

// all takes every run.
func all(Run) bool { return true }

// ending returns which of the open runs end with the frame, and nil where none
// can.
func (a *answer) ending() func(Run) bool {
	r := a.out
	switch a.r.API {
	case APIChat:
		if len(a.e.over) > 0 {
			return func(run Run) bool { return slices.Contains(a.e.over, run.Message) }
		}
	case APIResponses:
		return a.responsesEnding()
	case APIGemini:
		if r.Stop != StopNone {
			return all
		}
		if len(a.e.Parts) > 0 {
			return func(run Run) bool {
				switch {
				case run.Message != r.flow.message:
					return false
				case run.Block < r.flow.block:
					// A part of another kind ends the text before it.
					return true
				default:
					return run.Kind == KindToolCall && (!r.flow.more || r.runs[run].done)
				}
			}
		}
	case APIMessages, APIInvoke, APIConverse, APIOllama:
		if r.Ended || r.Stop != StopNone {
			return all
		}
		if len(a.e.over) > 0 {
			return func(run Run) bool { return slices.Contains(a.e.over, run.Block) }
		}
		if a.signed > 0 {
			return func(run Run) bool { return run.Block == a.signed-1 && run.Kind == KindReasoning }
		}
	default:
		a.foreign()
	}
	return nil
}

// responsesEnding is ending for an event of Responses, which says of a text, a
// part, an item and the answer when they are done.
func (a *answer) responsesEnding() func(Run) bool {
	if a.out.Ended {
		return all
	}
	name, ok := strings.CutSuffix(strings.TrimPrefix(a.event(), "response."), ".done")
	if !ok {
		return nil
	}
	item := a.number(a.get(0, "output_index"), 0, maxIndex)
	block := a.partIndex()
	if strings.HasPrefix(name, "reasoning_summary_") {
		block = summaryBlock + a.number(a.get(0, "summary_index"), 0, summaryBlock)
	}
	block += item * itemBlocks
	return func(run Run) bool {
		switch name {
		case "output_item":
			return run.Block/itemBlocks == item
		case "content_part", "reasoning_summary_part":
			return run.Block == block
		default:
			// The outputs of a shell are runs of their own in one event.
			typ, _, _ := strings.Cut(run.Type, ".")
			return run.Block == block && (run.Type == name || typ == name)
		}
	}
}

// head returns the members of the payload that every chunk of the answer repeats.
func (a *answer) head() []byte {
	names := ""
	switch a.r.API {
	case APIChat:
		names = "id object created model service_tier system_fingerprint"
	case APIGemini:
		names = "modelVersion responseId"
	case APIOllama:
		names = "model created_at"
	default:
	}
	if names == "" {
		return []byte{}
	}
	return a.chosen(names, maxHead)
}

// address returns the members of the payload that say what a piece belongs to,
// where the API has no number for all of that.
func (a *answer) address() []byte {
	if a.r.API != APIResponses {
		return nil
	}
	return a.chosen("item_id output_index content_index summary_index command_index", maxAddress)
}

// chosen returns the members of the payload with one of the names, one behind the
// other as in an object, with the tags that go behind stored IDs in them. A
// member that makes them longer than limit bytes is left out, as is one that is
// neither a string nor a number.
func (a *answer) chosen(names string, limit int) []byte {
	if a.charge(taken(int64(limit))); a.err != nil {
		return nil
	}
	out := make([]byte, 0, limit)
	for name := range strings.FieldsSeq(names) {
		p := a.x.Get(0, name)
		if k := a.x.Kind(p); k != jsonval.KindString && k != jsonval.KindNumber {
			continue
		}
		s := a.span(p)
		value := a.c.Raw(s)
		for _, t := range a.e.tags {
			if t.start >= s.Start && t.end <= s.End {
				value = concat(value[:t.start-s.Start], t.with, value[t.end-s.Start:])
			}
		}
		if len(out)+len(name)+len(value)+len(`,"":`) > limit {
			continue
		}
		if len(out) > 0 {
			out = append(out, ',')
		}
		out = append(append(append(append(out, '"'), name...), `":`...), value...)
	}
	return out
}
