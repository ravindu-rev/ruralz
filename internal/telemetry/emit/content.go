// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package emit

// Content is the text of one call to a provider, for the three content
// attributes of the gen_ai conventions
// (docs/architecture/10-observability.md "Content capture"). Each of its texts
// is one JSON array without space around its tokens, or empty for an attribute
// that the span does not get. Nothing changes them once a span has them.
type Content struct {
	// SystemInstructions are the parts of the system prompt that the API of the
	// request keeps apart from the messages.
	SystemInstructions []byte
	// InputMessages are the messages of the prompt.
	InputMessages []byte
	// OutputMessages is the message of the answer.
	OutputMessages []byte
	// Release gives back the memory that is reserved for the texts. It is
	// called once, from any goroutine, when the span is exported or dropped.
	Release func()
}

// ContentSpan is a Span that takes text beside its attributes, whose values are
// cut to a few hundred bytes. The spans of a sampled request are ContentSpans
// while spans are exported, and the no-op span of any other request is none, so
// a caller asks for one before it reads or copies a text.
type ContentSpan interface {
	Span
	// Await has the span wait for its text, which may be there only once what the
	// span measures is long over: it is exported when both End and SetContent have
	// come, whichever is first, with the attributes and the time of End. It comes
	// before End, and whoever calls it calls SetContent, with an empty Content where
	// there is no text in the end.
	Await()
	// SetContent gives the span its text, in place of what it had, and none with an
	// empty Content. It comes before End, but for a span that waits for it.
	SetContent(c Content)
}

// Empty reports whether c has no text for any attribute.
func (c *Content) Empty() bool {
	return len(c.SystemInstructions) == 0 && len(c.InputMessages) == 0 && len(c.OutputMessages) == 0
}
