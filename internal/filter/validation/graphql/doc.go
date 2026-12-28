// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

// Package graphql implements the validation.graphql Policy type
// (docs/architecture/07-multi-protocol.md "Depth, complexity and persisted
// queries"): the limits of the operations that clients send, whether clients
// register documents, and which documents a Route trusts.
//
// The Filter acts in onRequestBody alone, in its place among the validation-class
// Policies, so an operation that an earlier class refuses is never counted. The
// data plane has read the operation by then: filter.Exchange.Protocol holds it as
// a graphql.Checker, and the Filter holds it to its rules, which are the config
// with its defaults and the documents that trustedDocuments pins. A refusal is a
// GraphQL result with one error in the media type the client takes. What is no
// matter of one Policy the data plane does itself: it refuses a request without an
// operation, holds one that no Policy applies to to the defaults, checks an
// operation again that a later Policy has changed, and registers a document once
// every Policy has let its request through (package internal/gateway/graphql).
//
// On a Route that sends a fixed operation there is no operation of a client, and
// the Policy, one of the Gateway, lets each request through.
//
// A Filter never changes once it is built and is safe for concurrent use.
package graphql
