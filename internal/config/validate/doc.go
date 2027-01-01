// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

// Package validate is stage H of the configuration pipeline
// (docs/architecture/02-configuration-model.md "Validation and diff
// semantics"): references, cross-resource rules and secret destinations,
// checked on the hub.Bundle stage G built, with the same results in
// ruralz, ruralz-control and ruralzd.
//
// # Rules
//
// Per resource, on up to workers goroutines:
//
//   - RZ-CFG-009: every x-ruralz-ref field names a resource of the kind
//     it implies; a name another kind holds is a wrong-kind target. A
//     Route's spec.listeners and spec.eventSources name listeners and event
//     sources of the Gateway, and a quota or ai.token-budget
//     config.consumerQuota names a quota some Consumer defines with unit
//     requests, or tokens or currency.
//   - RZ-CFG-005, rules the schema cannot state that a Node would
//     otherwise refuse or ignore at activation: listener ports distinct
//     and apart from the admin port; an https or mqtts listener with tls
//     and a certificate, and no tls on an http or mqtt one; http3 on an
//     https listener only, and http3AdvertisedPort beside it; mqtt on no
//     http or https listener, and no hostnames, http3 and
//     http3AdvertisedPort on the other two, whose maxKeepAlive is in whole
//     seconds from 1s to 65535s, and no auth.mtls that signs devices in
//     without TLS; a set limits.maxChunkBytes of at least 32 KiB and within
//     the share of limits.maxBufferedBytes that streams may hold; listener
//     hostnames and Route match.hosts in the exact or one leading "*." form;
//     a match.topic in the form by which the Router compares levels
//     (internal/routematch), which a message of its protocol can have
//     (internal/brokermsg), beside headers and when alone; eventSources or
//     listeners on such a Route, never both, and no eventSources on any
//     other; event sources with one separator between levels, listeners that
//     take what the Route matches, messages or requests, and at least one of
//     them; exactly one
//     answer to a Route's requests, of upstreams, composition, redirect,
//     graphql.supergraph and an ai.mcp Policy it attaches; one protocol
//     across upstreams, an ai Upstream as the only entry, and steps to http
//     and ai Upstreams; for messages only http, kafka, nats and mqtt upstreams
//     and steps to http ones, and no redirect and no graphql; match.grpc with
//     grpc or http upstreams only,
//     match.graphql on no Route of gRPC calls or WebSocket sessions, and
//     graphql.operation to a supergraph or graphql upstreams, its target a
//     dot path;
//     trustedProxies entries that are CIDRs or addresses; an OTLP
//     endpoint the Node can dial, with tls only beside an https one;
//     clientCertificate and clientKey together; stateStore.zones and
//     stateStore.cache.zones hosts that are hostnames or IP literals,
//     named once per map after case folding and IP canonicalization
//     (internal/netaddr.CanonicalHost), stateStore.zones only beside
//     driver redis, and stateStore.nodes only beside driver redis or
//     stateStore.cache; Route path and header criteria the Router compiles
//     and a non-empty grpc service; no when on an aggregate step; a literal
//     step path that passes the hardening of the client path with no dot
//     segment, a step target that is a dot
//     path, and a non-empty group beside collection: true (step); mirrors
//     only beside upstreams of protocol http, grpc or graphql, each to an
//     Upstream of the same protocol; a redirect status of 301, 302, 307 or
//     308, a redirect host in host[:port] form (internal/netaddr), a
//     redirect path or prefix that passes the step path rule without ?
//     or #, and a prefix only on a Route matching a path prefix; an
//     Upstream Endpoint source, and Endpoint
//     addresses and dns discovery as internal/netaddr parses them for the
//     Upstream layer; retries whose backoff, budget and hedgeDelay can do what
//     they say; the Upstream fields only some protocols use, and an
//     httpVersion its protocol and tls allow; websocket.claims and
//     websocket.subprotocols beside mode multiplex only, each of the latter a
//     token that a client may offer; messaging on a kafka, nats or mqtt
//     Upstream only, which has endpoints and sets nothing that its client does
//     itself, with fields that its protocol has a use for, a topic and header
//     names that its messages can have (internal/brokermsg), credentials by
//     which a Node signs in to its brokers, and a topic or topicExpression where
//     a Route publishes to it; event sources that each have a name no listener
//     has, a Route that names them, a kafka, nats or mqtt Upstream, fields and
//     topics that its protocol has, at most 1,000 of them for a group of nats or
//     mqtt and no two for one message, messages that no other source of the group
//     takes, a broker Upstream with a topic for their dead letters that they do
//     not read themselves, and for the kafka ones together at most a quarter of
//     limits.maxBufferedBytes; a Plugin rootId beside abi proxy-wasm only, which
//     is a root ID (internal/pluginhost/proxywasm); a Policy filterClass the
//     registry accepts; a Consumer quota window of at least 1s in whole
//     seconds and an amount a budget can count (internal/ai/price); the
//     file of pinned content as a path below the Bundle root; the
//     credentials an AIProvider's dialect takes, a baseUrl where nothing
//     names the AWS Region of a bedrock one, allowedBetas that are single
//     beta values of a dialect whose requests name some, tokenEstimate ratios
//     above zero, and server tool prices for calls the dialect's usage reports;
//     a cache.semantic.ttl of an AIModel above zero;
//     an AIProvider whose dialect embeds for ai.semantic-cache and
//     moderates for ai.guardrail; an ai.mcp tool's method, one its Route
//     allows, its inputSchema, whose root has and requires a property for each
//     capture of the path, and what its inputSchemaFrom names: a body schema of
//     type: object that takes the captures as further properties, without a
//     keyword that would judge them as members of the body, and without an
//     x-mcp-header annotation MCP forbids (internal/ai/mcpschema); or, for a
//     Route that transcodes, a request message that a schema describes
//     (internal/grpc/argschema), of one google.api.http rule and of
//     descriptors that are a file; or, for a Route with a fixed GraphQL operation,
//     variables whose expressions name all that they read of the query and, without
//     a body schema, of the body (internal/graphql/restparam), no two under one name.
//   - RZ-CFG-020: an mqtt.authentication that names a Policy of another type
//     than auth.jwt, auth.api-key, auth.basic and auth.mtls. Stage I raises
//     the code for a Policy at a scope.
//   - RZ-CFG-034: an AIModel without limits.maxOutputTokens and with a
//     candidate of dialect anthropic behind an ai Upstream with ai.surface
//     openai, the default.
//   - RZ-CFG-055: an AIModel with candidates of more than one dialect
//     behind an ai Upstream with ai.surface native.
//   - RZ-CFG-056: an AIModel with strategy cost whose priced candidates use
//     more than one currency.
//   - RZ-CFG-057: an ai Upstream's auth.upstream-* Policy, and its headers
//     or transform.request Policy with an entry that names a credential
//     header (internal/ai/provider).
//   - RZ-CFG-058: an AIProvider baseUrl that is not an https URL, or that has
//     user information, a query or a fragment.
//   - RZ-CFG-059: an AIModel with allowedRegions and an AIProvider, of a
//     candidate or of an ai.semantic-cache or ai.guardrail Policy in the
//     effective chain of a Route that reaches the model, that processes
//     data in none of them.
//   - RZ-CFG-060: an ai.mcp tool whose Route takes messages, or that a request
//     cannot match on its host, path and method alone, that is not on every
//     listener of the MCP Route, whose host the hostnames of one leave out, or that neither http
//     or grpc Upstreams, nor a composition, nor a fixed GraphQL operation answer;
//     one of a Route that transcodes whose requests no google.api.http rule takes,
//     or the rule of a method that streams or that takes no JSON object; and one of a
//     Route with a fixed operation whose variables always need what the request of a
//     tool cannot have: a body beside an HTTP method without one, one argument in two
//     places, or a header field that only the client has.
//   - RZ-CFG-001: the ai.mcp tool whose inputSchemaFrom takes the schemas that
//     field stands for past the size of the canonical form.
//   - RZ-CFG-061: a Route with HTTP criteria to a grpc Upstream, or with
//     match.grpc to an http one, where an Upstream has no grpc.descriptors, or
//     where these, once they are at hand (hub.Bundle.PinnedValue), hold a
//     google.api.http rule that breaks its specification, two equal ones within
//     the reach of the Route, or none by which it reaches a unary method. The hook
//     that reads a set finds what is wrong with it.
//   - RZ-CFG-062: graphql.subgraphs beside a graphql.supergraph, each to a
//     graphql Upstream; one for each subgraph of the supergraph and no other
//     once its content is at hand (hub.Bundle.PinnedValue), and at least one
//     before. The hook that reads the content finds what is wrong with it.
//   - RZ-CFG-021: a Plugin image pinned by its full @sha256 digest, and
//     configSchema markers the host honors: x-ruralz-secret true,
//     x-ruralz-key declarations that name a JWA algorithm the host offers
//     with operations its keys support, and x-ruralz-validations where
//     the host runs them.
//   - RZ-CFG-037: an Upstream with messaging.credentials, without tls and with
//     an Endpoint that is no address of the loopback interface.
//   - RZ-CFG-012: a literal in a plugin Policy config field its Plugin's
//     configSchema marks x-ruralz-secret or x-ruralz-key
//     (internal/pluginhost/configschema).
//   - RZ-CFG-031 and RZ-CFG-032: composition steps within
//     limits.maxCompositionSteps, and explicit maxBodyBytes values within
//     limits.maxResponseBodyBytes, leaving each other step a share.
//   - The injected offline check of each Policy type (Options.Checks),
//     such as RZ-CFG-037 for a jwksUrl or tokenUrl that is not https. The
//     checks of auth.upstream-sigv4 and auth.upstream-oauth2 hold the
//     credentials of an AIProvider and the messaging.credentials of an
//     Upstream, which share their fields, to the same rules.
//
// Then across resources, in the calling goroutine:
//
//   - RZ-CFG-035 and RZ-CFG-036, and the Consumer binding rules, through
//     internal/identity.
//   - RZ-CFG-021: a Plugin's configSchema that compiles, and the config
//     of each plugin Policy that satisfies it (Options.ConfigSchemas).
//   - RZ-CFG-023: two Routes with equal routematch.MatchKey on a common
//     listener or event source.
//   - RZ-CFG-041: one secret used with two destinations.
//   - RZ-CFG-052: Plugin pools that can never fit the Node Plugin memory
//     cap: a limits.memoryBytes above its pool's share, or warm minimums,
//     one instance per pool of distinct image digest, limits and
//     canonical config, above the cap together.
//
// The schema states, and stage F reports, an empty expression in any CEL
// field, ring-hash without hashKey, a plugin Policy without plugin, a step
// maxBodyBytes below 1, a step with collection: true and no group, and a
// zone map zone outside 1 to 63 characters of [a-z0-9-]. Stage J decides
// the x-ruralz-validations rules of a configSchema (RZ-CFG-021) and the CEL
// fields of an ai Upstream's Policies that read a credential header
// (RZ-CFG-057); RZ-CFG-034 for an AIModel that a Token Budget reaches,
// RZ-CFG-056 for a candidate without a price in the currency of such a budget,
// RZ-CFG-065 for a moderation detector that reads no streamed answer, RZ-CFG-066
// for mirrors that miss calls, and the GraphQL documents of a Bundle belong to
// stage K, and RZ-CFG-040 to the serve check (pipeline.Pipeline.Unserved).
//
// # Secrets
//
// Run lists every secretRef use (Result.Secrets, hub.Validated.Secrets)
// with the kind of value it holds, which selects the Node's check, and its
// destination, the secret and key fields of plugin Policy configs
// included: the origin of the tokenUrl for the clientSecret and the
// subjectToken of auth.upstream-oauth2 and of an AIProvider's oauth2
// credentials; the origin of the base URL, authored or the dialect's
// (internal/ai/provider), for an AIProvider's apiKey and sigv4
// sessionToken; the Upstreams that attach its Policy for an
// auth.upstream-sigv4 sessionToken; the brokers of its Upstream for the
// password, the token and the sigv4 sessionToken of messaging.credentials, and
// the origin of the tokenUrl for the secrets of its oauth2;
// hub.DestinationStateStore for
// stateStore.url and stateStore.cache.url; hub.DestinationLocal for
// everything else.
//
// # Tool schemas
//
// Run builds the input schema that inputSchemaFrom of an ai.mcp tool stands
// for (Result.ToolSchemas): the captures of its Route's path as required
// properties of type string, beside the properties of the Route's body schema,
// that of its validation.json-schema Policy, whose other keywords stay. For a
// Route that makes gRPC calls of its requests it is what the google.api.http rule
// of the call and the request message of its method ask for (internal/grpc/argschema),
// and for one with a fixed GraphQL operation what the expressions of its variables read
// (internal/graphql/restparam), which Options.CEL tells.
// The pipeline writes it in the place of inputSchemaFrom before stage L, so the
// digest covers it and a Node reads one form.
//
// # Output
//
// Diagnostics carry the source location of the field, or of its nearest
// authored ancestor for a default or a missing field. A run returns at
// most Options.MaxDiagnostics+1 of them, the first in diag.List.Sort
// order with ties in report order, and holds no more than that at once;
// the result never depends on the worker count. Quoted authored values are
// clipped to 64 code points. Workers yield the processor every
// Options.YieldAfter of work, so activation shares it with live traffic.
package validate
