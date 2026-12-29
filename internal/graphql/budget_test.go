// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package graphql

import (
	"errors"
	"math"
	"net/http"
	"slices"
	"testing"

	"github.com/ravindu-rev/ruralz/internal/testkit/allocs"
)

// TestBudget takes bytes up to a budget and past it.
func TestBudget(t *testing.T) {
	t.Parallel()
	b := NewBudget(100, nil)
	for _, n := range []int64{0, 60, 40} {
		if err := b.Take(n); err != nil {
			t.Fatalf("Take(%d) with %d used = %v", n, b.Used(), err)
		}
	}
	for _, n := range []int64{1, math.MaxInt64} {
		wantRefusal(t, b.Take(n), CodeTooLarge, "more memory")
	}
	if b.Used() != 100 {
		t.Errorf("Used() = %d, want 100", b.Used())
	}
}

// TestBudgetRoom asks whether there is room for some bytes, and takes none.
func TestBudgetRoom(t *testing.T) {
	t.Parallel()
	b := NewResultBudget(100, nil)
	if err := b.Take(60); err != nil {
		t.Fatal(err)
	}
	for _, n := range []int64{0, 40, 40} {
		if err := b.Room(n); err != nil {
			t.Errorf("Room(%d) with 60 of 100 used = %v", n, err)
		}
	}
	for _, n := range []int64{41, math.MaxInt64} {
		wantRefusal(t, b.Room(n), CodeResult, "larger than a response may be")
	}
	if b.Used() != 60 {
		t.Errorf("Used() = %d, want 60", b.Used())
	}
}

// TestBudgetBytes checks the memory of a request against the limit of its
// body, which has no upper bound.
func TestBudgetBytes(t *testing.T) {
	t.Parallel()
	const most = math.MaxInt64
	for _, tt := range [][2]int64{{0, 0}, {1, 4}, {10 << 20, 40 << 20}, {most / 4, most / 4 * 4}, {most/4 + 1, most}, {most, most}} {
		if got := BudgetBytes(tt[0]); got != tt[1] {
			t.Errorf("BudgetBytes(%d) = %d, want %d", tt[0], got, tt[1])
		}
	}
}

// TestBudgetCodes checks with which code the operation ends that is past each
// of the budgets, by one byte.
func TestBudgetCodes(t *testing.T) {
	t.Parallel()
	for _, tt := range []struct {
		name    string
		b       *Budget
		code    string
		status  int
		message string
	}{
		{"what a request becomes", NewBudget(10, nil), CodeTooLarge, http.StatusRequestEntityTooLarge, "the request takes more memory"},
		{"the result of a response", NewResultBudget(10, nil), CodeResult, http.StatusBadGateway, "larger than a response may be"},
		{"the result of an event", NewEventBudget(10, nil), CodeChunk, http.StatusBadGateway, "larger than one message to a client may be"},
	} {
		if err := tt.b.Take(10); err != nil {
			t.Errorf("%s: Take of all there is = %v", tt.name, err)
		}
		err := tt.b.Take(1)
		wantRefusal(t, err, tt.code, tt.message)
		var e *Error
		if errors.As(err, &e) && e.Status() != tt.status {
			t.Errorf("%s: the status is %d, want %d", tt.name, e.Status(), tt.status)
		}
	}
}

// bank is a Memory that keeps what it was asked for.
type bank struct {
	asked []int64
	held  int64
	none  error
}

func (m *bank) Reserve(n int64) error {
	if m.none != nil {
		return m.none
	}
	m.asked = append(m.asked, n)
	m.held += n
	return nil
}

func (m *bank) Release(n int64) { m.held -= n }

// TestBudgetFree checks that a budget gives back all that it holds and no
// more, and serves the next result after that as it did the first.
func TestBudgetFree(t *testing.T) {
	t.Parallel()
	m := &bank{}
	b := NewEventBudget(3*budgetStep, m)
	b.Free()
	for i := range 3 {
		for _, n := range []int64{1, budgetStep, 2*budgetStep - 1} {
			if err := b.Take(n); err != nil {
				t.Fatal(err)
			}
		}
		if m.held != 3*budgetStep || b.Used() != 3*budgetStep {
			t.Errorf("result %d takes %d bytes, and the memory holds %d", i, b.Used(), m.held)
		}
		wantRefusal(t, b.Take(1), CodeChunk, "larger than one message")
		b.Free()
		if b.Free(); m.held != 0 || b.Used() != 0 {
			t.Errorf("after result %d the memory holds %d bytes, and %d are taken", i, m.held, b.Used())
		}
	}
	// What the memory has refused is not given back.
	if err := b.Take(1); err != nil {
		t.Fatal(err)
	}
	m.none = errors.New("no memory")
	if err := b.Take(budgetStep); !errors.Is(err, m.none) {
		t.Errorf("Take = %v, want %v", err, m.none)
	}
	if b.Free(); m.held != 0 {
		t.Errorf("the memory holds %d bytes", m.held)
	}
	without := NewBudget(1, nil)
	if err := without.Take(1); err != nil {
		t.Fatal(err)
	}
	if without.Free(); without.Used() != 0 {
		t.Errorf("a budget without a memory has %d bytes taken after Free", without.Used())
	}
}

// common is a Shared that counts its users.
type common struct {
	users int
	none  error
}

func (c *common) Use() error {
	if c.none != nil {
		return c.none
	}
	c.users++
	return nil
}

func (c *common) Leave() { c.users-- }

// TestBudgetShares checks that a budget is a user of what it shares with others until
// Free, which leaves nothing twice, and that this is none of its own memory.
func TestBudgetShares(t *testing.T) {
	t.Parallel()
	m, of, beside := &bank{}, &common{}, &common{}
	one, two := NewBudget(1, m), NewBudget(1, m)
	wants := func(when string, users, others int) {
		t.Helper()
		if of.users != users || beside.users != others || len(m.asked) != 0 {
			t.Errorf("%s there are %d and %d users, and the memory was asked for %v, want %d and %d users, and nothing", when, of.users, beside.users, m.asked, users, others)
		}
	}
	for range 2 {
		for b, all := range map[*Budget][]*common{one: {of}, two: {of, beside}} {
			for _, s := range all {
				if err := b.Share(s); err != nil {
					t.Fatal(err)
				}
			}
		}
		wants("while both run", 2, 1)
		beside.none = errors.New("no memory")
		if err := one.Share(beside); !errors.Is(err, beside.none) {
			t.Errorf("Share = %v, want %v", err, beside.none)
		}
		beside.none = nil
		one.Free()
		one.Free()
		wants("after one of them", 1, 1)
		two.Free()
		wants("after both", 0, 0)
	}
}

// TestBudgetReserves checks that a budget asks for memory before it is used,
// in steps that grow with what it holds, and never for more than the budget has.
func TestBudgetReserves(t *testing.T) {
	t.Parallel()
	m := &bank{}
	const kib = 1 << 10
	b := NewBudget(96*kib+10, m)
	// What it asks for, one after the other, and how much of that each Take needs.
	want := []int64{4 * kib, 4 * kib, 8 * kib, 16 * kib, 32 * kib, 32 * kib, 10}
	for _, tt := range []struct {
		take  int64
		asked int
	}{
		{0, 0},
		{1, 1},
		{4*kib - 1, 1},
		{1, 2},
		{4 * kib, 3},
		{8 * kib, 4},
		{16 * kib, 5},
		{32 * kib, 6},
		{32*kib - 1, 6},
		{1, 7},
		{9, 7},
	} {
		if err := b.Take(tt.take); err != nil {
			t.Fatalf("Take(%d) = %v", tt.take, err)
		}
		if !slices.Equal(m.asked, want[:tt.asked]) {
			t.Fatalf("after Take(%d) with %d used it asked for %v, want %v", tt.take, b.Used(), m.asked, want[:tt.asked])
		}
	}
	wantRefusal(t, b.Take(1), CodeTooLarge, "more memory")
	if len(m.asked) != len(want) {
		t.Errorf("a refused Take asked for memory: %v", m.asked)
	}
	// The next result begins as the first did.
	b.Free()
	if err := b.Take(1); err != nil || m.held != firstStep {
		t.Errorf("after Free the memory holds %d bytes for one, %v, want %d", m.held, err, firstStep)
	}
}

// TestBudgetMemory checks that what is reserved for the work does not count toward
// the bound and may be more than that, that what counts reserves nothing, and that
// what is given back goes back to the memory but for one step.
func TestBudgetMemory(t *testing.T) {
	t.Parallel()
	m := &bank{}
	b := NewBudget(100, m)
	if err := b.Count(100); err != nil || m.held != 0 || b.Used() != 100 {
		t.Errorf("Count(100) = %v, with %d bytes used and %d in the memory", err, b.Used(), m.held)
	}
	wantRefusal(t, b.Count(1), CodeTooLarge, "more memory")
	if err := b.Reserve(5 * budgetStep); err != nil || m.held != 5*budgetStep || b.Used() != 100 {
		t.Errorf("Reserve = %v, with %d bytes used and %d in the memory", err, b.Used(), m.held)
	}
	b.Release(budgetStep)
	if m.held != 5*budgetStep {
		t.Errorf("after one step went back the memory holds %d bytes, want them all for what comes next", m.held)
	}
	asked := len(m.asked)
	if err := b.Reserve(budgetStep); err != nil || len(m.asked) != asked {
		t.Errorf("Reserve of what is there = %v, asked for %v", err, m.asked)
	}
	b.Release(3 * budgetStep)
	if m.held != 3*budgetStep {
		t.Errorf("with two steps in use the memory holds %d bytes, want %d", m.held, 3*budgetStep)
	}
	if b.Free(); m.held != 0 || b.Used() != 0 {
		t.Errorf("after Free the memory holds %d bytes, and %d are used", m.held, b.Used())
	}

	// Those that a budget has made share the memory, and each gives back its own.
	of := NewResultBudget(1<<20, m)
	answers := of.Answers(0)
	if err := errors.Join(of.Reserve(2*budgetStep), answers.Reserve(3*budgetStep)); err != nil {
		t.Fatal(err)
	}
	if answers.Free(); m.held != 2*budgetStep {
		t.Errorf("without the answers the memory holds %d bytes, want %d", m.held, 2*budgetStep)
	}
	if of.Free(); m.held != 0 {
		t.Errorf("at the end the memory holds %d bytes", m.held)
	}

	without := NewBudget(100, nil)
	for range 3 {
		if err := without.Reserve(math.MaxInt64); err != nil {
			t.Fatal(err)
		}
	}
	without.Release(1)
	if err := without.Take(100); err != nil {
		t.Errorf("without a memory, Take = %v", err)
	}
	without.Free()
}

// TestBudgetNeedsNoStep checks that a memory with just what is needed now serves a
// budget that would have some more ahead, and that one with a byte less does not.
func TestBudgetNeedsNoStep(t *testing.T) {
	t.Parallel()
	none := errors.New("no memory")
	for _, n := range []int64{1, budgetStep - 1, budgetStep, 3 * budgetStep} {
		m := &allocs.Ledger{Limit: n, Refusal: none}
		b := NewBudget(1<<30, m)
		if err := b.Take(n); err != nil || m.Reserved != n {
			t.Errorf("Take(%d) of a memory of so many = %v, %d reserved", n, err, m.Reserved)
		}
		if err := b.Take(1); !errors.Is(err, none) || b.Used() != n || m.Reserved != n {
			t.Errorf("one more = %v, with %d used and %d reserved", err, b.Used(), m.Reserved)
		}
		if b.Free(); m.Reserved != 0 {
			t.Errorf("%d bytes stay reserved", m.Reserved)
		}
	}
}

// TestBudgetsOfOneResult checks the bounds of what a result is made of, and
// that it is reserved together with the result: a small one takes one step for
// all, and each of them gives back what it has alone.
func TestBudgetsOfOneResult(t *testing.T) {
	t.Parallel()
	for _, tt := range []struct {
		name string
		b    func(int64, Memory) *Budget
		code string
	}{
		{"a response", NewResultBudget, CodeResult},
		{"an event", NewEventBudget, CodeChunk},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			m := &bank{}
			b := tt.b(100, m)
			answers, values := b.Answers(30), b.Values()
			for _, of := range []struct {
				b    *Budget
				most int64
			}{{b, 100}, {answers, 70}, {values, 400}} {
				if err := of.b.Take(of.most); err != nil {
					t.Fatalf("Take(%d) = %v", of.most, err)
				}
				message := messageAnswersTooLarge
				if of.b == b {
					message = b.past.Message
				}
				wantRefusal(t, of.b.Take(1), tt.code, message)
			}
			if m.held != 570 {
				t.Errorf("the memory holds %d bytes, want 570", m.held)
			}
			if answers.Free(); m.held != 500 {
				t.Errorf("without the answers the memory holds %d bytes, want 500", m.held)
			}
			if values.Free(); m.held != 100 || b.Used() != 100 {
				t.Errorf("with the result alone the memory holds %d bytes for %d, want 100", m.held, b.Used())
			}
			if b.Free(); m.held != 0 {
				t.Errorf("the memory holds %d bytes at the end", m.held)
			}
		})
	}
	m := &bank{}
	b := NewResultBudget(1<<20, m)
	for _, b := range []*Budget{b.Answers(0), b.Values(), b} {
		if err := b.Take(firstStep / 3); err != nil {
			t.Fatal(err)
		}
	}
	if want := []int64{firstStep}; !slices.Equal(m.asked, want) {
		t.Errorf("a small result asked for %v, want %v", m.asked, want)
	}
	if err := NewEventBudget(100, m).Answers(100).Take(0); err != nil {
		t.Errorf("an event of all there is = %v", err)
	}
	wantRefusal(t, NewEventBudget(100, m).Answers(101).Take(0), CodeChunk, messageAnswersTooLarge)
	if err := NewResultBudget(math.MaxInt64, nil).Values().Take(math.MaxInt64); err != nil {
		t.Errorf("without a bound, Take = %v", err)
	}
}

// TestBudgetReservesAtOnce checks that a piece over a step is one
// reservation.
func TestBudgetReservesAtOnce(t *testing.T) {
	t.Parallel()
	m := &bank{}
	if err := NewBudget(1<<30, m).Take(5*budgetStep + 7); err != nil {
		t.Fatal(err)
	}
	if want := []int64{5*budgetStep + 7}; !slices.Equal(m.asked, want) {
		t.Errorf("it asked for %v, want %v", m.asked, want)
	}
}

// TestBudgetWithoutMemory checks that the error of a Node without memory
// comes back as it is, and that nothing is used then.
func TestBudgetWithoutMemory(t *testing.T) {
	t.Parallel()
	none := errors.New("no memory")
	b := NewBudget(100, &bank{none: none})
	if err := b.Take(1); !errors.Is(err, none) {
		t.Errorf("Take = %v, want the error of the memory", err)
	}
	if b.Used() != 0 {
		t.Errorf("Used() = %d, want 0", b.Used())
	}
}
