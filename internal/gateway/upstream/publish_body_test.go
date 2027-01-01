// Copyright 2027 Revington
// SPDX-License-Identifier: Apache-2.0

package upstream

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"unsafe"

	"github.com/ravindu-rev/ruralz/internal/cel/celtest"
	"github.com/ravindu-rev/ruralz/internal/expr"
	"github.com/ravindu-rev/ruralz/internal/filter"
	"github.com/ravindu-rev/ruralz/internal/gateway/body"
	"github.com/ravindu-rev/ruralz/internal/gateway/messaging"
	"github.com/ravindu-rev/ruralz/internal/gateway/snapshot"
	"github.com/ravindu-rev/ruralz/internal/telemetry/emit"
	"github.com/ravindu-rev/ruralz/pkg/config/v1alpha1"
)

// maxBody is limits.maxRequestBodyBytes of these tests.
const maxBody = 1 << 20

// decoder is the Decoder of a Node, which counts the bodies that it decodes.
type decoder struct {
	Decoder
	n atomic.Int32
}

func (d *decoder) DecodeJSON(data []byte, limit int64, b expr.Budget) (v expr.Value, held int64, err error) {
	d.n.Add(1)
	return d.Decoder.DecodeJSON(data, limit, b)
}

// newDecoding returns a fixture whose Node decodes JSON, and its decoder.
func newDecoding(t *testing.T, mods ...func(*Options)) (*brokers, *decoder) {
	t.Helper()
	d := &decoder{Decoder: celtest.Compiler(t)}
	return newBrokers(t, append([]func(*Options){func(o *Options) { o.Decoder = d }}, mods...)...), d
}

// document is order for a body with the media type application/json.
func (f *brokers) document(text string) (*snapshot.Outbound, *body.Request) {
	f.t.Helper()
	o, q := f.order(text, nil)
	o.X.Header().Set("Content-Type", "application/json")
	return o, q
}

// keyed has the key that src gives.
func keyed(t *testing.T, src string) *Messaging {
	t.Helper()
	return &Messaging{Key: message(t, "key", src), MaxBodyBytes: maxBody}
}

// dropsTopic leaves the topic to the topicExpression of x, where it has one.
func dropsTopic(x *Messaging) func(*v1alpha1.UpstreamSpec) {
	return func(s *v1alpha1.UpstreamSpec) {
		if x != nil && x.Topic != nil {
			s.Messaging.Topic = ""
		}
	}
}

// TestPublishReadsTheBody checks each place that reads request.body, by itself and all of
// them together: the texts come from the JSON that the message carries, which is decoded
// once for all of them, and not at all where none reads it. The value goes out as it came,
// and the memory of the decoded values is given back.
func TestPublishReadsTheBody(t *testing.T) {
	const order = `{"orderId": "o-7", "region": "eu", "total": 1250, "lines": [{"sku": "a"}]}`
	topic := message(t, "topicExpression", `"orders." + string(request.body.region)`)
	key := message(t, "key", `string(request.body.orderId)`)
	id := message(t, "messageId", `"order-" + string(request.body.orderId)`)
	headers := map[string]expr.Program{
		"first": message(t, "headers", `string(request.body.lines[0].sku)`),
		"total": message(t, "headers", `string(request.body.total)`),
		"verb":  message(t, "headers", `request.method`),
	}
	const trace = " traceparent:" + injected
	for _, tc := range []struct {
		name     string
		protocol v1alpha1.UpstreamProtocol
		x        *Messaging
		decodes  int32
		want     string
	}{
		{"topicExpression", kafka, &Messaging{Topic: topic}, 1, "orders.eu key= value=" + order + " id=" + orderID + trace},
		{"key", kafka, &Messaging{Key: key}, 1, "orders key=o-7 value=" + order + " id=" + orderID + trace},
		{"headers", nats, &Messaging{Headers: headers}, 1, "orders key= value=" + order + " id=" + orderID + " first:a total:1250 verb:POST" + trace},
		{"messageId", mqtt, &Messaging{MessageID: id}, 1, "orders key= value=" + order + " id=order-o-7" + trace},
		{
			"all of them", kafka, &Messaging{Topic: topic, Key: key, MessageID: id, Headers: headers}, 1,
			"orders.eu key=o-7 value=" + order + " id=order-o-7 first:a total:1250 verb:POST" + trace,
		},
		{"none of them", kafka, &Messaging{Key: message(t, "key", `request.method`)}, 0, "orders key=POST value=" + order + " id=" + orderID + trace},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f, dec := newDecoding(t)
			tc.x.MaxBodyBytes = maxBody
			u := f.serve(tc.protocol, tc.x, nil, dropsTopic(tc.x))
			o, q := f.document(order)
			if r, err := u.Leg(t.Context(), o, Target{}); err != nil || r.Status != http.StatusAccepted {
				t.Fatalf("Leg = %+v, %v", r, err)
			}
			ms := f.b.Received()
			if len(ms) != 1 || sayMessage(&ms[0]) != tc.want {
				t.Fatalf("the broker got %+v, want %q", ms, tc.want)
			}
			if &q.Buffered()[0] != &ms[0].Value[0] {
				t.Error("the value is a copy of the body")
			}
			if n := dec.n.Load(); n != tc.decodes {
				t.Errorf("the body is decoded %d times, want %d", n, tc.decodes)
			}
			if q.Reset(); f.bodies.Used() != 0 {
				t.Errorf("%d bytes are reserved in the end", f.bodies.Used())
			}
		})
	}
}

// TestPublishBodyThatIsNull checks each body that the Node does not read as JSON: an
// expression reads null and decides what that gives, one that selects a member of it fails,
// and nobody decodes it.
func TestPublishBodyThatIsNull(t *testing.T) {
	const text = `{"orderId":"o-7"}`
	for _, tc := range []struct {
		name string
		body string
		h    http.Header
		null bool
	}{
		{"JSON", text, http.Header{"Content-Type": {"application/json; charset=utf-8"}}, false},
		{"another JSON type", text, http.Header{"Content-Type": {"application/cloudevents+json"}}, false},
		{"the coding identity", text, http.Header{"Content-Type": {"application/json"}, "Content-Encoding": {"identity"}}, false},
		{"no content", "", http.Header{"Content-Type": {"application/json"}}, true},
		{"a content coding", text, http.Header{"Content-Type": {"application/json"}, "Content-Encoding": {"gzip"}}, true},
		{"no media type", text, nil, true},
		{"another media type", text, http.Header{"Content-Type": {"text/plain"}}, true},
		{"two media types", text, http.Header{"Content-Type": {"application/json, text/plain"}}, true},
		{"two fields", text, http.Header{"Content-Type": {"application/json", "application/json"}}, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f, dec := newDecoding(t)
			u := f.serve(kafka, &Messaging{
				Key: message(t, "key", `request.body == null ? "" : string(request.body.orderId)`), MaxBodyBytes: maxBody,
				Headers: map[string]expr.Program{"body": message(t, "headers", `request.body == null ? "null" : "JSON"`)},
			}, nil)
			send := func(u *Upstream) error {
				o, _ := f.order(tc.body, nil)
				for name, lines := range tc.h {
					o.X.Header()[name] = lines
				}
				_, err := u.Leg(t.Context(), o, Target{})
				return err
			}
			if err := send(u); err != nil {
				t.Fatalf("Leg = %v", err)
			}
			want, decodes := "orders key=o-7 value="+tc.body+" id="+orderID+" body:JSON traceparent:"+injected, int32(1)
			if tc.null {
				want, decodes = "orders key= value="+tc.body+" id="+orderID+" body:null traceparent:"+injected, 0
			}
			if ms := f.b.Received(); len(ms) != 1 || sayMessage(&ms[0]) != want {
				t.Errorf("the broker got %+v, want %q", ms, want)
			}
			if n := dec.n.Load(); n != decodes {
				t.Errorf("the body is decoded %d times, want %d", n, decodes)
			}
			if err := send(f.serve(kafka, keyed(t, `string(request.body.orderId)`), nil)); (codeOf(err) == "RZ-RT-015") != tc.null || !tc.null && err != nil {
				t.Errorf("an expression that selects a member of it: %v", err)
			}
		})
	}
}

// TestPublishBodyOfAPolicy checks that the expressions read the body that the Policies of
// the Upstream leave in the first attempt, by its own media type, and that each attempt
// sends what came of that one, whatever they write later. The body of the client is
// another one.
func TestPublishBodyOfAPolicy(t *testing.T) {
	f, dec := newDecoding(t)
	x := &Messaging{
		Topic: message(t, "topicExpression", `"orders." + string(request.body.region)`), MessageID: message(t, "messageId", `string(request.body.orderId)`),
		Headers: map[string]expr.Program{"order": message(t, "headers", `string(request.body.orderId)`)}, MaxBodyBytes: maxBody,
	}
	u := f.serve(nats, x, nil, dropsTopic(x), attemptsOf(2))
	n, closed := 0, 0
	f.b.Answer(func(*messaging.Message) error {
		if n++; n < 3 {
			return messaging.Refused(messaging.ReasonBusy, errors.New("no leader"))
		}
		return nil
	})
	wrote := []string{"", `{"orderId":"first","region":"eu"}`, `{"orderId":"second","region":"us"}`, `no JSON`}
	o, _ := f.order("as it came", &hooks{onRequest: func(leg *filter.Leg) *filter.Response {
		leg.Request.Header.Set("Content-Type", "application/json")
		leg.Request.Body = &held{Reader: strings.NewReader(wrote[leg.Attempt]), closed: &closed}
		return nil
	}})
	o.X.Header().Set("Content-Type", "text/plain")
	r, err := u.Leg(t.Context(), o, Target{})
	if err != nil || r.Status != http.StatusAccepted || r.Attempts != 3 {
		t.Fatalf("Leg = %+v, %v; want 202 at the third attempt", r, err)
	}
	ms := f.b.Received()
	if len(ms) != 3 {
		t.Fatalf("the broker got %+v, want 3 messages", ms)
	}
	for i := range ms {
		if got, want := sayMessage(&ms[i]), "orders.eu key= value="+wrote[1]+" id=first order:first traceparent:"+injected; got != want {
			t.Errorf("attempt %d sent %q, want %q", i+1, got, want)
		}
	}
	if n := dec.n.Load(); n != 1 {
		t.Errorf("the body is decoded %d times, want once for the leg", n)
	}
}

// writes returns Phases in which a Policy of the Upstream writes the body text, with the
// media type application/json.
func writes(text string) *hooks {
	return &hooks{onRequest: func(leg *filter.Leg) *filter.Response {
		leg.Request.Header.Set("Content-Type", "application/json")
		leg.Request.Body = &held{Reader: strings.NewReader(text), closed: new(int)}
		return nil
	}}
}

// TestPublishBodyExpressions checks what fails over a body: a member that it does not have,
// a value that is no text, and a body that a Policy wrote and that is not strict JSON. Each
// is RZ-RT-015 before any attempt, counted under the field, and the client reads nothing of
// the body. An expression that decides without the body does not fail for it.
func TestPublishBodyExpressions(t *testing.T) {
	header := func(src string) *Messaging {
		return &Messaging{Headers: map[string]expr.Program{"of": message(t, "headers", src)}}
	}
	const failed = ": " + failedExpression
	for _, tc := range []struct {
		name   string
		x      *Messaging
		body   string
		field  int
		detail string
		want   string
	}{
		{name: "no such member", x: keyed(t, `string(request.body.orderId)`), body: `{"id":"private"}`, field: emit.CELKey, detail: "messaging.key" + failed},
		{name: "a number without string", x: keyed(t, `request.body.orderId`), body: `{"orderId":7}`, field: emit.CELKey, detail: "messaging.key" + failed},
		{name: "a number with string", x: keyed(t, `string(request.body.orderId)`), body: `{"orderId":7}`, want: "7"},
		{name: "a text without string", x: keyed(t, `request.body.orderId`), body: `{"orderId":"o-7"}`, want: "o-7"},
		{name: "a list", x: header(`string(request.body.lines)`), body: `{"lines":["private"]}`, field: emit.CELHeaders, detail: "messaging.headers.of" + failed},
		{name: "null", x: &Messaging{MessageID: message(t, "messageId", `string(request.body.orderId)`)}, body: `{"orderId":null}`, field: emit.CELMessageID, detail: "messaging.messageId" + failed},
		{name: "a text that the topic cannot be", x: &Messaging{Topic: message(t, "topicExpression", `string(request.body.to)`)}, body: `{"to":"private/topic"}`, field: emit.CELTopicExpression, detail: "messaging.topicExpression: a topic of Kafka holds only ASCII letters, digits, ., _ and -"},
		{name: "a name twice", x: keyed(t, `string(request.body.orderId)`), body: `{"orderId":"private","orderId":"o"}`, field: emit.CELKey, detail: "messaging.key" + failed},
		{name: "half a body", x: keyed(t, `request.body == null ? "" : "some"`), body: `{"orderId":`, field: emit.CELKey, detail: "messaging.key" + failed},
		{name: "no UTF-8", x: keyed(t, `string(request.body.orderId)`), body: "{\"orderId\":\"private\xff\"}", field: emit.CELKey, detail: "messaging.key" + failed},
		{name: "half a body that nobody asks for", x: keyed(t, `request.method == "POST" ? "posted" : string(request.body.orderId)`), body: `{"orderId":`, want: "posted"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f, _ := newDecoding(t)
			met := newMetrics()
			tc.x.MaxBodyBytes = maxBody
			u := f.serve(kafka, tc.x, met, dropsTopic(tc.x))
			o, q := f.order("as it came", writes(tc.body))
			o.Reached = new(atomic.Bool)
			_, err := u.Leg(t.Context(), o, Target{})
			if tc.detail == "" {
				if ms := f.b.Received(); err != nil || len(ms) != 1 || string(ms[0].Key) != tc.want {
					t.Fatalf("Leg = %v with %+v, want the key %q", err, ms, tc.want)
				}
				return
			}
			var le *LegError
			if codeOf(err) != "RZ-RT-015" || !errors.As(err, &le) || le.Detail != tc.detail || le.Attempts != 0 || o.Reached.Load() || len(f.b.Received()) != 0 {
				t.Fatalf("Leg = %#v (%v), want RZ-RT-015 before any attempt with the detail %q", le, err, tc.detail)
			}
			if strings.Contains(err.Error(), "private") {
				t.Errorf("the error %q holds a text of the body", err)
			}
			for i, c := range met.cel {
				if want := i == tc.field; (c.get() == 1) != want {
					t.Errorf("field %d counts %d errors, want the one of field %d alone", i, c.get(), tc.field)
				}
			}
			if q.Reset(); f.bodies.Used() != 0 || f.brokerStatus().Unconfirmed != 0 {
				t.Errorf("in the end %d bytes are reserved and %d messages wait", f.bodies.Used(), f.brokerStatus().Unconfirmed)
			}
		})
	}
}

// TestPublishBodyGuard checks the expression that docs/architecture/07-multi-protocol.md
// ("Publishing from HTTP") shows for a member that a message may leave out: it gives the
// member where there is one, and no key for a body without it and for one that is null.
func TestPublishBodyGuard(t *testing.T) {
	const guarded = `request.body != null && "orderId" in request.body ? string(request.body.orderId) : ""`
	for _, tc := range []struct {
		name, body, want string
	}{
		{"a text", `{"orderId":"o-7"}`, "o-7"},
		{"a number", `{"orderId":7}`, "7"},
		{"no such member", `{"id":7}`, ""},
		{"no object", `[7]`, ""},
		{"the JSON null", `null`, ""},
		{"no content", ``, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f, _ := newDecoding(t)
			u := f.serve(kafka, keyed(t, guarded), nil)
			o, _ := f.document(tc.body)
			if _, err := u.Leg(t.Context(), o, Target{}); err != nil {
				t.Fatalf("Leg = %v", err)
			}
			if ms := f.b.Received(); len(ms) != 1 || string(ms[0].Key) != tc.want || string(ms[0].Value) != tc.body {
				t.Errorf("the broker got %+v, want the key %q", ms, tc.want)
			}
		})
	}
}

// TestPublishBodyLimits checks a body whose values are too many, 413 RZ-RT-003, and one
// whose values the Node has no room for, 503 RZ-RT-004. Both are refused before any attempt
// and leave in the buffer budget what the body of the request has there. Where no expression
// reads the body, neither matters.
func TestPublishBodyLimits(t *testing.T) {
	dense := `{"orderId":"o-7","v":[` + strings.TrimSuffix(strings.Repeat("0,", 8000), ",") + `]}`
	for _, tc := range []struct {
		name   string
		max    int64
		budget int64
		src    string
		code   string
	}{
		{"within both", maxBody, 64 * body.Increment, `string(request.body.orderId)`, ""},
		{"too many values", int64(len(dense)), 64 * body.Increment, `string(request.body.orderId)`, "RZ-RT-003"},
		{"no room", maxBody, 3 * body.Increment, `string(request.body.orderId)`, "RZ-RT-004"},
		{"too many values that nobody reads", int64(len(dense)), 64 * body.Increment, `request.method`, ""},
		{"no room for what nobody reads", maxBody, 3 * body.Increment, `request.method`, ""},
		{"no body at all", 0, 64 * body.Increment, `string(request.body.orderId)`, "RZ-RT-003"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f, _ := newDecoding(t, func(o *Options) { o.Bodies = body.NewBudget(tc.budget, nil) })
			met := newMetrics()
			x := keyed(t, tc.src)
			x.MaxBodyBytes = tc.max
			u := f.serve(kafka, x, met)
			f.bodies = f.m.bodies
			o, q := f.document(dense)
			had := f.bodies.Used()
			_, err := u.Leg(t.Context(), o, Target{})
			if codeOf(err) != tc.code {
				t.Fatalf("Leg = %v, want %q", err, tc.code)
			}
			if used := f.bodies.Used(); used != had {
				t.Errorf("%d bytes are reserved after the leg, want the %d of the body", used, had)
			}
			if tc.code != "" {
				var le *LegError
				if !errors.As(err, &le) || le.Attempts != 0 || len(f.b.Received()) != 0 || len(met.attempts.list()) != 0 {
					t.Errorf("Leg = %#v, want it to end before any attempt", le)
				}
			}
			if n := f.brokerStatus().Unconfirmed; n != 0 {
				t.Errorf("%d messages wait", n)
			}
			if q.Reset(); f.bodies.Used() != 0 {
				t.Errorf("%d bytes are reserved in the end", f.bodies.Used())
			}
		})
	}
}

// watched is an expression that notes how much of the buffer budget is in use while it runs.
type watched struct {
	expr.Program
	budget *body.Budget
	saw    *[]int64
}

func (w watched) EvalString(v *expr.Vars) (string, error) {
	*w.saw = append(*w.saw, w.budget.Used())
	return w.Program.EvalString(v)
}

// TestPublishBodyMemory checks that the decoded values are in the buffer budget while the
// expressions run, those that do not read them included, and no longer: as long as the
// client has the message, the budget holds its value and its texts.
func TestPublishBodyMemory(t *testing.T) {
	f, _ := newDecoding(t)
	var saw []int64
	watch := func(field, src string) expr.Program {
		return watched{message(t, field, src), f.bodies, &saw}
	}
	u := f.serve(kafka, &Messaging{
		Key: watch("key", `string(request.body.orderId)`), MessageID: watch("messageId", `"fixed"`), MaxBodyBytes: maxBody,
	}, nil)
	f.b.Mute(true)
	o, q := f.document(`{"orderId":"` + strings.Repeat("o", 2*body.Increment) + `","v":[` + strings.Repeat("0,", 8000) + `0]}`)
	had := f.bodies.Used()
	got := f.start(t.Context(), u, o)
	waitFor(t, "the message", func() bool { return len(f.b.Received()) == 1 })
	if len(saw) != 2 || saw[0] <= had+2*body.Increment || saw[1] != saw[0] {
		t.Errorf("while the expressions run %d bytes are reserved, want those of the values beside the %d of the body", saw, had)
	}
	if used, want := f.bodies.Used(), had+3*body.Increment; used != want {
		t.Errorf("%d bytes are reserved while the client has the message, want %d: the body, and the key with the ID", used, want)
	}
	f.b.Mute(false)
	if r := <-got; r.err != nil {
		t.Errorf("Leg = %v", r.err)
	}
	if q.Reset(); f.bodies.Used() != 0 {
		t.Errorf("%d bytes are reserved in the end", f.bodies.Used())
	}
}

// pooled is a Decoder of objects that hold only strings, each a view of one buffer. It is
// the gauge of the buffer budget as well, and overwrites that buffer as soon as the memory
// of the values goes back, as the next document would.
type pooled struct {
	gauge
	buf  []byte
	live bool
}

// views is a decoded tree of pooled.
type views struct {
	expr.Null
	tree map[string]any
}

func (v views) IsNull() bool { return false }
func (v views) Tree() any    { return v.tree }

func (d *pooled) DecodeJSON(data []byte, _ int64, b expr.Budget) (v expr.Value, held int64, err error) {
	var texts map[string]string
	if err := json.Unmarshal(data, &texts); err != nil {
		return nil, 0, err
	}
	if held = int64(len(data)); b.Reserve(held) != nil {
		return nil, 0, body.ErrBudget
	}
	d.buf = append(d.buf[:0], data...)
	tree := make(map[string]any, len(texts))
	for name, text := range texts {
		tree[name] = unsafe.String(&d.buf[bytes.Index(d.buf, []byte(text))], len(text)) //nolint:gosec // G103: the string is a view of the buffer that the test overwrites.
	}
	d.live = true
	return views{tree: tree}, held, nil
}

// Add implements emit.Gauge.
func (d *pooled) Add(s emit.Stripe, n int64) {
	d.gauge.Add(s, n)
	if n < 0 && d.live {
		d.live = false
		copy(d.buf, bytes.Repeat([]byte("#"), len(d.buf)))
	}
}

// TestPublishBodyIsNotShared checks that the message has nothing of the decoded values,
// whose memory another request may have by the time that the message goes out: every text
// that came from the body is a copy.
func TestPublishBodyIsNotShared(t *testing.T) {
	d := &pooled{}
	f := newBrokers(t, func(o *Options) { o.Bodies, o.Decoder = body.NewBudget(16<<20, d), d })
	f.bodies = f.m.bodies
	x := &Messaging{
		Topic: message(t, "topicExpression", `string(request.body.topic)`), Key: message(t, "key", `string(request.body.key)`),
		MessageID: message(t, "messageId", `string(request.body.id).substring(3)`), MaxBodyBytes: maxBody,
		Headers: map[string]expr.Program{"kind": message(t, "headers", `string(request.body.kind)`)},
	}
	u := f.serve(kafka, x, nil, dropsTopic(x))
	o, _ := f.document(`{"topic":"orders.eu","key":"order seven","id":"id-seven","kind":"created"}`)
	if _, err := u.Leg(t.Context(), o, Target{}); err != nil {
		t.Fatalf("Leg = %v", err)
	}
	if d.live || len(bytes.Trim(d.buf, "#")) != 0 {
		t.Fatalf("the buffer of the decode still has %q", d.buf)
	}
	const want = `orders.eu key=order seven value={"topic":"orders.eu","key":"order seven","id":"id-seven","kind":"created"} id=seven kind:created traceparent:` + injected
	if ms := f.b.Received(); len(ms) != 1 || sayMessage(&ms[0]) != want {
		t.Errorf("the broker got %+v, want %q", ms, want)
	}
}

// TestPublishBodyWithoutABudget checks a Node that counts no memory (Options.Bodies), as the
// tests of other packages run one.
func TestPublishBodyWithoutABudget(t *testing.T) {
	f, _ := newDecoding(t, func(o *Options) { o.Bodies = nil })
	u := f.serve(kafka, keyed(t, `string(request.body.orderId)`), nil)
	o, _ := f.document(`{"orderId":"o-7"}`)
	if _, err := u.Leg(t.Context(), o, Target{}); err != nil {
		t.Fatalf("Leg = %v", err)
	}
	if ms := f.b.Received(); len(ms) != 1 || string(ms[0].Key) != "o-7" {
		t.Errorf("the broker got %+v, want the key o-7", ms)
	}
}

// TestLetterBody checks what the expressions of an Upstream that takes dead letters read of
// the value: its JSON as of a request, and null where no request could have had it: a value
// over limits.maxRequestBodyBytes, one with too many values and one that is not strict JSON.
// So a letter that became poison for its value gets through with an expression that takes
// null. One that fails refuses the letter for good, and the request of the letter stays as
// it was.
func TestLetterBody(t *testing.T) {
	const order = `{"orderId":"o-7"}`
	long := strings.Repeat("o", 1000)
	large := `{"orderId":"` + long + `"}`
	dense := `{"orderId":"o-7","v":[` + strings.Repeat("0,", 300) + `0]}`
	const careful, sure = `request.body == null ? "" : string(request.body.orderId)`, `string(request.body.orderId)`
	types := http.Header{"Content-Type": {"application/json"}}
	for _, tc := range []struct {
		name  string
		src   string
		value string
		null  bool
		h     http.Header
		max   int64
		key   string
		code  string
	}{
		{name: "JSON", src: careful, value: order, h: types, max: maxBody, key: "o-7"},
		{name: "JSON of just the size that a request may have", src: careful, value: large, h: types, max: int64(len(large)), key: long},
		{name: "over maxRequestBodyBytes", src: careful, value: large, h: types, max: int64(len(large)) - 1},
		{name: "too many values", src: careful, value: dense, h: types, max: int64(len(dense))},
		{name: "a name twice", src: careful, value: `{"orderId":"a","orderId":"b"}`, h: types, max: maxBody},
		{name: "half a value", src: careful, value: `{"orderId":`, h: types, max: maxBody},
		{name: "no media type", src: careful, value: order, h: http.Header{}, max: maxBody},
		{name: "a record without a value", src: careful, null: true, h: types, max: maxBody},
		{name: "JSON without a guard", src: sure, value: order, h: types, max: maxBody, key: "o-7"},
		{name: "half a value without a guard", src: sure, value: `{"orderId":`, h: types, max: maxBody, code: "RZ-RT-015"},
		{name: "a member that is missing", src: sure, value: `{}`, h: types, max: maxBody, code: "RZ-RT-015"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f, _ := newDecoding(t)
			x := keyed(t, tc.src)
			x.MaxBodyBytes = tc.max
			l, h := letterOf(&messaging.Message{Key: []byte("as it came"), Value: []byte(tc.value), Null: tc.null, ID: "id-1"})
			l.Vars.Request.Header = tc.h
			final, err := f.letters(kafka, x, nil).PublishLetter(t.Context(), events, l)
			if codeOf(err) != tc.code || final != (tc.code != "") {
				t.Fatalf("PublishLetter = %t, %v; want %q", final, err, tc.code)
			}
			if ms := f.b.Received(); tc.code == "" && (len(ms) != 1 || string(ms[0].Key) != tc.key || string(ms[0].Value) != tc.value || ms[0].Null != tc.null) {
				t.Errorf("the broker got %+v, want the key %q", ms, tc.key)
			}
			if l.Vars.Request.Body != nil || h.now.Load() != 0 || f.bodies.Used() != 0 {
				t.Errorf("in the end the request has the body %v, %d hold the letter, and %d bytes are reserved", l.Vars.Request.Body, h.now.Load(), f.bodies.Used())
			}
		})
	}
}

// TestLetterBodyWithoutRoom checks a dead letter whose values the Node has no room for now:
// the letter is not refused, and a later try gets through with what the body says.
func TestLetterBodyWithoutRoom(t *testing.T) {
	f, _ := newDecoding(t)
	s := f.letters(kafka, keyed(t, `request.body == null ? "" : string(request.body.orderId)`), nil)
	publish := func() (bool, error) {
		l, _ := letterOf(&messaging.Message{Value: []byte(`{"orderId":"o-7"}`)})
		l.Vars.Request.Header = http.Header{"Content-Type": {"application/json"}}
		return s.PublishLetter(t.Context(), events, l)
	}
	f.bodies.SetTotal(0)
	if final, err := publish(); final || codeOf(err) != body.CodeBudget || len(f.b.Received()) != 0 {
		t.Errorf("without room PublishLetter = %t, %v; want %s for now", final, err, body.CodeBudget)
	}
	f.bodies.SetTotal(16 << 20)
	if final, err := publish(); final || err != nil {
		t.Errorf("with room PublishLetter = %t, %v", final, err)
	}
	if ms := f.b.Received(); len(ms) != 1 || string(ms[0].Key) != "o-7" {
		t.Errorf("the broker got %+v, want the key o-7", ms)
	}
}

// TestRetriesReadNoBody checks that retryOn and failureWhen, which read the request of the
// client, have no body to read, also where messaging.key reads that of the message.
func TestRetriesReadNoBody(t *testing.T) {
	f, _ := newDecoding(t)
	var bodies []expr.Value
	sees := func(p expr.Program) expr.Program { return seeing{p, &bodies} }
	u := f.upstream(f.compile(nil, Config{
		Upstream: brokerUpstream(nats, attemptsOf(1)), Messaging: keyed(t, `string(request.body.orderId)`),
		RetryOn:     sees(celtest.Program(t, celtest.At(expr.PlaceRetryOn), `false`)),
		FailureWhen: sees(celtest.Program(t, celtest.At(expr.PlaceFailureWhen), `false`)),
	}), events)
	f.b.Answer(func(*messaging.Message) error { return messaging.Refused(messaging.ReasonBusy, io.EOF) })
	o, _ := f.document(`{"orderId":"o-7"}`)
	if _, err := u.Leg(t.Context(), o, Target{}); codeOf(err) != "RZ-UP-013" {
		t.Fatalf("Leg = %v", err)
	}
	if want := []expr.Value{nil, nil}; !slices.Equal(bodies, want) {
		t.Errorf("failureWhen and retryOn have the bodies %v, want none", bodies)
	}
}

// seeing is an expression that notes the body of the request that it gets.
type seeing struct {
	expr.Program
	bodies *[]expr.Value
}

func (s seeing) EvalBool(v *expr.Vars) (bool, error) {
	*s.bodies = append(*s.bodies, v.Request.Body)
	return s.Program.EvalBool(v)
}
