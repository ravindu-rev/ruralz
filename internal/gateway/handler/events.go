// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package handler

import (
	"errors"
	"net/http"

	"github.com/ravindu-rev/ruralz/internal/filter"
	"github.com/ravindu-rev/ruralz/internal/gateway/graphql"
	"github.com/ravindu-rev/ruralz/internal/gateway/snapshot"
	gql "github.com/ravindu-rev/ruralz/internal/graphql"
)

// eventsAlone reports whether the client of a GraphQL answer takes an event stream and
// nothing else. words says that the answer is the Node's, in the words of GraphQL, which
// a request gets on any Route and before it has one; any other is on a Route on which
// clients send operations.
func (st *state) eventsAlone(words bool) bool {
	return (words || st.route != nil && passesOperations(st.route)) && gql.OnlyEvents(st.x.Exchange().Header()["Accept"])
}

// replyEvents puts the answer of GraphQL in reply into an event stream for a client that
// takes nothing else (graphql.InEvents), as the last thing before it goes out: the
// response Phases have run on the answer that any client gets. The onChunk Policies of
// the client chain see the one result of a query or a mutation there, as they do on a
// session. A result that is longer than an event may be becomes a refusal in events.
//
// It returns the answer in reply's place where the Node has no memory for the events.
func (st *state) replyEvents(reply *snapshot.Reply) *filter.Response {
	if !reply.Buffered || !bodyAllowed(st.r.Method, reply.Status) || !st.eventsAlone(reply.Words) {
		return nil
	}
	x, most := st.x, st.snap.Gateway.Limits.MaxChunkBytes
	src, err := graphql.InEvents(reply, most, x.Exchange())
	if long := (*gql.Error)(nil); errors.As(err, &long) {
		x.SetGenerated(graphql.Refusal(nil, err))
		*reply = x.Reply()
		src, err = graphql.InEvents(reply, most, x.Exchange())
	}
	if err != nil {
		return graphql.Refusal(nil, err)
	}
	x.SetSent(reply.Status)
	if src == nil {
		return nil
	}
	return st.openReplay(src)
}

// varyReply adds Accept to the Vary field of reply where the form of the answer goes by
// that: the answer to a GET on a Route on which clients send operations (replyEvents). A
// cache in front of the Node keeps one for each form then. No cache keeps a refusal, and
// what the Node stores itself has one form.
func (st *state) varyReply(reply *snapshot.Reply) {
	if st.r.Method == http.MethodGet && !reply.Generated && st.route != nil && passesOperations(st.route) {
		graphql.VaryOnAccept(reply.Header)
	}
}
