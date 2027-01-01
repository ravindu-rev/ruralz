// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

// Package pipeline is the configuration pipeline facade: the one entry
// through which ruralz, ruralz-control and ruralzd run stages A to M of
// docs/architecture/02-configuration-model.md (Figure 3) over the stage
// packages, so a Bundle that passes ruralz bundle validate passes the
// offline stages of Node activation with identical diagnostics, but for the
// RZ-CFG-040 warnings that ruralz alone gives. It also runs stages J and K,
// which have no package of their own, and the online stage.
//
// # Wiring
//
// New builds every stage once per process. The offline check of each
// Policy type (Options.Checks, internal/filter/builtin/checks.Table()) and
// the CEL compiler (Options.CEL, internal/cel) are injected, so
// internal/config imports neither internal/filter nor cel-go
// (docs/engineering/02-repository-layout-and-conventions.md "Package
// layers"); both are required.
//
// # Runs
//
// Run renders one Bundle for one Environment: the loader (stages A to E,
// internal/config/loader), the rendered schema views (F,
// internal/config/schemaview), defaults and hub conversion (G,
// internal/config/defaults), references and cross-resource rules (H,
// internal/config/validate), effective Filter Chains (I,
// internal/config/precedence), CEL (J), effective-chain rules (K) and the
// canonical form and digest (L and M, internal/config/canonical).
//
// Each stage runs on what passed the stages before it: F on the resources
// no error of stages A to E names (but for RZ-CFG-008 and RZ-CFG-016,
// which name a resource that stays sound), G on the resources F accepted,
// and H to K on the Bundle of the resources G built. A finding that only
// restates such a failure is left out: the stage F finding of a value a
// substitution error left in place, an RZ-CFG-009 for a reference to a
// resource that failed, an RZ-CFG-009 for a quota a failed Consumer
// declares, an RZ-CFG-031 or RZ-CFG-032 judged against the default of a
// limit a failed Gateway authors, and an RZ-CFG-005 of a GraphQL document
// judged by limits that a failed Policy, Upstream or Gateway may replace. A
// limit, more errors than the diagnostics cap, the substitution output limit
// or an Environment that cannot be used ends a run; L and M run only when no
// stage found an error, so every error of a Bundle comes back in one run and
// an invalid Bundle has no Revision.
//
// The ${VAR} values are the Environment's spec.variables with
// Request.Environment, never the process environment, and
// Request.Variables, the process environment the binary read, without
// one (configuration model, "Environment substitution").
//
// RunEach runs a Bundle for every Environment of an environments file in
// file order: the file and stages A to C once, their findings shared and
// naming no Environment, then stages D to M per Environment, whose
// findings name it (docs/reference/01-cli-and-api-surface.md "Global
// flags").
//
// FromResources and FromCanonical re-enter ruralz.canonical.v1 content
// (Last-Known-Good, a handover candidate, a Control-mode Revision, a
// /config/dump as a diff source): stages F to M again, and content whose
// recomputed canonical bytes differ is RZ-CFG-027.
//
// Between stages K and L the input schemas that stage H built for ai.mcp tools
// with inputSchemaFrom take the place of that field, so the canonical form holds
// what a Node serves; the rendered Bundle keeps the field
// (docs/architecture/06-ai-llm-gateway.md "MCP Server").
//
// # Pinned content
//
// The pipeline is the one reader of content pinned by digest (configuration
// model, "Content pinned by digest"). Stage H reads every file a Bundle pins
// before its rules: under the Bundle root or beside a one-file Bundle for
// Run, from Canonical.Pinned for canonical re-entry. It holds each against
// its pin, hands it to the hook of its field (Options.Pinned) and leaves the
// value in the Bundle (hub.Bundle.PinnedValue) for the rules of stages H and
// I. The files count toward the source limit and come back in
// hub.Validated.PinnedFiles, for what travels beside the Revision.
// FetchPinned does the same for pinned images, at the online stage and at a
// Node's activation, and then runs stages H and I again. The images share the
// source limit with the canonical bytes and the pinned files. A finding is at
// the pin's field of every resource that pins the content.
//
// Parse, ReadEnvironments, Converters and BuildFunc give ruralz bundle
// render --api-version the facade's own loader, conversion registry and
// builds, and Schemas, HubIndex, Registry and Resolver give the rendered
// Bundle, the diff engine and render --effective the components a run
// used.
//
// # Diagnostics
//
// A run's diagnostics are in diag.List.Sort order and cut to
// Limits.MaxDiagnostics, errors before warnings, with one RZ-CFG-001 "too
// many diagnostics" when there were more, the same for every worker count.
// More errors than the cap stop the run; no number of warnings does, and a
// Bundle without errors has its Revision however many it has.
//
// # What the release serves
//
// Unserved returns an RZ-CFG-040 error for each use of what the release does
// not serve. A Node refuses a Revision with one, after the digest, so the code
// belongs to no stage. ruralz sets Options.WarnUnserved: a run of a source
// Bundle then warns of the same uses, after stage G.
//
// # Stage J
//
// Each x-ruralz-cel field is compiled at its sites (PlaceOf, RouteSite,
// PolicySite) and cost-checked by the injected compiler. A Policy field is
// compiled once per attachment of a Policy some Route's effective chain
// runs, with the scope, the first Phase it runs in there and whether it
// gates the request body there (for transform.request, whether its config
// needs the body, registry.Registry.TransformBody). The mqtt.authentication
// of a listener is an attachment too, at Gateway scope in onRequestHeaders. A
// Policy nothing runs is compiled at every scope its type allows, with the
// first Phase it would run in there, and a finding is reported only when
// every one of those sites raises it. A transform set[] valueExpression takes the
// result of its entry's target: string for header, query and path, dyn
// for body. Composition fields carry the mode and the earlier steps.
// hub.Validated.CEL lists every expression that can run, with its site,
// for the snapshot compiler.
//
// One diagnostic reports each distinct issue of an expression, however
// many attachments compile it, with each attaching PolicyRef whose site
// raises it as a related location "attached at", in canonical order. An
// issue with a position sits at the file position of the character it
// names when the field is a plain scalar, over several lines too, or a
// quoted scalar on one line, escapes counted; otherwise at the field, its
// message ending with "at L:C", the line and column within the expression
// (configuration model, "Diagnostics and source map"). The loader keeps
// the bytes of each file it read (loader.Result.Text) for this.
//
// RZ-CFG-043 warns at each limits[] entry above 25,000 requests per second
// (hypothesis) of a ratelimit Policy without localOnly whose config.key is
// absent or whose compiled program reads no variable, whether a Route's
// chain runs it or not: every request of such a limit calls one State
// Store shard.
//
// RZ-CFG-057 is raised here for a CEL field of a Policy on an ai Upstream
// that reads a credential header from request.headers by a constant name
// (expr.Refs.RequestHeaders, internal/ai/provider.CredentialHeader), at the
// PolicyRef with the field as a related location; stage H raises it for the
// other fields of these Policies.
//
// # Stage K
//
// Two rules are about the AIModels that a Route whose effective chain holds an
// ai.token-budget Policy reaches, through the ai.models of an ai Upstream
// it names. RZ-CFG-034: a model without limits.maxOutputTokens, reported
// once at its limits, or at the resource, with each such Route as a related
// location. RZ-CFG-056: a candidate without an input and an output price in
// a currency such a Policy budgets in, in its limits[] or in the Consumer
// quotas its consumerQuota names, reported once per candidate and currency,
// at the candidate; stage H raises the code for the prices of strategy
// cost.
//
// RZ-CFG-065 warns at each moderation detector of an ai.guardrail Policy that
// misses the streamed answers of a Route, with the first such Route as a related
// location: the Policy has streaming: incremental, and no Policy of the Route's
// effective chain has the Node hold a stream, as an ai.guardrail with streaming:
// buffer does and any other that reads the body of the response whole
// (registry.Registry.GatesResponse).
//
// RZ-CFG-066 warns at the mirrors of a match.grpc Route to grpc Upstreams that get
// only the calls in Connect's unary form: an Upstream in upstreams pins no
// descriptors, or a set at hand without the service or the method that match.grpc
// names, so the Node cannot tell which other calls are unary. These Upstreams are
// the related locations.
//
// RZ-CFG-064 warns at each PolicyRef that attaches a Policy which runs in onResponse
// or onChunk, and elsewhere too, to the chain of a Route with match.topic: nobody
// gets the answer to a message, so these Phases are left out. The warning at a
// PolicyRef of the Gateway has the first Route that inherits it as the related
// location. A Policy that stage I refuses on the Route has no warning beside it.
//
// RZ-CFG-005: the GraphQL documents that a Bundle holds or pins, each of
// which has to run (docs/architecture/07-multi-protocol.md "Fixed
// operations" and "Depth, complexity and persisted queries"). A document
// runs on a Route when the limits of the validation.graphql Policies in its
// effective chain, or the defaults of a Route without one, let it pass and,
// once the content of its supergraph is at hand, a plan answers it.
//
//   - The document of a graphql.operation is one query or mutation that runs
//     on its Route; its variables have an entry for each that the document
//     needs, and none for another name; its target names something that the
//     document selects and, by the types of the supergraph, that a value there can
//     have. A finding about a place in the document sits by the rule of stage J.
//   - Each trusted document of a Policy whose map is at hand runs on one of
//     the Routes that have the Policy and take the documents of clients, and
//     passes the limits of them all. A Policy without such a Route is held to
//     its own limits, as far as they need no schema. A run reports
//     graphql.MaxFindings documents of a Policy at most.
//
// The field that sets a limit is a related location "limit set in", and where
// only some Routes refuse a trusted document, the PolicyRefs that attach the
// Policy to them are "attached at".
//
// # Online stage
//
// Online follows the digest and never changes it. It fetches every pinned
// image through Options.PinnedImages (FetchPinned) and runs the checks of a
// pinned file on it, the warning RZ-CFG-066 included. It fetches every Plugin
// artifact through Options.PluginArtifacts, and checks it with
// Options.Plugins as a Node activates it, rz_configure included, and
// fetches and compiles the policy artifacts of authz.opa and authz.cedar
// Policies; a run without the fetches fails each Plugin with RZ-CFG-028.
//
// # Rendered Bundle
//
// With Request.Render a run keeps the resources as stage E left them,
// before stage G rewrites them in place; WriteRendered writes them, and
// Effective returns a Route's effective Filter Chain rows, for ruralz
// bundle render.
//
// # Concurrency and effects
//
// A Pipeline is immutable and safe for concurrent use. Each stage of a run
// uses at most Options.Workers goroutines, which the run starts and waits
// for; each yields the processor every Options.YieldAfter of work when
// Options.Now is set. A panic in a stage reaches the caller on its
// goroutine once every goroutine of the run has stopped. The package reads
// files only through the loader's sources, opens no connection, logs
// nothing and reads the clock only through Options.Now.
package pipeline
