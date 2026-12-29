// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package semanticcache

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"strconv"
	"time"

	"github.com/ravindu-rev/ruralz/internal/ai/dialect"
	"github.com/ravindu-rev/ruralz/internal/ai/modelcall"
	"github.com/ravindu-rev/ruralz/internal/ai/price"
	"github.com/ravindu-rev/ruralz/internal/ai/usage"
	"github.com/ravindu-rev/ruralz/internal/clock"
	"github.com/ravindu-rev/ruralz/internal/expr"
	"github.com/ravindu-rev/ruralz/internal/filter"
	"github.com/ravindu-rev/ruralz/internal/filter/cache/revalidate"
	"github.com/ravindu-rev/ruralz/internal/jsonval"
	"github.com/ravindu-rev/ruralz/internal/phase"
	"github.com/ravindu-rev/ruralz/internal/statestore"
	"github.com/ravindu-rev/ruralz/internal/telemetry/catalog"
	"github.com/ravindu-rev/ruralz/internal/telemetry/emit"
)

// Filter is a compiled ai.semantic-cache Policy. It is immutable after Build and safe
// for concurrent use; what it knows of a request is a pooled state in the PolicyState
// slot.
type Filter struct {
	f *Factory
	// name is the metadata.name of the Policy.
	name string
	// embedding is the call that has a question embedded, all but the question, and
	// call names it in the metrics of a Route.
	embedding modelcall.Embedding
	call      emit.AICallID
	// key is config.key, nil without one, and charge is config.chargeHits.
	key    expr.Program
	charge bool
	// entries and queue are those of stateStore.cache, or of the main State Store where
	// the Gateway has none.
	entries statestore.Store
	queue   statestore.Enqueuer
	timeout time.Duration
	clock   clock.Clock
	log     *slog.Logger
}

var _ filter.Finisher = (*Filter)(nil)

// state is what a request holds of the Policy from onRequestBody to Finish.
type state struct {
	// held is what the Policy has reserved from the budget of the request.
	held int64
	// ttl is how long the AIModel has an entry live, and only says that the client wants
	// no answer but one of the cache (only-if-cached).
	ttl  time.Duration
	only bool
	// lookup is what the State Store is asked, call carries it, and calls is the batch
	// of that one call.
	lookup statestore.SemanticLookup
	call   statestore.Call
	calls  [1]*statestore.Call
	// entry is what the cache makes of a miss once the model has answered, nil for any
	// other request, and copy the answer to it.
	entry *entry
	copy  *modelcall.Copy
}

// take reserves n bytes.
func (st *state) take(x filter.Exchange, n int64) error {
	if err := x.Reserve(n); err != nil {
		return err
	}
	st.held += n
	return nil
}

// keep gives back what is reserved beyond n bytes.
func (st *state) keep(x filter.Exchange, n int64) {
	if n < st.held {
		x.Release(st.held - n)
		st.held = n
	}
}

// peek returns the state of the request, nil for one that the Policy has not looked at.
func peek(x filter.Exchange) *state {
	st, _ := (*x.PolicyState()).(*state)
	return st
}

// Handle answers the request in onRequestBody if the cache can, and has an eye on the
// answer of the model from onResponse on if not. It has nothing to do with a request
// that asks for no answer of a model, such as one for the list of the models or for
// embeddings, and none of these counts.
func (flt *Filter) Handle(ctx context.Context, p phase.Phase, x filter.Exchange) filter.Result {
	calls := modelcall.Of(x)
	call := calls.One()
	if call == nil || call.Endpoint().Operation != dialect.OpGenerate {
		return filter.Next()
	}
	switch p {
	case phase.OnRequestBody:
		return flt.request(ctx, x, calls, call)
	case phase.OnResponse:
		if st := peek(x); st != nil && st.entry != nil && st.copy == nil {
			st.copy = call.Copy(x, statestore.MaxSemanticCompletion)
		}
		return filter.Next()
	default:
		return filter.Next()
	}
}

// Finish gives the answer of a miss to the post-commit queue, and what the Policy holds
// of the request back (filter.Finisher).
func (flt *Filter) Finish(ctx context.Context, x filter.Exchange) {
	st := peek(x)
	if st == nil {
		return
	}
	if st.entry != nil {
		flt.store(ctx, x, st)
	}
	copied, held := st.copy, st.held
	*x.PolicyState() = nil
	*st = state{}
	flt.f.states.Put(st)
	if copied != nil {
		copied.Release(x)
	}
	x.Release(held)
}

// The reasons for which the cache has no part in a request, or an entry that does not
// serve it (docs/architecture/06-ai-llm-gateway.md "Requests that bypass the Semantic
// Cache"): the attribute ruralz.semantic_cache.reason of the span of the Policy
// (docs/architecture/10-observability.md "Span model").
const (
	// reasonModel is an AIModel that keeps no answers, and reasonPrincipal a request of
	// nobody in particular, whose answer would be everybody's.
	reasonModel     = "model"
	reasonPrincipal = "principal"
	// reasonNoStore is a request that the cache is to keep nothing of, and reasonNoCache
	// one that no answer of the cache will do for.
	reasonNoStore = "no_store"
	reasonNoCache = "no_cache"
	// reasonKey is a config.key with a runtime error, and reasonRequest a body that a
	// Policy has made into something else than a request.
	reasonKey     = "key"
	reasonRequest = "request"
	// The next ones are those of dialect.Bypass; reasonLength is also the one of a text
	// that the embedding model finds too long.
	reasonUninspected = "uninspected"
	reasonToolResult  = "tool_result"
	reasonNoText      = "no_text"
	reasonLength      = "length"
	reasonParameter   = "parameter"
	// reasonEmbeddings and reasonLookups are the caps of the Node on each at once, and
	// reasonBufferBudget is limits.maxBufferedBytes.
	reasonEmbeddings   = "embeddings"
	reasonLookups      = "lookups"
	reasonBufferBudget = "buffer_budget"
	// reasonFailure is a provider or a State Store that has not answered, which
	// failureMode decides about, and reasonCanceled the end of the request.
	reasonFailure  = "failure"
	reasonCanceled = "canceled"
	// reasonCost is an entry that says nothing of what config.chargeHits charges, and
	// reasonReplay one that the API of the client has no stream for.
	reasonCost   = "cost"
	reasonReplay = "replay"
)

// verdict is what the cache makes of a request.
type verdict struct {
	result usage.CacheResult
	// body is the answer of a hit.
	body []byte
	// reason is why it is none, "" where the cache has nothing like the question, and
	// err what is behind the reason, if anything is.
	reason string
	err    error
	// failed says that the Policy cannot decide because of err. Its failureMode does then,
	// with code under closed, unless the client takes an answer of the cache only.
	failed bool
	code   string
}

// bypass is the verdict of a request that goes to a model as if there were no cache.
func bypass(reason string, err error) verdict {
	return verdict{result: usage.CacheBypass, reason: reason, err: err}
}

// noRoom is the verdict where limits.maxBufferedBytes has no room for what the cache
// needs. The request itself has all that it takes, so it goes on under either
// failureMode, as it does past the Response Cache.
func noRoom() verdict { return bypass(reasonBufferBudget, nil) }

// undecided is the verdict of a Policy that cannot decide because of err. The end of the
// request is no failure of the Policy, so it goes without its code.
func undecided(ctx context.Context, code string, err error) verdict {
	v := verdict{result: usage.CacheBypass, reason: reasonFailure, err: err, failed: true, code: code}
	if end := ctx.Err(); end != nil {
		v.reason, v.err, v.code = reasonCanceled, &fault{errTypeDeadline, end}, ""
	}
	return v
}

// request answers the request from the cache if it can. Every request that asks a model
// for an answer goes through here once and is counted as one thing.
func (flt *Filter) request(ctx context.Context, x filter.Exchange, calls *modelcall.Calls, call *modelcall.Call) filter.Result {
	st, _ := flt.f.states.Get().(*state)
	*x.PolicyState() = st
	v := flt.look(ctx, x, calls, call, st)
	var hit *modelcall.Hit
	var status string
	kept := int64(0)
	switch v.result {
	case usage.CacheHit:
		e := &st.lookup.Entry
		hit = &modelcall.Hit{Usage: e.Usage, Currency: e.Currency, Cost: price.Micros(e.Cost).Cost(), Charge: flt.charge}
		status = hitStatus(st.ttl - st.lookup.Age)
		kept = jsonval.AllocSize(int64(cap(v.body)), false)
	case usage.CacheMiss:
		st.entry = newEntry(x, &st.lookup, st.ttl)
		kept = vectorSize(len(st.lookup.Vector))
	default:
	}
	// Whatever is still of use has another holder.
	st.lookup, st.call = statestore.SemanticLookup{}, statestore.Call{}
	st.keep(x, kept)
	flt.tell(ctx, x, call, v, hit)
	switch {
	case hit == nil && st.only && !errors.Is(v.err, filter.ErrTooLarge):
		// The client takes no other answer, so failureMode has nothing to decide. A body
		// that is too large for the Node is refused as it is for any client.
		return filter.Deny(http.StatusGatewayTimeout, CodeOnlyIfCached, nil)
	case v.failed:
		return filter.Undecided(v.code, v.err)
	case hit == nil:
		return filter.Next()
	}
	f, _ := call.Format()
	return filter.Reply(&filter.Response{
		Status: http.StatusOK, Header: http.Header{"Content-Type": {f.Framing("").String()}, "Cache-Status": {status}},
		Body: v.body, Cached: true,
	})
}

// hitStatus returns the Cache-Status of an answer that the cache may give for left
// longer (RFC 9211): the member that a hit of the Response Cache has, with the whole
// seconds that are left.
func hitStatus(left time.Duration) string {
	return "ruralz;hit;ttl=" + strconv.FormatInt(int64(left/time.Second), 10)
}

// tell records what the cache has made of the request: in the usage record and the
// access record, in the metrics, on the span of the Policy and in the debug log. None of
// them says anything of the question.
func (flt *Filter) tell(ctx context.Context, x filter.Exchange, call *modelcall.Call, v verdict, hit *modelcall.Hit) {
	result := string(v.result)
	call.Cached(v.result, hit)
	x.SetCacheResult(result)
	x.RouteMetrics().AI.Lookup(x.Stripe(), v.result)
	x.Annotate(catalog.AttrSemanticCacheResult, slog.StringValue(result))
	if v.reason != "" {
		x.Annotate(catalog.AttrSemanticCacheReason, slog.StringValue(v.reason))
	}
	flt.log.LogAttrs(ctx, slog.LevelDebug, "semantic cache decided", flt.about(ctx, v.reason, v.err, slog.String(catalog.KeyResult, result))...)
}

// about returns what the debug log says beside attrs of what has become of a request or of
// an answer: the Policy, the reason and the error behind that, if it has any. It returns
// nothing where that log is off.
func (flt *Filter) about(ctx context.Context, reason string, err error, attrs ...slog.Attr) []slog.Attr {
	if !flt.log.Enabled(ctx, slog.LevelDebug) {
		return nil
	}
	attrs = append(attrs, slog.String(catalog.KeyPolicy, flt.name))
	if reason != "" {
		attrs = append(attrs, slog.String(catalog.KeyReason, reason))
	}
	if err != nil {
		attrs = append(attrs, slog.String(catalog.KeyError, err.Error()))
	}
	return attrs
}

// look asks the cache: it finds the question of the request and the partition that may
// answer it, has a provider embed the question and the State Store search the partition,
// and makes the answer of the entry that is near enough. It leaves the lookup in st, with
// the vector for a miss and the entry for a hit.
func (flt *Filter) look(ctx context.Context, x filter.Exchange, calls *modelcall.Calls, call *modelcall.Call, st *state) verdict {
	take := func(n int64) error { return st.take(x, n) }
	question, v := flt.ask(ctx, x, calls, call, st, take)
	if v.result != "" {
		return v
	}
	l := &st.lookup
	// A request that takes no entry is embedded all the same, so that the answer of the
	// model can be stored, unless no model is to be asked.
	anew := l.MaxAge < time.Millisecond
	if anew {
		if st.only {
			return verdict{result: usage.CacheMiss, reason: reasonNoCache}
		}
		l.MaxAge = st.ttl
	}
	st.call = statestore.Call{Kind: statestore.OpSemanticGet, Timeout: flt.timeout, Semantic: l, Batch: -1}
	// Nobody pays for the vector of a question that the State Store cannot search for.
	if err := statestore.CheckSemantic(ctx, flt.entries, x.StateBudget(), &st.call); err != nil {
		return undecided(ctx, err.Code(), err)
	}
	size := vectorSize(l.Key.Index.Dimensions)
	if take(size) != nil {
		return noRoom()
	}
	if l.Vector, v = flt.embed(ctx, x, calls, question); v.result != "" {
		return v
	}
	// Nobody reads the question again.
	st.keep(x, size)
	if !l.Valid() {
		return undecided(ctx, CodeEmbedding, errNoDirection)
	}
	if anew {
		return verdict{result: usage.CacheMiss, reason: reasonNoCache}
	}
	if take(l.Key.Index.LookupSize()) != nil {
		return noRoom()
	}
	st.calls[0] = &st.call
	flt.entries.Read(ctx, x.StateBudget(), st.calls[:])
	// Of all that the lookup has taken there is the completion left.
	st.keep(x, size+jsonval.AllocSize(int64(cap(l.Entry.Completion)), false))
	switch err := st.call.Err; {
	case l.Capped:
		return bypass(reasonLookups, nil)
	case err != nil:
		return undecided(ctx, err.Code(), err)
	case !l.Found:
		return verdict{result: usage.CacheMiss}
	case flt.charge && calls.Budgeted() && !chargeable(&l.Entry, calls.Currencies()):
		return verdict{result: usage.CacheMiss, reason: reasonCost}
	}
	f, _ := call.Format()
	body, err := f.Replay(l.Entry.Completion, replayOptions(calls), take)
	switch {
	case errors.Is(err, filter.ErrBudget):
		return noRoom()
	case err != nil:
		return verdict{result: usage.CacheMiss, reason: reasonReplay, err: err}
	default:
		return verdict{result: usage.CacheHit, body: body}
	}
}

// ask finds the question of the request, and fills the lookup of st with the partition of
// the cache that may answer it and with what the AIModel and the Cache-Control of the
// request ask of an answer. A verdict with a result says that there is no question.
func (flt *Filter) ask(ctx context.Context, x filter.Exchange, calls *modelcall.Calls, call *modelcall.Call, st *state, take dialect.Memory) (question string, v verdict) {
	model, id := call.Model(), x.Identity()
	wants := revalidate.Parse(x.Header())
	st.only = wants.OnlyIfCached
	if model == nil {
		return "", bypass(reasonModel, nil)
	}
	similarity, ttl, ok := modelcall.Semantic(model.Spec)
	switch {
	case !ok:
		return "", bypass(reasonModel, nil)
	case id == nil || id.Principal == "":
		return "", bypass(reasonPrincipal, nil)
	case wants.NoStore:
		return "", bypass(reasonNoStore, nil)
	}
	p := partition{route: x.Route().Name, surface: call.Upstream().Surface, guards: calls.Guards()}
	p.output, p.capped = call.Output()
	if flt.key != nil {
		value, err := flt.key.EvalString(x.Vars())
		if err != nil {
			return "", bypass(reasonKey, err)
		}
		p.key, p.keyed = statestore.DigestOf(value), true
	}
	r, err := call.Request(ctx, x)
	if err != nil {
		return "", unread(ctx, err)
	}
	q, err := r.Decoded.Question(x.Header(), MaxText, take)
	if err != nil {
		return "", unasked(err)
	}
	p.rest = q.Rest
	l := &st.lookup
	l.Key = statestore.SemanticKey{
		Index: statestore.SemanticIndex{
			AIModel: model.Name, Provider: flt.embedding.Provider, Model: flt.embedding.Model, Dimensions: int(flt.embedding.Dimensions),
		},
		Principal: statestore.DigestOf(id.Principal), Partition: p.digest(),
	}
	st.ttl = ttl
	l.MinSimilarity, l.MaxAge = similarity, oldest(ttl, &wants)
	return q.Text, verdict{}
}

// oldest returns how old an entry may be that answers a request with the directives d,
// where entries live for ttl: the rules of the Response Cache
// (docs/architecture/09-traffic-management-and-resilience.md "Response caching"). It is 0
// or less where no entry will do. max-stale changes nothing, since no entry is served past
// its ttl.
func oldest(ttl time.Duration, d *revalidate.Directives) time.Duration {
	if d.Revalidates() {
		return 0
	}
	age := ttl
	if d.MinFresh.Valid {
		age -= d.MinFresh.Value
	}
	if d.MaxAge.Valid {
		age = min(age, d.MaxAge.Value)
	}
	return age
}

// unread is the verdict of a request that cannot be read because of err. One that an
// earlier Policy has made into no request goes on, since the Node refuses it as soon as
// it is sent to a model, and says what is wrong with it.
func unread(ctx context.Context, err error) verdict {
	switch {
	case errors.Is(err, filter.ErrBudget):
		return noRoom()
	case ctx.Err() != nil, errors.Is(err, filter.ErrTooLarge), errors.Is(err, filter.ErrStreamTimeout), errors.Is(err, filter.ErrNotAvailable):
		return undecided(ctx, "", err)
	default:
		return bypass(reasonRequest, err)
	}
}

// unasked is the verdict of a request without a question because of err
// (dialect.Request.Question).
func unasked(err error) verdict {
	var why dialect.Bypass
	if !errors.As(err, &why) {
		return noRoom()
	}
	switch why {
	case dialect.BypassUninspected:
		return bypass(reasonUninspected, nil)
	case dialect.BypassToolResult:
		return bypass(reasonToolResult, nil)
	case dialect.BypassTooLong:
		return bypass(reasonLength, nil)
	case dialect.BypassOffGrid:
		return bypass(reasonParameter, nil)
	case dialect.BypassNoText:
		return bypass(reasonNoText, nil)
	default:
		return bypass(reasonRequest, err)
	}
}

// embed has the provider embed the question, as one of the embedding calls that the
// Node makes at once, and counts what that has cost. A verdict with a result says that
// there is no vector.
func (flt *Filter) embed(ctx context.Context, x filter.Exchange, calls *modelcall.Calls, question string) ([]float32, verdict) {
	if !flt.f.enter() {
		return nil, bypass(reasonEmbeddings, nil)
	}
	defer flt.f.leave()
	e, start := flt.embedding, flt.clock.Now()
	e.Texts = []string{question}
	e.Settled = func(a *usage.Attempt) {
		m := x.RouteMetrics().AI.Call(flt.call)
		m.Duration.Record(x.Stripe(), nanos(flt.clock.Since(start)))
		m.Settle(x.Stripe(), tier(x), a)
	}
	vectors, err := calls.Embed(ctx, x, e)
	switch {
	case err == nil:
		return vectors[0], verdict{}
	case errors.Is(err, filter.ErrBudget):
		return nil, noRoom()
	case errors.Is(err, modelcall.ErrTooLong):
		return nil, bypass(reasonLength, err)
	default:
		return nil, undecided(ctx, CodeEmbedding, err)
	}
}

// chargeable reports whether e says what a Token Budget is charged for it under
// config.chargeHits: its tokens, and its cost in each of the currencies in which the
// request has reserved.
func chargeable(e *statestore.SemanticEntry, currencies []string) bool {
	for _, c := range currencies {
		if e.Currency != c {
			return false
		}
	}
	return e.Usage.Tokens() > 0
}

// replayOptions bounds the replay of a completion on a Route with the calls.
func replayOptions(calls *modelcall.Calls) dialect.ReplayOptions {
	return dialect.ReplayOptions{MaxEvent: int(calls.Limits().Chunk), MaxCost: maxReplay}
}

// vectorSize returns what a vector of n values takes in memory.
func vectorSize(n int) int64 { return jsonval.AllocSize(4*int64(n), false) }

// nanos returns d as a histogram of durations takes it.
func nanos(d time.Duration) uint64 {
	if d <= 0 {
		return 0
	}
	return uint64(d.Nanoseconds()) //nolint:gosec // G115: d is positive, checked above.
}

// tier returns the index of the Tier of the Consumer, and 0 without one.
func tier(x filter.Exchange) int {
	if id := x.Identity(); id != nil && id.Consumer != nil {
		return id.Consumer.TierIndex
	}
	return 0
}

// errTypeDeadline is the error.type that a span gives the end of a request.
const errTypeDeadline = "deadline"

// fault is why the Policy cannot decide, with the error.type of its span.
type fault struct {
	kind string
	err  error
}

// Error returns the text of the cause.
func (f *fault) Error() string { return f.err.Error() }

// Unwrap returns the cause.
func (f *fault) Unwrap() error { return f.err }

// ErrorType returns the error.type of the span.
func (f *fault) ErrorType() string { return f.kind }

// errNoDirection is a vector of zeros, which is near to nothing.
var errNoDirection = errors.New("ai.semantic-cache: the provider has embedded the question as a vector without a direction")
