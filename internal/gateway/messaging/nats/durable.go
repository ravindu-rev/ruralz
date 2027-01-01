// Copyright 2027 Revington
// SPDX-License-Identifier: Apache-2.0

package nats

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/nats-io/nats.go"
	"github.com/nats-io/nats.go/jetstream"

	"github.com/ravindu-rev/ruralz/internal/gateway/ingress"
	"github.com/ravindu-rev/ruralz/internal/gateway/messaging"
	"github.com/ravindu-rev/ruralz/internal/gateway/messaging/wire"
	"github.com/ravindu-rev/ruralz/pkg/config/v1alpha1"
)

const (
	// ackWait is how long the server waits for a Node with a message, of a
	// durable consumer that a Node creates (target).
	ackWait = 30 * time.Second
	// shortestWait is the shortest AckWait with which a Node uses a durable
	// consumer (target).
	shortestWait = 5 * time.Second
	// mostWaiting is how many requests for messages wait at a durable consumer
	// that a Node creates (target). Each Node has one, and two for a moment when
	// it changes the server.
	mostWaiting = 16 << 10
	// longestName is how long the name of a stream or of a consumer may be.
	longestName = 255
)

// Codes of the JetStream API for a durable consumer whose class alone does not
// say what they mean.
const (
	codeNameInUse         = 10013
	codeNoConsumer        = 10014
	codeMostConsumers     = 10026
	codeAccountNotEnabled = 10039
	codeNoStream          = 10059
	codeNotEnabled        = 10076
	codeNotInStream       = 10093
	codeStillActive       = 10105
	codeExists            = 10148
)

var (
	errNoAPI       = errors.New("503 no responders available for the JetStream API: no server of the cluster has JetStream for this account")
	errNoReply     = errors.New("the JetStream API did not answer in time")
	errNoJetStream = errors.New("the server is older than NATS 2.2 and has no JetStream")
	errOneTopic    = errors.New("the server is older than NATS 2.10, where a durable consumer has one subject")
)

// durable is the configuration of a durable consumer, as far as a Node writes or
// reads it. A server may know more values than the library, so they are texts.
type durable struct {
	Name           string          `json:"name,omitempty"`
	Durable        string          `json:"durable_name,omitempty"`
	DeliverPolicy  string          `json:"deliver_policy"`
	DeliverSubject string          `json:"deliver_subject,omitempty"`
	FilterSubject  string          `json:"filter_subject,omitempty"`
	FilterSubjects []string        `json:"filter_subjects,omitempty"`
	AckPolicy      string          `json:"ack_policy"`
	AckWait        time.Duration   `json:"ack_wait,omitempty"`
	BackOff        []time.Duration `json:"backoff,omitempty"`
	MaxDeliver     int             `json:"max_deliver,omitempty"`
	MaxAckPending  int             `json:"max_ack_pending,omitempty"`
	MaxWaiting     int             `json:"max_waiting,omitempty"`
	ReplayPolicy   string          `json:"replay_policy"`
	HeadersOnly    bool            `json:"headers_only,omitempty"`
	PriorityGroups []string        `json:"priority_groups,omitempty"`
	// The most that one request may ask for; zero is no limit.
	MaxBatch   int           `json:"max_batch,omitempty"`
	MaxExpires time.Duration `json:"max_expires,omitempty"`
	MaxBytes   int64         `json:"max_bytes,omitempty"`
}

// says is the answer of the JetStream API to a question about a durable
// consumer.
type says struct {
	Created time.Time `json:"created"`
	Config  durable   `json:"config"`
	// Delivered has how many deliveries there have been, Pending is how many
	// messages nobody has got yet, and AckPending how many are out there without an
	// acknowledgment.
	Delivered struct {
		Consumer uint64 `json:"consumer_seq"`
	} `json:"delivered"`
	Pending    uint64              `json:"num_pending"`
	AckPending uint64              `json:"num_ack_pending"`
	Error      *jetstream.APIError `json:"error"`
}

// wanted is the durable consumer that the Nodes with s create. Nothing in it
// depends on the Node, so each of them may be the first. MaxAckPending is
// without limit: each Node asks for no more messages than it can begin, and a
// limit for all of them together would leave Nodes of a large Cluster idle.
func wanted(s *ingress.Subscription) *durable {
	d := &durable{
		Name: s.Group, Durable: s.Group, DeliverPolicy: "new", AckPolicy: "explicit", AckWait: ackWait,
		MaxDeliver: -1, MaxAckPending: -1, MaxWaiting: mostWaiting, ReplayPolicy: "instant",
	}
	if s.Start == v1alpha1.EventStartEarliest {
		d.DeliverPolicy = "all"
	}
	if len(s.Topics) == 1 {
		d.FilterSubject = s.Topics[0]
	} else {
		d.FilterSubjects = slices.Sorted(slices.Values(s.Topics))
	}
	return d
}

// wait returns how long the server waits for a Node with a message: for each
// delivery the next one of BackOff, where there is one, in place of AckWait.
func (d *durable) wait() time.Duration {
	if len(d.BackOff) > 0 {
		return slices.Min(d.BackOff)
	}
	return d.AckWait
}

// misfit returns why a Node cannot use the durable consumer d for topics, and ""
// when it can.
func (d *durable) misfit(topics []string) string {
	have := d.FilterSubjects
	switch {
	case d.FilterSubject != "":
		have = []string{d.FilterSubject}
	case len(have) == 0:
		have = []string{">"}
	}
	have, want := slices.Sorted(slices.Values(have)), slices.Sorted(slices.Values(topics))
	switch {
	case d.DeliverSubject != "":
		return "is a push consumer and no pull consumer"
	case !slices.Equal(have, want):
		return fmt.Sprintf("has the subjects %s and not %s", wire.Quote(strings.Join(have, " ")), wire.Quote(strings.Join(want, " ")))
	case d.AckPolicy != "explicit":
		return fmt.Sprintf("has the acknowledgment policy %s and not explicit", wire.Quote(d.AckPolicy))
	case d.MaxDeliver > 0:
		return fmt.Sprintf("has max_deliver %d, after which a message is lost", d.MaxDeliver)
	case d.wait() < shortestWait:
		return fmt.Sprintf("waits %v for an acknowledgment, less than %v", d.wait(), shortestWait)
	case len(d.PriorityGroups) > 0:
		return "has priority groups"
	case d.HeadersOnly:
		return "delivers the headers of a message without its value"
	}
	return ""
}

// checkName returns why no stream or consumer can have name.
func checkName(name string) error {
	switch {
	case name == "":
		return errors.New("it is empty")
	case len(name) > longestName:
		return fmt.Errorf("it has more than %d bytes", longestName)
	case strings.ContainsFunc(name, func(r rune) bool { return r <= ' ' || r == 0x7f || strings.ContainsRune(`.*>/\`, r) }):
		return errors.New(`it has a blank, a control character, or one of . * > / \`)
	}
	return nil
}

// unusable returns why the JetStream API has no durable consumer for the Node.
func unusable(e *jetstream.APIError) *messaging.Error {
	cause := fmt.Errorf("the JetStream API says %s (%d)", wire.Quote(e.Description), e.ErrorCode)
	switch e.ErrorCode {
	case codeNoStream, codeNotEnabled, codeAccountNotEnabled:
		return messaging.Refused(messaging.ReasonUnknownStream, cause)
	case codeNotInStream:
		return messaging.Refused(messaging.ReasonUnknownTopic, cause)
	case codeMostConsumers, codeAccountResources, codeResources, codeMemory, codeStorage, codeNoLimits:
		return messaging.Refused(messaging.ReasonQuota, cause)
	case codeNoConsumer:
		// It went just now.
		return messaging.Refused(messaging.ReasonBusy, cause)
	default:
		if isThere(e) || e.Code >= http.StatusInternalServerError || e.Code == http.StatusTooManyRequests {
			return messaging.Refused(messaging.ReasonBusy, cause)
		}
		return messaging.Refused(messaging.ReasonConsumer, cause)
	}
}

// nobody reports whether m says that nobody listens on the subject of a request.
func nobody(m *nats.Msg) bool {
	return len(m.Data) == 0 && m.Header.Get("Status") == strconv.Itoa(http.StatusServiceUnavailable)
}

// look asks the server what the durable consumer is.
func (s *session) look() {
	if s.trouble.IsZero() {
		s.trouble = s.now
	}
	if !s.feed.lib.HeadersSupported() {
		s.fail(messaging.Refused(messaging.ReasonUnknownStream, errNoJetStream))
		return
	}
	s.phase, s.due = looking, s.now.Add(s.s.ConnectTimeout)
	// A Node that cannot confirm messages takes none: each would come again and
	// again. The server says so before it answers the question, and a durable
	// consumer takes this for no message.
	s.probe, s.unheard = s.token(), false
	s.publish("$JS.ACK."+s.s.Stream+"."+s.s.Group+".1.0.0.0.0", s.feed.answer(s.probe), []byte(working))
	s.inquire(s.about(), nil)
}

// nobodyHears is why the Node looks at the durable consumer again once nobody
// listens to its words: the consumer changes its leader or is gone, or another
// account has it and does not import them.
func (s *session) nobodyHears() *messaging.Error {
	return messaging.Refused(messaging.ReasonBusy, fmt.Errorf("503 no responders available for $JS.ACK.%s.%s.>, where the Node says what became of a message", s.s.Stream, s.s.Group))
}

// inquire asks the JetStream API, whose answer hear gets.
func (s *session) inquire(subject string, body []byte) {
	s.question = s.token()
	s.publish(subject, s.feed.answer(s.question), body)
}

// create asks the server to create the durable consumer. Of two Nodes that do so
// at once, both get the one that is there then.
func (s *session) create() {
	if len(s.s.Topics) > 1 && !s.feed.atLeast(2, 10) {
		s.fail(messaging.Refused(messaging.ReasonConsumer, errOneTopic))
		return
	}
	want := wanted(&s.s)
	body, err := json.Marshal(struct {
		Stream string   `json:"stream_name"`
		Config *durable `json:"config"`
		// A server before NATS 2.10 does not know it, and changes a consumer that
		// another program creates at the same moment with other settings.
		Action string `json:"action"`
	}{s.s.Stream, want, "create"})
	if err != nil {
		s.err = err
		return
	}
	subject := "$JS.API.CONSUMER.CREATE." + s.s.Stream + "." + s.s.Group
	if want.FilterSubject != "" {
		subject += "." + want.FilterSubject
	}
	s.phase, s.due = creating, s.now.Add(s.s.ConnectTimeout)
	s.inquire(subject, body)
}

// hear takes the answer of the JetStream API to the last question.
func (s *session) hear(m *nats.Msg) {
	if s.phase != looking && s.phase != creating {
		return
	}
	if nobody(m) {
		s.fail(messaging.Refused(messaging.ReasonUnknownStream, errNoAPI))
		return
	}
	var a says
	if err := json.Unmarshal(m.Data, &a); err != nil {
		s.fail(messaging.Refused(messaging.ReasonBusy, fmt.Errorf("the JetStream API gives an answer that nobody can read: %w", err)))
		return
	}
	switch {
	case a.Error == nil:
		s.found(&a)
	case s.phase == looking && a.Error.ErrorCode == codeNoConsumer:
		s.create()
	case s.phase == creating && !s.looked && isThere(a.Error):
		s.looked = true
		s.look()
	default:
		s.fail(unusable(a.Error))
	}
}

// isThere reports whether e says that the consumer to create is there already,
// with other settings.
func isThere(e *jetstream.APIError) bool {
	switch e.ErrorCode {
	case codeNameInUse, codeStillActive, codeExists:
		return true
	default:
		return false
	}
}

// found uses the durable consumer that the server has, if it fits.
func (s *session) found(a *says) {
	if !s.born.Equal(a.Created) {
		s.void()
	}
	s.born, s.limits = a.Created, a.Config
	s.tally.hears(a, s.now)
	// One that does not fit may wait for less time.
	s.wait = max(a.Config.wait(), shortestWait)
	if !s.known {
		s.known = true
		for _, l := range s.leases.all() {
			l.last = time.Time{}
			if l.says != back || len(l.asked) == 0 {
				s.leases.later(l, s.now)
			}
		}
	}
	if why := a.Config.misfit(s.s.Topics); why != "" {
		s.fail(messaging.Refused(messaging.ReasonConsumer, fmt.Errorf("the consumer %s %s", wire.Quote(s.s.Group), why)))
		return
	}
	if s.phase == looking && s.unheard {
		if s.deaf++; s.deaf > 1 {
			s.fail(s.nobodyHears())
			return
		}
		// Another Node may have created it between the word and the question.
		s.phase, s.due = resting, s.now.Add(messaging.Reconnect().Pause(s.deaf, wire.Draw(s.s.Rand)))
		return
	}
	s.phase, s.due = trying, time.Time{}
}
