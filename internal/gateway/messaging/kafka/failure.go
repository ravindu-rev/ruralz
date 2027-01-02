// Copyright 2027 Revington
// SPDX-License-Identifier: Apache-2.0

package kafka

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/twmb/franz-go/pkg/kerr"

	"github.com/ravindu-rev/ruralz/internal/gateway/messaging"
	"github.com/ravindu-rev/ruralz/internal/gateway/upstream/resilience"
)

// verdict is what the client does after the answer to a batch.
type verdict uint8

const (
	// taken: the broker has the batch.
	taken verdict = iota
	// split: the batch is too large in one piece.
	split
	// sift: some records of the batch are invalid, maybe not all of them.
	sift
	// refuse: no batch like it is ever taken.
	refuse
	// renumber: the numbers of the batch are not the next ones that the broker
	// expects from this producer.
	renumber
	// elsewhere: another broker leads the partition.
	elsewhere
	// repeat: the same batch can be taken a moment later.
	repeat
)

// ruling is what the answer to a batch means.
type ruling struct {
	do verdict
	// kind and reason say how the messages end, where nothing else helps them.
	kind   resilience.Kind
	reason messaging.Reason
	// maybe says that the broker may have stored the batch all the same, and
	// damaged that it may have arrived otherwise than it went out.
	maybe, damaged bool
}

// judge returns what a partition's error code in the answer to a produce request
// means. The package documentation has this table in words.
func judge(code int16) ruling {
	refused := func(do verdict, reason messaging.Reason) ruling {
		return ruling{do: do, kind: resilience.KindRefused, reason: reason}
	}
	switch code {
	case 0, kerr.DuplicateSequenceNumber.Code:
		return ruling{do: taken}
	case kerr.MessageTooLarge.Code, kerr.RecordListTooLarge.Code:
		return refused(split, messaging.ReasonTooLarge)
	case kerr.InvalidRecord.Code, kerr.InvalidTimestamp.Code:
		return refused(sift, messaging.ReasonInvalid)
	case kerr.CorruptMessage.Code:
		// A broker before 2.4 calls an invalid record by this name too.
		return ruling{do: sift, kind: resilience.KindRefused, reason: messaging.ReasonInvalid, damaged: true}
	case kerr.InvalidRequest.Code, kerr.InvalidRequiredAcks.Code, kerr.PolicyViolation.Code:
		return refused(refuse, messaging.ReasonInvalid)
	case kerr.UnsupportedVersion.Code, kerr.UnsupportedCompressionType.Code, kerr.UnsupportedForMessageFormat.Code:
		return refused(refuse, messaging.ReasonUnsupported)
	case kerr.TopicAuthorizationFailed.Code, kerr.ClusterAuthorizationFailed.Code, kerr.TransactionalIDAuthorizationFailed.Code,
		kerr.InvalidTopicException.Code: // a topic of Kafka itself, to which no client may write.
		return refused(refuse, messaging.ReasonNotAllowed)
	case kerr.OutOfOrderSequenceNumber.Code, kerr.UnknownProducerID.Code, kerr.InvalidProducerEpoch.Code,
		kerr.ProducerFenced.Code, kerr.InvalidProducerIDMapping.Code, kerr.InvalidTxnState.Code:
		return refused(renumber, messaging.ReasonBusy)
	case kerr.UnknownTopicOrPartition.Code, kerr.UnknownTopicID.Code, kerr.InconsistentTopicID.Code,
		kerr.LeaderNotAvailable.Code, kerr.NotLeaderForPartition.Code, kerr.BrokerNotAvailable.Code,
		kerr.ReplicaNotAvailable.Code, kerr.ListenerNotFound.Code, kerr.FencedLeaderEpoch.Code,
		kerr.UnknownLeaderEpoch.Code, kerr.PreferredLeaderNotAvailable.Code, kerr.EligibleLeadersNotAvailable.Code:
		return refused(elsewhere, messaging.ReasonBusy)
	case kerr.NotEnoughReplicas.Code:
		return refused(repeat, messaging.ReasonReplicas)
	case kerr.NotEnoughReplicasAfterAppend.Code:
		return ruling{do: repeat, kind: resilience.KindRefused, reason: messaging.ReasonReplicas, maybe: true}
	case kerr.ThrottlingQuotaExceeded.Code:
		return refused(repeat, messaging.ReasonQuota)
	case kerr.RequestTimedOut.Code:
		return ruling{do: repeat, kind: resilience.KindTimeout, maybe: true}
	case kerr.NetworkException.Code:
		return ruling{do: repeat, kind: resilience.KindReset, maybe: true}
	default:
		return ruling{do: repeat, kind: resilience.KindRefused, reason: messaging.ReasonBusy, maybe: true}
	}
}

// failure returns how a message ends that the ruling ends, with the broker's own
// words where it has some.
func (r ruling) failure(code int16, words *string) *messaging.Error {
	return &messaging.Error{Kind: r.kind, Reason: r.reason, Err: brokerError(code, words)}
}

// brokerError returns the error of a broker's answer.
func brokerError(code int16, words *string) error {
	err := kerr.ErrorForCode(code)
	if err == kerr.UnknownServerError && code != kerr.UnknownServerError.Code { //nolint:errorlint // the library returns this very value for a code that it does not know.
		err = fmt.Errorf("error code %d: %w", code, err)
	}
	if words != nil && *words != "" {
		err = fmt.Errorf("%w (%s)", err, *words)
	}
	return err
}

// notPermitted reports whether a broker refuses a question with code because of
// who the Node is.
func notPermitted(code int16) bool {
	switch code {
	case kerr.TopicAuthorizationFailed.Code, kerr.ClusterAuthorizationFailed.Code, kerr.TransactionalIDAuthorizationFailed.Code:
		return true
	}
	return false
}

// signInCode reports whether err refuses a sign-in.
func signInCode(err *kerr.Error) bool {
	switch err.Code {
	case kerr.SaslAuthenticationFailed.Code, kerr.UnsupportedSaslMechanism.Code, kerr.IllegalSaslState.Code:
		return true
	}
	return false
}

// tooOld reports whether the library sent nothing because the broker does not
// know the request, or not in a version that has what the client needs. The
// library has no name for these errors, so they are known by their words, which
// a test holds.
func tooOld(err error) bool {
	if err == nil {
		return false
	}
	s := err.Error()
	return strings.Contains(s, "broker is too old") || strings.Contains(s, "below the user defined min")
}

// behindAnother reports whether the connection of a request has ended while the broker
// still had another one before it. See tooOld for the words.
func behindAnother(err error) bool {
	return err != nil && strings.Contains(err.Error(), "the broker connection has died")
}

// connectFailure says why there is no connection to a broker that takes
// requests. ctx is that of the client, not the one of the try.
func connectFailure(ctx context.Context, err error) *messaging.Error {
	var (
		dial  *dialError
		known *messaging.Error
		code  *kerr.Error
	)
	if errors.As(err, &dial) {
		err = dial.why
	}
	switch {
	case errors.As(err, &known):
		return known
	case errors.As(err, &code) && signInCode(code):
		return messaging.Refused(messaging.ReasonSignIn, err)
	case tooOld(err):
		return messaging.Refused(messaging.ReasonUnsupported, err)
	}
	return &messaging.Error{Kind: resilience.ClassifyStage(ctx, err, resilience.StageDial), Err: err}
}

// requestFailure says why a produce request has no answer. A request of which
// nothing went out had no connection. ctx is that of the client.
func requestFailure(ctx context.Context, err error, wrote bool) *messaging.Error {
	switch {
	case errors.Is(err, errSlow):
		return &messaging.Error{Kind: resilience.KindTimeout, Err: err}
	case wrote:
		return &messaging.Error{Kind: resilience.KindReset, Err: err}
	}
	return connectFailure(ctx, err)
}

// telling orders the reasons why no broker of a cluster answers by how much they
// say. Where the brokers differ, the state of the client is the one that says
// most, so that it does not change with the broker that was asked last.
func telling(why *messaging.Error) int {
	switch {
	case why.Reason == messaging.ReasonSignIn:
		return 4
	case why.Kind == resilience.KindRefused:
		return 3
	case why.Kind == resilience.KindTLS:
		return 2
	case why.Kind != resilience.KindConnect:
		return 1
	}
	return 0
}
