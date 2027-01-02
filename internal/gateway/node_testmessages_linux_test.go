// Copyright 2027 Revington
// SPDX-License-Identifier: Apache-2.0

//go:build linux

package gateway

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ravindu-rev/ruralz/internal/adminapi"
	"github.com/ravindu-rev/ruralz/internal/gateway/admin"
	"github.com/ravindu-rev/ruralz/internal/gateway/drain"
	"github.com/ravindu-rev/ruralz/internal/gateway/ingress"
	"github.com/ravindu-rev/ruralz/internal/gateway/ingress/ingresstest"
	"github.com/ravindu-rev/ruralz/internal/gateway/messaging/messagingtest"
	"github.com/ravindu-rev/ruralz/internal/gateway/setting"
	"github.com/ravindu-rev/ruralz/internal/milestone"
)

// launchByHand starts a Node on f with RURALZ_TEST_MESSAGES=true, which serves what serving
// says and publishes to publishes. An event source that connects to its broker fails the test.
func (f fixture) launchByHand(t *testing.T, serving milestone.Serving, publishes *messagingtest.Broker) *testNode {
	t.Helper()
	return f.launchReader(t, ingresstest.NewBroker(t, ingresstest.Kafka, 1), publishes, func(p *process) {
		p.serving = &serving
		env := p.lookupEnv
		p.lookupEnv = func(name string) (string, bool) {
			if name == setting.EnvTestMessages {
				return "true", true
			}
			return env(name)
		}
		for protocol := range p.consumers {
			p.consumers[protocol] = func(ingress.Subscription) (ingress.Consumer, error) {
				t.Errorf("an event source of %s connects to its broker", protocol)
				return nil, errors.New("there is no broker")
			}
		}
	})
}

// startByHand is launchByHand for a Node that reads event sources, which it returns once that
// is ready.
func (f fixture) startByHand(t *testing.T, publishes *messagingtest.Broker) *testNode {
	t.Helper()
	n := f.launchByHand(t, milestone.Preview(), publishes)
	n.eventually("/readyz ready", f.ready(t))
	return n
}

// reply is the answer to a request to /test/messages.
type reply struct {
	status int

	mu    sync.Mutex
	lines []adminapi.TestOutcome
	rest  string // what is no line
	over  bool
}

// test sends m to /test/messages, as a case of ruralz test run does. The reply gets the lines
// as they come.
func (f fixture) test(t *testing.T, m adminapi.TestMessage) *reply {
	t.Helper()
	body, err := json.Marshal(m)
	if err != nil {
		t.Fatal(err)
	}
	req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, f.adminURL(admin.PathTestMessages), bytes.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Authorization", "Bearer "+testToken)
	c := client()
	c.Timeout = 2 * realBound
	resp, err := c.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	r := &reply{status: resp.StatusCode}
	t.Cleanup(func() { _ = resp.Body.Close() })
	go func() {
		defer func() {
			r.mu.Lock()
			defer r.mu.Unlock()
			r.over = true
		}()
		if resp.StatusCode != http.StatusOK {
			b, _ := io.ReadAll(resp.Body)
			r.mu.Lock()
			defer r.mu.Unlock()
			r.rest = string(b)
			return
		}
		for lines := json.NewDecoder(resp.Body); ; {
			var o adminapi.TestOutcome
			err := lines.Decode(&o)
			r.mu.Lock()
			switch {
			case err == nil:
				r.lines = append(r.lines, o)
			case !errors.Is(err, io.EOF):
				r.rest = err.Error()
			}
			r.mu.Unlock()
			if err != nil {
				return
			}
		}
	}()
	return r
}

// said returns the lines so far, and whether the reply is over.
func (r *reply) said() ([]adminapi.TestOutcome, bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	return slices.Clone(r.lines), r.over
}

// waits reports whether the reply has said that its message waits.
func (r *reply) waits() bool {
	lines, _ := r.said()
	return len(lines) > 0
}

// ends returns the last line, once the reply of n is over.
func (r *reply) ends(n *testNode) adminapi.TestOutcome {
	n.t.Helper()
	n.still("the end of the reply", func() bool { _, over := r.said(); return over })
	lines, _ := r.said()
	if len(lines) == 0 || lines[len(lines)-1].Result == "" || r.rest != "" {
		n.t.Fatalf("the Node answered %d %q with the lines %+v, want the last one with a result", r.status, r.rest, lines)
	}
	return lines[len(lines)-1]
}

// text returns what o says but for its dead letter.
func text(o adminapi.TestOutcome) string {
	o.DeadLetter = nil
	b, err := json.Marshal(o)
	if err != nil {
		return err.Error()
	}
	return string(b)
}

// byHand returns the message of messageOf as a test case has it.
func (k brokerKind) byHand(name, value string) adminapi.TestMessage {
	return adminapi.TestMessage{Source: name, Topic: k.messageOf(name, value).Topic, Value: []byte(value)}
}

// TestRunTakesTestMessages checks a Node with RURALZ_TEST_MESSAGES=true end to end for each
// kind of broker (docs/architecture/03-data-plane.md "Messages of a test run"). It connects to
// none of them, neither to read nor for a dead letter, and is not degraded for that. A message at
// /test/messages runs as one of its source, and the answer says what becomes of it. Two
// attempts are 10 ms apart. The log says at start that the setting is on.
func TestRunTakesTestMessages(t *testing.T) {
	for _, k := range []brokerKind{kafkaKind(), natsKind(), mqttKind()} {
		t.Run(string(k.protocol), func(t *testing.T) {
			fails := 4
			up := newTaker(t, func(_ context.Context, body string) int {
				switch {
				case body == "poison":
					return http.StatusUnprocessableEntity
				case body == "late" && fails > 0:
					fails--
					return http.StatusServiceUnavailable
				}
				return http.StatusOK
			})
			f, publishes := newFixture(t, up.addr), messagingtest.NewBroker()
			f.read(t, reading{
				brokerKind: k,
				sources: k.source("orders", ", attempts: 5") + k.source("letters", ", onPoison: {action: dead-letter, upstream: events}") +
					k.source("skips", ", onPoison: {action: skip}") + k.source("stops", ", onPoison: {action: pause}"),
				names: "orders, letters, skips, stops", events: "  messaging:\n    topic: rejected\n",
			})
			n := f.startByHand(t, publishes)
			n.eventually("the sources to take messages", func() bool { return len(records(n.logs.String(), "event source takes messages")) == 4 })

			for _, tt := range []struct {
				name, source, value string
				waits               int
				want                string
			}{
				{"a message that succeeds", "orders", "first", 0, `{"attempts":1,"status":200,"result":"done"}`},
				{"one that succeeds at the last attempt", "orders", "late", 4, `{"attempts":5,"status":200,"result":"done"}`},
				{"a dead letter", "letters", "poison", 0, `{"attempts":1,"status":422,"result":"dead-letter"}`},
				{"one that is skipped", "skips", "poison", 0, `{"attempts":1,"status":422,"result":"skip"}`},
				{"one that its source pauses at", "stops", "poison", 0, `{"attempts":1,"status":422,"result":"pause"}`},
				{"the next one of that source", "stops", "second", 0, `{"attempts":1,"status":200,"result":"done"}`},
			} {
				before, from := len(up.requests()), n.clk.Now()
				r := f.test(t, k.byHand(tt.source, tt.value))
				n.poll(tt.name, time.Millisecond, func() bool { _, over := r.said(); return over })
				if got := text(r.ends(n)); got != tt.want {
					t.Errorf("%s: the Node says %s, want %s", tt.name, got, tt.want)
				}
				lines, _ := r.said()
				for i, line := range lines[:len(lines)-1] {
					if line.Attempts != i+1 || line.Status != http.StatusServiceUnavailable || line.Held {
						t.Errorf("%s: after attempt %d the Node says %s", tt.name, i+1, text(line))
					}
				}
				if len(lines)-1 != tt.waits {
					t.Errorf("%s: the message waited %d times, want %d", tt.name, len(lines)-1, tt.waits)
				}
				// The clock goes on by 1 ms until the test has seen the end.
				if took, least := n.clk.Now().Sub(from), time.Duration(tt.waits)*betweenTests; took < least || took > least+500*time.Millisecond {
					t.Errorf("%s: it took %v, want %v between two attempts", tt.name, took, betweenTests)
				}
				if got := up.requests()[before:]; len(got) != tt.waits+1 || slices.ContainsFunc(got, func(req string) bool { return req != k.requestOf(tt.source, tt.value) }) {
					t.Errorf("%s: the Upstream got %q", tt.name, got)
				}
				switch letter := lines[len(lines)-1].DeadLetter; {
				case tt.source != "letters" && letter != nil:
					t.Errorf("%s: it has the dead letter %+v", tt.name, *letter)
				case tt.source != "letters":
				case letter == nil || letter.Upstream != "events" || letter.Topic != "rejected" || string(letter.Value) != tt.value:
					t.Errorf("%s: the dead letter is %+v, want one of events to rejected with the value", tt.name, letter)
				default:
					tells := map[string]string{}
					for _, h := range letter.Headers {
						tells[h.Name] = string(h.Value)
					}
					if tells["ruralz-dead-letter-source"] != "letters" || tells["ruralz-dead-letter-status"] != "422" || tells["ruralz-dead-letter-attempts"] != "1" {
						t.Errorf("%s: the dead letter has the headers %v", tt.name, tells)
					}
				}
			}

			counts := func(source, result, n string) string {
				return `ruralz_ingress_messages_total{listener="` + source + `",protocol="` + string(k.protocol) + `",result="` + result + `"} ` + n
			}
			f.shows(t, n, append(down(false, false), counts("orders", "done", "2"), counts("letters", "dead_letter", "1"), counts("skips", "skip", "1"), counts("stops", "done", "1"))...)
			if c, m := len(publishes.Clients()), len(publishes.Received()); c != 0 || m != 0 {
				t.Errorf("the Node has %d clients at the broker of its dead letters and sent %d messages there, want none", c, m)
			}
			says := records(n.logs.String(), "process setting for tests is on: the event sources connect to no broker and take their messages from the admin port")
			if len(says) != 1 || says[0]["level"] != "WARN" || says[0]["setting"] != setting.EnvTestMessages {
				t.Errorf("the log has %v, want one warning with the setting", says)
			}
			n.over(ingresstest.NewBroker(t, k.kind, 1))
		})
	}
}

// TestRunReloadsWithTestMessages checks what a Hot Reload means for the messages at
// /test/messages. One whose source the new Revision has with other limits goes on there, and
// one whose source it has not ends at once.
func TestRunReloadsWithTestMessages(t *testing.T) {
	k := natsKind()
	var mu sync.Mutex
	status := http.StatusServiceUnavailable
	up := newTaker(t, func(context.Context, string) int {
		mu.Lock()
		defer mu.Unlock()
		return status
	})
	f := newFixture(t, up.addr)
	f.read(t, reading{brokerKind: k, sources: k.source("orders", ", attempts: 1000000") + k.source("stock", ", attempts: 1000000"), names: "orders, stock"})
	n := f.startByHand(t, messagingtest.NewBroker())
	stays, goes := f.test(t, k.byHand("orders", "stays")), f.test(t, k.byHand("stock", "goes"))
	n.still("an attempt at each message", func() bool { return stays.waits() && goes.waits() })

	f.read(t, reading{brokerKind: k, sources: k.source("orders", ", attempts: 1000000, maxInFlight: 7"), names: "orders"})
	n.eventually("the source with its new limits", func() bool {
		return len(records(n.logs.String(), "event source takes messages with its new settings")) == 1
	})
	n.eventually("the end of the message without a source", func() bool { _, over := goes.said(); return over })
	if got := goes.ends(n); got.Result != adminapi.TestBack || got.Status != http.StatusServiceUnavailable {
		t.Errorf("the message whose source is gone ends with %s", text(got))
	}
	mu.Lock()
	status = http.StatusOK
	mu.Unlock()
	n.eventually("the end of the other message", func() bool { _, over := stays.said(); return over })
	if got := stays.ends(n); got.Result != adminapi.TestDone || got.Status != http.StatusOK {
		t.Errorf("the message whose source stays ends with %s", text(got))
	}
	if got := f.test(t, k.byHand("stock", "late")); got.status != http.StatusBadRequest {
		t.Errorf("the Node answers a message for a source that is gone with %d, want 400", got.status)
	}
	n.over(ingresstest.NewBroker(t, k.kind, 1))
}

// TestRunDrainsWithTestMessages checks that no message at /test/messages is without an answer
// after a Drain. One that waits for its next attempt ends as the Drain begins. One at its
// Upstream goes on, and is cut off 2 s before the deadline. No other one comes.
func TestRunDrainsWithTestMessages(t *testing.T) {
	for name, ends := range map[string]bool{"a message that ends": true, "a message that does not end": false} {
		t.Run(name, func(t *testing.T) {
			k, answer := mqttKind(), make(chan struct{})
			up := newTaker(t, func(ctx context.Context, body string) int {
				if body == "waits" {
					return http.StatusServiceUnavailable
				}
				select {
				case <-answer:
				case <-ctx.Done():
				}
				return http.StatusOK
			})
			f := newFixture(t, up.addr)
			f.read(t, reading{brokerKind: k, sources: k.source("orders", "") + k.source("stock", ""), names: "orders, stock"})
			n := f.startByHand(t, messagingtest.NewBroker())
			works, waits := f.test(t, k.byHand("orders", "works")), f.test(t, k.byHand("stock", "waits"))
			n.still("the one message at its Upstream and the other one back from there", func() bool { return len(up.requests()) == 2 && waits.waits() })

			n.cancel()
			if got := text(waits.ends(n)); got != `{"attempts":1,"status":503,"result":"back"}` {
				t.Errorf("the message that waits ends with %s", got)
			}
			if late := f.test(t, k.byHand("stock", "late")); late.status != http.StatusServiceUnavailable {
				t.Errorf("the Node answers a message during its Drain with %d, want 503", late.status)
			} else {
				n.still("the problem document", func() bool { _, over := late.said(); return over })
				if !strings.Contains(late.rest, "RZ-RT-016") {
					t.Errorf("the Node refuses a message during its Drain with %s, want RZ-RT-016", late.rest)
				}
			}
			want := `{"attempts":1,"status":200,"result":"done"}`
			if ends {
				close(answer)
			} else {
				n.clk.Advance(drain.AcceptWindow + drain.Deadline - ingress.LeaveTime)
				want = `{"attempts":0,"result":"back"}`
			}
			if got := text(works.ends(n)); got != want {
				t.Errorf("the message at its Upstream ends with %s, want %s", got, want)
			}
			n.over(ingresstest.NewBroker(t, k.kind, 1))
		})
	}
}

// TestRunWithTestMessagesItDoesNotServe checks RURALZ_TEST_MESSAGES=true on a Node of a build
// that serves no event source, as ruralz test run launches it. It starts, and the log says at
// start that it makes nothing of the setting. It refuses a Bundle with an event source for that
// one, with RZ-CFG-040, and /test/messages is a path that it does not know.
func TestRunWithTestMessagesItDoesNotServe(t *testing.T) {
	k := kafkaKind()
	up := newTaker(t, nil)
	f := newFixture(t, up.addr)
	f.read(t, reading{brokerKind: k, sources: k.source("orders", ""), names: "orders"})
	n := f.launchByHand(t, milestone.Serving{Release: 3}, messagingtest.NewBroker())
	n.eventually("the Revision to be refused", func() bool { return len(records(n.logs.String(), "revision rejected")) > 0 })
	if r := records(n.logs.String(), "revision rejected")[0]; r["code"] != "RZ-CFG-040" || !strings.Contains(n.logs.String(), "eventSources") {
		t.Errorf("the Node refuses the Bundle with %v, want RZ-CFG-040 for eventSources", r)
	}
	if f.ready(t)() {
		t.Error("the Node is ready")
	}
	r := f.test(t, k.byHand("orders", "first"))
	n.still("the problem document", func() bool { _, over := r.said(); return over })
	if r.status != http.StatusNotFound || !strings.Contains(r.rest, "RZ-RT-020") {
		t.Errorf("the Node answers %d %s, want 404 with RZ-RT-020", r.status, r.rest)
	}
	says := records(n.logs.String(), "process setting unused in this build, which reads no event source")
	if len(says) != 1 || says[0]["level"] != "WARN" || says[0]["setting"] != setting.EnvTestMessages || says[0]["reason"] != testMessages().Tag() {
		t.Errorf("the log has %v, want one warning with the setting and its tag", says)
	}
	if on := records(n.logs.String(), "process setting for tests is on: the event sources connect to no broker and take their messages from the admin port"); len(on) != 0 {
		t.Errorf("the log has %v of a Node without event sources", on)
	}
	if got := up.requests(); len(got) != 0 {
		t.Errorf("the Upstream got %q", got)
	}
	n.over(ingresstest.NewBroker(t, k.kind, 1))
}

// TestRunWithoutTestMessages checks a Node without the setting. It reads its broker, and the
// path /test/messages is one that it does not know.
func TestRunWithoutTestMessages(t *testing.T) {
	k := kafkaKind()
	b, up := ingresstest.NewBroker(t, k.kind, 1), newTaker(t, nil)
	f := newFixture(t, up.addr)
	f.read(t, reading{brokerKind: k, sources: k.source("orders", ""), names: "orders"})
	n := f.startReader(t, b, messagingtest.NewBroker())
	r := f.test(t, k.byHand("orders", "first"))
	n.still("the problem document", func() bool { _, over := r.said(); return over })
	if r.status != http.StatusNotFound || !strings.Contains(r.rest, "RZ-RT-020") {
		t.Errorf("the Node answers %d %s, want 404 with RZ-RT-020", r.status, r.rest)
	}
	if got := up.requests(); len(got) != 0 {
		t.Errorf("the Upstream got %q", got)
	}
	if got := len(b.Consumers()); got != 1 {
		t.Errorf("the source has %d consumers at its broker, want 1", got)
	}
	n.over(b)
}
