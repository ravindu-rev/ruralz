// Copyright 2027 Revington
// SPDX-License-Identifier: Apache-2.0

package testmessage

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"testing/iotest"
	"testing/synctest"

	"github.com/ravindu-rev/ruralz/internal/gateway/ingress"
	"github.com/ravindu-rev/ruralz/internal/gateway/snapshot"
	"github.com/ravindu-rev/ruralz/internal/problem"
)

// call is a request for /test/messages that is under way.
type call struct {
	*httptest.ResponseRecorder
	// gone is the client that goes away, and ended is closed once the Desk has answered.
	gone  context.CancelFunc
	ended chan struct{}
}

// post sends body to the Desk of n.
func (n *node) post(t *testing.T, body io.Reader) *call {
	t.Helper()
	ctx, gone := context.WithCancel(t.Context())
	c := &call{ResponseRecorder: httptest.NewRecorder(), gone: gone, ended: make(chan struct{})}
	r := httptest.NewRequestWithContext(ctx, http.MethodPost, "/test/messages", body)
	go func() {
		defer close(c.ended)
		n.desk.ServeHTTP(c, r)
	}()
	synctest.Wait()
	return c
}

func (c *call) over() bool {
	synctest.Wait()
	select {
	case <-c.ended:
		return true
	default:
		return false
	}
}

// refused fails the test unless the Desk has answered with the problem document of code.
func (c *call) refused(t *testing.T, code, detail string) {
	t.Helper()
	if !c.over() {
		t.Fatal("the Desk takes the message")
	}
	want := problem.New(code, "0af7651916cd43dd8448eb211c80319c")
	want.Detail = detail
	if code == "RZ-RT-016" {
		want.Status = http.StatusServiceUnavailable
	}
	if got := c.Body.String(); c.Code != want.Status || got != string(problem.Append(nil, want)) {
		t.Errorf("the Desk answers %d %s, want %d %s", c.Code, got, want.Status, problem.Append(nil, want))
	}
	if got := c.Header().Get("Content-Type"); got != problem.ContentType {
		t.Errorf("the answer is of the type %q", got)
	}
}

// TestServe checks the whole way of a message: the status at once, a line each time that the
// message has to wait, and the last one with its dead letter.
func TestServe(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		src := sourceOf(kafka)
		n := newNode(src)
		c := n.post(t, strings.NewReader(`{"source": "orders", "topic": "returns", "key": "Nw==", "value": "/w==", "headers": [{"name": "a", "value": "MQ=="}], "time": "2027-01-01T00:00:00Z"}`))
		for name, want := range map[string]string{"Content-Type": "application/x-ndjson", "Cache-Control": "no-store", "X-Content-Type-Options": "nosniff"} {
			if got := c.Header().Get(name); got != want {
				t.Errorf("%s: %q, want %q", name, got, want)
			}
		}
		if c.Code != http.StatusOK || !c.Flushed || c.Body.Len() != 0 || c.over() {
			t.Fatalf("the Desk answers %d %q (sent: %t) to a message that no consumer has taken yet", c.Code, c.Body, c.Flushed)
		}
		r := n.open(t, src, 0)
		j := r.next(t, 1)
		if j.Topic != "returns" || string(j.Key) != "7" || string(j.Value) != "\xff" || j.Headers[0].Value != "1" || j.Time.Hour() != 0 {
			t.Errorf("the source gets %+v", *j.Message)
		}
		for _, tt := range []struct {
			say  func()
			want string
		}{
			{func() { j.Tell(ingress.Progress{Attempts: 1, Last: ingress.Ending{Status: 503, Code: "RZ-UP-004"}}) }, `{"attempts":1,"status":503,"code":"RZ-UP-004"}`},
			{func() {
				j.Tell(ingress.Progress{Attempts: 2, Last: ingress.Ending{Status: 400}, Outcome: ingress.Skipped})
			}, ""},
			{func() { j.let(true) }, `{"attempts":2,"status":400,"result":"skip"}`},
		} {
			c.Body.Reset()
			c.Flushed = false
			tt.say()
			synctest.Wait()
			if got := strings.TrimSuffix(c.Body.String(), "\n"); got != tt.want || c.Flushed != (tt.want != "") {
				t.Errorf("the Desk says %q (sent: %t), want %q", got, c.Flushed, tt.want)
			}
		}
		if !c.over() {
			t.Error("the answer goes on after the end of the message")
		}
	})
}

// TestRefusals checks what the Desk takes no message for: one that no broker would give the
// source, and a body that is none.
func TestRefusals(t *testing.T) {
	const noJSON = "the request body is not one JSON object with the members of a message"
	k, j, m := sourceOf(kafka), sourceOf(nats), sourceOf(mqtt)
	k.Name, j.Name, m.Name = "k", "j", "m"
	k.MaxFetchBytes = 1 << 10
	message := func(source, more string) string {
		return `{"source": "` + source + `", "topic": "orders", "value": ""` + more + `}`
	}
	long := strings.Repeat("a", 1<<10)
	for _, tt := range []struct {
		name, body, code, detail string
	}{
		{"no body", "", "RZ-RT-028", noJSON},
		{"no object", `[]`, "RZ-RT-028", noJSON},
		{"null", `null`, "RZ-RT-028", noJSON},
		{"no base64", message("m", `, "headers": [{"name": "a", "value": "?"}]`), "RZ-RT-028", noJSON},
		{"an unknown member", message("m", `, "partition": 1`), "RZ-RT-028", noJSON},
		{"two objects", message("m", "") + message("m", ""), "RZ-RT-028", noJSON},
		{"an object that breaks off", message("m", "")[:20], "RZ-RT-028", noJSON},
		{"an unknown source", message("x", ""), "RZ-RT-009", "the active Revision has no event source of this name"},
		{"no topic", `{"source": "m", "value": ""}`, "RZ-RT-009", "topic: it is empty"},
		{"a topic filter", `{"source": "m", "topic": "orders/#", "value": ""}`, "RZ-RT-009", "topic: a message goes to one topic of MQTT, so + and # are not in it"},
		{"another topic", `{"source": "j", "topic": "other", "value": ""}`, "RZ-RT-009", "topic: the event source reads none of this name"},
		{"a key for JetStream", message("j", `, "key": ""`), "RZ-RT-009", "key: only a record of Kafka has one"},
		{"no value for JetStream", `{"source": "j", "topic": "orders"}`, "RZ-RT-009", "value: only a record of Kafka can be without one"},
		{"no value for MQTT", `{"source": "m", "topic": "orders", "value": null}`, "RZ-RT-009", "value: only a record of Kafka can be without one"},
		{"a content type for Kafka", message("k", `, "contentType": "text/csv"`), "RZ-RT-009", "contentType: only a message of MQTT has one"},
		{"a content type that is no text", message("m", `, "contentType": "a\u0000"`), "RZ-RT-009", "contentType: it holds CR, LF or U+0000"},
		{"a time for MQTT", message("m", `, "time": "2027-01-01T00:00:00Z"`), "RZ-RT-009", "time: a message of MQTT has none"},
		{"a header that JetStream has not", message("j", `, "headers": [{"name": "a b", "value": ""}]`), "RZ-RT-009", "headers: the name of a header of NATS holds visible ASCII characters without a colon"},
		{"a header that MQTT has not", message("m", `, "headers": [{"name": "a", "value": "/w=="}]`), "RZ-RT-009", "headers: a text of MQTT is UTF-8 without control characters and noncharacters"},
		{"a message that is larger than what its source reads", message("k", `, "headers": [{"name": "`+long+`", "value": ""}]`), "RZ-RT-003", "the event source reads no message that is so large"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				n := newNode(k, j, m)
				n.post(t, strings.NewReader(tt.body)).refused(t, tt.code, tt.detail)
				if n.desk.came != 0 || n.desk.requests != 0 {
					t.Errorf("the Desk has %d messages and %d requests", n.desk.came, n.desk.requests)
				}
			})
		})
	}
}

// TestLongestRequest checks the bound of a body: the base64 of the largest message that some
// source reads, and room for the names. A longer one is not read to its end.
func TestLongestRequest(t *testing.T) {
	small, large := sourceOf(kafka), sourceOf(kafka)
	small.Name, small.MaxFetchBytes, large.MaxFetchBytes = "small", 1<<10, 3<<20
	most := base64.StdEncoding.EncodedLen(3<<20) + beside
	for _, tt := range []struct {
		name string
		size int
		code string
	}{{"as long as it may be", most, "RZ-RT-028"}, {"a longer one", most + 1, "RZ-RT-003"}} {
		t.Run(tt.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				body := strings.NewReader(strings.Repeat(" ", tt.size) + "after it")
				detail := "the request body is not one JSON object with the members of a message"
				if tt.size > most {
					detail = "no event source of the active Revision reads a message that is so large"
				}
				newNode(small, large).post(t, io.LimitReader(body, int64(tt.size))).refused(t, tt.code, detail)
				if body.Len() != len("after it") {
					t.Errorf("%d bytes are left", body.Len())
				}
			})
		})
	}
}

// TestLargest checks the size of the largest message of each protocol, which a source reads as
// any other.
func TestLargest(t *testing.T) {
	src := sourceOf(kafka)
	src.MaxFetchBytes = 1 << 10
	for _, tt := range []struct {
		src  *snapshot.EventSource
		want int64
	}{{src, 1 << 10}, {sourceOf(nats), 64 << 20}, {sourceOf(mqtt), 64 << 20}} {
		if got := largest(tt.src); got != tt.want {
			t.Errorf("%s: largest = %d, want %d", tt.src.Protocol, got, tt.want)
		}
	}
	synctest.Test(t, func(t *testing.T) {
		n := newNode(src)
		r := n.open(t, src, 0)
		value, err := json.Marshal(make([]byte, 1<<10-len("orders")))
		if err != nil {
			t.Fatal(err)
		}
		n.post(t, strings.NewReader(`{"source": "orders", "topic": "orders", "value": `+string(value)+`}`))
		if got := len(r.next(t, 1).Value); got != 1<<10-len("orders") {
			t.Errorf("the source gets a value of %d bytes", got)
		}
	})
}

// TestBrokenBody checks that a body which does not arrive whole is no message.
func TestBrokenBody(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		body := io.MultiReader(strings.NewReader(`{"source": "orders", `), iotest.ErrReader(errors.New("late")))
		newNode(sourceOf(mqtt)).post(t, body).refused(t, "RZ-RT-028", "the request body is not one JSON object with the members of a message")
	})
}

// TestPlaces checks how many requests the Desk has at a time, and that each gives its place
// back.
func TestPlaces(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		src := sourceOf(mqtt)
		n := newNode(src)
		body := func() io.Reader { return strings.NewReader(`{"source": "orders", "topic": "orders", "value": ""}`) }
		var calls []*call
		for range atATime {
			c := n.post(t, body())
			calls = append(calls, c)
			if c.over() {
				t.Fatalf("the Desk answers %d %s", c.Code, c.Body)
			}
		}
		const full = "the Node has as many messages to test as it takes at a time"
		n.post(t, body()).refused(t, "RZ-RT-005", full)
		n.post(t, body()).refused(t, "RZ-RT-005", full)
		calls[1].gone()
		if !calls[1].over() {
			t.Fatal("the Desk goes on with a message that nobody waits for")
		}
		if n.post(t, body()).over() {
			t.Error("the place is not free again")
		}
	})
}

// TestClientGoesAway checks that Work is cut off at once when nobody waits for its message any
// more, and that no other consumer gets the message.
func TestClientGoesAway(t *testing.T) {
	for _, tt := range []struct {
		name string
		// leaves has the client go away.
		leaves func(c *call, w *brokenWriter)
	}{
		{"it closes its connection", func(c *call, _ *brokenWriter) { c.gone() }},
		{"it takes nothing of the answer", func(_ *call, w *brokenWriter) { w.broken.Store(true) }},
	} {
		t.Run(tt.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				src := sourceOf(nats)
				n := newNode(src)
				r := n.open(t, src, 1)
				ctx, gone := context.WithCancel(t.Context())
				w := &brokenWriter{ResponseRecorder: httptest.NewRecorder()}
				c := &call{ResponseRecorder: w.ResponseRecorder, gone: gone, ended: make(chan struct{})}
				body := strings.NewReader(`{"source": "orders", "topic": "orders", "value": ""}`)
				go func() {
					defer close(c.ended)
					n.desk.ServeHTTP(w, httptest.NewRequestWithContext(ctx, http.MethodPost, "/test/messages", body))
				}()
				j := r.next(t, 1)
				tt.leaves(c, w)
				j.Tell(ingress.Progress{Attempts: 1})
				if !c.over() || !j.stopped() || j.ctx.Err() == nil {
					t.Errorf("the request is over: %t, Stop is closed: %t, and the context has ended: %v", c.over(), j.stopped(), j.ctx.Err())
				}
				n.clk.Advance(rest)
				r.next(t, 1)
			})
		})
	}
}

// brokenWriter is the writer of an answer that fails once its client takes nothing.
type brokenWriter struct {
	*httptest.ResponseRecorder
	broken atomic.Bool
}

func (w *brokenWriter) Write(p []byte) (int, error) {
	if w.broken.Load() {
		return 0, errors.New("the client takes nothing")
	}
	return w.ResponseRecorder.Write(p)
}

// TestNodeThatTakesNone checks the answers of a Node without a Revision, and of one that drains,
// also when it begins to while the request comes.
func TestNodeThatTakesNone(t *testing.T) {
	const body = `{"source": "orders", "topic": "orders", "value": ""}`
	t.Run("without a Revision", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			n := newNode()
			n.active.Store(nil)
			n.post(t, strings.NewReader(body)).refused(t, "RZ-RT-024", "")
		})
	})
	t.Run("that drains", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			n := newNode(sourceOf(mqtt))
			n.desk.Drain()
			n.post(t, strings.NewReader(body)).refused(t, "RZ-RT-016", "")
		})
	})
	t.Run("that drains meanwhile", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			n := newNode(sourceOf(mqtt))
			pr, pw := io.Pipe()
			c := n.post(t, pr)
			n.desk.Drain()
			go func() { _, _ = io.Copy(pw, bytes.NewReader([]byte(body))); _ = pw.Close() }()
			if got, want := c.over(), "{\"attempts\":0,\"result\":\"back\"}\n"; !got || c.Body.String() != want {
				t.Errorf("the Desk answers %q (over: %t), want %q", c.Body, got, want)
			}
		})
	})
}
