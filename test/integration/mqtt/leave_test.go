// Copyright 2027 Revington
// SPDX-License-Identifier: Apache-2.0

//go:build integration

package mqtt

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/ravindu-rev/ruralz/internal/gateway/ingress/ingresstest"
	"github.com/ravindu-rev/ruralz/internal/gateway/messaging/wire/wiretest"
	"github.com/ravindu-rev/ruralz/internal/gateway/upstream/resilience"
)

// talks is the configuration of a broker that says all it does.
const talks = "log_type all\nlistener 1883\nallow_anonymous true\n"

// group returns a source that reads the topic name in a group of this name, with most
// messages in Work at a time, and its Client ID, once it has subscribed. It is the nth
// one of the group.
func (b *broker) group(t *testing.T, name string, most, n int) (r *ingresstest.Reader, id string) {
	t.Helper()
	with := b.source(t, "1883")
	with.Subscription.Topics, with.Subscription.Group = []string{name}, name
	r = reads(t, with, most)
	return r, b.client(t, "$share/"+name+"/"+name, n)
}

// numbers returns the numbers from first to last in two digits.
func numbers(first, last int) (all []string) {
	for n := first; n <= last; n++ {
		all = append(all, fmt.Sprintf("%02d", n))
	}
	return all
}

// worksOff lets Work do n messages of a source that closes, which wants none of them
// back, and returns their values in order.
func worksOff(t *testing.T, r *ingresstest.Reader, n int) []string {
	t.Helper()
	var all []*ingresstest.Item
	for range n {
		i := r.Next(t)
		if i.Stopped() {
			t.Errorf("the source wants %q back, which Mosquitto gives to nobody else", i.Value)
		}
		i.End(true)
		all = append(all, i)
	}
	return ingresstest.Values(all)
}

// isOpen reports whether nobody has closed c.
func isOpen(c <-chan struct{}) bool {
	select {
	case <-c:
		return false
	default:
		return true
	}
}

// confirms reports an error unless the broker got so many PUBACKs of the client with id,
// which has left since.
func (b *broker) confirms(t *testing.T, id string, n int) {
	t.Helper()
	all := b.logs(t, "Received DISCONNECT from "+id, 1)
	if got := strings.Count(all, "Received PUBACK from "+id); got != n {
		t.Errorf("the broker got %d PUBACKs of the source, want %d", got, n)
	}
}

// TestASourceThatLeaves: Mosquitto loses what it has for a client that is gone. So a
// source that closes ends its subscription, works off all that waits there, and loses
// nothing.
func TestASourceThatLeaves(t *testing.T) {
	each(t, func(t *testing.T, image string) {
		b := start(t, image, talks, nil, "1883")
		publish := b.publisher(t)
		for _, tc := range []struct {
			name string
			most int
			qos  byte
		}{
			{"some-at-a-time", 4, 1},
			{"one-at-a-time", 1, 1},
			{"with-QoS-0", 1, 0},
			{"with-QoS-0-and-many-places", 20, 0},
		} {
			t.Run(tc.name, func(t *testing.T) {
				r, id := b.group(t, tc.name, tc.most, 1)
				all := numbers(1, 30)
				publish(tc.qos, tc.name, all...)
				first := r.Next(t)
				closed := r.Closing(t.Context())
				b.logs(t, "Received UNSUBSCRIBE from "+id, 1)
				publish(tc.qos, tc.name, "nobody subscribes to it any more")
				// The first message takes long, as one does that is tried again.
				time.Sleep(300 * time.Millisecond)
				if first.Stopped() || !isOpen(closed) {
					t.Error("the source does not wait for a message that takes long")
				}
				first.End(true)
				got := append(worksOff(t, r, len(all)-1), string(first.Value))
				if slices.Sort(got); !slices.Equal(got, all) {
					t.Errorf("Work got %q, want all messages", got)
				}
				wiretest.Soon(t, closed, "an end of Close")
				r.None(t, "after Close")
				b.confirms(t, id, len(all)*int(tc.qos))
				kept(t, r)
			})
		}
	})
}

// TestWhatASourceSaysLast: the last packets of a source that leaves are its PUBACK, the
// ping that shows that the broker has it and nothing more to send, and the farewell.
func TestWhatASourceSaysLast(t *testing.T) {
	each(t, func(t *testing.T, image string) {
		b := start(t, image, talks, nil, "1883")
		r, id := b.group(t, "orders", 1, 1)
		b.publisher(t)(1, "orders", "1")
		i := r.Next(t)
		closed := r.Closing(t.Context())
		b.logs(t, "Sending UNSUBACK to "+id, 1)
		i.End(true)
		wiretest.Soon(t, closed, "an end of Close")
		_, log, _ := strings.Cut(b.logs(t, "Received DISCONNECT from "+id, 1), "Sending UNSUBACK to "+id)
		var last []string
		for _, line := range strings.Split(log, "\n") {
			if _, packet, found := strings.Cut(line, "Received "); found && strings.Contains(line, id) {
				packet, _, _ = strings.Cut(packet, " ")
				last = append(last, packet)
			}
		}
		if want := []string{"PUBACK", "PINGREQ", "DISCONNECT"}; !slices.Equal(last, want) {
			t.Errorf("the last packets of the source are %q, want %q", last, want)
		}
	})
}

// TestANodeTakesOver: two Nodes of one group do each message once, whichever of them
// leaves while messages come.
func TestANodeTakesOver(t *testing.T) {
	each(t, func(t *testing.T, image string) {
		b := start(t, image, talks, nil, "1883")
		publish := b.publisher(t)
		one, id := b.group(t, "orders", 2, 1)
		two, _ := b.group(t, "orders", 40, 2)
		// Each gets the next one in its turn, also one that has no place for it.
		publish(1, "orders", numbers(1, 20)...)
		working := one.Some(t, 2)
		closed := one.Closing(t.Context())
		b.logs(t, "Received UNSUBSCRIBE from "+id, 1)
		publish(1, "orders", numbers(21, 30)...)
		for _, i := range working {
			i.End(true)
		}
		got := append(ingresstest.Values(working), worksOff(t, one, 8)...)
		wiretest.Soon(t, closed, "an end of Close")
		one.None(t, "after Close")
		got = append(got, inOrder(t, two, 20)...)
		if slices.Sort(got); !slices.Equal(got, numbers(1, 30)) {
			t.Errorf("the Nodes got %q, want each message once", got)
		}
		two.None(t, "that the other Node had")
		b.confirms(t, id, 10)
		kept(t, one)
		kept(t, two)
	})
}

// TestASourceThatCannotWorkOff: what a source gives back as it leaves is lost at
// Mosquitto, which the other Node shows. What Work has done until then is confirmed.
func TestASourceThatCannotWorkOff(t *testing.T) {
	each(t, func(t *testing.T, image string) {
		b := start(t, image, talks, nil, "1883")
		publish := b.publisher(t)
		for _, tc := range []struct {
			name string
			// before happens before Close, and after later.
			before, after func(poison *ingresstest.Item, cancel func())
		}{
			{"paused-before", func(poison *ingresstest.Item, _ func()) { poison.Pause(true) }, nil},
			{"pauses", nil, func(poison *ingresstest.Item, _ func()) { poison.Pause(true) }},
			{"gives-back", nil, func(poison *ingresstest.Item, _ func()) { poison.End(false) }},
			{"has-no-time", nil, func(_ *ingresstest.Item, cancel func()) { cancel() }},
		} {
			t.Run(tc.name, func(t *testing.T) {
				one, id := b.group(t, tc.name, 2, 1)
				publish(1, tc.name, "poison", "beside", "waits")
				working := one.Some(t, 2)
				beside, poison := working[0], working[1]
				if string(beside.Value) != "beside" {
					beside, poison = poison, beside
				}
				two, _ := b.group(t, tc.name, 10, 2)
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				if tc.before != nil {
					tc.before(poison, cancel)
				}
				closed := one.Closing(ctx)
				b.logs(t, "Received UNSUBSCRIBE from "+id, 1)
				if tc.after != nil {
					if poison.Stopped() || beside.Stopped() {
						t.Error("the source wants a message back that it has time for")
					}
					tc.after(poison, cancel)
				}
				wiretest.Soon(t, beside.Stop, "a Stop of the other message")
				beside.End(true)
				poison.End(false)
				wiretest.Soon(t, closed, "an end of Close")
				one.None(t, "after the source wanted its messages back")
				b.confirms(t, id, 1)
				publish(1, tc.name, "last")
				if got := inOrder(t, two, 1); !slices.Equal(got, []string{"last"}) {
					t.Errorf("the other Node got %q, want nothing of the one that left", got)
				}
				kept(t, one)
			})
		}
	})
}

// TestAMessageThatGoesBack: the connection ends with a message that Work gives back, and
// what is done of the others is confirmed before. The source goes on with the next one.
func TestAMessageThatGoesBack(t *testing.T) {
	each(t, func(t *testing.T, image string) {
		b := start(t, image, talks, nil, "1883")
		publish := b.publisher(t)
		r, id := b.group(t, "orders", 2, 1)
		publish(1, "orders", "back", "beside", "waits")
		working := r.Some(t, 2)
		back, beside := working[0], working[1]
		if string(back.Value) != "back" {
			back, beside = beside, back
		}
		back.End(false)
		wiretest.Soon(t, beside.Stop, "a Stop of the other message")
		b.logs(t, "Received UNSUBSCRIBE from "+id, 1)
		beside.End(true)
		b.confirms(t, id, 1)
		next := b.client(t, "$share/orders/orders", 2)
		r.Pass(t, "connected again", func() bool { return len(r.States()) >= 3 })
		if all := r.States(); len(all) != 3 || all[1].Err == nil || all[1].Err.Kind != resilience.KindReset || !all[2].Connected {
			t.Errorf("the source told %v, want that its connection ended, and then another one", all)
		}
		if next == id {
			t.Errorf("both connections have the Client ID %s", id)
		}
		publish(1, "orders", "next")
		if got := inOrder(t, r, 1); !slices.Equal(got, []string{"next"}) {
			t.Errorf("Work got %q on the next connection, where Mosquitto has nothing of before", got)
		}
	})
}

// TestABrokerThatLeavesALeavingSource: a source whose broker goes away as it closes has
// nothing to work off any more, and opens no other connection for that.
func TestABrokerThatLeavesALeavingSource(t *testing.T) {
	each(t, func(t *testing.T, image string) {
		b := start(t, image, talks, nil, "1883")
		r, id := b.group(t, "orders", 1, 1)
		b.publisher(t)(1, "orders", "1", "2")
		i := r.Next(t)
		closed := r.Closing(t.Context())
		b.logs(t, "Received UNSUBSCRIBE from "+id, 1)
		if i.Stopped() {
			t.Error("the source wants a message back while its broker is there")
		}
		if err := b.Stop(t.Context(), nil); err != nil {
			t.Fatal(err)
		}
		wiretest.Soon(t, i.Stop, "a Stop of the message")
		if !isOpen(closed) {
			t.Error("Close does not wait for Work")
		}
		i.End(true)
		wiretest.Soon(t, closed, "an end of Close")
		r.None(t, "of a broker that is gone")
		if all := r.States(); len(all) != 2 || all[1].Err == nil {
			t.Errorf("the source told %v, want that it lost its connection as it closed", all)
		}
	})
}
