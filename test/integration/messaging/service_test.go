// Copyright 2027 Revington
// SPDX-License-Identifier: Apache-2.0

//go:build integration

package messaging

import (
	"cmp"
	"context"
	"fmt"
	"io"
	"maps"
	"net"
	"net/http"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// probe is in the value of each message that only shows that messages come.
const probe = "probe "

// service is the HTTP service that the messages go to. It takes the probes and, while it
// is willing, everything else; the test answers the other requests itself.
type service struct {
	address string
	server  *http.Server
	calls   chan *call
	willing atomic.Bool

	mu sync.Mutex
	// took counts the values that it has answered without the test, and order has each of
	// them as it came.
	took  map[string]int
	order []string
}

// call is a request that waits for its answer.
type call struct {
	*http.Request
	body   string
	answer chan func(http.ResponseWriter)
}

// startService runs a service until t ends. The address is none that another part of the
// suite listens on, so the service can go and come back.
func startService(t *testing.T, k kind) *service {
	t.Helper()
	s := &service{address: k.service, calls: make(chan *call), took: map[string]int{}}
	s.start(t)
	t.Cleanup(func() { _ = s.server.Close() })
	return s
}

func (s *service) start(t *testing.T) {
	t.Helper()
	ln, err := new(net.ListenConfig).Listen(t.Context(), "tcp", s.address)
	if err != nil {
		t.Fatal(err)
	}
	s.address = ln.Addr().String()
	s.server = &http.Server{Handler: s, ReadHeaderTimeout: patience}
	go func(server *http.Server) { _ = server.Serve(ln) }(s.server)
}

// stop ends the service once all that it has answered is out: an answer that broke off
// would have its message come again.
func (s *service) stop(t *testing.T) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), patience)
	defer cancel()
	if err := s.server.Shutdown(ctx); err != nil {
		t.Fatalf("the service does not end: %v", err)
	}
}

func (s *service) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	value, err := io.ReadAll(r.Body)
	if err != nil {
		return
	}
	body := string(value)
	if s.willing.Load() || strings.Contains(body, probe) {
		s.mu.Lock()
		defer s.mu.Unlock()
		s.took[body]++
		s.order = append(s.order, body)
		return
	}
	c := &call{Request: r, body: body, answer: make(chan func(http.ResponseWriter))}
	for calls, answer := s.calls, (chan func(http.ResponseWriter))(nil); ; {
		select {
		case calls <- c:
			calls, answer = nil, c.answer
		case write := <-answer:
			write(w)
			return
		case <-r.Context().Done():
			return
		}
	}
}

// taken returns how often each value came that the service answered by itself, without the
// probes.
func (s *service) taken() map[string]int {
	s.mu.Lock()
	defer s.mu.Unlock()
	all := maps.Clone(s.took)
	maps.DeleteFunc(all, func(value string, _ int) bool { return strings.Contains(value, probe) })
	return all
}

// inOrder returns the values that the service answered by itself as they came, without the
// probes.
func (s *service) inOrder() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return slices.DeleteFunc(slices.Clone(s.order), func(value string) bool { return strings.Contains(value, probe) })
}

// probed returns how many probes came, and whether value is among them.
func (s *service) probed(value string) (all int, came bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for v, n := range s.took {
		if strings.Contains(v, probe) {
			all += n
		}
	}
	return all, s.took[value] > 0
}

// answers ends c with status and the fields of header, by turns their names and values.
// Every answer has a body, which nobody reads but a Policy.
func (c *call) answers(t *testing.T, status int, header ...string) {
	t.Helper()
	select {
	case c.answer <- func(w http.ResponseWriter) {
		w.Header().Set("Content-Type", "application/json")
		for i := 0; i < len(header); i += 2 {
			w.Header().Set(header[i], header[i+1])
		}
		w.WriteHeader(status)
		_, _ = io.WriteString(w, `{"from": "the service"}`)
	}:
	case <-c.Context().Done():
		t.Errorf("the Node has given up the request for %q", c.body)
	case <-time.After(patience):
		t.Fatalf("no end of the request for %q within %v", c.body, patience)
	}
}

// intake is Nodes that take the messages of a broker to a service, by the event source
// orders and the Route orders.
type intake struct {
	*rig
	s *service
}

// source is what an intake has in another way than most.
type source struct {
	// name is that of the stream and the first level of every topic, and group has the
	// same for "".
	name, group string
	// topics are the levels behind it that the source reads, created for none, and start
	// is where its group begins at a broker that keeps messages, earliest for "".
	topics []string
	start  string
	// nodes and partitions are how many there are, one for 0.
	nodes, partitions int
	// attempts is that of the source, 5 for 0, and poison its onPoison, which pauses for
	// "". fetch is its maxFetchBytes, the default for "".
	attempts      int
	poison, fetch string
	// gateway, route and service are more lines for the specs of the Gateway, of the
	// Route orders and of its Upstream, and more has further resources.
	gateway, route, service []string
	more                    string
	env                     []string
}

// newIntake starts Nodes that read topics of their own.
func newIntake(t *testing.T, b *broker, o source) *intake {
	t.Helper()
	r := &intake{rig: meet(t, b), s: startService(t, b.kind)}
	r.opens(o)
	return r
}

// opens creates the topics and starts the Nodes.
func (r *intake) opens(o source) {
	r.t.Helper()
	r.b.create(r.t, o.name, max(o.partitions, 1), r.b.of(o.name, "created"), r.b.of(o.name, "canceled"))
	r.serve(max(o.nodes, 1), r.bundle(o), o.env...)
}

// of returns the topic with these levels, or what a Route has to match it.
func (k kind) of(levels ...string) string { return strings.Join(levels, k.separator) }

// yaml returns lines with indent before each.
func yaml(indent string, lines ...string) string {
	var b strings.Builder
	for _, l := range lines {
		_, _ = fmt.Fprintf(&b, "%s%s\n", indent, l)
	}
	return b.String()
}

// bundle returns the Bundle of the Nodes.
func (r *intake) bundle(o source) []byte {
	from := []string{
		"upstream: events",
		"group: " + cmp.Or(o.group, o.name),
		fmt.Sprintf("attempts: %d", cmp.Or(o.attempts, 5)),
		"onPoison: " + cmp.Or(o.poison, "{action: pause}"),
		"topics:",
	}
	for _, level := range slices.Concat(o.topics, []string{"created"})[:max(len(o.topics), 1)] {
		from = append(from, fmt.Sprintf("  - %q", r.b.of(o.name, level)))
	}
	if r.b.keeps {
		from = append(from, "start: "+cmp.Or(o.start, "earliest"))
	}
	if r.b.protocol == "nats" {
		from = append(from, "stream: "+o.name)
	}
	if o.fetch != "" {
		from = append(from, "maxFetchBytes: "+o.fetch)
	}
	return fmt.Appendf(nil, `apiVersion: ruralz/v1beta1
kind: Gateway
metadata:
  name: edge
spec:
  admin:
    port: 9901
%s  listeners:
    - name: web
      protocol: http
      port: 8080
  eventSources:
    - name: orders
%s%s---
apiVersion: ruralz/v1beta1
kind: Upstream
metadata:
  name: service
spec:
  protocol: http
  endpoints:
    - address: %q
  connectTimeout: %s
  timeout: %s
%s---
apiVersion: ruralz/v1beta1
kind: Route
metadata:
  name: orders
spec:
  match: {topic: %q}
  eventSources: [orders]
  upstreams:
    - name: service
  timeout: %s
%s%s`, yaml("  ", o.gateway...), yaml("      ", from...), r.upstream("events", nil, nil),
		r.s.address, connectTimeout, unhurried, yaml("  ", o.service...),
		r.b.of(o.name, "{event}"), routeTimeout, yaml("  ", o.route...), o.more)
}

// begins returns once messages for topic come to the service. What is published to a broker
// of MQTT before a Node has subscribed is lost, and the other brokers keep it. Each message
// is an order, as a Policy of the Route may want one.
func (r *intake) begins(topic string) {
	r.t.Helper()
	var sent []string
	send := func() string {
		sent = append(sent, fmt.Sprintf(`{"order": "%s%s at %v, %d"}`, probe, topic, r.top.Now(), len(sent)))
		r.b.publish(r.t, message{topic: topic, value: sent[len(sent)-1], headers: map[string]string{"content-type": "application/json"}})
		return sent[len(sent)-1]
	}
	came := func(value string) bool {
		_, ok := r.s.probed(value)
		return ok
	}
	if !r.b.keeps {
		r.pass("a Node to subscribe", func() bool {
			send()
			return slices.ContainsFunc(sent, came)
		})
	}
	last := send()
	r.pass("messages of "+topic, func() bool { return came(last) })
}

// next returns the next message that comes to the service while the clock of the Nodes
// goes on.
func (r *intake) next() *call {
	r.t.Helper()
	return comes(r.rig, "a message", r.s.calls)
}

// wants returns the next message, which has to have this value.
func (r *intake) wants(value string) *call {
	r.t.Helper()
	c := r.next()
	if c.body != value {
		r.t.Fatalf("there came %q with %v, want %q", c.body, c.Header, value)
	}
	return c
}

// quiet moves the clock of the Nodes on by d and reports a message that comes.
func (r *intake) quiet(d time.Duration) {
	r.t.Helper()
	for end := r.top.Now().Add(d); r.top.Now().Before(end); r.advance(stride) {
		select {
		case c := <-r.s.calls:
			r.t.Fatalf("there came %q with %v, want nothing for %v", c.body, c.Header, d)
		case <-time.After(pollEvery):
		}
	}
}

// counted waits until the first Node has counted n messages of the source with result, for
// done without the probes.
func (r *intake) counted(result string, n int) {
	r.t.Helper()
	if result == "done" {
		probes, _ := r.s.probed("")
		n += probes
	}
	r.holds("ruralz_ingress_messages_total", float64(n), "result", result)
}

// holds waits until a metric of the source on the first Node has the value want.
func (r *intake) holds(name string, want float64, labels ...string) {
	r.t.Helper()
	labels = append([]string{"listener", "orders", "protocol", r.b.protocol}, labels...)
	r.pass(fmt.Sprintf("%s%v to be %v", name, labels, want), func() bool { return r.metric(name, labels...) == want })
}

// down waits until the first Node says that the source takes no messages, or that it does.
func (r *intake) down(want bool) {
	r.t.Helper()
	n := 0.0
	if want {
		n = 1
	}
	r.pass(fmt.Sprintf("event_source_down to be %v", n), func() bool {
		return r.metric("ruralz_node_degraded_info", "reason", "event_source_down") == n
	})
}
