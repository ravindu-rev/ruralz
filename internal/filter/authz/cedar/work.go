// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package cedar

import (
	"errors"

	"github.com/cedar-policy/cedar-go/types"
	"github.com/cedar-policy/cedar-go/x/exp/eval"

	"github.com/ravindu-rev/ruralz/internal/filter/authz/cedar/check"
)

// The time that Cedar takes for the sets of a request. cedar-go finds an element of a
// set by a hash that is the same in every process, and where the place of the hash is
// taken it goes on to the next place until one is free, comparing the element with the
// one in each. So a client can choose numbers, or arrays of numbers, that compete for the
// same places, and each of n elements is compared with all those before it: minutes for
// 100,000 of them. Nothing ends that, since cedar-go takes no context.
//
// So the comparisons are counted. No copy of the library's hash is needed for that: a set
// is made twice, first of probes, values that count how often the library compares them,
// and then of the values themselves, in the same number of steps. To look for each value
// of one set in another can take as long as that, and is counted before the policies do
// it. To compare two sets takes no longer than to make them.
const (
	// maxCompared is the most comparisons that a request may take, some 5 ms, and
	// comparedPerValue the same for each of its values, where that is more.
	maxCompared, comparedPerValue = 1 << 19, 8
	// fewElements is how many scalars take so few comparisons, whatever they are, that a
	// set of them is not counted.
	fewElements = 16
	// nestedCost is how many comparisons take as long as it takes to start going through
	// what is in two sets or records.
	nestedCost = 4
)

// errCompared is the error of a request that takes more comparisons than it may.
var errCompared = errors.New("the sets of the request take too many comparisons")

// work counts the comparisons that a request may still take. A nil one counts none.
type work struct{ left int64 }

// newWork returns the work of a request of which the policies read as many values, and
// look for one in a set with as many operators. It is nil where the comparisons are too
// few to count, even if each of these compares every value with every other.
func newWork(values int64, operators int) *work {
	if values == 0 || values <= maxCompared/values/int64(1+operators) {
		return nil
	}
	return &work{left: max(maxCompared, comparedPerValue*values)}
}

// spend takes n comparisons, and ends what goes on with a panic where they are more than
// there are left: the library returns no error where it compares. within turns it into
// errCompared.
func (w *work) spend(n int64) {
	if w.left -= n; w.left < 0 {
		panic(errCompared)
	}
}

// within runs f, and returns errCompared where that takes more than the work it counts.
func within(f func()) (err error) {
	defer func() {
		if r := recover(); r != nil {
			if r != any(errCompared) {
				panic(r)
			}
			err = errCompared
		}
	}()
	f()
	return nil
}

// equal reports whether two values are equal, as cedar-go does, which goes through all
// that is in them, and counts the comparisons of that. Hundreds of bytes of a text are
// compared in the time of one scalar.
func (w *work) equal(a, b types.Value) bool {
	w.spend(1)
	switch x := a.(type) {
	case types.String:
		w.spend(int64(len(x) >> 8))
	case types.Set:
		y, ok := b.(types.Set)
		if !ok || x.Len() != y.Len() {
			return false
		}
		w.spend(nestedCost)
		p := &probe{work: w}
		for p.Value = range x.All() {
			if !y.Contains(p) {
				return false
			}
		}
		return true
	case types.Record:
		y, ok := b.(types.Record)
		if !ok || x.Len() != y.Len() {
			return false
		}
		w.spend(nestedCost)
		for name, v := range x.All() {
			if other, ok := y.Get(name); !ok || !w.equal(v, other) {
				return false
			}
		}
		return true
	}
	return a.Equal(b)
}

// probe is a value that counts how often cedar-go compares it. It has the hash of the
// value that it embeds, which is what makes it a types.Value.
type probe struct {
	types.Value
	work *work
	// compared is how often it was compared while its set was made, and so how many places
	// it is from that of its hash.
	compared int
}

// Equal reports whether the value is equal to another one, or to that of another probe.
// Two probes have the same hash where they are as many places from it. cedar-go does not
// go through what is in two sets, or two records, of different hashes.
func (p *probe) Equal(other types.Value) bool {
	if o, ok := other.(*probe); ok {
		other = o.Value
		same := p.compared == o.compared
		p.compared++
		switch p.Value.(type) {
		case types.Set, types.Record:
			if !same {
				p.work.spend(1)
				return false
			}
		}
	}
	return p.work.equal(p.Value, other)
}

// makeSet counts the comparisons that cedar-go takes to make a set of vals, and leaves
// them as they are.
func (w *work) makeSet(vals []types.Value) {
	probes := make([]probe, len(vals))
	for i, v := range vals {
		probes[i] = probe{Value: v, work: w}
		vals[i] = &probes[i]
	}
	types.NewSet(vals...)
	for i := range probes {
		vals[i] = probes[i].Value
	}
}

// look counts the comparisons that the policies take at most to look for values in the
// sets of a request, whose base variables cedar-go has as env. An operator whose operands
// do not evaluate takes none. containsAny ends at the first value that is there, which
// may be the last one.
func (w *work) look(asked []check.Question, env eval.Env) error {
	if w == nil {
		return nil
	}
	return within(func() {
		p := &probe{work: w}
		for _, q := range asked {
			v, err := eval.Eval(q.Set, env)
			if err != nil {
				continue
			}
			of, err := eval.Eval(q.Of, env)
			if err != nil {
				continue
			}
			set, _ := v.(types.Set)
			if !q.Each {
				p.Value = of
				set.Contains(p)
				continue
			}
			elements, _ := of.(types.Set)
			for p.Value = range elements.All() {
				if !set.Contains(p) && q.All {
					break
				}
			}
		}
	})
}
