// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package graphql

import (
	"strconv"
	"time"

	"github.com/ravindu-rev/ruralz/pkg/config/v1alpha1"
)

// Session bounds the operations that a client has on one session, and the silence that the
// Node keeps toward it (docs/architecture/07-multi-protocol.md "Subscriptions").
type Session struct {
	// Operations is how many it may have at once.
	Operations int
	// PerSecond is how many new ones it may begin in a second.
	PerSecond int
	// KeepAlive is how long a session, or an event stream with a subscription, may be silent
	// toward its client before that gets a message without content. With 0 it gets none.
	KeepAlive time.Duration
}

// The fields of a validation.graphql config that set a Session, as Error.Limit
// names them.
const (
	fieldSessionOperations = "maxSessionOperations"
	fieldSessionRate       = "sessionOperationsPerSecond"
)

// SessionOf returns the bounds that a validation.graphql Policy with the config
// c sets. A field that c leaves out has its default, and with nil all have.
func SessionOf(c *v1alpha1.ValidationGraphQLConfig) Session {
	s := Session{Operations: 20, PerSecond: 10, KeepAlive: 15 * time.Second}
	if c == nil {
		return s
	}
	if c.MaxSessionOperations != nil {
		s.Operations = int(*c.MaxSessionOperations)
	}
	if c.SessionOperationsPerSecond != nil {
		s.PerSecond = int(*c.SessionOperationsPerSecond)
	}
	if c.KeepAlive != nil {
		s.KeepAlive = time.Duration(*c.KeepAlive)
	}
	return s
}

// SessionBy returns the bounds of a session that the Policies with these rules
// apply to: the least that one of them sets, or the defaults without one. A KeepAlive of 0
// is longer than any other.
func SessionBy(rules ...Rules) Session {
	if len(rules) == 0 {
		return SessionOf(nil)
	}
	s := rules[0].Session
	for _, rs := range rules[1:] {
		s.Operations = min(s.Operations, rs.Session.Operations)
		s.PerSecond = min(s.PerSecond, rs.Session.PerSecond)
		if d := rs.Session.KeepAlive; s.KeepAlive == 0 || d != 0 && d < s.KeepAlive {
			s.KeepAlive = d
		}
	}
	return s
}

// TooMany refuses one more operation on a session that has as many as it may.
func (s Session) TooMany() *Error {
	return past(fieldSessionOperations, "", -1, "the session has "+strconv.Itoa(s.Operations)+" operations, as many as it may have at once")
}

// TooFast refuses one more operation on a session that has begun as many in a
// second as it may.
func (s Session) TooFast() *Error {
	return past(fieldSessionRate, "", -1, "the session begins more than "+strconv.Itoa(s.PerSecond)+" operations in a second")
}
