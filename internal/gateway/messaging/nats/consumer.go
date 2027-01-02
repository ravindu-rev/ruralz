// Copyright 2027 Revington
// SPDX-License-Identifier: Apache-2.0

package nats

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"math/rand/v2"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode"

	"github.com/nats-io/nats.go"

	"github.com/ravindu-rev/ruralz/internal/gateway/ingress"
	"github.com/ravindu-rev/ruralz/internal/gateway/messaging"
	"github.com/ravindu-rev/ruralz/internal/gateway/messaging/wire"
)

// longestFilter keeps the line that creates a durable consumer, which names its
// subject, under the 4 KiB at which a server closes the connection.
const longestFilter = 2048

// envelope is room beside the value and the headers of a message: a server counts
// the subject and the reply subject to its size.
const envelope = 4 << 10

// OpenConsumer returns a client that reads the subjects of s from its stream with
// its durable consumer; it is an ingress.Open. It fails for settings that no
// server could take.
func OpenConsumer(s ingress.Subscription) (ingress.Consumer, error) {
	l, err := newLogin(s.SignIn)
	switch {
	case err != nil:
		return nil, err
	case len(s.Addresses) == 0:
		return nil, errors.New("no address of a server")
	case len(s.Topics) == 0:
		return nil, errors.New("no subject to read")
	case s.MaxInFlight < 1:
		return nil, fmt.Errorf("maxInFlight is %d", s.MaxInFlight)
	}
	if err := checkName(s.Stream); err != nil {
		return nil, fmt.Errorf("no stream has the name %q: %w", s.Stream, err)
	}
	if err := checkName(s.Group); err != nil {
		return nil, fmt.Errorf("no durable consumer has the name %q: %w", s.Group, err)
	}
	for _, topic := range s.Topics {
		if err := checkFilter(topic); err != nil {
			return nil, fmt.Errorf("NATS has no subject %q: %w", topic, err)
		}
	}
	s.Topics = slices.Compact(slices.Sorted(slices.Values(s.Topics)))
	s.Rand = &shared{from: s.Rand}
	r := &reader{
		s: s, ring: wire.NewRing(s.Addresses, s.Rand), leases: newLeases(),
		room: min(max(s.MaxValueBytes, 0), largestMessage) + min(max(s.MaxHeaderBytes, 0), largestMessage) + envelope,
	}
	r.dialer = dialer{Connection: &r.s.Connection, login: l, largest: largestMessage}
	return wire.Consume(&r.s, r), nil
}

// checkFilter returns why topic is no subject that a durable consumer can have.
func checkFilter(topic string) error {
	if len(topic) > longestFilter {
		return fmt.Errorf("it has more than %d bytes", longestFilter)
	}
	if strings.ContainsFunc(topic, func(r rune) bool { return unicode.IsSpace(r) || unicode.IsControl(r) }) {
		return errors.New("it has white space or a control character")
	}
	tokens := strings.Split(topic, ".")
	for i, token := range tokens {
		switch {
		case token == "":
			return errors.New("it has an empty token")
		case token == "*", token == ">" && i == len(tokens)-1:
		case strings.ContainsAny(token, "*>"):
			return errors.New("* stands for a whole token, and > for all tokens at the end")
		}
	}
	return nil
}

// shared is a source that two goroutines draw from: a session, and the one that
// connects to the next server meanwhile.
type shared struct {
	mu   sync.Mutex
	from rand.Source
}

// Uint64 implements rand.Source.
func (s *shared) Uint64() uint64 {
	s.mu.Lock()
	defer s.mu.Unlock()
	return wire.Draw(s.from)
}

// reader is what reads for one event source, and what outlives its connections.
// It belongs to the goroutine of the sessions.
type reader struct {
	s      ingress.Subscription
	dialer dialer
	ring   *wire.Ring
	// room is how much of the memory a message of those takes that are asked for
	// together.
	room int64

	leases *leases
	// held is how many of MaxInFlight are taken, and large the message in Work
	// that was larger than room and asked for alone.
	held  int
	large *lease
	// tokens and requests count what the Node asked.
	tokens, requests uint64

	// born is when the durable consumer was created, wait how long it waits for a
	// Node with a message, and limits what it allows a request.
	born   time.Time
	wait   time.Duration
	limits durable
}

// Owes implements wire.Reader.
func (r *reader) Owes(c *wire.Consumer[*lease]) bool {
	now := r.s.Clock.Now()
	work := c.Look()
	_ = r.returned(work.Returned, now) // A panic in one of them has been told already.
	if work.Working > 0 {
		return true
	}
	for _, l := range r.leases.all() {
		if l.says == done || now.Before(l.until) {
			return true
		}
	}
	return false
}

// returned takes the messages that Work has returned. It returns a panic in one
// of them, which the message is not done with.
func (r *reader) returned(jobs []*wire.Job[*lease], now time.Time) (panicked error) {
	for _, j := range jobs {
		l := j.Of
		r.held -= l.share
		if r.large == l {
			r.large = nil
		}
		if j.Err != nil {
			panicked = j.Err
		}
		switch {
		case l.over:
		case j.Done:
			// The server takes it also after until, whoever has the message then.
			r.leases.say(l, done, now)
		case now.Before(l.until):
			r.leases.say(l, back, now)
		default:
			r.leases.forget(l)
		}
	}
	return panicked
}

// void forgets every message, since the durable consumer that gave them is gone.
// Another one has given them to nobody yet, and may have other messages under
// their sequences. So nobody hears of these, and Work may not begin with them.
func (r *reader) void() {
	for _, l := range r.leases.all() {
		if l.job != nil {
			l.job.Stop()
		}
		r.leases.forget(l)
	}
}

// cut forgets what the server has not answered, since the connection is gone. What
// the Node gave back is not given back again: the server may have heard it. What had
// still to wait for the end of a request goes back over the next connection at once.
func (r *reader) cut() {
	for _, l := range r.leases.all() {
		switch {
		case l.says != back:
			r.leases.silence(l)
		case len(l.asked) > 0:
			r.leases.forget(l)
		default:
			r.leases.later(l, time.Time{})
		}
	}
}

// message returns m as Work gets it, with its first headers in the order of their names.
func message(m *nats.Msg, meta *nats.MsgMetadata) *ingress.Message {
	out := &ingress.Message{
		Topic: m.Subject, Value: m.Data, Time: meta.Timestamp.UTC(),
		Position: meta.Stream + "/" + strconv.FormatUint(meta.Sequence.Stream, 10),
	}
	if out.Value == nil {
		out.Value = []byte{}
	}
	for _, name := range slices.Sorted(maps.Keys(m.Header)) {
		for _, value := range m.Header[name] {
			if len(out.Headers) == ingress.MaxHeaders {
				return out
			}
			out.Headers = append(out.Headers, messaging.Header{Name: name, Value: value})
		}
	}
	return out
}

// Session implements wire.Reader.
func (r *reader) Session(ctx context.Context, c *wire.Consumer[*lease]) error {
	s := &session{
		reader: r, c: c, dialed: make(chan dialed, 1), news: make(chan struct{}, 1),
		// Each message of Work has three words without an answer at most, and comes
		// once more; each that Work has returned has as many.
		in: make(chan *nats.Msg, 4*(r.s.MaxInFlight+mostTold)),
	}
	f, err := r.connect(ctx, s.in, s.news)
	if err != nil {
		return err
	}
	s.feed = f
	ctx, cancel := context.WithCancel(ctx)
	defer s.end()
	defer s.beside.Wait()
	defer cancel()
	s.timer, s.turn = r.s.Clock.NewTimer(time.Hour), r.s.Clock.NewTimer(ingress.LagPace)
	defer s.timer.Stop()
	defer s.turn.Stop()
	return s.run(ctx)
}
