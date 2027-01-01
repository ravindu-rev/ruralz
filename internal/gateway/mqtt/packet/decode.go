// Copyright 2027 Revington
// SPDX-License-Identifier: Apache-2.0

package packet

import (
	"math"
	"strings"
	"unicode/utf8"
)

const (
	// maxVarint is the largest Variable Byte Integer.
	maxVarint = 1<<28 - 1
	// maxText is the most bytes of a string or of binary data.
	maxText = math.MaxUint16
)

// Error is a packet that its side may not send. Code is MalformedPacket for one that
// cannot be parsed, ProtocolError for one that says what the protocol does not allow
// there, and otherwise the more specific reason that the standard has for it.
type Error struct {
	Code ReasonCode
	// Type is the type of the packet, 0 for one that has none.
	Type Type
	// Problem says what is wrong with it, without anything of the packet itself.
	Problem string
}

// Error implements error.
func (e *Error) Error() string {
	return "mqtt: " + e.Type.String() + ": " + e.Problem + " (" + e.Code.String() + ")"
}

// varint is a Variable Byte Integer whose bytes add takes one by one.
type varint struct {
	v int
	// n counts the bytes so far. done is set by the last one.
	n    int
	done bool
}

// add takes the next byte. It returns what is wrong with the integer, "" for
// nothing: it has four bytes at most, and no more than its value takes
// (MQTT-1.5.5-1).
func (i *varint) add(b byte) string {
	i.v |= int(b&0x7f) << (7 * i.n)
	i.n++
	switch {
	case b&0x80 == 0:
		i.done = true
		if b == 0 && i.n > 1 {
			return "is not in its shortest form"
		}
	case i.n == 4:
		return "has more than four bytes"
	}
	return ""
}

// appendVarint appends n, from 0 to maxVarint, as a Variable Byte Integer.
func appendVarint(b []byte, n int) []byte {
	for ; n > 0x7f; n >>= 7 {
		b = append(b, byte(n&0x7f)|0x80)
	}
	return append(b, byte(n&0x7f))
}

// decoder takes the fields of a packet of type t off s, one after the other. The first
// one that is not as the standards say is told by err, and all after it are empty.
type decoder struct {
	t   Type
	s   string
	err *Error
}

// fail records what is wrong with the packet, unless something was before.
func (d *decoder) fail(c ReasonCode, problem string) {
	if d.err == nil {
		d.err = &Error{Code: c, Type: d.t, Problem: problem}
	}
	d.s = ""
}

// malformed records that the packet cannot be parsed.
func (d *decoder) malformed(problem string) { d.fail(MalformedPacket, problem) }

// protocol records that the packet says what the protocol does not allow.
func (d *decoder) protocol(problem string) { d.fail(ProtocolError, problem) }

// take returns the next n bytes, which are the field what.
func (d *decoder) take(n int, what string) string {
	if d.err != nil {
		return ""
	}
	if n > len(d.s) {
		d.malformed("ends within " + what)
		return ""
	}
	f := d.s[:n]
	d.s = d.s[n:]
	return f
}

// byte returns the next byte.
func (d *decoder) byte(what string) byte {
	if f := d.take(1, what); f != "" {
		return f[0]
	}
	return 0
}

// uint16 returns the next Two Byte Integer.
func (d *decoder) uint16(what string) uint16 {
	if f := d.take(2, what); f != "" {
		return uint16(f[0])<<8 | uint16(f[1])
	}
	return 0
}

// uint32 returns the next Four Byte Integer.
func (d *decoder) uint32(what string) uint32 {
	if f := d.take(4, what); f != "" {
		return uint32(f[0])<<24 | uint32(f[1])<<16 | uint32(f[2])<<8 | uint32(f[3])
	}
	return 0
}

// varint returns the next Variable Byte Integer.
func (d *decoder) varint(what string) int {
	var i varint
	for !i.done && d.err == nil {
		b := d.byte(what)
		if d.err != nil {
			break
		}
		if problem := i.add(b); problem != "" {
			d.malformed(what + " " + problem)
		}
	}
	if d.err != nil {
		return 0
	}
	return i.v
}

// binary returns the next Binary Data: any bytes behind their number.
func (d *decoder) binary(what string) string { return d.take(int(d.uint16(what)), what) }

// text returns the next UTF-8 Encoded String.
func (d *decoder) text(what string) string {
	s := d.binary(what)
	if problem := textProblem(s); problem != "" {
		d.malformed(what + " " + problem)
		return ""
	}
	return s
}

// name checks s, the field what, as the name of a topic, and returns it. It has a character
// at least unless blank says that it may be empty.
func (d *decoder) name(s, what string, blank bool) string {
	if d.err != nil {
		return ""
	}
	if problem := textProblem(s); problem != "" {
		d.malformed(what + " " + problem)
		return ""
	}
	if problem := topicProblem(s); problem != "" && (s != "" || !blank) {
		d.protocol(what + " " + problem)
		return ""
	}
	return s
}

// id returns the next Packet Identifier, which is not 0 (MQTT-2.2.1-3, in 3.1.1
// MQTT-2.3.1-1).
func (d *decoder) id() uint16 {
	id := d.uint16("the packet identifier")
	if d.err == nil && id == 0 {
		d.protocol("the packet identifier is 0")
	}
	return id
}

// end checks that the packet has nothing behind its last field, and returns what was
// wrong with it as an error, nil for nothing.
func (d *decoder) end() error {
	if d.err == nil && d.s != "" {
		d.malformed("has bytes behind its last field")
	}
	if d.err != nil {
		return d.err
	}
	return nil
}

// textProblem says why s may not be a UTF-8 Encoded String, "" when it may: it is well
// formed, which the halves of a surrogate pair are not (MQTT-1.5.4-1), and has no U+0000
// (MQTT-1.5.4-2). In 3.1.1 these are MQTT-1.5.3-1 and MQTT-1.5.3-2. The other characters
// that a string should not have, control characters among them, are let through, and a
// byte order mark is a character like any other (MQTT-1.5.4-3).
func textProblem(s string) string {
	switch {
	case !utf8.ValidString(s):
		return "is not UTF-8"
	case strings.IndexByte(s, 0) >= 0:
		return "has a null character"
	default:
		return ""
	}
}

// topicProblem says why s, a UTF-8 Encoded String, may not be the name of a topic, ""
// when it may: it has at least one character (MQTT-4.7.3-1) and no wildcard
// (MQTT-3.3.2-2, MQTT-4.7.0-1).
func topicProblem(s string) string {
	switch {
	case s == "":
		return "is empty"
	case strings.ContainsAny(s, "+#"):
		return "has a wildcard"
	default:
		return ""
	}
}

// sharePrefix begins the Topic Filter of a Shared Subscription.
const sharePrefix = "$share/"

// Shared reports whether filter is the Topic Filter of a Shared Subscription in
// MQTT 5.0 (section 4.8.2).
func Shared(filter string) bool { return strings.HasPrefix(filter, sharePrefix) }

// Wildcard reports whether a Topic Filter has a wildcard.
func Wildcard(filter string) bool { return strings.ContainsAny(filter, "+#") }

// filterProblem says why s, a UTF-8 Encoded String, may not be a Topic Filter of version
// v, "" when it may: it has at least one character (MQTT-4.7.3-1), "#" stands alone in the
// last level (MQTT-4.7.1-1) and "+" alone in any (MQTT-4.7.1-2). That of a Shared
// Subscription has a name without wildcards behind "$share/", and then a filter
// (MQTT-4.8.2-1, MQTT-4.8.2-2).
func filterProblem(s string, v Version) string {
	if v == V5 && Shared(s) {
		name, rest, _ := strings.Cut(s[len(sharePrefix):], "/")
		if name == "" || rest == "" || Wildcard(name) {
			return "is no filter of a shared subscription"
		}
		s = rest
	}
	if s == "" {
		return "is empty"
	}
	for more := true; more; {
		var level string
		level, s, more = strings.Cut(s, "/")
		if len(level) > 1 && Wildcard(level) || level == "#" && more {
			return "has a wildcard in the wrong place"
		}
	}
	return ""
}
