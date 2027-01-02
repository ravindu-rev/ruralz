// Copyright 2027 Revington
// SPDX-License-Identifier: Apache-2.0

//go:build integration

package messaging

import (
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"syscall"
	"testing"

	"github.com/ravindu-rev/ruralz/internal/adminapi"
	"github.com/ravindu-rev/ruralz/internal/testkit/faultproxy"
	"github.com/ravindu-rev/ruralz/internal/testkit/promtext"
)

// testLag: ruralz_ingress_lag_messages has the messages that no Node of the source is done
// with. The Nodes share those of Kafka by their partitions, and each of them has all those of
// JetStream. Nobody has a number of MQTT, nor of a broker that is away.
func testLag(t *testing.T, b *broker) {
	const partitions, waiting = 4, 10
	r := newIntake(t, b, source{name: "lagging", nodes: 2, partitions: partitions})
	topic := b.of("lagging", "created")
	r.begins(topic)
	nodes := len(r.nodes)
	// lags returns the numbers that the Nodes have.
	lags := func() (all []float64) {
		for n := range nodes {
			for _, s := range r.metrics(n).Samples("ruralz_ingress_lag_messages", promtext.L("listener", "orders", "protocol", b.protocol)) {
				all = append(all, s.Value)
			}
		}
		return all
	}
	waits := func(when string, want float64) {
		t.Helper()
		r.pass(fmt.Sprintf("%v messages to wait %s", want, when), func() bool {
			sum, each := 0.0, true
			all := lags()
			for _, n := range all {
				sum, each = sum+n, each && n == want
			}
			if b.protocol == "kafka" {
				each = sum == want
			}
			return len(all) == nodes && each
		})
	}
	if !b.keeps {
		if all := lags(); len(all) > 0 {
			t.Errorf("the Nodes have the lags %v of a broker that tells none", all)
		}
		return
	}
	waits("before the first one", 0)
	r.s.stop(t)
	for n := range waiting {
		b.publish(t, message{topic: topic, value: fmt.Sprintf("event %d", n), partition: n % partitions})
	}
	waits("while the service is away", waiting)
	b.mode(t, faultproxy.Reset{})
	r.pass("no number without the broker", func() bool { return len(lags()) == 0 })
	b.mode(t, faultproxy.Pass{})
	waits("once the broker is back", waiting)

	last := r.nodes[nodes-1]
	if err := last.Signal(t.Context(), syscall.SIGTERM); err != nil {
		t.Fatal(err)
	}
	r.ended(last.Process())
	nodes--
	waits("for the other Node", waiting)
	r.s.willing.Store(true)
	r.s.start(t)
	waits("once the service is back", 0)
	if taken := r.s.taken(); len(taken) != waiting {
		t.Errorf("the service has %v, want %d events", taken, waiting)
	}
}

// testView: /debug/event-sources tells why a source takes no messages, how far its group is,
// and at which message it stands still and for what. It has nothing of what is in that.
func testView(t *testing.T, b *broker) {
	const inside = "for the service alone"
	b.mode(t, faultproxy.Reset{})
	o := source{name: "seen", attempts: 2}
	r := newIntake(t, b, o)
	topic := b.of("seen", "created")
	// sees returns the source once it is as is says.
	sees := func(what string, is func(s *adminapi.EventSourceInfo) bool) (s adminapi.EventSourceInfo) {
		t.Helper()
		r.pass(what, func() bool {
			resp, err := r.nodes[0].Admin(t.Context(), "/debug/event-sources")
			if err != nil {
				t.Fatal(err)
			}
			var body adminapi.EventSources
			if err := json.Unmarshal(resp.Body, &body); err != nil || len(body.EventSources) != 1 {
				t.Fatalf("/debug/event-sources = %s (%v), want one source", resp.Body, err)
			}
			if strings.Contains(string(resp.Body), inside) {
				t.Errorf("/debug/event-sources = %s has what is in a message", resp.Body)
			}
			s = body.EventSources[0]
			return is(&s)
		})
		return s
	}
	s := sees("why the source takes nothing", func(s *adminapi.EventSourceInfo) bool { return s.ErrorKind != nil })
	if s.Name != "orders" || s.Upstream != "events" || s.Protocol != b.protocol || s.Group != "seen" || s.Reading || s.Since == nil || s.Ending || s.Lag != nil {
		t.Errorf("without its broker the source is %+v", s)
	}
	b.mode(t, faultproxy.Pass{})
	r.begins(topic)
	earlier, _ := r.s.probed("")
	s = sees("that the source takes messages", func(s *adminapi.EventSourceInfo) bool { return s.Reading && s.AtWork == 0 })
	if s.ErrorKind != nil || s.Reason != nil || s.Since == nil || (s.Lag != nil) != b.keeps || len(s.Partitions) != 1 || s.Partitions[0].Stopped != nil {
		t.Errorf("with its broker the source is %+v", s)
	}

	// stands checks that the source stands still for why at the message that came after n others.
	stands := func(what string, n int, why adminapi.StoppedInfo) {
		t.Helper()
		s := sees(what, func(s *adminapi.EventSourceInfo) bool {
			return len(s.Partitions) == 1 && s.Partitions[0].Stopped != nil && s.Partitions[0].Stopped.Cause == why.Cause
		})
		p := s.Partitions[0]
		if p.Topic == nil || *p.Topic != topic || p.Stopped.Since == nil {
			t.Errorf("%s: the source is %+v", what, s)
		}
		if b.protocol == "kafka" && (p.NextOffset == nil || *p.NextOffset != int64(n) || p.EndOffset == nil || *p.EndOffset != int64(n)+1) {
			t.Errorf("%s: the group is at %+v, want it before the last message of %d", what, p, n+1)
		}
		if at := b.position("seen", topic, n); at != "" {
			why.Position = &at
		}
		p.Stopped.Since = nil
		got, _ := json.Marshal(p.Stopped)
		want, _ := json.Marshal(why)
		if string(got) != string(want) {
			t.Errorf("%s: the source stands still for %s, want %s", what, got, want)
		}
	}
	b.publish(t, message{topic: topic, key: inside + ", the key", value: inside, headers: map[string]string{"tenant": inside}})
	for range o.attempts {
		r.wants(inside).answers(t, http.StatusServiceUnavailable)
	}
	status := http.StatusServiceUnavailable
	stands("a message that cannot succeed", earlier, adminapi.StoppedInfo{Cause: adminapi.StoppedPoison, Status: &status, Attempts: 2})

	o.poison = "{action: dead-letter, upstream: rejected}"
	o.more = r.upstream("rejected", []string{"timeout: " + unhurried.String()}, []string{"topic: " + b.refused})
	r.reload(r.bundle(o))
	r.wants(inside).answers(t, http.StatusUnprocessableEntity)
	status = http.StatusUnprocessableEntity
	refused, reason := "refused", map[string]string{
		"kafka": "the broker has no such topic", "nats": "no stream takes this subject", "mqtt": "the Node may not publish to this topic",
	}[b.protocol]
	stands("a dead letter that nobody takes", earlier, adminapi.StoppedInfo{
		Cause: adminapi.StoppedDeadLetter, ErrorKind: &refused, Reason: &reason, Status: &status, Attempts: 3,
	})

	o.poison, o.more = "{action: skip}", ""
	r.reload(r.bundle(o))
	r.wants(inside).answers(t, http.StatusUnprocessableEntity)
	goes := func(what string) {
		t.Helper()
		sees(what, func(s *adminapi.EventSourceInfo) bool {
			return s.Reading && s.AtWork == 0 && s.Paused == 0 && len(s.Partitions) == 1 && s.Partitions[0].Stopped == nil
		})
	}
	goes("the source to go on")
	if b.protocol != "kafka" {
		return
	}

	// A batch of records may have three quarters of maxFetchBytes.
	before := b.front.Stats().Accepted
	o.fetch = "1Mi"
	r.reload(r.bundle(o))
	r.pass("another connection", func() bool { return b.front.Stats().Accepted > before })
	goes("the source with less memory")
	large := strings.Repeat("x", 900<<10)
	b.publish(t, message{topic: topic, value: large})
	reason = "a batch of records does not fit maxFetchBytes"
	stands("a batch that does not fit", earlier+1, adminapi.StoppedInfo{Cause: adminapi.StoppedUnreadable, ErrorKind: &refused, Reason: &reason})
	o.fetch = ""
	r.reload(r.bundle(o))
	if c := r.next(); c.body != large {
		t.Errorf("there came %d bytes, want the batch that did not fit", len(c.body))
	} else {
		c.answers(t, http.StatusOK)
	}
	goes("the source to go on with more memory")
}
