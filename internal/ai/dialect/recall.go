// Copyright 2027 Revington
// SPDX-License-Identifier: Apache-2.0

package dialect

import (
	"strings"

	"github.com/ravindu-rev/ruralz/internal/jsonval"
	"github.com/ravindu-rev/ruralz/pkg/config/v1alpha1"
)

// recall is what a Responses request says about reasoning. A client of that API holds
// the conversation itself, the reasoning in it included, and sends all of it back each
// time (docs/architecture/06-ai-llm-gateway.md "Reasoning in Responses").
type recall struct {
	// summary is the reasoning.summary that the client asks for, or 0, and sealed
	// says that it asks for the encrypted reasoning.
	summary jsonval.Pos
	sealed  bool
	// maker names the candidate in a seal.
	maker sealName
	// trail is the hash of the conversation, for a provider that binds reasoning to it,
	// and state what that was where the model goes on.
	trail *trail
	state string
}

// reasons reports whether the client asks for the reasoning of the model, by its text,
// by what it is encrypted in or by the effort of it. Any other client gets none.
func (f *form) reasons() bool {
	return f.sealed || f.summary != 0 || f.effort != 0 && !f.x.Is(f.effort, "none")
}

// remember decides what becomes of the reasoning in the conversation. Until then each
// of it is a pieceForeign, and stays that where another candidate has made it.
func (f *form) remember() {
	if f.err != nil || f.api != APIResponses {
		return
	}
	switch f.to.API {
	case APIGemini:
		f.rememberSteps()
	case APIMessages, APIConverse:
		if f.reasons() || f.knows() {
			f.rememberTurns()
		}
	default:
	}
}

// knows reports whether any reasoning in the conversation is from this candidate.
func (f *form) knows() bool {
	for i := range f.pieces {
		if f.mine(&f.pieces[i]) {
			return true
		}
	}
	return false
}

// mine reports whether c is reasoning that this candidate has made, bound to the
// conversation in front of it.
func (f *form) mine(c *piece) bool {
	if c.kind != pieceForeign {
		return false
	}
	s, ok := unseal(f.inside(c.value))
	return ok && s.kind.bound() && s.maker == f.maker
}

// rememberTurns goes through the conversation as Anthropic and Bedrock get it, and
// keeps the reasoning that stands behind the same as when the model has made it.
func (f *form) rememberTurns() {
	t := newTrail()
	f.trail = t
	t.name("ruralz-ai-conversation-1")
	for i := range f.turns {
		if s := &f.turns[i]; s.role == RoleSystem {
			f.recite(s)
		}
	}
	if f.to.API != APIConverse || f.choice != choiceNone {
		for i := range f.tools {
			if d := &f.tools[i]; f.mayCall(d) {
				f.reciteTool(d)
			}
		}
	}
	for i := 0; i < len(f.turns); {
		if s := &f.turns[i]; s.role != RoleAssistant {
			if i++; s.role != RoleSystem {
				f.recite(s)
			}
			continue
		}
		end := i + 1
		for end < len(f.turns) && (f.turns[end].role == RoleAssistant || f.turns[end].role == RoleSystem) {
			end++
		}
		f.rememberRun(f.turns[i:end])
		i = end
	}
	f.state = t.fold()
}

// rememberRun decides about the reasoning in one message of the model, which the turns
// make. A provider takes all of that or none, and no message that ends with it.
func (f *form) rememberRun(turns []turn) {
	start := f.trail.fold()
	some, last := false, false
	for i := range turns {
		t := &turns[i]
		pieces := f.piecesOf(t)
		for j := range pieces {
			switch c := &pieces[j]; {
			case t.role == RoleSystem:
			case f.mine(c):
				c.kind, some, last = pieceThought, true, true
			case !c.kind.silent() && (c.kind != pieceText || !f.void(c.value)):
				last = false
			}
		}
		if t.calls.from < t.calls.to {
			last = false
		}
	}
	if !some {
		f.follows(turns)
		return
	}
	gone := pieceChanged
	if last {
		gone = pieceCut
	} else if f.follows(turns) {
		return
	}
	for i := range turns {
		pieces := f.piecesOf(&turns[i])
		for j := range pieces {
			if c := &pieces[j]; c.kind == pieceThought {
				c.kind = gone
			}
		}
	}
	f.trail.resume(start)
	f.follows(turns)
}

// follows adds the turns of the model to the trail, and reports whether each of its
// thoughts stands behind the same as when the model has made it. It ends at the first
// one that does not.
func (f *form) follows(turns []turn) bool {
	t := f.trail
	for i := range turns {
		if turns[i].role == RoleSystem {
			continue
		}
		pieces := f.piecesOf(&turns[i])
		for j := range pieces {
			c := &pieces[j]
			if c.kind != pieceThought {
				f.recitePiece(c)
				continue
			}
			s, _ := unseal(f.inside(c.value))
			var text []byte
			if c.note != 0 {
				text = f.inside(c.note)
			}
			if s.trail != t.thought(f.to.API, s.kind, text, s.data) {
				return false
			}
		}
		calls := f.callsOf(&turns[i])
		for j := range calls {
			c := &calls[j]
			args := []byte("{}")
			if !f.blank(c.args) {
				args = f.inside(c.args)
			}
			t.call(f.inside(c.id), f.inside(c.name), args)
		}
	}
	return true
}

// recite adds what the turn t says to the trail, where the model has not said it.
func (f *form) recite(t *turn) {
	switch t.role {
	case RoleSystem:
		f.trail.put('s')
	case RoleTool:
		f.trail.say('o', f.inside(f.calls[t.call].id))
	default:
	}
	pieces := f.piecesOf(t)
	for i := range pieces {
		f.recitePiece(&pieces[i])
	}
}

// recitePiece adds what the piece c says, if that is anything.
func (f *form) recitePiece(c *piece) {
	letter := byte('t')
	switch c.kind {
	case pieceText:
		if f.void(c.value) {
			return
		}
	case pieceImage:
		letter = 'i'
	case pieceAudio, pieceClip:
		letter = 'a'
	case pieceFile, pieceLink:
		letter = 'f'
	default:
		return
	}
	f.trail.say(letter, f.inside(c.value))
	if c.note != 0 {
		f.trail.say('n', f.inside(c.note))
	}
}

// reciteTool adds the definition of the function d.
func (f *form) reciteTool(d *toolDef) {
	t := f.trail
	t.say('d', f.inside(d.name))
	if !f.blank(d.description) {
		t.say('n', f.inside(d.description))
	}
	if d.parameters != 0 {
		t.value('p', f.x.Raw(d.parameters))
	}
	if d.strict {
		t.put('!')
	}
}

// rememberSteps puts the thought signatures of Gemini where they came from: beside the
// first call of a step, beside a text, or in a part of their own
// (https://aistudio.google.com/docs/thought-signatures). They are bound to no
// conversation.
func (f *form) rememberSteps() {
	// text is the last text of the model with nothing behind it, and waits the signature
	// of a call that comes next.
	var text, waits *piece
	for i := range f.turns {
		t := &f.turns[i]
		if t.role == RoleSystem {
			continue
		}
		pieces := f.piecesOf(t)
		for j := range pieces {
			c := &pieces[j]
			s, ok := seal{}, false
			if c.kind == pieceForeign {
				s, ok = unseal(f.inside(c.value))
			}
			switch {
			case c.kind == pieceText && t.role == RoleAssistant:
				if !f.void(c.value) {
					text, waits = c, nil
				}
			case !ok || s.maker != f.maker:
			case s.kind == sealCall:
				c.kind, waits, text = pieceChanged, c, nil
			case s.kind == sealText && text != nil:
				c.kind, text.note, text = pieceKept, c.value, nil
			case s.kind == sealText, s.kind == sealPart:
				c.kind, text = pieceThought, nil
			}
		}
		calls := f.callsOf(t)
		if len(calls) > 0 && waits != nil {
			calls[0].signature, waits.kind = waits.value, pieceKept
		}
		if len(calls) > 0 || t.role != RoleAssistant {
			text, waits = nil, nil
		}
	}
}

// signed writes the signature that the string at p holds. That of a Responses request
// stands behind the head of a seal.
func (f *form) signed(w *writer, p jsonval.Pos) {
	raw := f.inside(p)
	if s, ok := unseal(raw); ok && f.api == APIResponses {
		raw = s.data
	}
	w.text(func() { put(w, raw) })
}

// adapts reports whether the model decides itself how much it thinks when it is asked
// to, which is the only way to ask that every newer model of Anthropic takes. Those up
// to Claude 4.5 refuse it
// (https://platform.claude.com/docs/en/build-with-claude/thinking/reference/configuration).
func (f *form) adapts() bool {
	name := f.target
	if f.to.Dialect == v1alpha1.AIDialectBedrock {
		if !f.claude() {
			return false
		}
		_, name, _ = strings.Cut(name, "anthropic.")
	}
	for _, old := range [...]string{
		"claude-instant", "claude-v2", "claude-2", "claude-3", "claude-opus-4-0", "claude-opus-4-1", "claude-opus-4-20",
		"claude-opus-4-5", "claude-sonnet-4-0", "claude-sonnet-4-20", "claude-sonnet-4-5", "claude-haiku-4-5",
	} {
		if strings.HasPrefix(name, old) {
			return false
		}
	}
	return true
}
