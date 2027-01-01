// Copyright 2027 Revington
// SPDX-License-Identifier: Apache-2.0

package upstream

import (
	"errors"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/ravindu-rev/ruralz/internal/gateway/messaging"
	"github.com/ravindu-rev/ruralz/internal/gateway/upstream/resilience"
	"github.com/ravindu-rev/ruralz/internal/goroutine/goroutinetest"
	"github.com/ravindu-rev/ruralz/pkg/config/v1alpha1"
)

// logged compares the log of f since the last time with want.
func (f *brokers) logged(when string, want ...string) {
	f.t.Helper()
	if got := f.log.take(); !slices.Equal(got, want) {
		f.t.Errorf("%s: the log says\n%s\nwant\n%s", when, strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
}

// TestBrokerLogOfTheState checks the lines about a connection: one for each change of its
// state, with the error kind, the reason and the words of the broker, other ones for the
// client beside the first with new secrets, and none for a client that has ended.
func TestBrokerLogOfTheState(t *testing.T) {
	f := newBrokers(t)
	secrets := newTurning(map[string]string{"password": "one"})
	f.b.Stop(nil)
	f.compile(secrets, Config{Upstream: brokerUpstream(nats, password)})
	f.logged("away from the start", `level=WARN msg="message broker not connected" upstream=events error_type=connect error="connection refused"`)
	f.b.Start()
	f.logged("there", `level=INFO msg="message broker connected" upstream=events`)
	f.b.Start()
	f.logged("no change")
	f.refuses("two")
	_ = secrets.turn("password", "two")
	f.logged("with a value that the broker refuses", `level=WARN msg="message broker not connected with new secrets: the connection with the old ones stays" upstream=events error_type=refused reason="the broker refused the sign-in of the Node" error="wrong password"`)
	old, next := f.b.Clients()[0], f.b.Clients()[1]
	say(next, resilience.KindNone)
	f.logged("with a value that it takes then", `level=INFO msg="message broker connected with new secrets" upstream=events`)
	say(old, resilience.KindReset)
	f.logged("the end of the old client")
	say(next, resilience.KindReset)
	f.logged("the new one without a connection", `level=WARN msg="message broker not connected" upstream=events error_type=reset error=gone`)
}

// TestBrokerLogOfAPanic checks the lines about the panics that a client of a broker recovers
// from, at error, with the type and the stack: the first one at once, and those that follow
// within a minute in one line at its end, with how many they are. The value, which may be a
// part of a message, is in no line. Each panic counts, also one after which the state is the
// same as before, one of the client beside it with new secrets, and one of a client that is
// closing, whose state nobody asks for. What is counted only is said when the Upstream ends.
func TestBrokerLogOfAPanic(t *testing.T) {
	log, records := goroutinetest.NewLog()
	f := newBrokers(t, func(o *Options) { o.Log = log })
	secrets := newTurning(map[string]string{"password": "one"})
	s := f.compile(secrets, Config{Upstream: brokerUpstream(nats, password)})
	told := func(when string, counts ...int) {
		t.Helper()
		got := records.Records(msgBrokerPanic)
		if len(got) != len(counts) {
			t.Fatalf("%s: %d lines are about a panic, want %d:\n%s", when, len(got), len(counts), records)
		}
		for i, n := range counts {
			for _, want := range []string{"level=ERROR", "upstream=events", "panic_type=string", goroutinetest.Place, "count=" + strconv.Itoa(n)} {
				if !strings.Contains(got[i], want) {
					t.Errorf("%s: the line is\n%s\nwithout %q", when, got[i], want)
				}
			}
		}
		if got := records.Records(msgBrokerNotConnected); len(got) != 1 {
			t.Errorf("%s: %d lines are about a lost connection, want 1", when, len(got))
		}
	}
	connected := func(when string, want bool) {
		t.Helper()
		if got := f.brokerStatus().Connected; got != want {
			t.Errorf("%s: the Upstream has a connection: %t, want %t", when, got, want)
		}
	}
	first := f.client()
	first.Panic()
	told("the first panic", 1)
	want := `upstream=events error_type=reset error="the client panicked with a value of type string"`
	if got := records.Records(msgBrokerNotConnected)[0]; !strings.Contains(got, want) {
		t.Errorf("the log of the state is %q, want %s", got, want)
	}
	first.Panic()
	connected("a panic of a client without a connection", false)
	say(first, resilience.KindNone)
	connected("the client is connected again", true)

	f.refuses("two")
	_ = secrets.turn("password", "two")
	next := f.b.Clients()[1]
	next.Panic()
	connected("a panic of the client beside it", true)
	say(next, resilience.KindNone)
	first.Panic()
	connected("a panic of the client that is closing", true)
	told("three more within the minute", 1)
	f.clk.Advance(time.Minute)
	told("after the minute", 1, 3)
	first.Panic()
	_ = s.Close()
	waitFor(t, "the end of the Upstream", func() bool { return len(f.m.Status()) == 0 })
	told("the end of the Upstream", 1, 3, 1)
	if strings.Contains(records.String(), goroutinetest.Value) {
		t.Errorf("the log has the value of a panic:\n%s", records)
	}
	if n := f.clk.Pending(); n != 0 {
		t.Errorf("%d timers are left", n)
	}
}

// TestBrokerLogOfRefusals checks the lines about refused messages: the first one of a reason
// at once, and those that follow within a minute in one line at its end, with how many they
// are; each reason by itself. What is counted only is said when the Upstream ends.
func TestBrokerLogOfRefusals(t *testing.T) {
	f := newBrokers(t)
	s := f.compile(nil, Config{Upstream: brokerUpstream(nats, attemptsOf(0))})
	u := f.upstream(s, events)
	f.log.take()
	refuse := func(r messaging.Reason, words string, n int) {
		f.b.Answer(func(*messaging.Message) error { return messaging.Refused(r, errors.New(words)) })
		for range n {
			o, q := f.order("x", nil)
			_, _ = u.Leg(t.Context(), o, Target{})
			q.Reset()
		}
	}
	line := func(reason, words, count string) string {
		return `level=WARN msg="message broker refused messages" upstream=events error_type=refused reason="` + reason + `" error=` + words + ` count=` + count
	}
	const unknown, large = "the broker has no such topic", "the message is larger than the broker takes"
	refuse(messaging.ReasonUnknownTopic, "first", 1)
	f.logged("the first refusal", line(unknown, "first", "1"))
	refuse(messaging.ReasonUnknownTopic, "later", 3)
	refuse(messaging.ReasonTooLarge, "big", 1)
	f.logged("more of them, and one of another reason", line(large, "big", "1"))
	f.clk.Advance(time.Minute)
	f.logged("after a minute", line(unknown, "later", "3"))
	f.clk.Advance(time.Minute)
	f.logged("after a minute without a refusal")
	refuse(messaging.ReasonUnknownTopic, "again", 3)
	f.logged("the next one", line(unknown, "again", "1"))
	_ = s.Close()
	f.logged("the end of the Upstream", line(unknown, "again", "2"))
	if n := f.clk.Pending(); n != 0 {
		t.Errorf("%d timers are left", n)
	}
}

// TestBrokerWithoutALog checks a Node without a process log, whose Upstreams refuse messages
// all the same.
func TestBrokerWithoutALog(t *testing.T) {
	f := newBrokers(t, func(o *Options) { o.Log = nil })
	u := f.serve(mqtt, nil, nil, func(s *v1alpha1.UpstreamSpec) { s.Retries = nil })
	f.b.Answer(func(*messaging.Message) error { return messaging.Refused(messaging.ReasonInvalid, nil) })
	o, _ := f.order("x", nil)
	if _, err := u.Leg(t.Context(), o, Target{}); codeOf(err) != "RZ-UP-013" {
		t.Errorf("Leg = %v, want RZ-UP-013", err)
	}
}
