// Copyright 2027 Revington
// SPDX-License-Identifier: Apache-2.0

package dialect

import (
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"hash"
	"unicode/utf8"

	"github.com/ravindu-rev/ruralz/internal/jsonval"
	"github.com/ravindu-rev/ruralz/pkg/config/v1alpha1"
)

// Providers sign the reasoning of their models, or encrypt all of it, and want it
// back as it was in the next request of the conversation. The Responses API has one
// place for that, the encrypted_content of a reasoning item, which a client keeps and
// returns without reading it. The façade puts there what the provider has given,
// behind a head of its own
// (docs/architecture/06-ai-llm-gateway.md "Reasoning in Responses"):
//
//	ruralz1:   the mark, with the number of this format
//	t          what stands behind the head, one sealKind
//	8 letters  the candidate that has made it
//	8 letters  the conversation in front of it, for reasoning that is bound to that
//
// Nothing in the head is a secret, and nothing in it is trusted: it only says which
// reasoning a provider would refuse, so that the Node leaves that out. A provider
// checks its own signature.

// sealMark starts every encrypted_content that the Node has made.
const sealMark = "ruralz1:"

// sealWidth is the length of each of the two names in the head, in letters of
// base64url, and sealBytes the bytes of the hash that they stand for.
const (
	sealWidth = 8
	sealBytes = sealWidth / 4 * 3
)

// sealKind says what a sealed text is.
type sealKind byte

const (
	// sealThinking is the signature of a reasoning text of Claude, and
	// sealRedacted a block of reasoning that is encrypted whole.
	sealThinking sealKind = 't'
	sealRedacted sealKind = 'r'
	// The thought signatures of Gemini: that of the function call that follows,
	// that of the text in front of it, and that of a part without a text.
	sealCall sealKind = 'c'
	sealText sealKind = 'x'
	sealPart sealKind = 'p'
)

// bound reports whether the provider takes what is sealed behind the same
// conversation only, so the head names that.
func (k sealKind) bound() bool { return k == sealThinking || k == sealRedacted }

// sealName is one of the two names in a head.
type sealName [sealWidth]byte

// seal is what the encrypted_content of a reasoning item holds.
type seal struct {
	kind sealKind
	// maker names the candidate, and trail the conversation where kind is bound to it.
	maker, trail sealName
	// data is the text of the provider as a JSON string writes it.
	data []byte
}

// head appends to dst what stands in front of the data.
func (s *seal) head(dst []byte) []byte {
	dst = append(append(append(dst, sealMark...), byte(s.kind)), s.maker[:]...)
	if s.kind.bound() {
		dst = append(dst, s.trail[:]...)
	}
	return dst
}

// sealHead bounds the length of a head.
const sealHead = len(sealMark) + 1 + 2*sealWidth

// unseal reads the text raw of a JSON string, and reports false for one that no Node
// has made, such as that of OpenAI. A client may write any character of it as an
// escape sequence.
func unseal(raw []byte) (s seal, ok bool) {
	var kind [1]byte
	if raw, ok = cutStart(raw, sealMark); !ok {
		return seal{}, false
	}
	if raw, ok = plainStart(raw, kind[:]); !ok {
		return seal{}, false
	}
	switch s.kind = sealKind(kind[0]); s.kind {
	case sealThinking, sealRedacted, sealCall, sealText, sealPart:
	default:
		return seal{}, false
	}
	if raw, ok = plainStart(raw, s.maker[:]); ok && s.kind.bound() {
		raw, ok = plainStart(raw, s.trail[:])
	}
	if !ok || len(raw) == 0 {
		return seal{}, false
	}
	s.data = raw
	return s, true
}

// plainStart fills head with the first characters of raw, the text of a JSON string,
// and returns the rest. It reports false where these are not all of ASCII.
func plainStart(raw, head []byte) (rest []byte, ok bool) {
	var buf [utf8.UTFMax]byte
	for i := range head {
		if len(raw) == 0 {
			return nil, false
		}
		n := unitLen(raw)
		char := jsonval.AppendUnescaped(buf[:0], raw[:n])
		if len(char) != 1 {
			return nil, false
		}
		head[i], raw = char[0], raw[n:]
	}
	return raw, true
}

// makerOf names the candidate that a request goes to: the AIProvider account, whose
// dialect is d, and the provider's own name model. The reasoning of one is of no use to
// another: a provider refuses a signature that it has not made, or that another account
// or another model of its own has.
func makerOf(account string, d v1alpha1.AIDialect, model string) sealName {
	t := newTrail()
	for _, s := range []string{"ruralz-ai-maker-1", account, string(d), model} {
		t.name(s)
	}
	return t.print()
}

// trail is a running hash of a conversation as the provider gets it. Claude signs its
// reasoning together with all that came before it, the system prompt and the tools
// included, and may refuse a request that has the one without the other
// (https://platform.claude.com/docs/en/build-with-claude/preserved-thinking/prefix-checks).
// So the Node writes down what that was, and leaves reasoning out that no longer
// stands behind the same.
//
// What it adds are the texts as they read and no spelling of them, in the order of the
// conversation. Each has a letter in front that says what it is, and a byte behind it
// that is no part of any text in UTF-8.
type trail struct {
	sum  hash.Hash
	text jsonval.Unescaper
	one  [1]byte
	made [sha256.Size]byte
}

func newTrail() *trail { return &trail{sum: sha256.New()} }

// textEnd stands behind each text.
const textEnd = 0xff

// put adds one byte.
func (t *trail) put(c byte) {
	t.one[0] = c
	_, _ = t.sum.Write(t.one[:])
}

// name adds the string s, a word of the Node or of the configuration.
func (t *trail) name(s string) {
	_, _ = t.sum.Write([]byte(s))
	t.put(textEnd)
}

// say adds what the text raw of a JSON string reads as, as one of the kind that the
// letter says.
func (t *trail) say(letter byte, raw []byte) {
	t.put(letter)
	t.text = jsonval.Unescaper{Raw: raw}
	for piece := t.text.Next(); piece != nil; piece = t.text.Next() {
		_, _ = t.sum.Write(piece)
	}
	t.put(textEnd)
}

// value adds the JSON value raw without the space between its tokens, which says
// nothing.
func (t *trail) value(letter byte, raw []byte) {
	t.put(letter)
	for run := range runs(raw) {
		_, _ = t.sum.Write(run)
	}
	t.put(textEnd)
}

// arguments does what value does for the JSON text that the string raw holds: a client
// may have read the arguments of a call and written them anew.
func (t *trail) arguments(raw []byte) {
	t.put('j')
	quoted, skip := false, false
	t.text = jsonval.Unescaper{Raw: raw}
	for piece := t.text.Next(); piece != nil; piece = t.text.Next() {
		from := 0
		for i, c := range piece {
			switch {
			case skip:
				skip = false
			case quoted && c == '\\':
				skip = true
			case c == '"':
				quoted = !quoted
			case !quoted && isSpace(c):
				_, _ = t.sum.Write(piece[from:i])
				from = i + 1
			}
		}
		_, _ = t.sum.Write(piece[from:])
	}
	t.put(textEnd)
}

// call adds a call of the model.
func (t *trail) call(id, name, args []byte) {
	t.say('c', id)
	t.say('m', name)
	t.arguments(args)
}

// thought adds reasoning that the model has given in the API a, and returns the name of
// the conversation in front of it. Bedrock wants the text back with its signature
// (https://docs.aws.amazon.com/bedrock/latest/APIReference/API_runtime_ReasoningTextBlock.html),
// so that counts as standing in front. Anthropic takes any text.
func (t *trail) thought(a API, k sealKind, text, data []byte) sealName {
	if a == APIConverse && k == sealThinking {
		t.say('w', text)
	}
	name := t.print()
	t.say('g', data)
	return name
}

// fold starts anew with the hash of all that was added so far, and returns that. It
// marks the place where a model begins to answer, from which resume goes on in another
// trail.
func (t *trail) fold() string {
	state := string(t.sum.Sum(t.made[:0]))
	t.resume(state)
	return state
}

// resume starts anew with what fold has returned.
func (t *trail) resume(state string) {
	t.sum.Reset()
	_, _ = t.sum.Write([]byte(state))
}

// print returns the name that a seal has for all that was added so far.
func (t *trail) print() (name sealName) {
	base64.RawURLEncoding.Encode(name[:], t.sum.Sum(t.made[:0])[:sealBytes])
	return name
}

// madeID is in the IDs that the Node makes for what an answer of the façade has, behind
// what OpenAI starts such an ID with. A provider knows none of them.
const madeID = "ruralz_"

// AnswerID returns the ID that the Node gives to an answer of the façade, for
// TranslatorOptions.ID: what OpenAI starts one with in the API of e, and random.
func (e Endpoint) AnswerID(random [16]byte) string {
	start := "chatcmpl-"
	if e.API == APIResponses {
		start = "resp_" + madeID
	}
	return start + hex.EncodeToString(random[:])
}

// madeHere reports whether the text raw of a JSON string is an ID that a Node has made: of
// a response, a message, a reasoning item or the call of a function.
func madeHere(raw []byte) bool {
	for _, start := range [...]string{"resp_" + madeID, "msg_" + madeID, "rs_" + madeID, "fc_" + madeID} {
		if _, ok := cutStart(raw, start); ok {
			return true
		}
	}
	return false
}
