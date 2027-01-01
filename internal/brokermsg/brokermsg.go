// Copyright 2027 Revington
// SPDX-License-Identifier: Apache-2.0

// Package brokermsg holds the rules for what a message to a Kafka, NATS or
// MQTT broker can hold: the topic or subject it goes to, the names of its
// headers and the text in it (docs/architecture/07-multi-protocol.md
// "Publishing from HTTP" and "Message options"), for the SASL extensions of a
// sign-in ("Signing in to brokers" there), and for what an event source can read
// of such a broker ("Topic ingress"). Validation checks the messaging fields of
// an Upstream and the event sources of a Gateway by them, and a Node what the
// expressions of an Upstream give for a request and what a dead letter keeps of
// a message of another broker.
//
// One connection carries the messages of many requests, and a broker closes it
// at a message that it cannot read. So the rules are at least as strict as the
// strictest broker.
//
// The package is a leaf without state. Its errors state the rule that a text
// breaks and never quote the text, which a client may have chosen.
package brokermsg

import (
	"errors"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/ravindu-rev/ruralz/internal/httpfield"
	"github.com/ravindu-rev/ruralz/pkg/config/v1alpha1"
)

// Lengths in bytes.
const (
	// MaxKafkaTopic is Kafka's own bound of a topic.
	MaxKafkaTopic = 249
	// MaxNATSSubject keeps the line that begins a message well under the 4 KiB
	// at which a NATS server closes the connection.
	MaxNATSSubject = 2048
	// MaxMQTTText is what the two length bytes before a text of MQTT can say.
	MaxMQTTText = 65535
	// MaxHeaderName bounds the name of a header.
	MaxHeaderName = 256
)

// Errors of a text.
var (
	errProtocol  = errors.New("the protocol is none of a message broker")
	errEmpty     = errors.New("it is empty")
	errDollar    = errors.New("it begins with $, as the names do by which clients control a broker")
	errKafkaLong = errors.New("a topic of Kafka has at most 249 characters")
	errKafkaDots = errors.New("a topic of Kafka is not . or .. alone")
	errKafkaChar = errors.New("a topic of Kafka holds only ASCII letters, digits, ., _ and -")
	errNATSLong  = errors.New("a subject of NATS has at most 2048 bytes")
	errNATSToken = errors.New("a subject of NATS has no empty token: it neither begins nor ends with a dot, and no two dots follow each other")
	errNATSChar  = errors.New("a subject of NATS is UTF-8 without white space and control characters")
	errNATSWild  = errors.New("a message goes to one subject of NATS, so * and > are not in it")
	errNATSName  = errors.New("the name of a header of NATS holds visible ASCII characters without a colon")
	errNATSValue = errors.New("the value of a header of NATS has no line break")
	errMQTTWild  = errors.New("a message goes to one topic of MQTT, so + and # are not in it")
	errMQTTLong  = errors.New("a text of MQTT has at most 65535 bytes")
	errMQTTChar  = errors.New("a text of MQTT is UTF-8 without control characters and noncharacters")
	errLines     = errors.New("it holds CR, LF or U+0000")
	errToken     = errors.New("the name of a header is a token of RFC 9110: ASCII letters, digits and !#$%&'*+-.^_`|~")
	errNameLong  = errors.New("the name of a header has at most 256 bytes")
	errReserved  = errors.New("the Node writes this header itself")
)

// IsBroker reports whether an Upstream of protocol is a message broker.
func IsBroker(protocol v1alpha1.UpstreamProtocol) bool {
	switch protocol {
	case v1alpha1.UpstreamProtocolKafka, v1alpha1.UpstreamProtocolNATS, v1alpha1.UpstreamProtocolMQTT:
		return true
	default:
		return false
	}
}

// CheckTopic returns the rule that name breaks as the topic or subject that
// messages of protocol go to, or nil.
func CheckTopic(protocol v1alpha1.UpstreamProtocol, name string) error {
	if name == "" {
		return errEmpty
	}
	switch protocol {
	case v1alpha1.UpstreamProtocolKafka:
		return checkKafka(name)
	case v1alpha1.UpstreamProtocolNATS:
		return checkNATS(name)
	case v1alpha1.UpstreamProtocolMQTT:
		if strings.ContainsAny(name, "+#") {
			return errMQTTWild
		}
		return checkMQTT(name)
	default:
		return errProtocol
	}
}

// CheckComputedTopic is CheckTopic for a name that a Node computed for a
// request. It also refuses one that begins with $: a client may have a part in
// the name, and $JS, $SYS and $share are how clients control a broker.
func CheckComputedTopic(protocol v1alpha1.UpstreamProtocol, name string) error {
	if strings.HasPrefix(name, "$") {
		return errDollar
	}
	return CheckTopic(protocol, name)
}

// CheckHeaderName returns the rule that name breaks as the name of a header
// that messaging.headers sets, or nil. In any letter case the headers that the
// Node writes itself are not among them.
func CheckHeaderName(name string) error {
	switch {
	case len(name) > MaxHeaderName:
		return errNameLong
	case !httpfield.IsToken(name):
		return errToken
	}
	switch strings.ToLower(name) {
	case "traceparent", "tracestate", "ruralz-message-id", "nats-msg-id", "nats-expected-stream":
		return errReserved
	}
	return nil
}

// CheckText returns the rule that text breaks as the value of a header or the
// ID of a message of protocol, or nil.
func CheckText(protocol v1alpha1.UpstreamProtocol, text string) error {
	if strings.ContainsAny(text, "\r\n\x00") {
		return errLines
	}
	if protocol == v1alpha1.UpstreamProtocolMQTT {
		return checkMQTT(text)
	}
	return nil
}

// CheckHeader returns the rule that the header name with value breaks in a message of
// protocol that somebody else publishes, or nil. Kafka takes any bytes, and NATS a name of
// visible ASCII characters without a colon and a value without a line break. For MQTT both
// are texts.
func CheckHeader(protocol v1alpha1.UpstreamProtocol, name, value string) error {
	switch protocol {
	case v1alpha1.UpstreamProtocolKafka:
		return nil
	case v1alpha1.UpstreamProtocolNATS:
		if name == "" || strings.ContainsFunc(name, func(r rune) bool { return r <= ' ' || r > '~' || r == ':' }) {
			return errNATSName
		}
		if strings.ContainsAny(value, "\r\n") {
			return errNATSValue
		}
		return nil
	case v1alpha1.UpstreamProtocolMQTT:
		if err := checkMQTT(name); err != nil {
			return err
		}
		return checkMQTT(value)
	default:
		return errProtocol
	}
}

// Carries reports whether a message of protocol can have the header name with value, as
// it came in a message of some broker: one that CheckHeader allows. What begins with
// Nats- is an order to a NATS server, such as to empty the stream, which whoever sent the
// other message does not give.
func Carries(protocol v1alpha1.UpstreamProtocol, name, value string) bool {
	const orders = "nats-"
	if protocol == v1alpha1.UpstreamProtocolNATS && len(name) >= len(orders) && strings.EqualFold(name[:len(orders)], orders) {
		return false
	}
	return CheckHeader(protocol, name, value) == nil
}

// IDHeader returns the name of the header in which a message of protocol has the ID that
// its publisher gave it.
func IDHeader(protocol v1alpha1.UpstreamProtocol) string {
	if protocol == v1alpha1.UpstreamProtocolNATS {
		return "Nats-Msg-Id"
	}
	return "ruralz-message-id"
}

func checkKafka(name string) error {
	switch {
	case len(name) > MaxKafkaTopic:
		return errKafkaLong
	case name == "." || name == "..":
		return errKafkaDots
	}
	for i := range len(name) {
		switch c := name[i]; {
		case 'a' <= c && c <= 'z', 'A' <= c && c <= 'Z', '0' <= c && c <= '9', c == '.', c == '_', c == '-':
		default:
			return errKafkaChar
		}
	}
	return nil
}

func checkNATS(name string) error {
	if len(name) > MaxNATSSubject {
		return errNATSLong
	}
	if !utf8.ValidString(name) || strings.ContainsFunc(name, func(r rune) bool { return unicode.IsSpace(r) || unicode.IsControl(r) }) {
		return errNATSChar
	}
	for token := range strings.SplitSeq(name, ".") {
		switch {
		case token == "":
			return errNATSToken
		case strings.ContainsAny(token, "*>"):
			return errNATSWild
		}
	}
	return nil
}

// checkMQTT holds a text to the code points that a receiver has to take (MQTT
// 5.0 section 1.5.4): a broker may end the connection at any other one.
func checkMQTT(text string) error {
	switch {
	case len(text) > MaxMQTTText:
		return errMQTTLong
	case !utf8.ValidString(text) || strings.ContainsFunc(text, func(r rune) bool { return unicode.IsControl(r) || isNoncharacter(r) }):
		return errMQTTChar
	}
	return nil
}

// isNoncharacter reports whether r is one of the 66 code points that Unicode
// never assigns: U+FDD0 to U+FDEF and the last two of every plane.
func isNoncharacter(r rune) bool {
	return 0xFDD0 <= r && r <= 0xFDEF || r&0xFFFE == 0xFFFE
}
