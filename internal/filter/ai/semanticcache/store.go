// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package semanticcache

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"time"

	"github.com/ravindu-rev/ruralz/internal/ai/dialect"
	"github.com/ravindu-rev/ruralz/internal/ai/modelcall"
	"github.com/ravindu-rev/ruralz/internal/ai/usage"
	"github.com/ravindu-rev/ruralz/internal/filter"
	"github.com/ravindu-rev/ruralz/internal/jsonval"
	"github.com/ravindu-rev/ruralz/internal/phase"
	"github.com/ravindu-rev/ruralz/internal/statestore"
	"github.com/ravindu-rev/ruralz/internal/telemetry/catalog"
	"github.com/ravindu-rev/ruralz/internal/telemetry/emit"
)

// entry is what the cache makes of a miss: the partition, the vector of the question and,
// in the end, the answer. The post-commit queue has it when the request is long gone, so
// it is no part of the state that the next request takes over.
type entry struct {
	store statestore.SemanticStore
	// capped counts a store that a cap of the State Store has stopped.
	capped emit.Counter
	stripe emit.Stripe
}

// newEntry returns the entry of the question that l has found no answer to, which lives
// for ttl.
func newEntry(x filter.Exchange, l *statestore.SemanticLookup, ttl time.Duration) *entry {
	e := &entry{
		store:  statestore.SemanticStore{Key: l.Key, Vector: l.Vector, TTL: ttl},
		capped: x.RouteMetrics().AI.StoreSkipped[emit.AISkipCap], stripe: x.Stripe(),
	}
	e.store.Observer = e
	return e
}

// SemanticStored counts the store where the partition or the principal has as many
// entries, or the principal as many bytes, as it may (statestore.SemanticObserver). One
// that has failed is an error of the State Store, whose metrics count it, and one that
// came too late or after a newer answer has nothing to add.
func (e *entry) SemanticStored(s *statestore.SemanticStore, err *statestore.Error) {
	if err == nil && s.Outcome.AtCap() {
		e.capped.Add(e.stripe, 1)
	}
}

// given is what becomes of an answer that the post-commit queue has taken, beside the
// reasons of emit.AISkip* for one that it has not got.
const given = -1

// store gives the answer of a miss to the post-commit queue, or counts why it does not
// (docs/architecture/06-ai-llm-gateway.md "Answers that the Semantic Cache does not
// keep"). Each miss ends as one of the two.
func (flt *Filter) store(ctx context.Context, x filter.Exchange, st *state) {
	skip, err := flt.give(x, st)
	if skip == given {
		return
	}
	x.RouteMetrics().AI.StoreSkipped[skip].Add(x.Stripe(), 1)
	flt.log.LogAttrs(ctx, slog.LevelDebug, "semantic cache store skipped", flt.about(ctx, catalog.AISemanticCacheSkipReasons()[skip], err)...)
}

// give returns given once the queue has the answer, and else the reason, an AISkip* of
// package emit, with the error behind it, if there is one.
func (flt *Filter) give(x filter.Exchange, st *state) (skip int, err error) {
	calls := modelcall.Of(x)
	call := calls.One()
	if skip = unfit(x, calls, call, st.copy != nil); skip != given {
		return skip, nil
	}
	doc, err := st.copy.Document(x)
	if err == nil {
		// Whoever asks next may want a stream of it.
		f, _ := call.Format()
		f.Stream, f.Array, f.HideUsage = true, false, false
		_, err = f.Replay(doc, replayOptions(calls), func(n int64) error { return st.take(x, n) })
		st.keep(x, vectorSize(len(st.entry.store.Vector)))
	}
	if err == nil {
		// Until the queue has the entry, whose memory it counts by itself.
		err = st.take(x, jsonval.AllocSize(int64(len(doc)), false))
	}
	if err != nil {
		return unmade(err), err
	}
	last := call.Attempts()[len(call.Attempts())-1]
	s := &st.entry.store
	s.Entry.Completion = bytes.Clone(doc)
	if last.Settlement == usage.SettlementReported {
		s.Entry.Usage, s.Entry.Currency, s.Entry.Cost = last.Usage, last.Currency, int64(last.Cost.Micros())
	}
	if s.Received = last.Ended; s.Received.IsZero() {
		s.Received = flt.clock.Now()
	}
	switch {
	case !statestore.AdmitSemantic(flt.entries, s):
		return emit.AISkipMemory, nil
	case !flt.queue.Enqueue(statestore.ClassSemantic, &statestore.Write{Kind: statestore.OpSemanticSet, Timeout: flt.timeout, Semantic: s}):
		return emit.AISkipQueueFull, nil
	default:
		return given, nil
	}
}

// unfit returns why the answer that the client got is none to keep, by how the call and
// the request ended, and given where only the answer itself can still say so. copied says
// that a model has written it.
func unfit(x filter.Exchange, calls *modelcall.Calls, call *modelcall.Call, copied bool) int {
	var last *modelcall.Attempt
	if a := call.Attempts(); len(a) > 0 {
		last = a[len(a)-1]
	}
	final := x.Final()
	// The client got the answer of the last attempt, unless that failed or a Policy has
	// answered in the place of the model, which no code goes with.
	served := last != nil && last.Failure == nil
	own := (served || last == nil) && x.Message().Generated() && final.Code == ""
	switch {
	case blocked(calls, call),
		served && (last.Stop == dialect.StopPolicy || last.Stop == dialect.StopGuardrail),
		!served && call.PolicyRefusal() != nil:
		return emit.AISkipBlocked
	case final.Status == 0:
		return emit.AISkipTruncated
	case own:
		return emit.AISkipBlocked
	case !served, !copied, final.Status/100 != 2, last.Stop == dialect.StopError, last.Stop == dialect.StopOther:
		return emit.AISkipError
	case last.Stop == dialect.StopPause:
		return emit.AISkipTruncated
	default:
		return given
	}
}

// blocked reports whether a guardrail has blocked the answer. On a Route whose calls are
// Rewritten the copy has what the model wrote, so there an answer from which a guardrail
// has taken something is none to keep either.
func blocked(calls *modelcall.Calls, call *modelcall.Call) bool {
	for _, g := range call.Guardrails() {
		if g.Phase != phase.OnRequestBody && (g.Action == usage.GuardrailBlock || g.Action == usage.GuardrailRedact && calls.Rewritten()) {
			return true
		}
	}
	return false
}

// unmade returns the reason why there is no document of an answer, or no stream of the
// document, because of err (modelcall.Copy.Document, dialect.Format.Replay).
func unmade(err error) int {
	switch {
	case errors.Is(err, modelcall.ErrCut):
		return emit.AISkipTruncated
	case errors.Is(err, filter.ErrBudget):
		return emit.AISkipBufferBudget
	case errors.Is(err, jsonval.ErrTooLarge):
		return emit.AISkipSizeLimit
	default:
		return emit.AISkipError
	}
}
