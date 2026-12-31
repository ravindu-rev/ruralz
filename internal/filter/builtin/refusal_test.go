// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package builtin

import (
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/ravindu-rev/ruralz/internal/config/diag"
	"github.com/ravindu-rev/ruralz/pkg/config/v1alpha1"
)

// The tests of this file hold every Build refusal under an offline code
// to a validation finding on the same config
// (docs/architecture/02-configuration-model.md "Semantic validation"): a
// Bundle that ruralz bundle validate passes is never refused at
// activation, under an offline code, by a Factory of the table. A config
// rule a Factory refuses is a finding of stage F or of the type's check
// (checks.Table()); a CEL field that does not compile is RZ-CFG-014 or
// RZ-CFG-015, which stage J reports from the same compiler, and an empty
// one RZ-CFG-005, which stage F reports.

// configCase is one Policy config of one type, as JSON text.
type configCase struct {
	typ    v1alpha1.PolicyType
	name   string
	config string
	// code is the code Build refuses the config with, also the code of a
	// validation finding about it; "" for a config both accept.
	code string
}

// Secret references and endpoints of the cases.
const (
	caRef    = `{"secretRef":{"provider":"env","name":"CLIENT_CA"}}`
	crlRef   = `{"secretRef":{"provider":"env","name":"CLIENT_CRL"}}`
	oauthRef = `{"secretRef":{"provider":"env","name":"OAUTH_SECRET"}}`
	// The auth.jwt-sign signing keys, each resolved by the harness to a
	// private key of its family.
	jwtSignRSA     = "JWT_SIGN_RSA"
	jwtSignP256    = "JWT_SIGN_P256"
	jwtSignEd25519 = "JWT_SIGN_ED25519"
	signRSARef     = `{"secretRef":{"provider":"env","name":"` + jwtSignRSA + `"}}`
	signP256Ref    = `{"secretRef":{"provider":"env","name":"` + jwtSignP256 + `"}}`
	signEdRef      = `{"secretRef":{"provider":"env","name":"` + jwtSignEd25519 + `"}}`
	jwksURL        = `https://127.0.0.1:1/jwks` // refused by the egress guard at once: no network
	oauthEndpoint  = `https://idp.example/token`
	awsKeyRef      = `{"secretRef":{"provider":"env","name":"AWS_SECRET_ACCESS_KEY"}}`
	awsTokenRef    = `{"secretRef":{"provider":"env","name":"AWS_SESSION_TOKEN"}}` //nolint:gosec // G101: a secret reference, not a credential
	awsRole        = `arn:aws:iam::123456789012:role/gateway`
	gcpKeyRef      = `{"secretRef":{"provider":"env","name":"GCP_KEY"}}`
	gcpSubjectRef  = `{"secretRef":{"provider":"file","name":"/var/run/secrets/tokens/gcp"}}`
	gcpToken       = `https://oauth2.googleapis.com/token` //nolint:gosec // G101: a token endpoint address, not a credential
	gcpSTS         = `https://sts.googleapis.com/v1/token`
	gcpProvider    = `//iam.googleapis.com/projects/123/locations/global/workloadIdentityPools/shop/providers/edge`
	codeCFG5       = "RZ-CFG-005"
	codePlugin     = "RZ-CFG-021"
	codeCEL        = "RZ-CFG-014"
	codeEngine     = "RZ-CFG-053"
	codeHTTPS      = "RZ-CFG-037"
)

// validCases are configs validation accepts and every Factory builds.
func validCases() []configCase {
	return []configCase{
		{typ: v1alpha1.PolicyTypeAuthJWT, name: "one issuer", config: `{"issuers":[{"issuer":"https://idp.example","jwksUrl":"` + jwksURL + `","audiences":["shop-api"]}]}`},
		{typ: v1alpha1.PolicyTypeAuthJWT, name: "two issuers", config: `{"issuers":[{"issuer":"https://a.example","jwksUrl":"` + jwksURL + `","audiences":["a","b"]},{"issuer":"tenant b","jwksUrl":"HTTPS://127.0.0.1:2/keys","audiences":["b"]}]}`},
		{typ: v1alpha1.PolicyTypeAuthJWT, name: "a challenge", config: `{"issuers":[{"issuer":"i","jwksUrl":"` + jwksURL + `","audiences":["a"]}],"challenge":{"resourceMetadata":"https://api.example/m","scopes":["read"]}}`},
		{typ: v1alpha1.PolicyTypeAuthAPIKey, name: "default header", config: `{}`},
		{typ: v1alpha1.PolicyTypeAuthAPIKey, name: "own header", config: `{"header":"x-shop-key"}`},
		{typ: v1alpha1.PolicyTypeAuthAPIKey, name: "empty header reads as the default", config: `{"header":""}`},
		{typ: v1alpha1.PolicyTypeAuthBasic, name: "no fields", config: `{}`},
		{typ: v1alpha1.PolicyTypeAuthMTLS, name: "subjects", config: `{"caCertificate":` + caRef + `,"subjects":[{"subject":"CN=shop,O=Example"},{"uriSan":"spiffe://shop.example/web"}]}`},
		{typ: v1alpha1.PolicyTypeAuthMTLS, name: "any verified leaf with a CRL", config: `{"caCertificate":` + caRef + `,"crl":` + crlRef + `}`},
		{typ: v1alpha1.PolicyTypeAuthzCEL, name: "header rule", config: `{"rule":"consumer != null"}`},
		{typ: v1alpha1.PolicyTypeAuthzCEL, name: "body rule", config: `{"rule":"request.body.amount < 100"}`},
		{typ: v1alpha1.PolicyTypeAuthzOPA, name: "inline module", config: `{"module":"package ruralz\nallow if input.request.method == \"GET\"","query":"data.ruralz.allow"}`},
		{typ: v1alpha1.PolicyTypeAuthzOPA, name: "module with data", config: `{"module":"package ruralz\nallow if input.consumer.name in data.vips","query":"data.ruralz.allow","data":{"vips":["acme"]}}`},
		{typ: v1alpha1.PolicyTypeAuthzOPA, name: "body module", config: `{"module":"package ruralz\nallow if input.request.body.amount < 100","query":"data.ruralz.allow"}`},
		{typ: v1alpha1.PolicyTypeAuthzCedar, name: "inline policies", config: `{"policies":"permit(principal, action == Ruralz::Action::\"GET\", resource);"}`},
		{typ: v1alpha1.PolicyTypeAuthzCedar, name: "entities", config: `{"policies":"permit(principal in Group::\"gold\", action, resource);","entities":[{"uid":{"type":"Group","id":"gold"}},{"uid":{"type":"Ruralz::Consumer","id":"acme"},"parents":[{"type":"Group","id":"gold"}]}]}`},
		{typ: v1alpha1.PolicyTypeAuthzCedar, name: "body policy", config: `{"policies":"permit(principal, action, resource) when { context.request.body.amount < 100 };"}`},
		{typ: v1alpha1.PolicyTypeAuthzIP, name: "both lists", config: `{"allow":["10.0.0.0/8","2001:db8::1"],"deny":["10.1.0.0/16"]}`},
		{typ: v1alpha1.PolicyTypeAuthzIP, name: "deny beside an empty allow", config: `{"allow":[],"deny":["192.0.2.1"]}`},
		{typ: v1alpha1.PolicyTypeRateLimit, name: "one limit", config: `{"limits":[{"requests":100,"window":"1s"}]}`},
		{typ: v1alpha1.PolicyTypeRateLimit, name: "every field", config: `{"key":"consumer != null ? consumer.name : \"anonymous\"","limits":[{"requests":100,"window":"1s","burst":50,"perNodeCeiling":20},{"requests":1000,"window":"1m","burst":0,"when":"request.method == \"POST\""}],"cost":"2","responseHeaders":"none","localOnly":true}`},
		{typ: v1alpha1.PolicyTypeQuota, name: "default key", config: `{"consumerQuota":"daily"}`},
		{typ: v1alpha1.PolicyTypeQuota, name: "key and cost", config: `{"consumerQuota":"daily","key":"consumer.name + \":\" + request.method","cost":"request.method == \"POST\" ? 2 : 1"}`},
		{typ: v1alpha1.PolicyTypeValidationJSONSchema, name: "object schema", config: `{"schema":{"type":"object","properties":{"id":{"type":"integer"}},"required":["id"]}}`},
		{typ: v1alpha1.PolicyTypeValidationJSONSchema, name: "boolean schema", config: `{"schema":true}`},
		{typ: v1alpha1.PolicyTypeCORS, name: "credentials", config: `{"allowOrigins":["https://shop.example","null"],"allowMethods":["GET","POST"],"allowHeaders":["x-shop"],"maxAge":"10m","exposeHeaders":["x-total"]}`},
		{typ: v1alpha1.PolicyTypeCORS, name: "wildcards", config: `{"allowOrigins":["*"],"allowMethods":["GET"],"allowHeaders":["*"],"exposeHeaders":["*"]}`},
		{typ: v1alpha1.PolicyTypeCORS, name: "credentialed origin", config: `{"allowOrigins":["https://shop.example:8443"],"allowMethods":["GET"],"allowCredentials":true}`},
		{typ: v1alpha1.PolicyTypeCache, name: "no key", config: `{}`},
		{typ: v1alpha1.PolicyTypeCache, name: "per consumer", config: `{"key":"consumer != null ? consumer.name : \"anonymous\""}`},
		{typ: v1alpha1.PolicyTypeHeaders, name: "both sides", config: `{"request":{"set":[{"name":"x-a","value":"1"}],"add":[{"name":"x-b","valueExpression":"request.method"}],"remove":["x-c"]},"response":{"set":[{"name":"x-d","value":""}]}}`},
		{typ: v1alpha1.PolicyTypeTransformRequest, name: "headers, query and path", config: `{"set":[{"target":"header","name":"x-tenant","valueExpression":"\"t1\""},{"target":"query","name":"page","valueExpression":"\"1\""},{"target":"path","valueExpression":"\"/v2\" + request.path"}],"remove":[{"target":"header","name":"x-debug"}]}`},
		{typ: v1alpha1.PolicyTypeTransformRequest, name: "body", config: `{"body":"request.body","contentType":"application/json","set":[{"target":"body","name":"meta.source","valueExpression":"\"gateway\""}],"arrayOps":[{"op":"move","from":"items","to":"data.items"}],"replace":[{"pattern":"foo","replacement":"bar","literal":true}]}`},
		{typ: v1alpha1.PolicyTypeTransformResponse, name: "header and body", config: `{"set":[{"target":"header","name":"x-r","valueExpression":"\"1\""}],"remove":[{"target":"body","name":"secret"}],"arrayOps":[{"op":"delete","from":"items.*.internal"}]}`},
		{typ: v1alpha1.PolicyTypeAuthUpstreamOAuth2, name: "client credentials", config: `{"tokenUrl":"` + oauthEndpoint + `","clientId":"shop","clientSecret":` + oauthRef + `,"scopes":["read"],"timeout":"3s"}`},
		{typ: v1alpha1.PolicyTypeAuthUpstreamOAuth2, name: "default timeout", config: `{"tokenUrl":"` + oauthEndpoint + `","clientId":"shop","clientSecret":` + oauthRef + `}`},
		{typ: v1alpha1.PolicyTypeAuthUpstreamOAuth2, name: "client credentials named", config: `{"grantType":"client-credentials","tokenUrl":"` + oauthEndpoint + `","clientId":"shop","clientSecret":` + oauthRef + `}`},
		{typ: v1alpha1.PolicyTypeAuthUpstreamOAuth2, name: "jwt-bearer", config: `{"grantType":"jwt-bearer","tokenUrl":"` + gcpToken + `","serviceAccountKey":` + gcpKeyRef + `,"scopes":["https://www.googleapis.com/auth/cloud-platform"]}`},
		{typ: v1alpha1.PolicyTypeAuthUpstreamOAuth2, name: "jwt-bearer ID token", config: `{"grantType":"jwt-bearer","tokenUrl":"` + gcpToken + `","serviceAccountKey":` + gcpKeyRef + `,"audience":"https://orders.shop.example"}`},
		{typ: v1alpha1.PolicyTypeAuthUpstreamOAuth2, name: "metadata-server", config: `{"grantType":"metadata-server","scopes":["https://www.googleapis.com/auth/cloud-platform"],"timeout":"2s"}`},
		{typ: v1alpha1.PolicyTypeAuthUpstreamOAuth2, name: "metadata-server ID token", config: `{"grantType":"metadata-server","audience":"https://orders.shop.example"}`},
		{typ: v1alpha1.PolicyTypeAuthUpstreamOAuth2, name: "token-exchange", config: `{"grantType":"token-exchange","tokenUrl":"` + gcpSTS + `","subjectToken":` + gcpSubjectRef + `,"workloadIdentityProvider":"` + gcpProvider + `","scopes":["https://www.googleapis.com/auth/cloud-platform"]}`},
		{typ: v1alpha1.PolicyTypeAuthUpstreamSigV4, name: "static keys", config: `{"region":"us-east-1","service":"lambda","credentials":"static","accessKeyId":"AKIAIOSFODNN7EXAMPLE","secretAccessKey":` + awsKeyRef + `,"sessionToken":` + awsTokenRef + `}`},
		{typ: v1alpha1.PolicyTypeAuthUpstreamSigV4, name: "web identity", config: `{"region":"eu-west-1","service":"execute-api","credentials":"web-identity","roleArn":"` + awsRole + `","webIdentityTokenFile":"/var/run/secrets/aws/token"}`},
		{typ: v1alpha1.PolicyTypeAuthUpstreamSigV4, name: "instance metadata unsigned", config: `{"region":"us-west-2","service":"s3","payload":"unsigned","credentials":"instance-metadata"}`},
		{typ: v1alpha1.PolicyTypeAuthUpstreamOAuth2, name: "token-exchange impersonating for an ID token", config: `{"grantType":"token-exchange","tokenUrl":"` + gcpSTS + `","subjectToken":` + gcpSubjectRef + `,"subjectTokenType":"urn:ietf:params:oauth:token-type:id_token","workloadIdentityProvider":"` + gcpProvider + `","serviceAccount":"orders@shop.iam.gserviceaccount.com","audience":"https://orders.shop.example"}`},
		// Appended last, so the fuzz corpus keeps its type indexes.
		{typ: v1alpha1.PolicyTypeAuthzGeoIP, name: "both lists", config: `{"allow":["DE","FR"],"deny":["KP"]}`},
		{typ: v1alpha1.PolicyTypeAuthzGeoIP, name: "deny beside an empty allow", config: `{"allow":[],"deny":["KP"]}`},
		{typ: v1alpha1.PolicyTypeAuthJWTSign, name: "paths", config: `{"paths":["token","items.*.claims"],"algorithm":"ES256","keyId":"edge-1","signingKey":` + signP256Ref + `}`},
		{typ: v1alpha1.PolicyTypeAuthJWTSign, name: "claims", config: `{"claims":"{\"sub\": consumer.name, \"status\": response.status, \"exp\": auth.claims.exp}","target":"session.token","algorithm":"EdDSA","signingKey":` + signEdRef + `}`},
		{typ: v1alpha1.PolicyTypeAuthJWTSign, name: "RSA", config: `{"paths":["t"],"algorithm":"PS256","signingKey":` + signRSARef + `}`},
		{typ: v1alpha1.PolicyTypePlugin, name: "an empty config", config: `{}`},
		{typ: v1alpha1.PolicyTypePlugin, name: "a config its configSchema and rule admit", config: `{"mode":"allow","limit":10}`},
		{typ: v1alpha1.PolicyTypeAIMCP, name: "a tool with schemas of its own", config: mcpTool(`"inputSchema":{"type":"object","required":["id"],"properties":{"id":{"type":"string"},"region":{"type":"string","x-mcp-header":"Region"}}},"outputSchema":{"type":"object"}`)},
		{typ: v1alpha1.PolicyTypeAIMCP, name: "every other field, and the schema of the Route", config: `{"serverName":"shop","instructions":"Ask for one order.","allowOrigins":["https://shop.example","null"],"tools":[{"name":"get_order","route":"` + toolRoute + `","method":"GET","description":"Return one order","inputSchemaFrom":"openapi"},{"name":"change_order","route":"` + toolRoute + `","method":"POST","description":"Change one order","inputSchemaFrom":"openapi"}]}`},
		{typ: v1alpha1.PolicyTypeAITokenBudget, name: "a quota in tokens", config: `{"consumerQuota":"tokens"}`},
		{typ: v1alpha1.PolicyTypeAITokenBudget, name: "a quota in a currency", config: `{"consumerQuota":"spend"}`},
		{typ: v1alpha1.PolicyTypeAITokenBudget, name: "one shared budget", config: `{"limits":[{"tokens":1000000,"window":"1h"}]}`},
		{typ: v1alpha1.PolicyTypeAITokenBudget, name: "budgets of tokens and money per key", config: `{"key":"consumer != null ? consumer.name : source.ip","limits":[{"tokens":100000,"window":"1m"},{"amount":"25.5","currency":"USD","window":"24h"},{"amount":"500","currency":"USD","calendar":"month"}]}`},
		{typ: v1alpha1.PolicyTypeValidationGraphQL, name: "every default", config: `{}`},
		{typ: v1alpha1.PolicyTypeValidationGraphQL, name: "every number at its least, both switches off", config: `{"maxDepth":1,"maxAliases":0,"maxFields":1,"maxComplexity":1,"defaultListSize":1,"introspection":false,"automaticPersistedQueries":false,"maxSessionOperations":1,"sessionOperationsPerSecond":1}`},
		{typ: v1alpha1.PolicyTypeAIGuardrail, name: "a pattern", config: `{"detectors":[{"name":"card","pattern":"\\b\\d{13,16}\\b"}]}`},
		{typ: v1alpha1.PolicyTypeAIGuardrail, name: "phrases to redact", config: `{"detectors":[{"name":"names","denyList":["project nightjar","é"]}],"action":"redact","streaming":"incremental"}`},
		{typ: v1alpha1.PolicyTypeAIGuardrail, name: "a moderation, and every other field", config: `{"detectors":[{"name":"names","denyList":["x"]},{"name":"harm","moderation":{"provider":"` + aiModerator + `","model":"omni-moderation-latest","timeout":"1s"}}],"action":"flag","streaming":"buffer","allow":["by-reference","inline-media"]}`},
		{typ: v1alpha1.PolicyTypeAISemanticCache, name: "an embedding", config: `{"embedding":{"provider":"local","model":"embed","dimensions":768}}`},
		{typ: v1alpha1.PolicyTypeAISemanticCache, name: "every field", config: `{"key":"\"x-locale\" in request.headers ? request.headers[\"x-locale\"] : \"\"","embedding":{"provider":"local","model":"embed","dimensions":4096,"timeout":"500ms"},"chargeHits":true}`},
	}
}

// mcpTool is the config of an ai.mcp Policy whose one tool calls toolRoute with
// GET and has the further members rest.
func mcpTool(rest string) string {
	return `{"serverName":"shop","tools":[{"name":"get_order","route":"` + toolRoute + `","method":"GET","description":"Return one order",` + rest + `}]}`
}

// refusedCases are configs a Factory refuses under an offline code, at
// least one per rule a Factory enforces on a config.
func refusedCases() []configCase {
	long := strings.Repeat("x", 300)
	var many []string
	for i := range 33 {
		many = append(many, `"x-h`+strconv.Itoa(i)+`"`)
	}
	return []configCase{
		{v1alpha1.PolicyTypeAuthJWT, "no issuers", `{"issuers":[]}`, codeCFG5},
		{v1alpha1.PolicyTypeAuthJWT, "empty issuer", `{"issuers":[{"issuer":"","jwksUrl":"` + jwksURL + `","audiences":["a"]}]}`, codeCFG5},
		{v1alpha1.PolicyTypeAuthJWT, "issuer twice", `{"issuers":[{"issuer":"i","jwksUrl":"` + jwksURL + `","audiences":["a"]},{"issuer":"i","jwksUrl":"` + jwksURL + `","audiences":["b"]}]}`, codeCFG5},
		{v1alpha1.PolicyTypeAuthJWT, "no audiences", `{"issuers":[{"issuer":"i","jwksUrl":"` + jwksURL + `","audiences":[]}]}`, codeCFG5},
		{v1alpha1.PolicyTypeAuthJWT, "http jwksUrl", `{"issuers":[{"issuer":"i","jwksUrl":"http://idp.example/jwks","audiences":["a"]}]}`, codeHTTPS},
		{v1alpha1.PolicyTypeAuthJWT, "jwksUrl without host", `{"issuers":[{"issuer":"i","jwksUrl":"https:///jwks","audiences":["a"]}]}`, codeHTTPS},
		{v1alpha1.PolicyTypeAuthJWT, "jwksUrl not a URL", `{"issuers":[{"issuer":"i","jwksUrl":"https://[::1","audiences":["a"]}]}`, codeHTTPS},
		{v1alpha1.PolicyTypeAuthJWT, "a challenge in cleartext", `{"issuers":[{"issuer":"i","jwksUrl":"` + jwksURL + `","audiences":["a"]}],"challenge":{"resourceMetadata":"http://api.example/m"}}`, codeCFG5},
		{v1alpha1.PolicyTypeAuthAPIKey, "managed header", `{"header":"host"}`, codeCFG5},
		{v1alpha1.PolicyTypeAuthAPIKey, "not a token", `{"header":"x api key"}`, codeCFG5},
		{v1alpha1.PolicyTypeAuthAPIKey, "header too long", `{"header":"` + long + `"}`, codeCFG5},
		{v1alpha1.PolicyTypeAuthMTLS, "empty subject", `{"caCertificate":` + caRef + `,"subjects":[{"subject":""}]}`, codeCFG5},
		{v1alpha1.PolicyTypeAuthMTLS, "empty uriSan", `{"caCertificate":` + caRef + `,"subjects":[{"uriSan":""}]}`, codeCFG5},
		{v1alpha1.PolicyTypeAuthMTLS, "both", `{"caCertificate":` + caRef + `,"subjects":[{"subject":"CN=a","uriSan":"spiffe://a"}]}`, codeCFG5},
		{v1alpha1.PolicyTypeAuthMTLS, "neither", `{"caCertificate":` + caRef + `,"subjects":[{}]}`, codeCFG5},
		{v1alpha1.PolicyTypeAuthzCEL, "empty rule", `{"rule":""}`, codeCFG5},
		{v1alpha1.PolicyTypeAuthzCEL, "syntax error", `{"rule":"consumer !="}`, codeCEL},
		{v1alpha1.PolicyTypeAuthzCEL, "not a bool", `{"rule":"request.method"}`, codeCEL},
		{v1alpha1.PolicyTypeAuthzOPA, "module syntax error", `{"module":"package ruralz\nallow if {","query":"data.ruralz.allow"}`, codeEngine},
		{v1alpha1.PolicyTypeAuthzOPA, "http.send", `{"module":"package ruralz\nallow if http.send({\"method\":\"GET\",\"url\":\"https://x.example\"}).status_code == 200","query":"data.ruralz.allow"}`, codeEngine},
		{v1alpha1.PolicyTypeAuthzOPA, "time.now_ns", `{"module":"package ruralz\nallow if time.now_ns() > 0","query":"data.ruralz.allow"}`, codeEngine},
		{v1alpha1.PolicyTypeAuthzOPA, "print", `{"module":"package ruralz\nallow if print(input)","query":"data.ruralz.allow"}`, codeEngine},
		{v1alpha1.PolicyTypeAuthzOPA, "data under a rule", `{"module":"package ruralz\nallow := true","query":"data.ruralz.allow","data":{"ruralz":{"allow":false}}}`, codeEngine},
		{v1alpha1.PolicyTypeAuthzOPA, "query into input", `{"module":"package ruralz\nallow := true","query":"input.allow"}`, codeCFG5},
		{v1alpha1.PolicyTypeAuthzOPA, "module and bundle", `{"module":"package ruralz\nallow := true","bundle":"registry.example/p@sha256:` + strings.Repeat("a", 64) + `","query":"data.ruralz.allow"}`, codeCFG5},
		{v1alpha1.PolicyTypeAuthzOPA, "readsBody beside module", `{"module":"package ruralz\nallow := true","readsBody":true,"query":"data.ruralz.allow"}`, codeCFG5},
		{v1alpha1.PolicyTypeAuthzCedar, "policies syntax error", `{"policies":"permit(principal, action"}`, codeEngine},
		{v1alpha1.PolicyTypeAuthzCedar, "entity cycle", `{"policies":"permit(principal, action, resource);","entities":[{"uid":{"type":"G","id":"a"},"parents":[{"type":"G","id":"b"}]},{"uid":{"type":"G","id":"b"},"parents":[{"type":"G","id":"a"}]}]}`, codeEngine},
		{v1alpha1.PolicyTypeAuthzCedar, "entity repeated", `{"policies":"permit(principal, action, resource);","entities":[{"uid":{"type":"G","id":"a"}},{"uid":{"type":"G","id":"a"}}]}`, codeEngine},
		{v1alpha1.PolicyTypeAuthzCedar, "entities beside bundle", `{"bundle":"registry.example/p@sha256:` + strings.Repeat("a", 64) + `","entities":[{"uid":{"type":"G","id":"a"}}]}`, codeCFG5},
		{v1alpha1.PolicyTypeAuthzIP, "both written empty", `{"allow":[],"deny":[]}`, codeCFG5},
		{v1alpha1.PolicyTypeAuthzIP, "allow written empty", `{"allow":[]}`, codeCFG5},
		{v1alpha1.PolicyTypeAuthzIP, "not an address", `{"allow":["office-net"]}`, codeCFG5},
		{v1alpha1.PolicyTypeAuthzIP, "prefix too long", `{"deny":["10.0.0.0/33"]}`, codeCFG5},
		{v1alpha1.PolicyTypeRateLimit, "no limits", `{"limits":[]}`, codeCFG5},
		{v1alpha1.PolicyTypeRateLimit, "nine limits", `{"limits":[` + strings.Join(limits(9), ",") + `]}`, codeCFG5},
		{v1alpha1.PolicyTypeRateLimit, "window below 1ms", `{"limits":[{"requests":1,"window":"500us"}]}`, codeCFG5},
		{v1alpha1.PolicyTypeRateLimit, "window not whole milliseconds", `{"limits":[{"requests":1,"window":"1500us"}]}`, codeCFG5},
		{v1alpha1.PolicyTypeRateLimit, "interval below 1us", `{"limits":[{"requests":2000,"window":"1ms"}]}`, codeCFG5},
		{v1alpha1.PolicyTypeRateLimit, "ceiling above requests", `{"limits":[{"requests":10,"window":"1s","perNodeCeiling":11}]}`, codeCFG5},
		{v1alpha1.PolicyTypeRateLimit, "burst above requests", `{"limits":[{"requests":10,"window":"1s","burst":11}]}`, codeCFG5},
		{v1alpha1.PolicyTypeRateLimit, "two equal limits", `{"limits":[{"requests":10,"window":"1s"},{"requests":10,"window":"1000ms","burst":5}]}`, codeCFG5},
		{v1alpha1.PolicyTypeRateLimit, "requests below 1", `{"limits":[{"requests":0,"window":"1s"}]}`, codeCFG5},
		{v1alpha1.PolicyTypeRateLimit, "when does not compile", `{"limits":[{"requests":1,"window":"1s","when":"request.method =="}]}`, codeCEL},
		{v1alpha1.PolicyTypeRateLimit, "cost not an int", `{"limits":[{"requests":1,"window":"1s"}],"cost":"\"two\""}`, codeCEL},
		{v1alpha1.PolicyTypeRateLimit, "empty cost", `{"limits":[{"requests":1,"window":"1s"}],"cost":""}`, codeCFG5},
		{v1alpha1.PolicyTypeQuota, "key does not compile", `{"consumerQuota":"daily","key":"consumer.name +"}`, codeCEL},
		{v1alpha1.PolicyTypeQuota, "cost not an int", `{"consumerQuota":"daily","cost":"request.method"}`, codeCEL},
		{v1alpha1.PolicyTypeQuota, "empty key", `{"consumerQuota":"daily","key":""}`, codeCFG5},
		{v1alpha1.PolicyTypeQuota, "empty cost", `{"consumerQuota":"daily","cost":""}`, codeCFG5},
		{v1alpha1.PolicyTypeValidationJSONSchema, "unknown type", `{"schema":{"type":"nope"}}`, codeCFG5},
		{v1alpha1.PolicyTypeValidationJSONSchema, "remote ref", `{"schema":{"$ref":"https://schemas.example/order.json"}}`, codeCFG5},
		{v1alpha1.PolicyTypeValidationJSONSchema, "not RE2", `{"schema":{"pattern":"(?<=a)b"}}`, codeCFG5},
		{v1alpha1.PolicyTypeCORS, "origin not serialized", `{"allowOrigins":["https://Shop.example"]}`, codeCFG5},
		{v1alpha1.PolicyTypeCORS, "origin with a path", `{"allowOrigins":["https://shop.example/"]}`, codeCFG5},
		{v1alpha1.PolicyTypeCORS, "method not a token", `{"allowMethods":["GE T"]}`, codeCFG5},
		{v1alpha1.PolicyTypeCORS, "credentials with any origin", `{"allowOrigins":["*"],"allowCredentials":true}`, codeCFG5},
		{v1alpha1.PolicyTypeCORS, "credentials with the null origin", `{"allowOrigins":["null"],"allowCredentials":true}`, codeCFG5},
		{v1alpha1.PolicyTypeCORS, "credentials with any header", `{"allowOrigins":["https://shop.example"],"allowHeaders":["*"],"allowCredentials":true}`, codeCFG5},
		{v1alpha1.PolicyTypeCache, "key does not compile", `{"key":"consumer."}`, codeCEL},
		{v1alpha1.PolicyTypeHeaders, "managed name", `{"request":{"remove":["host"]}}`, codeCFG5},
		{v1alpha1.PolicyTypeHeaders, "names equal ignoring case", `{"request":{"set":[{"name":"X-A","value":"1"},{"name":"x-a","value":"2"}]}}`, codeCFG5},
		{v1alpha1.PolicyTypeHeaders, "value with a leading space", `{"response":{"set":[{"name":"x-a","value":" padded"}]}}`, codeCFG5},
		{v1alpha1.PolicyTypeHeaders, "value and valueExpression", `{"response":{"add":[{"name":"x-a","value":"1","valueExpression":"\"2\""}]}}`, codeCFG5},
		{v1alpha1.PolicyTypeHeaders, "neither value nor valueExpression", `{"response":{"add":[{"name":"x-a"}]}}`, codeCFG5},
		{v1alpha1.PolicyTypeHeaders, "too many entries", `{"request":{"remove":[` + strings.Join(many, ",") + `]}}`, codeCFG5},
		{v1alpha1.PolicyTypeHeaders, "valueExpression does not compile", `{"request":{"add":[{"name":"x-a","valueExpression":"1 +"}]}}`, codeCEL},
		{v1alpha1.PolicyTypeTransformRequest, "pattern not RE2", `{"replace":[{"pattern":"(","replacement":"x"}]}`, codeCFG5},
		{v1alpha1.PolicyTypeTransformRequest, "not a media type", `{"body":"request.body","contentType":"not a media type"}`, codeCFG5},
		{v1alpha1.PolicyTypeTransformRequest, "path with a name", `{"set":[{"target":"path","name":"x","valueExpression":"\"/a\""}]}`, codeCFG5},
		{v1alpha1.PolicyTypeTransformRequest, "two paths", `{"set":[{"target":"path","valueExpression":"\"/a\""},{"target":"path","valueExpression":"\"/b\""}]}`, codeCFG5},
		{v1alpha1.PolicyTypeTransformRequest, "path removed", `{"remove":[{"target":"path","name":"x"}]}`, codeCFG5},
		{v1alpha1.PolicyTypeTransformRequest, "empty body path segment", `{"set":[{"target":"body","name":"a..b","valueExpression":"1"}]}`, codeCFG5},
		{v1alpha1.PolicyTypeTransformRequest, "move without to", `{"arrayOps":[{"op":"move","from":"a"}]}`, codeCFG5},
		{v1alpha1.PolicyTypeTransformRequest, "query name not a token", `{"set":[{"target":"query","name":"a b","valueExpression":"\"1\""}]}`, codeCFG5},
		{v1alpha1.PolicyTypeTransformRequest, "body does not compile", `{"body":"request.body +"}`, codeCEL},
		{v1alpha1.PolicyTypeTransformResponse, "managed header", `{"set":[{"target":"header","name":"content-length","valueExpression":"\"1\""}]}`, codeCFG5},
		{v1alpha1.PolicyTypeTransformResponse, "to holds a star", `{"arrayOps":[{"op":"append","from":"a","to":"b.*"}]}`, codeCFG5},
		{v1alpha1.PolicyTypeTransformResponse, "content-encoding in a body rewrite", `{"body":"response.body","set":[{"target":"header","name":"content-encoding","valueExpression":"\"gzip\""}]}`, codeCFG5},
		{v1alpha1.PolicyTypeTransformResponse, "delete with to", `{"arrayOps":[{"op":"delete","from":"a","to":"b"}]}`, codeCFG5},
		{v1alpha1.PolicyTypeAuthUpstreamSigV4, "region that is no host name label", `{"region":"us-east-1.example","service":"s3","credentials":"instance-metadata"}`, codeCFG5},
		{v1alpha1.PolicyTypeAuthUpstreamSigV4, "static keys with a role", `{"region":"us-east-1","service":"s3","credentials":"static","accessKeyId":"AKIAIOSFODNN7EXAMPLE","secretAccessKey":` + awsKeyRef + `,"roleArn":"` + awsRole + `"}`, codeCFG5},
		{v1alpha1.PolicyTypeAuthUpstreamSigV4, "web identity without a role", `{"region":"us-east-1","service":"s3","credentials":"web-identity"}`, codeCFG5},
		{v1alpha1.PolicyTypeAuthUpstreamSigV4, "instance metadata with a key", `{"region":"us-east-1","service":"s3","credentials":"instance-metadata","secretAccessKey":` + awsKeyRef + `}`, codeCFG5},
		{v1alpha1.PolicyTypeAuthUpstreamOAuth2, "http tokenUrl", `{"tokenUrl":"http://idp.example/token","clientId":"shop","clientSecret":` + oauthRef + `}`, codeHTTPS},
		{v1alpha1.PolicyTypeAuthUpstreamOAuth2, "tokenUrl without host", `{"tokenUrl":"https://","clientId":"shop","clientSecret":` + oauthRef + `}`, codeHTTPS},
		{v1alpha1.PolicyTypeAuthUpstreamOAuth2, "zero timeout", `{"tokenUrl":"` + oauthEndpoint + `","clientId":"shop","clientSecret":` + oauthRef + `,"timeout":"0s"}`, codeCFG5},
		{v1alpha1.PolicyTypeAuthUpstreamOAuth2, "client credentials without clientSecret", `{"tokenUrl":"` + oauthEndpoint + `","clientId":"shop"}`, codeCFG5},
		{v1alpha1.PolicyTypeAuthUpstreamOAuth2, "client credentials with audience", `{"tokenUrl":"` + oauthEndpoint + `","clientId":"shop","clientSecret":` + oauthRef + `,"audience":"https://orders.shop.example"}`, codeCFG5},
		{v1alpha1.PolicyTypeAuthUpstreamOAuth2, "jwt-bearer without its key", `{"grantType":"jwt-bearer","tokenUrl":"` + gcpToken + `"}`, codeCFG5},
		{v1alpha1.PolicyTypeAuthUpstreamOAuth2, "jwt-bearer with a clientSecret", `{"grantType":"jwt-bearer","tokenUrl":"` + gcpToken + `","serviceAccountKey":` + gcpKeyRef + `,"clientSecret":` + oauthRef + `}`, codeCFG5},
		{v1alpha1.PolicyTypeAuthUpstreamOAuth2, "jwt-bearer http tokenUrl", `{"grantType":"jwt-bearer","tokenUrl":"http://oauth2.googleapis.com/token","serviceAccountKey":` + gcpKeyRef + `}`, codeHTTPS},
		{v1alpha1.PolicyTypeAuthUpstreamOAuth2, "jwt-bearer audience with scopes", `{"grantType":"jwt-bearer","tokenUrl":"` + gcpToken + `","serviceAccountKey":` + gcpKeyRef + `,"scopes":["a"],"audience":"https://orders.shop.example"}`, codeCFG5},
		{v1alpha1.PolicyTypeAuthUpstreamOAuth2, "metadata-server with a tokenUrl", `{"grantType":"metadata-server","tokenUrl":"http://169.254.169.254/token"}`, codeCFG5},
		{v1alpha1.PolicyTypeAuthUpstreamOAuth2, "token-exchange without provider", `{"grantType":"token-exchange","tokenUrl":"` + gcpSTS + `","subjectToken":` + gcpSubjectRef + `}`, codeCFG5},
		{v1alpha1.PolicyTypeAuthUpstreamOAuth2, "token-exchange ID token without impersonation", `{"grantType":"token-exchange","tokenUrl":"` + gcpSTS + `","subjectToken":` + gcpSubjectRef + `,"workloadIdentityProvider":"` + gcpProvider + `","audience":"https://orders.shop.example"}`, codeCFG5},
		{v1alpha1.PolicyTypeAuthzGeoIP, "both written empty", `{"allow":[],"deny":[]}`, codeCFG5},
		{v1alpha1.PolicyTypeAuthzGeoIP, "lower-case code", `{"allow":["de"]}`, codeCFG5},
		{v1alpha1.PolicyTypeAuthzGeoIP, "three letters", `{"deny":["DEU"]}`, codeCFG5},
		{v1alpha1.PolicyTypeAuthJWTSign, "both modes", `{"paths":["t"],"claims":"{\"exp\": 1}","target":"x","algorithm":"ES256","signingKey":` + signP256Ref + `}`, codeCFG5},
		{v1alpha1.PolicyTypeAuthJWTSign, "neither mode", `{"algorithm":"ES256","signingKey":` + signP256Ref + `}`, codeCFG5},
		{v1alpha1.PolicyTypeAuthJWTSign, "paths written empty", `{"paths":[],"algorithm":"ES256","signingKey":` + signP256Ref + `}`, codeCFG5},
		{v1alpha1.PolicyTypeAuthJWTSign, "target beside paths", `{"paths":["t"],"target":"x","algorithm":"ES256","signingKey":` + signP256Ref + `}`, codeCFG5},
		{v1alpha1.PolicyTypeAuthJWTSign, "claims without target", `{"claims":"{\"exp\": 1}","algorithm":"ES256","signingKey":` + signP256Ref + `}`, codeCFG5},
		{v1alpha1.PolicyTypeAuthJWTSign, "a path with an empty segment", `{"paths":["a..b"],"algorithm":"ES256","signingKey":` + signP256Ref + `}`, codeCFG5},
		{v1alpha1.PolicyTypeAuthJWTSign, "a target with a bad escape", `{"claims":"{\"exp\": 1}","target":"a\\b","algorithm":"ES256","signingKey":` + signP256Ref + `}`, codeCFG5},
		{v1alpha1.PolicyTypeAuthJWTSign, "claims reading request", `{"claims":"{\"m\": request.method, \"exp\": 1}","target":"t","algorithm":"ES256","signingKey":` + signP256Ref + `}`, codeCEL},
		{v1alpha1.PolicyTypeAuthJWTSign, "HS256", `{"paths":["t"],"algorithm":"HS256","signingKey":` + signP256Ref + `}`, codeCFG5},
		{v1alpha1.PolicyTypePlugin, "a value outside the configSchema's enum", `{"mode":"other"}`, codePlugin},
		{v1alpha1.PolicyTypePlugin, "a member the configSchema does not have", `{"other":1}`, codePlugin},
		{v1alpha1.PolicyTypePlugin, "a value the configSchema rule refuses", `{"limit":11}`, codePlugin},
		{v1alpha1.PolicyTypeAIMCP, "an origin no browser sends", `{"serverName":"shop","allowOrigins":["https://shop.example/"],"tools":[{"name":"get_order","route":"` + toolRoute + `","method":"GET","description":"Return one order","inputSchema":{"type":"object"}}]}`, codeCFG5},
		{v1alpha1.PolicyTypeAIMCP, "an input schema that does not compile", mcpTool(`"inputSchema":{"type":"object","pattern":"(?<=a)b"}`), codeCFG5},
		{v1alpha1.PolicyTypeAIMCP, "an input schema for another type", mcpTool(`"inputSchema":{"type":"array"}`), codeCFG5},
		{v1alpha1.PolicyTypeAIMCP, "an output schema for another type", mcpTool(`"inputSchema":{"type":"object"},"outputSchema":{"type":"string"}`), codeCFG5},
		{v1alpha1.PolicyTypeAIMCP, "a header annotation MCP forbids", mcpTool(`"inputSchema":{"type":"object","properties":{"a":{"type":"number","x-mcp-header":"A"}}}`), codeCFG5},
		{v1alpha1.PolicyTypeAIMCP, "no method for a Route with two", `{"serverName":"shop","tools":[{"name":"get_order","route":"` + toolRoute + `","description":"Return one order","inputSchema":{"type":"object"}}]}`, codeCFG5},
		{v1alpha1.PolicyTypeAITokenBudget, "no budget", `{}`, codeCFG5},
		{v1alpha1.PolicyTypeAITokenBudget, "no limits", `{"limits":[]}`, codeCFG5},
		{v1alpha1.PolicyTypeAITokenBudget, "a quota and limits", `{"consumerQuota":"tokens","limits":[{"tokens":1,"window":"1s"}]}`, codeCFG5},
		{v1alpha1.PolicyTypeAITokenBudget, "a quota and a key", `{"consumerQuota":"tokens","key":"source.ip"}`, codeCFG5},
		{v1alpha1.PolicyTypeAITokenBudget, "nine limits", `{"limits":[` + strings.Join(budgets(9), ",") + `]}`, codeCFG5},
		{v1alpha1.PolicyTypeAITokenBudget, "two equal budgets", `{"limits":[{"tokens":1,"window":"60s"},{"tokens":2,"window":"1m"}]}`, codeCFG5},
		{v1alpha1.PolicyTypeAITokenBudget, "tokens and an amount", `{"limits":[{"tokens":1,"amount":"1","currency":"USD","window":"1s"}]}`, codeCFG5},
		{v1alpha1.PolicyTypeAITokenBudget, "tokens of a currency", `{"limits":[{"tokens":1,"currency":"USD","window":"1s"}]}`, codeCFG5},
		{v1alpha1.PolicyTypeAITokenBudget, "neither tokens nor an amount", `{"limits":[{"window":"1s"}]}`, codeCFG5},
		{v1alpha1.PolicyTypeAITokenBudget, "an amount without a currency", `{"limits":[{"amount":"1","window":"1s"}]}`, codeCFG5},
		{v1alpha1.PolicyTypeAITokenBudget, "an amount of zero", `{"limits":[{"amount":"0","currency":"USD","window":"1s"}]}`, codeCFG5},
		{v1alpha1.PolicyTypeAITokenBudget, "an amount below a millionth", `{"limits":[{"amount":"0.0000001","currency":"USD","window":"1s"}]}`, codeCFG5},
		{v1alpha1.PolicyTypeAITokenBudget, "a window below 1s", `{"limits":[{"tokens":1,"window":"500ms"}]}`, codeCFG5},
		{v1alpha1.PolicyTypeAITokenBudget, "a window not in whole seconds", `{"limits":[{"tokens":1,"window":"1500ms"}]}`, codeCFG5},
		{v1alpha1.PolicyTypeAITokenBudget, "a window and a calendar", `{"limits":[{"tokens":1,"window":"1s","calendar":"month"}]}`, codeCFG5},
		{v1alpha1.PolicyTypeAITokenBudget, "neither a window nor a calendar", `{"limits":[{"tokens":1}]}`, codeCFG5},
		{v1alpha1.PolicyTypeAITokenBudget, "key does not compile", `{"key":"consumer.name +","limits":[{"tokens":1,"window":"1s"}]}`, codeCEL},
		{v1alpha1.PolicyTypeAITokenBudget, "key not a string", `{"key":"1","limits":[{"tokens":1,"window":"1s"}]}`, codeCEL},
		{v1alpha1.PolicyTypeAITokenBudget, "key reads the response", `{"key":"string(response.status)","limits":[{"tokens":1,"window":"1s"}]}`, codeCEL},
		{v1alpha1.PolicyTypeValidationGraphQL, "no level of fields", `{"maxDepth":0}`, codeCFG5},
		{v1alpha1.PolicyTypeValidationGraphQL, "aliases below none", `{"maxAliases":-1}`, codeCFG5},
		{v1alpha1.PolicyTypeValidationGraphQL, "no field", `{"maxFields":0}`, codeCFG5},
		{v1alpha1.PolicyTypeValidationGraphQL, "no complexity", `{"maxComplexity":0}`, codeCFG5},
		{v1alpha1.PolicyTypeValidationGraphQL, "lists of no element", `{"defaultListSize":0}`, codeCFG5},
		{v1alpha1.PolicyTypeValidationGraphQL, "sessions without an operation", `{"maxSessionOperations":0}`, codeCFG5},
		{v1alpha1.PolicyTypeValidationGraphQL, "no operation per second", `{"sessionOperationsPerSecond":0}`, codeCFG5},
		{v1alpha1.PolicyTypeAIGuardrail, "no detectors", `{}`, codeCFG5},
		{v1alpha1.PolicyTypeAIGuardrail, "detectors written empty", `{"detectors":[]}`, codeCFG5},
		{v1alpha1.PolicyTypeAIGuardrail, "a detector that looks for nothing", `{"detectors":[{"name":"a"}]}`, codeCFG5},
		{v1alpha1.PolicyTypeAIGuardrail, "a detector of two kinds", `{"detectors":[{"name":"a","pattern":"x","denyList":["y"]}]}`, codeCFG5},
		{v1alpha1.PolicyTypeAIGuardrail, "a pattern that is not RE2", `{"detectors":[{"name":"a","pattern":"(?=x)y"}]}`, codeCFG5},
		{v1alpha1.PolicyTypeAIGuardrail, "an empty phrase", `{"detectors":[{"name":"a","denyList":[""]}]}`, codeCFG5},
		{v1alpha1.PolicyTypeAIGuardrail, "a phrase over 1 KiB", `{"detectors":[{"name":"a","denyList":["` + strings.Repeat("x", 1025) + `"]}]}`, codeCFG5},
		{v1alpha1.PolicyTypeAIGuardrail, "patterns over the limit together", `{"detectors":[{"name":"a","pattern":"(?:` + strings.Repeat("a", 33) + `){1000}"}]}`, codeCFG5},
		{v1alpha1.PolicyTypeAIGuardrail, "a moderation without time", `{"detectors":[{"name":"a","moderation":{"provider":"` + aiModerator + `","model":"m","timeout":"0s"}}]}`, codeCFG5},
		{v1alpha1.PolicyTypeAIGuardrail, "a moderation beside action redact", `{"detectors":[{"name":"a","moderation":{"provider":"` + aiModerator + `","model":"m"}}],"action":"redact"}`, codeCFG5},
		{v1alpha1.PolicyTypeAISemanticCache, "no embedding", `{}`, codeCFG5},
		{v1alpha1.PolicyTypeAISemanticCache, "an embedding of no provider", `{"embedding":{"model":"embed","dimensions":768}}`, codeCFG5},
		{v1alpha1.PolicyTypeAISemanticCache, "an embedding by no model", `{"embedding":{"provider":"local","dimensions":768}}`, codeCFG5},
		{v1alpha1.PolicyTypeAISemanticCache, "vectors of no length", `{"embedding":{"provider":"local","model":"embed"}}`, codeCFG5},
		{v1alpha1.PolicyTypeAISemanticCache, "vectors without a value", `{"embedding":{"provider":"local","model":"embed","dimensions":0}}`, codeCFG5},
		{v1alpha1.PolicyTypeAISemanticCache, "vectors of 4097 values", `{"embedding":{"provider":"local","model":"embed","dimensions":4097}}`, codeCFG5},
		{v1alpha1.PolicyTypeAISemanticCache, "an embedding without time", `{"embedding":{"provider":"local","model":"embed","dimensions":768,"timeout":"0s"}}`, codeCFG5},
		{v1alpha1.PolicyTypeAISemanticCache, "key does not compile", `{"key":"consumer.name +","embedding":{"provider":"local","model":"embed","dimensions":768}}`, codeCEL},
		{v1alpha1.PolicyTypeAISemanticCache, "key not a string", `{"key":"1","embedding":{"provider":"local","model":"embed","dimensions":768}}`, codeCEL},
		{v1alpha1.PolicyTypeAISemanticCache, "key reads the response", `{"key":"string(response.status)","embedding":{"provider":"local","model":"embed","dimensions":768}}`, codeCEL},
	}
}

// limits returns n distinct limits[] entries.
func limits(n int) []string {
	var out []string
	for i := range n {
		out = append(out, `{"requests":`+strconv.Itoa(i+1)+`,"window":"1s"}`)
	}
	return out
}

// budgets returns n distinct limits[] entries of ai.token-budget.
func budgets(n int) []string {
	var out []string
	for i := range n {
		out = append(out, `{"tokens":1,"window":"`+strconv.Itoa(i+1)+`s"}`)
	}
	return out
}

// TestValidConfigsBuild: a config validation accepts builds at every
// attachment the effective chains run.
func TestValidConfigsBuild(t *testing.T) {
	h := newHarness(t)
	for _, c := range validCases() {
		t.Run(string(c.typ)+"/"+c.name, func(t *testing.T) {
			o := h.run(t, c.typ, c.config)
			if !o.validated {
				t.Fatalf("validation refuses the config: %s", o.describe())
			}
			if len(o.builds) == 0 {
				t.Fatalf("no effective chain runs the Policy: %s", o.describe())
			}
			for _, b := range o.builds {
				if b.err != nil {
					t.Errorf("Build at %s refuses a validated config: %v", b.scope, b.err)
				}
			}
		})
	}
}

// TestBuildRefusalsAreFindings: every config a Factory refuses under an
// offline code is a validation finding with that code about the same
// Policy, so the Bundle has no Revision and never reaches a Node.
func TestBuildRefusalsAreFindings(t *testing.T) {
	h := newHarness(t)
	for _, c := range refusedCases() {
		t.Run(string(c.typ)+"/"+c.name, func(t *testing.T) {
			o := h.run(t, c.typ, c.config)
			if o.validated {
				t.Fatalf("validation accepts a config Build refuses: %s", o.describe())
			}
			err := o.firstBuild()
			if got := codeOf(err); got != c.code {
				t.Errorf("Build = %v (code %q), want a refusal with %s", err, got, c.code)
			}
			if !slices.ContainsFunc(o.findings, func(d diag.Diagnostic) bool { return d.Code == c.code }) {
				t.Errorf("no %s finding about the Policy: %s", c.code, o.describe())
			}
		})
	}
}

// TestCasesCoverEveryFactory: every type the table builds has a valid
// case, so TestValidConfigsBuild and the fuzz seeds reach its Factory.
func TestCasesCoverEveryFactory(t *testing.T) {
	h := newHarness(t)
	covered := map[v1alpha1.PolicyType]bool{}
	for _, c := range validCases() {
		covered[c.typ] = true
	}
	for _, e := range h.reg.Entries() {
		if _, ok := h.filters.Factory(e.Type); ok && !covered[e.Type] {
			t.Errorf("%s has a Factory but no valid case", e.Type)
		}
	}
}

// fuzzTypes are the types FuzzBuildRefusalsAreFindings draws from, by
// index, and the index of each.
func fuzzTypes() ([]v1alpha1.PolicyType, map[v1alpha1.PolicyType]uint8) {
	var out []v1alpha1.PolicyType
	index := map[v1alpha1.PolicyType]uint8{}
	var next uint8
	for _, c := range append(validCases(), refusedCases()...) {
		if _, ok := index[c.typ]; !ok {
			out = append(out, c.typ)
			index[c.typ] = next
			next++
		}
	}
	return out, index
}

// FuzzBuildRefusalsAreFindings: for any config text of any type the table
// builds, a Bundle validation accepts is built by every Factory at every
// attachment without a refusal under an offline code; a refusal under a
// code that follows the digest, such as a secret the Node cannot resolve
// (RZ-CFG-026), is the Node's to report.
func FuzzBuildRefusalsAreFindings(f *testing.F) {
	types, index := fuzzTypes()
	for _, c := range append(validCases(), refusedCases()...) {
		f.Add(index[c.typ], c.config)
	}
	h := newHarness(f)
	f.Fuzz(func(t *testing.T, i uint8, config string) {
		typ := types[int(i)%len(types)]
		o := h.run(t, typ, config)
		if !o.validated {
			return
		}
		for _, b := range o.builds {
			if code := codeOf(b.err); b.err != nil && (code == "" || offline(code)) {
				t.Errorf("%s: Build at %s refuses a validated config with %v: %s", typ, b.scope, b.err, o.describe())
			}
		}
	})
}
