// Copyright 2027 Revington
// SPDX-License-Identifier: Apache-2.0

package upstream

import (
	"context"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"sync"
	"sync/atomic"

	"github.com/ravindu-rev/ruralz/internal/brokermsg"
	"github.com/ravindu-rev/ruralz/internal/clientaddr"
	"github.com/ravindu-rev/ruralz/internal/errcode"
	"github.com/ravindu-rev/ruralz/internal/expr"
	"github.com/ravindu-rev/ruralz/internal/filter"
	"github.com/ravindu-rev/ruralz/internal/gateway/body"
	"github.com/ravindu-rev/ruralz/internal/gateway/messaging"
	"github.com/ravindu-rev/ruralz/internal/gateway/snapshot"
	"github.com/ravindu-rev/ruralz/internal/jsonval"
	"github.com/ravindu-rev/ruralz/internal/routematch"
	"github.com/ravindu-rev/ruralz/internal/telemetry/emit"
)

// codeMessage is an expression of messaging that failed, or that gave what the message
// cannot take.
const codeMessage = "RZ-RT-015"

// failedExpression says to the client what became of an expression that failed.
const failedExpression = "the expression fails for this request"

// Errors of a message that cannot be made.
var (
	// errValue is a value over messaging.maxValueBytes.
	errValue = errors.New("upstream: the value of the message is over messaging.maxValueBytes")
	// errValues is a value that decodes to more than an expression may read.
	errValues = errors.New("upstream: the value of the message holds more JSON values than limits.maxRequestBodyBytes allows")
	// errStreamed is a request body that is not in memory, which the gate of every
	// Route to a broker Upstream rules out.
	errStreamed = errors.New("upstream: the value of a message is not in memory")
	// errReturns is a topic for a dead letter that would come back.
	errReturns = errors.New("the event source of the dead letter reads this topic itself")
)

// outgoing is the message of one leg, without the trace context, and what it holds: one
// of the places of its Upstream (broker.enter), the body of the request as its value, or
// what a dead letter is made of, and room in limits.maxBufferedBytes for what the request
// made of its texts. It holds them until its leg has ended and the client has released it
// in every attempt, which may be after the request.
type outgoing struct {
	messaging.Message
	// ready is set once the Message is written.
	ready bool

	b *broker
	// holders counts the leg and the attempts whose client still has the message. The
	// last one gives back value and texts.
	holders atomic.Int32
	value   func()
	texts   body.Account
}

// newOutgoing returns the message of a leg that has a place for it.
func newOutgoing(b *broker) *outgoing {
	g := &outgoing{b: b}
	g.holders.Store(1)
	return g
}

// lend returns the release function of one publish.
func (g *outgoing) lend() func() {
	g.holders.Add(1)
	return sync.OnceFunc(g.leave)
}

// leave gives back what the message holds, once nobody has it any more.
func (g *outgoing) leave() {
	if g.holders.Add(-1) > 0 {
		return
	}
	if g.value != nil {
		g.value()
	}
	g.texts.ReleaseAll()
	g.b.exit()
}

// request returns the request that the Policies of the Upstream see in one attempt, and
// over which the first one evaluates the expressions of messaging: what an attempt to
// any other Upstream would send, but for the address and what an intermediary adds for
// the next one. carried is the trace context of the attempt, as headers of the message.
func (p *publication) request(ctx context.Context) (req *http.Request, carried []messaging.Header) {
	u, o := p.u, p.o
	h := make(http.Header, len(o.X.Header())+6)
	u.fields(h, o.X.Header(), o, new(clientaddr.Writer))
	path, query := filter.Target(o.X)
	target := &url.URL{RawQuery: query}
	setPath(target, path)
	b := &payload{of: o.Body}
	r := http.Request{
		Method:        o.X.Method(),
		URL:           target,
		Proto:         "HTTP/1.1",
		ProtoMajor:    1,
		ProtoMinor:    1,
		Header:        h,
		Body:          b,
		ContentLength: b.length(),
	}
	req = r.WithContext(ctx)
	u.rt.m.tracer.Inject(ctx, o.Trace, h)
	for _, f := range [...]struct{ field, name string }{{"Traceparent", "traceparent"}, {"Tracestate", "tracestate"}} {
		if vs := h[f.field]; len(vs) > 0 {
			carried = append(carried, messaging.Header{Name: f.name, Value: vs[0]})
		}
	}
	return req, carried
}

// payload is the body of such a request: the client's, which is in memory.
type payload struct {
	of snapshot.RequestBody
	r  io.ReadCloser
}

var _ snapshot.BodyHolder = (*payload)(nil)

func (b *payload) length() int64 {
	if b.of == nil {
		return 0
	}
	return b.of.ContentLength()
}

// Read implements io.Reader.
func (b *payload) Read(to []byte) (int, error) {
	if b.of == nil {
		return 0, io.EOF
	}
	if b.r == nil {
		r, err := b.of.Open()
		if err != nil {
			return 0, err
		}
		b.r = r
	}
	return b.r.Read(to)
}

// Close implements io.Closer.
func (b *payload) Close() error {
	if b.r == nil {
		return nil
	}
	return b.r.Close()
}

// Hold implements snapshot.BodyHolder.
func (b *payload) Hold() (value []byte, release func(), err error) {
	if b.of == nil {
		return nil, func() {}, nil
	}
	h, ok := b.of.(snapshot.BodyHolder)
	if !ok {
		return nil, nil, errStreamed
	}
	return h.Hold()
}

// write makes the message of the leg: of the request as the Policies of the Upstream left
// it in the first attempt, or of a dead letter. The error is a *LegError.
func (p *publication) write() error {
	u, g, m, l := p.u, p.msg, p.u.rt.m, p.letter
	v := p.base()
	if l != nil {
		g.Value, g.Null, g.value = l.Message.Value, l.Message.Null, l.Hold()
		v.Request = viewOf(v.Request)
	} else if err := p.take(v); err != nil {
		return err
	}
	if int64(len(g.Value)) > u.broker.producer.MaxValueBytes {
		return p.unsent(codeRequestTooLarge, errValue, "")
	}
	room, err := p.texts(v)
	if err != nil {
		return err
	}
	if l != nil {
		room += g.keep(u.broker, l)
	}
	if m.bodies != nil {
		g.texts.Bind(m.bodies, body.Gate, p.o.Stripe)
		if err := g.texts.Reserve(room); err != nil {
			return p.unsent(body.CodeBudget, err, "")
		}
	}
	g.ready = true
	return nil
}

// viewOf returns a copy of what the expressions read of the request of a dead letter, which
// decode gives a body.
func viewOf(of *expr.Request) *expr.Request {
	r := &expr.Request{}
	if of != nil {
		r.Method, r.Scheme, r.Host, r.Path, r.PathParams, r.Header = of.Method, of.Scheme, of.Host, of.Path, of.PathParams, of.Header
		r.SetRawQuery(of.RawQuery())
	}
	return r
}

// take makes the body of the request that the Policies left the value of the message, and
// that request the one that v has for the expressions of messaging. Those that read its
// body get it from decode.
func (p *publication) take(v *expr.Vars) error {
	req := p.view.Request
	h, ok := req.Body.(snapshot.BodyHolder)
	if !ok {
		return p.unsent(codeFault, errStreamed, "")
	}
	value, release, err := h.Hold()
	if err != nil {
		code := body.Code(err, body.SideRequest)
		if code == "" {
			code = codeFault
		}
		return p.unsent(code, err, "")
	}
	p.msg.Value, p.msg.value = value, release
	r := &expr.Request{Method: req.Method, Header: req.Header}
	if c := v.Request; c != nil {
		r.Scheme, r.Host, r.Path, r.PathParams = c.Scheme, c.Host, c.Path, c.PathParams
	}
	if u := req.URL; u != nil {
		r.Path = routematch.RequestPath(u)
		r.SetRawQuery(u.RawQuery)
	}
	v.Request = r
	return nil
}

// decode gives r, the request of the message, the value of the message as the request.body
// that the expressions of messaging read: null where the Node does not read it as JSON, so
// for an empty value, one in a content coding and one without a JSON media type
// (docs/architecture/03-data-plane.md "Transform Policies"). One that says it is JSON and is
// not strict JSON, which a Policy of the Upstream has written, fails each expression that
// reads it. The values take their memory from held.
//
// A dead letter may have what no request can have. Its body is null as well where a request
// would be refused for it: over limits.maxRequestBodyBytes, with too many values, or not
// strict JSON (docs/architecture/07-multi-protocol.md "How a message ends").
func (p *publication) decode(r *expr.Request, held *body.Account) error {
	m, value, limit := p.u.rt.m, p.msg.Value, p.u.broker.texts.maxBody
	r.Body = expr.Null{}
	if len(value) == 0 || m.decoder == nil || !jsonval.IsJSONBody(r.Header) {
		return nil
	}
	if p.letter != nil && int64(len(value)) > limit {
		return nil
	}
	if limit <= 0 {
		// To the decoder no limit is one of 0.
		return p.unsent(codeRequestTooLarge, errValues, "")
	}
	var b expr.Budget
	if m.bodies != nil {
		held.Bind(m.bodies, body.Gate, p.o.Stripe)
		b = held
	}
	v, _, err := m.decoder.DecodeJSON(value, body.DecodedCap(limit), b)
	switch {
	case err == nil:
		r.Body = v
	case errors.Is(err, body.ErrBudget):
		return p.unsent(body.CodeBudget, err, "")
	case p.letter != nil:
	case errors.Is(err, expr.ErrTooLarge):
		return p.unsent(codeRequestTooLarge, fmt.Errorf("%w: %w", errValues, err), "")
	default:
		r.Body = v
	}
	return nil
}

// texts writes the topic, the key, the headers and the ID of the message, and returns
// how many bytes the request made of them. What the configuration or the Node gives is
// not among them. Where an expression reads the body, all of them read the values of one
// decode, whose memory goes back when texts returns. So the message keeps copies of what
// they give.
func (p *publication) texts(v *expr.Vars) (room int64, err error) {
	g, t, protocol := p.msg, &p.u.broker.texts, p.u.broker.protocol
	if t.readsBody {
		var held body.Account
		defer held.ReleaseAll()
		if err := p.decode(v.Request, &held); err != nil {
			return 0, err
		}
	}
	computed := func(x expr.Program, field string, counter int, check func(string) error) (string, error) {
		s, err := p.text(x, v, field, counter, check)
		if t.readsBody {
			s = strings.Clone(s)
		}
		room += int64(len(s))
		return s, err
	}
	text := func(s string) error { return brokermsg.CheckText(protocol, s) }
	g.Topic = t.topic
	if t.topicExpr != nil {
		topic := func(s string) error {
			if err := brokermsg.CheckComputedTopic(protocol, s); err != nil {
				return err
			}
			if l := p.letter; l != nil && slices.ContainsFunc(l.Read, func(read string) bool { return brokermsg.Overlap(protocol, read, s) }) {
				return errReturns
			}
			return nil
		}
		if g.Topic, err = computed(t.topicExpr, "topicExpression", emit.CELTopicExpression, topic); err != nil {
			return 0, err
		}
	}
	if t.keyExpr != nil {
		key, err := computed(t.keyExpr, "key", emit.CELKey, nil)
		if err != nil {
			return 0, err
		}
		if key != "" {
			g.Key = []byte(key)
		}
	}
	for _, h := range t.headers {
		s, err := computed(h.value, "headers."+h.name, emit.CELHeaders, text)
		if err != nil {
			return 0, err
		}
		g.Headers = append(g.Headers, messaging.Header{Name: h.name, Value: s})
	}
	if t.id != nil {
		if g.ID, err = computed(t.id, "messageId", emit.CELMessageID, text); err != nil {
			return 0, err
		}
	}
	if g.ID == "" {
		g.ID = idOf(p.o.Trace)
	}
	return room, nil
}

// text evaluates the expression x of messaging.<field>, and holds the result to check.
// A failure counts in ruralz_upstream_cel_errors_total under the field of counter. The
// client reads which field it was and which rule it broke, and never the text itself.
func (p *publication) text(x expr.Program, v *expr.Vars, field string, counter int, check func(string) error) (string, error) {
	s, err := x.EvalString(v)
	rule := failedExpression
	if err == nil && check != nil {
		if err = check(s); err != nil {
			rule = err.Error()
		}
	}
	if err == nil {
		return s, nil
	}
	p.u.metrics.CELErrors[counter].Add(p.o.Stripe, 1)
	field = "messaging." + field
	return "", p.unsent(codeMessage, fmt.Errorf("upstream: %s: %w", field, err), field+": "+rule)
}

// unsent is the error of a leg whose message was not made.
func (p *publication) unsent(code string, err error, detail string) *LegError {
	return &LegError{Upstream: p.u.name, Err: errcode.Wrap(code, err), Detail: detail}
}

// idOf returns the ID of a message that the configuration gives none: the trace ID and
// the span ID of its request, which every request has, sampled or not. Two requests of
// one trace differ in it, and all attempts of one request agree.
func idOf(d *emit.Decision) string {
	if d == nil {
		return ""
	}
	return hex.EncodeToString(d.TraceID[:]) + "-" + hex.EncodeToString(d.ServerSpanID[:])
}
