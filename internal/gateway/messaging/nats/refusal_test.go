// Copyright 2027 Revington
// SPDX-License-Identifier: Apache-2.0

package nats

import (
	"errors"
	"fmt"
	"strings"
	"testing"
	"testing/synctest"

	"github.com/nats-io/nats-server/v2/server"
	"github.com/nats-io/nats.go"

	"github.com/ravindu-rev/ruralz/internal/gateway/messaging"
	"github.com/ravindu-rev/ruralz/internal/gateway/messaging/wire/wiretest"
)

// Each error that a server can put in place of a confirmation has its reason.
func TestReasons(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		want := map[server.ErrorIdentifier]messaging.Reason{
			server.JSStreamNotMatchErr:              messaging.ReasonOtherStream,
			server.JSStreamMessageExceedsMaximumErr: messaging.ReasonTooLarge,
			server.JSStreamHeaderExceedsMaximumErr:  messaging.ReasonTooLarge,

			server.JSAccountResourcesExceededErr: messaging.ReasonQuota,
			server.JSInsufficientResourcesErr:    messaging.ReasonQuota,
			server.JSMemoryResourcesExceededErr:  messaging.ReasonQuota,
			server.JSStorageResourcesExceededErr: messaging.ReasonQuota,
			server.JSNoLimitsErr:                 messaging.ReasonQuota,

			server.JSClusterNotAvailErr:                      messaging.ReasonBusy,
			server.JSClusterNotLeaderErr:                     messaging.ReasonBusy,
			server.JSClusterNotAssignedErr:                   messaging.ReasonBusy,
			server.JSNotEnabledErr:                           messaging.ReasonBusy,
			server.JSNotEnabledForAccountErr:                 messaging.ReasonBusy,
			server.JSStreamOfflineErr:                        messaging.ReasonBusy,
			server.JSStreamTooManyRequests:                   messaging.ReasonBusy,
			server.JSStreamDuplicateMessageConflict:          messaging.ReasonBusy,
			server.JSStreamExpectedLastSeqPerSubjectNotReady: messaging.ReasonBusy,

			server.JSStreamSealedErr:               messaging.ReasonInvalid,
			server.JSStreamRollupFailedF:           messaging.ReasonInvalid,
			server.JSStreamWrongLastSequenceErrF:   messaging.ReasonInvalid,
			server.JSMessageTTLInvalidErr:          messaging.ReasonInvalid,
			server.JSMessageTTLDisabledErr:         messaging.ReasonInvalid,
			server.JSMessageSchedulesDisabledErr:   messaging.ReasonInvalid,
			server.JSMessageSourceHdrNotAllowedErr: messaging.ReasonInvalid,
			server.JSMessageIncrInvalidErr:         messaging.ReasonInvalid,
		}
		for id, reason := range want {
			e := server.ApiErrors[id]
			if err := answered(t, fmt.Sprintf(`{"error":{"code":%d,"err_code":%d,"description":%q},"stream":"ORDERS","seq":0}`, e.Code, e.ErrCode, e.Description)); !wiretest.Refused(err, reason) {
				t.Errorf("%d %q is %v, want %q", e.ErrCode, e.Description, err, reason)
			}
		}
		// A server may have errors that this client does not know.
		for code, reason := range map[int]messaging.Reason{400: messaging.ReasonInvalid, 404: messaging.ReasonInvalid, 429: messaging.ReasonBusy, 500: messaging.ReasonBusy, 503: messaging.ReasonBusy} {
			if err := answered(t, fmt.Sprintf(`{"error":{"code":%d,"err_code":19999}}`, code)); !wiretest.Refused(err, reason) {
				t.Errorf("an unknown error of class %d is %v, want %q", code, err, reason)
			}
		}
	})
}

// answered returns what a reply with body says of a message.
func answered(t *testing.T, body string) error {
	t.Helper()
	ok, err := confirmation(&nats.Msg{Data: []byte(body)})
	if !ok {
		t.Fatalf("%s is no answer of a stream", body)
	}
	return err
}

// The store of a stream says in words alone why it takes no message.
func TestReasonsOfTheStore(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		for _, tc := range []struct {
			err    error
			reason messaging.Reason
		}{
			{server.ErrMaxMsgs, messaging.ReasonQuota},
			{server.ErrMaxBytes, messaging.ReasonQuota},
			{server.ErrMaxMsgsPerSubject, messaging.ReasonQuota},
			{server.ErrMsgTooLarge, messaging.ReasonTooLarge},
			{server.ErrStoreClosed, messaging.ReasonBusy},
			{errors.New("no space left on device"), messaging.ReasonBusy},
		} {
			e := server.NewJSStreamStoreFailedError(tc.err)
			if err := answered(t, fmt.Sprintf(`{"error":{"code":%d,"err_code":%d,"description":%q}}`, e.Code, e.ErrCode, e.Description)); !wiretest.Refused(err, tc.reason) {
				t.Errorf("%q is %v, want %q", e.Description, err, tc.reason)
			}
		}
	})
}

// An error holds what the server said, and never more of it than a line of the
// log should have.
func TestWhatAServerSaysIsCut(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		text := "stream " + strings.Repeat("x", 1000)
		c := newConn(nil, nil, "", "")
		p := &pending{subject: "orders", answer: make(chan error, 1)}
		c.waiting[1] = p
		if err := c.complain(noPublish + `"orders" ` + text); err != nil {
			t.Fatalf("complain = %v", err)
		}
		if err := c.complain(noSubscribe + text); err != nil {
			t.Fatalf("complain = %v", err)
		}
		for name, err := range map[string]error{
			"an answer of a stream":          answered(t, fmt.Sprintf(`{"error":{"code":400,"err_code":1,"description":%q}}`, text)),
			"the end of a connection":        farewell(text, true),
			"a subject that is not allowed":  <-p.answer,
			"a user without a place to hear": c.noInbox,
		} {
			if s := err.Error(); !strings.Contains(s, "stream xxx") || len(s) > 600 {
				t.Errorf("%s: an error of %d bytes: %s", name, len(s), s)
			}
		}
	})
}

// A subject that a server names in an error is the one of the message, whatever
// letters it has.
func TestSubjectOf(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		for _, want := range []string{"orders.created", `a"b\c`, "é.日本\u200b", strings.Repeat("x", 2048)} {
			if got, ok := subjectOf(fmt.Sprintf("%q and more", want)); !ok || got != want {
				t.Errorf("subjectOf = %q, %v; want %q", got, ok, want)
			}
		}
		for _, text := range []string{"", "orders", `"orders`} {
			if got, ok := subjectOf(text); ok {
				t.Errorf("subjectOf(%q) = %q", text, got)
			}
		}
	})
}
