// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package dialect

import (
	"github.com/ravindu-rev/ruralz/internal/jsonval"
)

// The fields of a Chat Completions answer and of a chunk of one, with those
// that mistral, ollama and other servers of the format add
// (https://github.com/openai/openai-python/blob/main/src/openai/types/chat/chat_completion_chunk.py,
// https://docs.mistral.ai/openapi.yaml,
// https://github.com/ollama/ollama/blob/main/openai/openai.go).
const (
	chatAnswerFields = "choices usage error moderation timings metadata " + chatAnswerWords
	chatAnswerWords  = "id object created model service_tier system_fingerprint obfuscation p"
	chatChoiceFields = "message delta logprobs prompt_logprobs " + chatChoiceWords
	chatChoiceWords  = "index finish_reason"
	chatOutputFields = "role content refusal reasoning reasoning_content tool_calls function_call audio annotations"
	chatAudioFields  = "id data transcript expires_at"
)

// transcriptBlock is the Block of what a model says in its audio, beside
// the text of its content.
const transcriptBlock = 1

// chatAnswer reads a whole answer of Chat Completions or one chunk of a
// stream.
func (a *answer) chatAnswer() {
	a.outline(0, chatAnswerFields, chatAnswerWords)
	a.failed(a.get(0, "error"))
	a.provider(a.get(0, "moderation"))
	a.provider(a.get(0, "timings"))
	a.echo("metadata", a.get(0, "metadata"))
	a.e.delta = !a.whole
	choices := 0
	for i, c := range a.elements(a.get(0, "choices")) {
		choices++
		a.chatChoice(i, c)
	}
	a.usage(a.get(0, "usage"), a.out.report.chatUsage)
	if choices == 0 && a.counted && !a.whole {
		// The usage chunk is the last one, whatever came before it.
		a.last = true
		a.e.Hidden = a.out.format.HideUsage
	}
}

// chatChoice reads one entry of choices.
func (a *answer) chatChoice(i int, c jsonval.Pos) {
	a.outline(c, chatChoiceFields, chatChoiceWords)
	a.message = a.number(a.get(c, "index"), i, maxIndex)
	m := a.get(c, "message")
	if !a.whole {
		// The first chunk with a delta commits, also the one that has no more
		// than the role in it.
		m = a.get(c, "delta")
		for range a.members(m) {
			a.e.Commits = true
			break
		}
	}
	a.chatOutput(m)
	a.logprobs(a.get(c, "logprobs"))
	a.logprobs(a.get(c, "prompt_logprobs"))
	if a.stop(a.get(c, "finish_reason"), chatStop) {
		a.ends(a.message)
		if a.out.Stop == StopError && a.e.Failure == nil {
			// Where the other APIs send an error, this one ends the answer with the
			// word for it, and mistral says no more than that.
			a.e.Failure = &Failure{Class: FailurePreContent, Code: a.out.Reason}
			a.out.Ended = true
		}
	}
}

// chatOutput reads the message of a choice, or what a chunk adds to it.
func (a *answer) chatOutput(m jsonval.Pos) {
	a.outline(m, chatOutputFields, "role")
	a.block = 0
	first := len(a.c.Parts)
	if a.content(a.get(m, "content"), a.chatPart); !a.whole {
		// In a stream each part goes on with the one text of its kind.
		a.inBlock(first, 0)
	}
	for _, name := range []string{"reasoning", "reasoning_content"} {
		a.block = 0
		a.text(KindReasoning, name, a.get(m, name))
	}
	a.block = 0
	a.text(KindRefusal, "refusal", a.get(m, "refusal"))
	if audio := a.get(m, "audio"); a.object(audio) {
		a.outline(audio, chatAudioFields, "expires_at")
		a.minted(a.get(audio, "id"))
		a.block = transcriptBlock
		a.uninspected(KindMedia, "audio", a.get(audio, "data"))
		a.block = transcriptBlock
		a.text(KindText, "transcript", a.get(audio, "transcript"))
	}
	for i, t := range a.elements(a.get(m, "tool_calls")) {
		a.block = a.number(a.get(t, "index"), i, maxIndex)
		a.chatToolCall(t)
	}
	if f := a.get(m, "function_call"); a.object(f) {
		a.block = 0
		a.fields(f, "name arguments")
		a.call("function_call", jsonval.NoPos, a.get(f, "name"), a.get(f, "arguments"))
	}
	a.shape(a.get(m, "annotations"), "url_citation title url", "type start_index end_index")
}

// chatStop sorts the finish_reason of Chat Completions. OpenAI reports a
// stop sequence like the end of the answer.
func chatStop(reason []byte) Stop {
	switch string(reason) {
	case "":
		return StopNone
	case "stop":
		return StopEnd
	case "length", "model_length":
		return StopLength
	case "tool_calls", "function_call":
		return StopTool
	case "content_filter":
		return StopPolicy
	case "error":
		return StopError
	default:
		return StopOther
	}
}
