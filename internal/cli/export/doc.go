// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

// Package export writes what ruralz bundle export prints
// (docs/reference/01-cli-and-api-surface.md "Command table" and "Output
// formats and exit codes", docs/_meta/foundation-pack.md section 9): an
// OpenAPI 3.1 document and a Postman collection v2.1 of the HTTP
// operations of one Environment's rendered Bundle, and a Graphviz DOT
// graph of its Routes, Policies and Upstreams. It reads the validated
// Bundle the configuration pipeline produced (hub.Validated) and runs no
// stage itself.
//
// # Operations
//
// Operations lists the HTTP operations of the Bundle's Routes, the Routes
// in canonical order by name. A Route qualifies when its match sets no
// grpc, graphql or topic, its path is exact or template, its effective client
// chain runs no ai.mcp Policy, and its clients speak HTTP: its upstreams have
// protocol http or are message brokers, or it answers with a redirect, runs a
// composition, whose steps may call ai Upstreams too, or a fixed GraphQL
// operation. One whose upstreams have protocol grpc qualifies by rules of its
// own (below), and any other Route is a Skip naming the reason: what its clients
// speak, before what its path lacks. The OpenAPI path is the exact path, or the
// template with its {name} captures as written; an exact path holding a brace
// has none. OpenAPI holds one path per hierarchy, so a template of the hierarchy
// of a path an earlier Route exported takes that path, whose capture names its
// operations then use.
//
// The methods are the Route's match.methods, or for a Route without them
// the eight methods OpenAPI describes, each in the order get, put, post,
// delete, options, head, patch, trace; a method outside those eight, and a
// path and method an earlier Route already exported, are a Skip for that
// method. An operation's parameters are the template captures in order,
// and its body schema is the config.schema of the first
// validation.json-schema Policy of the Route's effective client chain in
// execution order, in the normalized form of the validated Bundle, its
// numbers exact and its members sorted as the canonical form sorts them:
// the operation schema of docs/architecture/06-ai-llm-gateway.md
// (tools[].inputSchemaFrom).
//
// A body schema that refers to parts of itself is one of the Types of the API,
// under the name of its Policy, since a place in it is no place in the document
// around it: its references lead to the Type, and the operations refer to it.
// One that names itself or a part of it by $id, $anchor or $dynamicAnchor keeps
// its references and has an $id there, the name of the Policy where it has none.
//
// For a fixed GraphQL operation, what the expressions of its variables read of
// a request (internal/graphql/restparam) tells more: the types of the captures,
// the query parameters and the header fields, each group by name, and the body
// schema where no such Policy has one. A parameter or a body is required where
// the operation does not run without it, and a body that is not required is told
// for PUT, POST and PATCH alone. Left out are what a Policy of the chain writes,
// accept, authorization and content-type, for which OpenAPI has no parameters,
// and host, which no expression sees.
//
// An operation's operationId is the Route name when the Route exports one
// method, else "<route>-<method in lower case>", and one an earlier operation
// already uses gains "-2", "-3" and so on.
//
// # gRPC methods
//
// A Route whose Upstreams have protocol grpc makes calls of its requests
// (docs/architecture/07-multi-protocol.md "HTTP/JSON transcoding and
// reflection"), and qualifies whatever its path is. It has an operation for
// each rule of the descriptors, in their order, and each HTTP method and path
// that the Route takes for it: the path of the rule in its normalized form, as
// far as the Route lets it through. The rules are those that the Node goes by
// (internal/grpc/transcode), so a method that streams, one that not every
// Upstream has and a rule behind another one have none. A wildcard has the name
// of the Route's capture in its place, else that of the field it sets, or where
// it sets a part of one of the literal before it, as in shelves/{shelves}. A
// custom verb stands behind it: /v1/orders/{id}:cancel.
//
// The parameters and the body are what internal/grpc/argschema says of the
// request message: that of an MCP tool with the Route, each part in its place. A
// message in the query has a parameter for each of its fields, filter.author,
// sorted by name. The body schema refers to the message types and the enums of
// the descriptors, which are Types of the API too: under their full names, and
// with "-2" behind those of a descriptor set when another set or a Policy has
// something else under one of them. A google.api.HttpBody is a body of any
// content. A Description says which parameters exclude one another. No Policy of
// the chain changes any of this.
//
// A rule is a Skip whose path has any number of segments, or values that
// match.path.regex says, or whose parameters and body have more than 256 KiB,
// and so is the whole Route when its descriptors are an image or a
// transform.request Policy writes the path that the rules read. The operations
// of all these Routes have at most 16 MiB together. One that an earlier Route
// exported is counted in one Skip for that Route.
//
// The operationId is the Route name for the only operation of a Route, else
// "<route>-<gRPC method>", with "-<method in lower case>" behind it when the
// Route takes several HTTP methods for that one.
//
// # OpenAPI
//
// OpenAPI builds the OpenAPI 3.1.0 document of the operations as a value
// tree, which internal/config/profile writes as YAML or JSON with strings
// verbatim: info.title is the Gateway's metadata.name and info.version the
// Revision's rev-<12 hex>; paths are sorted bytewise and each path item
// holds its operations in method order. An operation has its operationId,
// its description, its parameters, each with its place, its schema, that of a
// string where nothing else is known, and required: true where it is, as for
// every capture, and an application/json request body with the body schema when
// it has one, or a */* one without a schema for any content, required: true
// unless the operation runs without it. The Types are components.schemas,
// sorted by name. The document names no servers, responses or security.
//
// # Postman
//
// Postman writes the Postman Collection v2.1.0 JSON of the same
// operations, in the document's order: the collection is named after the
// Gateway, each item after its operation's operationId, and its request
// carries the method and the URL {{baseUrl}} followed by the path, each
// capture written :name in the raw URL and the path segments and listed
// in url.variable with an empty value. A capture with a custom verb behind it
// is no whole segment, which a path variable is, so it is written {{name}} and
// is an empty variable of the collection. A query parameter is in url.query
// under its percent-encoded name, and a header field in the header list,
// both with an empty value. One that is not required is disabled, so that
// Postman does not send it, and such a query parameter is not in the raw URL
// either. An operation with a body schema also sends content-type
// application/json and an empty raw JSON body, and one with any content a file
// that its user picks. The collection variable baseUrl
// is <protocol>://localhost:<port> of the Gateway's first http or https
// listener by name, and empty without one.
//
// # DOT
//
// DOT writes a digraph named after the Gateway, laid out left to right,
// with one node per Route (a box), Policy (an ellipse, labeled with its
// type) and Upstream (a cylinder), each set in name order, then the edges:
// for each Route by name, one to each Policy of its effective client
// chain in execution order and one to each Upstream it reaches in spec
// order, each target once; then for each Upstream by name, one to each of
// its upstream-leg Policies in order. Without a Route the graph holds
// every Route, Policy and Upstream of the Bundle, unattached ones as lone
// nodes; with one it holds that Route, the Policies of its client chain
// and of every leg, the Upstreams it reaches, and those Upstreams' leg
// Policies from the Route's chain. A Route the Bundle lacks is
// ErrUnknownRoute with the nearest Route name as a hint.
//
// # Concurrency and effects
//
// Every function is safe for concurrent use and never changes its inputs;
// nothing in the package touches the file system, logs, reads the clock or
// opens a connection.
package export
