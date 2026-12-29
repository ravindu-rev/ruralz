// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

// Package mcp is the ai.mcp Policy type: the MCP Server, which makes one Route a
// server of the Model Context Protocol whose tools are other Routes
// (docs/architecture/06-ai-llm-gateway.md "MCP Server"). Its Filter class,
// transform, runs after auth, authz, admission and validation, so every message
// has passed the Policies of the MCP Route when this Filter reads it, and the
// Filter answers it: nothing after it does.
//
// # Requests
//
// The server speaks Streamable HTTP without a stream: every request is a POST
// with one JSON-RPC message, and its answer is one JSON body. In
// onRequestHeaders any other method is 405 with Allow: POST, and an Origin that
// allowOrigins does not hold is 403, both a problem document with RZ-AI-002. An
// origin is compared byte for byte, each line of a repeated field on its own,
// and a request without one passes.
//
// In onRequestBody the reader takes the message from the body in one pass of
// strict JSON: a body that is none is JSON-RPC error -32700, whatever its
// beginning says. Error -32600 stands for a body that is no single request or
// notification: one whose Content-Type is not JSON, a batch, a value of another
// type, a response, jsonrpc other than "2.0", a method that is no string, params
// that are no object, an id that is neither a string nor an integer, a message
// without an id whose method does not begin with notifications/, so no call ever
// runs without anybody to take its answer, and a member that equals one the
// server reads but for the case of its letters: jsonrpc, id, method, params,
// result and error, and in params name, arguments, cursor, protocolVersion and
// _meta.
//
// # Versions
//
// MCP-Protocol-Version says the version of a message, one the server speaks;
// only initialize, which begins the conversation of a client that has none yet,
// may lack it. A message of 2026-07-28 repeats parts of its body in header
// fields for the proxies between (mirrored): the server compares them, since a
// proxy that decided by the one and a server that acts on the other would be two
// readers of two requests. Integers compare by value and strings byte for byte,
// after decoding =?base64?...?=. The fields are defined for requests alone, so a
// notification may lack them, but not say something else.
//
// # Tool calls
//
// A call becomes one internal request (filter.Exchange.Internal) for the tool's
// Route. The client chooses the arguments and nothing else of it: the method,
// the host and the text of the path are the Bundle's, an argument in the path is
// one segment of it that normalization leaves as it is, and a query parameter is
// percent-encoded whole. No header field of the client's request goes with it but
// what the data plane adds itself. What the arguments make too long stops growing
// once the Node is sure to refuse it.
//
// The other arguments are query parameters of GET, HEAD and DELETE, and the members of
// a JSON body of any other method. For a Route that makes gRPC calls of its requests the
// google.api.http rule decides instead, the one that the Route itself finds for the
// request (filter.BuildEnv.Transcoding): the body holds all of them, or one alone, and the
// others are in the query, where the members of an object are parameters of their own
// under names such as filter.text. For a Route with a fixed GraphQL operation an argument
// whose name the expressions of its variables read from the query is a query parameter
// beside the body too (filter.BuildEnv.Operation). A body has the arguments as the client
// wrote them.
//
// The input schema judges the arguments first. A call that fails it, or whose
// arguments have no place in the request, and every response of the Route that is
// no success, is a result with isError, which the model reads and corrects. The
// text of a 429 or a 503 names the time of its Retry-After. A JSON-RPC error is
// for what the client got wrong.
//
// The annotations of a tool in tools/list say what a call does, by what its Route calls:
// the type of a fixed GraphQL operation or the idempotency_level of a gRPC method, and
// else the HTTP method.
//
// # Memory
//
// What a message makes the Filter hold comes from the buffer budget of the
// request, and is reserved before the Filter takes it: the names of its members
// while the reader looks for one that repeats another, the decoded arguments with
// the working set of their validation, the path and the query or the body built
// from them, the response of the Route, a decoded result with its validation, and
// the answer. A string that is only compared, such as the method or the name of a
// tool, is read where it stands in the body. Past limits.maxBufferedBytes the
// request ends with 503 RZ-RT-004.
//
// # Telemetry
//
// The span and the metrics of the Policy follow the OpenTelemetry conventions for
// MCP (docs/architecture/10-observability.md "MCP requests"). They tell which
// message a request was, which error it was answered with, and which tool ran for
// how long. Every name in them is one of the server's: a method, a version or a
// tool that only the client named is _OTHER or left out, and no argument, no
// result and no id of a message is told at all.
//
// # Configuration
//
// Every finding is RZ-CFG-005: those of internal/filter/ai/mcp/check, and a tool
// whose Route can not serve it, which validation refuses before
// (RZ-CFG-060). inputSchemaFrom is no source of the Filter's: a Revision holds
// the schema that it stands for.
package mcp
