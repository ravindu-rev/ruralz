// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

// Package checks is the table of offline Policy checks: the config rules
// of each Policy type that the schema cannot state, which stage H of the
// configuration pipeline runs in ruralz, ruralz-control and ruralzd
// (docs/architecture/02-configuration-model.md "Semantic validation").
// Each binary passes Table() to the pipeline (pipeline.Options.Checks), so
// internal/config never imports internal/filter and the three binaries
// give identical offline diagnostics for the same Bundle.
//
// Table() links into all three binaries, so it imports no package that
// links a module cmd/ruralz must not link
// (docs/engineering/01-tech-stack-and-libraries.md "Dependency graph"). A
// type's check lives in its Filter package unless that package links such
// a module; then it lives in a check package beside the Filter, which the
// Filter's Build imports for the same rules: the auth.jwt Filter links
// jwx, so its check is internal/filter/auth/jwt/check, the authz.geoip
// Filter links maxminddb-golang, so its check is
// internal/filter/authz/geoip/check, and the authz.opa Filter links OPA's
// evaluator, so its check, which links OPA's ast package alone, is
// internal/filter/authz/opa/check, beside which the authz.cedar check
// lives in internal/filter/authz/cedar/check. Each ai.* Filter reaches the
// State Store, a provider or other Routes, so its check is the check
// package beside it, such as internal/filter/ai/tokenbudget/check
// (docs/engineering/02-repository-layout-and-conventions.md "Package
// layers"). Engines() is the table of the policy engines' offline sides
// beside it (pipeline.Options.Engines), and Pinned() that of the hooks for
// content pinned by digest (pipeline.Options.Pinned), which brings the
// planner of GraphQL operations, with the modules it links, into each binary.
package checks

import (
	"github.com/ravindu-rev/ruralz/internal/config/hub"
	guardrailcheck "github.com/ravindu-rev/ruralz/internal/filter/ai/guardrail/check"
	mcpcheck "github.com/ravindu-rev/ruralz/internal/filter/ai/mcp/check"
	semanticcachecheck "github.com/ravindu-rev/ruralz/internal/filter/ai/semanticcache/check"
	tokenbudgetcheck "github.com/ravindu-rev/ruralz/internal/filter/ai/tokenbudget/check"
	"github.com/ravindu-rev/ruralz/internal/filter/auth/apikey"
	jwtcheck "github.com/ravindu-rev/ruralz/internal/filter/auth/jwt/check"
	"github.com/ravindu-rev/ruralz/internal/filter/auth/jwtsign"
	"github.com/ravindu-rev/ruralz/internal/filter/auth/upstreamoauth2"
	sigv4check "github.com/ravindu-rev/ruralz/internal/filter/auth/upstreamsigv4/check"
	cedarcheck "github.com/ravindu-rev/ruralz/internal/filter/authz/cedar/check"
	authzcel "github.com/ravindu-rev/ruralz/internal/filter/authz/cel"
	geoipcheck "github.com/ravindu-rev/ruralz/internal/filter/authz/geoip/check"
	"github.com/ravindu-rev/ruralz/internal/filter/authz/ip"
	opacheck "github.com/ravindu-rev/ruralz/internal/filter/authz/opa/check"
	"github.com/ravindu-rev/ruralz/internal/filter/cors"
	"github.com/ravindu-rev/ruralz/internal/filter/header"
	"github.com/ravindu-rev/ruralz/internal/filter/ratelimit"
	"github.com/ravindu-rev/ruralz/internal/filter/transform/request"
	"github.com/ravindu-rev/ruralz/internal/filter/transform/response"
	graphqlcheck "github.com/ravindu-rev/ruralz/internal/filter/validation/graphql/check"
	"github.com/ravindu-rev/ruralz/internal/filter/validation/jsonschema"
	"github.com/ravindu-rev/ruralz/pkg/config/v1alpha1"
)

// Table returns a new map holding the offline check of every Policy type
// whose config rules the configuration model registers beyond the schema,
// served or not, in foundation pack section 10 row order:
//
//   - auth.jwt: issuers and their audiences, and a challenge that clients can
//     use (RZ-CFG-005), an https jwksUrl (RZ-CFG-037);
//   - auth.api-key: a config.header that can carry keys (RZ-CFG-005);
//   - auth.jwt-sign: dot paths and target, target only beside claims
//     (RZ-CFG-005);
//   - authz.cel: a non-empty rule (RZ-CFG-005);
//   - authz.opa: a query that is a Rego reference into data, and the
//     presence rules of module, bundle, data and readsBody (RZ-CFG-005);
//   - authz.cedar: the presence rules of policies, bundle, entities and
//     readsBody (RZ-CFG-005);
//   - authz.ip: CIDR or address entries, not both lists empty (RZ-CFG-005);
//   - authz.geoip: not both lists empty (RZ-CFG-005);
//   - ratelimit: at most 8 limits[] entries with distinct requests and
//     window, whole-millisecond windows, burst and perNodeCeiling ranges
//     (RZ-CFG-005);
//   - validation.json-schema: a schema the Node compiles (RZ-CFG-005);
//   - validation.graphql: limits of at least 1, and maxAliases of at least 0
//     (RZ-CFG-005);
//   - cors: origins, tokens and the credentials wildcards (RZ-CFG-005);
//   - headers, transform.request and transform.response: names, values,
//     paths, patterns and the entry limit (RZ-CFG-005);
//   - auth.upstream-oauth2: an https tokenUrl (RZ-CFG-037), the fields
//     each grantType takes and requires, an audience neither beside scopes
//     nor under token-exchange without serviceAccount, and a positive
//     timeout (RZ-CFG-005);
//   - auth.upstream-sigv4: a region that is one host name label, and the
//     fields each credentials source takes and requires (RZ-CFG-005);
//   - ai.token-budget: at most 8 limits[] entries with distinct units and
//     windows, amounts a budget can count and whole-second windows
//     (RZ-CFG-005);
//   - ai.semantic-cache: a positive embedding.timeout (RZ-CFG-005);
//   - ai.guardrail: RE2 patterns of at most 1 KiB, no empty phrase, a
//     positive moderation timeout, and no action redact beside a
//     moderation (RZ-CFG-005);
//   - ai.mcp: serialized origins, tool schemas the Node compiles with a
//     root of type object, and the x-mcp-header annotations MCP allows
//     (RZ-CFG-005).
//
// The other types have no check: auth.basic is validated by the schema
// alone, auth.mtls's subjects rules are the schema's (stage F), a quota
// config is the schema's and its consumerQuota a cross-resource rule of
// stage H (RZ-CFG-009), a cache config holds only CEL, which stage J
// compiles, and a plugin config's rules are its Plugin's configSchema,
// which stage H checks with ConfigSchemas and stage J with the
// configSchema's CEL rules. Each call returns a fresh map, so a caller may
// keep or change its copy.
func Table() hub.Checks {
	return hub.Checks{
		v1alpha1.PolicyTypeAuthJWT:              jwtcheck.Check,
		v1alpha1.PolicyTypeAuthAPIKey:           apikey.Check,
		v1alpha1.PolicyTypeAuthJWTSign:          jwtsign.Check,
		v1alpha1.PolicyTypeAuthzCEL:             authzcel.Check,
		v1alpha1.PolicyTypeAuthzOPA:             opacheck.Check,
		v1alpha1.PolicyTypeAuthzCedar:           cedarcheck.Check,
		v1alpha1.PolicyTypeAuthzIP:              ip.Check,
		v1alpha1.PolicyTypeAuthzGeoIP:           geoipcheck.Check,
		v1alpha1.PolicyTypeRateLimit:            ratelimit.Check,
		v1alpha1.PolicyTypeValidationJSONSchema: jsonschema.Check,
		v1alpha1.PolicyTypeValidationGraphQL:    graphqlcheck.Check,
		v1alpha1.PolicyTypeCORS:                 cors.Check,
		v1alpha1.PolicyTypeHeaders:              header.Check,
		v1alpha1.PolicyTypeTransformRequest:     request.Check,
		v1alpha1.PolicyTypeTransformResponse:    response.Check,
		v1alpha1.PolicyTypeAuthUpstreamOAuth2:   upstreamoauth2.Check,
		v1alpha1.PolicyTypeAuthUpstreamSigV4:    sigv4check.Check,
		v1alpha1.PolicyTypeAITokenBudget:        tokenbudgetcheck.Check,
		v1alpha1.PolicyTypeAISemanticCache:      semanticcachecheck.Check,
		v1alpha1.PolicyTypeAIGuardrail:          guardrailcheck.Check,
		v1alpha1.PolicyTypeAIMCP:                mcpcheck.Check,
	}
}

// ConfigSchemas returns the compiler of Plugin configSchemas that every
// binary passes to the pipeline beside Table (pipeline.Options.
// ConfigSchemas): the rules of validation.json-schema's schemas.
func ConfigSchemas() hub.ConfigSchemas { return jsonschema.ConfigSchemas{} }

// Engines returns the offline side of each policy engine type, authz.opa
// and authz.cedar, which every binary passes to the pipeline beside Table:
// stage I asks them which inline policies read the request body, stage J
// compiles inline policies and the online stage policy artifacts
// (docs/architecture/08-security-and-identity.md "OPA and Cedar schemas").
// Each call returns new Engines.
func Engines() hub.Engines {
	return hub.Engines{
		v1alpha1.PolicyTypeAuthzOPA:   opacheck.New(),
		v1alpha1.PolicyTypeAuthzCedar: cedarcheck.New(),
	}
}
