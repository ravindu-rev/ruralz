// Copyright 2027 Revington
// SPDX-License-Identifier: Apache-2.0

package nats

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"strings"

	"github.com/nats-io/nats.go"
	"github.com/nats-io/nats.go/jetstream"

	"github.com/ravindu-rev/ruralz/internal/gateway/messaging"
	"github.com/ravindu-rev/ruralz/internal/gateway/messaging/wire"
	"github.com/ravindu-rev/ruralz/internal/gateway/upstream/resilience"
)

// Codes of the JetStream API whose class alone does not say what they mean for a
// message.
const (
	codeAccountResources = 10002
	codeResources        = 10023
	codeMemory           = 10028
	codeStorage          = 10047
	codeMessageSize      = 10054
	codeOtherStream      = 10060
	codeStore            = 10077
	codeHeaderSize       = 10097
	codeRollup           = 10111
	codeNoLimits         = 10120
	codeDuplicateUnclear = 10158
)

// errNobody is the cause for a subject on which nobody listens, and so no
// stream.
var errNobody = errors.New("503 no responders available for the subject")

// confirmation returns what a reply says of a message: nil once a stream has
// stored it, errNobody, or why the stream refuses it. ok is false for a reply
// that no stream wrote: any subscriber of the subject may answer a message.
func confirmation(m *nats.Msg) (ok bool, err error) {
	if len(m.Data) == 0 {
		return m.Header.Get("Status") == strconv.Itoa(http.StatusServiceUnavailable), errNobody
	}
	var ack struct {
		Stream string              `json:"stream"`
		Error  *jetstream.APIError `json:"error"`
	}
	if json.Unmarshal(m.Data, &ack) != nil {
		return false, nil //nolint:nilerr // No stream wrote it: whoever listens on the subject may answer with anything.
	}
	if ack.Error != nil {
		return true, messaging.Refused(reason(ack.Error), fmt.Errorf("the stream says %s (%d)", wire.Quote(ack.Error.Description), ack.Error.ErrorCode))
	}
	return ack.Stream != "", nil
}

// reason returns why a stream refuses a message with e.
func reason(e *jetstream.APIError) messaging.Reason {
	switch e.ErrorCode {
	case codeOtherStream:
		return messaging.ReasonOtherStream
	case codeMessageSize, codeHeaderSize:
		return messaging.ReasonTooLarge
	case codeAccountResources, codeResources, codeMemory, codeStorage, codeNoLimits:
		return messaging.ReasonQuota
	case codeStore:
		return storeReason(e.Description)
	case codeRollup:
		return messaging.ReasonInvalid
	case codeDuplicateUnclear:
		return messaging.ReasonBusy
	default:
		if e.Code >= http.StatusInternalServerError || e.Code == http.StatusTooManyRequests {
			return messaging.ReasonBusy
		}
		return messaging.ReasonInvalid
	}
}

// storeReason returns why the store of a stream took no message, which the
// server says in words alone.
func storeReason(description string) messaging.Reason {
	switch {
	case strings.HasPrefix(description, "maximum "):
		return messaging.ReasonQuota
	case strings.HasPrefix(description, "message too large"):
		return messaging.ReasonTooLarge
	}
	return messaging.ReasonBusy
}

// Beginnings of the errors that a server tells a client (-ERR).
const (
	noPublish   = "Permissions Violation for Publish to "
	noSubscribe = "Permissions Violation for Subscription to "
	violation   = "Permissions Violation"
)

// subjectOf returns the subject that a server names after one of the beginnings
// above, in quotes and with its escapes.
func subjectOf(quoted string) (string, bool) {
	q, err := strconv.QuotedPrefix(quoted)
	if err != nil {
		return "", false
	}
	subject, err := strconv.Unquote(q)
	return subject, err == nil
}

// said returns an error with what a server says.
func said(text string) error { return errors.New("the server says " + wire.Quote(text)) }

// farewell returns why a server ends a connection with text. signedIn says that
// it had taken the sign-in before.
func farewell(text string, signedIn bool) *messaging.Error {
	cause := said(text)
	switch strings.ToLower(text) {
	case "authorization violation", "user authentication expired", "user authentication revoked", "account authentication expired":
		return messaging.Refused(messaging.ReasonSignIn, cause)
	case "maximum connections exceeded", "maximum account active connections exceeded":
		return messaging.Refused(messaging.ReasonQuota, cause)
	case "connection throttling is active. please try again later.":
		return messaging.Refused(messaging.ReasonBusy, cause)
	case "secure connection - tls required":
		return &messaging.Error{Kind: resilience.KindTLS, Err: cause}
	}
	if !signedIn {
		return &messaging.Error{Kind: resilience.KindConnect, Err: cause}
	}
	return wire.Broken(cause)
}
