// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package mockai

import (
	"errors"
	"fmt"
	"net/http"
	"slices"

	"github.com/ravindu-rev/ruralz/internal/ai"
)

// Answer programs the answer to one call. The zero Answer is a completion
// without any content that ends in good order.
//
// The content is a list of pieces, and a stream sends each piece in an event
// of its own, in the order of the members below. A piece is one string of
// Thinking, Text, Refusal, Audio or of the Arguments of a tool call; a tool
// call that the dialect sends whole (gemini, mistral and ollama) is one
// piece, and so is the code of a Container. Position counts pieces.
//
// An Answer that its dialect cannot express in any of its APIs is refused
// when it is scripted. One that the API of the call cannot express is
// answered with status 500, and Call.Problem says why.
type Answer struct {
	// Thinking is the reasoning the provider shows: thinking blocks of
	// anthropic and InvokeModel, thought parts of gemini, reasoningContent of
	// Converse, thinking of ollama and mistral, a reasoning summary of
	// Responses. Chat Completions of openai shows none.
	Thinking []string
	// Container reports that the model ran code in a container, whose ID is
	// stored state of the account: container of an Anthropic message, a code
	// interpreter call of Responses. A call that names a container of an
	// earlier answer runs in that one.
	Container bool
	// Text is the text of the answer.
	Text []string
	// Refusal is the text in which the model declines, for which openai alone
	// has a place of its own: refusal of Chat Completions, a refusal part of
	// Responses.
	Refusal []string
	// Audio is the transcript of a spoken answer of Chat Completions of
	// openai, whose ID is stored state of the account.
	Audio []string
	// ToolCalls are the calls of client tools the answer asks for.
	ToolCalls []ToolCall

	// Stop says why the answer ends; the zero value is an answer the model
	// finished, with a tool call where it has one.
	Stop Stop
	// Reason, when set, is sent in place of the dialect's own name for Stop:
	// a reason that Stop has no value for, such as pause_turn or RECITATION.
	Reason string

	// Usage is what the provider reports. nil reports the count of the prompt
	// (Config.Count) as Input and the number of pieces as Output.
	Usage *ai.Usage
	// ToolUsePrompt is the part of Usage.Input that gemini reports apart, as
	// toolUsePromptTokenCount.
	ToolUsePrompt int64
	// UsageAt says which events carry the usage.
	UsageAt UsageAt

	// Preamble adds this many events without content before the first content
	// event: ping events of anthropic and InvokeModel, chunks with usage alone
	// of gemini. The other APIs document no such event.
	Preamble int
	// Join sends the last piece in the event that ends the answer, which Chat
	// Completions, gemini and ollama allow.
	Join bool

	// Failure, when set, answers with an error status in the dialect's form
	// and nothing of the above; Code picks one of the codes the dialect
	// documents for that class, such as slow_down.
	Failure Failure
	Code    string
	// Header is added to the response, replacing what the mock sends itself:
	// Retry-After, or the anthropic-ratelimit-* fields.
	Header http.Header

	// Raw, when set, is sent as it is in place of everything above but
	// Header, for a response no provider documents.
	Raw *Raw

	// Holds keep the answer waiting, each at its Position until its Gate
	// opens.
	Holds []Hold
	// Fault breaks the answer.
	Fault *Fault
	// Chunk, when positive, writes the body in slices of this many bytes, each
	// flushed on its own, so events are cut anywhere and small ones arrive
	// together. 0 writes and flushes event by event.
	Chunk int
}

// ToolCall is a call of a tool the client runs.
type ToolCall struct {
	// Name is the tool's name.
	Name string
	// Arguments is the JSON text of the arguments, in pieces.
	Arguments []string
}

// Stop is why an answer ends.
type Stop string

// The reasons to stop.
const (
	// StopEnd is an answer the model finished.
	StopEnd Stop = ""
	// StopLength is an answer that reached the output cap.
	StopLength Stop = "length"
	// StopRefused is an answer that the provider ended for its content policy:
	// content_filter of openai, refusal of anthropic and InvokeModel, SAFETY of
	// gemini, content_filtered of Converse. mistral and ollama document none.
	StopRefused Stop = "refused"
	// StopBlocked is a prompt that gemini refused before it answered:
	// promptFeedback.blockReason, and no candidate.
	StopBlocked Stop = "blocked"
	// StopGuardrail is an answer that a guardrail of the request itself ended:
	// guardrail_intervened of Converse, and with InvokeModel the action
	// INTERVENED beside an answer that ends as any other.
	StopGuardrail Stop = "guardrail"
	// StopContext is an answer that filled the context window:
	// model_context_window_exceeded of anthropic and bedrock, model_length of
	// mistral.
	StopContext Stop = "context"
	// StopFailed is an answer that ends in an error the API reports as its
	// outcome: response.failed of Responses, finish_reason error of mistral.
	StopFailed Stop = "failed"
)

// UsageAt says which events of a stream carry the usage.
type UsageAt string

// The places of the usage.
const (
	// UsageLast sends it where the dialect documents it: once, at the end,
	// after what message_start of anthropic says of the input.
	UsageLast UsageAt = ""
	// UsageEvery sends it several times, its output counts growing up to the
	// final ones: on every chunk of gemini, in several message_delta events of
	// anthropic and InvokeModel.
	UsageEvery UsageAt = "every"
	// UsageAfter sends it in a chunk of its own after the one with the finish
	// reason, of mistral.
	UsageAfter UsageAt = "after"
	// UsageNever leaves it out of an answer that ends in good order, which
	// every API but Messages of anthropic allows.
	UsageNever UsageAt = "never"
)

// Raw is a response given byte for byte.
type Raw struct {
	// Status is the status; 0 means 200.
	Status int
	// Writes is the body, each element written and flushed on its own. For a
	// Position each is a piece.
	Writes [][]byte
}

// Hold keeps an answer at a Position until its Gate opens.
type Hold struct {
	At   Position
	Gate *Gate
}

// Fault breaks an answer at a Position.
type Fault struct {
	At   Position
	Kind FaultKind
	// Failure is the error that Report sends, Code its code; "" sends the
	// example of the dialect's documentation. A stream of mistral names no
	// failure: it ends with finish_reason error whatever broke it.
	Failure Failure
	Code    string
}

// FaultKind is how an answer breaks.
type FaultKind string

// The faults.
const (
	// Cut drops the connection, or resets the stream of HTTP/2.
	Cut FaultKind = "cut"
	// Quit ends the response in good order although the answer is not
	// finished: a stream without its last events.
	Quit FaultKind = "quit"
	// Report sends the dialect's error within the stream and ends it: the
	// error event of anthropic, modelStreamErrorException of bedrock. A call
	// that asked for no stream gets the error as its status instead.
	Report FaultKind = "report"
)

// Position is a place in the response. The zero Position is BeforeHeaders.
//
// A response that is no stream, whose body is one JSON document, has three
// places: before its headers, before its body and, for every other Position,
// halfway through its body.
type Position struct {
	place place
	piece int
}

type place int

const (
	atHeaders place = iota
	atBody
	atContent
	atPiece
	atUsage
	atEnd
)

// BeforeHeaders is the place before the status line.
func BeforeHeaders() Position { return Position{} }

// BeforeBody is the place after the headers and before the first event.
func BeforeBody() Position { return Position{place: atBody} }

// BeforeContent is the place before the first content event, as
// docs/architecture/06-ai-llm-gateway.md "Native APIs, caps and events"
// names it for each API: what a Node commits on. Events without content,
// such as message_start, have been sent.
func BeforeContent() Position { return Position{place: atContent} }

// AfterPiece is the place right after the event with the piece n, counted
// from 1.
func AfterPiece(n int) Position { return Position{place: atPiece, piece: n} }

// BeforeUsage is the place before the event with the final usage; in an
// answer without one, before the event that would carry it.
func BeforeUsage() Position { return Position{place: atUsage} }

// BeforeEnd is the place before the last event.
func BeforeEnd() Position { return Position{place: atEnd} }

// String names p in an error.
func (p Position) String() string {
	switch p.place {
	case atBody:
		return "before the body"
	case atContent:
		return "before the first content event"
	case atPiece:
		return fmt.Sprintf("after piece %d", p.piece)
	case atUsage:
		return "before the usage"
	case atEnd:
		return "before the end"
	default:
		return "before the headers"
	}
}

// pieces returns how many pieces a has in an API that sends a tool call
// whole, or in its arguments' pieces.
func (a *Answer) pieces(wholeCalls bool) int {
	n := len(a.Thinking) + len(a.Text) + len(a.Refusal) + len(a.Audio)
	for _, c := range a.ToolCalls {
		if wholeCalls {
			n++
		} else {
			n += len(c.Arguments)
		}
	}
	return n
}

// completion names the first member of a that only a completion has; "" for
// none.
func (a *Answer) completion() string {
	for _, m := range []struct {
		name string
		set  bool
	}{
		{"Thinking", len(a.Thinking) > 0},
		{"Container", a.Container},
		{"Text", len(a.Text) > 0},
		{"Refusal", len(a.Refusal) > 0},
		{"Audio", len(a.Audio) > 0},
		{"ToolCalls", len(a.ToolCalls) > 0},
		{"Stop", a.Stop != StopEnd},
		{"Reason", a.Reason != ""},
		{"ToolUsePrompt", a.ToolUsePrompt != 0},
		{"UsageAt", a.UsageAt != UsageLast},
		{"Preamble", a.Preamble != 0},
		{"Join", a.Join},
	} {
		if m.set {
			return m.name
		}
	}
	return ""
}

// validate checks what no dialect allows. Errors carry no package prefix.
func (a *Answer) validate() error {
	switch {
	case a.Preamble < 0:
		return fmt.Errorf("negative Preamble %d", a.Preamble)
	case a.Chunk < 0:
		return fmt.Errorf("negative Chunk %d", a.Chunk)
	case a.Failure == "" && a.Code != "":
		return errors.New("a Code without the Failure it belongs to")
	case a.Raw != nil && a.Failure != "":
		return errors.New("both Raw and Failure")
	case a.Raw != nil && a.completion() != "":
		return fmt.Errorf("both Raw and %s", a.completion())
	case a.Raw != nil && a.Raw.Status != 0 && (a.Raw.Status < 200 || a.Raw.Status > 599):
		return fmt.Errorf("status %d outside 200..599", a.Raw.Status)
	}
	if u := a.Usage; u != nil {
		if slices.Min([]int64{u.Input, u.CacheRead, u.CacheWrite, u.ExtendedCacheWrite, u.Output, u.Reasoning, u.WebSearches, u.WebFetches}) < 0 {
			return fmt.Errorf("a negative count in Usage %+v", *u)
		}
		if u.Reasoning > u.Output {
			return fmt.Errorf("%d reasoning tokens of %d output tokens", u.Reasoning, u.Output)
		}
	}
	if in := a.usage(0, 0).Input; a.ToolUsePrompt < 0 || a.ToolUsePrompt > in {
		return fmt.Errorf("ToolUsePrompt %d is no part of the %d input tokens of Usage", a.ToolUsePrompt, in)
	}
	for i, h := range a.Holds {
		if h.Gate == nil {
			return fmt.Errorf("Holds[%d] has no Gate", i) //nolint:staticcheck // ST1005: Holds is the name of a field.
		}
	}
	if f := a.Fault; f != nil {
		switch f.Kind {
		case Cut, Quit:
			if f.Failure != "" || f.Code != "" {
				return fmt.Errorf("a Failure for a fault that reports none, %q", f.Kind)
			}
			if f.Kind == Quit && f.At == BeforeHeaders() {
				return errors.New("a Quit before the headers, which is no response")
			}
		case Report:
			if f.At == BeforeHeaders() {
				return errors.New("a Report before the headers, which Answer.Failure is")
			}
			if a.Raw != nil {
				return errors.New("a Report within a Raw answer, which gives its own bytes")
			}
			if f.Failure == "" && f.Code != "" {
				return errors.New("a Code without the Failure it belongs to")
			}
		default:
			return fmt.Errorf("unknown fault %q", f.Kind)
		}
	}
	return nil
}

// usage returns the usage of a, which counts prompt input tokens and pieces
// output tokens unless a says otherwise.
func (a *Answer) usage(prompt int64, pieces int) ai.Usage {
	if a.Usage != nil {
		return *a.Usage
	}
	return ai.Usage{Input: prompt, Output: int64(pieces)}
}

// clone copies the mutable parts of a, so a later change by the caller does
// not reach the Server. A Gate stays shared: the test opens it.
func (a *Answer) clone() Answer {
	c := *a
	c.Thinking = slices.Clone(a.Thinking)
	c.Text = slices.Clone(a.Text)
	c.Refusal = slices.Clone(a.Refusal)
	c.Audio = slices.Clone(a.Audio)
	c.ToolCalls = slices.Clone(a.ToolCalls)
	for i := range c.ToolCalls {
		c.ToolCalls[i].Arguments = slices.Clone(c.ToolCalls[i].Arguments)
	}
	c.Header = a.Header.Clone()
	c.Holds = slices.Clone(a.Holds)
	if a.Usage != nil {
		u := *a.Usage
		c.Usage = &u
	}
	if a.Raw != nil {
		r := Raw{Status: a.Raw.Status, Writes: make([][]byte, len(a.Raw.Writes))}
		for i, w := range a.Raw.Writes {
			r.Writes[i] = slices.Clone(w)
		}
		c.Raw = &r
	}
	if a.Fault != nil {
		f := *a.Fault
		c.Fault = &f
	}
	return c
}
