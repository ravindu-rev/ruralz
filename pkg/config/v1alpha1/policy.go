// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package v1alpha1

import "encoding/json"

// PolicyType is a registered Policy type (foundation pack section 10).
type PolicyType string

// Policy types. Each has a config type below, marked with its policyType.
const (
	// PolicyTypeAuthJWT validates JWTs, OpenID Connect and OAuth2 tokens.
	PolicyTypeAuthJWT PolicyType = "auth.jwt"
	// PolicyTypeAuthAPIKey matches API keys against Consumer apiKeys by hash.
	PolicyTypeAuthAPIKey PolicyType = "auth.api-key" //nolint:gosec // A Policy type name, not a credential.
	// PolicyTypeAuthBasic checks Authorization: Basic against Consumer credentials.
	PolicyTypeAuthBasic PolicyType = "auth.basic"
	// PolicyTypeAuthMTLS authenticates client certificates.
	PolicyTypeAuthMTLS PolicyType = "auth.mtls"
	// PolicyTypeAuthJWTSign signs JWTs into the buffered Upstream response with a key the Node holds.
	PolicyTypeAuthJWTSign PolicyType = "auth.jwt-sign"
	// PolicyTypeAuthzCEL authorizes with a CEL rule.
	PolicyTypeAuthzCEL PolicyType = "authz.cel"
	// PolicyTypeAuthzOPA authorizes with OPA.
	PolicyTypeAuthzOPA PolicyType = "authz.opa"
	// PolicyTypeAuthzCedar authorizes with Cedar.
	PolicyTypeAuthzCedar PolicyType = "authz.cedar"
	// PolicyTypeAuthzIP allows or denies by client address.
	PolicyTypeAuthzIP PolicyType = "authz.ip"
	// PolicyTypeAuthzGeoIP allows or denies by client country.
	PolicyTypeAuthzGeoIP PolicyType = "authz.geoip"
	// PolicyTypeRateLimit is a Rate Limit.
	PolicyTypeRateLimit PolicyType = "ratelimit"
	// PolicyTypeQuota enforces a Consumer quota in requests.
	PolicyTypeQuota PolicyType = "quota"
	// PolicyTypeValidationJSONSchema validates request bodies.
	PolicyTypeValidationJSONSchema PolicyType = "validation.json-schema"
	// PolicyTypeValidationGraphQL limits GraphQL operations. Planned (M3: gRPC and GraphQL).
	PolicyTypeValidationGraphQL PolicyType = "validation.graphql"
	// PolicyTypeCORS handles CORS.
	PolicyTypeCORS PolicyType = "cors"
	// PolicyTypeCache is the Response Cache.
	PolicyTypeCache PolicyType = "cache"
	// PolicyTypeHeaders sets request and response headers.
	PolicyTypeHeaders PolicyType = "headers"
	// PolicyTypeTransformRequest transforms the request.
	PolicyTypeTransformRequest PolicyType = "transform.request"
	// PolicyTypeTransformResponse transforms the response.
	PolicyTypeTransformResponse PolicyType = "transform.response"
	// PolicyTypeAuthUpstreamOAuth2 obtains upstream OAuth2 tokens by client credentials.
	PolicyTypeAuthUpstreamOAuth2 PolicyType = "auth.upstream-oauth2"
	// PolicyTypeAuthUpstreamSigV4 signs upstream requests with AWS SigV4.
	PolicyTypeAuthUpstreamSigV4 PolicyType = "auth.upstream-sigv4"
	// PolicyTypeAITokenBudget enforces a Token Budget. Planned (M3: AI gateway).
	PolicyTypeAITokenBudget PolicyType = "ai.token-budget"
	// PolicyTypeAISemanticCache is the Semantic Cache. Planned (M3: AI gateway).
	PolicyTypeAISemanticCache PolicyType = "ai.semantic-cache"
	// PolicyTypeAIGuardrail runs guardrail hooks. Planned (M3: AI gateway).
	PolicyTypeAIGuardrail PolicyType = "ai.guardrail"
	// PolicyTypeAIMCP serves existing Routes as the tools of an MCP Server. Planned (M3: AI gateway).
	PolicyTypeAIMCP PolicyType = "ai.mcp"
	// PolicyTypePlugin runs a WASM Plugin.
	PolicyTypePlugin PolicyType = "plugin"
)

// FailureMode is what a Policy does when it cannot decide.
type FailureMode string

// Failure modes.
const (
	// FailureModeOpen skips the Policy.
	FailureModeOpen FailureMode = "open"
	// FailureModeClosed rejects the request or ends the stream.
	FailureModeClosed FailureMode = "closed"
)

// FilterClass is a position within a Phase.
type FilterClass string

// Filter classes.
const (
	// FilterClassCORS runs cors Policies.
	FilterClassCORS FilterClass = "cors"
	// FilterClassAuth runs authentication.
	FilterClassAuth FilterClass = "auth"
	// FilterClassAuthz runs authorization.
	FilterClassAuthz FilterClass = "authz"
	// FilterClassAdmission runs Rate Limits, Quotas and Token Budgets.
	FilterClassAdmission FilterClass = "admission"
	// FilterClassValidation runs validation and guardrails.
	FilterClassValidation FilterClass = "validation"
	// FilterClassCache runs the Response Cache and Semantic Cache.
	FilterClassCache FilterClass = "cache"
	// FilterClassUpstreamAuth runs upstream authentication.
	FilterClassUpstreamAuth FilterClass = "upstream-auth"
	// FilterClassTransform runs headers and transform Policies.
	FilterClassTransform FilterClass = "transform"
	// FilterClassCustom runs Plugins without another class.
	FilterClassCustom FilterClass = "custom"
)

// PolicySpec is the spec of a Policy. type plugin without plugin is
// RZ-CFG-005.
// +ruralz:requiredIf=plugin,type=plugin
type PolicySpec struct {
	// Type is the registered Policy type; it selects the config schema.
	// +ruralz:required
	Type PolicyType `json:"type"`
	// Slot is the precedence key; default from the type registry.
	Slot string `json:"slot,omitempty"`
	// Overridable, when false on a Gateway Policy, forbids Route replace or exclude.
	// +ruralz:default=true
	// +ruralz:impact=security
	Overridable *bool `json:"overridable,omitempty"`
	// FailureMode is open or closed; default from the type registry. Security types allow closed only (RZ-CFG-029).
	FailureMode *FailureMode `json:"failureMode,omitempty"`
	// StateStoreTimeout bounds State Store calls; default Gateway spec.stateStore.timeout.
	StateStoreTimeout *Duration `json:"stateStoreTimeout,omitempty"`
	// When skips the Policy when false.
	// +ruralz:cel=request,source,route,consumer,auth,now,response,ai:bool
	When string `json:"when,omitempty"`
	// Plugin is the metadata.name of a Plugin; required when type is plugin.
	// +ruralz:ref=Plugin
	Plugin string `json:"plugin,omitempty"`
	// FilterClass places the Policy in the Filter Chain; default the type registry's class, custom for plugin. Only a plugin Policy may choose its class; any other type may only restate its registry class (RZ-CFG-005).
	FilterClass *FilterClass `json:"filterClass,omitempty"`
	// Config is validated by the schema registered for type.
	// +ruralz:required
	Config json.RawMessage `json:"config"`
}
