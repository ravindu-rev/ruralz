// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

// Package enrollment is a Control-mode Node's identity and trust
// (docs/architecture/04-control-plane-and-gitops.md "Enrollment and mTLS",
// "Revision signing and verification" and "Fencing stale replicas";
// docs/architecture/03-data-plane.md "Durable and shared state").
//
// # Identity
//
// ${RURALZ_DATA_DIR}/identity/identity.json, format ruralz.identity.v1,
// holds everything a Node needs to be the Node Ruralz Control enrolled and
// to trust what it is sent: the node.id, Cluster and Environment, the
// private key and certificate chain, the 8091 server CA, the trust root's
// chain, the accepted anchor set, the online keys later sets removed, the
// retirement records, and the highest assignment and promotion it
// accepted. One file replaced atomically, through the data directory lock,
// keeps them consistent: a crash leaves the old identity or the new one,
// never a key beside another key's certificate. identity/node-id follows
// it, and the file wins when a crash left them apart.
//
// Store holds the identity in memory and saves each verified change as it
// applies it. A disk that takes no write withholds nothing: the Node uses
// the change, such as the certificate a one-time token paid for or the
// removal of a stolen key, and Flush writes it again. Only the lock holder
// changes the identity. Reading needs no lock, so a handover successor
// verifies the candidate it boots before it takes the lock, and reads the
// file again once it holds it.
//
// # Enrollment
//
// Enroller redeems the credential of RURALZ_ENROLLMENT_TOKEN_FILE, read
// again for every attempt: it generates the key pair, dials 8091 pinned to
// the token's server CA, and accepts the answer only when the certificate
// names this Node and key, the trust root chain holds the root the token
// names and the anchor set verifies against its newest root. A Node
// Ruralz Control refuses with RZ-CP-003 enrolls again under a new node.id
// and key pair while it serves. A chain that reaches the newest root the
// Node trusts continues its trust: the anchor set must not go back, the
// retirement records and removed keys stay, and so do the accepted
// sequences while the Cluster is the same. A chain that ends below that
// root is a stale answer and refused. Any other chain starts from a root
// the operator chose with the token, and replaces the Node's trust.
//
// # Trust
//
// A Node accepts an assignment, a promotion or a Revision record only
// signed by an online key of the accepted anchor set, for its own Cluster
// and Environment, and never a lower (storeEpoch, sequence) pair than the
// highest it accepted. An anchor set is accepted only from the newest
// root, above the accepted version, so a storeEpoch arrives only in an
// anchor set and a new one resets the sequences.
package enrollment
