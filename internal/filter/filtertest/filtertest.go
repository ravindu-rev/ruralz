// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

// Package filtertest provides an in-memory filter.Exchange,
// filter.Message, statestore.Store and filter.Replayer for Filter and
// executor unit tests, so Policy packages and the executor are tested
// without the data plane or a State Store driver.
package filtertest

import (
	"context"
	"log/slog"
	"net/http"
	"strconv"
	"sync"
	"time"

	"github.com/ravindu-rev/ruralz/internal/ai/usage"
	"github.com/ravindu-rev/ruralz/internal/expr"
	"github.com/ravindu-rev/ruralz/internal/filter"
	"github.com/ravindu-rev/ruralz/internal/httpfield"
	"github.com/ravindu-rev/ruralz/internal/statestore"
	"github.com/ravindu-rev/ruralz/internal/telemetry/emit"
	"github.com/ravindu-rev/ruralz/internal/testkit/allocs"
)

// Message is an in-memory filter.Message. Set Unavailable to model a
// Phase that is not a body gate.
type Message struct {
	Hdr http.Header
	// Raw is the body; Unavailable makes Body return ErrNotAvailable.
	Raw         []byte
	Unavailable bool
	// DecodedValue and DecodedErr are returned by Decoded.
	DecodedValue expr.Value
	DecodedErr   error
	Query        string
	// PathV is the forwarded path of a request message (Path, SetPath).
	PathV string
	Code  int
	Gen   bool
	// Budget, when non-nil, is charged with the body that SetBody and
	// SetReservedBody set, until the next one takes its place. It is the
	// Exchange's own in a test that counts what a Filter leaves reserved.
	Budget *Budget
	// taken is what the body takes of Budget.
	taken int64
}

var _ filter.Message = (*Message)(nil)

// Header implements filter.Message.
func (m *Message) Header() http.Header {
	if m.Hdr == nil {
		m.Hdr = http.Header{}
	}
	return m.Hdr
}

// Body implements filter.Message.
func (m *Message) Body(context.Context) ([]byte, error) {
	if m.Unavailable {
		return nil, filter.ErrNotAvailable
	}
	return m.Raw, nil
}

// SetBody implements filter.Message.
func (m *Message) SetBody(ctx context.Context, b []byte) error { return m.SetReservedBody(ctx, b, 0) }

// SetReservedBody implements filter.Message: held bytes of Budget are the body's
// from then on, and what b takes beyond them is charged.
func (m *Message) SetReservedBody(_ context.Context, b []byte, held int64) error {
	if m.Budget != nil {
		if more := int64(cap(b)) - held; more > 0 {
			if err := m.Budget.Reserve(more); err != nil {
				return err
			}
			held += more
		}
		m.Budget.Release(m.taken)
		m.taken = held
	}
	m.Raw = b
	m.DecodedValue, m.DecodedErr = nil, nil
	h := m.Header()
	h.Set("Content-Length", strconv.Itoa(len(b)))
	h.Del("Content-Encoding")
	h.Del("Content-Digest")
	h.Del("Repr-Digest")
	h.Del("Digest")
	h.Del("Content-Md5")
	return nil
}

// Decoded implements filter.Message.
func (m *Message) Decoded(context.Context) (expr.Value, error) { return m.DecodedValue, m.DecodedErr }

// RawQuery implements filter.Message.
func (m *Message) RawQuery() string { return m.Query }

// SetRawQuery implements filter.Message.
func (m *Message) SetRawQuery(q string) { m.Query = q }

// EditQuery implements filter.Message.
func (m *Message) EditQuery(edits ...httpfield.QueryEdit) {
	q := httpfield.ParseQuery(m.Query)
	q.Edit(edits...)
	m.Query = q.String()
}

// Path implements filter.Message: PathV.
func (m *Message) Path() string { return m.PathV }

// SetPath implements filter.Message: it sets PathV.
func (m *Message) SetPath(p string) { m.PathV = p }

// Status implements filter.Message.
func (m *Message) Status() int { return m.Code }

// Generated implements filter.Message.
func (m *Message) Generated() bool { return m.Gen }

// Budget models limits.maxBufferedBytes.
type Budget struct {
	mu    sync.Mutex
	Limit int64
	// Reserved is what is reserved now, and Peak the most that was.
	Reserved, Peak int64
	Exhausted      bool
	// Full, when not nil, says for each Reserve of n bytes that the budget has no
	// room, as other requests may fill it at any time.
	Full func(n int64) bool
	// Calls counts the calls of Reserve; those beyond the first After ones are all
	// refused, 0 for none.
	Calls, After int
	// Heap, when set, compares what is reserved with the heap in use each time
	// that more is reserved.
	Heap *allocs.Heap
}

// Reserve charges n bytes; ErrBudget past Limit (Limit 0 is unlimited).
func (b *Budget) Reserve(n int64) error {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.Heap != nil {
		b.Heap.Compare(b.Reserved)
	}
	b.Calls++
	if b.Exhausted || (b.Limit > 0 && b.Reserved+n > b.Limit) || (b.After > 0 && b.Calls > b.After) ||
		(b.Full != nil && b.Full(n)) {
		return filter.ErrBudget
	}
	b.Reserved += n
	b.Peak = max(b.Peak, b.Reserved)
	return nil
}

// Release returns n bytes.
func (b *Budget) Release(n int64) {
	b.mu.Lock()
	b.Reserved -= n
	b.mu.Unlock()
}

// Tee is a completed filter.Tee.
type Tee struct {
	Body     []byte
	Complete bool
	// Stop is what Stopped returns: nil never stops; a test closes its
	// own channel to stop the copy.
	Stop chan struct{}
}

// Result implements filter.Tee.
func (t *Tee) Result() ([]byte, bool) { return t.Body, t.Complete }

// Stopped implements filter.Tee.
func (t *Tee) Stopped() <-chan struct{} { return t.Stop }

// Chunk is an in-memory filter.Chunk of an onChunk call. What a Filter does
// to it is readable after Handle returns.
type Chunk struct {
	// Bytes is the chunk, which Replace replaces; Client is its direction,
	// true for an Upstream's chunk, and Decoded what Value returns until
	// then.
	Bytes   []byte
	Client  bool
	Decoded any
	// Refuse, when not nil, is what Replace fails with.
	Refuse error
	// Replaced is set by a Replace, and Ended by an End, whose first code
	// is Code.
	Replaced, Ended bool
	Code            string
}

var _ filter.Chunk = (*Chunk)(nil)

// Data implements filter.Chunk.
func (c *Chunk) Data() []byte { return c.Bytes }

// ToClient implements filter.Chunk.
func (c *Chunk) ToClient() bool { return c.Client }

// Value implements filter.Chunk.
func (c *Chunk) Value() any { return c.Decoded }

// Replace implements filter.Chunk.
func (c *Chunk) Replace(b []byte) error {
	if c.Refuse != nil {
		return c.Refuse
	}
	c.Bytes, c.Decoded, c.Replaced = append([]byte{}, b...), nil, true
	return nil
}

// End implements filter.Chunk.
func (c *Chunk) End(code string) {
	c.Ended = true
	if c.Code == "" {
		c.Code = code
	}
}

// Exchange is an in-memory filter.Exchange. Zero values are usable;
// recorded effects (identity, rate-limit fields, cache result, annotations,
// replaced response) are readable after Handle returns.
type Exchange struct {
	ID        string
	Start     time.Time
	ListenerV string
	RouteV    *expr.Route
	MethodV   string
	SchemeV   string
	HostV     string
	PathV     string
	ReceivedV filter.Received
	Hdr       http.Header
	SourceV   filter.Source
	TLSV      *filter.ConnTLS
	Msg       filter.Message
	// ProtocolV is what Protocol returns, and ChunkV what Chunk does.
	ProtocolV     any
	ChunkV        *Chunk
	LegV          *filter.Leg
	VarsV         *expr.Vars
	Ident         *filter.Identity
	Budget        Budget
	StateDeadline *statestore.RequestBudget
	TeeV          *Tee
	// TeeLimit records the limit of the last TeeResponse call.
	TeeLimit int64
	// LegStatusV and LegHeaderV are what LegResponse returns.
	LegStatusV int
	LegHeaderV http.Header
	FinalV     filter.Final
	// State is the PolicyState slot; StripeV and RouteMetricsV are returned
	// as is (RouteMetrics falls back to one whose AI handles record nothing
	// and whose others are nil).
	State any
	// Shared is the SharedState slot; Exchanges standing for several
	// legs of one request share one, made on first use.
	Shared        *filter.SharedSlot
	StripeV       emit.Stripe
	RouteMetricsV *emit.RouteMetrics
	// Timer is what Excluder returns: once a test Resets it, its Result tells how
	// much of a time counts as the gateway's.
	Timer emit.GatewayTimer
	// PolicyName names the calling Policy in the Charges it makes.
	PolicyName string
	// InternalFn answers the internal requests of the Filter under test; nil
	// makes Internal unavailable, as in an internal request itself.
	InternalFn func(ctx context.Context, q *filter.InternalRequest) (*filter.InternalResponse, error)

	// Effects recorded by the Filter under test.
	Internals   []filter.InternalRequest
	Replaced    *filter.Response
	RateLimits  []filter.RateLimitField
	CacheResult string
	// Validators has the arguments of each SetValidators call.
	Validators  []Validators
	Usage       []usage.Record
	Annotations map[string]slog.Value
	// Charged is the request's charged-counter record (Charge), made on
	// first use; Exchanges standing for several Policies of one request
	// share one.
	Charged *Charges
}

// Validators are the arguments of one filter.Exchange.SetValidators call.
type Validators struct{ Upstream, Step string }

// Charges is a request's charged-counter record (filter.Exchange.Charge).
type Charges struct {
	// List holds the request's Charges in charge order.
	List []*filter.Charge
}

var _ filter.Exchange = (*Exchange)(nil)

// RequestID implements filter.Exchange.
func (x *Exchange) RequestID() string { return x.ID }

// Now implements filter.Exchange.
func (x *Exchange) Now() time.Time { return x.Start }

// Listener implements filter.Exchange.
func (x *Exchange) Listener() string { return x.ListenerV }

// Route implements filter.Exchange.
func (x *Exchange) Route() *expr.Route { return x.RouteV }

// Method implements filter.Exchange.
func (x *Exchange) Method() string { return x.MethodV }

// Scheme implements filter.Exchange.
func (x *Exchange) Scheme() string { return x.SchemeV }

// Host implements filter.Exchange.
func (x *Exchange) Host() string { return x.HostV }

// Path implements filter.Exchange.
func (x *Exchange) Path() string { return x.PathV }

// Received implements filter.Exchange.
func (x *Exchange) Received() filter.Received { return x.ReceivedV }

// Header implements filter.Exchange.
func (x *Exchange) Header() http.Header {
	if x.Hdr == nil {
		x.Hdr = http.Header{}
	}
	return x.Hdr
}

// Source implements filter.Exchange.
func (x *Exchange) Source() filter.Source { return x.SourceV }

// TLS implements filter.Exchange.
func (x *Exchange) TLS() *filter.ConnTLS { return x.TLSV }

// Message implements filter.Exchange.
func (x *Exchange) Message() filter.Message { return x.Msg }

// Protocol implements filter.Exchange.
func (x *Exchange) Protocol() any { return x.ProtocolV }

// Leg implements filter.Exchange.
func (x *Exchange) Leg() *filter.Leg { return x.LegV }

// Chunk implements filter.Exchange.
func (x *Exchange) Chunk() filter.Chunk {
	if x.ChunkV == nil {
		return nil
	}
	return x.ChunkV
}

// Vars implements filter.Exchange.
func (x *Exchange) Vars() *expr.Vars {
	if x.VarsV == nil {
		x.VarsV = &expr.Vars{}
	}
	return x.VarsV
}

// Identity implements filter.Exchange.
func (x *Exchange) Identity() *filter.Identity { return x.Ident }

// SetIdentity implements filter.Exchange.
func (x *Exchange) SetIdentity(id *filter.Identity) error {
	if x.Ident != nil {
		return filter.ErrSecondBinding
	}
	x.Ident = id
	return nil
}

// StateBudget implements filter.Exchange.
func (x *Exchange) StateBudget() *statestore.RequestBudget { return x.StateDeadline }

// Reserve implements filter.Exchange.
func (x *Exchange) Reserve(n int64) error { return x.Budget.Reserve(n) }

// Release implements filter.Exchange.
func (x *Exchange) Release(n int64) { x.Budget.Release(n) }

// LegResponse implements filter.Exchange.
func (x *Exchange) LegResponse() (int, http.Header) { return x.LegStatusV, x.LegHeaderV }

// TeeResponse implements filter.Exchange; it records limit in TeeLimit and
// returns TeeV as is.
func (x *Exchange) TeeResponse(limit int64) filter.Tee {
	x.TeeLimit = limit
	if x.TeeV == nil {
		return nil
	}
	return x.TeeV
}

// ReplaceResponse implements filter.Exchange.
func (x *Exchange) ReplaceResponse(r *filter.Response) { x.Replaced = r }

// AddRateLimitField implements filter.Exchange.
func (x *Exchange) AddRateLimitField(f filter.RateLimitField) {
	x.RateLimits = append(x.RateLimits, f)
}

// SetCacheResult implements filter.Exchange.
func (x *Exchange) SetCacheResult(result string) { x.CacheResult = result }

// SetValidators implements filter.Exchange.
func (x *Exchange) SetValidators(upstream, step string) {
	x.Validators = append(x.Validators, Validators{Upstream: upstream, Step: step})
}

// AddUsage implements filter.Exchange.
func (x *Exchange) AddUsage(r usage.Record) { x.Usage = append(x.Usage, r) }

// Charge implements filter.Exchange: the record of c in Charged, made for
// PolicyName when the calling Policy is the first to charge c.
func (x *Exchange) Charge(c filter.Counter) (*filter.Charge, bool) {
	if x.Charged == nil {
		x.Charged = &Charges{}
	}
	for _, ch := range x.Charged.List {
		if ch.Counter == c {
			return ch, false
		}
	}
	ch := &filter.Charge{Counter: c, Policy: x.PolicyName}
	x.Charged.List = append(x.Charged.List, ch)
	return ch, true
}

// Annotate implements filter.Exchange.
func (x *Exchange) Annotate(key string, v slog.Value) {
	if x.Annotations == nil {
		x.Annotations = map[string]slog.Value{}
	}
	x.Annotations[key] = v
}

// Final implements filter.Exchange.
func (x *Exchange) Final() filter.Final { return x.FinalV }

// PolicyState implements filter.Exchange; one slot for the Filter under test.
func (x *Exchange) PolicyState() *any { return &x.State }

// SharedState implements filter.Exchange: Shared, made on first use.
func (x *Exchange) SharedState() *filter.SharedSlot {
	if x.Shared == nil {
		x.Shared = new(filter.SharedSlot)
	}
	return x.Shared
}

// Excluder implements filter.Exchange.
func (x *Exchange) Excluder() emit.Excluder { return &x.Timer }

// Stripe implements filter.Exchange.
func (x *Exchange) Stripe() emit.Stripe { return x.StripeV }

// RouteMetrics implements filter.Exchange.
func (x *Exchange) RouteMetrics() *emit.RouteMetrics {
	if x.RouteMetricsV == nil {
		x.RouteMetricsV = &emit.RouteMetrics{Operations: emit.NoopSessionOperations(), AI: emit.NoopRouteAI()}
	}
	return x.RouteMetricsV
}

// Internal implements filter.Exchange: it records q in Internals and answers
// it with InternalFn.
func (x *Exchange) Internal(ctx context.Context, q *filter.InternalRequest) (*filter.InternalResponse, error) {
	if x.InternalFn == nil {
		return nil, filter.ErrNotAvailable
	}
	x.Internals = append(x.Internals, *q)
	return x.InternalFn(ctx, q)
}

// Store is a scriptable statestore.Store that counts round trips. With a
// nil ConsumeFn every call is answered: Done, no error, Allowed, and a
// Token Budget Reserved, so that it settles. It is safe for concurrent
// use.
type Store struct {
	mu sync.Mutex
	// ConsumeFn answers one Consume round trip and returns how many calls
	// it took (at least 1).
	ConsumeFn func(calls []*statestore.Call) int
	// ReadFn answers one Read batch.
	ReadFn func(calls []*statestore.Call)
	// Trips counts Consume and Read round trips; Writes the Write batches.
	Trips, Writes int
	// Written records every post-commit write.
	Written []*statestore.Write
	// Caps are the supported capabilities (default CapScripts).
	Caps statestore.Capability
}

var _ statestore.Store = (*Store)(nil)

// Consume implements statestore.Store.
func (s *Store) Consume(_ context.Context, _ *statestore.RequestBudget, calls []*statestore.Call) int {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.Trips++
	if s.ConsumeFn != nil {
		return max(s.ConsumeFn(calls), 1)
	}
	for _, c := range calls {
		c.Done = true
		c.GCRA.Allowed, c.Quota.Allowed = true, true
		c.GCRA.Denied = -1
		c.Budget.Allowed, c.Budget.Reserved, c.Budget.Denied = true, true, -1
		c.Budget.Offered = time.UnixMilli(1).UTC()
	}
	return len(calls)
}

// Read implements statestore.Store.
func (s *Store) Read(_ context.Context, _ *statestore.RequestBudget, calls []*statestore.Call) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.Trips++
	if s.ReadFn != nil {
		s.ReadFn(calls)
		return
	}
	for _, c := range calls {
		c.Done = true
	}
}

// Write implements statestore.Store.
func (s *Store) Write(_ context.Context, batch []*statestore.Write) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.Writes++
	for _, w := range batch {
		w.Applied = true
		s.Written = append(s.Written, w)
	}
}

// AdmitStoreBytes implements statestore.Store; it always admits.
func (*Store) AdmitStoreBytes(statestore.CacheKey, int) bool { return true }

// Supports implements statestore.Store.
func (s *Store) Supports(c statestore.Capability) bool {
	caps := s.Caps
	if caps == 0 {
		caps = statestore.CapScripts
	}
	return caps&c == c
}

// RoundTrips implements statestore.Store; the fake counts as remote.
func (*Store) RoundTrips() bool { return true }

// ReplayFunc adapts a function to filter.Replayer.
type ReplayFunc func(ctx context.Context, route, upstream, step string, req *http.Request) (resp *http.Response, answered string, err error)

// Replay implements filter.Replayer.
func (f ReplayFunc) Replay(ctx context.Context, route, upstream, step string, req *http.Request) (resp *http.Response, answered string, err error) {
	return f(ctx, route, upstream, step, req)
}
