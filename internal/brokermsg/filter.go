// Copyright 2027 Revington
// SPDX-License-Identifier: Apache-2.0

package brokermsg

import (
	"errors"
	"strings"
	"unicode"

	"github.com/ravindu-rev/ruralz/pkg/config/v1alpha1"
)

// MaxStream bounds the name of a JetStream stream in bytes.
const MaxStream = 255

// sharePrefix begins the topic filter of a shared subscription of MQTT. The group of the
// source and a slash follow it, and then the filter that the source has.
const sharePrefix = "$share/"

// Errors of what an event source reads.
var (
	errNATSFilter = errors.New("in a subject of NATS * stands for one whole token, and > for all tokens at the end")
	errMQTTFilter = errors.New("in a topic filter of MQTT + stands for one whole level, and # for all levels at the end")
	errMQTTShared = errors.New("the source joins a shared subscription by its group, so none of its topic filters begins with $share/")
	errNATSGroup  = errors.New("the name of a durable consumer holds only ASCII letters, digits, - and _")
	errMQTTGroup  = errors.New("the name of a shared subscription has no /, + and #")
	errStreamLong = errors.New("the name of a stream has at most 255 bytes")
	errStreamChar = errors.New(`the name of a stream has no white space, no control character and none of . * > / \`)
)

// CheckFilter returns the rule that filter breaks as one of the topics that an event
// source of protocol reads as group, or nil. It is a topic of Kafka by its name; a
// subject of NATS, in which * stands for one token and > at the end for one or more; or a
// topic filter of MQTT, in which + stands for one level and # at the end for any number.
func CheckFilter(protocol v1alpha1.UpstreamProtocol, group, filter string) error {
	if filter == "" {
		return errEmpty
	}
	switch protocol {
	case v1alpha1.UpstreamProtocolKafka:
		return checkKafka(filter)
	case v1alpha1.UpstreamProtocolNATS:
		return checkTokens(filter, ".", "*", ">", checkNATS, errNATSFilter)
	case v1alpha1.UpstreamProtocolMQTT:
		if strings.HasPrefix(filter, sharePrefix) {
			return errMQTTShared
		}
		if len(sharePrefix)+len(group)+len("/")+len(filter) > MaxMQTTText {
			return errMQTTLong
		}
		return checkTokens(filter, "/", "+", "#", checkMQTT, errMQTTFilter)
	default:
		return errProtocol
	}
}

// checkTokens holds the tokens of filter, which sep parts, to the places that wildcards
// may have, one for a token and rest at the end, and what else it holds to check.
func checkTokens(filter, sep, one, rest string, check func(string) error, misplaced error) error {
	plain := make([]string, 0, strings.Count(filter, sep)+1)
	for left, more := filter, true; more; {
		var token string
		token, left, more = strings.Cut(left, sep)
		switch {
		case token == one, token == rest && !more:
			// It stands for a token that the protocol has.
			token = "x"
		case strings.Contains(token, one), strings.Contains(token, rest):
			return misplaced
		}
		plain = append(plain, token)
	}
	return check(strings.Join(plain, sep))
}

// CheckGroup returns the rule that group breaks as the group of an event source of
// protocol, or nil. It is part of a subject of NATS and of a topic filter of MQTT.
func CheckGroup(protocol v1alpha1.UpstreamProtocol, group string) error {
	if group == "" {
		return errEmpty
	}
	switch protocol {
	case v1alpha1.UpstreamProtocolNATS:
		if strings.ContainsFunc(group, func(r rune) bool {
			return (r < 'a' || r > 'z') && (r < 'A' || r > 'Z') && (r < '0' || r > '9') && r != '-' && r != '_'
		}) {
			return errNATSGroup
		}
		return nil
	case v1alpha1.UpstreamProtocolMQTT:
		if strings.ContainsAny(group, "/+#") {
			return errMQTTGroup
		}
		return checkMQTT(group)
	default:
		return nil
	}
}

// CheckStream returns the rule that name breaks as the name of a JetStream stream, or
// nil. It is a token in the subjects by which a client talks to JetStream.
func CheckStream(name string) error {
	switch {
	case name == "":
		return errEmpty
	case len(name) > MaxStream:
		return errStreamLong
	case strings.ContainsFunc(name, func(r rune) bool {
		return unicode.IsSpace(r) || unicode.IsControl(r) || strings.ContainsRune(`.*>/\`, r)
	}):
		return errStreamChar
	}
	return nil
}

// Overlap reports whether one message can be for both a and b, two filters that
// CheckFilter allows for protocol. A topic that CheckTopic allows is such a filter, and
// takes the messages to it alone.
func Overlap(protocol v1alpha1.UpstreamProtocol, a, b string) bool {
	switch protocol {
	case v1alpha1.UpstreamProtocolNATS:
		return overlap(a, b, ".", "*", ">", false)
	case v1alpha1.UpstreamProtocolMQTT:
		// A filter that begins with a wildcard takes no topic that begins with $ (MQTT
		// 5.0 section 4.7.2).
		if strings.HasPrefix(a, "$") != strings.HasPrefix(b, "$") {
			return false
		}
		return overlap(a, b, "/", "+", "#", true)
	default:
		return a == b
	}
}

// overlap compares a and b token by token: one takes any token, and rest all from its
// place on, of which there is at least one, or with parent none either.
func overlap(a, b, sep, one, rest string, parent bool) bool {
	moreA, moreB := true, true
	for moreA && moreB {
		var x, y string
		x, a, moreA = strings.Cut(a, sep)
		y, b, moreB = strings.Cut(b, sep)
		switch {
		case x == rest || y == rest:
			return true
		case x != y && x != one && y != one:
			return false
		}
	}
	switch {
	case moreA:
		return parent && a == rest
	case moreB:
		return parent && b == rest
	default:
		return true
	}
}
