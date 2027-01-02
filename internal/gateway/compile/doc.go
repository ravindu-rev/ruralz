// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

// Package compile is the snapshot compiler of a Node
// (docs/architecture/03-data-plane.md "Configuration snapshots and hot
// reload"; docs/operations/02-zero-downtime-upgrades-and-hot-reload.md
// "Validation gate"): it turns the pipeline's output for one Revision
// (hub.Validated) into an unpublished *snapshot.Snapshot, off the request
// path, running steps 7, 9 and 10 of the validation gate. Each step
// reports every finding it makes, sorted as diagnostics, and a step with
// an error ends the compile there, so its first error's code is the
// rejection's.
//
// # Serve check (step 7)
//
// Every resource of the Revision, whether or not a Route reaches it, is
// checked for features this release does not serve (RZ-CFG-040,
// pipeline.Pipeline.Unserved, whose findings are warnings in ruralz): the
// kinds, fields and enum values of the served-feature table
// (registry.Registry.CheckFeatures, generated from the +ruralz:planned
// markers) present with a value other than their default, and the Policy
// types the Policy type registry does not serve (CheckServed). An Upstream
// whose message broker the Node has no client for (upstream.Options.Brokers) is
// refused alike.
//
// # Pinned images and policy artifacts (step 1)
//
// Every image the Revision pins (docs/architecture/02-configuration-model.md
// "Content pinned by digest"), whether or not a Route reaches it, is fetched
// through the Node's artifact store and handed to the hook of its field
// (pipeline.Pipeline.FetchPinned), whose value the snapshot's Bundle then
// holds beside those of the pinned files, which the pipeline read. The
// policy artifact of every attached authz.opa and authz.cedar Policy is
// fetched the same way and compiled by the Policy type's Engine. A registry
// or a relay that does not answer is transient (ErrTransient); every other
// failure is a finding that reproduces.
//
// # Secrets and the State Store (step 9)
//
// Every secretRef use of the Revision (hub.Validated.Secrets) resolves
// through the Node's secret resolver, each failing use reported
// (RZ-CFG-026, RZ-CFG-042 for a State Store URL without credentials); a
// Gateway without stateStore also resolves RURALZ_STATE_STORE_URL when the
// variable is set, so a value that does not resolve is a finding; unset or
// blank, the memory driver serves. The snapshot's State Store
// handles are then acquired, one new handle per role
// (statestore/manager.Manager.Acquire), whose opener refuses a URL the
// transport rules refuse (RZ-CFG-042) or that does not fit its topology
// (RZ-CFG-026), reported at the Gateway's stateStore or stateStore.cache.
//
// # Compile (step 10)
//
// Filters, Upstream runtimes and metric label sets are built only for
// what some Route reaches: a Policy that some Route's effective Filter
// Chain runs, built once per attachment, its (Policy, scope, Phase set),
// never per Route; an Upstream that some Route names in upstreams, a
// composition step, graphql.subgraphs or a mirror. A Policy that signs the
// devices of a listener in is reached by that. The Filters come from the
// injected Filter tables
// (filter.Registry), each with the attachment's filter.BuildEnv: its
// CEL sites (pipeline.Pipeline.PolicySite, the sites stage J checked),
// the resolved secrets, the State Store handles, its metric handles and
// the Filter of the previous snapshot built for the same Policy, type,
// scope, Phase set and canonical config (BuildEnv.Previous), so its
// pools, watches and token buckets carry over. Builds run on a bounded
// pool of goroutines that yield every 100 µs.
//
// Each Route compiles to its per-Phase Filter arrays, built from its
// effective chain (hub.Chain) so render --effective and the runtime order
// cannot diverge, with one shared LegChain per Upstream; its forwarder
// (upstream/forward.New for upstreams, the composition engine for
// composition), or, for a redirect Route, its redirect (internal/gateway/redirect,
// with no forwarder and no body need); the Server of its sessions or calls; where
// it has HTTP criteria and grpc Upstreams, or match.grpc and http Upstreams, the
// google.api.http rules within its reach (validate.Reach), compiled from the
// descriptors that the Upstreams pin, once for every Route that uses a set; the
// mirrors of a Route with upstreams, in Upstream name order, each with the
// in-flight counter of the previous snapshot's mirror of the same Route and
// Upstream, so maxInFlight bounds the Node across Hot Reloads, and its
// ruralz_upstream_mirrors_total handles; its Route timeout (15 s); the
// largest stateStoreTimeout of its State Store Policies; and its body
// needs: the request body is gated when a client Policy gates it (an
// onRequestBody Policy, a transform.request whose config needs the body),
// when an Upstream-scope transform.request needs it, or when its composition,
// its Decoder, its Transcoder or a broker Upstream does, whose message has the body
// as its value; a JSON body is decoded for CEL, and has to be strict JSON, where a CEL
// field of the Route, or one of messaging of its broker Upstream, reads request.body,
// or a Policy on its client leg or on an Upstream leg reads the body, in a CEL field or
// by what its Filter says (filter.JSONReader), and where the Route has a Decoder, that
// one refuses any other body; the client response is gated for a client
// transform.response whose config or when reads the body, and for an ai.guardrail,
// which leaves a stream that it reads event by event ungated; a response is decoded for
// CEL where a field of a Policy on either leg reads response.body; it is teed for the
// Response Cache on a Route whose chain holds a cache Policy; and the legs ask their
// Upstreams for event streams without a content coding where a Policy of the Route or
// of an Upstream it reaches subscribes to onChunk. One Router compiles per listener
// from the Routes bound to it, with their compiled match.when.
//
// # Routes for messages
//
// A Route with match.topic takes the messages of the event sources that it names, or of
// the devices at the listeners that it names, by default at every mqtt and mqtts listener
// (docs/architecture/07-multi-protocol.md "Topic ingress"). Each of these has a Router for
// topics, beside those of the other listeners and under its own name, over the levels of
// its protocol. What no message runs is not in the chain of such a Route, which comes out of
// the pipeline without it: the response Phases, and the Policy that has signed the device in.
// The snapshot knows an event source by what the requests of its messages need
// (snapshot.EventSource).
//
// # AI Routes
//
// A Route to an ai Upstream compiles to one internal/gateway/ai.Route, which is
// its Decoder and its Forwarder, over what the snapshot holds once: each AIModel
// and AIProvider that such an Upstream of some Route names, the provider with its
// Credential, which the snapshot closes behind the Upstream set, since the last
// attempts still use it. Each candidate of each model gets a runtime of its own
// in the Upstream set, an http Upstream whose one Endpoint is the host of the
// provider's baseUrl, so retries, circuitBreaker, healthCheck and the connections
// apply for each candidate (docs/architecture/06-ai-llm-gateway.md "Model
// routing"). Its name, <upstream>/<AIModel>/<candidate>, is that of no Upstream,
// and /debug/upstreams shows it. What the Policies and the CEL fields of the
// Route read decides what its calls hold back and estimate (ai.Options). A
// Revision without such a Route loads no vocabulary and needs no ModelDeps.
//
// A Router for each model of each Upstream chooses the candidates. All of them
// come from one routing.State, which the Compiler keeps for the Node, so that a
// candidate which cools does so for every Route and in the next Revision too. The
// snapshot closes its routing.Set last, and the State forgets what no snapshot
// names. The calls of each Route have a Report of their own, which counts the
// fallbacks and the conditions that fail.
//
// # Listeners of devices
//
// An mqtt or mqtts listener gets its limits and the chain that judges a CONNECT
// (snapshot.ListenerMQTT): the one Policy of mqtt.authentication, attached as one of the
// Gateway is, in onRequestHeaders. An open connection outlives the snapshot that signed its
// device in, so the snapshot also says what its listener and its Consumer are, by content
// (snapshot.Digest): a Revision that leaves both as they were, and whose Policy still takes
// the credential (filter.Keeper), ends no connection
// (docs/architecture/07-multi-protocol.md "Life of a connection").
//
// Every refusal of the compile is a finding: each Filter a Factory
// refuses, each Upstream the Upstream layer refuses (upstream.Manager.Check) or
// whose message broker takes no settings such as its own (upstream.RefusedError), each
// AIProvider that no attempt could reach or authenticate to, each Router,
// forwarder and composition, and each compiled CEL field (RZ-CFG-014,
// RZ-CFG-015).
//
// # GraphQL Routes
//
// A Route to graphql Upstreams hands the operations of its clients on whole
// (docs/architecture/07-multi-protocol.md "GraphQL"): a graphql.PassThrough over
// its forwarder is both its Decoder and its Forwarder, built with the
// validation.graphql Policies of its chain and with the documents that the clients
// of the Node have registered, which outlive a snapshot. A Router with a
// match.graphql looks for the document of a hash there and in the trusted
// documents of every attached validation.graphql Policy (Snapshot.Documents).
//
// One with graphql.supergraph runs them itself: a graphql.Federated is its Decoder
// and its Forwarder, over a graphql.Supergraph that has the leg of the Upstream of
// each subgraph. What it runs on is the value that the hook of the Pipeline made of
// the pinned text, one for all Routes that pin the same, and the plans are the Node's
// (Deps.GraphQL), so a Hot Reload that leaves the text alone keeps both.
//
// One with graphql.operation is a REST Route to its clients: a composition of one
// leg (graphql.NewFixed) sends the operation of the Bundle over the forwarder of its
// upstreams, or runs it on its supergraph, with a program per variable. It has no
// Decoder, so its body needs are those of an http Route, and a variable that reads
// request.body gates the body. Its validation.graphql Policies have held the operation
// to their limits when the Bundle was validated, so they gate nothing. On a supergraph
// they also bound what it costs with the values of a request. Where the operation is a
// mutation, the Route says that each of its requests changes something
// (snapshot.Route.Mutates), for the Response Cache and its background revalidations.
//
// # Invalidating Routes
//
// A Route without a cache Policy invalidates the Response Cache entries of
// every cache Route it may share a URI with
// (docs/architecture/09-traffic-management-and-resilience.md "Response
// caching", Invalidating Routes): it counts as such unless its listeners,
// its hosts, or an exact, prefix or template path provably share no URI
// with each cache Route; a regex path or a match.when proves nothing. Such
// a Route gets, after its Policies in Chain.Policies, the cache Filter of
// the overlapping cache Policy with the largest stateStoreTimeout, which
// subscribes to no Phase, so the executor only calls its Invalidate:
// the bump goes to the cache Route's State Store connection with that
// timeout.
//
// # Internal requests
//
// A Route whose chain holds a Filter that makes internal requests
// (filter.Dispatcher), as the Filter of an ai.mcp Policy does, gets the Routes
// these are for, by name, those alone that a Forwarder answers over HTTP, each
// with the header fields a client's credentials for it are in: Authorization
// and the config.header of every auth.api-key Policy of its effective chain
// (docs/architecture/03-data-plane.md "Internal requests"). A Filter learns which
// gRPC call each request of a Route is from the google.api.http rules that the Route
// itself goes by (filter.BuildEnv.Transcoding), and where the variables of a fixed
// GraphQL operation have their values from by the expressions that validation read them
// in (filter.BuildEnv.Operation).
//
// # Results
//
// A compile that succeeds returns a Compiled: the snapshot, its secret
// table (which the listener Set prepares with), its Upstream set, the
// activation warnings (a Revision that attaches cache or ai.semantic-cache and
// a limit Policy type on a redis State Store without stateStore.cache; the
// balancer budget's fallbacks) and the summed circuitBreaker.maxConnections of
// its Upstreams. The clients of its message brokers connect from the compile on, so
// that they can be connected by the time it serves. Activate, at the snapshot swap,
// switches the Node's Upstream
// runtimes and secret resolver to it; Discard releases one that is never
// published. A rejected compile, a canceled one and one that panics close every
// Filter, Upstream set, Credential, routing.Set, supergraph and State Store
// handle they opened, keeping every Filter the active snapshot shares.
//
// A finding's error carries a registered RZ-CFG code; an error without
// one, or a panic, is a fault of the release, which the caller rejects
// with RZ-CFG-045, and ctx's error is the compile deadline (RZ-CFG-044).
// Findings that read the same, such as one Policy refused alike at two
// attachments, are reported once.
package compile
