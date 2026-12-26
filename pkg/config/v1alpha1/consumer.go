// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package v1alpha1

// ConsumerSpec is the spec of a Consumer.
type ConsumerSpec struct {
	// Tier is a free-form Tier name read by Policies.
	// +ruralz:impact=traffic
	Tier string `json:"tier,omitempty"`
	// Credentials identify the Consumer; at least one credential.
	// +ruralz:required
	// +ruralz:impact=security
	Credentials Credentials `json:"credentials"`
	// Quotas are named quotas used by quota and ai.token-budget Policies.
	// +ruralz:list=map,key=name
	// +ruralz:impact=traffic
	Quotas []Quota `json:"quotas,omitempty"`
	// Tags are free-form tags.
	// +ruralz:list=set
	// +ruralz:impact=metadata
	Tags []string `json:"tags,omitempty"`
}

// Credentials identify a Consumer.
// +ruralz:minProperties=1
type Credentials struct {
	// APIKeys are API keys, stored hashed.
	// +ruralz:list=map,key=name
	APIKeys []APIKey `json:"apiKeys,omitempty"`
	// JWT binds token subjects or claims per issuer.
	// +ruralz:list=map,key=issuer
	JWT []JWTBinding `json:"jwt,omitempty"`
	// OAuthClients are OAuth client identifiers.
	// +ruralz:list=map,key=clientId
	OAuthClients []OAuthClient `json:"oauthClients,omitempty"`
	// Basic are auth.basic credentials; a username in two Consumers is RZ-CFG-035.
	// +ruralz:list=map,key=username
	Basic []BasicCredential `json:"basic,omitempty"`
	// Certificates are auth.mtls identities; one in two Consumers is RZ-CFG-035.
	// +ruralz:list=map,key=name
	Certificates []CertificateCredential `json:"certificates,omitempty"`
}

// APIKey is one API key, given by exactly one of hash or secretRef.
// +ruralz:exactlyOneOf=hash,secretRef
type APIKey struct {
	// Name identifies the key.
	// +ruralz:required
	Name string `json:"name"`
	// Hash is the SHA-256 digest of the key.
	// +ruralz:pattern=^sha256:[0-9a-f]{64}$
	Hash string `json:"hash,omitempty"`
	// SecretRef holds a retrievable key; the Node hashes it at load and keeps only the hash.
	// +ruralz:secret
	// +ruralz:impact=security
	SecretRef *SecretRef `json:"secretRef,omitempty"`
}

// JWTBinding binds a Consumer to tokens of one issuer by exactly one of
// subject or claims.
// +ruralz:exactlyOneOf=subject,claims
type JWTBinding struct {
	// Issuer is the token issuer.
	// +ruralz:required
	Issuer string `json:"issuer"`
	// Subject is the expected sub claim.
	// +ruralz:minLength=1
	Subject string `json:"subject,omitempty"`
	// Claims are expected claim values.
	// +ruralz:minProperties=1
	Claims map[string]string `json:"claims,omitempty"`
}

// OAuthClient is one OAuth client identifier.
type OAuthClient struct {
	// ClientID is the OAuth client identifier.
	// +ruralz:required
	ClientID string `json:"clientId"`
}

// BasicCredential is one auth.basic user.
type BasicCredential struct {
	// Username is the user name.
	// +ruralz:required
	Username string `json:"username"`
	// Hash is pbkdf2-sha256:<salt>:<key> in base64url, with a 16-byte salt and a 32-byte key.
	// +ruralz:required
	// +ruralz:pattern=^pbkdf2-sha256:[A-Za-z0-9_-]{22}:[A-Za-z0-9_-]{43}$
	Hash string `json:"hash"`
	// Iterations is the PBKDF2 iteration count; outside 600000 to 1000000 is RZ-CFG-036.
	// +ruralz:default=600000
	Iterations *int32 `json:"iterations,omitempty"`
}

// CertificateCredential is one auth.mtls identity, given by exactly one of
// subject or uriSan.
// +ruralz:exactlyOneOf=subject,uriSan
type CertificateCredential struct {
	// Name identifies the credential.
	// +ruralz:required
	Name string `json:"name"`
	// Subject is the certificate subject distinguished name.
	Subject string `json:"subject,omitempty"`
	// URISAN is a URI subject alternative name, such as a SPIFFE ID.
	URISAN string `json:"uriSan,omitempty"`
}

// QuotaUnit is what a quota counts.
type QuotaUnit string

// Quota units.
const (
	// QuotaUnitRequests counts requests.
	QuotaUnitRequests QuotaUnit = "requests"
	// QuotaUnitTokens counts LLM input plus output tokens.
	QuotaUnitTokens QuotaUnit = "tokens"
	// QuotaUnitCurrency counts the cost of LLM usage in one currency. Planned (M3: AI gateway).
	// +ruralz:planned=M3:ai
	QuotaUnitCurrency QuotaUnit = "currency"
)

// Quota is one named Consumer quota, counted per fixed window or per UTC
// calendar month: exactly one of window or calendar. Units requests and
// tokens take limit, and unit currency takes currency and amount in its
// place.
// +ruralz:exactlyOneOf=window,calendar
// +ruralz:requiredIf=limit,unit=requests
// +ruralz:requiredIf=limit,unit=tokens
// +ruralz:requiredIf=currency,unit=currency
// +ruralz:requiredIf=amount,unit=currency
// +ruralz:atMostOneOf=limit,currency
// +ruralz:atMostOneOf=limit,amount
type Quota struct {
	// Name identifies the quota.
	// +ruralz:required
	Name string `json:"name"`
	// Unit is requests, tokens or currency.
	// +ruralz:required
	Unit QuotaUnit `json:"unit"`
	// Limit is the number of requests or tokens allowed per window; required with those units, and not allowed with unit currency.
	// +ruralz:minimum=0
	Limit *int64 `json:"limit,omitempty"`
	// Currency is the ISO 4217 code of amount; with unit currency only, and required there.
	// +ruralz:pattern=^[A-Z]{3}$
	// +ruralz:since=2
	Currency string `json:"currency,omitempty"`
	// Amount is the cost allowed per window, a decimal string above zero with at most six decimals; with unit currency only, and required there.
	// +ruralz:since=2
	Amount *Decimal `json:"amount,omitempty"`
	// Window is the window length, at least 1s in whole seconds; windows are fixed and epoch-aligned in UTC, so 24h resets at midnight.
	Window *Duration `json:"window,omitempty"`
	// Calendar counts the quota per UTC calendar month instead of a window; a month starts at 00:00 UTC on its first day.
	Calendar QuotaCalendar `json:"calendar,omitempty"`
}

// QuotaCalendar is the calendar period a quota counts in.
type QuotaCalendar string

// Quota calendar periods.
const (
	// QuotaCalendarMonth is the UTC calendar month, 28 to 31 days long.
	QuotaCalendarMonth QuotaCalendar = "month"
)
