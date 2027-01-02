// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package validate

import (
	"os"
	"path/filepath"
	"slices"
	"testing"
)

// TestFixtures runs stage H on the base Bundle edited by each fixture
// under testdata/fixtures/<name> (a file there replaces the base file of
// the same path) and compares the diagnostics, text form, with
// want.txt. Each case states the rule it proves; a fixture whose rule is
// removed from stage H loses its finding and fails. Accepted fixtures
// (no codes) hold the edge cases a rule must not refuse.
func TestFixtures(t *testing.T) {
	tests := []struct {
		name  string
		req   string
		codes []string // nil for an accepted fixture
	}{
		{"009-route-upstream", "a Route upstreams entry naming no Upstream, with the nearest name as hint", []string{CodeReference}},
		{"009-step-upstream", "a composition step upstream naming no Upstream (CM Diagnostics example)", []string{CodeReference}},
		{"009-gateway-policy", "a Gateway policies entry naming no Policy", []string{CodeReference}},
		{"009-exclude-policy", "a Route excludePolicies entry naming no Policy, without a hint", []string{CodeReference}},
		{"009-wrong-kind", "a Route upstreams entry naming a Policy: a wrong-kind target", []string{CodeReference}},
		{"009-upstream-policy", "an Upstream policies entry naming no Policy", []string{CodeReference}},
		{"009-route-listener", "a Route listener that is no Gateway listener", []string{CodeReference}},
		{"009-quota", "a quota consumerQuota that no Consumer defines", []string{CodeReference}},
		{"009-quota-unit", "a quota consumerQuota defined only with unit tokens", []string{CodeReference}},
		{"009-token-budget", "an ai.token-budget consumerQuota defined only with unit requests", []string{CodeReference}},
		{"009-token-budget-accepted", "an ai.token-budget consumerQuota with unit tokens and with unit currency, and one with limits of its own", nil},
		{"009-route-target-unknown", "a Route that nothing answers and that attaches a Policy that does not resolve: the reference alone, since the Policy may be an ai.mcp one", []string{CodeReference}},
		{"009-plugin", "a plugin Policy naming no Plugin", []string{CodeReference}},
		{"009-ai-references", "Upstream ai.models and AIModel candidates naming no target", []string{CodeReference}},
		{"009-ai-policies", "an ai.semantic-cache embedding provider, an ai.guardrail moderation provider and an ai.mcp tool route naming no target; a method left out of a tool whose Route is missing is no finding", []string{CodeReference}},
		{"005-listener-port", "two listeners on one port", []string{CodeSchema}},
		{"005-admin-port", "a listener on the authored admin port", []string{CodeSchema}},
		{"005-admin-port-default", "a listener on the default admin port 9901", []string{CodeSchema}},
		{"005-admin-port-materialized", "admin: {} gets the default port from stage G, still the default", []string{CodeSchema}},
		{"005-https-tls", "an https listener without tls or without certificates", []string{CodeSchema}},
		{"005-http-listener-tls", "tls on an http listener, which ignores it", []string{CodeSchema}},
		{"005-mqtt-accepted", "mqtt and mqtts listeners with a Policy of each type that signs a device in, auth.mtls over TLS, with proxyProtocol, and with the least and the longest keep alive", nil},
		{"005-mqtt-tls", "tls on an mqtt listener, which ignores it, and an mqtts one without tls or without certificates", []string{CodeSchema}},
		{"005-mqtt-http-fields", "mqtt on an http and on an https listener; hostnames, http3, also turned off, and http3AdvertisedPort on an mqtt or mqtts one, each one finding, whatever its value", []string{CodeSchema}},
		{"005-mqtt-keep-alive", "a maxKeepAlive of zero, below 1s, with a fraction of a second and above 65535s; 1s and 65535s accepted", []string{CodeSchema}},
		{"005-mqtt-mtls", "an auth.mtls Policy on an mqtt listener, which has no client certificate; on an mqtts one accepted", []string{CodeSchema}},
		{"009-mqtt-authentication", "an mqtt.authentication that names no Policy, with the nearest name as hint, and one that names an Upstream: one finding each", []string{CodeReference}},
		{"020-mqtt-authentication", "an mqtt.authentication that names a cors, an auth.upstream-oauth2, an auth.jwt-sign and a plugin Policy, none of which signs a device in", []string{CodeScope}},
		{"005-listener-hostname", "listener hostnames outside the match.hosts forms", []string{CodeSchema}},
		{"005-trusted-proxies", "trustedProxies entries that are no CIDR or address", []string{CodeSchema}},
		{"005-otlp", "an OTLP endpoint with an empty port and a client certificate without key", []string{CodeSchema}},
		{"005-otlp-http-tls", "telemetry.otlp.tls beside an http endpoint, which ignores it", []string{CodeSchema}},
		{"005-match-host", "a match.hosts entry with a * that is not one leading label", []string{CodeSchema}},
		{"005-match-path", "path criteria the Router cannot compile, empty ones included", []string{CodeSchema}},
		{"005-match-header", "header criteria the Router cannot compile", []string{CodeSchema}},
		{"005-match-grpc", "an empty grpc service", []string{CodeSchema}},
		{"005-upstream-endpoints", "an http Upstream without endpoints or discovery; protocol ai needs none", []string{CodeSchema}},
		{"005-endpoint-address", "Endpoint addresses that are not host:port", []string{CodeSchema}},
		{"005-dns-discovery", "dns discovery without a valid service or port", []string{CodeSchema}},
		{"005-kubernetes-discovery", "kubernetes discovery without a valid Service, namespace or port; a Service with a named or numeric port, in a namespace or the Node's own, accepted", []string{CodeSchema}},
		{"005-upstream-tls", "an Upstream clientKey without clientCertificate", []string{CodeSchema}},
		{"005-retry-backoff", "a backoff base above max, either of them by default, and a base and a max of zero; equal ones, a base alone up to the default max and a max alone down to the default base accepted", []string{CodeSchema}},
		{"005-retry-budget", "a budget of percent 0 and min 0 beside attempts, authored and by default; one of them above zero, either left out, and both zero beside attempts 0 accepted", []string{CodeSchema}},
		{"005-retry-client", "backoff and budget with another value than the default on kafka, whose client repeats itself, one finding for each; the defaults, and other values on nats, mqtt and websocket accepted", []string{CodeSchema}},
		{"005-hedge-delay", "a hedgeDelay of zero, beside attempts 0, and not below the time of the first attempt: perTryTimeout, the timeout where that is shorter, or an equal part of the timeout; one below these, and any where only a Route has a timeout, accepted", []string{CodeSchema}},
		{"005-hedge-protocol", "hedgeDelay on websocket, ai, kafka, nats and mqtt, which is then the only finding on it, and on grpc without descriptors; on http, on graphql and on grpc with a set that is not at hand accepted", []string{CodeSchema}},
		{"005-statestore-zones-host", "zone map hosts that are neither hostnames nor IP literals, in both maps", []string{CodeSchema}},
		{"005-statestore-zones-duplicate", "a host named twice in one zone map after case folding or IP canonicalization; one host in both maps accepted", []string{CodeSchema}},
		{"005-statestore-zones-memory", "stateStore.zones beside an authored driver memory; cache.zones beside it accepted", []string{CodeSchema}},
		{"005-statestore-zones-memory-default", "stateStore.zones beside the default driver memory", []string{CodeSchema}},
		{"005-statestore-zones-accepted", "hostnames, a trailing dot, IPv4, IPv4-mapped and IPv6 literals, zones of 1 and 63 characters", nil},
		{"005-statestore-nodes-memory", "stateStore.nodes beside an authored driver memory without stateStore.cache, so no server is named", []string{CodeSchema}},
		{"005-statestore-nodes-memory-default", "stateStore.nodes beside the default driver memory without stateStore.cache", []string{CodeSchema}},
		{"005-statestore-nodes-accepted", "stateStore.nodes beside driver redis with a cache connection, a Node alone included", nil},
		{"005-statestore-nodes-cache-accepted", "stateStore.nodes beside the default driver memory and stateStore.cache, whose server the Nodes share", nil},
		{"005-filter-class", "a cors Policy choosing another Filter class", []string{CodeSchema}},
		{"005-oauth-clients", "oauthClients without a jwt issuer (internal/identity)", []string{CodeSchema}},
		{"005-aggregate-when", "when on an aggregate step, never evaluated; on a sequential step accepted", []string{CodeSchema}},
		{"005-step-path", "literal step paths without the hardening of the client path or with a control byte in the query; escapes and three dots accepted", []string{CodeSchema}},
		{"005-step-target", "step targets that are no dot path; star and escapes accepted", []string{CodeSchema}},
		{"005-step-group", "collection: true with an empty group, which is no group; a named group accepted", []string{CodeSchema}},
		{"005-quota-window", "Consumer quota windows below 1s or not whole seconds; 1s and calendar: month accepted", []string{CodeSchema}},
		{"005-quota-amount", "Consumer quota amounts of zero, with seven decimals and past the integer range; the least and the largest amount accepted", []string{CodeSchema}},
		{"005-route-target", "Routes that nothing answers, that attach an ai.mcp Policy beside something that answers, and that set graphql.supergraph beside another; an ai.mcp Policy alone and a supergraph alone accepted", []string{CodeSchema}},
		{"005-route-protocols", "upstreams of several protocols, an ai Upstream that is not the only entry, and steps to a grpc and a websocket Upstream; one ai Upstream, a grpc split and an ai step accepted", []string{CodeSchema}},
		{"005-match-protocol", "match.grpc without upstreams and on a graphql Upstream, match.graphql beside match.grpc and on a websocket Upstream; gRPC calls to grpc and http Upstreams and operations to graphql and http ones accepted; a Route that nothing answers has that one finding", []string{CodeSchema}},
		{"005-provider-bedrock-base-url", "a bedrock AIProvider with an API key and no baseUrl, which names no AWS Region; with a baseUrl and with sigv4 accepted", []string{CodeSchema}},
		{"005-provider-credentials-dialect", "credentials.sigv4 on every dialect but bedrock, and credentials.oauth2 on bedrock; the other pairs accepted", []string{CodeSchema}},
		{"005-provider-allowed-betas", "allowedBetas on every dialect whose requests have no beta values, and entries that are empty or hold a comma, a space or a control byte; anthropic, bedrock and openai values and an empty set accepted", []string{CodeSchema}},
		{"005-provider-token-estimate", "tokenEstimate ratios of zero, of the provider and of a model; one just above zero and the default accepted", []string{CodeSchema}},
		{"005-provider-server-tools", "prices of server tools that the usage of a dialect never reports; web_search on openai and both on anthropic accepted", []string{CodeSchema}},
		{"005-policy-provider-dialects", "an embedding provider of dialect anthropic and bedrock, and a moderation provider of any dialect but openai and mistral; the others accepted", []string{CodeSchema}},
		{"005-tool-method", "ai.mcp tool methods that the target Route does not list, letter case included, that are no HTTP method, and none for a Route that lists none or several; the only method of a Route, a listed one and any on a Route without methods accepted", []string{CodeSchema}},
		{"005-tool-captures", "an inputSchema whose root names no property for a capture of the path, letter case included, or does not require it, one finding for each capture; one that names and requires all, and any for a Route without captures, accepted", []string{CodeSchema}},
		{"005-semantic-ttl", "a cache.semantic whose ttl is zero; the shortest one accepted", []string{CodeSchema}},
		{"005-tool-body-schema", "inputSchemaFrom with a body schema whose root is no object, that has a property named like a capture, or whose x-mcp-header annotations MCP forbids; another property, no body schema and an inputSchema of the tool's own accepted", []string{CodeSchema}},
		{"034-output-cap", "AIModels without limits.maxOutputTokens that an openai surface, authored or by default, serves with a candidate of dialect anthropic, one finding for each Upstream and model; one with the cap, one behind the native surface and one without such a candidate accepted", []string{CodeOutputCap}},
		{"055-native-dialects", "an AIModel of two dialects behind the native surface; one dialect of two accounts, and two dialects behind the openai surface, accepted", []string{CodeDialects}},
		{"056-cost-currencies", "strategy cost over prices in two currencies, one finding; an unpriced candidate beside one currency, and another strategy, accepted", []string{CodeCurrency}},
		{"057-upstream-auth", "auth.upstream-oauth2 and auth.upstream-sigv4 Policies on an ai Upstream; on an http Upstream accepted", []string{CodeCredentialHeader}},
		{"057-credential-headers", "headers and transform.request entries on an ai Upstream that name a credential header, in any letter case; other names, query parameters and body fields, and the same Policies on an http Upstream, accepted", []string{CodeCredentialHeader}},
		{"058-provider-base-url", "baseUrl values that are no https URL, an ollama server's and an authored empty one included, and those with user information, which the message leaves out, a query or a fragment, empty ones included; the default of a dialect, https in any letter case and escapes in the path accepted", []string{CodeProviderURL}},
		{"059-candidate-regions", "candidates whose AIProvider names no region or one outside allowedRegions, compared byte for byte, and an empty set, which allows none; a model without allowedRegions accepted", []string{CodeRegion}},
		{"059-policy-regions", "embedding and moderation providers outside allowedRegions, of the Policies of a Route that reaches the model and of the Gateway; on a Route that excludes or replaces the Gateway's, or that reaches no such model, accepted", []string{CodeRegion}},
		{"060-tool-routes", "ai.mcp tools whose Route a request cannot match on its host, path and method, or that neither http or grpc Upstreams, nor a composition, nor a fixed GraphQL operation answer; a template path, a composition and a fixed operation to a graphql Upstream and to a supergraph accepted", []string{CodeToolRoute}},
		{"060-tool-listeners", "ai.mcp tools whose Route is not on every listener of the MCP Route; a Route on every listener, on both, and a Policy that no Route attaches accepted", []string{CodeToolRoute}},
		{"060-tool-listeners-devices", "an ai.mcp tool whose Route lists every listener that takes HTTP requests, beside an mqtt one, which an MCP Route without listeners is not on", nil},
		{"060-tool-hosts", "ai.mcp tools whose Route names, as its first host without a wildcard, one outside the hostnames of a listener of the MCP Route; a host that a hostname or a wildcard of the listener covers, in any letter case and with a trailing dot, and any host of a listener without hostnames accepted", []string{CodeToolRoute}},
		{"062-subgraphs", "a subgraph mapped to an http Upstream, a supergraph without subgraphs and subgraphs without a supergraph", []string{CodeSupergraph}},
		{"005-graphql-operation", "a fixed operation on a composition, a redirect, an ai.mcp Policy and an http Upstream; to a graphql Upstream and to a supergraph accepted", []string{CodeSchema}},
		{"005-graphql-operation-target", "targets of fixed operations that are no dot path, to a graphql Upstream, to a supergraph and on a Route that no operation goes to; a star and an empty target, which is none, accepted", []string{CodeSchema}},
		{"005-pinned-file", "pinned files that are absolute, empty, end in a slash or hold a backslash, an empty, a . or a .. segment, of a supergraph, a descriptor set and trusted documents; paths below the root, a segment that starts with two dots and an image accepted", []string{CodeSchema}},
		{"005-upstream-http-version", "httpVersion on a grpc and a websocket Upstream, h2c beside tls and http3 without it; auto everywhere, h2c in cleartext and http3 with tls accepted", []string{CodeSchema}},
		{"005-upstream-protocol-fields", "fields of another protocol, claims without mode multiplex, a zero writeTimeout and a path on a grpc check; each field on its own protocol and a default elsewhere accepted", []string{CodeSchema}},
		{"005-websocket-subprotocols", "subprotocols without mode multiplex, by default and by name, one that is empty or no token, and that of the shared connection; tokens of any other name in mode multiplex and an empty set in mode direct accepted", []string{CodeSchema}},
		{"005-messaging-protocol", "messaging on an Upstream of every protocol that is no message broker, whose content is then no finding of its own; on kafka, nats and mqtt accepted", []string{CodeSchema}},
		{"005-broker-client", "what the clients of brokers do themselves: discovery, loadBalancing, healthCheck, the weight of an Endpoint, maxConnections, maxPendingRequests and, on kafka alone, retries.retryOn, each with another value than its default, and no endpoints; the defaults, retryOn on nats and the rest of retries and circuitBreaker accepted", []string{CodeSchema}},
		{"005-message-options", "fields of messaging that the protocol has no use for, stream beside acks none and a maxValueBytes of 0; each field on its protocol and the defaults on every one accepted", []string{CodeSchema}},
		{"005-message-topic", "topics that the protocol does not know as one, an authored empty one included, and Upstreams without a topic that a Route publishes to, at the first such Route; names of the broker, a topicExpression and an Upstream without a topic that no Route publishes to accepted", []string{CodeSchema}},
		{"005-message-headers", "header names that are no token, longer than 256 bytes, written by the Node itself or equal but for letter case, and 65 of them; 64 and a name of 256 bytes accepted", []string{CodeSchema}},
		{"005-broker-credentials", "ways to sign in that the protocol does not have, a password for kafka without a mechanism and a mechanism elsewhere; the ways of each protocol accepted", []string{CodeSchema}},
		{"005-broker-extensions", "17 SASL extensions of a sign-in at Kafka, names that are no letters, an empty one and auth included, and values that are empty, longer than 1,024 bytes or with a byte that the protocol does not carry; 16 of them, a name that is auth in another letter case, a value of 1,024 bytes, one with a tab and a line break, an empty map, and any on nats and mqtt, where oauth2 is the finding, accepted", []string{CodeSchema}},
		{"005-broker-routes", "upstreams of several protocols, mirrors of messages and to a broker, a step, match.grpc, a fixed operation and a subgraph to a broker; a split over two Upstreams of one protocol and match.graphql accepted", []string{CodeSchema, CodeSupergraph}},
		{"009-source-upstream", "event sources that read from an Upstream that is not there or from a Policy, and that send dead letters to one that is not there", []string{CodeReference}},
		{"005-source-name", "an event source with the name of a listener, one that no Route names, and one that only a Route without match.topic names, which is the finding of that Route; one that a Route with match.topic names accepted", []string{CodeSchema}},
		{"005-source-upstream", "an event source that reads from an http Upstream, whose other fields are then no finding of their own; from a kafka one accepted", []string{CodeSchema}},
		{"005-source-fields", "fields of an event source that its protocol has no use for, a nats source without a stream, names of groups and streams that the protocol does not have and a maxFetchBytes of 0; each field on its protocol and the defaults on every one accepted", []string{CodeSchema}},
		{"005-source-topics", "topics that the protocol does not know as a topic, a subject or a topic filter, and entries that are for one message, the later one for each; apart ones, the topics of the broker beside a wildcard included, accepted", []string{CodeSchema}},
		{"005-source-groups", "two sources that read a topic of one cluster as one group, by one Endpoint of several in another letter case, two with one durable consumer, whatever their subjects, and two whose topic filters are for one message; another topic, group, stream, broker or user accepted", []string{CodeSchema}},
		{"005-source-fetch", "kafka sources that fetch more than a quarter of an authored maxBufferedBytes, at the one that passes it; those before it, and a nats source, accepted", []string{CodeSchema}},
		{"005-source-fetch-default", "nine kafka sources with the default maxFetchBytes beside the default maxBufferedBytes", []string{CodeSchema}},
		{"005-source-poison", "onPoison.upstream beside pause and skip, to an http Upstream, to one without a topic, to one with acks none, and to a topic that the source reads at the same broker, by name, subject and topic filter; another topic, broker or protocol and a topicExpression accepted", []string{CodeSchema}},
		{"009-event-source", "eventSources that name no event source of the Gateway, with the nearest name as hint, and a listener there and an event source in listeners, each with the field that names it; the form of a topic whose separator nothing tells is then no finding", []string{CodeReference}},
		{"005-topic-places", "eventSources beside listeners and without match.topic, a listener of HTTP on a Route with match.topic and one of devices on any other; a Route on one listener of devices and one on all of them accepted", []string{CodeSchema}},
		{"005-topic-nowhere", "Routes with match.topic without eventSources where no listener takes messages, which are equal and yet no finding of RZ-CFG-023, since they are on nothing", []string{CodeSchema}},
		{"005-requests-nowhere", "a Route for requests where every listener takes messages", []string{CodeSchema}},
		{"005-requests-no-listener", "a Route for requests and one for the messages of devices on a Gateway that has event sources and no listener", []string{CodeSchema}},
		{"005-topics-only", "a Gateway without listeners whose Routes take the messages of its event sources alone", nil},
		{"005-topic-criteria", "each criterion beside match.topic that no message meets, whose own form is then no finding, and header criteria that the Router cannot compile; headers and when accepted", []string{CodeSchema}},
		{"005-topic-form", "topics that are empty, whose braces are no names of their own, with a name twice or levels behind {name...}, and those that no topic of Kafka, subject of NATS or topic of MQTT can have, or no path", []string{CodeSchema}},
		{"005-topic-separators", "event sources of one Route whose levels have different separators, which leaves the Route out of RZ-CFG-023; kafka and nats together accepted", []string{CodeSchema}},
		{"005-topic-upstreams", "what a message cannot go to or nobody reads the answer of: ai, grpc, graphql and websocket Upstreams, steps to others than http ones, a redirect, a fixed operation and a supergraph", []string{CodeSchema}},
		{"005-topic-accepted", "topics with literals, names, {name...}, empty levels of MQTT and words of any language, up to the longest topic of Kafka, from every kind of place to http, kafka, nats and mqtt Upstreams and to a composition, with mirrors", nil},
		{"023-topics", "topics that are equal but for their names on a common event source or listener; {name...}, another header, other places and a listener that is not for messages accepted", []string{CodeDuplicateMatch, CodeSchema}},
		{"060-tool-messages", "an ai.mcp tool whose Route takes messages, which is its only finding whatever else the tool says; an MCP Route on every listener serves its tools on those for requests alone, so a tool on all of these is accepted beside a listener of devices", []string{CodeToolRoute}},
		{"037-broker-cleartext", "credentials without tls to a private address, to an IPv4-mapped one, to a name, localhost. and a name below localhost included, to the unspecified address, to one of several Endpoints that is no loopback address, and of an Upstream without a topic; every form of a loopback address, tls, and no credentials accepted", []string{CodeCleartext}},
		{"005-redirect-status", "redirect statuses 303, 304 and 306, which the schema bound 301 to 308 admits; 308 accepted", []string{CodeSchema}},
		{"005-redirect-host", "redirect hosts that are no URL authority: port 0, user information, a bare IPv6 address, a path, empty", []string{CodeSchema}},
		{"005-redirect-path", "redirect paths and prefixes with ? or #, without a leading /, empty, with a dot segment in any spelling or a backslash", []string{CodeSchema}},
		{"005-redirect-prefix", "redirect prefix on Routes whose match.path is exact, a template or absent; on a prefix Route accepted", []string{CodeSchema}},
		{"005-redirect-accepted", "scheme, a bracketed IPv6 host with a port, an IPv4 host, prefix with trailing slashes, query drop, escapes in path, and the defaults", nil},
		{"005-mirrors", "mirrors beside composition and beside redirect, of a Route to an ai and to a websocket Upstream, and to an Upstream of another protocol than upstreams; beside upstreams of http, of grpc, transcoded calls and requests included, and of graphql accepted, with percent 0, maxInFlight 1 and the primary's own Upstream; a Route whose upstreams speak several protocols has that one finding", []string{CodeSchema}},
		{"009-mirror-upstream", "a mirror upstream naming no Upstream, with the nearest name as hint, and one naming a Policy", []string{CodeReference}},
		{"021-image-digest", "Plugin images without a full lower-case @sha256 digest; pinned images accepted", []string{CodePlugin}},
		{"012-plugin-secret-literal", "a literal in a configSchema secret field; references in secret and key fields accepted; a key declaration its algorithm cannot honor; a secret marker that is not true", []string{CodeLiteral, CodePlugin}},
		{"021-proxy-wasm-config", "a configSchema of abi proxy-wasm with a key field, and with x-ruralz-raw beside another property, on a field that is no string and on a nested one; x-ruralz-raw under abi ruralz.plugin.v1; a secret field and a raw one that is secret under abi proxy-wasm accepted", []string{CodePlugin}},
		{"005-plugin-root-id", "a rootId under abi ruralz.plugin.v1, whatever it holds, one finding each; under abi proxy-wasm one of more than 256 bytes in fewer characters, and ones with a tab, a DEL and a control character beyond ASCII; words, spaces, quotes, other letters and 256 bytes accepted", []string{CodeSchema}},
		{"052-proxy-wasm-pools", "filters of abi proxy-wasm: no larger pool share for state.read, and a pool of its own for every Policy, whose configs are equal", []string{CodeReservation}},
		{"052-plugin-pools", "a Plugin limits.memoryBytes above its pool share; pools whose warm minimums pass the cap, shared configs counted once", []string{CodeReservation}},
		{"052-plugin-pools-accepted", "Plugins of one image digest and limits, under two references, share a pool across their Policies: five pools of 400Mi within the 2 GiB cap", nil},
		{"031-steps", "more steps than an authored maxCompositionSteps", []string{CodeSteps}},
		{"031-steps-default", "more steps than the default maxCompositionSteps 16", []string{CodeSteps}},
		{"031-steps-materialized", "limits without maxCompositionSteps: the materialized default, no related location", []string{CodeSteps}},
		{"032-exceed", "explicit maxBodyBytes values above maxResponseBodyBytes", []string{CodeStepBodies}},
		{"032-no-share", "explicit maxBodyBytes values that leave no default share", []string{CodeStepBodies}},
		{"032-accepted", "explicit values that leave each other step a share", nil},
		{"023-identical", "two Routes with identical criteria on every listener", []string{CodeDuplicateMatch}},
		{"023-normalized", "criteria equal after host and path normalization", []string{CodeDuplicateMatch}},
		{"023-other-listener", "identical criteria on disjoint listeners are accepted", nil},
		{"023-shared-listener", "identical criteria sharing one listener", []string{CodeDuplicateMatch}},
		{"023-particular", "Routes for a service and for one method of it, and on one path for any operation, for a type, for one operation of that type and for one of any type, are accepted", nil},
		{"041-api-key-to-token-url", "a Consumer API key secret also sent to a tokenUrl", []string{CodeDestination}},
		{"041-env-key", "an env secret whose ignored key differs", []string{CodeDestination}},
		{"041-file-member", "a whole file and one of its keys with two destinations", []string{CodeDestination}},
		{"041-file-path", "one file spelled with a different path", []string{CodeDestination}},
		{"041-two-token-urls", "one clientSecret sent to two token origins", []string{CodeDestination}},
		{"041-subject-token-to-token-url", "a token-exchange subjectToken that is also a clientSecret of another token origin", []string{CodeDestination}},
		{"041-service-account-key-to-token-url", "a serviceAccountKey, kept on the Node, that is also a clientSecret sent to a token origin", []string{CodeDestination}},
		{"041-google-sources", "one subjectToken at one Security Token Service origin spelled twice, one serviceAccountKey in two Policies, metadata-server without a secret", nil},
		{"041-accepted", "one origin spelled twice, the State Store URL twice, distinct keys of one file", nil},
		{"041-signing-key-to-token-url", "an auth.jwt-sign signing key, which binds as local, also sent to a tokenUrl", []string{CodeDestination}},
		{"041-signing-key-local", "one auth.jwt-sign signing key in two Policies, local in both", nil},
		{"041-session-token-two-upstream-sets", "one auth.upstream-sigv4 sessionToken in two Policies that sign for different Upstreams", []string{CodeDestination}},
		{"041-session-token-to-token-url", "an auth.upstream-sigv4 sessionToken that is also a clientSecret sent to a token origin", []string{CodeDestination}},
		{"041-session-token-upstreams", "one sessionToken signing for two Upstreams through one Policy, a secretAccessKey local in two Policies, a sessionToken of a Policy no Upstream attaches", nil},
		{"041-provider-keys", "one API key for two providers, one session token for two AWS Regions, and an OAuth2 client secret that is another provider's API key", []string{CodeDestination}},
		{"041-provider-accepted", "one API key for a dialect's own base URL spelled twice, one serviceAccountKey for two token endpoints and one secretAccessKey for two Regions, which never leave the Node", nil},
		{"035-basic-username", "a basic username declared by two Consumers (internal/identity)", []string{"RZ-CFG-035"}},
		{"036-iterations", "basic iterations below 600,000 (internal/identity)", []string{"RZ-CFG-036"}},
	}
	v := newValidator(t, withCEL(t))
	seen := map[string]bool{}
	for _, tc := range tests {
		seen[tc.name] = true
		t.Run(tc.name, func(t *testing.T) {
			dir := filepath.Join("testdata", "fixtures", tc.name)
			b, files := loadDirs(t, baseDir, dir)
			_, ds := stageH(t, v, b, files, 2)
			if tc.codes == nil && len(ds) > 0 {
				t.Errorf("%s: want no diagnostics, got:\n%s", tc.req, diagText(t, ds))
			}
			if tc.codes != nil && len(ds) == 0 {
				t.Errorf("%s: want %v, got no diagnostics", tc.req, tc.codes)
			}
			for _, d := range ds {
				if !slices.Contains(tc.codes, d.Code) {
					t.Errorf("%s: code %s, want only %v", tc.req, d.Code, tc.codes)
				}
			}
			golden(t, filepath.Join(dir, "want.txt"), diagText(t, ds))
		})
	}
	entries, err := os.ReadDir(filepath.Join("testdata", "fixtures"))
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range entries {
		if !seen[e.Name()] {
			t.Errorf("fixture %s has no test case", e.Name())
		}
	}
}
