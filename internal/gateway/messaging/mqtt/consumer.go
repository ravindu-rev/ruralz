// Copyright 2027 Revington
// SPDX-License-Identifier: Apache-2.0

package mqtt

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/ravindu-rev/ruralz/internal/brokermsg"
	"github.com/ravindu-rev/ruralz/internal/gateway/ingress"
	"github.com/ravindu-rev/ruralz/internal/gateway/messaging"
	"github.com/ravindu-rev/ruralz/internal/gateway/messaging/wire"
	"github.com/ravindu-rev/ruralz/internal/gateway/mqtt/packet"
	"github.com/ravindu-rev/ruralz/pkg/config/v1alpha1"
)

const (
	// envelope is room beside the value and the headers of a message, for its topic
	// and the lengths of all of them.
	envelope = 64 << 10
	// mostIDs is how many Packet IDs there are.
	mostIDs = 65535
)

// OpenConsumer returns a client that reads the topics of s as one of those that
// share the subscription s.Group; it is an ingress.Open. It fails for settings that
// no broker could take.
func OpenConsumer(s ingress.Subscription) (ingress.Consumer, error) {
	if err := checkSignIn(s.SignIn.Basic); err != nil {
		return nil, err
	}
	filters := slices.Compact(slices.Sorted(slices.Values(s.Topics)))
	switch {
	case len(s.Addresses) == 0:
		return nil, errors.New("no address of a broker")
	case len(filters) == 0:
		return nil, errors.New("no topic to read")
	case len(filters) > mostIDs:
		return nil, fmt.Errorf("%d topics, and a client subscribes to %d at a time", len(filters), mostIDs)
	case s.MaxInFlight < 1:
		return nil, fmt.Errorf("maxInFlight is %d", s.MaxInFlight)
	}
	if err := checkGroup(s.Group); err != nil {
		return nil, fmt.Errorf("no shared subscription has the name %q: %w", s.Group, err)
	}
	for i, topic := range filters {
		filters[i] = "$share/" + s.Group + "/" + topic
		if err := checkFilter(topic, filters[i]); err != nil {
			return nil, fmt.Errorf("MQTT has no topic filter %q: %w", topic, err)
		}
	}
	s.MaxInFlight = min(s.MaxInFlight, mostIDs)
	r := &reader{s: s, ring: wire.NewRing(s.Addresses, s.Rand), filters: filters}
	r.dialer = dialer{
		Connection: &r.s.Connection, takes: forConsumer, largest: largest(&s),
		receive: uint16(s.MaxInFlight), //nolint:gosec // G115: at most mostIDs.
	}
	return wire.Consume(&r.s, r), nil
}

// checkGroup returns why group is no name of a shared subscription.
func checkGroup(group string) error {
	if group == "" {
		return errors.New("it is empty")
	}
	if strings.ContainsAny(group, "/+#") {
		return errors.New("it has a /, + or #")
	}
	return brokermsg.CheckText(v1alpha1.UpstreamProtocolMQTT, group)
}

// checkFilter returns why nobody can subscribe to topic, which shared is with the
// name of the shared subscription.
func checkFilter(topic, shared string) error {
	if err := brokermsg.CheckText(v1alpha1.UpstreamProtocolMQTT, topic); err != nil {
		return err
	}
	if packet.Shared(topic) {
		return errors.New("it is one of a shared subscription already")
	}
	all := packet.Subscriptions()
	all.Add(shared, packet.NewOptions(packet.AtLeastOnce))
	_, err := (&packet.Subscribe{ID: 1, Filters: all}).Append(nil, packet.V5)
	return err
}

// largest returns the size of the largest packet with a message that a request may be.
// A larger one comes alone, if it comes at all.
func largest(s *ingress.Subscription) int {
	size := int64(envelope)
	for _, part := range []int64{s.MaxValueBytes, s.MaxHeaderBytes} {
		size += min(max(part, 0), ingress.MaxMessageBytes)
	}
	return int(min(size, ingress.MaxMessageBytes))
}

// reader is what reads for one event source, and what outlives its connections.
// It belongs to the goroutine of the sessions.
type reader struct {
	s      ingress.Subscription
	dialer dialer
	ring   *wire.Ring
	// filters are the topics with the name of the shared subscription.
	filters []string
	// refused is why a broker refused one of them the last time; nil once it has
	// taken them all.
	refused *messaging.Error
	// large is the one message in memory that is larger than a request may be: it
	// begins to come, or Work has it, whatever became of its connection.
	large *parcel
}

// Owes implements wire.Reader. A message belongs to the connection that it came on,
// so a broker never hears of it on another one.
func (*reader) Owes(*wire.Consumer[*parcel]) bool { return false }

// Session implements wire.Reader. A broker that shuts down says so and ends the
// connection at once, so the client does not pause before it goes to the next one,
// which a source that closes has no use for.
func (r *reader) Session(ctx context.Context, c *wire.Consumer[*parcel]) error {
	err := r.visit(ctx, c)
	var why *messaging.Error
	if c.Leaving() || !errors.Is(err, errShutsDown) || !errors.As(err, &why) {
		return err
	}
	c.Drains(false)
	c.Down(why)
	return r.visit(ctx, c)
}

// visit holds one connection to the next broker that takes one.
func (r *reader) visit(ctx context.Context, c *wire.Consumer[*parcel]) error {
	var l *line
	var d *desk
	err := r.ring.Round(ctx, func(ctx context.Context, address string) error {
		l = newLine(r.s.Clock, r.s.ConnectTimeout)
		d = newDesk(l, r.filters)
		return r.dialer.open(ctx, address, l, d)
	})
	if err != nil {
		return err
	}
	v := &visit{reader: r, c: c, line: l, desk: d, beat: l.beat(), timer: r.s.Clock.NewTimer(forever)}
	defer v.end(ctx)
	return v.run(ctx)
}
