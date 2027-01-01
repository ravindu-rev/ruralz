// Copyright 2027 Revington
// SPDX-License-Identifier: Apache-2.0

package filter

import "time"

// Connect is the CONNECT with which a device signs in at an mqtt or mqtts listener. The one
// auth-class Policy of the listener judges it in onRequestHeaders, in place of a request
// (docs/architecture/07-multi-protocol.md "Sign-in").
type Connect struct {
	// UserName and Password are as the device sent them, "" where it sent none. The bytes of a
	// password can be any.
	UserName, Password string
	// Grant is what the Filter leaves that accepts the device.
	Grant Grant
}

// Grant is what the Filter that accepted a device says of its credential, for as long as the
// connection is open. It has nothing secret in it: no password, no token and no key.
type Grant struct {
	// Until is when the credential expires, zero for one that does not.
	Until time.Time
	// Proof is what a Filter of the same Policy needs to know to judge the credential again
	// (Keeper). Nobody else reads it.
	Proof any
}

// Keeper is an auth-class Filter that says of a device, which it has signed in, or which the Filter of
// the same Policy in an earlier snapshot has, whether it still would
// (docs/architecture/07-multi-protocol.md "Life of a connection").
type Keeper interface {
	// Keeps judges the credential of g again at now. It is asked with every packet of the
	// device and from several goroutines, so it waits for nothing, and looks at no signature
	// and no password hash a second time: only the chain of a certificate is verified again,
	// once after each rotation of what it was verified against. The Filter may be closed, as
	// its snapshot can retire meanwhile.
	Keeps(g *Grant, now time.Time) Standing
}

// Standing is what a Policy says of a device that it has signed in.
type Standing uint8

// Standings.
const (
	// Kept: the Policy would take the credential for the same Consumer, or for none as before.
	Kept Standing = iota
	// Revoked: the credential is on the revocation list.
	Revoked
	// Withdrawn: the Policy would refuse the credential for what it is, such as one that the
	// rotation of a secret took away.
	Withdrawn
	// Expired: the time of the credential is over.
	Expired
	// Rebound: the Policy would take the credential, but for another Consumer, for one where
	// there was none, or for none where there was one.
	Rebound
)
