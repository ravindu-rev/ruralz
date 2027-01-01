// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package testrun

import (
	"slices"
	"strings"

	"github.com/ravindu-rev/ruralz/internal/milestone"
)

// protocol is cases[].protocol: what a case speaks with the target
// (docs/reference/01-cli-and-api-surface.md "Protocol cases").
type protocol string

// The protocols of a case. A case of mqtt is a device that publishes a message to a
// listener, and one of message is a message that an event source reads.
const (
	protocolHTTP      protocol = "http"
	protocolSSE       protocol = "sse"
	protocolGRPC      protocol = "grpc"
	protocolWebSocket protocol = "websocket"
	protocolMQTT      protocol = "mqtt"
	protocolMessage   protocol = "message"
)

// protocols returns every protocol in the order in which messages name them.
func protocols() []protocol {
	return []protocol{protocolHTTP, protocolSSE, protocolGRPC, protocolWebSocket, protocolMQTT, protocolMessage}
}

// protocolItems returns every protocol with the item that delivers it.
func protocolItems() map[protocol]milestone.Item {
	return map[protocol]milestone.Item{
		protocolHTTP:      {Milestone: 3, Track: milestone.AI},
		protocolSSE:       {Milestone: 3, Track: milestone.AI},
		protocolGRPC:      {Milestone: 3, Track: milestone.GRPCGraphQL},
		protocolWebSocket: {Milestone: 3, Track: milestone.WebSocketSSE},
		protocolMQTT:      {Milestone: 4, Track: milestone.EventIngress},
		protocolMessage:   {Milestone: 4, Track: milestone.EventIngress},
	}
}

// web reports a protocol whose cases are requests to an http or https target.
func (p protocol) web() bool { return p != protocolMQTT && p != protocolMessage }

// servedNames returns the names of those of ps that a build serves.
func servedNames(ps []protocol, serves func(milestone.Item) bool) []string {
	var names []string
	for _, p := range ps {
		if serves(protocolItems()[p]) {
			names = append(names, string(p))
		}
	}
	return names
}

// memberItems returns the members with which a case speaks another
// protocol, runs several times or uses TLS, each with the item that delivers
// it. Every build serves the other members.
func memberItems() map[string]milestone.Item {
	ai := milestone.Item{Milestone: 3, Track: milestone.AI}
	return map[string]milestone.Item{"protocol": ai, "repeat": ai, "steps": ai, "tls": ai}
}

// servesTLS reports whether a build that serves what serves says sends cases
// over TLS.
func servesTLS(serves func(milestone.Item) bool) bool { return serves(memberItems()["tls"]) }

// servesMessages reports whether such a build sends cases that are messages.
func servesMessages(serves func(milestone.Item) bool) bool {
	return serves(protocolItems()[protocolMQTT])
}

// member is a member of a case, of its request or of its expect that some
// protocols alone take.
type member struct {
	name      string
	protocols []protocol
}

// caseMembers, requestMembers and expectMembers return those members, in the
// order in which messages name them.
func caseMembers() []member {
	return []member{
		{"steps", []protocol{protocolWebSocket}},
		{"tls", []protocol{protocolHTTP, protocolSSE, protocolGRPC, protocolWebSocket, protocolMQTT}},
	}
}

func requestMembers() []member {
	http := []protocol{protocolHTTP, protocolSSE}
	web := []protocol{protocolHTTP, protocolSSE, protocolGRPC, protocolWebSocket}
	valued := []protocol{protocolHTTP, protocolSSE, protocolMQTT, protocolMessage}
	messages := []protocol{protocolMQTT, protocolMessage}
	mqtt, message := []protocol{protocolMQTT}, []protocol{protocolMessage}
	return []member{
		{"method", http},
		{"path", web},
		{"body", valued},
		{"json", valued},
		{"messages", []protocol{protocolGRPC}},
		{"descriptors", []protocol{protocolGRPC}},
		{"subprotocols", []protocol{protocolWebSocket}},
		{"topic", messages},
		{"qos", mqtt},
		{"clientId", mqtt},
		{"username", mqtt},
		{"password", mqtt},
		{"version", mqtt},
		{"source", message},
		{"key", message},
		{"id", message},
		{"time", message},
		{"null", message},
	}
}

func expectMembers() []member {
	web := []protocol{protocolHTTP, protocolSSE, protocolGRPC, protocolWebSocket}
	mqtt, message := []protocol{protocolMQTT}, []protocol{protocolMessage}
	return []member{
		{"result", message},
		{"status", append(web, protocolMessage)},
		{"code", message},
		{"attempts", message},
		{"deadLetter", message},
		{"headers", web},
		{"json", []protocol{protocolHTTP}},
		{"bodyContains", []protocol{protocolHTTP}},
		{"grpcStatus", []protocol{protocolGRPC}},
		{"messages", []protocol{protocolGRPC}},
		{"trailers", []protocol{protocolGRPC}},
		{"events", []protocol{protocolSSE}},
		{"closeCode", []protocol{protocolWebSocket}},
		{"connectCode", mqtt},
		{"reasonCode", mqtt},
		{"disconnectCode", mqtt},
		{"reasonString", mqtt},
		{"closed", mqtt},
	}
}

// expectNames returns the members that the expect of a case of p takes.
func expectNames(p protocol) []string {
	var names []string
	for _, m := range expectMembers() {
		if slices.Contains(m.protocols, p) {
			names = append(names, m.name)
		}
	}
	return names
}

// misplaced says why a case of p does not take the member name, one of
// members: other protocols take it, of which it names those that the build
// serves, or all of them with their tag where it serves none yet. It returns ""
// for a member that p takes and for a name no protocol knows.
func misplaced(members []member, name string, p protocol, serves func(milestone.Item) bool) string {
	i := slices.IndexFunc(members, func(m member) bool { return m.name == name })
	if i < 0 || slices.Contains(members[i].protocols, p) {
		return ""
	}
	takers := members[i].protocols
	names, rest := servedNames(takers, serves), ", not "+string(p)
	if len(names) == 0 {
		names = servedNames(takers, func(milestone.Item) bool { return true })
		rest = ", which is "
		if len(names) > 1 {
			rest = ", which are "
		}
		rest += protocolItems()[takers[0]].Tag()
	}
	noun := "protocol "
	if len(names) > 1 {
		noun = "protocols "
	}
	return name + " is for " + noun + joinWords(names, "and") + rest
}

// joinWords joins words as a sentence lists them, with last before the last
// one.
func joinWords(words []string, last string) string {
	if len(words) < 2 {
		return strings.Join(words, "")
	}
	n := len(words) - 1
	return strings.Join(words[:n], ", ") + " " + last + " " + words[n]
}
