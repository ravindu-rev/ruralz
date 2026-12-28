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

// The protocols of a case.
const (
	protocolHTTP      protocol = "http"
	protocolSSE       protocol = "sse"
	protocolGRPC      protocol = "grpc"
	protocolWebSocket protocol = "websocket"
)

// protocolItems returns every protocol with the item that delivers it.
func protocolItems() map[protocol]milestone.Item {
	return map[protocol]milestone.Item{
		protocolHTTP:      {Milestone: 3, Track: milestone.AI},
		protocolSSE:       {Milestone: 3, Track: milestone.AI},
		protocolGRPC:      {Milestone: 3, Track: milestone.GRPCGraphQL},
		protocolWebSocket: {Milestone: 3, Track: milestone.WebSocketSSE},
	}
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

// member is a member of a case, of its request or of its expect that some
// protocols alone take.
type member struct {
	name      string
	protocols []protocol
}

// caseMembers, requestMembers and expectMembers return those members, in the
// order in which messages name them.
func caseMembers() []member {
	return []member{{"steps", []protocol{protocolWebSocket}}}
}

func requestMembers() []member {
	http := []protocol{protocolHTTP, protocolSSE}
	return []member{
		{"method", http},
		{"body", http},
		{"json", http},
		{"messages", []protocol{protocolGRPC}},
		{"descriptors", []protocol{protocolGRPC}},
		{"subprotocols", []protocol{protocolWebSocket}},
	}
}

func expectMembers() []member {
	return []member{
		{"json", []protocol{protocolHTTP}},
		{"bodyContains", []protocol{protocolHTTP}},
		{"grpcStatus", []protocol{protocolGRPC}},
		{"messages", []protocol{protocolGRPC}},
		{"trailers", []protocol{protocolGRPC}},
		{"events", []protocol{protocolSSE}},
		{"closeCode", []protocol{protocolWebSocket}},
	}
}

// expectNames returns the members that the expect of a case of p takes.
func expectNames(p protocol) []string {
	names := []string{"status", "headers"}
	for _, m := range expectMembers() {
		if slices.Contains(m.protocols, p) {
			names = append(names, m.name)
		}
	}
	return names
}

// misplaced says why a case of p does not take the member name, one of
// members: another protocol takes it, and the build may not serve that one.
// It returns "" for a member that p takes and for a name no protocol knows.
func misplaced(members []member, name string, p protocol, serves func(milestone.Item) bool) string {
	i := slices.IndexFunc(members, func(m member) bool { return m.name == name })
	if i < 0 || slices.Contains(members[i].protocols, p) {
		return ""
	}
	takers := members[i].protocols
	names := make([]string, 0, len(takers))
	for _, t := range takers {
		names = append(names, string(t))
	}
	noun := "protocol "
	if len(names) > 1 {
		noun = "protocols "
	}
	text := name + " is for " + noun + joinWords(names, "and")
	if item := protocolItems()[takers[0]]; len(takers) == 1 && !serves(item) {
		return text + ", which is " + item.Tag()
	}
	return text + ", not " + string(p)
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
