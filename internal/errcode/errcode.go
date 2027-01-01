// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

// Package errcode is the registry of RZ-<AREA>-<NNN> error codes. Each area's
// registry is owned by one design document (foundation pack section 8.6);
// a code never changes meaning and is never reused. Client-facing errors
// carry a code registered here, and repocheck fails on any RZ code literal
// that is not.
package errcode

import (
	"slices"
	"strings"
)

// Area is an error code area.
type Area string

// Error code areas.
const (
	// AreaCFG is owned by 02-configuration-model.md.
	AreaCFG Area = "CFG"
	// AreaRT is owned by 03-data-plane.md.
	AreaRT Area = "RT"
	// AreaUP is owned by 09-traffic-management-and-resilience.md.
	AreaUP Area = "UP"
	// AreaAUTH is owned by 08-security-and-identity.md.
	AreaAUTH Area = "AUTH"
	// AreaRL is owned by 09-traffic-management-and-resilience.md.
	AreaRL Area = "RL"
	// AreaPLG is owned by 05-wasm-plugin-system.md.
	AreaPLG Area = "PLG"
	// AreaAI is owned by 06-ai-llm-gateway.md.
	AreaAI Area = "AI"
	// AreaCP is owned by 04-control-plane-and-gitops.md.
	AreaCP Area = "CP"
	// AreaSTS is owned by 11-scalability-and-distributed-state.md.
	AreaSTS Area = "STS"
)

// Owner returns the slug of the document that owns the area's registry.
func (a Area) Owner() string {
	switch a {
	case AreaCFG:
		return "configuration-model"
	case AreaRT:
		return "data-plane"
	case AreaUP:
		return "traffic-management-and-resilience"
	case AreaAUTH:
		return "security-and-identity"
	case AreaRL:
		return "traffic-management-and-resilience"
	case AreaPLG:
		return "wasm-plugin-system"
	case AreaAI:
		return "ai-llm-gateway"
	case AreaCP:
		return "control-plane-and-gitops"
	case AreaSTS:
		return "scalability-and-distributed-state"
	default:
		return ""
	}
}

// Code is one registered error code.
type Code struct {
	// ID is the code, RZ-<AREA>-<NNN>.
	ID string
	// Area is the code's area.
	Area Area
	// Status is the HTTP status when the owning document fixes a single
	// one, else 0.
	Status int
	// StatusNote describes the status or signal when it is not a single
	// HTTP status, as the owning document states it.
	StatusNote string
	// Meaning is the registered meaning.
	Meaning string
}

// Pattern matches the syntax of an error code.
const Pattern = `RZ-(CFG|RT|UP|AUTH|RL|PLG|AI|CP|STS)-[0-9]{3}`

// Valid reports whether id has the syntax of an error code; it does not
// check registration.
func Valid(id string) bool {
	rest, ok := strings.CutPrefix(id, "RZ-")
	if !ok {
		return false
	}
	area, num, ok := strings.Cut(rest, "-")
	if !ok || Area(area).Owner() == "" || len(num) != 3 {
		return false
	}
	for _, r := range num {
		if r < '0' || r > '9' {
			return false
		}
	}
	return true
}

// Lookup returns the registered code with the given ID.
func Lookup(id string) (Code, bool) {
	all := All()
	i := slices.IndexFunc(all, func(c Code) bool { return c.ID == id })
	if i < 0 {
		return Code{}, false
	}
	return all[i], true
}

// All returns every registered code, ordered by area and number.
func All() []Code {
	return []Code{
		{ID: "RZ-CFG-001", Area: AreaCFG, Meaning: "Parse error, non-UTF-8, byte order mark, or size or depth limit"},
		{ID: "RZ-CFG-002", Area: AreaCFG, Meaning: "Duplicate key"},
		{ID: "RZ-CFG-003", Area: AreaCFG, Meaning: "Anchor, alias or merge key"},
		{ID: "RZ-CFG-004", Area: AreaCFG, Meaning: "Custom tag"},
		{ID: "RZ-CFG-005", Area: AreaCFG, Meaning: "JSON Schema violation"},
		{ID: "RZ-CFG-006", Area: AreaCFG, Meaning: "Unknown field"},
		{ID: "RZ-CFG-007", Area: AreaCFG, Meaning: "Unknown `kind`, or unknown or unserved `apiVersion`"},
		{ID: "RZ-CFG-008", Area: AreaCFG, Meaning: "Duplicate identity in base files or within one overlay"},
		{ID: "RZ-CFG-009", Area: AreaCFG, Meaning: "Missing or wrong-kind reference target"},
		{ID: "RZ-CFG-010", Area: AreaCFG, Meaning: "Undefined variable without default"},
		{ID: "RZ-CFG-011", Area: AreaCFG, Meaning: "`${VAR}` in a forbidden position"},
		{ID: "RZ-CFG-012", Area: AreaCFG, Meaning: "Literal in a `SecretValue` field"},
		{ID: "RZ-CFG-013", Area: AreaCFG, Meaning: "Warning: credential-shaped literal or secret-like variable name"},
		{ID: "RZ-CFG-014", Area: AreaCFG, Meaning: "CEL syntax, type or unavailable-variable error"},
		{ID: "RZ-CFG-015", Area: AreaCFG, Meaning: "CEL cost ceiling exceeded"},
		{ID: "RZ-CFG-016", Area: AreaCFG, Meaning: "Not exactly one `Gateway`, or `Gateway` outside `ruralz.yaml`"},
		{ID: "RZ-CFG-017", Area: AreaCFG, Meaning: "`Environment` or `Cluster` inside a Bundle"},
		{ID: "RZ-CFG-018", Area: AreaCFG, Meaning: "Two Policies in one slot at one scope"},
		{ID: "RZ-CFG-019", Area: AreaCFG, Meaning: "Excluding or replacing an `overridable: false` Policy"},
		{ID: "RZ-CFG-020", Area: AreaCFG, Meaning: "Policy type or Plugin Phases not allowed at the scope, or an `mqtt.authentication` of a type that signs no connection in"},
		{ID: "RZ-CFG-021", Area: AreaCFG, Meaning: "Plugin without digest, a `configSchema` the host cannot honor or no Node compiles, or a `config` its Plugin's `configSchema` refuses"},
		{ID: "RZ-CFG-022", Area: AreaCFG, Meaning: "Promotion cycle"},
		{ID: "RZ-CFG-023", Area: AreaCFG, Meaning: "Two Routes with identical match criteria"},
		{ID: "RZ-CFG-024", Area: AreaCFG, Meaning: "Field newer than the oldest target Node serves"},
		{ID: "RZ-CFG-025", Area: AreaCFG, Meaning: "Warning: deprecated field or apiVersion"},
		{ID: "RZ-CFG-026", Area: AreaCFG, Meaning: "`secretRef` unresolvable on a Node, or a resolved `stateStore.url` that does not fit `topology`"},
		{ID: "RZ-CFG-027", Area: AreaCFG, Meaning: "Digest mismatch: content does not hash to its digest, or a pushed Bundle re-renders differently"},
		{ID: "RZ-CFG-028", Area: AreaCFG, Meaning: "Plugin artifact unavailable, digest mismatch, or artifact disagrees with its `Plugin.spec`"},
		{ID: "RZ-CFG-029", Area: AreaCFG, Meaning: "`failureMode` not allowed for the Policy type"},
		{ID: "RZ-CFG-030", Area: AreaCFG, Meaning: "Overlay `apiVersion` differs from its base resource"},
		{ID: "RZ-CFG-031", Area: AreaCFG, Meaning: "More composition steps than `maxCompositionSteps`"},
		{ID: "RZ-CFG-032", Area: AreaCFG, Meaning: "Step `maxBodyBytes` values exceed `maxResponseBodyBytes` or leave no default share"},
		{ID: "RZ-CFG-033", Area: AreaCFG, Meaning: "Signature verification failed for a Revision or Plugin artifact, an OCI Revision signed for another Environment, at a sequence below the Node's high-water mark, or at a sequence equal to it on another manifest included"},
		{ID: "RZ-CFG-034", Area: AreaCFG, Meaning: "An `AIModel` sets no `limits.maxOutputTokens`, and a Route with an `ai.token-budget` Policy reaches it, or an Upstream with `ai.surface: openai` serves it with a candidate of `dialect: anthropic`"},
		{ID: "RZ-CFG-035", Area: AreaCFG, Meaning: "A `credentials.basic` `username`, or a `credentials.certificates` `subject` or `uriSan`, declared by two Consumers"},
		{ID: "RZ-CFG-036", Area: AreaCFG, Meaning: "`credentials.basic[].iterations` outside 600,000 to 1,000,000"},
		{ID: "RZ-CFG-037", Area: AreaCFG, Meaning: "`auth.jwt` `jwksUrl` or a `tokenUrl` is not an `https` URL, or `messaging.credentials` would reach a broker in cleartext"},
		{ID: "RZ-CFG-038", Area: AreaCFG, Meaning: "Effective Filter Chain combines a `cache` Policy with an `onRequestBody` authorization, validation or Plugin auth or authz Policy"},
		{ID: "RZ-CFG-039", Area: AreaCFG, Meaning: "A listener or admin port could not be bound during activation; the active Revision keeps serving"},
		{ID: "RZ-CFG-040", Area: AreaCFG, Meaning: "A resource uses a feature the release does not serve, an error on a Node and a warning in `ruralz`"},
		{ID: "RZ-CFG-041", Area: AreaCFG, Meaning: "A `secretRef` is used for two destinations (secret-to-destination binding)"},
		{ID: "RZ-CFG-042", Area: AreaCFG, Meaning: "A resolved State Store URL with a refused scheme or parameter, conflicting parameters, a cleartext scheme beside its connection's TLS block, or no credentials for a non-loopback host"},
		{ID: "RZ-CFG-043", Area: AreaCFG, Meaning: "Warning: a `ratelimit` limit keyed by a constant needs more State Store calls per second than one shard sustains, so every Node can open its breaker for that shard"},
		{ID: "RZ-CFG-044", Area: AreaCFG, Meaning: "A Revision did not compile within the compile deadline (transient); the active Revision keeps serving"},
		{ID: "RZ-CFG-045", Area: AreaCFG, Meaning: "An internal fault while compiling or activating a Revision, deterministic once reproduced; the active Revision keeps serving"},
		{ID: "RZ-CFG-046", Area: AreaCFG, Meaning: "An `authz.opa` or `authz.cedar` engine limit exceeded: a Policy over its engine's caps, or a Revision's engines over the ceiling of compiled engine memory or entities"},
		{ID: "RZ-CFG-047", Area: AreaCFG, Meaning: "A Plugin artifact does not compile"},
		{ID: "RZ-CFG-048", Area: AreaCFG, Meaning: "A Plugin artifact exceeds the size or structure limits"},
		{ID: "RZ-CFG-049", Area: AreaCFG, Meaning: "A Revision's Plugins exceed the compiled-code limit per Node"},
		{ID: "RZ-CFG-050", Area: AreaCFG, Meaning: "A Plugin artifact's imports request a Capability its `spec.capabilities` does not grant"},
		{ID: "RZ-CFG-051", Area: AreaCFG, Meaning: "A Plugin's `rz_configure` rejects a `plugin` Policy's `config`"},
		{ID: "RZ-CFG-052", Area: AreaCFG, Meaning: "Plugin pools that can never fit the Node Plugin memory cap: an impossible warm reservation, or a `limits.memoryBytes` above its pool share"},
		{ID: "RZ-CFG-053", Area: AreaCFG, Meaning: "An `authz.opa` Rego module or `authz.cedar` policy, inline or fetched, fails to compile"},
		{ID: "RZ-CFG-054", Area: AreaCFG, Meaning: "An `authz.opa` or `authz.cedar` policy artifact is unavailable, mismatches its digest or fails signature verification"},
		{ID: "RZ-CFG-055", Area: AreaCFG, Meaning: "An `AIModel` with candidates of more than one `dialect` behind an Upstream with `ai.surface: native`"},
		{ID: "RZ-CFG-056", Area: AreaCFG, Meaning: "An `AIModel` with `strategy: cost` whose priced candidates use more than one currency, or with a candidate that has no price in the currency of a Token Budget that reaches it"},
		{ID: "RZ-CFG-057", Area: AreaCFG, Meaning: "A Policy on an `ai` Upstream reads or sets a credential header, or is an `auth.upstream-*` Policy"},
		{ID: "RZ-CFG-058", Area: AreaCFG, Meaning: "An `AIProvider` `baseUrl` is not an `https` URL, or holds user information, a query or a fragment"},
		{ID: "RZ-CFG-059", Area: AreaCFG, Meaning: "A candidate, embedding or moderation `AIProvider` has no `region`, or one outside the `AIModel`'s `allowedRegions`"},
		{ID: "RZ-CFG-060", Area: AreaCFG, Meaning: "An `ai.mcp` tool names a Route that a request cannot match on headers alone, or that cannot serve a tool"},
		{ID: "RZ-CFG-061", Area: AreaCFG, Meaning: "An Upstream's `grpc.descriptors` cannot be read, or a Route transcodes between HTTP and gRPC without usable ones"},
		{ID: "RZ-CFG-062", Area: AreaCFG, Meaning: "A Route's `graphql.supergraph` is missing, does not parse or needs what Ruralz does not support, or one of its subgraphs is unmapped, unknown or mapped to an Upstream that is not `graphql`"},
		{ID: "RZ-CFG-063", Area: AreaCFG, Meaning: "Content pinned by digest is unavailable or cannot be verified"},
		{ID: "RZ-CFG-064", Area: AreaCFG, Meaning: "A Route's effective Filter Chain, or that of its Upstream, holds a Policy that the Route's protocol cannot run, or, as a warning, runs without some of its Phases"},
		{ID: "RZ-CFG-065", Area: AreaCFG, Meaning: "Warning: an `ai.guardrail` Policy has a `moderation` detector that reads no streamed answer"},
		{ID: "RZ-CFG-066", Area: AreaCFG, Meaning: "Warning: the `mirrors` of a `match.grpc` Route miss unary calls, since no `grpc.descriptors` of an Upstream tell a Node which calls are unary"},
		{ID: "RZ-RT-001", Area: AreaRT, Status: 404, Meaning: "No Route matched on this listener or event source, or nothing behind the Route can take a gRPC call"},
		{ID: "RZ-RT-002", Area: AreaRT, Status: 431, Meaning: "Request target and headers exceed `limits.maxRequestHeaderBytes`"},
		{ID: "RZ-RT-003", Area: AreaRT, Status: 413, Meaning: "Request body exceeds `limits.maxRequestBodyBytes`, or a message to a broker `messaging.maxValueBytes`"},
		{ID: "RZ-RT-004", Area: AreaRT, Status: 503, Meaning: "The buffer budget cannot cover a gate, step body, GraphQL operation or stream reservation"},
		{ID: "RZ-RT-005", Area: AreaRT, Status: 503, Meaning: "The Node in-flight ceiling, or the share of it that long-lived operations may hold, is full"},
		{ID: "RZ-RT-006", Area: AreaRT, Status: 500, Meaning: "`match.when` runtime error; no fallthrough"},
		{ID: "RZ-RT-007", Area: AreaRT, Status: 504, Meaning: "Route `timeout` expired before any Upstream attempt"},
		{ID: "RZ-RT-008", Area: AreaRT, Status: 403, Meaning: "A CORS preflight that a `cors` Policy rejects, or the page of another origin that may not open a WebSocket session"},
		{ID: "RZ-RT-009", Area: AreaRT, Status: 400, Meaning: "Rejected by a `validation.json-schema` Policy"},
		{ID: "RZ-RT-010", Area: AreaRT, Status: 404, Meaning: "A composition ran no step: no `conditional` or `sequential` step's `when` is true"},
		{ID: "RZ-RT-011", Area: AreaRT, Status: 503, Meaning: "A Policy could not decide under `closed` without a code of its own: `cors`, `validation.*`, `headers`, `transform.*`, a recovered fault in an admission or cache Policy, or a Policy's own answer to a gRPC call that is no reply of its method"},
		{ID: "RZ-RT-012", Area: AreaRT, Status: 502, Meaning: "A response-Phase Policy failed under `closed`, or reads a response body, which a GraphQL subscription does not have"},
		{ID: "RZ-RT-013", Area: AreaRT, StatusNote: "502 before commit; stream ended after", Meaning: "A streamed chunk, or what a GraphQL event is made of, exceeded its cap"},
		{ID: "RZ-RT-014", Area: AreaRT, StatusNote: "503 before commit; stream ended after", Meaning: "The pinned snapshot's grace period ended"},
		{ID: "RZ-RT-015", Area: AreaRT, Status: 502, Meaning: "A composition step, or a Route's fixed GraphQL operation, failed on a CEL runtime error, a computed path request hardening refuses, a body over `maxBodyBytes`, a body the merge rules cannot take or a recovered fault; or the subgraph answers to a federated GraphQL operation do not fit together or exceed their bound; or what a service sends for a GraphQL subscription, or for an operation on a session, is no GraphQL result or breaks the protocol of the subscription; or a `messaging` expression failed or gave what the message cannot take"},
		{ID: "RZ-RT-016", Area: AreaRT, StatusNote: "503 before commit; stream ended after", Meaning: "The Drain deadline was reached"},
		{ID: "RZ-RT-017", Area: AreaRT, Status: 400, Meaning: "Request target, framing or WebSocket handshake rejected by request hardening, or a gRPC call that breaks its protocol, or a message with a topic that no path can have"},
		{ID: "RZ-RT-018", Area: AreaRT, Status: 504, Meaning: "An `only-if-cached` request got no answer from the Response Cache or the Semantic Cache"},
		{ID: "RZ-RT-019", Area: AreaRT, Status: 503, Meaning: "The admin `/tap` subscriber limit is reached"},
		{ID: "RZ-RT-020", Area: AreaRT, Status: 404, Meaning: "No admin endpoint at this path"},
		{ID: "RZ-RT-021", Area: AreaRT, Status: 405, Meaning: "Method not allowed on this admin endpoint"},
		{ID: "RZ-RT-022", Area: AreaRT, Status: 400, Meaning: "The admin `/tap` `?sample=` value is not a number in (0, 1]"},
		{ID: "RZ-RT-023", Area: AreaRT, Status: 400, Meaning: "A WebSocket upgrade on a Route that serves no session, such as one whose Upstream protocol is `http`"},
		{ID: "RZ-RT-024", Area: AreaRT, Status: 503, Meaning: "No Revision is active yet, so this admin endpoint has nothing to serve"},
		{ID: "RZ-RT-025", Area: AreaRT, StatusNote: "500 before commit; stream ended after", Meaning: "An internal fault in request handling outside the Filter Chain"},
		{ID: "RZ-RT-026", Area: AreaRT, Status: 416, Meaning: "A Range request that the stored Response Cache entry cannot satisfy"},
		{ID: "RZ-RT-027", Area: AreaRT, Status: 500, Meaning: "A redirect without a valid `Location`: its `locationExpression` failed at runtime or yielded an invalid `Location`"},
		{ID: "RZ-RT-028", Area: AreaRT, Status: 400, Meaning: "A request body with a JSON media type that is not strict JSON, on a Route that reads it, or such a message of a JSON call"},
		{ID: "RZ-RT-029", Area: AreaRT, Status: 400, Meaning: "A transcoded request whose path, query or body does not fit the method's request message, a message that no HTTP rule of its method carries, or a message of a call that does not fit its method"},
		{ID: "RZ-RT-030", Area: AreaRT, Status: 426, Meaning: "A plain request, or a WebSocket handshake of a version other than 13, on a Route whose Upstream protocol is `websocket`"},
		{ID: "RZ-RT-031", Area: AreaRT, Status: 408, Meaning: "The body prefix that `match.graphql` reads did not arrive in time"},
		{ID: "RZ-RT-032", Area: AreaRT, Status: 413, Meaning: "A field `match.graphql` needs lies beyond the body prefix it reads"},
		{ID: "RZ-RT-033", Area: AreaRT, StatusNote: "400 before commit; GraphQL `error` on a session", Meaning: "A GraphQL operation was refused: its syntax, the supergraph's schema, an operation limit, no plan across the subgraphs, an untrusted document or a session bound"},
		{ID: "RZ-RT-034", Area: AreaRT, Status: 504, Meaning: "A buffered event stream, on an AI Route in any framing, did not end within the Route `timeout`"},
		{ID: "RZ-RT-035", Area: AreaRT, StatusNote: "None; session closed", Meaning: "The WebSocket multiplexer closed a session: a failed reservation or the write deadline"},
		{ID: "RZ-UP-001", Area: AreaUP, Status: 502, Meaning: "Connect failed or dial timed out, no retry"},
		{ID: "RZ-UP-002", Area: AreaUP, Status: 502, Meaning: "TLS handshake or verification failed or timed out, no retry"},
		{ID: "RZ-UP-003", Area: AreaUP, Status: 504, Meaning: "Deadline expired, or the final attempt timed out"},
		{ID: "RZ-UP-004", Area: AreaUP, Status: 502, Meaning: "Reset or protocol error before a response, or in a response body read whole before commit, no retry"},
		{ID: "RZ-UP-005", Area: AreaUP, Status: 503, Meaning: "Circuit breaker open, or half-open with its probe in flight"},
		{ID: "RZ-UP-006", Area: AreaUP, Status: 503, Meaning: "In-flight ceiling and pending queue full"},
		{ID: "RZ-UP-007", Area: AreaUP, Status: 502, Meaning: "Retries ran and the last attempt got no response"},
		{ID: "RZ-UP-008", Area: AreaUP, Status: 503, Meaning: "Endpoint set empty"},
		{ID: "RZ-UP-009", Area: AreaUP, StatusNote: "Not applicable", Meaning: "Upstream failed after commit; the stream ended with an error"},
		{ID: "RZ-UP-010", Area: AreaUP, Status: 502, Meaning: "Buffered plain `upstreams` response over its cap"},
		{ID: "RZ-UP-011", Area: AreaUP, Status: 502, Meaning: "A merged or non-final composition step, a fixed GraphQL operation, an operation on a GraphQL session, a GraphQL subscription or a request to a subgraph got a non-2xx response"},
		{ID: "RZ-UP-012", Area: AreaUP, Status: 503, Meaning: "The producer buffer of a broker Upstream is full"},
		{ID: "RZ-UP-013", Area: AreaUP, Status: 502, Meaning: "A broker refused a message or the sign-in of the Node"},
		{ID: "RZ-AUTH-001", Area: AreaAUTH, Status: 401, Meaning: "Credential missing, or every auth-class Policy skipped"},
		{ID: "RZ-AUTH-002", Area: AreaAUTH, Status: 401, Meaning: "Credential invalid, no matching Consumer, a second binding, or an auth Policy that could not decide without a code"},
		{ID: "RZ-AUTH-003", Area: AreaAUTH, Status: 401, Meaning: "Token expired, not yet valid, without or over-long `exp`, or wrong issuer or audience"},
		{ID: "RZ-AUTH-004", Area: AreaAUTH, Status: 401, Meaning: "Credential revoked"},
		{ID: "RZ-AUTH-005", Area: AreaAUTH, Status: 401, Meaning: "Unknown `kid`"},
		{ID: "RZ-AUTH-006", Area: AreaAUTH, Status: 401, Meaning: "No usable keys for the issuer"},
		{ID: "RZ-AUTH-007", Area: AreaAUTH, Status: 429, Meaning: "Authentication throttled"},
		{ID: "RZ-AUTH-008", Area: AreaAUTH, Status: 421, Meaning: "An `auth.mtls` Route was reached over a connection that requested no client certificate"},
		{ID: "RZ-AUTH-010", Area: AreaAUTH, Status: 403, Meaning: "Denied by `authz.cel`"},
		{ID: "RZ-AUTH-011", Area: AreaAUTH, Status: 403, Meaning: "Denied by `authz.opa`"},
		{ID: "RZ-AUTH-012", Area: AreaAUTH, Status: 403, Meaning: "Denied by `authz.cedar`"},
		{ID: "RZ-AUTH-013", Area: AreaAUTH, Status: 403, Meaning: "Denied by `authz.ip`"},
		{ID: "RZ-AUTH-014", Area: AreaAUTH, Status: 403, Meaning: "Denied by `authz.geoip`"},
		{ID: "RZ-AUTH-015", Area: AreaAUTH, Status: 403, Meaning: "Authorization could not decide"},
		{ID: "RZ-AUTH-016", Area: AreaAUTH, StatusNote: "401 or 403", Meaning: "Rejected by a `plugin` Policy of class `auth` (401) or `authz` (403)"},
		{ID: "RZ-AUTH-020", Area: AreaAUTH, Status: 401, Meaning: "Upstream credential not obtained or signed"},
		{ID: "RZ-RL-001", Area: AreaRL, Status: 429, Meaning: "Denied by a local token bucket"},
		{ID: "RZ-RL-002", Area: AreaRL, Status: 429, Meaning: "Denied by GCRA or the over-limit cache"},
		{ID: "RZ-RL-003", Area: AreaRL, Status: 429, Meaning: "Consumer quota exhausted"},
		{ID: "RZ-RL-004", Area: AreaRL, Status: 403, Meaning: "Consumer missing or lacks the named quota"},
		{ID: "RZ-RL-005", Area: AreaRL, Status: 503, Meaning: "A `config.key`, `config.cost` or `limits[].when` CEL error, or a cost below 1, under `failureMode: closed`"},
		{ID: "RZ-PLG-001", Area: AreaPLG, Meaning: "Guest trap, or a host panic recovered at the boundary"},
		{ID: "RZ-PLG-002", Area: AreaPLG, Meaning: "Call exceeded its wall-clock deadline"},
		{ID: "RZ-PLG-003", Area: AreaPLG, Meaning: "Linear memory limit reached"},
		{ID: "RZ-PLG-004", Area: AreaPLG, Meaning: "No idle instance within the wait; the pool manager was refused at the Node cap or pool share"},
		{ID: "RZ-PLG-005", Area: AreaPLG, Meaning: "No idle instance within the wait"},
		{ID: "RZ-PLG-006", Area: AreaPLG, Meaning: "Host Function misuse, a sticky error whatever the guest returns: wrong Phase, exhausted budget, second blocking State Store call, `ERR_DENIED`"},
		{ID: "RZ-PLG-007", Area: AreaPLG, Meaning: "Invalid guest result, such as `RESPOND` without an accepted `response_send`, or a message that a Policy has made unfit for its protocol"},
		{ID: "RZ-PLG-008", Area: AreaPLG, Meaning: "Background instantiation or `rz_configure` failure; pool marked degraded, never returned to a request"},
		{ID: "RZ-PLG-009", Area: AreaPLG, Meaning: "Fault breaker open; the guest was not called"},
		{ID: "RZ-PLG-010", Area: AreaPLG, Meaning: "Parked bound reached; State Store call not attempted, and the guest returned cannot-decide"},
		{ID: "RZ-PLG-011", Area: AreaPLG, Meaning: "Guest returned cannot-decide without a preceding `ERR_UNAVAILABLE` or parked-bound refusal"},
		{ID: "RZ-AI-001", Area: AreaAI, Status: 404, Meaning: "`model` is not an `AIModel` in the Upstream's `ai.models`"},
		{ID: "RZ-AI-002", Area: AreaAI, StatusNote: "400; for `ai.mcp`, the status MCP gives the refusal", Meaning: "Invalid, ambiguous or untranslatable body; disallowed operation, parameter, field, part, stored ID or server tool; a message or header `ai.mcp` refuses"},
		{ID: "RZ-AI-003", Area: AreaAI, Status: 400, Meaning: "Estimated input exceeds `limits.maxInputTokens`"},
		{ID: "RZ-AI-004", Area: AreaAI, Status: 503, Meaning: "No candidate to attempt: none is eligible, or each that could take the request is cooling or behind an open breaker"},
		{ID: "RZ-AI-005", Area: AreaAI, StatusNote: "503 when every failure was a rate limit, else 502; `retry-after` when limits alone are why", Meaning: "Provider Fallback exhausted, or `limits.maxAttempts` reached"},
		{ID: "RZ-AI-006", Area: AreaAI, StatusNote: "429 with `retry-after`", Meaning: "Token Budget cannot cover the reservation"},
		{ID: "RZ-AI-007", Area: AreaAI, Status: 403, Meaning: "Consumer missing or lacks the named quota in tokens or currency"},
		{ID: "RZ-AI-008", Area: AreaAI, StatusNote: "502 before commit; error event after", Meaning: "Streaming guard: the local output count passed C by more than its tolerance"},
		{ID: "RZ-AI-009", Area: AreaAI, StatusNote: "Error event, stream ends", Meaning: "Provider failure after commit"},
		{ID: "RZ-AI-010", Area: AreaAI, StatusNote: "400 before commit; error event after", Meaning: "Guardrail block"},
		{ID: "RZ-AI-011", Area: AreaAI, Status: 400, Meaning: "Provider rejected the request as invalid, or the prompt is too long for every candidate tried"},
		{ID: "RZ-AI-012", Area: AreaAI, Status: 400, Meaning: "Provider content-policy refusal"},
		{ID: "RZ-AI-013", Area: AreaAI, Status: 502, Meaning: "A provider response the Node holds whole exceeds `maxResponseBodyBytes`"},
		{ID: "RZ-AI-014", Area: AreaAI, StatusNote: "503 before commit; 502 in `onResponse`; error event in `onChunk`", Meaning: "An AI Policy could not decide (CEL error, failed declared remote call) under `failureMode: closed`"},
		{ID: "RZ-AI-015", Area: AreaAI, Status: 403, Meaning: "The Node's Region is unset or not in the `AIModel`'s `allowedRegions`"},
		{ID: "RZ-CP-001", Area: AreaCP, Meaning: "Enrollment token rejected, for any reason"},
		{ID: "RZ-CP-002", Area: AreaCP, Meaning: "`node.id` taken: enrolled already, or on a newer stream"},
		{ID: "RZ-CP-003", Area: AreaCP, Meaning: "Node identity revoked or expired"},
		{ID: "RZ-CP-004", Area: AreaCP, Meaning: "No quorum, leader or lease"},
		{ID: "RZ-CP-005", Area: AreaCP, Meaning: "Promotion gate not satisfied"},
		{ID: "RZ-CP-006", Area: AreaCP, Meaning: "Awaiting approval"},
		{ID: "RZ-CP-007", Area: AreaCP, Meaning: "RBAC or separation-of-duties denial, or a refused replica `Join`"},
		{ID: "RZ-CP-008", Area: AreaCP, Meaning: "Rollout transition not allowed"},
		{ID: "RZ-CP-009", Area: AreaCP, Meaning: "Another Rollout is active for the Cluster"},
		{ID: "RZ-CP-010", Area: AreaCP, Meaning: "Shed; retry later"},
		{ID: "RZ-CP-011", Area: AreaCP, Meaning: "Git fetch or authentication failed"},
		{ID: "RZ-CP-012", Area: AreaCP, Meaning: "Write-back conflict or push failed"},
		{ID: "RZ-CP-013", Area: AreaCP, Meaning: "Content quorum write failed"},
		{ID: "RZ-CP-014", Area: AreaCP, Meaning: "Signing key unavailable"},
		{ID: "RZ-CP-015", Area: AreaCP, Meaning: "Backup or restore failed"},
		{ID: "RZ-CP-016", Area: AreaCP, Meaning: "Revision is for another Environment"},
		{ID: "RZ-CP-017", Area: AreaCP, Meaning: "Revision never `complete` in this Cluster"},
		{ID: "RZ-CP-018", Area: AreaCP, Meaning: "Webhook signature invalid or rate-limited"},
		{ID: "RZ-CP-019", Area: AreaCP, Meaning: "Voter removal refused: leader or quorum"},
		{ID: "RZ-CP-020", Area: AreaCP, Meaning: "Revocation entries unavailable, or the entry cap is reached"},
		{ID: "RZ-CP-021", Area: AreaCP, Meaning: "Finalize refused, or a status report from a binary newer than the Control Store version allows is rejected"},
		{ID: "RZ-CP-022", Area: AreaCP, Meaning: "Revocation entry refused: the Cluster's entry cap is reached"},
		{ID: "RZ-CP-023", Area: AreaCP, Meaning: "Rollback or revert target tombstoned: an older Revision that holds a revoked API key hash"},
		{ID: "RZ-CP-024", Area: AreaCP, Meaning: "Anchor set or root link refused: its signature, order or content"},
		{ID: "RZ-CP-025", Area: AreaCP, Meaning: "Invalid REST request: malformed JSON, an unknown field or a bad parameter"},
		{ID: "RZ-CP-026", Area: AreaCP, Meaning: "REST authentication failed: no, an invalid or an expired credential, or a locked sign-in"},
		{ID: "RZ-STS-001", Area: AreaSTS, StatusNote: "Per pack 8.10", Meaning: "The call exceeded `stateStoreTimeout` or the remaining per-request deadline"},
		{ID: "RZ-STS-002", Area: AreaSTS, StatusNote: "Per pack 8.10", Meaning: "Connection error, error reply (such as out of memory or `NOSCRIPT`) or unparsable reply"},
		{ID: "RZ-STS-003", Area: AreaSTS, StatusNote: "Per pack 8.10", Meaning: "Skipped: the shard's State client breaker was open"},
		{ID: "RZ-STS-004", Area: AreaSTS, StatusNote: "Per pack 8.10", Meaning: "Not attempted: the per-request deadline was spent or the in-flight ceiling full"},
		{ID: "RZ-STS-005", Area: AreaSTS, StatusNote: "Per pack 8.10", Meaning: "The deployment lacks a command set the Policy needs, such as vector search"},
	}
}
