// Copyright 2027 Revington
// SPDX-License-Identifier: Apache-2.0

package upstream

import (
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/ravindu-rev/ruralz/internal/gateway/messaging"
	"github.com/ravindu-rev/ruralz/internal/gateway/upstream/resilience"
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

// TestBrokerLogOfWords checks what the log keeps of the words of a broker: one line of at
// most 256 bytes, without characters that are not for reading and without half a character at
// its end.
func TestBrokerLogOfWords(t *testing.T) {
	for _, tc := range []struct{ name, text, want string }{
		{"plain", "no such topic", "no such topic"},
		{"lines and controls", "one\r\n\x1b[31mtwo\x00\tthree  four\n", "one [31mtwo three four"},
		{"direction and zero width", "a\u202eb\u200bc", "a b c"},
		{"nothing to read", "\n\r\n", ""},
		{"long", strings.Repeat("ab", 200), strings.Repeat("ab", 128)},
		{"long, with a character over the bound", strings.Repeat("a", 255) + "éb", strings.Repeat("a", 255)},
		{"long, with a space at the bound", strings.Repeat("a", 255) + " b", strings.Repeat("a", 255)},
		{"not UTF-8", "a\xffb", "a\ufffdb"},
	} {
		if got := said(tc.text); got != tc.want {
			t.Errorf("%s: said(%q) = %q, want %q", tc.name, tc.text, got, tc.want)
		}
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
