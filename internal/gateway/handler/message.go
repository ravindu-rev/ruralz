// Copyright 2027 Revington
// SPDX-License-Identifier: Apache-2.0

package handler

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"github.com/ravindu-rev/ruralz/internal/filter"
	"github.com/ravindu-rev/ruralz/internal/gateway/composition"
	"github.com/ravindu-rev/ruralz/internal/gateway/executor"
	"github.com/ravindu-rev/ruralz/internal/gateway/ingress"
	"github.com/ravindu-rev/ruralz/internal/gateway/snapshot"
	"github.com/ravindu-rev/ruralz/internal/gateway/stream"
	"github.com/ravindu-rev/ruralz/internal/gateway/upstream"
	"github.com/ravindu-rev/ruralz/internal/gateway/upstream/mirror"
	"github.com/ravindu-rev/ruralz/internal/gateway/upstream/resilience"
	"github.com/ravindu-rev/ruralz/internal/telemetry/emit"
	"github.com/ravindu-rev/ruralz/pkg/config/v1alpha1"
)

var _ ingress.Runner = (*Handler)(nil)

// message is what sets a request apart that is one attempt of a message (Handler.Run).
type message struct {
	*ingress.Arrival
	// eventSource is the one that took the message, as the pinned snapshot has it; nil
	// for a message of a device.
	eventSource *snapshot.EventSource
	// path is the one that the topic gives the request, and pathCode says that no path
	// can have it. cut is set where the message has more of a header section than a Node
	// reads of any (load).
	path, pathCode string
	cut            bool
	// taken records that an Upstream may have the message (Outbound.Taken).
	taken atomic.Bool
	// copies are those for the mirrors of the Route that wait for the end of the attempt.
	copies *mirror.Kept

	// final, answer and retryAfter are what the Upstreams said, for Ending, which is end
	// once the attempt is settled.
	final      bool
	answer     int
	retryAfter time.Duration
	end        ingress.Ending
	settled    bool
}

// Run implements ingress.Runner: an attempt of a message takes the path of a client's
// request (docs/architecture/07-multi-protocol.md "A message as a request"), through
// request hardening, the Router, the Filter Chain and the Upstream layer to onLog, on the
// caller's goroutine (package documentation, "Messages").
func (h *Handler) Run(ctx context.Context, a *ingress.Arrival) ingress.Ending {
	start := h.clk.Now()
	st, _ := h.states.Get().(*state)
	// There is no in-flight unit yet that putState could give back.
	st.unitKept = true
	defer h.putState(st)
	m := &message{Arrival: a}
	st.msg = m
	st.attempt(ctx, start)
	return m.end
}

// attempt is serve for st.msg. Its pin comes before its in-flight unit, since the snapshot
// says first whether the message may run at all. Neither of the two has to wait, and what
// the header section needs of work is done once both are there.
func (st *state) attempt(ctx context.Context, start time.Time) {
	h, m := st.h, st.msg
	root, cancel := context.WithCancelCause(ctx)
	defer cancel(nil)
	defer func() { _ = aborted(recover()) }()
	r := &http.Request{Method: http.MethodPost, URL: &url.URL{}, Header: http.Header{}, Body: http.NoBody}
	st.begin(&nobody{}, r.WithContext(ctx), nil, start, cancel)
	snap := h.snaps.Pin(st.stripe, &st.rec)
	if snap == nil {
		m.settle(h.statusOf(codeDrain), codeDrain)
		h.countRefusal(st.stripe, &h.noop.listener, st.proto, codeDrain)
		return
	}
	defer h.snaps.Unpin(snap, st.stripe, &st.rec)
	defer st.sendCopies() //nolint:contextcheck // a copy outlives the attempt: it runs on the context of the Runner of the mirrors.
	defer st.release()
	defer st.recoverFault(root)
	st.snap = snap
	// One that came past the Drain deadline is refused for that, whatever the snapshot is.
	if st.endedCode() == "" {
		if !m.Fits(snap) {
			m.end, m.settled = ingress.Ending{Superseded: true}, true
			return
		}
		if !h.units.TryAcquire(1) {
			m.settle(h.statusOf(codeFull), codeFull)
			if !m.held() {
				h.countRefusal(st.stripe, h.listenerMetrics(nil, listenerOf(snap, m.Listener)), st.proto, codeFull)
			}
			return
		}
		st.unitKept = false
	}
	m.load(st.r)
	st.takeCredentials()
	st.handle(root)
}

// nobody is the http.ResponseWriter of a message: the answer has header fields, which /tap
// shows, and goes nowhere.
type nobody struct{ hdr http.Header }

// Header implements http.ResponseWriter.
func (w *nobody) Header() http.Header {
	if w.hdr == nil {
		w.hdr = http.Header{}
	}
	return w.hdr
}

// WriteHeader implements http.ResponseWriter.
func (*nobody) WriteHeader(int) {}

// Write implements http.ResponseWriter.
func (*nobody) Write([]byte) (int, error) { return 0, http.ErrBodyNotAllowed }

// protocol returns the protocol of what brought the message.
func (m *message) protocol() v1alpha1.UpstreamProtocol {
	if m.Device != nil {
		return v1alpha1.UpstreamProtocolMQTT
	}
	return v1alpha1.UpstreamProtocol(m.Scheme)
}

// proto returns the protocol label index of the message.
func (m *message) proto() int {
	switch m.protocol() {
	case v1alpha1.UpstreamProtocolKafka:
		return emit.ProtoKafka
	case v1alpha1.UpstreamProtocolNATS:
		return emit.ProtoNATS
	default:
		return emit.ProtoMQTT
	}
}

// source returns the address of the device, which a message of an event source has none of.
func (m *message) source() filter.Source {
	if m.Device == nil {
		return filter.Source{}
	}
	return m.Device.Source
}

// known returns who sends the request where that was found before it, when the device that
// publishes the message signed in, and nil for any other request.
func (st *state) known() *filter.Identity {
	if st.msg == nil || st.msg.Device == nil {
		return nil
	}
	return st.msg.Device.Identity
}

// brought is arrived for a message: request.scheme is what brought it, and an event source
// has handles as a listener does.
func (st *state) brought() {
	m := st.msg
	st.scheme = m.Scheme
	if m.Device != nil {
		return
	}
	if m.eventSource = st.snap.EventSources[m.Listener]; m.eventSource != nil && m.eventSource.Requests != nil {
		st.lm = m.eventSource.Requests
	}
}

// messageAttrs returns what the span of the attempt knows at its start. The Node has
// counted the header section by then.
func (st *state) messageAttrs() emit.MessageAttrs {
	m := st.msg
	a := emit.MessageAttrs{Listener: st.listenerName, System: protoLabel(st.proto), Topic: m.Topic, Tentative: m.waits()}
	if id := st.r.Header[headerMessageID]; len(id) > 0 {
		a.ID = id[0]
	}
	if s := m.eventSource; s != nil {
		a.Group = s.Group
		if s.Protocol == v1alpha1.UpstreamProtocolKafka {
			a.Partition, a.Offset = recordOf(m.Position)
		}
	}
	return a
}

// recordOf returns the partition and the offset at the end of a position of Kafka,
// <topic>/<partition>/<offset>, and "" for what is none.
func recordOf(position string) (partition string, offset int64) {
	rest, last, _ := cutLast(position)
	_, partition, ok := cutLast(rest)
	offset, err := strconv.ParseInt(last, 10, 64)
	if !ok || err != nil {
		return "", 0
	}
	return partition, offset
}

// cutLast cuts s at its last slash.
func cutLast(s string) (before, after string, ok bool) {
	i := strings.LastIndexByte(s, '/')
	if i < 0 {
		return "", s, false
	}
	return s[:i], s[i+1:], true
}

// waits reports whether the attempt may turn out to be none, which the message waits after
// for what it needs (docs/architecture/07-multi-protocol.md "How a message ends"). Nobody
// waits with the message of a device.
func (m *message) waits() bool { return m.Device == nil }

// held reports whether the settled attempt was none.
func (m *message) held() bool { return m.waits() && m.end.Result() == ingress.Held }

// failed keeps what err, with which the Forwarder of the Route ended, says of the message
// beside its code.
func (m *message) failed(err error) {
	if ce, ok := errors.AsType[*composition.Error](err); ok {
		m.final, m.answer, m.retryAfter = ce.Final, ce.Answer, ce.RetryAfter
	} else if le, ok := errors.AsType[*upstream.LegError](err); ok {
		m.final = le.Final
	}
}

// absorb makes u, what the request's leg returned, the response, and returns its kind. It
// reads the body to its end and keeps nothing of it, so that the connection to the Upstream
// can be used again. No limit but the time of the Route holds for that, and an event stream
// is a body as any other: it takes no share of the long-lived operations. An answer that
// breaks off or does not end in time is none, whatever its status was, and has the code of
// one that a Policy could not read whole.
func (st *state) absorb(ctx context.Context, u *snapshot.UpstreamResponse) executor.ResponseKind {
	x, m := st.x, st.msg
	if u.Generated == nil {
		if (&ingress.Ending{Status: u.Status}).Result() == ingress.Failed {
			m.retryAfter, _ = resilience.ParseRetryAfter(u.Header.Get(headerRetryAfter), st.h.clk.Now())
		}
		// The messages of a stream pass the onChunk Policies of its leg.
		st.run.Whole(ctx, u)
		st.stream = u.Body
	}
	x.SetResponse(u)
	if u.Generated != nil {
		return kindOf(u.Generated.Code)
	}
	err := st.discard()
	if err == nil {
		return executor.ResponseUpstream
	}
	code := st.gateCode(ctx, err)
	if code == "" {
		st.abort = true
		return executor.ResponseGenerated
	}
	x.SetGenerated(st.explained(code, err))
	return kindOf(code)
}

// discard reads the body of the response to its end and closes it, which ends the attempt
// of the leg.
func (st *state) discard() error {
	if st.stream == nil {
		return nil
	}
	st.readyBuffer()
	var err error
	for err == nil {
		_, err = st.stream.Read(st.buf)
	}
	_ = st.stream.Close()
	st.stream = nil
	if errors.Is(err, io.EOF) || errors.Is(err, stream.ErrEnd) {
		return nil
	}
	return err
}

// conclude is commit for the answer to a message: what there is of it is the header section
// that /tap shows. What the Node itself says once the context of the attempt has ended tells
// nothing of the message, since that end may be the reason, so such an attempt has no answer.
func (st *state) conclude(reply *snapshot.Reply) {
	if reply.Generated && st.clientGone() {
		st.abort = true
		return
	}
	st.replaced(st.writeHead(reply, false))
	st.endGateway(st.h.clk.Now())
}

// settle writes down how the attempt ended, with the status and the code of the answer that
// a client would have got. What comes later, such as a fault in onLog, changes nothing of it.
func (m *message) settle(status int, code string) {
	if m.settled {
		return
	}
	m.settled = true
	m.end = ingress.Ending{Status: status, Code: code, Reached: m.taken.Load()}
	switch code {
	case codeGrace, codeDrain:
		// The Node ended the attempt, whatever an Upstream had said.
		return
	case codeStepStatus:
		m.end.Answer = m.answer
	case codeRefused:
		m.end.Final = m.final
	}
	m.end.RetryAfter = m.retryAfter
}

// withdraw takes the place of finish's second half for an attempt that was none, since
// something that the message needs has no room or is away, and no Upstream has the message.
// Every Policy gives back what it took, and neither onLog nor a request metric, the counts of
// a Rollout, the access log, /tap or a trace learns of the attempt
// (docs/architecture/10-observability.md "Naming and label rules"). What the Upstreams and the
// Policies counted stays, since that says why the message waits.
func (st *state) withdraw(ctx context.Context) {
	if st.run != nil {
		st.run.Withdraw(ctx)
	}
	st.spanEnded = true
	if s, ok := st.span.(emit.MessageSpan); ok {
		s.Discard()
	}
}

// sendCopies sends what waits for the mirrors of the Route, which get it once the attempt has
// turned out to be one, and with a timeout of their own from there on
// (docs/architecture/09-traffic-management-and-resilience.md "Mirroring").
func (st *state) sendCopies() {
	switch m := st.msg; {
	case m.copies == nil:
	case m.held():
		m.copies.Drop()
	default:
		m.copies.Send(st.h.clk.Now().Add(st.route.Timeout))
	}
}
