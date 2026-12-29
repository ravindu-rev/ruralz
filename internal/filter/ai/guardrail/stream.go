// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package guardrail

import (
	"context"
	"errors"

	"github.com/ravindu-rev/ruralz/internal/ai/dialect"
	"github.com/ravindu-rev/ruralz/internal/ai/modelcall"
	"github.com/ravindu-rev/ruralz/internal/filter"
	"github.com/ravindu-rev/ruralz/internal/filter/ai/guardrail/detect"
	"github.com/ravindu-rev/ruralz/internal/jsonval"
	"github.com/ravindu-rev/ruralz/internal/phase"
	"github.com/ravindu-rev/ruralz/pkg/config/v1alpha1"
)

// codeBudget ends a stream of which the Policy holds text that it can no longer
// give out, since the buffer budget has no room.
const codeBudget = "RZ-RT-004"

// stream is what the Policy knows of one streamed answer, from its first event to
// Finish. It belongs to the goroutine of the stream.
type stream struct {
	flt *Filter
	memory
	// whole looks through the texts that do not come in pieces.
	whole finder
	view  view
	// runs are the texts that are arriving, touched those that the event at hand
	// has a piece of, and spare a few that have ended, for the next ones.
	runs           map[dialect.Run]*run
	touched, spare []*run
	// v is what the detectors have found so far.
	v verdict
	// most is how much of a signed text may wait, as a JSON string.
	most int
}

// maxSpare is how many runs that have ended a stream keeps for others. Most have
// one text open at a time.
const maxSpare = 4

// signedShare is which part of limits.maxChunkBytes the text may have that waits of a
// signed one: it goes on in one chunk with the event behind it, such as that with its
// signature, which is often the longer of the two.
const signedShare = 4

// run is one text of an answer that arrives in pieces.
type run struct {
	key dialect.Run
	// written looks through the text, and repaired from the first byte on that JSON
	// does not have, where it reads in two ways. written is nil as long as the
	// budget has no room for it.
	written, repaired *detect.Stream
	// cost is what is reserved for each of the two, and noted how many of the
	// detectors of each are in the verdict.
	cost  int64
	noted [2]int
	// store is storage for what waits, all of it reserved.
	store []byte
	// now is how far the run has gone on, and was how far before the event at hand.
	now, was progress
	// touched says that the event at hand has a piece of the run, and last that it
	// has the last one.
	touched, last bool
}

// progress is how far a run has gone on to the client.
type progress struct {
	// args is the text up to there, for a run of JSON.
	args dialect.Arguments
	// marked says that it ends with a marker.
	marked bool
	// rest is the text behind it, in the store: what may still become part of a
	// match. Under flag, which holds nothing back, it is an escape sequence whose
	// end has not arrived.
	rest []byte
	// fate is how the text goes on. Where it does as a whole all of it is in rest, of
	// which passed bytes are those that the detectors have let go, and size is its length
	// as a JSON string.
	fate         fate
	passed, size int
}

// fate is how a run goes on.
type fate uint8

const (
	// fateOpen is that of most: as it arrives, with a marker in the place of a match.
	fateOpen fate = iota
	// fateWhole is that of a signed text under redact, which nobody may change but to
	// empty it (modelcall.Text.Signed), as long as nothing is found in it: all of it
	// waits, and goes on at its end.
	fateWhole
	// fateEmptied is that of such a text once something is found in it: nothing of it
	// goes on.
	fateEmptied
)

// chunk decides about an event of a stream, in onChunk. What the detectors find in
// a stream that streaming: buffer holds, onResponse decides about.
func (flt *Filter) chunk(ctx context.Context, x filter.Exchange) filter.Result {
	if flt.buffer {
		return flt.released(ctx, x)
	}
	calls := modelcall.Of(x)
	call := calls.One()
	if call == nil {
		return flt.undecided(ctx, errNoCall)
	}
	st, _ := (*x.PolicyState()).(*stream)
	if st == nil {
		st = &stream{flt: flt, runs: map[dialect.Run]*run{}, most: int(calls.Limits().Chunk / signedShare)}
		st.whole = finder{flt: flt, memory: &st.memory, phase: phase.OnChunk}
		*x.PolicyState() = st
		if len(flt.moderators) > 0 && call.Passing() {
			// The answer goes to the client without a look of the moderation detectors.
			call.Decide(flt.skip)
			flt.metrics.Decided(x.Stripe(), flt.skip)
		}
	}
	if st.settled() {
		return filter.Next()
	}
	st.next(x)
	err := st.handle(ctx, x)
	flt.conclude(ctx, x, call, phase.OnChunk, &st.v, err == nil)
	switch {
	case flt.blocks(&st.v):
		return end(x, CodeBlocked, filter.Next())
	case err != nil:
		return st.over(ctx, x, err)
	}
	if st.settled() {
		st.drop(x)
	}
	if st.v.failed != nil {
		r := flt.undecided(ctx, st.v.failed)
		r.Passed = true
		return r
	}
	return filter.Next()
}

// released decides about an event under streaming: buffer. Those of a stream that the
// Node has held go out behind onResponse, which has decided about the text, and have
// none for a Policy any more. One with a text is of a stream that passes by, and no
// detector reads it.
func (flt *Filter) released(ctx context.Context, x filter.Exchange) filter.Result {
	c, err := modelcall.ChunkOf(x)
	if err != nil {
		return flt.undecided(ctx, unread(err))
	}
	for range c.Texts().All() {
		return flt.undecided(ctx, errPassing)
	}
	return filter.Next()
}

// Finish lets go of the stream (filter.Finisher).
func (flt *Filter) Finish(_ context.Context, x filter.Exchange) {
	if st, _ := (*x.PolicyState()).(*stream); st != nil {
		*x.PolicyState() = nil
		st.drop(x)
	}
}

// settled reports that nothing more can be found: without a detector that reads events,
// and under flag, which leaves the text alone, once every one has found something.
func (st *stream) settled() bool {
	return st.flt.local == 0 || st.flt.action == v1alpha1.GuardrailActionFlag && st.v.n == st.flt.local
}

// drop lets go of the texts, and gives back what they took.
func (st *stream) drop(x filter.Exchange) {
	st.runs, st.touched, st.spare = nil, nil, nil
	st.whole, st.view = finder{}, view{}
	st.close(x)
}

// end takes the event at hand out, and ends the stream with the code.
func end(x filter.Exchange, code string, r filter.Result) filter.Result {
	c := x.Chunk()
	c.End(code)
	if err := c.Replace(nil); err != nil {
		return filter.Result{Outcome: filter.CannotDecide, Code: code, Err: err, Passed: true}
	}
	return r
}

// handle looks through the event at hand, and puts what may go on of it in its
// place. An error says that the stream ends there.
//
// Under failureMode open a text goes on as the Policy got it, behind what the Policy
// holds of its run, where the Policy cannot look through it or cannot replace what
// it has found there, and all of the event does where the event itself cannot be
// changed. The client misses nothing: where what is held cannot go out, that is an
// error.
func (st *stream) handle(ctx context.Context, x filter.Exchange) error {
	v := &st.v
	v.failed, v.marked, v.left = nil, false, false
	c, err := modelcall.ChunkOf(x)
	if err != nil {
		if err = st.lapse(ctx, unread(err)); err == nil && st.holding() {
			// Nobody knows where it would go.
			err = v.failed
		}
		return err
	}
	texts := c.Texts()
	defer texts.Drop()
	if err := st.read(ctx, x, texts); err != nil {
		return err
	}
	if err := texts.Apply(ctx, x); err != nil {
		if errors.Is(err, jsonval.ErrTooLarge) {
			err = errRedaction
		}
		if err = st.lapse(ctx, err); err != nil {
			return err
		}
		v.marked, v.left = false, v.left || v.marked
		if err := st.pass(ctx, x, c); err != nil {
			return err
		}
	}
	st.commit(x)
	return nil
}

// lapse is Filter.lapse for the event at hand.
func (st *stream) lapse(ctx context.Context, err error) error {
	return st.flt.lapse(ctx, phase.OnChunk, &st.v, err)
}

// over returns the Result for the event at hand, with which the stream ends because
// of err. Under failureMode closed that is what the executor does. Under open the
// Policy itself does it: it holds text that it cannot give out, and nobody would know
// that it is missing.
func (st *stream) over(ctx context.Context, x filter.Exchange, err error) filter.Result {
	r := st.flt.undecided(ctx, err)
	if !st.flt.open || ctx.Err() != nil || errors.Is(err, filter.ErrTooLarge) {
		return r
	}
	r.Passed = true
	if errors.Is(err, filter.ErrBudget) {
		return end(x, codeBudget, r)
	}
	return end(x, CodeUndecided, r)
}

// read looks through the texts of an event, and gives each what may go on of it.
// Nothing of that lasts before commit. The first finding under action block ends it
// with detect.ErrBlocked, whatever keeps the Policy from the rest of the event.
func (st *stream) read(ctx context.Context, x filter.Exchange, texts *modelcall.Texts) error {
	for t := range texts.All() {
		var err error
		if t.Piece {
			err = st.piece(ctx, x, t)
		} else {
			err = st.whole.text(ctx, x, t, &st.v)
		}
		if st.flt.blocks(&st.v) {
			return detect.ErrBlocked
		}
		if err != nil {
			return err
		}
	}
	return nil
}

// piece looks through the next piece of a run. Where that cannot be done it goes on
// as it is, or the error says why the event does not (Filter.lapse).
func (st *stream) piece(ctx context.Context, x filter.Exchange, t *modelcall.Text) error {
	r := st.run(t)
	if r == nil {
		return nil
	}
	args, marked := r.now.args, r.now.marked
	var err error
	if r.now.fate == fateOpen {
		err = st.look(ctx, x, r, t)
	} else {
		err = st.hold(ctx, x, r, t)
	}
	if err == nil || st.flt.blocks(&st.v) {
		return err
	}
	if err := st.lapse(ctx, err); err != nil {
		return err
	}
	r.now.args, r.now.marked = args, marked
	return st.let(x, r, t)
}

// holds reports an action under which text waits.
func (st *stream) holds() bool { return st.flt.action != v1alpha1.GuardrailActionFlag }

// run returns the run that t is a piece of. It is nil for one that has no text.
func (st *stream) run(t *modelcall.Text) *run {
	r := st.runs[t.Run]
	if r == nil {
		if len(t.Bytes()) == 0 {
			return nil
		}
		if n := len(st.spare); n > 0 {
			r, st.spare = st.spare[n-1], st.spare[:n-1]
		} else {
			r = new(run)
		}
		r.key = t.Run
		if t.Signed() && st.flt.action == v1alpha1.GuardrailActionRedact {
			r.now.fate = fateWhole
		}
		st.runs[t.Run] = r
	}
	if !r.touched {
		r.touched = true
		if n := len(r.now.rest); n == 0 || &r.now.rest[0] != &r.store[:1][0] {
			// What the event before got out of the store is gone.
			r.now.rest = append(r.store[:0], r.now.rest...)
		}
		r.was = r.now
		st.touched = append(st.touched, r)
	}
	r.last = r.last || t.Last
	return r
}

// look has the detectors look through what waits of the run and its next piece t,
// and gives t what may go on of that.
func (st *stream) look(ctx context.Context, x filter.Exchange, r *run, t *modelcall.Text) error {
	text := t.Bytes()
	if len(r.now.rest) > 0 {
		var err error
		if text, err = st.keep(x, r, text); err != nil {
			return err
		}
	}
	if err := st.detectors(x, r, len(text)); err != nil {
		return err
	}
	n, short, err := st.search(ctx, x, r, t, text, false)
	if err != nil {
		return err
	}
	if short == nil {
		short = st.wait(x, r, t, text, n)
	}
	if short != nil {
		if err := st.lapse(ctx, short); err != nil {
			return err
		}
	}
	if short != nil && n < len(text) {
		// Without the room that it takes to wait, nothing does.
		if n, _, err = st.search(ctx, x, r, t, text, true); err != nil {
			return err
		}
	}
	with, ends, err := st.mask(x, r, t, text[:n])
	if err != nil {
		st.v.left = true
		return err
	}
	st.goOn(r, t, text, n, with, ends)
	return nil
}

// hold is look for a signed text of which nothing has gone on. With its last piece all of
// it goes on as it is, or once something is found in it none does. One that gets longer
// than what may wait goes on from there as any other text does.
func (st *stream) hold(ctx context.Context, x filter.Exchange, r *run, t *modelcall.Text) error {
	text, now := t.Bytes(), r.now
	now.size += jsonval.EscapedLen(text)
	if len(now.rest) > 0 || !t.Last {
		var err error
		if text, err = st.keep(x, r, text); err != nil {
			return err
		}
	}
	if err := st.detectors(x, r, len(text)-now.passed); err != nil {
		return err
	}
	n, err := r.written.Read(ctx, text[now.passed:], t.Last)
	if st.note(r.written, &r.noted[0]); err != nil {
		return err
	}
	n += now.passed
	switch {
	case now.fate == fateEmptied, r.marks(), r.owes():
		st.v.marked = true
		t.Set(nil)
		r.now = progress{fate: fateEmptied, rest: text[n:]}
	case t.Last:
		t.Set(text)
		r.now = progress{}
	case now.size > st.most:
		t.Set(text[:n:n])
		r.now = progress{rest: text[n:]}
	default:
		t.Set(nil)
		now.rest, now.passed = text, n
		r.now = now
	}
	return nil
}

// keep puts text behind what waits of the run, and returns all of it, in the store.
func (st *stream) keep(x filter.Exchange, r *run, text []byte) ([]byte, error) {
	if err := st.grow(x, r, len(text)); err != nil {
		return nil, err
	}
	return append(r.now.rest, text...), nil
}

// grow makes room in the store for n bytes behind what waits of the run. It leaves
// alone what the store has held before in the same event, which texts of the event
// may have.
func (st *stream) grow(x filter.Exchange, r *run, n int) error {
	n += len(r.now.rest)
	if n <= cap(r.now.rest) {
		return nil
	}
	spare := spareRoom
	if r.now.fate == fateWhole {
		spare = max(spare, st.most)
	}
	size := room(cap(r.store), n, spare)
	if err := st.take(x, allocated(size)); err != nil {
		return err
	}
	// The old store goes back with the next event.
	st.event += allocated(cap(r.store))
	r.store = make([]byte, 0, size)
	r.now.rest = append(r.store, r.now.rest...)
	return nil
}

// detectors gives the run its detectors, and reserves what they take for a text of
// n bytes.
func (st *stream) detectors(x filter.Exchange, r *run, n int) error {
	cost, each := st.flt.set.Cost(n), int64(1)
	if r.repaired != nil {
		each = 2
	}
	if err := st.take(x, each*(cost-r.cost)); err != nil {
		return err
	}
	if r.cost = max(r.cost, cost); r.written == nil {
		r.written = st.flt.set.Stream()
	}
	return nil
}

// note adds what s has found to the verdict, of which noted detectors are there.
func (st *stream) note(s *detect.Stream, noted *int) {
	if n := s.Found(); n > *noted {
		*noted = n
		st.flt.findings(&st.v, s.Findings())
	}
}

// search has the detectors of the run read text, which is what waits of it and its
// next piece t, and returns how many bytes of that may go on.
//
// A JSON text they read as whoever parses it does. Once it has a byte that JSON does
// not have it reads in two ways, and what may go on may in both. short is the error
// of one that is read as it is written alone, since the budget has no room for the
// detectors of the other way.
//
// again says that text is that of the call before, which ends there for them: they
// settle all of it, so nothing of it waits.
func (st *stream) search(ctx context.Context, x filter.Exchange, r *run, t *modelcall.Text, text []byte, again bool) (n int, short, err error) {
	if again {
		if !st.holds() {
			return len(text), nil, nil
		}
		r.written.Keep(0)
		if r.repaired != nil {
			r.repaired.Keep(0)
		}
	}
	last := t.Last || again
	if !t.JSON {
		n, err = r.written.Read(ctx, text, last)
		st.note(r.written, &r.noted[0])
		return n, nil, err
	}
	args := &r.now.args
	reads, arrived, two, err := st.view.read(&st.memory, x, args, text, dialect.AsWritten, last)
	if err != nil {
		return 0, nil, err
	}
	if two && r.repaired == nil && !again {
		if short = st.take(x, r.cost); short == nil {
			r.repaired, r.noted[1] = r.written.Fork(), r.noted[0]
		}
	}
	n, err = r.written.Read(ctx, reads, last)
	if st.note(r.written, &r.noted[0]); err != nil {
		return 0, nil, err
	}
	n = placeOf(args, text, dialect.AsWritten, n)
	if r.repaired != nil {
		if reads, _, _, err = st.view.read(&st.memory, x, args, text, dialect.AsRepaired, last); err != nil {
			return 0, nil, err
		}
		other, err := r.repaired.Read(ctx, reads, last)
		if st.note(r.repaired, &r.noted[1]); err != nil {
			return 0, nil, err
		}
		if st.holds() {
			var written, repaired int
			n, repaired = args.Cut(text, dialect.AsRepaired, min(n, placeOf(args, text, dialect.AsRepaired, other)))
			_, written = args.Cut(text, dialect.AsWritten, n)
			r.written.Keep(written)
			r.repaired.Keep(repaired)
		}
	}
	if !st.holds() {
		// All of it has gone on. What has not been read is behind arrived.
		n = arrived
	}
	return n, short, nil
}

// placeOf returns the place in text that n is in what the text reads as behind
// args.
func placeOf(args *dialect.Arguments, text []byte, as dialect.Reading, n int) int {
	at := [1]dialect.Replacement{{From: n, To: n}}
	args.Locate(text, as, at[:])
	return at[0].From
}

// wait makes room in the store for what goOn puts there of text, whose first n bytes
// go on.
func (st *stream) wait(x filter.Exchange, r *run, t *modelcall.Text, text []byte, n int) error {
	if n == len(text) || len(r.now.rest) > 0 {
		return nil
	}
	if st.holds() && (t.JSON || !r.marks()) {
		n = 0
	}
	return st.grow(x, r, len(text)-n)
}

// marks reports whether a marker goes into the text that goes on, as it is written.
func (r *run) marks() bool {
	for range r.written.Ranges() {
		return true
	}
	return false
}

// mask returns text, which goes on of the run, with a marker in the place of each
// match, and nil where it goes on as it is. ends says that it ends with a match.
func (st *stream) mask(x filter.Exchange, r *run, t *modelcall.Text, text []byte) (with []byte, ends bool, err error) {
	if !t.JSON {
		return st.masked(x, text, r.written.Ranges(), r.now.marked)
	}
	args := &r.now.args
	p := places{memory: &st.memory, text: text}
	defer p.close(x)
	if err := p.add(x, args, dialect.AsWritten, r.written.Ranges()); err != nil {
		return nil, false, err
	}
	if r.repaired != nil {
		if err := p.add(x, args, dialect.AsRepaired, r.repaired.Ranges()); err != nil {
			return nil, false, err
		}
	}
	if len(p.list) == 0 {
		_, _ = args.Redact(text, nil, false, 0, nil)
		return nil, false, nil
	}
	with, err = p.replace(x, func(rs []dialect.Replacement, bound int64, m dialect.Memory) ([]byte, error) {
		ends = rs[len(rs)-1].To == len(text)
		return args.Redact(text, rs, r.now.marked, bound, m)
	})
	return with, ends, err
}

// goOn gives t what goes on of text, which is what waited of the run and t itself:
// the first n bytes, or where it is not nil with in their place, which ends with a
// match or not. The rest waits. Where all of a piece goes on as it is, the event
// stays as it is.
func (st *stream) goOn(r *run, t *modelcall.Text, text []byte, n int, with []byte, ends bool) {
	if n > 0 {
		r.now.marked = ends
	}
	if with != nil {
		st.v.marked = true
	}
	if len(r.now.rest) == 0 {
		if n == len(text) && with == nil {
			return
		}
		// text is that of t, which is there until the next one.
		first := n
		if with == nil && st.holds() {
			first = 0
		}
		text = append(r.now.rest, text[first:]...)
		n -= first
	}
	if st.holds() {
		if with == nil {
			with = text[:n:n]
		}
		t.Set(with)
	}
	r.now.rest = text[n:]
}

// let lets t go on as it is, behind what waits of its run, but for one that is emptied.
// The detectors of the run start anew behind it. An error says that it cannot, for want of
// room.
func (st *stream) let(x filter.Exchange, r *run, t *modelcall.Text) error {
	if r.now.fate == fateEmptied {
		st.v.marked = true
		t.Set(nil)
		r.now.rest = nil
		st.restart(x, r)
		return nil
	}
	text := t.Bytes()
	if t.JSON {
		_, _ = r.now.args.Redact(r.now.rest, nil, false, 0, nil)
		_, _ = r.now.args.Redact(text, nil, false, 0, nil)
	}
	if st.holds() && len(r.now.rest) > 0 {
		with, err := st.keep(x, r, text)
		if err != nil {
			return err
		}
		t.Set(with)
	}
	if r.owes() {
		st.v.left = true
	}
	r.now = progress{args: r.now.args}
	st.restart(x, r)
	return nil
}

// owes reports whether a match that is found is in the text that waits.
func (r *run) owes() bool {
	return r.written != nil && r.written.Owes() || r.repaired != nil && r.repaired.Owes()
}

// commit makes what the event has done to its runs last, and lets go of those that
// have ended.
func (st *stream) commit(x filter.Exchange) {
	for _, r := range st.touched {
		held := r.was.fate == fateWhole && r.now.fate != fateWhole
		if r.touched, r.was = false, (progress{}); r.last {
			r.now = progress{}
		}
		if held {
			st.shrink(x, r)
		}
		if !r.last {
			continue
		}
		delete(st.runs, r.key)
		st.restart(x, r)
		r.last = false
		if len(st.spare) < maxSpare {
			st.spare = append(st.spare, r)
			continue
		}
		r.written = nil
		st.give(x, r.cost)
		st.event += allocated(cap(r.store))
	}
	clear(st.touched)
	st.touched = st.touched[:0]
}

// shrink gives back the store of a run in which a long signed text has waited, for one of
// the size that what waits now needs, if there is room for that. What the event at hand has
// got out of the old one stays there until the next event.
func (st *stream) shrink(x filter.Exchange, r *run) {
	if cap(r.store) <= spareRoom {
		return
	}
	size := 0
	if n := len(r.now.rest); n > 0 {
		size = room(0, n, spareRoom)
	}
	if st.take(x, allocated(size)) != nil {
		return
	}
	st.event += allocated(cap(r.store))
	r.store = append(make([]byte, 0, size), r.now.rest...)
	r.store, r.now.rest = r.store[:0], r.store
}

// restart has the detectors of the run start anew with its next piece.
func (st *stream) restart(x filter.Exchange, r *run) {
	if r.written != nil {
		r.written.Restart()
	}
	if r.repaired != nil {
		r.repaired = nil
		st.give(x, r.cost)
	}
}

// holding reports whether the Policy has text that the client has not got.
func (st *stream) holding() bool {
	for _, r := range st.runs {
		if st.holds() && len(r.now.rest) > 0 && r.now.fate != fateEmptied {
			return true
		}
	}
	return false
}

// pass lets c go on as it is, each of its runs behind what waits of it, whatever
// read has made of them. Behind that the detectors start anew. Where the piece of an
// emptied run is in the event, which cannot be changed, that goes on as well.
func (st *stream) pass(ctx context.Context, x filter.Exchange, c *modelcall.Chunk) error {
	for _, r := range st.touched {
		r.now, r.last = r.was, false
		r.now.rest = append(r.store[:0], r.now.rest...)
	}
	texts := c.Texts()
	defer texts.Drop()
	for t := range texts.All() {
		if !t.Piece {
			continue
		}
		r := st.run(t)
		switch {
		case r == nil:
		case r.now.fate == fateEmptied:
			r.now.rest = nil
			st.restart(x, r)
		default:
			if err := st.let(x, r, t); err != nil {
				return err
			}
		}
	}
	return texts.Apply(ctx, x)
}
