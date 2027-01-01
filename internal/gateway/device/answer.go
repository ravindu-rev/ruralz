// Copyright 2027 Revington
// SPDX-License-Identifier: Apache-2.0

package device

import (
	"net/http"

	"github.com/ravindu-rev/ruralz/internal/gateway/ingress"
	"github.com/ravindu-rev/ruralz/internal/gateway/mqtt"
	"github.com/ravindu-rev/ruralz/internal/gateway/mqtt/packet"
)

// The RZ codes that decide what a device hears.
const (
	codeNoRoute  = "RZ-RT-001"
	codeNoMemory = "RZ-RT-004"
	codeFull     = "RZ-RT-005"
	codeDrain    = "RZ-RT-016"
	codeTopic    = "RZ-RT-017"
)

// refusal returns the reason code of a CONNACK that refuses a device whose sign-in ended with status
// (docs/architecture/07-multi-protocol.md "MQTT listeners"). Where it is none of a Policy that has decided, the
// device may come again.
func refusal(status int) packet.ReasonCode {
	switch status {
	case http.StatusUnauthorized:
		return packet.BadUserNameOrPassword
	case http.StatusForbidden:
		return packet.NotAuthorized
	case http.StatusTooManyRequests:
		return packet.QuotaExceeded
	default:
		return packet.ServerUnavailable
	}
}

// answer returns what a device hears of a message whose request ended as e, by the table of answers in
// docs/architecture/07-multi-protocol.md "MQTT listeners". A message that did not run since its connection is on
// the way out, one whose request was cut off and one whose answer broke off have failed without a word of
// why it would fail again.
func answer(e *ingress.Ending) mqtt.Result {
	r := mqtt.Result{Code: packet.UnspecifiedError, Reason: e.Code}
	switch {
	case e.Code == codeNoRoute, e.Code == codeTopic:
		r.Code = packet.TopicNameInvalid
	case e.Code == codeNoMemory, e.Code == codeFull, e.Status == http.StatusTooManyRequests:
		r.Code = packet.QuotaExceeded
	case e.Status == http.StatusUnauthorized, e.Status == http.StatusForbidden:
		r.Code = packet.NotAuthorized
	case e.Status >= http.StatusOK && e.Status < http.StatusMultipleChoices && e.Code == "":
		r.Code = packet.Success
	case e.Status >= http.StatusMultipleChoices && e.Status < http.StatusInternalServerError && e.Status != http.StatusRequestTimeout:
		r.Code = packet.ImplementationSpecificError
	}
	return r
}
