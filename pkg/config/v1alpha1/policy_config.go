// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package v1alpha1

// The config of each Policy type. A config whose fields the Configuration
// model registers as its feature document authored them is closed. A config
// of which the Configuration model fixes only the fields it uses, or none,
// is open (+ruralz:open): its feature document may author more fields, which
// stay unchecked until they are registered.

// AuthJWTConfig is the config of an auth.jwt Policy.
// +ruralz:policyType=auth.jwt
// +ruralz:open
type AuthJWTConfig struct {
	// Issuers are the accepted token issuers; the token's iss selects exactly one.
	// +ruralz:required
	// +ruralz:minItems=1
	// +ruralz:list=map,key=issuer
	Issuers []JWTIssuer `json:"issuers"`
	// Challenge is what a 401 of this Policy tells an OAuth 2.0 client that has to get a token first, in the parameters of its WWW-Authenticate field.
	// +ruralz:since=3
	Challenge *JWTChallenge `json:"challenge,omitempty"`
}

// JWTChallenge holds the parameters that an auth.jwt Policy adds to the Bearer
// challenge of its 401. It sets at least one.
// +ruralz:minProperties=1
type JWTChallenge struct {
	// ResourceMetadata is the https URL of the document that names the authorization servers of this resource (RFC 9728), sent as resource_metadata.
	// +ruralz:since=3
	ResourceMetadata *string `json:"resourceMetadata,omitempty"`
	// Scopes are the scopes that a client asks a token for (RFC 6750), sent as scope.
	// +ruralz:list=set
	// +ruralz:since=3
	Scopes []string `json:"scopes,omitempty"`
}

// JWTIssuer is one accepted token issuer.
// +ruralz:open
type JWTIssuer struct {
	// Issuer is the expected iss claim.
	// +ruralz:required
	Issuer string `json:"issuer"`
	// JWKSURL is the issuer's JWKS endpoint; it MUST be https (RZ-CFG-037).
	// +ruralz:required
	JWKSURL string `json:"jwksUrl"`
	// Audiences are the accepted aud values.
	// +ruralz:required
	// +ruralz:minItems=1
	// +ruralz:list=set
	Audiences []string `json:"audiences"`
}

// AuthAPIKeyConfig is the config of an auth.api-key Policy.
// +ruralz:policyType=auth.api-key
// +ruralz:open
type AuthAPIKeyConfig struct {
	// Header names the request header that carries the API key, matched case-insensitively; the key is matched against Consumer apiKeys by hash.
	// +ruralz:default=x-api-key
	Header *string `json:"header,omitempty"`
}

// AuthBasicConfig is the config of an auth.basic Policy; it has no fields
// and reads Authorization: Basic.
// +ruralz:policyType=auth.basic
type AuthBasicConfig struct{}

// AuthMTLSConfig is the config of an auth.mtls Policy.
// +ruralz:policyType=auth.mtls
type AuthMTLSConfig struct {
	// CACertificate verifies client certificates.
	// +ruralz:required
	// +ruralz:secret
	// +ruralz:impact=security
	CACertificate SecretValue `json:"caCertificate"`
	// Subjects are the accepted certificate identities.
	// +ruralz:list=set
	Subjects []CertificateSubject `json:"subjects,omitempty"`
	// CRL is a certificate revocation list.
	// +ruralz:secret
	// +ruralz:impact=security
	CRL *SecretValue `json:"crl,omitempty"`
}

// JWTSignAlgorithm is the JWS algorithm of an auth.jwt-sign Policy
// (RFC 7518, RFC 8037).
type JWTSignAlgorithm string

// JWT signing algorithms.
const (
	// JWTSignAlgorithmRS256 is RSASSA-PKCS1-v1_5 with SHA-256, signed with an RSA key of 2,048 bits or more.
	JWTSignAlgorithmRS256 JWTSignAlgorithm = "RS256"
	// JWTSignAlgorithmPS256 is RSASSA-PSS with SHA-256 and MGF1 with SHA-256, signed with an RSA key of 2,048 bits or more.
	JWTSignAlgorithmPS256 JWTSignAlgorithm = "PS256"
	// JWTSignAlgorithmES256 is ECDSA with SHA-256, signed with a P-256 key.
	JWTSignAlgorithmES256 JWTSignAlgorithm = "ES256"
	// JWTSignAlgorithmEdDSA is EdDSA, signed with an Ed25519 key.
	JWTSignAlgorithmEdDSA JWTSignAlgorithm = "EdDSA"
)

// AuthJWTSignConfig is the config of an auth.jwt-sign Policy, which signs
// JWTs into the buffered Upstream response in onResponse: exactly one of
// paths, whose matched JSON objects each become a compact JWS of those
// claims, and claims, which builds one token's claims, written at target.
// target with paths, or claims without target, is RZ-CFG-005.
// +ruralz:policyType=auth.jwt-sign
// +ruralz:exactlyOneOf=paths,claims
type AuthJWTSignConfig struct {
	// Paths are body dot paths, applied in order: each JSON object a path matches is replaced by a compact JWS whose claims are that object; a match that is not an object fails the Policy.
	// +ruralz:minItems=1
	// +ruralz:list=atomic
	// +ruralz:since=1
	Paths []string `json:"paths,omitempty"`
	// Claims builds the claims of one token from response, consumer and auth: a map, written as JSON.
	// +ruralz:cel=response,consumer,auth:dyn
	// +ruralz:since=1
	Claims string `json:"claims,omitempty"`
	// Target is the body dot path where the token claims builds is written, creating missing objects; required with claims, and not allowed with paths.
	// +ruralz:since=1
	Target string `json:"target,omitempty"`
	// SigningKey is the private key the Node signs with: a JWK or an unencrypted PEM key that fits algorithm.
	// +ruralz:required
	// +ruralz:secret
	// +ruralz:impact=security
	// +ruralz:since=1
	SigningKey SecretValue `json:"signingKey"`
	// Algorithm is the JWS algorithm: RS256, PS256, ES256 or EdDSA.
	// +ruralz:required
	// +ruralz:since=1
	Algorithm JWTSignAlgorithm `json:"algorithm"`
	// KeyID is the kid header of every token the Policy signs; absent, tokens carry no kid.
	// +ruralz:since=1
	KeyID string `json:"keyId,omitempty"`
}

// CertificateSubject names a certificate by exactly one of subject or
// uriSan, a non-empty string.
// +ruralz:exactlyOneOf=subject,uriSan
type CertificateSubject struct {
	// Subject is the certificate subject distinguished name; it is not empty.
	// +ruralz:minLength=1
	Subject string `json:"subject,omitempty"`
	// URISAN is a URI subject alternative name, such as a SPIFFE ID; it is not empty.
	// +ruralz:minLength=1
	URISAN string `json:"uriSan,omitempty"`
}

// AuthzCELConfig is the config of an authz.cel Policy.
// +ruralz:policyType=authz.cel
// +ruralz:open
type AuthzCELConfig struct {
	// Rule allows the request when true; it is not empty.
	// +ruralz:required
	// +ruralz:cel=request,source,route,consumer,auth,now,region:bool
	// +ruralz:celSince=region:4
	Rule string `json:"rule"`
}

// AuthzOPAConfig is the config of an authz.opa Policy: exactly one of an
// inline Rego module and a signed OCI policy artifact pinned by digest, the
// query that decides, inline data beside a module only, and readsBody
// beside a bundle only; any other combination is RZ-CFG-005.
// +ruralz:policyType=authz.opa
// +ruralz:exactlyOneOf=module,bundle
// +ruralz:atMostOneOf=data,bundle
// +ruralz:atMostOneOf=readsBody,module
type AuthzOPAConfig struct {
	// Module is an inline Rego module, compiled with the Revision; it may read only allowlisted pure built-ins, and a module that fails to compile is RZ-CFG-053.
	// +ruralz:minLength=1
	// +ruralz:since=1
	Module string `json:"module,omitempty"`
	// Bundle is an OCI policy artifact holding Rego modules and data, pinned by digest, as in registry.example/policies/orders:1.2@sha256:<64 hex>; the tag is informational. It is fetched by digest and verified under the Plugin trust policy (RZ-CFG-054).
	// +ruralz:pattern=^[^\s@]+/[^\s@]+@sha256:[0-9a-f]{64}$
	// +ruralz:impact=security
	// +ruralz:since=1
	Bundle string `json:"bundle,omitempty"`
	// Query is the Rego reference that decides, such as data.ruralz.allow: only true allows, and false, undefined or a value that is not a boolean denies.
	// +ruralz:required
	// +ruralz:minLength=1
	// +ruralz:since=1
	Query string `json:"query"`
	// Data is an inline JSON document served as data, beside module only.
	// +ruralz:since=1
	Data map[string]any `json:"data,omitempty"`
	// ReadsBody declares that the bundle's Rego reads input.request.body, so the Policy decides in onRequestBody, where the decoded request body is a gate; beside bundle only, since an inline module is analyzed instead.
	// +ruralz:since=1
	ReadsBody *bool `json:"readsBody,omitempty"`
}

// AuthzCedarConfig is the config of an authz.cedar Policy: exactly one of
// inline Cedar policy text and a signed OCI policy artifact pinned by
// digest, inline entities beside the policy text only, and readsBody beside
// a bundle only; any other combination is RZ-CFG-005.
// +ruralz:policyType=authz.cedar
// +ruralz:exactlyOneOf=policies,bundle
// +ruralz:atMostOneOf=entities,bundle
// +ruralz:atMostOneOf=readsBody,policies
type AuthzCedarConfig struct {
	// Policies is inline Cedar policy text, parsed with the Revision; text that fails to parse is RZ-CFG-053.
	// +ruralz:minLength=1
	// +ruralz:since=1
	Policies string `json:"policies,omitempty"`
	// Bundle is an OCI policy artifact holding Cedar policies and entities, pinned by digest, as in registry.example/policies/orders:1.2@sha256:<64 hex>; the tag is informational. It is fetched by digest and verified under the Plugin trust policy (RZ-CFG-054).
	// +ruralz:pattern=^[^\s@]+/[^\s@]+@sha256:[0-9a-f]{64}$
	// +ruralz:impact=security
	// +ruralz:since=1
	Bundle string `json:"bundle,omitempty"`
	// Entities are inline Cedar entities, beside policies only.
	// +ruralz:list=atomic
	// +ruralz:since=1
	Entities []CedarEntity `json:"entities,omitempty"`
	// ReadsBody declares that the bundle's policies read context.request.body, so the Policy decides in onRequestBody, where the decoded request body is a gate; beside bundle only, since inline policies are analyzed instead.
	// +ruralz:since=1
	ReadsBody *bool `json:"readsBody,omitempty"`
}

// CedarEntity is one Cedar entity in Cedar's entity JSON form: its uid,
// its attributes and its parents.
type CedarEntity struct {
	// UID names the entity.
	// +ruralz:required
	// +ruralz:since=1
	UID CedarEntityUID `json:"uid"`
	// Attrs are the entity's attributes in Cedar's JSON value form: an entity reference is written {"__entity": {"type": ..., "id": ...}} and an extension value {"__extn": {"fn": ..., "arg": ...}}.
	// +ruralz:since=1
	Attrs map[string]any `json:"attrs,omitempty"`
	// Parents are the entities this one is a member of.
	// +ruralz:list=atomic
	// +ruralz:since=1
	Parents []CedarEntityUID `json:"parents,omitempty"`
}

// CedarEntityUID names a Cedar entity by its type and id.
type CedarEntityUID struct {
	// Type is the entity type, such as Ruralz::Consumer or a namespaced type of the policies.
	// +ruralz:required
	// +ruralz:minLength=1
	// +ruralz:since=1
	Type string `json:"type"`
	// ID is the entity id.
	// +ruralz:required
	// +ruralz:since=1
	ID string `json:"id"`
}

// AuthzIPConfig is the config of an authz.ip Policy. Both lists empty is
// RZ-CFG-005.
// +ruralz:policyType=authz.ip
// +ruralz:atLeastOneOf=allow,deny
type AuthzIPConfig struct {
	// Allow lists CIDRs or bare addresses to allow.
	// +ruralz:list=set
	Allow []string `json:"allow,omitempty"`
	// Deny lists CIDRs or bare addresses to deny.
	// +ruralz:list=set
	Deny []string `json:"deny,omitempty"`
}

// AuthzGeoIPConfig is the config of an authz.geoip Policy. Both lists empty
// is RZ-CFG-005.
// +ruralz:policyType=authz.geoip
// +ruralz:atLeastOneOf=allow,deny
type AuthzGeoIPConfig struct {
	// Allow lists ISO 3166-1 alpha-2 country codes to allow.
	// +ruralz:list=set
	Allow []CountryCode `json:"allow,omitempty"`
	// Deny lists ISO 3166-1 alpha-2 country codes to deny.
	// +ruralz:list=set
	Deny []CountryCode `json:"deny,omitempty"`
}

// CountryCode is an ISO 3166-1 alpha-2 country code.
// +ruralz:pattern=^[A-Z]{2}$
type CountryCode string

// RateLimitConfig is the config of a ratelimit Policy. More than 8 limits,
// two limits with equal requests and window, a window below 1ms or not in
// whole milliseconds, a window divided by requests below 1µs, and a
// perNodeCeiling or burst above requests are RZ-CFG-005.
// +ruralz:policyType=ratelimit
type RateLimitConfig struct {
	// Key partitions the limit, for example per Consumer; absent, or an empty result, puts every request of the Policy in one partition.
	// +ruralz:cel=request,source,route,consumer,auth,now,region:string
	// +ruralz:celSince=region:4
	Key string `json:"key,omitempty"`
	// Limits are the enforced windows, 1 to 8.
	// +ruralz:required
	// +ruralz:minItems=1
	// +ruralz:list=atomic
	Limits []RateLimit `json:"limits"`
	// Cost is the number of tokens a request takes from every applied limit, at least 1; a runtime error or a smaller value applies failureMode.
	// +ruralz:default="1"
	// +ruralz:cel=request,source,route,consumer,auth,now,region:int
	// +ruralz:celSince=region:4
	Cost *string `json:"cost,omitempty"`
	// ResponseHeaders selects the RateLimit-Policy and RateLimit response fields the Policy records: ietf records them, none records nothing, though a 429 of the Policy still carries Retry-After.
	// +ruralz:default=ietf
	ResponseHeaders *RateLimitResponseHeaders `json:"responseHeaders,omitempty"`
	// LocalOnly keeps the limit in each Node's local buckets and never calls the State Store, so a Cell admits at most the Node count times the per-Node ceiling per window, even when the State Store is healthy.
	// +ruralz:default=false
	LocalOnly *bool `json:"localOnly,omitempty"`
}

// RateLimitResponseHeaders selects the RateLimit response fields a
// ratelimit Policy records.
type RateLimitResponseHeaders string

// RateLimit response field choices.
const (
	// RateLimitResponseHeadersIETF records the RateLimit-Policy and RateLimit fields of draft-ietf-httpapi-ratelimit-headers.
	RateLimitResponseHeadersIETF RateLimitResponseHeaders = "ietf"
	// RateLimitResponseHeadersNone records no RateLimit field.
	RateLimitResponseHeadersNone RateLimitResponseHeaders = "none"
)

// RateLimit is one limit window.
type RateLimit struct {
	// Requests is the number of requests allowed per window.
	// +ruralz:required
	// +ruralz:minimum=1
	Requests int64 `json:"requests"`
	// Window is the window length, at least 1ms in whole milliseconds.
	// +ruralz:required
	Window Duration `json:"window"`
	// PerNodeCeiling caps one Node's share, 1 to requests; unset means derived.
	// +ruralz:minimum=1
	PerNodeCeiling *int64 `json:"perNodeCeiling,omitempty"`
	// Burst is 0 to requests; default requests.
	// +ruralz:minimum=0
	Burst *int64 `json:"burst,omitempty"`
	// When applies the limit only to requests for which it is true; absent, the limit always applies.
	// +ruralz:cel=request,source,route,consumer,auth,now,region:bool
	// +ruralz:celSince=region:4
	When string `json:"when,omitempty"`
}

// QuotaConfig is the config of a quota Policy.
// +ruralz:policyType=quota
type QuotaConfig struct {
	// ConsumerQuota names a Consumer quota with unit requests.
	// +ruralz:required
	ConsumerQuota string `json:"consumerQuota"`
	// Key partitions the quota.
	// +ruralz:default=consumer.name
	// +ruralz:cel=request,source,route,consumer,auth,now,region:string
	// +ruralz:celSince=region:4
	Key *string `json:"key,omitempty"`
	// Cost is the number of units a request reserves, at least 1, and a refund returns; a runtime error or a smaller value applies failureMode, and a cost above the units left in the window is denied, reserving nothing.
	// +ruralz:default="1"
	// +ruralz:cel=request,source,route,consumer,auth,now,region:int
	// +ruralz:celSince=region:4
	Cost *string `json:"cost,omitempty"`
}

// ValidationJSONSchemaConfig is the config of a validation.json-schema
// Policy, which validates JSON request bodies (400 RZ-RT-009 on failure).
// +ruralz:policyType=validation.json-schema
type ValidationJSONSchemaConfig struct {
	// Schema is the inline JSON Schema (draft 2020-12) a request body must match: an object or a boolean. Its $ref resolves only within the document, formats are annotations, patterns are RE2, and an invalid schema is RZ-CFG-005. Environment substitution applies to its strings, so a literal ${ is written $${.
	// +ruralz:required
	Schema JSONSchemaDocument `json:"schema"`
}

// ValidationGraphQLConfig is the config of a validation.graphql Policy: the
// limits of each GraphQL operation, its persisted-query rules and the bounds
// of a session. The defaults apply to every Route that serves GraphQL, with
// or without the Policy.
// +ruralz:policyType=validation.graphql
type ValidationGraphQLConfig struct {
	// MaxDepth is the most levels of nested fields an operation may select, those below __schema and __type aside.
	// +ruralz:default=12
	// +ruralz:minimum=1
	// +ruralz:since=2
	MaxDepth *int32 `json:"maxDepth,omitempty"`
	// MaxAliases is the most aliases an operation may hold.
	// +ruralz:default=30
	// +ruralz:minimum=0
	// +ruralz:since=2
	MaxAliases *int32 `json:"maxAliases,omitempty"`
	// MaxFields is the most fields an operation may select, its fragments expanded.
	// +ruralz:default=1000
	// +ruralz:minimum=1
	// +ruralz:since=2
	MaxFields *int32 `json:"maxFields,omitempty"`
	// MaxComplexity is the highest static cost of an operation planned against a supergraph.
	// +ruralz:default=5000
	// +ruralz:minimum=1
	// +ruralz:since=2
	MaxComplexity *int32 `json:"maxComplexity,omitempty"`
	// DefaultListSize is the length the static cost assumes for a list without a size of its own.
	// +ruralz:default=10
	// +ruralz:minimum=1
	// +ruralz:since=2
	DefaultListSize *int32 `json:"defaultListSize,omitempty"`
	// Introspection lets clients read the schema.
	// +ruralz:default=true
	// +ruralz:impact=security
	// +ruralz:since=2
	Introspection *bool `json:"introspection,omitempty"`
	// AutomaticPersistedQueries lets clients register an operation by its hash and send the hash alone afterwards.
	// +ruralz:default=true
	// +ruralz:since=2
	AutomaticPersistedQueries *bool `json:"automaticPersistedQueries,omitempty"`
	// TrustedDocuments is a JSON object from the lower-case hexadecimal SHA-256 of a document to that document, pinned by digest; with it, only its documents run.
	// +ruralz:impact=security
	// +ruralz:since=2
	TrustedDocuments *PinnedContent `json:"trustedDocuments,omitempty"`
	// MaxSessionOperations is the most operations one WebSocket session may have open at once.
	// +ruralz:default=20
	// +ruralz:minimum=1
	// +ruralz:since=2
	MaxSessionOperations *int32 `json:"maxSessionOperations,omitempty"`
	// SessionOperationsPerSecond is the most operations one WebSocket session may start per second.
	// +ruralz:default=10
	// +ruralz:minimum=1
	// +ruralz:since=2
	SessionOperationsPerSecond *int32 `json:"sessionOperationsPerSecond,omitempty"`
	// KeepAlive is how long a GraphQL session or event stream may be silent before the Node sends its client a message without content, so that no proxy between them cuts it; at least 1s (RZ-CFG-005), or 0 to send none.
	// +ruralz:default=15s
	// +ruralz:since=3
	KeepAlive *Duration `json:"keepAlive,omitempty"`
}

// CORSConfig is the config of a cors Policy. allowCredentials true with "*"
// or "null" in allowOrigins, or with "*" in allowHeaders or exposeHeaders,
// is RZ-CFG-005.
// +ruralz:policyType=cors
type CORSConfig struct {
	// AllowOrigins are the allowed origins, matched exactly: "*" allows any origin, and every other entry is a serialized origin such as https://shop.example (lower-case scheme and host, no default port, no path) or null, else RZ-CFG-005.
	// +ruralz:list=set
	AllowOrigins []string `json:"allowOrigins,omitempty"`
	// AllowMethods are the allowed methods, matched exactly.
	// +ruralz:list=set
	AllowMethods []string `json:"allowMethods,omitempty"`
	// AllowHeaders are the request header names a preflight may ask for, matched ignoring case; "*" allows any. Without them only CORS-safelisted request headers are allowed.
	// +ruralz:list=set
	AllowHeaders []string `json:"allowHeaders,omitempty"`
	// AllowCredentials lets a browser send cookies, HTTP authentication or a client certificate and read the response, and lets a page of another origin open a WebSocket session with them; absent means false.
	AllowCredentials *bool `json:"allowCredentials,omitempty"`
	// MaxAge is how long a browser may cache a preflight answer, sent in whole seconds; absent sends no Access-Control-Max-Age.
	MaxAge *Duration `json:"maxAge,omitempty"`
	// ExposeHeaders are the response header names a page may read beyond the CORS-safelisted ones; "*" exposes all.
	// +ruralz:list=set
	ExposeHeaders []string `json:"exposeHeaders,omitempty"`
}

// CacheConfig is the config of a cache (Response Cache) Policy.
// +ruralz:policyType=cache
// +ruralz:open
type CacheConfig struct {
	// Key partitions entries, for example per Consumer.
	// +ruralz:cel=request,source,route,consumer,auth,now,region:string
	// +ruralz:celSince=region:4
	Key string `json:"key,omitempty"`
}

// HeadersConfig is the config of a headers Policy. Each side applies its
// remove, then set, then add entries; more than 32 entries across all lists
// is RZ-CFG-005.
// +ruralz:policyType=headers
type HeadersConfig struct {
	// Request edits request headers.
	Request *HeaderRequestOps `json:"request,omitempty"`
	// Response edits response headers.
	Response *HeaderResponseOps `json:"response,omitempty"`
}

// HeaderRequestOps are request header operations.
type HeaderRequestOps struct {
	// Set replaces every field line of each named request header with one line.
	// +ruralz:list=map,key=name
	Set []HeaderRequestSet `json:"set,omitempty"`
	// Add appends one request header field line per entry, keeping existing lines.
	// +ruralz:list=atomic
	Add []HeaderRequestSet `json:"add,omitempty"`
	// Remove deletes every field line of each named request header.
	// +ruralz:list=set
	Remove []string `json:"remove,omitempty"`
}

// HeaderRequestSet is one request header entry of set or add: a name and
// exactly one of value or valueExpression.
// +ruralz:exactlyOneOf=value,valueExpression
type HeaderRequestSet struct {
	// Name is the header name.
	// +ruralz:required
	Name string `json:"name"`
	// Value is a literal value; it may be empty.
	Value *string `json:"value,omitempty"`
	// ValueExpression computes the value; it is not empty.
	// +ruralz:cel=request,source,route,consumer,auth,now,region:string
	// +ruralz:celSince=region:4
	ValueExpression string `json:"valueExpression,omitempty"`
}

// HeaderResponseOps are response header operations.
type HeaderResponseOps struct {
	// Set replaces every field line of each named response header with one line.
	// +ruralz:list=map,key=name
	Set []HeaderResponseSet `json:"set,omitempty"`
	// Add appends one response header field line per entry, keeping existing lines.
	// +ruralz:list=atomic
	Add []HeaderResponseSet `json:"add,omitempty"`
	// Remove deletes every field line of each named response header.
	// +ruralz:list=set
	Remove []string `json:"remove,omitempty"`
}

// HeaderResponseSet is one response header entry of set or add: a name and
// exactly one of value or valueExpression.
// +ruralz:exactlyOneOf=value,valueExpression
type HeaderResponseSet struct {
	// Name is the header name.
	// +ruralz:required
	Name string `json:"name"`
	// Value is a literal value; it may be empty.
	Value *string `json:"value,omitempty"`
	// ValueExpression computes the value; it is not empty.
	// +ruralz:cel=request,source,route,consumer,auth,now,response,upstream,region:string
	// +ruralz:celSince=region:4
	ValueExpression string `json:"valueExpression,omitempty"`
}

// TransformRequestTarget is what a transform.request set or remove entry
// edits.
type TransformRequestTarget string

// Request transform targets.
const (
	// TransformRequestTargetHeader is a request header.
	TransformRequestTargetHeader TransformRequestTarget = "header"
	// TransformRequestTargetQuery is a query parameter.
	TransformRequestTargetQuery TransformRequestTarget = "query"
	// TransformRequestTargetBody is a field of the JSON body.
	TransformRequestTargetBody TransformRequestTarget = "body"
	// TransformRequestTargetPath is the forwarded request path, which only
	// a set entry without a name rewrites.
	TransformRequestTargetPath TransformRequestTarget = "path"
)

// TransformResponseTarget is what a transform.response set or remove entry
// edits.
type TransformResponseTarget string

// Response transform targets.
const (
	// TransformResponseTargetHeader is a response header.
	TransformResponseTargetHeader TransformResponseTarget = "header"
	// TransformResponseTargetBody is a field of the JSON body.
	TransformResponseTargetBody TransformResponseTarget = "body"
)

// ArrayOpKind is a JSON array operation.
type ArrayOpKind string

// Array operations.
const (
	// ArrayOpMove takes the value at from, or the array of a * path's
	// matches, out of the body and writes it at to.
	ArrayOpMove ArrayOpKind = "move"
	// ArrayOpAppend adds the value or matches at from to the end of the
	// array at to, keeping from.
	ArrayOpAppend ArrayOpKind = "append"
	// ArrayOpDelete removes the elements from names from their array.
	ArrayOpDelete ArrayOpKind = "delete"
)

// TransformRequestConfig is the config of a transform.request Policy. It
// applies body, then arrayOps, set, remove and replace, each list in order,
// and every CEL field reads the request as it reached the Policy. More than
// 32 entries across set, remove, arrayOps and replace is RZ-CFG-005.
// +ruralz:policyType=transform.request
type TransformRequestConfig struct {
	// Body computes the forwarded request body: a top-level string is written as its UTF-8 bytes, bytes as they are, and any other value as JSON. A string under a JSON contentType must be one JSON value.
	// +ruralz:cel=request,source,route,consumer,auth,now,upstream,region:dyn
	// +ruralz:celSince=region:4
	Body string `json:"body,omitempty"`
	// ContentType is the Content-Type set whenever body is set; an RFC 9110 media type, else RZ-CFG-005.
	// +ruralz:default=application/json
	ContentType *string `json:"contentType,omitempty"`
	// Set sets headers or query parameters to a computed string, rewrites the forwarded path, or writes computed JSON values at body paths, creating missing objects.
	// +ruralz:list=atomic
	Set []TransformRequestSet `json:"set,omitempty"`
	// Remove drops headers, every occurrence of a query parameter, or body paths.
	// +ruralz:list=atomic
	Remove []TransformRequestRemove `json:"remove,omitempty"`
	// ArrayOps move, append or delete JSON values at body paths.
	// +ruralz:list=atomic
	ArrayOps []ArrayOp `json:"arrayOps,omitempty"`
	// Replace rewrites matches in the strings at a body path, or in the raw body, with an RE2 or a literal pattern.
	// +ruralz:list=atomic
	Replace []Replace `json:"replace,omitempty"`
}

// TransformRequestSet sets one request value: a header, a query parameter,
// a body field, or the forwarded path. At most one entry has target path,
// and it takes no name.
// +ruralz:requiredIf=name,target=header
// +ruralz:requiredIf=name,target=query
// +ruralz:requiredIf=name,target=body
type TransformRequestSet struct {
	// Target is header, query, body or path.
	// +ruralz:required
	Target TransformRequestTarget `json:"target"`
	// Name is the header name, the query parameter name or the body dot path; target path takes none.
	Name string `json:"name,omitempty"`
	// ValueExpression computes the value: a string for targets header, query and path, and any value for target body, written there as JSON.
	// +ruralz:required
	// +ruralz:cel=request,source,route,consumer,auth,now,upstream,region:dyn
	// +ruralz:celSince=region:4
	ValueExpression string `json:"valueExpression"`
}

// TransformRequestRemove removes one request value: a header, every
// occurrence of a query parameter, or a body path. Target path is
// RZ-CFG-005.
type TransformRequestRemove struct {
	// Target is header, query or body.
	// +ruralz:required
	Target TransformRequestTarget `json:"target"`
	// Name is the header name, the query parameter name or the body dot path.
	// +ruralz:required
	Name string `json:"name"`
}

// TransformResponseConfig is the config of a transform.response Policy. It
// applies body, then arrayOps, set, remove and replace, each list in order,
// and every CEL field reads the response as it reached the Policy. More
// than 32 entries across set, remove, arrayOps and replace is RZ-CFG-005.
// +ruralz:policyType=transform.response
type TransformResponseConfig struct {
	// Body computes the response body: a top-level string is written as its UTF-8 bytes, bytes as they are, and any other value as JSON. A string under a JSON contentType must be one JSON value.
	// +ruralz:cel=request,source,route,consumer,auth,now,response,upstream,region:dyn
	// +ruralz:celSince=region:4
	Body string `json:"body,omitempty"`
	// ContentType is the Content-Type set whenever body is set; an RFC 9110 media type, else RZ-CFG-005.
	// +ruralz:default=application/json
	ContentType *string `json:"contentType,omitempty"`
	// Set sets headers to a computed string, or writes computed JSON values at body paths, creating missing objects.
	// +ruralz:list=atomic
	Set []TransformResponseSet `json:"set,omitempty"`
	// Remove drops headers or body paths.
	// +ruralz:list=atomic
	Remove []TransformResponseRemove `json:"remove,omitempty"`
	// ArrayOps move, append or delete JSON values at body paths.
	// +ruralz:list=atomic
	ArrayOps []ArrayOp `json:"arrayOps,omitempty"`
	// Replace rewrites matches in the strings at a body path, or in the raw body, with an RE2 or a literal pattern.
	// +ruralz:list=atomic
	Replace []Replace `json:"replace,omitempty"`
}

// TransformResponseSet sets one response value: a header or a body field.
type TransformResponseSet struct {
	// Target is header or body.
	// +ruralz:required
	Target TransformResponseTarget `json:"target"`
	// Name is the header name or the body dot path.
	// +ruralz:required
	Name string `json:"name"`
	// ValueExpression computes the value: a string for target header, and any value for target body, written there as JSON.
	// +ruralz:required
	// +ruralz:cel=request,source,route,consumer,auth,now,response,upstream,region:dyn
	// +ruralz:celSince=region:4
	ValueExpression string `json:"valueExpression"`
}

// TransformResponseRemove removes one response value: a header or a body
// path.
type TransformResponseRemove struct {
	// Target is header or body.
	// +ruralz:required
	Target TransformResponseTarget `json:"target"`
	// Name is the header name or the body dot path.
	// +ruralz:required
	Name string `json:"name"`
}

// ArrayOp is one JSON array operation: move and append need from and to,
// and delete needs from and takes no to.
// +ruralz:requiredIf=from,op=move
// +ruralz:requiredIf=to,op=move
// +ruralz:requiredIf=from,op=append
// +ruralz:requiredIf=to,op=append
// +ruralz:requiredIf=from,op=delete
type ArrayOp struct {
	// Op is move, append or delete.
	// +ruralz:required
	Op ArrayOpKind `json:"op"`
	// From is the body dot path of the values the operation takes; a * segment matches every element of an array.
	From string `json:"from,omitempty"`
	// To is the body dot path the operation writes, without a * segment.
	To string `json:"to,omitempty"`
}

// Replace rewrites matches in the strings at a body path, or in the raw
// body. A pattern over 1 KiB, or one that is not valid RE2 unless literal is
// true, is RZ-CFG-005.
type Replace struct {
	// Path is the body dot path of the strings to rewrite; without it the raw body is rewritten.
	Path string `json:"path,omitempty"`
	// Pattern is an RE2 pattern, or plain text when literal is true.
	// +ruralz:required
	// +ruralz:maxLength=1024
	Pattern string `json:"pattern"`
	// Replacement replaces each match: $1 or $name refers to a group of an RE2 pattern (write ${1} as $${1}, which environment substitution requires), and with literal it is plain text.
	Replacement string `json:"replacement,omitempty"`
	// Literal treats pattern and replacement as plain text; absent means false.
	Literal *bool `json:"literal,omitempty"`
}

// OAuth2GrantType is how an auth.upstream-oauth2 Policy obtains its token.
type OAuth2GrantType string

// OAuth2 grant types.
const (
	// OAuth2GrantClientCredentials is the client credentials grant (RFC 6749) with clientId and clientSecret.
	OAuth2GrantClientCredentials OAuth2GrantType = "client-credentials"
	// OAuth2GrantJWTBearer is the JWT bearer grant (RFC 7523): an assertion signed with serviceAccountKey.
	OAuth2GrantJWTBearer OAuth2GrantType = "jwt-bearer"
	// OAuth2GrantMetadataServer asks the Compute Engine or GKE metadata server for a token of the workload's service account.
	OAuth2GrantMetadataServer OAuth2GrantType = "metadata-server"
	// OAuth2GrantTokenExchange exchanges subjectToken at a Security Token Service (RFC 8693).
	OAuth2GrantTokenExchange OAuth2GrantType = "token-exchange"
)

// AuthUpstreamOAuth2Config is the config of an auth.upstream-oauth2 Policy
// and the oauth2 credentials of an AIProvider, and those of a kafka Upstream
// have its fields too (MessagingOAuth2). The fields each grantType takes,
// which the type's check holds it to (RZ-CFG-005), are those its field
// descriptions name.
// +ruralz:policyType=auth.upstream-oauth2
// +ruralz:requiredIf=tokenUrl,grantType=jwt-bearer
// +ruralz:requiredIf=serviceAccountKey,grantType=jwt-bearer
// +ruralz:requiredIf=tokenUrl,grantType=token-exchange
// +ruralz:requiredIf=subjectToken,grantType=token-exchange
// +ruralz:requiredIf=workloadIdentityProvider,grantType=token-exchange
type AuthUpstreamOAuth2Config struct {
	// GrantType is how the token is obtained: client-credentials, jwt-bearer, metadata-server or token-exchange.
	// +ruralz:since=1
	// +ruralz:default=client-credentials
	// +ruralz:impact=security
	GrantType *OAuth2GrantType `json:"grantType,omitempty"`
	// TokenURL is the token endpoint and the only destination of clientSecret and subjectToken; it MUST be https (RZ-CFG-037). Required by every grantType but metadata-server, which takes none.
	// +ruralz:impact=security
	TokenURL *string `json:"tokenUrl,omitempty"`
	// ClientID is the OAuth2 client identifier; client-credentials only, and required there.
	ClientID *string `json:"clientId,omitempty"`
	// ClientSecret is the OAuth2 client secret; client-credentials only, and required there.
	// +ruralz:secret
	// +ruralz:impact=security
	ClientSecret *SecretValue `json:"clientSecret,omitempty"`
	// ServiceAccountKey is a service-account JSON key, which signs the jwt-bearer assertion and never leaves the Node; jwt-bearer only, and required there.
	// +ruralz:since=1
	// +ruralz:secret
	// +ruralz:impact=security
	ServiceAccountKey *SecretValue `json:"serviceAccountKey,omitempty"`
	// SubjectToken is the token token-exchange exchanges, such as a projected Kubernetes service account token, sent only to the origin of tokenUrl; token-exchange only, and required there.
	// +ruralz:since=1
	// +ruralz:secret
	// +ruralz:impact=security
	SubjectToken *SecretValue `json:"subjectToken,omitempty"`
	// SubjectTokenType is the RFC 8693 type of subjectToken; token-exchange only.
	// +ruralz:since=1
	// +ruralz:default=urn:ietf:params:oauth:token-type:jwt
	SubjectTokenType *string `json:"subjectTokenType,omitempty"`
	// WorkloadIdentityProvider is the full resource name of the workload identity provider, sent as the exchange's audience; token-exchange only, and required there.
	// +ruralz:since=1
	// +ruralz:impact=security
	WorkloadIdentityProvider string `json:"workloadIdentityProvider,omitempty"`
	// ServiceAccount is the email of the service account token-exchange impersonates for its access token, or for an ID token; token-exchange only.
	// +ruralz:since=1
	// +ruralz:impact=security
	ServiceAccount string `json:"serviceAccount,omitempty"`
	// Audience requests an ID token for this audience instead of an access token for scopes; jwt-bearer, metadata-server, and token-exchange with serviceAccount.
	// +ruralz:since=1
	Audience string `json:"audience,omitempty"`
	// Scopes are the requested scopes of an access token; not with audience.
	// +ruralz:list=set
	Scopes []string `json:"scopes,omitempty"`
	// Timeout bounds a token fetch.
	// +ruralz:default=2s
	Timeout *Duration `json:"timeout,omitempty"`
}

// SigV4Payload selects whether the payload is signed.
type SigV4Payload string

// SigV4 payload modes.
const (
	// SigV4PayloadSigned signs the payload hash.
	SigV4PayloadSigned SigV4Payload = "signed"
	// SigV4PayloadUnsigned sends UNSIGNED-PAYLOAD.
	SigV4PayloadUnsigned SigV4Payload = "unsigned"
)

// SigV4Credentials selects the source of the credentials an
// auth.upstream-sigv4 Policy signs with.
type SigV4Credentials string

// SigV4 credential sources.
const (
	// SigV4CredentialsStatic signs with static keys.
	SigV4CredentialsStatic SigV4Credentials = "static"
	// SigV4CredentialsWebIdentity exchanges a projected token at AWS STS
	// for a role's credentials.
	SigV4CredentialsWebIdentity SigV4Credentials = "web-identity"
	// SigV4CredentialsInstanceMetadata obtains the instance's credentials
	// from IMDSv2.
	SigV4CredentialsInstanceMetadata SigV4Credentials = "instance-metadata"
)

// AuthUpstreamSigV4Config is the config of an auth.upstream-sigv4 Policy:
// the region and service it signs for, its payload mode, and its
// credential source with the fields that source takes. A field the source
// does not take, or one it requires and misses, is RZ-CFG-005.
// +ruralz:policyType=auth.upstream-sigv4
// +ruralz:requiredIf=accessKeyId,credentials=static
// +ruralz:requiredIf=secretAccessKey,credentials=static
// +ruralz:requiredIf=roleArn,credentials=web-identity
type AuthUpstreamSigV4Config struct {
	// Region is the AWS region.
	// +ruralz:required
	Region string `json:"region"`
	// Service is the AWS service name.
	// +ruralz:required
	Service string `json:"service"`
	// Payload is signed or unsigned.
	// +ruralz:default=signed
	Payload *SigV4Payload `json:"payload,omitempty"`
	// Credentials is the source of the credentials the Node signs with: static keys, web-identity at AWS STS or the instance's credentials from IMDSv2, which works only where RURALZ_FETCH_ALLOW holds its link-local address.
	// +ruralz:required
	// +ruralz:impact=security
	// +ruralz:since=1
	Credentials SigV4Credentials `json:"credentials"`
	// AccessKeyID is the access key ID of static keys; with static only.
	// +ruralz:minLength=1
	// +ruralz:since=1
	AccessKeyID string `json:"accessKeyId,omitempty"`
	// SecretAccessKey is the secret access key of static keys, which never leaves the Node; with static only.
	// +ruralz:secret
	// +ruralz:impact=security
	// +ruralz:since=1
	SecretAccessKey *SecretValue `json:"secretAccessKey,omitempty"`
	// SessionToken is the session token of temporary static keys, sent only to the Upstream the Policy signs for; optional, with static only.
	// +ruralz:secret
	// +ruralz:impact=security
	// +ruralz:since=1
	SessionToken *SecretValue `json:"sessionToken,omitempty"`
	// RoleARN is the role web-identity assumes at AWS STS; with web-identity only.
	// +ruralz:minLength=1
	// +ruralz:impact=security
	// +ruralz:since=1
	RoleARN string `json:"roleArn,omitempty"`
	// WebIdentityTokenFile is the projected token web-identity reads before each exchange; absent, the EKS path /var/run/secrets/eks.amazonaws.com/serviceaccount/token. With web-identity only.
	// +ruralz:minLength=1
	// +ruralz:since=1
	WebIdentityTokenFile string `json:"webIdentityTokenFile,omitempty"`
}

// AITokenBudgetConfig is the config of an ai.token-budget Policy: exactly
// one of a Consumer quota and limits of its own, whose counters key names.
// More than 8 limits, two limits of one unit, or one currency, and one
// window, and a key without limits are RZ-CFG-005.
// +ruralz:policyType=ai.token-budget
// +ruralz:exactlyOneOf=consumerQuota,limits
// +ruralz:atMostOneOf=consumerQuota,key
type AITokenBudgetConfig struct {
	// ConsumerQuota names a Consumer quota with unit tokens or currency.
	// +ruralz:minLength=1
	ConsumerQuota string `json:"consumerQuota,omitempty"`
	// Key names the counter a request draws on, for example per tenant; with limits only. Without it every request of the Policy draws on one counter.
	// +ruralz:cel=request,source,route,consumer,auth,now,ai,region:string
	// +ruralz:celSince=region:4
	// +ruralz:since=2
	Key string `json:"key,omitempty"`
	// Limits are the budgets every request must fit, 1 to 8, in place of consumerQuota.
	// +ruralz:minItems=1
	// +ruralz:list=atomic
	// +ruralz:since=2
	Limits []TokenBudgetLimit `json:"limits,omitempty"`
}

// TokenBudgetLimit is one budget of an ai.token-budget Policy: tokens, or an
// amount in one currency, per fixed window or per UTC calendar month.
// +ruralz:exactlyOneOf=tokens,amount
// +ruralz:exactlyOneOf=tokens,currency
// +ruralz:exactlyOneOf=window,calendar
type TokenBudgetLimit struct {
	// Tokens is the number of LLM input plus output tokens allowed per window.
	// +ruralz:minimum=1
	// +ruralz:since=2
	Tokens *int64 `json:"tokens,omitempty"`
	// Amount is the cost allowed per window, a decimal string above zero with at most six decimals; it needs currency.
	// +ruralz:since=2
	Amount *Decimal `json:"amount,omitempty"`
	// Currency is the ISO 4217 code of amount; with amount only, and required there.
	// +ruralz:pattern=^[A-Z]{3}$
	// +ruralz:since=2
	Currency string `json:"currency,omitempty"`
	// Window is the window length, at least 1s in whole seconds; windows are fixed and epoch-aligned in UTC.
	// +ruralz:since=2
	Window *Duration `json:"window,omitempty"`
	// Calendar counts the budget per UTC calendar month instead of a window.
	// +ruralz:since=2
	Calendar QuotaCalendar `json:"calendar,omitempty"`
}

// AISemanticCacheConfig is the config of an ai.semantic-cache Policy.
// +ruralz:policyType=ai.semantic-cache
type AISemanticCacheConfig struct {
	// Key adds a dimension to the partition of an entry, which always holds the Route, the principal and the model.
	// +ruralz:cel=request,source,route,consumer,auth,now,ai,region:string
	// +ruralz:celSince=region:4
	Key string `json:"key,omitempty"`
	// Embedding declares the call that turns a prompt into the vector the cache searches by.
	// +ruralz:required
	// +ruralz:impact=ai,security
	// +ruralz:since=2
	Embedding SemanticEmbedding `json:"embedding"`
	// ChargeHits charges a Token Budget the stored completion's usage, or its cost where the budget is in currency, for a hit, which is otherwise free.
	// +ruralz:default=false
	// +ruralz:impact=ai
	// +ruralz:since=2
	ChargeHits *bool `json:"chargeHits,omitempty"`
}

// SemanticEmbedding is the embedding call of an ai.semantic-cache Policy: a
// provider whose dialect has an embedding operation, so anthropic and
// bedrock are RZ-CFG-005.
type SemanticEmbedding struct {
	// Provider is the metadata.name of the AIProvider that embeds the prompt.
	// +ruralz:required
	// +ruralz:ref=AIProvider
	// +ruralz:since=2
	Provider string `json:"provider"`
	// Model is the provider's embedding model identifier.
	// +ruralz:required
	// +ruralz:minLength=1
	// +ruralz:maxLength=256
	// +ruralz:since=2
	Model string `json:"model"`
	// Dimensions is the length of the vectors the Node asks for and builds the index with.
	// +ruralz:required
	// +ruralz:minimum=1
	// +ruralz:maximum=4096
	// +ruralz:since=2
	Dimensions int32 `json:"dimensions"`
	// Timeout bounds the call; it is not zero.
	// +ruralz:default=2s
	// +ruralz:since=2
	Timeout *Duration `json:"timeout,omitempty"`
}

// GuardrailAction is what an ai.guardrail Policy does with what its
// detectors find.
type GuardrailAction string

// Guardrail actions.
const (
	// GuardrailActionBlock refuses the request, or ends the response, with RZ-AI-010.
	GuardrailActionBlock GuardrailAction = "block"
	// GuardrailActionRedact replaces the text found; not with a moderation detector, which names no position.
	GuardrailActionRedact GuardrailAction = "redact"
	// GuardrailActionFlag records what was found and changes nothing.
	GuardrailActionFlag GuardrailAction = "flag"
)

// GuardrailStreaming is how an ai.guardrail Policy reads a streamed
// completion.
type GuardrailStreaming string

// Guardrail streaming modes.
const (
	// GuardrailStreamingIncremental reads each chunk with a bounded window, so a late finding truncates the stream.
	GuardrailStreamingIncremental GuardrailStreaming = "incremental"
	// GuardrailStreamingBuffer holds the completion to its last event and reads it whole.
	GuardrailStreamingBuffer GuardrailStreaming = "buffer"
)

// GuardrailInput is a class of input the detectors cannot read.
type GuardrailInput string

// Classes of uninspected input.
const (
	// GuardrailInputInlineMedia is media inside the request, such as an image in a data URL.
	GuardrailInputInlineMedia GuardrailInput = "inline-media"
	// GuardrailInputByReference is a part the request only names, such as a file ID, a URL or a stored conversation.
	GuardrailInputByReference GuardrailInput = "by-reference"
	// GuardrailInputServerTools is a tool the provider runs, which fetches content of its own.
	GuardrailInputServerTools GuardrailInput = "server-tools"
)

// AIGuardrailConfig is the config of an ai.guardrail Policy: its detectors,
// and one action for whatever they find. action redact beside a moderation
// detector is RZ-CFG-005.
// +ruralz:policyType=ai.guardrail
type AIGuardrailConfig struct {
	// Detectors find text in requests and completions: at least one and at most 1,000, of which at most 8 moderations, with at most 32,768 RE2 instructions of patterns and 1 MiB of phrases together, else RZ-CFG-005.
	// +ruralz:required
	// +ruralz:minItems=1
	// +ruralz:list=map,key=name
	// +ruralz:impact=ai,security
	// +ruralz:since=2
	Detectors []GuardrailDetector `json:"detectors"`
	// Action is block, redact or flag.
	// +ruralz:default=block
	// +ruralz:impact=ai,security
	// +ruralz:since=2
	Action *GuardrailAction `json:"action,omitempty"`
	// Streaming is incremental or buffer; a moderation detector reads a streamed answer only under buffer.
	// +ruralz:default=incremental
	// +ruralz:impact=ai
	// +ruralz:since=2
	Streaming *GuardrailStreaming `json:"streaming,omitempty"`
	// Allow lists the classes of uninspected input that block and redact let through; default none.
	// +ruralz:list=set
	// +ruralz:impact=ai,security
	// +ruralz:since=2
	Allow []GuardrailInput `json:"allow,omitempty"`
}

// GuardrailDetector is one detector of an ai.guardrail Policy: exactly one
// of pattern, denyList and moderation.
// +ruralz:exactlyOneOf=pattern,denyList,moderation
type GuardrailDetector struct {
	// Name identifies the detector.
	// +ruralz:required
	// +ruralz:since=2
	Name string `json:"name"`
	// Pattern is an RE2 expression of at most 1 KiB that finds the text it matches; one that is not valid RE2 is RZ-CFG-005.
	// +ruralz:minLength=1
	// +ruralz:maxLength=1024
	// +ruralz:since=2
	Pattern string `json:"pattern,omitempty"`
	// DenyList finds every place that holds one of its phrases, inside a longer word too, compared after simple Unicode case folding; a phrase that is empty or over 1 KiB is RZ-CFG-005.
	// +ruralz:minItems=1
	// +ruralz:list=set
	// +ruralz:since=2
	DenyList []string `json:"denyList,omitempty"`
	// Moderation asks a provider's moderation operation about requests and whole completions.
	// +ruralz:since=2
	Moderation *GuardrailModeration `json:"moderation,omitempty"`
}

// GuardrailModeration is the moderation call of an ai.guardrail detector,
// to an openai or mistral AIProvider; any other dialect is RZ-CFG-005.
type GuardrailModeration struct {
	// Provider is the metadata.name of the AIProvider that moderates the text.
	// +ruralz:required
	// +ruralz:ref=AIProvider
	// +ruralz:since=2
	Provider string `json:"provider"`
	// Model is the provider's moderation model identifier.
	// +ruralz:required
	// +ruralz:minLength=1
	// +ruralz:maxLength=256
	// +ruralz:since=2
	Model string `json:"model"`
	// Timeout bounds the call; it is not zero.
	// +ruralz:default=2s
	// +ruralz:since=2
	Timeout *Duration `json:"timeout,omitempty"`
}

// MCPSchemaSource is what an ai.mcp tool derives its input schema from.
type MCPSchemaSource string

// Input schema sources.
const (
	// MCPSchemaSourceOpenAPI is the operation schema ruralz bundle export openapi writes for the tool's Route and method.
	MCPSchemaSourceOpenAPI MCPSchemaSource = "openapi"
)

// AIMCPConfig is the config of an ai.mcp Policy, which turns its Route into
// an MCP Server whose tools are other Routes.
// +ruralz:policyType=ai.mcp
type AIMCPConfig struct {
	// ServerName is the server's name, serverInfo.name.
	// +ruralz:required
	// +ruralz:minLength=1
	// +ruralz:since=2
	ServerName string `json:"serverName"`
	// Instructions are the instructions the server gives the model.
	// +ruralz:since=2
	Instructions string `json:"instructions,omitempty"`
	// AllowOrigins are the browser origins that may call the server, each a serialized origin such as https://shop.example, or "*" for any; default none, so a request with an Origin gets 403.
	// +ruralz:list=set
	// +ruralz:impact=security
	// +ruralz:since=2
	AllowOrigins []string `json:"allowOrigins,omitempty"`
	// Tools are the server's tools, in the order it lists them; at least one.
	// +ruralz:required
	// +ruralz:minItems=1
	// +ruralz:list=orderedMap,key=name
	// +ruralz:impact=ai,routing
	// +ruralz:since=2
	Tools []MCPTool `json:"tools"`
}

// MCPTool is one tool of an ai.mcp Policy: a Route, and exactly one source
// of its input schema. A Route that a request cannot match on headers alone,
// or that cannot serve a tool, is RZ-CFG-060.
// +ruralz:exactlyOneOf=inputSchema,inputSchemaFrom
type MCPTool struct {
	// Name is the tool's name, unique within the Policy.
	// +ruralz:required
	// +ruralz:minLength=1
	// +ruralz:since=2
	Name string `json:"name"`
	// Route is the metadata.name of the Route a call runs.
	// +ruralz:required
	// +ruralz:ref=Route
	// +ruralz:since=2
	Route string `json:"route"`
	// Method is the HTTP method of the call, one the Route's match.methods lists; default its only entry.
	// +ruralz:since=2
	Method string `json:"method,omitempty"`
	// Description tells the model what the tool does.
	// +ruralz:required
	// +ruralz:minLength=1
	// +ruralz:since=2
	Description string `json:"description"`
	// InputSchema is the JSON Schema (draft 2020-12) of the tool's arguments, its root of type object, whose properties and required name every template capture of the Route's path (RZ-CFG-005).
	// +ruralz:since=2
	InputSchema map[string]any `json:"inputSchema,omitempty"`
	// InputSchemaFrom derives the schema of the arguments instead: openapi takes the Route's path parameters and the body schema of its validation.json-schema Policy, the request message of a Route that makes gRPC calls, or what the variables of a fixed GraphQL operation read.
	// +ruralz:since=2
	InputSchemaFrom MCPSchemaSource `json:"inputSchemaFrom,omitempty"`
	// OutputSchema is the JSON Schema of the tool's result, its root of type object; the Route's response body must conform to it.
	// +ruralz:since=2
	OutputSchema map[string]any `json:"outputSchema,omitempty"`
}

// PluginConfig is the config of a plugin Policy: whatever the Plugin's
// configSchema defines, checked against it at validation.
// +ruralz:policyType=plugin
type PluginConfig map[string]any
