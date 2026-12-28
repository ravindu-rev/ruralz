// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package guardrail

import (
	"bytes"
	"context"
	"hash/maphash"
	"time"

	"github.com/ravindu-rev/ruralz/internal/ai/dialect"
	"github.com/ravindu-rev/ruralz/internal/ai/modelcall"
	"github.com/ravindu-rev/ruralz/internal/ai/usage"
	"github.com/ravindu-rev/ruralz/internal/filter"
	"github.com/ravindu-rev/ruralz/internal/jsonval"
	"github.com/ravindu-rev/ruralz/internal/phase"
	"github.com/ravindu-rev/ruralz/internal/telemetry/emit"
)

// moderator is a moderation detector: what it asks which provider.
type moderator struct {
	name            string
	provider, model string
	timeout         time.Duration
	// call names the call in the metrics of a Route.
	call emit.AICallID
}

// noCall is the call of a moderator without metrics, which no Route knows.
const noCall emit.AICallID = -1

// moderate asks the provider of each moderation detector about all the texts, in
// one call each and in the order of the config. Without a text there is nothing to
// ask about. Under block the first one that flags the texts settles it.
//
// A call without an answer is an error, at once under failureMode closed. Under
// open the others are asked all the same, since one of them may flag the texts.
func (flt *Filter) moderate(ctx context.Context, p phase.Phase, x filter.Exchange, texts *modelcall.Texts, v *verdict) error {
	var m memory
	defer m.close(x)
	q := question{texts: texts}
	if some, err := q.prepare(x, &m); err != nil || !some {
		return err
	}
	calls := modelcall.Of(x)
	for _, o := range flt.moderators {
		start := flt.clock.Now()
		flagged, err := calls.Moderate(ctx, x, modelcall.Moderation{
			Provider: o.provider, Model: o.model, Timeout: o.timeout, Texts: q.all,
			Settled: func(a *usage.Attempt) {
				m := x.RouteMetrics().AI.Call(o.call)
				m.Duration.Record(x.Stripe(), nanos(flt.clock.Since(start)))
				m.Settle(x.Stripe(), tier(x), a)
			},
		})
		if err != nil {
			if err := flt.lapse(ctx, p, v, err); err != nil {
				return err
			}
			continue
		}
		if flagged {
			v.add(flt.places[o.name])
		}
		if flt.blocks(v) {
			return nil
		}
	}
	return nil
}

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

// question is what the providers are asked about: the texts as whoever reads them
// has them, none of them empty, and without what the answer gives back of its
// request.
type question struct {
	texts *modelcall.Texts
	// buffer is storage for what a JSON text reads as.
	buffer []byte
	// again holds a bit for each text, by its number, that a stream has given
	// before.
	again []uint64
}

// notes returns what noting n texts by their hashes takes in a map, in bytes. Behind the
// hash, where a value of no size stands, a place has as much again.
func notes(n int) int64 {
	const size = 16
	return jsonval.MapSizeOf(int64(n), size) + jsonval.MapSpare(int64(n), size)
}

// prepare reserves what it takes to go through the texts, and reports whether
// there is one to ask about.
func (q *question) prepare(x filter.Exchange, m *memory) (some bool, err error) {
	n, longest, repeats := 0, 0, false
	for t := range q.texts.All() {
		n++
		text := t.Bytes()
		some = some || !t.Echo && len(text) > 0
		repeats = repeats || t.Repeat
		if t.JSON && len(text) > longest && bytes.IndexByte(text, '\\') >= 0 {
			longest = len(text)
		}
	}
	if !some {
		return false, nil
	}
	if err := m.take(x, allocated(longest)); err != nil {
		return false, err
	}
	q.buffer = make([]byte, 0, longest)
	if !repeats {
		return true, nil
	}
	noted := notes(n)
	if err := m.take(x, allocated(8*(n/64+1))+noted); err != nil {
		return false, err
	}
	defer m.give(x, noted)
	q.again = make([]uint64, n/64+1)
	given, seed, at := make(map[uint64]struct{}, n), maphash.MakeSeed(), 0
	for t := range q.texts.All() {
		if !t.Echo {
			sum := maphash.Bytes(seed, t.Bytes())
			if _, ok := given[sum]; ok && t.Repeat {
				q.again[at>>6] |= 1 << (at & 63)
			}
			given[sum] = struct{}{}
		}
		at++
	}
	return true, nil
}

// all yields the texts. Each is valid until the next. A JSON text comes as whoever
// parses it reads it, and in both ways where it has two.
func (q *question) all(yield func([]byte) bool) {
	at := -1
	for t := range q.texts.All() {
		at++
		text := t.Bytes()
		if t.Echo || len(text) == 0 || at>>6 < len(q.again) && q.again[at>>6]>>(at&63)&1 == 1 {
			continue
		}
		if !t.JSON {
			if !yield(text) {
				return
			}
			continue
		}
		var args dialect.Arguments
		for as := dialect.AsWritten; as <= dialect.AsRepaired; as++ {
			reads, _, two := args.Read(q.buffer, text, as, true)
			if !yield(reads) {
				return
			}
			if !two {
				break
			}
		}
	}
}
