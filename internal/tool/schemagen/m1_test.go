// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"encoding/json"
	"maps"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"slices"
	"strings"
	"testing"
)

// committed decodes the committed file of a view; TestCommittedSchemaIsCurrent
// proves it equals the generator's output.
func committed(t *testing.T, v view) map[string]any {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(schemaDir, outputs()[v]))
	if err != nil {
		t.Fatal(err)
	}
	return decode(t, data)
}

// definitions returns the $defs of a decoded view.
func definitions(t *testing.T, doc map[string]any) map[string]any {
	t.Helper()
	defs, ok := doc["$defs"].(map[string]any)
	if !ok {
		t.Fatal("no $defs")
	}
	return defs
}

// propertyKeyword collects keyword from every property of every definition,
// keyed "Definition.property", and from the values of every typed map,
// keyed "Definition.property.*".
func propertyKeyword(t *testing.T, doc map[string]any, keyword string) map[string]any {
	t.Helper()
	out := map[string]any{}
	for name, d := range definitions(t, doc) {
		props, _ := d.(map[string]any)["properties"].(map[string]any)
		for p, ps := range props {
			if v, ok := ps.(map[string]any)[keyword]; ok {
				out[name+"."+p] = v
			}
			// The values of a typed map have keywords of their own.
			values, _ := ps.(map[string]any)["additionalProperties"].(map[string]any)
			if v, ok := values[keyword]; ok {
				out[name+"."+p+".*"] = v
			}
		}
	}
	return out
}

// TestDefaults pins every schema default of the rendered view: the M0 set
// plus the M1 markers, which are the State Store timeout, the request
// limits, the auth.api-key header, the trace sampling ratio
// (OQ-observability-1 (a)) and the static Upstream defaults of
// docs/architecture/09-traffic-management-and-resilience.md "Deadlines",
// the connectTimeout, tls.handshakeTimeout, healthCheck.stallTimeout and
// healthCheck.pingTimeout bounds among them. retryOn and failureWhen stay
// runtime rules and have none, and the breaker guards are fixed values,
// not fields.
func TestDefaults(t *testing.T) {
	want := map[string]string{ //nolint:gosec // Schema defaults, among them a header name, not credentials.
		"AIGuardrailConfig.action":                           `"block"`,
		"AIGuardrailConfig.streaming":                        `"incremental"`,
		"AIModelSpec.captureContent":                         `false`,
		"AIModelSpec.contentPolicyFallback":                  `false`,
		"AISemanticCacheConfig.chargeHits":                   `false`,
		"ActiveHealthCheck.healthyThreshold":                 `2`,
		"ActiveHealthCheck.interval":                         `"10s"`,
		"ActiveHealthCheck.path":                             `"/"`,
		"ActiveHealthCheck.timeout":                          `"2s"`,
		"ActiveHealthCheck.unhealthyThreshold":               `3`,
		"Admin.port":                                         `9901`,
		"AuthAPIKeyConfig.header":                            `"x-api-key"`,
		"AuthUpstreamOAuth2Config.grantType":                 `"client-credentials"`,
		"AuthUpstreamOAuth2Config.subjectTokenType":          `"urn:ietf:params:oauth:token-type:jwt"`,
		"AuthUpstreamOAuth2Config.timeout":                   `"2s"`,
		"AuthUpstreamSigV4Config.payload":                    `"signed"`,
		"BasicCredential.iterations":                         `600000`,
		"CircuitBreaker.consecutiveFailures":                 `5`,
		"CircuitBreaker.maxConnections":                      `1024`,
		"CircuitBreaker.maxPendingRequests":                  `256`,
		"CircuitBreaker.openDuration":                        `"30s"`,
		"CompositionStep.collection":                         `false`,
		"CompositionStep.optional":                           `false`,
		"Endpoint.weight":                                    `1`,
		"EventSource.attempts":                               `5`,
		"EventSource.maxFetchBytes":                          `16777216`,
		"EventSource.maxInFlight":                            `1`,
		"EventSource.start":                                  `"latest"`,
		"GuardrailModeration.timeout":                        `"2s"`,
		"HealthCheck.pingTimeout":                            `"5s"`,
		"HealthCheck.stallTimeout":                           `"1s"`,
		"Limits.maxBufferedBytes":                            `536870912`,
		"Limits.maxChunkBytes":                               `1048576`,
		"Limits.maxCompositionSteps":                         `16`,
		"Limits.maxLongLivedPercent":                         `50`,
		"Limits.maxPluginMemoryBytes":                        `2147483648`,
		"Limits.maxRequestBodyBytes":                         `10485760`,
		"Limits.maxRequestHeaderBytes":                       `65536`,
		"Limits.maxResponseBodyBytes":                        `10485760`,
		"Listener.proxyProtocol":                             `false`,
		"ListenerMQTT.maxConnections":                        `10000`,
		"ListenerMQTT.maxKeepAlive":                          `"30m0s"`,
		"ListenerMQTT.receiveMaximum":                        `16`,
		"ListenerTLS.minVersion":                             `"1.3"`,
		"LoadBalancing.algorithm":                            `"least-request"`,
		"Messaging.acks":                                     `"all"`,
		"Messaging.compression":                              `"none"`,
		"Messaging.maxValueBytes":                            `1048576`,
		"Messaging.partitioner":                              `"key-hash"`,
		"Messaging.retain":                                   `false`,
		"MessagingOAuth2.grantType":                          `"client-credentials"`,
		"MessagingOAuth2.subjectTokenType":                   `"urn:ietf:params:oauth:token-type:jwt"`,
		"MessagingOAuth2.timeout":                            `"2s"`,
		"PassiveHealthCheck.consecutiveErrors":               `5`,
		"PassiveHealthCheck.ejectionTime":                    `"30s"`,
		"PluginLimits.memoryBytes":                           `16777216`,
		"PluginLimits.timeout":                               `"5ms"`,
		"PolicySpec.overridable":                             `true`,
		"PromptCache.mode":                                   `"passthrough"`,
		"QuotaConfig.cost":                                   `"1"`,
		"QuotaConfig.key":                                    `"consumer.name"`,
		"RateLimitConfig.cost":                               `"1"`,
		"RateLimitConfig.localOnly":                          `false`,
		"RateLimitConfig.responseHeaders":                    `"ietf"`,
		"Retries.attempts":                                   `1`,
		"RetryBackoff.base":                                  `"25ms"`,
		"RetryBackoff.max":                                   `"250ms"`,
		"RetryBudget.min":                                    `3`,
		"RetryBudget.percent":                                `20`,
		"RouteMirror.maxInFlight":                            `1000`,
		"RouteMirror.percent":                                `100`,
		"RouteRedirect.query":                                `"keep"`,
		"RouteRedirect.status":                               `302`,
		"RouteUpstream.weight":                               `1`,
		"SemanticEmbedding.timeout":                          `"2s"`,
		"StateStore.driver":                                  `"memory"`,
		"StateStore.timeout":                                 `"50ms"`,
		"StateStore.topology":                                `"standalone"`,
		"StateStoreCache.topology":                           `"standalone"`,
		"Telemetry.traceSampling":                            `0.01`,
		"TokenEstimate.ratio":                                `"1.0"`,
		"TransformRequestConfig.contentType":                 `"application/json"`,
		"TransformResponseConfig.contentType":                `"application/json"`,
		"UpstreamGraphQL.subscriptions":                      `"websocket"`,
		"UpstreamSpec.connectTimeout":                        `"1s"`,
		"UpstreamSpec.httpVersion":                           `"auto"`,
		"UpstreamTLS.handshakeTimeout":                       `"2s"`,
		"UpstreamWebSocket.compression":                      `false`,
		"UpstreamWebSocket.mode":                             `"direct"`,
		"UpstreamWebSocket.writeTimeout":                     `"30s"`,
		"ValidationGraphQLConfig.automaticPersistedQueries":  `true`,
		"ValidationGraphQLConfig.defaultListSize":            `10`,
		"ValidationGraphQLConfig.introspection":              `true`,
		"ValidationGraphQLConfig.keepAlive":                  `"15s"`,
		"ValidationGraphQLConfig.maxAliases":                 `30`,
		"ValidationGraphQLConfig.maxComplexity":              `5000`,
		"ValidationGraphQLConfig.maxDepth":                   `12`,
		"ValidationGraphQLConfig.maxFields":                  `1000`,
		"ValidationGraphQLConfig.maxSessionOperations":       `20`,
		"ValidationGraphQLConfig.sessionOperationsPerSecond": `10`,
	}
	for _, v := range []view{rendered, authoring} {
		got := map[string]string{}
		for k, dv := range propertyKeyword(t, committed(t, v), "default") {
			b, err := json.Marshal(dv)
			if err != nil {
				t.Fatal(err)
			}
			got[k] = string(b)
		}
		for _, k := range slices.Sorted(maps.Keys(want)) {
			if got[k] != want[k] {
				t.Errorf("%s view: default of %s = %q, want %s", v, k, got[k], want[k])
			}
		}
		for _, k := range slices.Sorted(maps.Keys(got)) {
			if _, ok := want[k]; !ok {
				t.Errorf("%s view: unexpected default %s = %s", v, k, got[k])
			}
		}
		// Context-derived and CEL defaults are runtime rules, never schema
		// defaults (docs/architecture/09-traffic-management-and-resilience.md
		// "Deadlines").
		for _, runtime := range []string{"Retries.retryOn", "CircuitBreaker.failureWhen", "Retries.perTryTimeout", "RouteSpec.timeout", "UpstreamSpec.timeout", "PolicySpec.stateStoreTimeout"} {
			if _, ok := got[runtime]; ok {
				t.Errorf("%s view: %s is a runtime rule, not a schema default", v, runtime)
			}
		}
	}
}

// TestDefaultsValidate checks every default against its own property schema
// in the committed rendered view (every default validates), so
// materialization never produces an invalid document.
func TestDefaultsValidate(t *testing.T) {
	doc := committed(t, rendered)
	defs := definitions(t, doc)
	resolve := func(s map[string]any) map[string]any {
		if r, ok := s["$ref"].(string); ok {
			d, ok := defs[strings.TrimPrefix(r, defsPrefix)].(map[string]any)
			if !ok {
				t.Fatalf("unresolved %s", r)
			}
			merged := maps.Clone(d)
			maps.Copy(merged, s)
			return merged
		}
		return s
	}
	for _, name := range slices.Sorted(maps.Keys(defs)) {
		props, _ := defs[name].(map[string]any)["properties"].(map[string]any)
		for _, p := range slices.Sorted(maps.Keys(props)) {
			ps := props[p].(map[string]any)
			dv, ok := ps["default"]
			if !ok {
				continue
			}
			if err := validateScalar(resolve(ps), dv); err != nil {
				t.Errorf("%s.%s default %v: %v", name, p, dv, err)
			}
		}
	}
}

// validateScalar is a small draft 2020-12 check of the scalar keywords the
// generator emits: type, enum, pattern, minimum, maximum and anyOf.
func validateScalar(s map[string]any, v any) error {
	if branches, ok := s["anyOf"].([]any); ok {
		var errs []string
		for _, b := range branches {
			err := validateScalar(b.(map[string]any), v)
			if err == nil {
				return nil
			}
			errs = append(errs, err.Error())
		}
		return &schemaError{"no anyOf branch matches: " + strings.Join(errs, "; ")}
	}
	switch s["type"] {
	case "integer":
		n, ok := v.(float64)
		if !ok || n != float64(int64(n)) {
			return &schemaError{"not an integer"}
		}
	case "number":
		if _, ok := v.(float64); !ok {
			return &schemaError{"not a number"}
		}
	case "boolean":
		if _, ok := v.(bool); !ok {
			return &schemaError{"not a boolean"}
		}
	case "string":
		str, ok := v.(string)
		if !ok {
			return &schemaError{"not a string"}
		}
		if p, ok := s["pattern"].(string); ok && !regexp.MustCompile(p).MatchString(str) {
			return &schemaError{"does not match " + p}
		}
	default:
	}
	if enum, ok := s["enum"].([]any); ok && !slices.Contains(enum, v) {
		return &schemaError{"not in the enum"}
	}
	if n, ok := v.(float64); ok {
		if lo, ok := s["minimum"].(float64); ok && n < lo {
			return &schemaError{"below the minimum"}
		}
		if hi, ok := s["maximum"].(float64); ok && n > hi {
			return &schemaError{"above the maximum"}
		}
	}
	return nil
}

type schemaError struct{ msg string }

func (e *schemaError) Error() string { return e.msg }

// TestImpactClasses pins every x-ruralz-impact annotation: the M0 markers,
// the classes of Gateway, Upstream, Consumer and AIProvider fields,
// overridable as a security change, and security on every secret field and
// on the oauth2 tokenUrl, the secret's destination (SEC "Secrets" rule 7).
func TestImpactClasses(t *testing.T) {
	want := map[string]string{
		"AICredentials.apiKey":                              "security",
		"AICredentials.oauth2":                              "security",
		"AICredentials.sigv4":                               "security",
		"AIGuardrailConfig.action":                          "ai,security",
		"AIGuardrailConfig.allow":                           "ai,security",
		"AIGuardrailConfig.detectors":                       "ai,security",
		"AIGuardrailConfig.streaming":                       "ai",
		"AIMCPConfig.allowOrigins":                          "security",
		"AIMCPConfig.tools":                                 "ai,routing",
		"AIModelSpec.allowedRegions":                        "ai,security",
		"AIModelSpec.candidates":                            "ai",
		"AIModelSpec.captureContent":                        "ai,security",
		"AIModelSpec.contentPolicyFallback":                 "ai",
		"AIProviderSpec.allowedBetas":                       "ai,security",
		"AIProviderSpec.baseUrl":                            "ai,security",
		"AIProviderSpec.credentials":                        "ai,security",
		"AIProviderSpec.tokenEstimate":                      "ai",
		"AISemanticCacheConfig.chargeHits":                  "ai",
		"AISemanticCacheConfig.embedding":                   "ai,security",
		"AISigV4.roleArn":                                   "security",
		"AISigV4.secretAccessKey":                           "security",
		"AISigV4.sessionToken":                              "security",
		"AISigV4.source":                                    "security",
		"APIKey.secretRef":                                  "security",
		"AuthJWTSignConfig.signingKey":                      "security",
		"AuthMTLSConfig.caCertificate":                      "security",
		"AuthMTLSConfig.crl":                                "security",
		"AuthUpstreamOAuth2Config.clientSecret":             "security",
		"AuthUpstreamOAuth2Config.grantType":                "security",
		"AuthUpstreamOAuth2Config.serviceAccount":           "security",
		"AuthUpstreamOAuth2Config.serviceAccountKey":        "security",
		"AuthUpstreamOAuth2Config.subjectToken":             "security",
		"AuthUpstreamOAuth2Config.tokenUrl":                 "security",
		"AuthUpstreamOAuth2Config.workloadIdentityProvider": "security",
		"AuthUpstreamSigV4Config.credentials":               "security",
		"AuthUpstreamSigV4Config.roleArn":                   "security",
		"AuthUpstreamSigV4Config.secretAccessKey":           "security",
		"AuthUpstreamSigV4Config.sessionToken":              "security",
		"AuthzCedarConfig.bundle":                           "security",
		"AuthzOPAConfig.bundle":                             "security",
		"Certificate.certificate":                           "security",
		"Certificate.privateKey":                            "security",
		"ConsumerSpec.credentials":                          "security",
		"ConsumerSpec.quotas":                               "traffic",
		"ConsumerSpec.tags":                                 "metadata",
		"ConsumerSpec.tier":                                 "traffic",
		"EventPoison.action":                                "routing",
		"EventPoison.upstream":                              "routing",
		"EventSource.attempts":                              "traffic",
		"EventSource.maxFetchBytes":                         "traffic",
		"EventSource.maxInFlight":                           "traffic",
		"EventSource.onPoison":                              "routing",
		"GatewaySpec.admin":                                 "security",
		"GatewaySpec.eventSources":                          "routing",
		"GatewaySpec.limits":                                "traffic",
		"GatewaySpec.listeners":                             "routing",
		"GatewaySpec.stateStore":                            "traffic",
		"GatewaySpec.telemetry":                             "metadata",
		"GatewaySpec.trustedProxies":                        "security",
		"Listener.mqtt":                                     "security,traffic",
		"Listener.proxyProtocol":                            "security",
		"Listener.tls":                                      "security",
		"ListenerMQTT.authentication":                       "security",
		"ListenerMQTT.maxConnections":                       "traffic",
		"ListenerMQTT.maxKeepAlive":                         "traffic",
		"ListenerMQTT.receiveMaximum":                       "traffic",
		"Messaging.acks":                                    "traffic",
		"Messaging.compression":                             "traffic",
		"Messaging.credentials":                             "security",
		"Messaging.maxValueBytes":                           "traffic",
		"Messaging.partitioner":                             "traffic",
		"Messaging.stream":                                  "routing",
		"Messaging.topicExpression":                         "routing",
		"MessagingBasicCredentials.mechanism":               "security",
		"MessagingBasicCredentials.password":                "security",
		"MessagingCredentials.basic":                        "security",
		"MessagingCredentials.jwt":                          "security",
		"MessagingCredentials.nkey":                         "security",
		"MessagingCredentials.oauth2":                       "security",
		"MessagingCredentials.sigv4":                        "security",
		"MessagingCredentials.token":                        "security",
		"MessagingOAuth2.clientSecret":                      "security",
		"MessagingOAuth2.extensions":                        "security",
		"MessagingOAuth2.grantType":                         "security",
		"MessagingOAuth2.serviceAccount":                    "security",
		"MessagingOAuth2.serviceAccountKey":                 "security",
		"MessagingOAuth2.subjectToken":                      "security",
		"MessagingOAuth2.tokenUrl":                          "security",
		"MessagingOAuth2.workloadIdentityProvider":          "security",
		"OTLP.tls":                                 "security",
		"OTLPTLS.caCertificate":                    "security",
		"OTLPTLS.clientCertificate":                "security",
		"OTLPTLS.clientKey":                        "security",
		"PinnedContent.digest":                     "security",
		"PinnedContent.file":                       "security",
		"PinnedContent.image":                      "security",
		"PluginSpec.capabilities":                  "plugin,security",
		"PluginSpec.image":                         "plugin,security",
		"PolicySpec.overridable":                   "security",
		"RouteSpec.composition":                    "routing",
		"RouteSpec.eventSources":                   "routing",
		"RouteSpec.graphql":                        "routing",
		"RouteSpec.match":                          "routing",
		"RouteSpec.mirrors":                        "routing,traffic",
		"RouteSpec.redirect":                       "routing",
		"RouteSpec.timeout":                        "traffic",
		"RouteSpec.upstreams":                      "routing",
		"StateStore.tls":                           "security",
		"StateStore.url":                           "security",
		"StateStoreCache.tls":                      "security",
		"StateStoreCache.url":                      "security",
		"StateStoreTLS.caCertificate":              "security",
		"StateStoreTLS.clientCertificate":          "security",
		"StateStoreTLS.clientKey":                  "security",
		"UpstreamSpec.ai":                          "ai",
		"UpstreamSpec.circuitBreaker":              "traffic",
		"UpstreamSpec.connectTimeout":              "traffic",
		"UpstreamSpec.discovery":                   "routing",
		"UpstreamSpec.endpoints":                   "routing",
		"UpstreamSpec.graphql":                     "traffic",
		"UpstreamSpec.grpc":                        "routing",
		"UpstreamSpec.healthCheck":                 "traffic",
		"UpstreamSpec.httpVersion":                 "traffic",
		"UpstreamSpec.loadBalancing":               "traffic",
		"UpstreamSpec.retries":                     "traffic",
		"UpstreamSpec.timeout":                     "traffic",
		"UpstreamSpec.tls":                         "security",
		"UpstreamSpec.websocket":                   "traffic",
		"UpstreamTLS.caCertificate":                "security",
		"UpstreamTLS.clientCertificate":            "security",
		"UpstreamTLS.clientKey":                    "security",
		"UpstreamWebSocket.claims":                 "security",
		"ValidationGraphQLConfig.introspection":    "security",
		"ValidationGraphQLConfig.trustedDocuments": "security",
	}
	got := map[string]string{}
	for k, v := range propertyKeyword(t, committed(t, rendered), "x-ruralz-impact") {
		var classes []string
		for _, c := range v.([]any) {
			classes = append(classes, c.(string))
		}
		got[k] = strings.Join(classes, ",")
	}
	if !maps.Equal(got, want) {
		for _, k := range slices.Sorted(maps.Keys(want)) {
			if got[k] != want[k] {
				t.Errorf("impact of %s = %q, want %q", k, got[k], want[k])
			}
		}
		for _, k := range slices.Sorted(maps.Keys(got)) {
			if _, ok := want[k]; !ok {
				t.Errorf("unexpected impact on %s: %s", k, got[k])
			}
		}
	}
	// Policy attachment impact is derived from the referenced type, so
	// spec.policies carries no marker.
	for _, k := range []string{"GatewaySpec.policies", "RouteSpec.policies", "UpstreamSpec.policies", "RouteSpec.excludePolicies"} {
		if _, ok := got[k]; ok {
			t.Errorf("%s must not carry an impact marker", k)
		}
	}
}

// TestSecretFieldsCarrySecurity checks SEC "Secrets" rule 7 on the
// committed schema: every x-ruralz-secret property lists the security
// impact class.
func TestSecretFieldsCarrySecurity(t *testing.T) {
	doc := committed(t, rendered)
	impact := propertyKeyword(t, doc, "x-ruralz-impact")
	secrets := propertyKeyword(t, doc, "x-ruralz-secret")
	if len(secrets) < 12 {
		t.Fatalf("found %d secret fields, want at least 12", len(secrets))
	}
	for k := range secrets {
		classes, _ := impact[k].([]any)
		if !slices.Contains(classes, any("security")) {
			t.Errorf("secret field %s lacks the security impact class", k)
		}
	}
}

// releasedLevels are what each released schema level of ruralz/v1alpha1
// added: fields as "Definition.property", enum values as
// "Definition=value". 0.2.0 shipped level 1, 0.3.0 level 2 and 0.4.0 level 3.
// What 0.1.0 shipped is level 0 and carries no level. When a release ships a
// new level, what it adds joins the table.
func releasedLevels() [][]string {
	return [][]string{
		{ // 1
			"AuthJWTSignConfig.algorithm", "AuthJWTSignConfig.claims", "AuthJWTSignConfig.keyId",
			"AuthJWTSignConfig.paths", "AuthJWTSignConfig.signingKey", "AuthJWTSignConfig.target",
			"AuthUpstreamOAuth2Config.audience", "AuthUpstreamOAuth2Config.grantType",
			"AuthUpstreamOAuth2Config.serviceAccount", "AuthUpstreamOAuth2Config.serviceAccountKey",
			"AuthUpstreamOAuth2Config.subjectToken", "AuthUpstreamOAuth2Config.subjectTokenType",
			"AuthUpstreamOAuth2Config.workloadIdentityProvider",
			"AuthUpstreamSigV4Config.accessKeyId", "AuthUpstreamSigV4Config.credentials",
			"AuthUpstreamSigV4Config.roleArn", "AuthUpstreamSigV4Config.secretAccessKey",
			"AuthUpstreamSigV4Config.sessionToken", "AuthUpstreamSigV4Config.webIdentityTokenFile",
			"AuthzCedarConfig.bundle", "AuthzCedarConfig.entities", "AuthzCedarConfig.policies",
			"AuthzCedarConfig.readsBody", "AuthzOPAConfig.bundle", "AuthzOPAConfig.data",
			"AuthzOPAConfig.module", "AuthzOPAConfig.query", "AuthzOPAConfig.readsBody",
			"CedarEntity.attrs", "CedarEntity.parents", "CedarEntity.uid", "CedarEntityUID.id",
			"CedarEntityUID.type", "ClusterRollout.gates", "GateThreshold.max", "GateThreshold.min",
			"PrometheusQuery.query", "RolloutGate.interval", "RolloutGate.name",
			"RolloutGate.prometheus", "RolloutGate.threshold", "RouteMirror.maxInFlight",
			"RouteMirror.percent", "RouteMirror.upstream", "RouteRedirect.host",
			"RouteRedirect.locationExpression", "RouteRedirect.path", "RouteRedirect.prefix",
			"RouteRedirect.query", "RouteRedirect.scheme", "RouteRedirect.status", "RouteSpec.mirrors",
			"RouteSpec.redirect",
			"PolicyType=auth.jwt-sign",
		},
		{ // 2
			"AICredentials.oauth2", "AICredentials.sigv4", "AIGuardrailConfig.action",
			"AIGuardrailConfig.allow", "AIGuardrailConfig.detectors", "AIGuardrailConfig.streaming",
			"AIMCPConfig.allowOrigins", "AIMCPConfig.instructions", "AIMCPConfig.serverName",
			"AIMCPConfig.tools", "AIModelLimits.maxAttempts", "AIModelSpec.allowedRegions",
			"AIModelSpec.captureContent", "AIModelSpec.contentPolicyFallback",
			"AIProviderSpec.allowedBetas", "AIProviderSpec.tokenEstimate",
			"AISemanticCacheConfig.chargeHits", "AISemanticCacheConfig.embedding",
			"AISigV4.accessKeyId", "AISigV4.region", "AISigV4.roleArn", "AISigV4.secretAccessKey",
			"AISigV4.sessionToken", "AISigV4.source", "AISigV4.webIdentityTokenFile",
			"AITokenBudgetConfig.key", "AITokenBudgetConfig.limits", "ActiveHealthCheck.service",
			"GraphQLOperation.document", "GraphQLOperation.target", "GraphQLOperation.variables",
			"GuardrailDetector.denyList", "GuardrailDetector.moderation", "GuardrailDetector.name",
			"GuardrailDetector.pattern", "GuardrailModeration.model", "GuardrailModeration.provider",
			"GuardrailModeration.timeout", "Limits.maxChunkBytes", "Limits.maxLongLivedPercent",
			"Listener.http3AdvertisedPort", "LongPromptPrice.aboveTokens",
			"LongPromptPrice.cacheWriteInputPerMillionTokens",
			"LongPromptPrice.cachedInputPerMillionTokens",
			"LongPromptPrice.extendedCacheWriteInputPerMillionTokens",
			"LongPromptPrice.inputPerMillionTokens", "LongPromptPrice.outputPerMillionTokens",
			"MCPTool.description", "MCPTool.inputSchema", "MCPTool.inputSchemaFrom", "MCPTool.method",
			"MCPTool.name", "MCPTool.outputSchema", "MCPTool.route",
			"ModelPrice.cacheWriteInputPerMillionTokens",
			"ModelPrice.extendedCacheWriteInputPerMillionTokens", "ModelPrice.longPrompt",
			"ModelTokenEstimate.model", "ModelTokenEstimate.ratio", "PinnedContent.digest",
			"PinnedContent.file", "PinnedContent.image", "Pricing.serverTools", "Quota.amount",
			"Quota.currency", "RouteGraphQL.operation", "RouteGraphQL.subgraphs",
			"RouteGraphQL.supergraph", "RouteSpec.graphql", "RouteSubgraph.name",
			"RouteSubgraph.upstream", "SemanticEmbedding.dimensions", "SemanticEmbedding.model",
			"SemanticEmbedding.provider", "SemanticEmbedding.timeout",
			"ServerToolPrice.perThousandCalls", "ServerToolPrice.tool", "TokenBudgetLimit.amount",
			"TokenBudgetLimit.calendar", "TokenBudgetLimit.currency", "TokenBudgetLimit.tokens",
			"TokenBudgetLimit.window", "TokenEstimate.models", "TokenEstimate.ratio",
			"UpstreamGRPC.descriptors", "UpstreamGraphQL.subscriptions", "UpstreamSpec.graphql",
			"UpstreamSpec.grpc", "UpstreamSpec.httpVersion", "UpstreamSpec.websocket",
			"UpstreamWebSocket.claims", "UpstreamWebSocket.compression", "UpstreamWebSocket.mode",
			"UpstreamWebSocket.writeTimeout", "ValidationGraphQLConfig.automaticPersistedQueries",
			"ValidationGraphQLConfig.defaultListSize", "ValidationGraphQLConfig.introspection",
			"ValidationGraphQLConfig.maxAliases", "ValidationGraphQLConfig.maxComplexity",
			"ValidationGraphQLConfig.maxDepth", "ValidationGraphQLConfig.maxFields",
			"ValidationGraphQLConfig.maxSessionOperations",
			"ValidationGraphQLConfig.sessionOperationsPerSecond",
			"ValidationGraphQLConfig.trustedDocuments",
			"PolicyType=ai.mcp", "PolicyType=validation.graphql", "QuotaUnit=currency",
		},
		{ // 3
			"AuthJWTConfig.challenge", "JWTChallenge.resourceMetadata", "JWTChallenge.scopes",
			"StateStore.nodes", "UpstreamWebSocket.subprotocols", "ValidationGraphQLConfig.keepAlive",
		},
	}
}

// schemaLevels returns the schema level of every field, enum value and CEL
// variable of a view that carries one, named as in releasedLevels; a variable
// is "Definition.field{variable}".
func schemaLevels(t *testing.T, doc map[string]any) map[string]any {
	t.Helper()
	out := propertyKeyword(t, doc, "x-ruralz-since")
	for name, d := range definitions(t, doc) {
		values, _ := d.(map[string]any)["x-ruralz-since-values"].(map[string]any)
		for value, level := range values {
			out[name+"="+value] = level
		}
	}
	for field, v := range propertyKeyword(t, doc, "x-ruralz-since-variables") {
		for variable, level := range v.(map[string]any) {
			out[field+"{"+variable+"}"] = level
		}
	}
	return out
}

// TestSchemaLevels checks the schema levels of both apiVersions
// (docs/architecture/02-configuration-model.md "Schema keywords that drive
// tooling" and "Version skew"): a field, an enum value or a CEL variable a release
// shipped keeps the level it shipped at, level 0 being no keyword at all, also where
// another type embeds the one that has it; every one added since carries the level
// after the released ones, which the next release ships, so the served level, the
// highest one, is that level; both versions give a level to the same additions; and no
// field is deprecated, the lifecycle table being empty. ruralz/v1beta1 shipped with
// 0.5.0, whose fields are its level 0.
func TestSchemaLevels(t *testing.T) {
	added := map[string][]string{}
	for _, c := range []struct {
		version  version
		released [][]string
	}{
		{v1alpha1Version(), releasedLevels()},
		{v1beta1Version(), nil},
	} {
		want := map[string]int{}
		for i, names := range c.released {
			for _, n := range names {
				want[n] = i + 1
				if field, ok := strings.CutPrefix(n, "AuthUpstreamOAuth2Config."); ok {
					want["MessagingOAuth2."+field] = i + 1 // It embeds the fields.
				}
			}
		}
		next := len(c.released) + 1
		for _, v := range []view{authoring, rendered} {
			out, err := generate(versionInput(t, c.version), v)
			if err != nil {
				t.Fatal(err)
			}
			got := schemaLevels(t, decode(t, out))
			var since []string
			for _, name := range slices.Sorted(maps.Keys(got)) {
				level, released := want[name]
				if !released {
					level = next
					since = append(since, name)
				}
				if n, ok := got[name].(float64); !ok || int(n) != level {
					t.Errorf("%s, %s view: %s has the schema level %v, want %d (released: %t)", c.version.name, v, name, got[name], level, released)
				}
			}
			for _, name := range slices.Sorted(maps.Keys(want)) {
				if _, ok := got[name]; !ok {
					t.Errorf("%s, %s view: %s, released at level %d, carries no level", c.version.name, v, name, want[name])
				}
			}
			if strings.Contains(string(out), `"deprecated"`) {
				t.Errorf("%s, %s view marks a deprecated field; the lifecycle table is empty", c.version.name, v)
			}
			if first, ok := added[v.String()]; !ok {
				added[v.String()] = since
			} else if !slices.Equal(first, since) {
				t.Errorf("%s view: ruralz/v1alpha1 added %q since its last released level, and %s %q", v, first, c.version.apiVersion, since)
			}
		}
	}
}

// TestRefsResolve checks that every $ref of both views names a definition.
func TestRefsResolve(t *testing.T) {
	for _, v := range []view{authoring, rendered} {
		doc := committed(t, v)
		defs := definitions(t, doc)
		var walk func(n any, path string)
		walk = func(n any, path string) {
			switch x := n.(type) {
			case map[string]any:
				if r, ok := x["$ref"].(string); ok {
					if _, ok := defs[strings.TrimPrefix(r, defsPrefix)]; !ok || !strings.HasPrefix(r, defsPrefix) {
						t.Errorf("%s view: %s: unresolved $ref %s", v, path, r)
					}
				}
				for k, c := range x {
					walk(c, path+"/"+k)
				}
			case []any:
				for _, c := range x {
					walk(c, path)
				}
			default:
			}
		}
		walk(doc, "#")
	}
}

// TestM1Fields checks the shape of the fields M1 adds.
func TestM1Fields(t *testing.T) {
	s := committed(t, rendered)
	cases := []struct {
		name string
		path []string
		want string
	}{
		// The Response Cache's own State Store connection.
		{"stateStore.cache", []string{"$defs", "StateStore", "properties", "cache", "$ref"}, `"#/$defs/StateStoreCache"`},
		{"cache url required", []string{"$defs", "StateStoreCache", "required"}, `["url"]`},
		{"cache url secret", []string{"$defs", "StateStoreCache", "properties", "url", "x-ruralz-secret"}, `true`},
		{"cache closed", []string{"$defs", "StateStoreCache", "additionalProperties"}, `false`},
		// The sentinel topology and stateStore.tls: CA, client certificate
		// and key, as secret references, without sni.
		{"sentinel topology", []string{"$defs", "StateStoreTopology", "enum"}, `["standalone","cluster","sentinel"]`},
		{"stateStore.tls", []string{"$defs", "StateStore", "properties", "tls", "$ref"}, `"#/$defs/StateStoreTLS"`},
		{"stateStore.cache.tls", []string{"$defs", "StateStoreCache", "properties", "tls", "$ref"}, `"#/$defs/StateStoreTLS"`},
		{"stateStore.tls closed", []string{"$defs", "StateStoreTLS", "additionalProperties"}, `false`},
		{"stateStore.tls CA", []string{"$defs", "StateStoreTLS", "properties", "caCertificate", "x-ruralz-secret"}, `true`},
		{"stateStore.tls certificate", []string{"$defs", "StateStoreTLS", "properties", "clientCertificate", "x-ruralz-secret"}, `true`},
		{"stateStore.tls key", []string{"$defs", "StateStoreTLS", "properties", "clientKey", "x-ruralz-secret"}, `true`},
		// OQ-observability-2 (a): otlp.tls with the Upstream tls fields sni,
		// caCertificate, clientCertificate and clientKey, without
		// handshakeTimeout.
		{"otlp.tls", []string{"$defs", "OTLP", "properties", "tls", "$ref"}, `"#/$defs/OTLPTLS"`},
		{"otlp.tls closed", []string{"$defs", "OTLPTLS", "additionalProperties"}, `false`},
		{"otlp.tls CA", []string{"$defs", "OTLPTLS", "properties", "caCertificate", "x-ruralz-secret"}, `true`},
		{"otlp.tls sni", []string{"$defs", "OTLPTLS", "properties", "sni", "type"}, `"string"`},
		// The endpoint pattern.
		{"otlp.endpoint", []string{"$defs", "OTLP", "properties", "endpoint", "pattern"}, `"^https?://[^/?#@\\s]+/?$"`},
		// The Upstream connection bounds: Duration fields with their
		// schema defaults (docs/architecture/09-traffic-management-and-resilience.md
		// "Deadlines").
		{"connectTimeout", []string{"$defs", "UpstreamSpec", "properties", "connectTimeout", "$ref"}, `"#/$defs/Duration"`},
		{"tls.handshakeTimeout", []string{"$defs", "UpstreamTLS", "properties", "handshakeTimeout", "$ref"}, `"#/$defs/Duration"`},
		{"healthCheck.stallTimeout", []string{"$defs", "HealthCheck", "properties", "stallTimeout", "$ref"}, `"#/$defs/Duration"`},
		{"healthCheck.pingTimeout", []string{"$defs", "HealthCheck", "properties", "pingTimeout", "$ref"}, `"#/$defs/Duration"`},
		// ratelimit config.localOnly: local buckets alone decide.
		{"localOnly", []string{"$defs", "RateLimitConfig", "properties", "localOnly", "type"}, `"boolean"`},
		// validation.json-schema config.schema, inline draft 2020-12.
		{"schema ref", []string{"$defs", "ValidationJSONSchemaConfig", "properties", "schema", "$ref"}, `"#/$defs/JSONSchemaDocument"`},
		{"schema required", []string{"$defs", "ValidationJSONSchemaConfig", "required"}, `["schema"]`},
		{"schema object or boolean", []string{"$defs", "JSONSchemaDocument", "type"}, `["object","boolean"]`},
		// Headers add and remove.
		{"request add", []string{"$defs", "HeaderRequestOps", "properties", "add", "x-ruralz-list"}, `{"type":"atomic"}`},
		{"request add items", []string{"$defs", "HeaderRequestOps", "properties", "add", "items"}, `{"$ref":"#/$defs/HeaderRequestSet"}`},
		{"request remove", []string{"$defs", "HeaderRequestOps", "properties", "remove", "x-ruralz-list"}, `{"type":"set"}`},
		{"request remove items", []string{"$defs", "HeaderRequestOps", "properties", "remove", "items"}, `{"type":"string"}`},
		{"response add", []string{"$defs", "HeaderResponseOps", "properties", "add", "items"}, `{"$ref":"#/$defs/HeaderResponseSet"}`},
		{"response remove", []string{"$defs", "HeaderResponseOps", "properties", "remove", "x-ruralz-list"}, `{"type":"set"}`},
		{"set stays a map", []string{"$defs", "HeaderRequestOps", "properties", "set", "x-ruralz-list"}, `{"key":"name","type":"map"}`},
		// Replace without path rewrites the raw body.
		{"replace required", []string{"$defs", "Replace", "required"}, `["pattern"]`},
	}
	for _, c := range cases {
		got, err := json.Marshal(dig(t, s, c.path...))
		if err != nil {
			t.Fatal(err)
		}
		if string(got) != c.want {
			t.Errorf("%s: %v = %s, want %s", c.name, c.path, got, c.want)
		}
	}
}

// TestPolicyConfigClosure checks the config closure rule: a config whose
// fields the configuration model registers in full is closed, and one with
// feature-authored fields still unregistered stays open.
func TestPolicyConfigClosure(t *testing.T) {
	defs := definitions(t, committed(t, rendered))
	open := map[string]bool{
		"AuthJWTConfig":              true, // issuer fields registered later
		"AuthAPIKeyConfig":           true, // config.query later
		"AuthBasicConfig":            false,
		"AuthMTLSConfig":             false,
		"AuthzCELConfig":             true,
		"AuthzOPAConfig":             false, // every authz.opa field is registered
		"AuthzCedarConfig":           false, // every authz.cedar field is registered
		"CedarEntity":                false,
		"CedarEntityUID":             false,
		"AuthzIPConfig":              false,
		"AuthzGeoIPConfig":           false,
		"RateLimitConfig":            false, // every ratelimit field is registered
		"RateLimit":                  false,
		"QuotaConfig":                false, // every quota field is registered
		"ValidationJSONSchemaConfig": false,
		"ValidationGraphQLConfig":    false, // every validation.graphql field is registered
		"CORSConfig":                 false, // every cors field is registered
		"CacheConfig":                true,
		"HeadersConfig":              false,
		"HeaderRequestOps":           false,
		"HeaderResponseOps":          false,
		"HeaderRequestSet":           false,
		"HeaderResponseSet":          false,
		"TransformRequestConfig":     false,
		"TransformResponseConfig":    false,
		"AuthUpstreamOAuth2Config":   false, // every auth.upstream-oauth2 field is registered
		"AuthUpstreamSigV4Config":    false, // every auth.upstream-sigv4 field is registered
		"AITokenBudgetConfig":        false, // every field of the ai.* configs is registered
		"TokenBudgetLimit":           false,
		"AISemanticCacheConfig":      false,
		"SemanticEmbedding":          false,
		"AIGuardrailConfig":          false,
		"GuardrailDetector":          false,
		"GuardrailModeration":        false,
		"AIMCPConfig":                false,
		"MCPTool":                    false,
	}
	for _, name := range slices.Sorted(maps.Keys(open)) {
		d, ok := defs[name].(map[string]any)
		if !ok {
			t.Errorf("no definition %s", name)
			continue
		}
		_, closed := d["additionalProperties"]
		if closed == open[name] {
			t.Errorf("%s: open = %v, want %v", name, !closed, open[name])
		}
	}
}

// TestAuthoringSubstitution checks that in the authoring view a ${VAR} expression is offered wherever substitution is
// allowed and the value's constraints would reject it, including strings
// constrained by an enum or a pattern; never in ref, CEL or secret fields,
// the whole subtree of a secret value, or the envelope (RZ-CFG-011). The
// rendered view never offers it.
func TestAuthoringSubstitution(t *testing.T) {
	a, r := committed(t, authoring), committed(t, rendered)
	offers := func(n any) bool {
		m, _ := n.(map[string]any)
		branches, _ := m["anyOf"].([]any)
		for _, b := range branches {
			if b.(map[string]any)["$ref"] == defsPrefix+substDefName {
				return true
			}
		}
		return false
	}
	cases := []struct {
		path []string
		want bool
	}{
		{[]string{"ListenerTLS", "properties", "minVersion"}, true},             // enum
		{[]string{"PolicySpec", "properties", "failureMode"}, true},             // enum
		{[]string{"StateStore", "properties", "timeout"}, true},                 // Duration pattern
		{[]string{"OTLP", "properties", "endpoint"}, true},                      // field pattern
		{[]string{"APIKey", "properties", "hash"}, true},                        // field pattern
		{[]string{"PluginSpec", "properties", "phases", "items"}, true},         // enum list items
		{[]string{"Telemetry", "properties", "traceSampling"}, true},            // number
		{[]string{"Limits", "properties", "maxRequestBodyBytes"}, true},         // ByteSize
		{[]string{"Listener", "properties", "name"}, false},                     // unconstrained string
		{[]string{"SecretRef", "properties", "provider"}, false},                // inside a secret value
		{[]string{"StateStoreCache", "properties", "url"}, false},               // secret
		{[]string{"ObjectMeta", "properties", "name"}, false},                   // envelope
		{[]string{"RouteUpstream", "properties", "name"}, false},                // ref
		{[]string{"RouteMatch", "properties", "when"}, false},                   // CEL
		{[]string{"ValidationJSONSchemaConfig", "properties", "schema"}, false}, // whole document
		// The config dispatch discriminator permits substitution (only the
		// envelope, ref, secret and CEL fields forbid it), so the authoring
		// view accepts type: ${T}; such a Policy matches no if/then branch
		// and its config is checked in the rendered view only, after
		// substitution (TestSubstitutedPolicyType).
		{[]string{"PolicySpec", "properties", "type"}, true},
	}
	for _, c := range cases {
		path := append([]string{"$defs"}, c.path...)
		if got := offers(dig(t, a, path...)); got != c.want {
			t.Errorf("authoring %v offers substitution = %v, want %v", c.path, got, c.want)
		}
		if offers(dig(t, r, path...)) {
			t.Errorf("rendered %v offers substitution", c.path)
		}
	}
}

// TestFixtureSubstitution runs the substitution rules on the Good fixture.
func TestFixtureSubstitution(t *testing.T) {
	info, err := parseSources([]string{"fixture_test.go"})
	if err != nil {
		t.Fatal(err)
	}
	out, err := generate(fixtureInput(info, reflect.TypeFor[Good]()), authoring)
	if err != nil {
		t.Fatal(err)
	}
	props := dig(t, decode(t, out), "$defs", "GoodSpec", "properties").(map[string]any)
	want := map[string]bool{"a": true, "b": true, "mode": true, "ratio": true, "path": true, "wait": true, "note": false, "target": false, "schema": false}
	for name, offered := range want {
		_, got := props[name].(map[string]any)["anyOf"]
		if got != offered {
			t.Errorf("GoodSpec.%s anyOf = %v, want %v", name, got, offered)
		}
	}
	if d := props["wait"].(map[string]any)["default"]; d != "1m30s" {
		t.Errorf("duration default = %v, want the canonical 1m30s", d)
	}
}

// TestSubstitutedPolicyType pins how a Policy whose spec.type is a ${VAR}
// expression meets the config dispatch: no
// registered Policy type matches the Substitution pattern, so in the
// authoring view such a Policy selects no if/then branch and its config is
// not checked there; the rendered view offers no Substitution, so after
// substitution the type must be a registered one and its config dispatches.
func TestSubstitutedPolicyType(t *testing.T) {
	subst := regexp.MustCompile(substitutionPattern)
	for _, v := range []view{authoring, rendered} {
		doc := committed(t, v)
		enum, _ := dig(t, doc, "$defs", "PolicyType", "enum").([]any)
		var dispatched []any
		allOf, _ := dig(t, doc, "$defs", "PolicySpec", "allOf").([]any)
		for _, b := range allOf {
			// Config dispatch rules only: the requiredIf rule of plugin
			// tests type too but selects no config.
			if _, ok := b.(map[string]any)["if"]; ok && dig(t, b, "then").(map[string]any)["properties"] != nil {
				dispatched = append(dispatched, dig(t, b, "if", "properties", "type", "const"))
			}
		}
		if len(enum) == 0 || !slices.Equal(dispatched, enum) {
			t.Fatalf("view %d: dispatch on %v, want every Policy type %v", v, dispatched, enum)
		}
		for _, typ := range enum {
			if s, _ := typ.(string); subst.MatchString(s) {
				t.Errorf("Policy type %q matches the Substitution pattern", s)
			}
		}
	}
	if typ, err := json.Marshal(dig(t, committed(t, rendered), "$defs", "PolicySpec", "properties", "type")); err != nil || !strings.Contains(string(typ), `"$ref":"#/$defs/PolicyType"`) || strings.Contains(string(typ), "anyOf") {
		t.Errorf("rendered PolicySpec.type = %s, %v; want the plain PolicyType reference", typ, err)
	}
}

// TestImpactKeyword covers the x-ruralz-impact marker syntax.
func TestImpactKeyword(t *testing.T) {
	cases := []struct {
		in   string
		want []string
		err  string
	}{
		{"security", []string{"security"}, ""},
		{"ai,security", []string{"ai", "security"}, ""},
		{"metadata,plugin,routing,traffic", []string{"metadata", "plugin", "routing", "traffic"}, ""},
		{"security,ai", nil, "ascending"},
		{"ai,ai", nil, "ascending"},
		{"cost", nil, "unknown impact class"},
		{"", nil, "unknown impact class"},
	}
	for _, c := range cases {
		got, err := impactKeyword(c.in)
		if c.err != "" {
			if err == nil || !strings.Contains(err.Error(), c.err) {
				t.Errorf("impactKeyword(%q) err = %v, want %q", c.in, err, c.err)
			}
			continue
		}
		if err != nil || !slices.Equal(got, c.want) {
			t.Errorf("impactKeyword(%q) = %v, %v; want %v", c.in, got, err, c.want)
		}
	}
}

// TestCheckDefault covers the default-against-constraint checks.
func TestCheckDefault(t *testing.T) {
	g := &generator{defs: map[string]schema{
		"Code": {"type": "string", "pattern": "^[A-Z]{2}$"},
	}}
	cases := []struct {
		name  string
		value schema
		dv    any
		err   string
	}{
		{"int in range", schema{"minimum": int64(1), "maximum": int64(3)}, int64(2), ""},
		{"int below", schema{"minimum": int64(1)}, int64(0), "minimum"},
		{"int above", schema{"maximum": int64(3)}, int64(4), "maximum"},
		{"float in range", schema{"minimum": int64(0), "maximum": int64(1)}, 0.5, ""},
		{"float above", schema{"maximum": 0.5}, 0.75, "maximum"},
		{"string pattern", schema{"pattern": "^/"}, "/x", ""},
		{"string pattern miss", schema{"pattern": "^/"}, "x", "pattern"},
		{"bad pattern", schema{"pattern": "("}, "x", "pattern"},
		{"min length", schema{"minLength": 2}, "a", "minLength"},
		{"max length counts characters", schema{"maxLength": 2}, "éé", ""},
		{"max length", schema{"maxLength": 2}, "abc", "maxLength"},
		{"ref pattern", schema{"$ref": defsPrefix + "Code"}, "NO", ""},
		{"ref pattern miss", schema{"$ref": defsPrefix + "Code"}, "no", "pattern"},
		{"unknown ref", schema{"$ref": defsPrefix + "Other"}, "x", ""},
		{"bool", schema{"minimum": int64(1)}, true, ""},
	}
	for _, c := range cases {
		err := g.checkDefault(c.value, c.dv)
		if c.err == "" && err != nil {
			t.Errorf("%s: %v", c.name, err)
		}
		if c.err != "" && (err == nil || !strings.Contains(err.Error(), c.err)) {
			t.Errorf("%s: err = %v, want %q", c.name, err, c.err)
		}
	}
}
