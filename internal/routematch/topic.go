// Copyright 2027 Revington
// SPDX-License-Identifier: Apache-2.0

package routematch

import (
	"cmp"
	"strings"

	"github.com/ravindu-rev/ruralz/internal/errcode"
	"github.com/ravindu-rev/ruralz/pkg/config/v1alpha1"
)

// Separators between the levels of a topic.
const (
	// DotLevels separates the levels of a topic of Kafka and the tokens of a
	// subject of NATS.
	DotLevels = '.'
	// SlashLevels separates the levels of a topic of MQTT.
	SlashLevels = '/'
)

// LevelSeparator returns the separator between the levels of a topic of protocol, one
// of the message brokers: [SlashLevels] for MQTT, that of an mqtt or mqtts listener
// too, and [DotLevels] for Kafka and NATS.
func LevelSeparator(protocol v1alpha1.UpstreamProtocol) byte {
	if protocol == v1alpha1.UpstreamProtocolMQTT {
		return SlashLevels
	}
	return DotLevels
}

// TopicPath returns the path that a message of topic has as a request
// (docs/architecture/07-multi-protocol.md "A message as a request"): "/" and the topic,
// with every byte percent-encoded that a path cannot hold as it is, "%" among them. The
// levels of a topic of MQTT are segments of the path, and a topic of Kafka or a subject
// of NATS is one segment, so a "/" in it is encoded too.
//
// The result is a path that [NormalizePath] gives back as it is, and no two topics have
// one path, so a message never comes to the Route of another topic. A topic that no path
// can have, with a level "." or "..", a backslash or a control character, is an error
// that matches [ErrRejected] and carries [CodeRejected] (RZ-RT-017).
func TopicPath(topic string, sep byte) (string, error) {
	grow, seg := 0, 0
	for i := range len(topic) {
		switch c := topic[i]; {
		case c == SlashLevels && sep == SlashLevels:
			if isDotSegment(topic[seg:i]) {
				return "", reject(RejectDotSegment, seg)
			}
			seg = i + 1
		case c == '\\':
			return "", reject(RejectBackslash, i)
		case c < 0x20 || c == 0x7F:
			return "", reject(RejectControlByte, i)
		case c == '/' || !isPathRaw(c):
			grow += 2
		}
	}
	if isDotSegment(topic[seg:]) {
		return "", reject(RejectDotSegment, seg)
	}
	if grow == 0 {
		return "/" + topic, nil
	}
	b := make([]byte, 0, 1+len(topic)+grow)
	b = append(b, '/')
	for i := range len(topic) {
		if c := topic[i]; isPathRaw(c) && (c != '/' || sep == SlashLevels) {
			b = append(b, c)
		} else {
			b = append(b, '%', upperHex[c>>4], upperHex[c&0x0F])
		}
	}
	return string(b), nil
}

// TopicLevel is one level of a match.topic: a literal or a name, never both.
type TopicLevel struct {
	// Literal is the text of the level as the path of a message has it
	// ([TopicPath]); empty for a name, and for an empty level of MQTT.
	Literal string
	// Param is the name of a "{name}" or "{name...}" level; empty for a literal.
	Param string
	// Rest is set for "{name...}", which takes this level and all that follow.
	Rest bool
}

// Topic is a parsed match.topic such as "orders.{event}".
type Topic struct {
	// Levels are its levels, left to right; at least one.
	Levels []TopicLevel
	// Separator is the byte between them.
	Separator byte
}

// ParseTopic parses a match.topic whose levels sep separates
// (docs/architecture/07-multi-protocol.md "Routes of an event source"). "{name}" is a
// level that stands for any one that is not empty, and "{name...}", at the end, for one
// or more; a name matches [A-Za-z_][A-Za-z0-9_]* and is there once. Every other level
// is compared byte by byte, so it has no brace, which could only be a name that is
// written wrong, and nothing that no path can have ([TopicPath]). Every error carries
// [CodeInvalid] (RZ-CFG-005).
func ParseTopic(s string, sep byte) (Topic, error) {
	if s == "" {
		return Topic{}, errcode.Errorf(CodeInvalid, "the topic is empty")
	}
	t := Topic{Separator: sep}
	for i := 0; i <= len(s); {
		text, next := nextLevel(s, i, sep)
		level, err := parseLevel(s, len(t.Levels)+1, text, sep)
		if err != nil {
			return Topic{}, err
		}
		if level.Param != "" {
			for _, prev := range t.Levels {
				if prev.Param == level.Param {
					return Topic{}, errcode.Errorf(CodeInvalid, "topic %q has the name %q twice", s, level.Param)
				}
			}
		}
		if level.Rest && next <= len(s) {
			return Topic{}, errcode.Errorf(CodeInvalid, "topic %q goes on behind %s, which takes every level that is left", s, text)
		}
		t.Levels = append(t.Levels, level)
		i = next
	}
	return t, nil
}

// nextLevel returns the level of s that begins at byte i, and the index where the
// next one begins, len(s)+1 behind the last. The dots of a "{name...}" separate
// nothing.
func nextLevel(s string, i int, sep byte) (level string, next int) {
	from := i
	if strings.HasPrefix(s[i:], "{") {
		if end := strings.IndexByte(s[i:], '}'); end > 0 {
			from += end
		}
	}
	j := strings.IndexByte(s[from:], sep)
	if j < 0 {
		return s[i:], len(s) + 1
	}
	return s[i : from+j], from + j + 1
}

// parseLevel parses level number pos (from 1) of the topic s.
func parseLevel(s string, pos int, text string, sep byte) (TopicLevel, error) {
	if name, ok := strings.CutPrefix(text, "{"); ok && strings.IndexByte(text, '}') == len(text)-1 {
		name, rest := strings.CutSuffix(name[:len(name)-1], "...")
		if !validParamName(name) {
			return TopicLevel{}, errcode.Errorf(CodeInvalid,
				"topic %q: level %d %q is not {name} or {name...} with a name matching [A-Za-z_][A-Za-z0-9_]*", s, pos, text)
		}
		return TopicLevel{Param: name, Rest: rest}, nil
	}
	if strings.ContainsAny(text, "{}") {
		return TopicLevel{}, errcode.Errorf(CodeInvalid,
			"topic %q: level %d %q has a brace outside a {name} or {name...} that is the whole level", s, pos, text)
	}
	path, err := TopicPath(text, sep)
	if err != nil {
		return TopicLevel{}, errcode.Errorf(CodeInvalid,
			"topic %q: level %d %q has what the path of no message can have (%s)", s, pos, text, rejectReason(err))
	}
	return TopicLevel{Literal: path[1:]}, nil
}

// Shortest returns the shortest topic that t takes, with one letter for each name.
// Where a protocol cannot have that one, t takes no topic of it.
func (t *Topic) Shortest() string {
	var b strings.Builder
	for i := range t.Levels {
		if i > 0 {
			b.WriteByte(t.Separator)
		}
		if l := &t.Levels[i]; l.Param != "" {
			b.WriteByte('x')
		} else {
			b.WriteString(DecodeParam(l.Literal))
		}
	}
	return b.String()
}

// BesideTopic returns the criteria of c that no message meets, by their field of
// Route.spec.match: a message has a topic, headers and no more, so beside match.topic
// only headers and when can stand.
func BesideTopic(c *Criteria) []string {
	var out []string
	for _, f := range [...]struct {
		name string
		set  bool
	}{
		{"hosts", len(c.Hosts) > 0},
		{"path", c.Path != nil},
		{"methods", len(c.Methods) > 0},
		{"grpc", c.GRPC != nil},
		{"graphql", c.GraphQL != nil},
	} {
		if f.set {
			out = append(out, f.name)
		}
	}
	return out
}

// TopicRank is the precedence position of a Route with match.topic, by which
// [CompareTopics] orders them.
type TopicRank struct {
	// Topic is the parsed match.topic.
	Topic Topic
	// Constraints counts which of headers and when are set (0 to 2).
	Constraints int
	// Name is the Route's metadata.name.
	Name string
}

// TopicRankOf returns the rank of the Route called name with criteria c, whose topic has
// its levels between sep. It fails, with [CodeInvalid], only for a topic that
// validation refuses.
func TopicRankOf(c *Criteria, sep byte, name string) (TopicRank, error) {
	t, err := ParseTopic(c.Topic, sep)
	if err != nil {
		return TopicRank{}, err
	}
	return TopicRank{Topic: t, Constraints: Constraints(c), Name: name}, nil
}

// CompareTopics returns a negative number when a takes precedence over b, a positive
// number when b does, and 0 only for equal positions
// (docs/architecture/03-data-plane.md "Precedence"): level by level from the left, a
// literal comes before "{name}" and that before "{name...}", and where one topic has
// run out the longer one comes first; then more of headers and when set comes first;
// then metadata.name in byte order.
func CompareTopics(a, b *TopicRank) int {
	for i := 0; ; i++ {
		ka, kb := a.Topic.kind(i), b.Topic.kind(i)
		if c := cmp.Compare(ka, kb); c != 0 {
			return c
		}
		if ka == levelEnd {
			break
		}
	}
	return cmp.Or(cmp.Compare(b.Constraints, a.Constraints), strings.Compare(a.Name, b.Name))
}

// Level kinds in their order of precedence.
const (
	levelLiteral = iota
	levelName
	levelRest
	levelEnd
)

// kind returns the kind of level i.
func (t *Topic) kind(i int) int {
	switch {
	case i >= len(t.Levels):
		return levelEnd
	case t.Levels[i].Rest:
		return levelRest
	case t.Levels[i].Param != "":
		return levelName
	default:
		return levelLiteral
	}
}

// keyTopic returns the key text of a topic: s without the names in its braces, which
// do not change what it takes, and whatever is no name as it is.
func keyTopic(s string) string {
	var b strings.Builder
	for {
		open := strings.IndexByte(s, '{')
		if open < 0 {
			break
		}
		end := strings.IndexByte(s[open:], '}')
		if end < 0 {
			break
		}
		end += open
		name, rest := strings.CutSuffix(s[open+1:end], "...")
		switch {
		case !validParamName(name):
			b.WriteString(s[:end+1])
		case rest:
			b.WriteString(s[:open] + "{...}")
		default:
			b.WriteString(s[:open] + "{}")
		}
		s = s[end+1:]
	}
	b.WriteString(s)
	return b.String()
}
