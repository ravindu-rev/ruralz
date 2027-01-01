// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

// Package upstreamsigv4 is the auth.upstream-sigv4 Policy type
// (docs/architecture/08-security-and-identity.md "Upstream
// authentication"): it signs the requests of an Upstream's legs with AWS
// Signature Version 4, through the aws/signer/v4 package of
// github.com/aws/aws-sdk-go-v2, which depguard confines to this package
// (docs/engineering/01-tech-stack-and-libraries.md "Library catalog"). It
// is Filter class upstream-auth, Upstream scope only, Phase
// onUpstreamRequest, failureMode closed only. The credentials.sigv4 of a
// bedrock AIProvider signs through the package too (Sources.Signer).
//
// # Signing at the transport-time hook
//
// The type records its signing parameters in onUpstreamRequest and signs
// at the transport-time signing hook (foundation pack section 8.12 rule 6;
// filter.Signer): Handle obtains the credentials of the attempt and keeps
// them in the Policy's per-leg state, and Sign, which the Node calls after
// the attempt's last onUpstreamRequest Filter, as the last step before the
// request is sent, signs the request as it will be sent. Every header and
// body transform of the attempt is therefore covered, and every attempt of
// a leg, retries included, is signed anew at the clock's time of the hook,
// so a retry never resends an older signature.
//
// Signing replaces the fields the signature owns, Authorization,
// X-Amz-Date, X-Amz-Security-Token and X-Amz-Content-Sha256, whatever
// value the request carried for them. It first merges the lines of a
// header field the request holds under names that differ only in letter
// case under the canonical name, so the field the transport writes is the
// field signed. X-Amz-Content-Sha256 carries the payload hash on every
// request: with config.payload signed (the default) the hex SHA-256 of the
// body the attempt sends, read through the request's GetBody, which a
// gated body and a rewritten one provide (the snapshot compiler gates the
// request body of every Route whose legs sign their payload, within
// limits.maxRequestBodyBytes); with unsigned, UNSIGNED-PAYLOAD, which only
// services that accept it take, and the body may stream. Amazon S3 needs
// the field on every request and an unsigned payload is declared by it.
// Then the request is signed with the attempt's credentials, a session
// token among the signed fields, for config.region and config.service:
// every header field but Authorization, User-Agent, X-Amzn-Trace-Id,
// Expect and Transfer-Encoding is signed, the host without a default port
// (which the request then carries), the query in its canonical form (the
// request then carries that form: names and values encoded and sorted),
// and the path as the service checks it. The path is first given the form
// AWS SDKs send and AWS URI-encodes: each segment decoded, then every byte
// but the unreserved characters percent-encoded, so the sub-delims, ":"
// and "@" that the normalized path keeps unescaped are escaped and an
// escaped slash stays one; a service then computes the same canonical path
// whether it decodes the path first or not. For every service but Amazon
// S3 (config.service s3) the canonical path is that path with its dot
// segments resolved and its empty segments dropped, encoded once more; S3
// checks the path exactly as sent. The request goes out with that path,
// dot and empty segments included.
//
// # Credentials
//
// The Policy signs with the credentials of its credential source,
// Factory.Credentials, which Sources.For builds from config.credentials
// (docs/architecture/08-security-and-identity.md "Upstream
// authentication"). The offline check, package check, holds each source to
// the fields it takes and requires, and config.region to one host name
// label, RZ-CFG-005; the Factory refuses the same configs with the same
// code.
//
//   - static: config.accessKeyId with config.secretAccessKey, local to
//     the Node, and the optional config.sessionToken, bound to the
//     Upstreams the Policy signs for. Both secrets are read from the
//     Revision's secret table on every request, trimmed of surrounding
//     white space, as a key file ends with a newline, so a rotated value
//     signs from the next request on, under the same access key ID too
//     (signers); one the table does not hold at Build is RZ-CFG-026.
//   - web-identity: keyless. The Node reads the projected token from
//     config.webIdentityTokenFile (DefaultWebIdentityTokenFile when
//     absent) anew on every fetch, at most MaxResponseBytes, trimmed of
//     surrounding white space, and posts it unsigned to the regional STS
//     endpoint of config.region (STSEndpoint) as AssumeRoleWithWebIdentity
//     for config.roleArn, with the session name ruralz-<node.id>
//     (Sources.NodeID). The client is bound to that endpoint's origin,
//     verifies it against the system roots (tlsconf.IdentityProvider) and
//     passes the egress guard.
//   - instance-metadata: keyless. The Node asks IMDSv2 at IMDSAddress
//     over cleartext HTTP, which the egress guard refuses unless
//     RURALZ_FETCH_ALLOW holds the address: a session token from a PUT,
//     the instance's IAM role, the first its security-credentials listing
//     names, and that role's credentials, each request with the session
//     token.
//
// The keyless credentials live in the Node's upstream credential registry
// (internal/filter/auth/upstreamcred) under the refresh and fetch rules of
// auth.upstream-oauth2: one entry per Policy and fetch parameters, one
// single-flight fetch per Policy and Node, bounded by FetchTimeout, a
// refresh at two thirds of the lifetime from the request to the
// response's Expiration, a failed refresh keeping the held credentials
// until they expire, and fetches at least upstreamcred.MinFetchInterval
// apart. A response must be a 200 of at most MaxResponseBytes carrying an
// access key ID and a session token of visible ASCII, a secret access key
// and an RFC 3339 Expiration; IMDSv2's must state Code Success. Each
// request records the credentials' age in
// ruralz_auth_upstream_token_age_seconds, and each failed fetch counts in
// ruralz_auth_upstream_refresh_failures_total and logs one warning with a
// fixed message, a status and at most an STS error code from a fixed
// list, never response content.
//
// # Failures
//
// Credentials that cannot be obtained, an attempt without an outgoing
// request, a body that cannot be read for its hash (a streamed body under
// a signed payload) and a Sign without the attempt's credentials are
// CannotDecide with RZ-AUTH-020, which the closed-only class answers with
// 401 before any byte reaches the Upstream. Credentials never reach a log,
// an error, a metric or a span: Credentials holds its secrets as
// secret.Value, and errors carry fixed text.
//
// # AIProviders
//
// An AIProvider of dialect bedrock may hold credentials.sigv4, whose source
// is one of the credential sources above with the same fields
// (docs/architecture/06-ai-llm-gateway.md "Credentials and trust
// boundaries"). Sources.Signer gives it a Signer, which signs each attempt
// as the Filter does, for the service bedrock and the Region of the field,
// always over the body. Its keyless credentials have a registry entry of
// the AIProvider's own, and a failure is an error with RZ-AUTH-020 instead
// of a Result: it fails the attempt, not the request. Their metrics are
// ruralz_ai_provider_token_age_seconds and
// ruralz_ai_provider_refresh_failures_total, which counts a failed fetch by its
// reason.
//
// # Message brokers
//
// The Upstream of a message broker that takes AWS credentials, such as Amazon
// MSK, may hold messaging.credentials.sigv4 with the same fields
// (docs/architecture/07-multi-protocol.md "Signing in to brokers").
// Sources.BrokerKeys gives it the credentials of its source, with which the
// client of the broker signs each sign-in itself. Keyless ones have a registry
// entry of the Upstream's own; their metrics are
// ruralz_upstream_token_age_seconds and
// ruralz_upstream_token_refresh_failures_total.
package upstreamsigv4
