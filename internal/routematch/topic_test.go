// Copyright 2027 Revington
// SPDX-License-Identifier: Apache-2.0

package routematch

import (
	"errors"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/ravindu-rev/ruralz/internal/errcode"
	"github.com/ravindu-rev/ruralz/pkg/config/v1alpha1"
)

// TestLevelSeparator: the levels of MQTT are separated by a slash, those of Kafka and
// NATS by a dot.
func TestLevelSeparator(t *testing.T) {
	for protocol, want := range map[v1alpha1.UpstreamProtocol]byte{
		v1alpha1.UpstreamProtocolKafka: '.', v1alpha1.UpstreamProtocolNATS: '.', v1alpha1.UpstreamProtocolMQTT: '/',
	} {
		if got := LevelSeparator(protocol); got != want {
			t.Errorf("LevelSeparator(%s) = %q, want %q", protocol, got, want)
		}
	}
}

// topicPathCases are topics and their paths, shared with the fuzz seeds. A reason is
// set for a topic that no path can have, with the byte it is about.
var topicPathCases = []struct {
	name   string
	topic  string
	sep    byte
	want   string
	reason RejectReason
	offset int
}{
	{name: "a topic of Kafka is one segment", topic: "orders.created_v1-EU", sep: DotLevels, want: "/orders.created_v1-EU"},
	{name: "the levels of MQTT are segments", topic: "devices/7/telemetry", sep: SlashLevels, want: "/devices/7/telemetry"},
	{name: "a slash in a subject of NATS", topic: "files.a/b", sep: DotLevels, want: "/files.a%2Fb"},
	{name: "a subject that looks like a path of dots", topic: "a/../b", sep: DotLevels, want: "/a%2F..%2Fb"},
	{name: "empty levels of MQTT stay", topic: "/devices//state/", sep: SlashLevels, want: "//devices//state/"},
	{name: "a percent sign", topic: "load/100%", sep: SlashLevels, want: "/load/100%25"},
	{name: "what looks like an escape", topic: "a%2Fb", sep: SlashLevels, want: "/a%252Fb"},
	{name: "a query and a fragment", topic: "a?b#c", sep: SlashLevels, want: "/a%3Fb%23c"},
	{name: "a space", topic: "hall 7/door", sep: SlashLevels, want: "/hall%207/door"},
	{name: "letters beyond ASCII", topic: "bestellung.ö", sep: DotLevels, want: "/bestellung.%C3%B6"},
	{name: "bytes that are no UTF-8", topic: "a\xff", sep: DotLevels, want: "/a%FF"},
	{name: "a control character beyond ASCII", topic: "a\u0085b", sep: DotLevels, want: "/a%C2%85b"},
	{name: "what a path holds as it is", topic: "$SYS/a!$&'()*+,;=:@~-._", sep: SlashLevels, want: "/$SYS/a!$&'()*+,;=:@~-._"},
	{name: "braces and quotes", topic: `{a}/"b"`, sep: SlashLevels, want: "/%7Ba%7D/%22b%22"},
	{name: "three dots", topic: "a/.../b", sep: SlashLevels, want: "/a/.../b"},
	{name: "a level that begins with a dot", topic: ".well-known/x", sep: SlashLevels, want: "/.well-known/x"},
	{name: "no topic at all", topic: "", sep: SlashLevels, want: "/"},

	{name: "a level of one dot", topic: "a/./b", sep: SlashLevels, reason: RejectDotSegment, offset: 2},
	{name: "a level of two dots", topic: "a/b/..", sep: SlashLevels, reason: RejectDotSegment, offset: 4},
	{name: "a first level of two dots", topic: "../b", sep: SlashLevels, reason: RejectDotSegment},
	{name: "one dot alone", topic: ".", sep: DotLevels, reason: RejectDotSegment},
	{name: "two dots alone", topic: "..", sep: DotLevels, reason: RejectDotSegment},
	{name: "a backslash", topic: `a\b`, sep: DotLevels, reason: RejectBackslash, offset: 1},
	{name: "NUL", topic: "a\x00", sep: SlashLevels, reason: RejectControlByte, offset: 1},
	{name: "a line break", topic: "a/b\r\n", sep: SlashLevels, reason: RejectControlByte, offset: 3},
	{name: "a tab", topic: "a\tb", sep: SlashLevels, reason: RejectControlByte, offset: 1},
	{name: "DEL", topic: "ab\x7f", sep: SlashLevels, reason: RejectControlByte, offset: 2},
}

// TestTopicPath: the path of a topic has its levels as segments for MQTT and is one
// segment for the others, each byte that a path cannot hold percent-encoded, and a topic
// that no path can have is RZ-RT-017 with what is wrong in it.
func TestTopicPath(t *testing.T) {
	for _, tc := range topicPathCases {
		got, err := TopicPath(tc.topic, tc.sep)
		if tc.reason == 0 {
			if err != nil || got != tc.want {
				t.Errorf("%s: TopicPath(%q, %q) = %q, %v; want %q", tc.name, tc.topic, tc.sep, got, err, tc.want)
			}
			continue
		}
		var pe *PathError
		code, _ := errcode.CodeOf(err)
		if got != "" || code != CodeRejected || !errors.Is(err, ErrRejected) || !errors.As(err, &pe) || pe.Reason != tc.reason || pe.Offset != tc.offset {
			t.Errorf("%s: TopicPath(%q, %q) = %q, %v; want %s for %s at byte %d", tc.name, tc.topic, tc.sep, got, err, CodeRejected, tc.reason, tc.offset)
		}
	}
}

// FuzzTopicPath checks the path of any topic: it is one that NormalizePath gives back
// unchanged, it holds the topic, so that no other one has it, and a slash only where a
// level of MQTT ends; and a topic without a path has a backslash, a control character or
// a level of dots.
func FuzzTopicPath(f *testing.F) {
	for _, tc := range topicPathCases {
		f.Add(tc.topic, tc.sep == SlashLevels)
	}
	f.Fuzz(func(t *testing.T, topic string, levels bool) {
		sep, segments := byte(DotLevels), []string{topic}
		if levels {
			sep, segments = SlashLevels, strings.Split(topic, "/")
		}
		refused := strings.ContainsFunc(topic, func(r rune) bool { return r < 0x20 || r == 0x7F || r == '\\' }) ||
			slices.Contains(segments, ".") || slices.Contains(segments, "..")
		p, err := TopicPath(topic, sep)
		if refused != (err != nil) {
			t.Fatalf("TopicPath(%q, %q) = %q, %v; want a refusal: %t", topic, sep, p, err, refused)
		}
		if err != nil {
			if code, _ := errcode.CodeOf(err); code != CodeRejected {
				t.Fatalf("TopicPath(%q, %q) = %v, want %s", topic, sep, err, CodeRejected)
			}
			return
		}
		if norm, err := NormalizePath(p); err != nil || norm != p {
			t.Fatalf("the path %q of %q becomes %q (%v)", p, topic, norm, err)
		}
		if got := DecodeParam(p[1:]); got != topic {
			t.Fatalf("the path %q of %q stands for %q", p, topic, got)
		}
		if n := strings.Count(p, "/"); n != len(segments) {
			t.Fatalf("the path %q of %q has %d segments, want %d", p, topic, n, len(segments))
		}
	})
}

func level(s string) TopicLevel    { return TopicLevel{Literal: s} }
func name(s string) TopicLevel     { return TopicLevel{Param: s} }
func restName(s string) TopicLevel { return TopicLevel{Param: s, Rest: true} }

// topicCases are the cases of the form of a match.topic, shared with the fuzz seeds.
var topicCases = []struct {
	in   string
	sep  byte
	want []TopicLevel
	// shortest is the shortest topic that it takes.
	shortest string
	// msg is set for an invalid topic: a fragment of the error.
	msg string
}{
	{in: "orders", sep: DotLevels, want: []TopicLevel{level("orders")}, shortest: "orders"},
	{in: "orders.{event}", sep: DotLevels, want: []TopicLevel{level("orders"), name("event")}, shortest: "orders.x"},
	{in: "orders.{rest...}", sep: DotLevels, want: []TopicLevel{level("orders"), restName("rest")}, shortest: "orders.x"},
	{in: "{all...}", sep: DotLevels, want: []TopicLevel{restName("all")}, shortest: "x"},
	{in: "{a}.{_b9}.{C...}", sep: DotLevels, want: []TopicLevel{name("a"), name("_b9"), restName("C")}, shortest: "x.x.x"},
	{in: "devices/{device}/telemetry", sep: SlashLevels, want: []TopicLevel{level("devices"), name("device"), level("telemetry")}, shortest: "devices/x/telemetry"},
	{in: "/devices//{device}", sep: SlashLevels, want: []TopicLevel{level(""), level("devices"), level(""), name("device")}, shortest: "/devices//x"},
	{in: "devices/", sep: SlashLevels, want: []TopicLevel{level("devices"), level("")}, shortest: "devices/"},
	{in: "a.b/{c}", sep: SlashLevels, want: []TopicLevel{level("a.b"), name("c")}, shortest: "a.b/x"},
	{in: "a/b.{c}", sep: DotLevels, want: []TopicLevel{level("a%2Fb"), name("c")}, shortest: "a/b.x"},
	{in: "hall 7/100%/ö", sep: SlashLevels, want: []TopicLevel{level("hall%207"), level("100%25"), level("%C3%B6")}, shortest: "hall 7/100%/ö"},
	{in: "+/#", sep: SlashLevels, want: []TopicLevel{level("+"), level("%23")}, shortest: "+/#"},

	{in: "", sep: DotLevels, msg: "is empty"},
	{in: "{a}.{a}", sep: DotLevels, msg: `has the name "a" twice`},
	{in: "{a}.b.{a...}", sep: DotLevels, msg: `has the name "a" twice`},
	{in: "{a...}.b", sep: DotLevels, msg: "goes on behind {a...}"},
	{in: "{a...}/", sep: SlashLevels, msg: "goes on behind {a...}"},
	{in: "orders.{}", sep: DotLevels, msg: "level 2 \"{}\" is not {name}"},
	{in: "orders.{...}", sep: DotLevels, msg: "level 2 \"{...}\" is not {name}"},
	{in: "orders.{1a}", sep: DotLevels, msg: "is not {name}"},
	{in: "orders.{event-id}", sep: DotLevels, msg: "is not {name}"},
	{in: "orders.{a.b}", sep: DotLevels, msg: "level 2 \"{a.b}\" is not {name}"},
	{in: "orders.{a..}", sep: DotLevels, msg: "is not {name}"},
	{in: "orders.{a....}", sep: DotLevels, msg: "is not {name}"},
	{in: "{a/b}/c", sep: SlashLevels, msg: "level 1 \"{a/b}\" is not {name}"},
	{in: "orders.{event}-eu", sep: DotLevels, msg: "level 2 \"{event}-eu\" has a brace outside"},
	{in: "orders.eu-{event}", sep: DotLevels, msg: "has a brace outside"},
	{in: "orders.{event", sep: DotLevels, msg: "level 2 \"{event\" has a brace outside"},
	{in: "orders.event}", sep: DotLevels, msg: "has a brace outside"},
	{in: "{a}{b}", sep: DotLevels, msg: "has a brace outside"},
	{in: "{a}/{b}", sep: DotLevels, msg: "has a brace outside"},
	{in: "a/../{b}", sep: SlashLevels, msg: "level 2 \"..\" has what the path of no message can have (dot segment)"},
	{in: `a\b`, sep: SlashLevels, msg: "can have (backslash)"},
	{in: "a\nb", sep: DotLevels, msg: "can have (control byte)"},
}

// TestParseTopic covers the form of match.topic (RZ-CFG-005): levels by the separator of
// the protocol, names that are whole levels and there once, {name...} at the end alone,
// literals in the form that the path of a message has, and the shortest topic of each.
func TestParseTopic(t *testing.T) {
	for _, tc := range topicCases {
		got, err := ParseTopic(tc.in, tc.sep)
		if tc.msg != "" {
			if code, _ := errcode.CodeOf(err); code != CodeInvalid || !strings.Contains(err.Error(), tc.msg) {
				t.Errorf("ParseTopic(%q, %q) = %v; want %s with %q", tc.in, tc.sep, err, CodeInvalid, tc.msg)
			}
			continue
		}
		if want := (Topic{Levels: tc.want, Separator: tc.sep}); err != nil || !reflect.DeepEqual(got, want) {
			t.Errorf("ParseTopic(%q, %q) = %+v, %v; want %+v", tc.in, tc.sep, got, err, want)
			continue
		}
		if s := got.Shortest(); s != tc.shortest {
			t.Errorf("the shortest topic of %q is %q, want %q", tc.in, s, tc.shortest)
		}
	}
}

// FuzzParseTopic checks the form of match.topic: an error carries RZ-CFG-005; a valid
// one takes its shortest topic, whose levels are those of the pattern in the form that a
// path has; and its key is that of the same topic with other names.
func FuzzParseTopic(f *testing.F) {
	for _, tc := range topicCases {
		f.Add(tc.in, tc.sep == SlashLevels)
	}
	f.Fuzz(func(t *testing.T, s string, levels bool) {
		sep := byte(DotLevels)
		if levels {
			sep = SlashLevels
		}
		tp, err := ParseTopic(s, sep)
		if err != nil {
			if code, _ := errcode.CodeOf(err); code != CodeInvalid {
				t.Fatalf("ParseTopic(%q, %q) error %v has code %q", s, sep, err, code)
			}
			return
		}
		shortest := tp.Shortest()
		path, err := TopicPath(shortest, sep)
		if err != nil && shortest != "." && shortest != ".." {
			t.Fatalf("no message can have the shortest topic %q of %q: %v", shortest, s, err)
		}
		if err == nil {
			for i, text := range strings.Split(path[1:], string(rune(sep))) {
				if l := tp.Levels[i]; l.Param == "" && l.Literal != text || l.Param != "" && text != "x" {
					t.Fatalf("level %d of %q is %+v, and %q in %q", i, s, l, text, path)
				}
			}
		}
		var renamed strings.Builder
		for i, l := range tp.Levels {
			if i > 0 {
				renamed.WriteByte(sep)
			}
			switch {
			case l.Rest:
				renamed.WriteString("{_" + l.Param + "...}")
			case l.Param != "":
				renamed.WriteString("{_" + l.Param + "}")
			default:
				renamed.WriteString(DecodeParam(l.Literal))
			}
		}
		if other := renamed.String(); keyTopic(other) != keyTopic(s) {
			t.Fatalf("the keys of %q and %q differ: %q and %q", s, other, keyTopic(s), keyTopic(other))
		}
	})
}

// TestTopicKey: the names in the braces of a topic take no part in the identity of a
// Route, and everything else does.
func TestTopicKey(t *testing.T) {
	key := func(topic string) Key { return MatchKey(&Criteria{Topic: topic}) }
	for _, same := range [][2]string{
		{"orders.{event}", "orders.{kind}"},
		{"{a}/{b}/{c...}", "{x}/{y}/{z...}"},
		{"{a...}", "{b...}"},
	} {
		if key(same[0]) != key(same[1]) {
			t.Errorf("the keys of %q and %q differ", same[0], same[1])
		}
	}
	for _, other := range [][2]string{
		{"orders.{event}", "orders.{event...}"},
		{"orders.{event}", "orders.event"},
		{"orders.{event}", "order.{event}"},
		{"orders", "orders."},
		{"orders", "Orders"},
		// What is no name stays as it is; validation refuses it.
		{"orders.{a-b}", "orders.{a-c}"},
		{"orders.{a", "orders.{b"},
	} {
		if key(other[0]) == key(other[1]) {
			t.Errorf("%q and %q have one key", other[0], other[1])
		}
	}
}

// TestBesideTopic: only headers and when stand beside match.topic, and every other
// criterion is named by its field.
func TestBesideTopic(t *testing.T) {
	c := &Criteria{Topic: "orders", Headers: []HeaderCriteria{{Name: "x", Exact: "1"}}, When: "true"}
	if got := BesideTopic(c); len(got) != 0 {
		t.Errorf("beside headers and when: %v, want none", got)
	}
	c.Hosts, c.Path, c.Methods = []string{"a.example"}, &PathCriteria{Exact: "/"}, []string{"GET"}
	c.GRPC, c.GraphQL = &GRPCCriteria{Service: "a.B"}, &GraphQLCriteria{}
	if got, want := BesideTopic(c), []string{"hosts", "path", "methods", "grpc", "graphql"}; !slices.Equal(got, want) {
		t.Errorf("BesideTopic = %v, want %v", got, want)
	}
}

// TestCompareTopics: level by level from the left a literal comes before a name, and a
// name before one that takes the rest; then the more constrained Route, then the name.
func TestCompareTopics(t *testing.T) {
	rank := func(topic string, constraints int, route string) TopicRank {
		c := &Criteria{Topic: topic}
		if constraints > 0 {
			c.Headers = []HeaderCriteria{{Name: "x", Exact: "1"}}
		}
		if constraints > 1 {
			c.When = "true"
		}
		r, err := TopicRankOf(c, DotLevels, route)
		if err != nil || r.Constraints != constraints || r.Name != route {
			t.Fatalf("TopicRankOf(%q) = %+v, %v", topic, r, err)
		}
		return r
	}
	want := []TopicRank{
		rank("orders.created.{id}", 0, "z"),
		rank("orders.created.{id...}", 2, "a"),
		rank("orders.created", 2, "a"),
		rank("orders.{event}.{id}", 0, "z"),
		rank("orders.{event}", 2, "z"),
		rank("orders.{event}", 1, "a"),
		rank("orders.{event}", 0, "a"),
		rank("orders.{event}", 0, "b"),
		rank("orders.{event...}", 2, "a"),
		rank("{all}.created", 0, "z"),
		rank("{all...}", 2, "a"),
	}
	got := slices.Clone(want)
	slices.Reverse(got)
	slices.SortFunc(got, func(a, b TopicRank) int { return CompareTopics(&a, &b) })
	if !reflect.DeepEqual(got, want) {
		t.Errorf("order = %+v\nwant %+v", got, want)
	}
	if CompareTopics(&want[0], &want[0]) != 0 {
		t.Error("a rank does not equal itself")
	}
	if _, err := TopicRankOf(&Criteria{Topic: "a.{"}, DotLevels, "a"); errCode(err) != CodeInvalid {
		t.Errorf("TopicRankOf of an invalid topic = %v, want %s", err, CodeInvalid)
	}
}

// errCode returns the RZ code of err, "" for none.
func errCode(err error) string {
	code, _ := errcode.CodeOf(err)
	return code
}
