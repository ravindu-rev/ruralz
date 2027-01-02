// Copyright 2027 Revington
// SPDX-License-Identifier: Apache-2.0

package handler

import (
	"context"
	"errors"
	"net/http"
	"strconv"
	"time"

	"github.com/ravindu-rev/ruralz/internal/expr"
	"github.com/ravindu-rev/ruralz/internal/gateway/ingress"
	"github.com/ravindu-rev/ruralz/internal/gateway/messaging"
	"github.com/ravindu-rev/ruralz/internal/gateway/snapshot"
	"github.com/ravindu-rev/ruralz/internal/gateway/upstream"
	"github.com/ravindu-rev/ruralz/internal/routematch"
	"github.com/ravindu-rev/ruralz/pkg/config/v1alpha1"
)

var _ ingress.Letters = (*Handler)(nil)

// Send implements ingress.Letters (docs/architecture/07-multi-protocol.md "How a message
// ends"). A dead letter is no request: it has neither an in-flight unit nor a span or an
// access record, and counts in the metrics of its Upstream alone.
func (h *Handler) Send(ctx context.Context, l *ingress.Letter) ingress.LetterEnding {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	rec := snapshot.PinnedRequest{Cancel: cancel}
	stripe := h.snaps.ConnStripe()
	superseded := ingress.LetterEnding{Result: ingress.LetterSuperseded}
	snap := h.snaps.Pin(stripe, &rec)
	if snap == nil {
		return superseded
	}
	defer h.snaps.Unpin(snap, stripe, &rec)
	src := snap.EventSources[l.Listener]
	if src == nil || src.OnPoison != v1alpha1.EventPoisonActionDeadLetter || !l.Fits(snap) {
		return superseded
	}
	letter := &snapshot.Letter{
		Message: &messaging.Message{
			Key: l.Key, Value: l.Value, Null: l.Value == nil && src.Protocol == v1alpha1.UpstreamProtocolKafka, Headers: l.Headers, ID: l.ID(),
		},
		ContentType: l.ContentType, Notes: notesOf(l), Vars: letterVars(snap, l, h.clk.Now(), h.pool.Region()), Hold: l.Hold, Stripe: stripe,
	}
	if src.Returns {
		letter.Read = src.Topics
	}
	if l.Take != nil {
		letter.Take = func(protocol v1alpha1.UpstreamProtocol, m *messaging.Message) {
			l.Take(&ingress.Taken{Upstream: src.DeadLetters, Protocol: protocol, Message: m})
		}
	}
	final, err := snap.Letters.PublishLetter(ctx, src.DeadLetters, letter)
	if err == nil {
		return ingress.LetterEnding{Result: ingress.LetterSent}
	}
	end := ingress.LetterEnding{Result: ingress.LetterHeld, Upstream: src.DeadLetters, Err: err}
	if final {
		end.Result = ingress.LetterRefused
	}
	if leg, ok := errors.AsType[*upstream.LegError](err); ok {
		end.Kind, end.Detail = leg.Kind, leg.Detail
	}
	return end
}

// notesOf returns the headers that say what became of the message of l, but for those that
// have nothing to say.
func notesOf(l *ingress.Letter) []messaging.Header {
	notes := []messaging.Header{
		{Name: "ruralz-dead-letter-source", Value: l.Listener},
		{Name: "ruralz-dead-letter-topic", Value: l.Topic},
		{Name: "ruralz-dead-letter-attempts", Value: strconv.Itoa(l.Attempt)},
	}
	if l.Position != "" {
		notes = append(notes, messaging.Header{Name: "ruralz-dead-letter-position", Value: l.Position})
	}
	if l.Ending.Code != "" {
		notes = append(notes, messaging.Header{Name: "ruralz-dead-letter-code", Value: l.Ending.Code})
	}
	if l.Ending.Status != 0 {
		notes = append(notes, messaging.Header{Name: "ruralz-dead-letter-status", Value: strconv.Itoa(l.Ending.Status)})
	}
	return notes
}

// letterVars returns what the expressions of the Upstream of a dead letter read: the
// request of the message as it came, whatever a Policy made of it, on the Route that snap
// has for it. Without one the route has no name and request.pathParams are empty.
//
// The message may have more of everything than a request can, and be poison for that. An
// expression that is cheap for every request runs without a count of what it costs
// (internal/cel "Cost"), so neither those of the Upstream nor match.when of a Route ever
// read more than the header block of a request may hold: the path first and then the
// fields, without what does not fit. A message has no Route where its path alone does not
// fit, or where no path can have its topic.
func letterVars(snap *snapshot.Snapshot, l *ingress.Letter, now time.Time, region string) *expr.Vars {
	q := &expr.Request{Method: http.MethodPost, Scheme: l.Scheme}
	room := headerLimit(snap) - targetSize(q.Method, q.Scheme, q.Host, 0)
	path, code := messagePath(l.Topic, routematch.LevelSeparator(v1alpha1.UpstreamProtocol(l.Scheme)))
	if int64(len(path)) <= room {
		q.Path = path
	}
	q.Header, _ = messageFields(l.Arrival, room-int64(len(q.Path)), MaxFieldLines)
	v := &expr.Vars{Request: q, Source: &expr.Source{}, Route: &expr.Route{}, Region: region, Now: now.UTC()}
	r := snap.Routers[l.Listener]
	if r == nil || q.Path == "" || code != "" {
		return v
	}
	res := r.Match(&snapshot.MatchRequest{Path: q.Path, Method: q.Method, Header: q.Header, Vars: v}, nil)
	if q.PathParams = res.Params; res.Err == nil && res.Route >= 0 && int(res.Route) < len(snap.Routes) {
		v.Route = snap.Routes[res.Route].View
	}
	return v
}
