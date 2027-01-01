// Copyright 2027 Revington
// SPDX-License-Identifier: Apache-2.0

package upstream

import (
	"log/slog"
	"strings"
	"sync"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/ravindu-rev/ruralz/internal/clock"
	"github.com/ravindu-rev/ruralz/internal/gateway/messaging"
	"github.com/ravindu-rev/ruralz/internal/gateway/upstream/resilience"
	"github.com/ravindu-rev/ruralz/internal/telemetry/catalog"
)

// The messages of the process log about message brokers. They alone hold what a
// broker said (docs/architecture/07-multi-protocol.md "Publishing from HTTP").
const (
	msgBrokerConnected    = "message broker connected"
	msgBrokerNotConnected = "message broker not connected"
	// These are of the client that is opened beside the one that takes the
	// messages, once a secret has a new value.
	msgBrokerRenewed    = "message broker connected with new secrets"
	msgBrokerNotRenewed = "message broker not connected with new secrets: the connection with the old ones stays"
	msgBrokerRotation   = "message broker client not opened with new certificates"
	msgBrokerRefuses    = "message broker refused messages"
	msgBrokerNotDialed  = "connection to a message broker not opened"
	msgBrokerPanic      = "message broker client panic recovered"
)

const (
	// maxSaid bounds in bytes what a line of the log holds of a broker's words.
	maxSaid = 256
	// refusalEvery is how often a reason is logged for one Upstream at most.
	refusalEvery = time.Minute
)

// sayState logs that a client of the named Upstream has a connection, or none any
// more and why. beside is set for one that does not take the messages yet.
func (m *Manager) sayState(upstream string, s messaging.State, beside bool) {
	switch {
	case s.Connected && beside:
		m.log.Info(msgBrokerRenewed, catalog.KeyUpstream, upstream)
	case s.Connected:
		m.log.Info(msgBrokerConnected, catalog.KeyUpstream, upstream)
	case s.Err != nil && beside:
		m.log.Warn(msgBrokerNotRenewed, attrsOf(upstream, s.Err)...)
	case s.Err != nil:
		m.log.Warn(msgBrokerNotConnected, attrsOf(upstream, s.Err)...)
	}
}

// attrsOf returns the attributes of a line about e.
func attrsOf(upstream string, e *messaging.Error) []any {
	attrs := []any{slog.String(catalog.KeyUpstream, upstream), slog.String(catalog.KeyErrorType, e.Kind.String())}
	if r := e.Reason.String(); r != "" {
		attrs = append(attrs, slog.String(catalog.KeyReason, r))
	}
	if e.Err != nil {
		attrs = append(attrs, slog.String(catalog.KeyError, said(e.Err.Error())))
	}
	return attrs
}

// said returns what a broker said as the log may have it: cut to maxSaid bytes, and
// with one space for each run of white space and of characters that are not for
// reading, which could hide a part of the line.
func said(text string) string {
	var b strings.Builder
	gap := false
	for _, r := range text {
		if r == ' ' || !unicode.IsPrint(r) {
			gap = b.Len() > 0
			continue
		}
		n := utf8.RuneLen(r)
		if gap {
			n++
		}
		if b.Len()+n > maxSaid {
			break
		}
		if gap {
			b.WriteByte(' ')
			gap = false
		}
		b.WriteRune(r)
	}
	return b.String()
}

// refusals log what is refused on the way to the brokers of one Upstream: the messages
// that they refuse, each reason by itself, and the connections that the Node does not
// open since credentials would go over them in cleartext. The first refusal of a kind is
// logged at once, and those that follow within refusalEvery in one line at its end.
type refusals struct {
	m    *Manager
	name string

	mu sync.Mutex
	// by is made by the first one, and holds at most one entry for each refusalKind.
	by map[refusalKind]*refusal
}

// refusalKind is what one line of the log tells of: messages that brokers refuse for
// one reason, or connections that the Node does not open.
type refusalKind struct {
	kind   resilience.Kind
	reason messaging.Reason
}

// refusal is one refusalKind that was logged less than refusalEvery ago.
type refusal struct {
	timer clock.Timer
	// more counts those since then, and last is the newest of them.
	more int
	last *messaging.Error
}

// add counts a message, or a connection, that was refused with e.
func (r *refusals) add(e *messaging.Error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	k := refusalKind{kind: e.Kind, reason: e.Reason}
	if f := r.by[k]; f != nil {
		f.more++
		f.last = e
		return
	}
	r.sayLocked(e, 1)
	r.waitLocked(k)
}

// waitLocked starts the time in which refusals of k are counted only. r.mu is held.
func (r *refusals) waitLocked(k refusalKind) {
	if r.by == nil {
		r.by = map[refusalKind]*refusal{}
	}
	f := &refusal{}
	r.by[k] = f
	f.timer = r.m.clk.AfterFunc(refusalEvery, func() { r.due(k, f) })
}

// due ends the time of f.
func (r *refusals) due(k refusalKind, f *refusal) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.by[k] != f {
		return
	}
	delete(r.by, k)
	if f.more > 0 {
		r.sayLocked(f.last, f.more)
		r.waitLocked(k)
	}
}

// flush logs what was only counted, and ends the timers: nobody publishes any more.
func (r *refusals) flush() {
	r.mu.Lock()
	defer r.mu.Unlock()
	for k, f := range r.by {
		f.timer.Stop()
		if f.more > 0 {
			r.sayLocked(f.last, f.more)
		}
		delete(r.by, k)
	}
}

// sayLocked logs that n messages or connections were refused, the last one with e.
// r.mu is held.
func (r *refusals) sayLocked(e *messaging.Error, n int) {
	attrs := append(attrsOf(r.name, e), slog.Int(catalog.KeyCount, n))
	if e.Kind == resilience.KindConnect {
		r.m.log.Warn(msgBrokerNotDialed, attrs...)
		return
	}
	r.m.log.Warn(msgBrokerRefuses, attrs...)
}
