// Copyright 2027 Revington
// SPDX-License-Identifier: Apache-2.0

package ingress

import (
	"context"
	"net/http"
	"strings"
	"time"

	"github.com/ravindu-rev/ruralz/internal/filter"
	"github.com/ravindu-rev/ruralz/internal/gateway/snapshot"
)

// Runner runs messages as requests. It is safe for concurrent use.
type Runner interface {
	// Run runs one attempt of a message as a request of its own, from the
	// in-flight unit to onLog, and returns how it went. It takes the snapshot that
	// is current when it begins. It never waits for room: without a free in-flight
	// unit it returns RZ-RT-005 at once.
	//
	// The caller has the bytes of the message reserved in the buffer budget. Run
	// reserves only what the Policies of the Route make of them.
	//
	// An attempt whose ctx ends is cut off, and its Ending has no status.
	Run(ctx context.Context, a *Arrival) Ending
}

// Arrival is one attempt of a message.
type Arrival struct {
	*Message

	// Listener is the name of the event source, or of the MQTT listener for a
	// message of a device. Its Routes are those that may take the message.
	Listener string
	// Scheme is request.scheme: kafka, nats, mqtt or mqtts.
	Scheme string
	// Attempt counts the attempts of a message of an event source, from 1. It is
	// zero for a message of a device, which has one.
	Attempt int
	// Device is who sent the message; nil for one of an event source.
	Device *Device
	// Fits reports whether the message may run on s. Run asks it about the
	// snapshot that it has taken, before anything else: a Revision that became
	// active a moment ago may have given the source other topics, or the device no
	// place any more, and what it then says of the message means nothing.
	Fits func(s *snapshot.Snapshot) bool
}

// Device is the sender of a message that came by an MQTT listener, as the
// sign-in of its connection found it.
type Device struct {
	// Source is its address, which the PROXY protocol gives where the listener has
	// it.
	Source filter.Source
	// TLS is the state of its connection; nil without TLS.
	TLS *filter.ConnTLS
	// Identity is what the Policy of mqtt.authentication has found.
	Identity *filter.Identity
	// ClientID is the Client Identifier of its connection, empty where the device
	// gave none. It is what the device says of itself: the sign-in does not check it.
	// Only the request of a message shows it, and no log, metric or debug view.
	ClientID string
}

// Ending is how an attempt went.
type Ending struct {
	// Superseded says that Arrival.Fits refused the snapshot, so nothing ran.
	// Nothing else is set then.
	Superseded bool
	// Status is the status that an HTTP client would get; zero for an attempt
	// that its context cut off.
	Status int
	// Code is the RZ code of an answer that the Node made; empty for the answer of
	// an Upstream or of a Policy.
	Code string
	// Answer is the status of the Upstream that made the step of a composition
	// fail; zero unless Code is RZ-UP-011.
	Answer int
	// Reached says that an Upstream may have the message, from any attempt of any
	// leg: a request went out to it, or a broker did not say that it refuses the
	// message.
	Reached bool
	// Final says that the broker of a kafka, nats or mqtt Upstream refused the
	// message for good; false unless Code is RZ-UP-013.
	Final bool
	// RetryAfter is how long the answer asks to wait; zero when it does not say.
	RetryAfter time.Duration
}

// Result is what an attempt means for a message of an event source.
type Result uint8

// Results.
const (
	// Succeeded is a message that is done.
	Succeeded Result = iota + 1
	// Failed is an attempt that failed, where the next one may succeed. The source
	// says how many a message has.
	Failed
	// Held is backpressure: something that the message needs has no room or is
	// away, and no Upstream has the message. That was no attempt.
	Held
	// Poison is a message that cannot succeed as it is.
	Poison
	// Superseded is a message that did not run.
	Superseded
)

// Result returns what e means, by the table in
// docs/architecture/07-multi-protocol.md "How a message ends".
func (e *Ending) Result() Result {
	switch e.Code {
	case "":
		if e.Superseded {
			return Superseded
		}
		return answered(e.Status)
	case "RZ-RT-007", "RZ-RT-011", "RZ-RT-014", "RZ-RT-016", "RZ-RT-025", "RZ-UP-009", "RZ-AI-008", "RZ-AI-009", "RZ-AI-013":
		return Failed
	case "RZ-UP-011":
		return answered(e.Answer)
	case "RZ-UP-013":
		if e.Final {
			return Poison
		}
	case "RZ-RT-004", "RZ-RT-005", "RZ-RL-001", "RZ-RL-002", "RZ-RL-003",
		"RZ-PLG-004", "RZ-PLG-005", "RZ-PLG-009", "RZ-PLG-010",
		"RZ-UP-001", "RZ-UP-002", "RZ-UP-003", "RZ-UP-004", "RZ-UP-005", "RZ-UP-006", "RZ-UP-007", "RZ-UP-008", "RZ-UP-012",
		"RZ-AUTH-020", "RZ-AI-004", "RZ-AI-005", "RZ-AI-006":
	default:
		if !strings.HasPrefix(e.Code, "RZ-STS-") {
			return Poison
		}
	}
	// What is left is an outage or a lack of room. A hold has no end of its own,
	// so it may not repeat what an Upstream has already.
	if e.Reached {
		return Failed
	}
	return Held
}

// answered returns what a status means that the Node did not make itself.
func answered(status int) Result {
	switch {
	case status >= http.StatusOK && status < http.StatusMultipleChoices:
		return Succeeded
	case status == 0, status == http.StatusRequestTimeout, status == http.StatusTooManyRequests, status >= http.StatusInternalServerError:
		return Failed
	default:
		return Poison
	}
}
