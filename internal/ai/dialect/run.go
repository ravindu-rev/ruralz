// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package dialect

import (
	"bytes"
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
}

// Run returns the run that the text at the position i of Texts is a piece of, and
// false for a text that the event has whole: one in an answer that is one JSON
// document, the name of a tool, or what an event that ends a part says again.
func (e *Event) Run(i int) (Run, bool) {
	t := &e.Texts[i]
	p := &e.Parts[t.Part]
	if !e.delta || p.Repeat || p.Echo || p.Message < 0 {
		return Run{}, false
	}
	typ := p.Type
	switch p.Kind {
	case KindText, KindReasoning, KindRefusal:
	case KindToolCall, KindToolResult:
		if e.api == APIGemini || e.api == APIOllama {
			// Their calls and results come whole.
			return Run{}, false
		}
		if t.Span != p.Value && p.Kind == KindToolResult {
			// The texts of a result sit in members of the value.
			member := resultMember(e.Body, t.Start)
			if t.Form != FormString || member == "" {
				return Run{}, false
			}
			return Run{Message: p.Message, Block: p.Block, Kind: p.Kind, Type: typ + "." + member}, true
		}
	default:
		return Run{}, false
	}
	if t.Span != p.Value {
		return Run{}, false
	}
	if e.api == APIMessages {
		typ = strings.TrimSuffix(typ, "_delta")
	}
	return Run{Message: p.Message, Block: p.Block, Kind: p.Kind, JSON: t.Form == FormPartial, Type: typ}, true
}

// resultMembers are the members in which a stream gives what a tool of the
// provider has answered, piece by piece: text of Converse, and the two outputs
// of a shell of Responses.
const resultMembers = "text stdout stderr"

// resultMember returns which of resultMembers the value at start is, and "" for
// any other value.
func resultMember(body []byte, start int) string {
	before := bytes.TrimRight(body[:start], " \t\r\n")
	if len(before) == 0 || before[len(before)-1] != ':' {
		return ""
	}
	before = bytes.TrimRight(before[:len(before)-1], " \t\r\n")
	for name := range strings.FieldsSeq(resultMembers) {
		if rest, ok := bytes.CutSuffix(before, []byte(`"`+name+`"`)); ok && !bytes.HasSuffix(rest, []byte(`\`)) {
			return name
		}
	}
	return ""
}

// Ends yields the runs that end with the event, in the order in which they began:
// those of which no later event has a piece. It yields none without
// AnswerOptions.Runs. Whoever holds back the end of a run
// gives it out here, in the last piece of the run that the event itself has, or
// else in an event of its own in front of this one, which Late makes.
//
// A run of Chat Completions ends with its choice, for the texts and the calls of
// a choice may go on side by side. Those of the other APIs end with their block,
// or with the message. An event that reports a failure ends none, and neither
// does a stream that breaks off: what was held back goes nowhere then.
func (e *Event) Ends() iter.Seq[Run] {
	return func(yield func(Run) bool) {
		for i := range e.ending {
			if !yield(e.ending[i].run) {
				return
			}
		}
	}
}

// openRun is what a Reader remembers of a run until it ends.
type openRun struct {
	run Run
	// began is its number among the runs of the stream.
	began int
	// address are the members beside a piece of it that say what it belongs to,
	// as the client gets them.
	address []byte
}

// The bounds of what a Reader keeps to write an event of its own: of the members
// that name the answer in each chunk, and of those beside the pieces of a run.
const (
	maxHead    = 1 << 10
	maxAddress = 320
)

// openRunSize is the size of an openRun, in bytes.
const openRunSize = 72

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
		if _, open := r.runs[run]; open {
			continue
		}
		if len(r.runs) >= maxEntries {
			a.tooMany()
			return
		}
		// The map has a key and a value for each, and as much room again.
		a.charge(4 * openRunSize)
		if r.runs == nil {
			r.runs = map[Run]openRun{}
		}
		if r.head == nil {
			r.head = a.head()
		}
		if a.err != nil {
			return
		}
		r.runs[run] = openRun{run: run, began: r.began, address: a.address()}
		r.began++
	}
	if over := a.ending(); over != nil && len(r.runs) > 0 && a.err == nil {
		a.err = r.endRuns(e, over, &a.budget)
	}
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
	}
	slices.SortFunc(e.ending, func(a, b openRun) int { return cmp.Compare(a.began, b.began) })
	e.head, e.sequence = r.head, r.sequence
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
			// A part of another kind ends the text before it.
			return func(run Run) bool { return run.Message == r.flow.message && run.Block < r.flow.block }
		}
	default:
		if r.Ended || r.Stop != StopNone {
			return all
		}
		if len(a.e.over) > 0 {
			return func(run Run) bool { return slices.Contains(a.e.over, run.Block) }
		}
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
	block := a.number(a.get(0, "content_index"), 0, summaryBlock)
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
