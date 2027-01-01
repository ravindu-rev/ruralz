// Copyright 2027 Revington
// SPDX-License-Identifier: Apache-2.0

package dialect

import (
	"crypto/sha256"
	"encoding/base64"
	"testing"

	"github.com/ravindu-rev/ruralz/pkg/config/v1alpha1"
)

// TestUnseal: the head of a seal reads back as it was written, in every spelling that a
// client may give the text, and nothing else passes for one.
func TestUnseal(t *testing.T) {
	maker, trail := sealName([]byte("MMMM-_MM")), sealName([]byte("TTTTTTTT"))
	for _, s := range []struct {
		kind sealKind
		head string
	}{
		{sealThinking, "ruralz1:tMMMM-_MMTTTTTTTT"},
		{sealRedacted, "ruralz1:rMMMM-_MMTTTTTTTT"},
		{sealCall, "ruralz1:cMMMM-_MM"},
		{sealText, "ruralz1:xMMMM-_MM"},
		{sealPart, "ruralz1:pMMMM-_MM"},
	} {
		made := seal{kind: s.kind, maker: maker}
		if s.kind.bound() {
			made.trail = trail
		}
		head := string(made.head(nil))
		if head != s.head || len(head) > sealHead {
			t.Errorf("the head of %c is %q, want %q", s.kind, head, s.head)
		}
		escaped := ""
		for _, c := range []byte(head) {
			escaped += `\u00` + string("0123456789abcdef"[c>>4]) + string("0123456789ABCDEF"[c&15])
		}
		for _, raw := range []string{head + `c2\/u`, escaped + `c2\/u`} {
			got, ok := unseal([]byte(raw))
			if !ok || got.kind != made.kind || got.maker != made.maker || got.trail != made.trail || string(got.data) != `c2\/u` {
				t.Errorf("%s reads as %+v, %v", raw, got, ok)
			}
		}
		// Nothing is sealed without data, and a head has all of its letters.
		for n := range len(head) + 1 {
			if got, ok := unseal([]byte(head[:n])); ok {
				t.Errorf("%q reads as %+v", head[:n], got)
			}
		}
	}
	for _, raw := range []string{
		"gAAAAABoISQ24OyVRYbk==", "ruralz2:tMMMMMMMMTTTTTTTTc2ln", "RURALZ1:tMMMMMMMMTTTTTTTTc2ln", "ruralz1:qMMMMMMMMTTTTTTTTc2ln",
		`ruralz1:\u0000MMMMMMMMTTTTTTTTc2ln`, "ruralz1:tMMMMéMMMTTTTTTTTc2ln", `ruralz1:tMMMM\u00e9MMMTTTTTTTTc2ln`, `ruralz1:tMMMM\ud83d\ude00MMTTTTTTTTc2ln`,
	} {
		if got, ok := unseal([]byte(raw)); ok {
			t.Errorf("%q reads as %+v", raw, got)
		}
	}
}

// printOf returns the name of the bytes that a trail has hashed.
func printOf(text string) (name sealName) {
	sum := sha256.Sum256([]byte(text))
	base64.RawURLEncoding.Encode(name[:], sum[:sealBytes])
	return name
}

// TestMakerOf: every Node gives a candidate the same name, after every release, and no two
// candidates have one.
func TestMakerOf(t *testing.T) {
	if got, want := makerOf("prod", v1alpha1.AIDialectAnthropic, "claude-opus-5-6"), printOf("ruralz-ai-maker-1\xffprod\xffanthropic\xffclaude-opus-5-6\xff"); got != want {
		t.Errorf("makerOf = %s, want %s", got, want)
	}
	seen := map[sealName]string{}
	for _, c := range [][3]string{
		{"prod", "anthropic", "claude-opus-5-6"},
		{"eu", "anthropic", "claude-opus-5-6"},
		{"prod", "bedrock", "claude-opus-5-6"},
		{"prod", "anthropic", "claude-opus-5"},
		{"prodanthropic", "", "claude-opus-5-6"},
		{"", "anthropic", "claude-opus-5-6"},
	} {
		name := makerOf(c[0], v1alpha1.AIDialect(c[1]), c[2])
		if other, ok := seen[name]; ok {
			t.Errorf("%v has the name of %s", c, other)
		}
		seen[name] = c[0] + " " + c[1] + " " + c[2]
	}
}

// TestTrail: every Node writes a conversation down in the same way, after every release:
// another one would leave out the reasoning of every conversation that is under way.
func TestTrail(t *testing.T) {
	body := `{"model":"assistant","instructions":"Be\u0020kind.","input":[{"role":"developer","content":"Be brief."},` +
		`{"role":"user","content":[{"type":"input_text","text":"See?"},{"type":"input_image","image_url":"data:image/png;base64,iVBORw0KGgo=","detail":"low"}]}],` +
		`"tools":[{"type":"function","name":"f","description":"Does it","parameters":{ "type" : "object" },"strict":true}],"reasoning":{"effort":"low"}}`
	c, err := facadeCallOf(responsesPath, body, targetOf(v1alpha1.AIDialectAnthropic), nil)
	if err != nil {
		t.Fatal(err)
	}
	const asked = "ruralz-ai-conversation-1\xff" + "stBe kind.\xff" + "stBe brief.\xff" + "df\xff" + "nDoes it\xff" + `p{"type":"object"}` + "\xff" + "!" +
		"tSee?\xff" + "idata:image/png;base64,iVBORw0KGgo=\xff" + "nlow\xff"
	before := sha256.Sum256([]byte(asked))
	if c.Format.state != string(before[:]) {
		t.Errorf("the conversation is written down in another way than %q", asked)
	}
	// The model thinks, says something, calls a function, and thinks once more.
	tr := newTrail()
	tr.resume(c.Format.state)
	if got, want := tr.thought(APIMessages, sealThinking, []byte("Hm."), []byte("c2ln")), printOf(string(before[:])); got != want {
		t.Errorf("the first thought stands behind %s, want %s", got, want)
	}
	tr.say('t', []byte(`So\n`))
	tr.call([]byte("call_1"), []byte("f"), []byte(`{ \"a\" : \"b \\\" c\" }`))
	const said = "gc2ln\xff" + "tSo\n\xff" + "ccall_1\xff" + "mf\xff" + `j{"a":"b \" c"}` + "\xff"
	if got, want := tr.thought(APIMessages, sealThinking, []byte("Hm."), []byte("bmV4dA==")), printOf(string(before[:])+said); got != want {
		t.Errorf("the second thought stands behind %s, want %s", got, want)
	}
	// Bedrock signs the text of a thought too.
	tr.resume(c.Format.state)
	if got, want := tr.thought(APIConverse, sealThinking, []byte("Hm."), []byte("c2ln")), printOf(string(before[:])+"wHm.\xff"); got != want {
		t.Errorf("a thought of Bedrock stands behind %s, want %s", got, want)
	}
	if got, want := tr.thought(APIConverse, sealRedacted, nil, []byte("cmVk")), printOf(string(before[:])+"wHm.\xffgc2ln\xff"); got != want {
		t.Errorf("an encrypted thought of Bedrock stands behind %s, want %s", got, want)
	}
}

// TestAnswerID: an answer of the façade has an ID as OpenAI writes one in the same API, and
// that of Responses, under which nobody has an answer in store, is known by its look.
func TestAnswerID(t *testing.T) {
	random := [16]byte{1, 2, 3, 15: 255}
	for api, want := range map[API]string{
		APIChat:      "chatcmpl-010203000000000000000000000000ff",
		APIResponses: "resp_ruralz_010203000000000000000000000000ff",
	} {
		id := Endpoint{API: api}.AnswerID(random)
		if id != want || madeHere([]byte(id)) != (api == APIResponses) {
			t.Errorf("AnswerID of %s = %s, made here: %v, want %s", api, id, madeHere([]byte(id)), want)
		}
	}
}

// TestTrailTellsApart: two conversations have one name only where a model reads them as one.
func TestTrailTellsApart(t *testing.T) {
	say := func(letter byte, texts ...string) func(*trail) {
		return func(t *trail) {
			for _, s := range texts {
				t.say(letter, []byte(s))
			}
		}
	}
	value := func(s string) func(*trail) { return func(t *trail) { t.value('p', []byte(s)) } }
	arguments := func(s string) func(*trail) { return func(t *trail) { t.arguments([]byte(s)) } }
	for _, c := range []struct {
		name string
		a, b func(*trail)
		same bool
	}{
		{"another cut of the same words", say('t', "ab", "c"), say('t', "a", "bc"), false},
		{"one text and two", say('t', "ab"), say('t', "a", "b"), false},
		{"a text and the address of an image", say('t', "a"), say('i', "a"), false},
		{"an empty text and none", say('t', ""), say('t'), false},
		{"escapes", say('t', `caf\u00e9 \"x\"\n`), say('t', `café \u0022x\u0022\u000a`), true},
		{"space between the tokens of a value", value("{ \"a\" : [ 1 ,\n2 ] }"), value(`{"a":[1,2]}`), true},
		{"space in a string of a value", value(`{"a":"b c"}`), value(`{"a":"bc"}`), false},
		{"a number and a string", value(`{"a":1}`), value(`{"a":"1"}`), false},
		{"space between the tokens of arguments", arguments(`{ \"a\" : [ 1 ,\n2 ] }`), arguments(`{\"a\":[1,2]}`), true},
		{"space in a string of arguments", arguments(`{\"a\":\"b c\"}`), arguments(`{\"a\":\"bc\"}`), false},
		{"space behind a quote in a string of arguments", arguments(`{\"a\":\"b\\\" c\"}`), arguments(`{\"a\":\"b\\\"c\"}`), false},
		{"space behind a backslash at the end of a string of arguments", arguments(`{\"a\":\"b\\\\\" , \"c\":1}`), arguments(`{\"a\":\"b\\\\\",\"c\":1}`), true},
		{"what is behind a fold", func(t *trail) { say('t', "a")(t); t.resume(t.fold()); say('t', "b")(t) }, func(t *trail) { say('t', "a")(t); t.fold(); say('t', "b")(t) }, true},
		{"a fold and none", func(t *trail) { say('t', "a")(t); t.fold(); say('t', "b")(t) }, say('t', "a", "b"), false},
	} {
		a, b := newTrail(), newTrail()
		c.a(a)
		c.b(b)
		if (a.print() == b.print()) != c.same {
			t.Errorf("%s: one conversation: %v, want %v", c.name, !c.same, c.same)
		}
	}
}
