// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package graphql

import "math"

// The messages for what is past a Budget: a request that multiplies what it
// holds, a result that no client may get, and one that is made of too much.
const (
	messageTooLarge        = "the request takes more memory than one may once each fragment and variable stands wherever it is named"
	messageResultTooLarge  = "the result of the operation is larger than a response may be"
	messageEventTooLarge   = "the result of the operation is larger than one message to a client may be"
	messageAnswersTooLarge = "the operation takes more from the subgraphs than one result may be made of"
)

// decodedTimes is how many times the bound of a text is that of what it
// becomes in memory (target), for the body of a request, for an answer and for
// every other text that is decoded.
const decodedTimes = 4

// budgetStep is how many bytes a Budget reserves at the most ahead of what is used,
// so that writing a name is no reservation of its own, and firstStep how many it
// begins with. What it holds doubles from there, so that a small result takes little.
const (
	firstStep  = 4 << 10
	budgetStep = 32 << 10
)

// Memory holds bytes in the buffer budget of the Node, which bounds what all
// requests have at a time: those of one request, or what several share. One goroutine
// at a time asks it for some, and not always the same one.
type Memory interface {
	// Reserve holds n bytes more, or returns why there are none.
	Reserve(n int64) error
	// Release gives n of them back.
	Release(n int64)
}

// Shared is memory that several requests use at a time, such as that of a plan. It is
// held once, however many they are.
type Shared interface {
	// Use counts one user more. The first one takes the memory: the error says why there
	// is none, and nobody is counted then.
	Use() error
	// Leave counts one user less. The last one gives the memory back.
	Leave()
}

// account counts what a Memory holds for one thing, so that all of it goes back at
// once. Without a Memory it counts nothing and refuses nothing.
type account struct {
	memory Memory
	held   int64
}

// Reserve holds n bytes more, or returns the error of the Memory as it is.
func (a *account) Reserve(n int64) error {
	if a.memory == nil || n <= 0 {
		return nil
	}
	if err := a.memory.Reserve(n); err != nil {
		return err
	}
	a.held += n
	return nil
}

// Release gives n of them back.
func (a *account) Release(n int64) {
	if a.memory == nil || n <= 0 {
		return
	}
	a.held -= n
	a.memory.Release(n)
}

// backTo gives back all but held bytes.
func (a *account) backTo(held int64) { a.Release(a.held - held) }

// Budget is the memory that one request may take beside its own bytes. There
// is one for what the request becomes in federation mode
// (docs/architecture/07-multi-protocol.md "What a request becomes"), and
// another for the result of its operation, which is held until it is whole
// (docs/architecture/07-multi-protocol.md "Results").
//
// A short document can ask for far more than it holds, by a list that names
// one variable a thousand times or by fragments that spread each other, and no
// other limit counts bytes. So what Ruralz writes for a request is taken from
// its Budget before it is written: the variables with each value in its place,
// the operation with each fragment in its own, the answer to __schema and
// __type, and the requests to the subgraphs.
//
// A Budget counts what is written toward a bound, and it holds the memory for the
// work, which is not the same: a text stands in an array that may be longer, both
// arrays are there while a longer one takes the place of another, and the maps and
// lists of the work hold no text. So Count is for the bytes that are written, and
// Reserve for each array, map and list before it is made, as large as it is in the
// heap. Take does both, for what takes as much as it counts. How much a client may
// ask for depends on the bound alone, and never on how the memory is used.
//
// Share is for what the request uses together with others, such as its plan.
//
// Free gives back all of it at once. A Budget is for one request, and one
// goroutine at a time uses it and those that it has made. For that goroutine it is
// a Memory too.
type Budget struct {
	// used is what counts toward most, and own the memory that b has.
	most, used, own int64
	// held is what the Memory has for b and for those that it has made.
	held *held
	// shared is what b uses together with others.
	shared []Shared
	// past refuses what there is no room for.
	past Error
}

var _ Memory = (*Budget)(nil)

// held is what a Memory has for budgets that belong together.
type held struct {
	// memory is nil where nothing is reserved.
	memory Memory
	// used is what all of them have, and bytes what is reserved for that.
	used, bytes int64
}

// step returns how many bytes to reserve at least beside those that are held.
func (h *held) step() int64 { return min(max(h.bytes, firstStep), budgetStep) }

// BudgetBytes returns how many bytes a request may become on a Gateway whose
// limits.maxRequestBodyBytes is body: four times as many, the bound that the
// values of a decoded body have too.
func BudgetBytes(body int64) int64 {
	if body > math.MaxInt64/decodedTimes {
		return math.MaxInt64
	}
	return decodedTimes * body
}

func newBudget(most int64, m Memory, code, message string) *Budget {
	return &Budget{most: most, held: &held{memory: m}, past: Error{Code: code, Message: message}}
}

// NewBudget returns a budget of most bytes for what a request becomes, which
// is refused with CodeTooLarge past them. Unless it is nil, m holds the memory for
// it before that is used, in steps; its error ends the work on the request.
func NewBudget(most int64, m Memory) *Budget {
	return newBudget(most, m, CodeTooLarge, messageTooLarge)
}

// NewResultBudget returns one for the result of an operation that goes out as
// a response, whose bound is limits.maxResponseBodyBytes. A larger result ends
// the operation with CodeResult.
func NewResultBudget(most int64, m Memory) *Budget {
	return newBudget(most, m, CodeResult, messageResultTooLarge)
}

// NewEventBudget returns one for the results that go out one by one, the
// events of a subscription and each result on a session, whose bound is
// limits.maxChunkBytes. A larger one ends the operation with CodeChunk.
func NewEventBudget(most int64, m Memory) *Budget {
	return newBudget(most, m, CodeChunk, messageEventTooLarge)
}

// Answers returns the budget for the texts that the result b is for is made of,
// the answers of subgraphs. Together they may have as many bytes as the result
// itself. So many of these as event says are those of an event, and whoever has
// that holds the memory for it: where they are more than all, there is no room
// for even 0 bytes.
func (b *Budget) Answers(event int64) *Budget {
	return b.beside(b.most - event)
}

// Values returns the budget for what these texts become in memory on the way to
// the result: four times as many bytes as the result may have, as for any body
// that is decoded.
func (b *Budget) Values() *Budget {
	return b.beside(BudgetBytes(b.most))
}

// beside returns a budget of most bytes with the memory and the code of b.
func (b *Budget) beside(most int64) *Budget {
	return &Budget{most: most, held: b.held, past: Error{Code: b.past.Code, Message: messageAnswersTooLarge}}
}

// Take counts n bytes and holds the memory for them, which are written after it
// returns nil. Its error is an *Error with the code of the budget when that has
// fewer left, and the error of its Memory as it is.
func (b *Budget) Take(n int64) error {
	if err := b.Count(n); err != nil {
		return err
	}
	if err := b.Reserve(n); err != nil {
		b.used -= n
		return err
	}
	return nil
}

// Count counts n bytes, which are written after it returns nil into memory that
// Reserve holds. Its error is an *Error with the code of the budget when that has
// fewer left.
func (b *Budget) Count(n int64) error {
	if err := b.Room(n); err != nil {
		return err
	}
	b.used += n
	return nil
}

// Room returns the error that Count has for n bytes, and counts nothing.
func (b *Budget) Room(n int64) error {
	if n > b.most-b.used {
		past := b.past
		return &past
	}
	return nil
}

// Reserve holds n bytes more, which count toward no bound, or returns the error of
// the Memory as it is.
func (b *Budget) Reserve(n int64) error {
	h := b.held
	if h.memory == nil {
		return nil
	}
	if spare := h.bytes - h.used; n > spare {
		// Some more for what comes next, but no more than b still has room for, and
		// none where the Memory has just what is needed now.
		lack, ahead := n-spare, max(0, min(spare+h.step()-n, b.most-b.used))
		err := h.memory.Reserve(lack + ahead)
		if err != nil && ahead > 0 {
			ahead = 0
			err = h.memory.Reserve(lack)
		}
		if err != nil {
			return err
		}
		h.bytes += lack + ahead
	}
	h.used += n
	b.own += n
	return nil
}

// Release gives back n bytes that Reserve holds. Up to a step of them stays for
// what comes next.
func (b *Budget) Release(n int64) {
	h := b.held
	if h.memory == nil {
		return
	}
	h.used -= n
	b.own -= n
	h.keep(budgetStep)
}

// Share makes b a user of s until Free. That counts toward no bound, and the memory is not
// that of b. The error is that of s.
func (b *Budget) Share(s Shared) error {
	if err := s.Use(); err != nil {
		return err
	}
	b.shared = append(b.shared, s)
	return nil
}

// Settle gives back what is reserved ahead, for a text that is whole and may wait for
// its reader.
func (b *Budget) Settle() { b.held.keep(0) }

// keep gives back what is reserved and not used, but for spare bytes.
func (h *held) keep(spare int64) {
	if over := h.bytes - h.used - spare; over > 0 {
		h.memory.Release(over)
		h.bytes -= over
	}
}

// Used returns how many bytes are counted.
func (b *Budget) Used() int64 { return b.used }

// Free gives back all that b has, once nothing that was written for it is in use, and
// leaves what it shares with others. The budget is as it was at first then.
func (b *Budget) Free() {
	h := b.held
	h.used -= b.own
	b.used, b.own = 0, 0
	h.keep(0)
	for _, s := range b.shared {
		s.Leave()
	}
	b.shared = nil
}
