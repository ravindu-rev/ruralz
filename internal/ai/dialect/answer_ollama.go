// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package dialect

import (
	"github.com/ravindu-rev/ruralz/internal/jsonval"
)

// The fields of an answer of the native API of Ollama
// (https://docs.ollama.com/api/chat,
// https://github.com/ollama/ollama/blob/main/api/types.go).
const (
	ollamaAnswerFields = "message error logprobs " + ollamaAnswerWords
	ollamaAnswerWords  = "model created_at done done_reason remote_model remote_host total_duration load_duration " +
		"prompt_eval_count prompt_eval_cached_count prompt_eval_duration eval_count eval_duration"
)

// ollamaAnswer reads a whole answer of Ollama or one line of a stream.
func (a *answer) ollamaAnswer() {
	a.outline(0, ollamaAnswerFields, ollamaAnswerWords)
	a.failed(a.get(0, "error"))
	a.message = 0
	if m := a.get(0, "message"); a.object(m) {
		a.ollamaOutput(m)
	}
	a.logprobs(a.get(0, "logprobs"))
	if a.x.Kind(a.get(0, "done")) != jsonval.KindTrue {
		return
	}
	a.out.Ended, a.last = true, true
	a.stop(a.get(0, "done_reason"), a.ollamaStop)
	a.usage(0, a.out.report.ollamaUsage)
}

// ollamaOutput reads the message of an answer, or what a line adds to it. A
// tool call comes whole.
func (a *answer) ollamaOutput(m jsonval.Pos) {
	a.outline(m, ollamaMessageFields, "role")
	a.e.delta = !a.whole
	a.block = 0
	a.text(KindReasoning, "thinking", a.get(m, "thinking"))
	a.block = 0
	a.text(KindText, "content", a.get(m, "content"))
	a.block = 0
	for _, e := range a.elements(a.get(m, "images")) {
		a.uninspected(KindMedia, "images", e)
	}
	for i, t := range a.elements(a.get(m, "tool_calls")) {
		index := a.get(t, "function", "index")
		a.block = a.number(index, i, maxIndex)
		a.ollamaCall(t)
		a.out.calls = true
	}
	for i := range a.c.Parts {
		a.e.Commits = a.e.Commits || !a.whole && a.c.filled(&a.c.Parts[i])
	}
}

// ollamaStop sorts the done_reason of Ollama, which is stop for an answer
// that ends in calls of tools too.
func (a *answer) ollamaStop(reason []byte) Stop {
	switch string(reason) {
	case "stop":
		if a.out.calls {
			return StopTool
		}
		return StopEnd
	case "length":
		return StopLength
	case "":
		return StopNone
	default:
		return StopOther
	}
}
