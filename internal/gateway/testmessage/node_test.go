// Copyright 2027 Revington
// SPDX-License-Identifier: Apache-2.0

package testmessage

import (
	"context"
	"net/http"
	"reflect"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/ravindu-rev/ruralz/internal/adminapi"
	"github.com/ravindu-rev/ruralz/internal/clock/clocktest"
	"github.com/ravindu-rev/ruralz/internal/gateway/ingress"
	"github.com/ravindu-rev/ruralz/internal/gateway/messaging"
	"github.com/ravindu-rev/ruralz/internal/gateway/snapshot"
	"github.com/ravindu-rev/ruralz/internal/goroutine"
	"github.com/ravindu-rev/ruralz/pkg/config/v1alpha1"
)

const (
	kafka = v1alpha1.UpstreamProtocolKafka
	nats  = v1alpha1.UpstreamProtocolNATS
	mqtt  = v1alpha1.UpstreamProtocolMQTT
)

// epoch is the time at which the tests begin.
func epoch() time.Time { return time.Date(2027, 1, 1, 8, 30, 0, 123456789, time.UTC) }

// node is what a Desk has of a Node.
type node struct {
	desk   *Desk
	clk    *clocktest.Fake
	active atomic.Pointer[snapshot.Snapshot]
}

// newNode returns a Node whose active snapshot has sources.
func newNode(sources ...*snapshot.EventSource) *node {
	n := &node{clk: clocktest.New(epoch())}
	n.desk = New(Config{Active: n.active.Load, Clock: n.clk, RequestID: func(*http.Request) string { return "0af7651916cd43dd8448eb211c80319c" }})
	n.activate(sources...)
	return n
}

// activate has the Node go over to a snapshot with sources.
func (n *node) activate(sources ...*snapshot.EventSource) {
	snap := &snapshot.Snapshot{EventSources: map[string]*snapshot.EventSource{}}
	for _, src := range sources {
		snap.EventSources[src.Name] = src
	}
	n.active.Store(snap)
	n.desk.Revised()
}

// sourceOf returns the event source orders of protocol, which reads orders and returns.
func sourceOf(protocol v1alpha1.UpstreamProtocol) *snapshot.EventSource {
	src := &snapshot.EventSource{Name: "orders", Protocol: protocol, Topics: []string{"orders", "returns"}}
	switch protocol {
	case kafka:
		src.MaxFetchBytes = 16 << 20
	case nats:
		src.Stream = "SHOP"
	default:
	}
	return src
}

// reader is a consumer whose Work does what the test says.
type reader struct {
	ingress.Consumer
	mu   sync.Mutex
	jobs []*job
	// faults counts the panics that the consumer has told of.
	faults atomic.Int32
}

// job is a message that Work has until the test lets it go, or until it is cut off.
type job struct {
	*ingress.Delivery
	ctx context.Context
	out chan func() bool
}

// open opens a consumer of src that has most messages at a time. It closes with the test.
func (n *node) open(t *testing.T, src *snapshot.EventSource, most int) *reader {
	t.Helper()
	r := &reader{}
	c, err := n.desk.Open(src.Protocol)(ingress.Subscription{
		Connection: messaging.Connection{Clock: n.clk, OnRecover: func(goroutine.Fault) { r.faults.Add(1) }},
		Source:     src.Name, Topics: src.Topics, MaxInFlight: most,
		Work: func(ctx context.Context, d *ingress.Delivery) bool {
			j := &job{Delivery: d, ctx: ctx, out: make(chan func() bool)}
			r.mu.Lock()
			r.jobs = append(r.jobs, j)
			r.mu.Unlock()
			select {
			case out := <-j.out:
				return out()
			case <-ctx.Done():
				return false
			}
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	r.Consumer = c
	t.Cleanup(func() {
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		c.Close(ctx)
	})
	return r
}

// next returns the newest message of Work, and fails the test unless it is the nth that Work
// has had, from 1.
func (r *reader) next(t *testing.T, n int) *job {
	t.Helper()
	synctest.Wait()
	r.mu.Lock()
	defer r.mu.Unlock()
	if len(r.jobs) != n {
		t.Fatalf("Work has had %d messages, want %d", len(r.jobs), n)
	}
	return r.jobs[n-1]
}

// had returns the values of the messages that Work has had.
func (r *reader) had() []string {
	synctest.Wait()
	r.mu.Lock()
	defer r.mu.Unlock()
	out := make([]string, len(r.jobs))
	for i, j := range r.jobs {
		out[i] = string(j.Value)
	}
	return out
}

// let has Work return done.
func (j *job) let(done bool) { j.ends(func() bool { return done }) }

// ends has Work end as f does.
func (j *job) ends(f func() bool) {
	j.out <- f
	synctest.Wait()
}

func (j *job) stopped() bool {
	select {
	case <-j.Stop:
		return true
	default:
		return false
	}
}

// answer is what a Desk says of a message. With gone nobody waits for it any more.
type answer struct {
	gone context.CancelFunc
	mu   sync.Mutex
	said []adminapi.TestOutcome
}

// gets gives the Desk a message to topic for src.
func (n *node) gets(t *testing.T, src *snapshot.EventSource, topic, value string) *answer {
	t.Helper()
	return n.takes(t, src, &adminapi.TestMessage{Source: src.Name, Topic: topic, Value: []byte(value)})
}

// takes gives the Desk the message in for src.
func (n *node) takes(t *testing.T, src *snapshot.EventSource, in *adminapi.TestMessage) *answer {
	t.Helper()
	ctx, gone := context.WithCancel(t.Context())
	a, m := &answer{gone: gone}, newMessage(src, in)
	n.desk.put(m)
	go n.desk.follow(ctx, m, func(o *adminapi.TestOutcome) {
		a.mu.Lock()
		defer a.mu.Unlock()
		a.said = append(a.said, *o)
	})
	synctest.Wait()
	return a
}

// says fails the test unless the Desk has said want, and nothing else, since the last call.
func (a *answer) says(t *testing.T, want ...adminapi.TestOutcome) {
	t.Helper()
	synctest.Wait()
	a.mu.Lock()
	defer a.mu.Unlock()
	if len(a.said)+len(want) > 0 && !reflect.DeepEqual(a.said, want) {
		t.Errorf("the Desk says %+v, want %+v", a.said, want)
	}
	a.said = nil
}
