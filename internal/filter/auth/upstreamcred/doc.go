// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

// Package upstreamcred is the upstream credential registry
// (docs/architecture/08-security-and-identity.md "Upstream
// authentication"): the Node-wide filter.Component from which the
// upstream-auth Policy types obtain the credentials they fetch, the tokens
// of auth.upstream-oauth2 and the keyless credentials of
// auth.upstream-sigv4, AIProviders those of their credentials.oauth2 and
// credentials.sigv4, and Upstreams those that a Node signs in to a message
// broker with, messaging.credentials.oauth2 and messaging.credentials.sigv4.
// Each type brings a Source, which obtains one credential; the Registry
// decides when to fetch, shares the result and keeps it fresh, under one set
// of rules.
//
// # Entries
//
// The Registry holds one entry per Policy, AIProvider or Upstream and fetch
// parameters (Key). Filters built for the same Policy and parameters, such
// as those of consecutive snapshots, share the entry and its credential, as
// the snapshots' credentials of one AIProvider or Upstream do, and changed
// parameters get another entry, which fetches anew. A Filter holds its entry through a
// Lease (Acquire); the newest Lease lends the secret table
// the entry's fetches read, so a fetch reads the secrets of the newest
// snapshot. The last Close of an entry's Leases closes it: its refresh is
// unscheduled, a pending miss fails, a running fetch is canceled, the
// Source's idle connections close, and the entry leaves the Registry, so a
// Policy built again afterwards starts afresh.
//
// # Single flight and refresh
//
// Get returns the held credential while it is valid, without a lock or a
// wait. A miss joins the entry's fetch, or creates one that Run starts,
// and waits for it within the request's own context: one fetch per entry
// and Node, however many requests miss together. The request marks that wait
// as one for a declared remote call. Each fetch is bounded by
// the Key's timeout. A credential lives from the time its request was sent
// (Credential.Obtained) until Credential.Expires, and is never served
// after it. Run refreshes a fetched credential in the background at two
// thirds of its lifetime (target); requests meanwhile keep the held one. A
// failed refresh keeps the held credential serving until it expires and
// retries at two thirds of its remaining lifetime, or not at all when it
// expires first, since the next miss then fetches. Fetches of one entry
// start at least MinFetchInterval apart: the refresh and retry times are
// floored at MinFetchInterval after the fetch's start, and a miss within
// it of a failed fetch fails at once with ErrHoldoff, wrapping the
// failure, so a failing endpoint gets at most one fetch per
// MinFetchInterval per entry and Node. A credential already expired when
// its fetch returns is a failure (ErrExpired), and a panicking Source a
// failure too (ErrPanic). A fetch that fails once its context ended fails
// with the context's cause, whatever the Source returned: an answer that
// races the end of the fetch is not the endpoint's.
//
// # Run
//
// Run starts every fetch, a miss's at once and a refresh at its time, on
// goroutines it owns, until its context ends. Before the first Run a
// miss's fetch stays pending, waited for within the request's context,
// and Run starts it. When Run returns it has failed the pending misses
// and canceled the running fetches, and waited for them; misses then fail
// at once with ErrStopped until a new Run. A fetch ended by the end of Run
// or by the last Close is not the endpoint's failure: it is neither
// counted, logged nor scheduled.
//
// # Telemetry
//
// A Lease records into its Holder's handles: the age of the held
// credential in whole seconds, after each fetch and, when it changed, on
// the request path; each failed fetch adds one to the failures counter and
// to the counter of its reason, and logs one warning, MsgFetchFailed, with
// the name of the Policy, the AIProvider or the Upstream and the failure,
// never a credential; one that panicked logs an error with the stack instead,
// MsgFetchPanicked. A Source gives the reason of what it knows of (Failure): a
// secret it cannot use, an answer other than 200 (ReasonOfStatus) and one
// that holds no credential; the Registry finds that of a request without an
// answer. A Credential prints as secret.Redacted.
package upstreamcred
