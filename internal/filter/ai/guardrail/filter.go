// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package guardrail

import (
	"context"
	"errors"
	"log/slog"
	"slices"
	"strings"

	"github.com/ravindu-rev/ruralz/internal/ai/modelcall"
	"github.com/ravindu-rev/ruralz/internal/ai/usage"
	"github.com/ravindu-rev/ruralz/internal/clock"
	"github.com/ravindu-rev/ruralz/internal/filter"
	"github.com/ravindu-rev/ruralz/internal/filter/ai/guardrail/detect"
	"github.com/ravindu-rev/ruralz/internal/jsonval"
	"github.com/ravindu-rev/ruralz/internal/phase"
	"github.com/ravindu-rev/ruralz/internal/telemetry/catalog"
	"github.com/ravindu-rev/ruralz/internal/telemetry/emit"
	"github.com/ravindu-rev/ruralz/pkg/config/v1alpha1"
)

// Filter is a compiled ai.guardrail Policy. It is immutable after Build and safe
// for concurrent use; what it knows of a stream is a stream in the PolicyState
// slot.
type Filter struct {
	// name is the metadata.name of the Policy.
	name   string
	action v1alpha1.GuardrailAction
	// buffer is streaming: buffer.
	buffer bool
	// allow are the classes of input that go through although no detector reads
	// them.
	allow []v1alpha1.GuardrailInput
	// open is failureMode open.
	open bool
	// set holds the pattern and denyList detectors, of which there are local, and
	// moderators are the moderation ones. These read no events: skip is the decision
	// about an answer that comes in events.
	set        *detect.Set
	local      int
	moderators []moderator
	skip       usage.Guardrail
	// names are those of all detectors in the order of the config, and places where
	// each stands there.
	names  []string
	places map[string]int
	// metrics count the decisions, and clock measures the calls of moderators.
	metrics *emit.PolicyAIMetrics
	clock   clock.Clock
	log     *slog.Logger
}

var _ filter.Finisher = (*Filter)(nil)

// Handle decides about the request in onRequestBody, about an event of a stream
// in onChunk, and about a whole answer in onResponse.
func (flt *Filter) Handle(ctx context.Context, p phase.Phase, x filter.Exchange) filter.Result {
	switch p {
	case phase.OnRequestBody:
		return flt.request(ctx, x)
	case phase.OnChunk:
		return flt.chunk(ctx, x)
	case phase.OnResponse:
		return flt.answer(ctx, x)
	default:
		return filter.Next()
	}
}

// verdict is what the Policy has found in a request, an answer or a stream, and
// what has become of it.
type verdict struct {
	// found holds a bit for each detector that has found something, by its place in
	// the config, and n is how many those are.
	found []uint64
	n     int
	// classes are the classes of input that no detector has read.
	classes []string

	// failed is why the Policy could not look through a part of the message, or of
	// the event at hand, or could not replace what it has found there, although that
	// goes on (Filter.lapse).
	failed error
	// marked says that a marker has taken the place of a match there, or that nothing of
	// its text goes on, and left that a match goes on as it is.
	marked, left bool

	// decided are the actions that are recorded.
	decided []decision
}

// decision is an action of the Policy that is recorded, and named how many detectors the
// record names.
type decision struct {
	action usage.GuardrailAction
	named  int
}

// told returns how many detectors the last record names.
func (v *verdict) told() int {
	n := 0
	for _, d := range v.decided {
		n = max(n, d.named)
	}
	return n
}

// add notes that the detector at the place has found something.
func (v *verdict) add(place int) {
	for len(v.found) <= place>>6 {
		v.found = append(v.found, 0)
	}
	if bit := uint64(1) << (place & 63); v.found[place>>6]&bit == 0 {
		v.found[place>>6] |= bit
		v.n++
	}
}

// findings notes the detectors of found.
func (flt *Filter) findings(v *verdict, found []detect.Finding) {
	for _, f := range found {
		v.add(flt.places[f.Detector])
	}
}

// detectors returns the names of the detectors that have found something, in the
// order of the config.
func (flt *Filter) detectors(v *verdict) []string {
	out := make([]string, 0, v.n)
	for i, name := range flt.names {
		if i>>6 < len(v.found) && v.found[i>>6]>>(i&63)&1 == 1 {
			out = append(out, name)
		}
	}
	return out
}

// blocks reports whether what v holds ends the request, the answer or the stream.
// That is decided, whatever keeps the Policy from the rest of it.
func (flt *Filter) blocks(v *verdict) bool {
	return v.n > 0 && flt.action == v1alpha1.GuardrailActionBlock
}

// lapse returns nil where the message, or the event at hand, goes on although err
// keeps the Policy from looking through a part of it or from replacing what it has
// found there, and err itself where it does not. It goes on under failureMode open,
// but for what is no failure of the Policy: the end of the request, a chunk over its
// limit, and before anything is sent a buffer budget without room.
func (flt *Filter) lapse(ctx context.Context, p phase.Phase, v *verdict, err error) error {
	switch {
	case !flt.open || ctx.Err() != nil || errors.Is(err, filter.ErrTooLarge):
		return err
	case p != phase.OnChunk && errors.Is(err, filter.ErrBudget):
		return err
	case v.failed == nil:
		v.failed = err
	}
	return nil
}

// conclude records what has become of what v holds, in the Phase p, once that is
// certain. on says that the message, or the event at hand, goes on. Under redact a
// match that is still there is then only flagged, and where nothing goes on it is as
// good as blocked.
func (flt *Filter) conclude(ctx context.Context, x filter.Exchange, call *modelcall.Call, p phase.Phase, v *verdict, on bool) {
	switch {
	case v.n == v.told() && len(v.classes) == 0 && !v.marked && !v.left:
		// Nothing has come to it.
	case flt.action != v1alpha1.GuardrailActionRedact:
		flt.decide(ctx, x, call, p, flt.action, v)
	case !on:
		flt.decide(ctx, x, call, p, v1alpha1.GuardrailActionBlock, v)
	default:
		if v.marked || !v.left {
			flt.decide(ctx, x, call, p, v1alpha1.GuardrailActionRedact, v)
		}
		if v.left {
			flt.decide(ctx, x, call, p, v1alpha1.GuardrailActionFlag, v)
		}
	}
}

// decide records that the Policy has done action because of v, in the Phase p:
// every decision about what was found goes through here. An action counts once for a
// request, an answer or a stream, in the usage record of the call and in the metric. A
// stream that goes on after its first finding adds the names of the detectors that find
// something later to the usage record, to its span and to the debug log. None of them
// tells what was found.
func (flt *Filter) decide(ctx context.Context, x filter.Exchange, call *modelcall.Call, p phase.Phase, action v1alpha1.GuardrailAction, v *verdict) {
	done := usage.GuardrailAction(action)
	i := slices.IndexFunc(v.decided, func(d decision) bool { return d.action == done })
	first := i < 0
	if first {
		i = len(v.decided)
		v.decided = append(v.decided, decision{action: done})
	} else if v.decided[i].named == v.n {
		return
	}
	v.decided[i].named = v.n
	names := flt.detectors(v)
	g := usage.Guardrail{Policy: flt.name, Phase: p, Action: done, Detectors: slices.Sorted(slices.Values(names))}
	call.Decide(g)
	if first {
		flt.metrics.Decided(x.Stripe(), g)
	}
	detectors, classes := strings.Join(names, ","), strings.Join(v.classes, ",")
	x.Annotate(catalog.AttrGuardrailAction, slog.StringValue(string(action)))
	if detectors != "" {
		x.Annotate(catalog.AttrGuardrailDetectors, slog.StringValue(detectors))
	}
	if classes != "" {
		x.Annotate(catalog.AttrGuardrailUninspected, slog.StringValue(classes))
	}
	if flt.log.Enabled(ctx, slog.LevelDebug) {
		flt.log.LogAttrs(ctx, slog.LevelDebug, "guardrail decided",
			slog.String(catalog.KeyPolicy, flt.name),
			slog.String(catalog.KeyPhase, p.String()),
			slog.String(catalog.KeyAction, string(action)),
			slog.String(catalog.KeyDetectors, detectors),
			slog.String(catalog.KeyUninspected, classes))
	}
}

// memory is what the Policy has reserved from the budget of a request.
type memory struct {
	// held is all of it, and event what goes back with the next event of a stream.
	held, event int64
}

// take reserves n bytes until close.
func (m *memory) take(x filter.Exchange, n int64) error {
	if n <= 0 {
		return nil
	}
	if err := x.Reserve(n); err != nil {
		return err
	}
	m.held += n
	return nil
}

// lend reserves n bytes for the event at hand, or until close outside of a
// stream.
func (m *memory) lend(x filter.Exchange, n int64) error {
	if err := m.take(x, n); err != nil {
		return err
	}
	m.event += max(n, 0)
	return nil
}

// give gives n bytes back, which nothing refers to any longer.
func (m *memory) give(x filter.Exchange, n int64) {
	if n > 0 {
		m.held -= n
		x.Release(n)
	}
}

// next gives back what the event before took.
func (m *memory) next(x filter.Exchange) {
	m.give(x, m.event)
	m.event = 0
}

// close gives everything back.
func (m *memory) close(x filter.Exchange) {
	m.give(x, m.held)
	m.event = 0
}

// allocated returns what a buffer with room for n bytes takes.
func allocated(n int) int64 { return jsonval.AllocSize(int64(n), false) }

// Values of the span's error.type.
const (
	errTypeDeadline = "deadline"
	errTypeInput    = "input"
	errTypeInternal = "internal"
	errTypeTooLarge = "too_large"
)

// reason is why the Policy cannot decide, with the span's error.type. Its text
// holds nothing of a message.
type reason struct {
	kind string
	err  error
}

// Error returns the text of the cause.
func (r *reason) Error() string { return r.err.Error() }

// Unwrap returns the cause.
func (r *reason) Unwrap() error { return r.err }

// ErrorType returns the span's error.type.
func (r *reason) ErrorType() string { return r.kind }

// Reasons that the Node leaves no room for.
var (
	errNoCall  error = &reason{errTypeInternal, errors.New("the request makes no model call that a Policy of the Route sees")}
	errPassing error = &reason{errTypeInternal, errors.New("the Policy has streaming: buffer, and the answer is not held for it")}
)

// errRedaction is a redaction that would take more memory than its body allows. It
// hides its cause, since the message is not too large itself: that has a code of
// its own.
var errRedaction error = &reason{errTypeTooLarge, errors.New("the redaction takes more memory than the size of the text allows")}

// undecided returns the Result of a Policy that cannot decide because of err. The
// end of the request is no failure of the Policy, so it goes without its code.
// filter.ErrBudget and the like have codes of their own.
func (flt *Filter) undecided(ctx context.Context, err error) filter.Result {
	if end := ctx.Err(); end != nil {
		return filter.Undecided("", &reason{errTypeDeadline, end})
	}
	return filter.Undecided(CodeUndecided, err)
}

// unread returns err, with which a message or an event could not be read, as a
// fault of what it holds, unless it is one that the filter package names.
func unread(err error) error {
	for _, own := range []error{filter.ErrBudget, filter.ErrTooLarge, filter.ErrStreamTimeout, filter.ErrNotAvailable} {
		if errors.Is(err, own) {
			return err
		}
	}
	return &reason{errTypeInput, err}
}

// redaction returns the error of a redaction, which has a code of its own only
// where the budget has no room.
func redaction(err error) error {
	if errors.Is(err, jsonval.ErrTooLarge) || errors.Is(err, filter.ErrTooLarge) {
		return errRedaction
	}
	return err
}
