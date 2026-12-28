// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package cedar

import (
	"errors"
	"fmt"
	"math"
	"math/rand/v2"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/cedar-policy/cedar-go/types"

	"github.com/ravindu-rev/ruralz/internal/cel/celtest"
	"github.com/ravindu-rev/ruralz/internal/expr"
	"github.com/ravindu-rev/ruralz/internal/filter"
	"github.com/ravindu-rev/ruralz/internal/filter/filtertest"
)

// each returns the text of an array of n elements, that at i being elem(i).
func each(n int, elem func(i int) string) string {
	elems := make([]string, n)
	for i := range elems {
		elems[i] = elem(i)
	}
	return "[" + strings.Join(elems, ",") + "]"
}

// decimalText returns the text of the decimal that has the hash of the integer i.
func decimalText(i int) string { return fmt.Sprintf("%d.%04d", i/10000, i%10000) }

// integerThenDecimal is an element of an array of integers from 1, each followed by the
// decimal of the same hash, for which it leaves no place free.
func integerThenDecimal(i int) string { return strconv.Itoa(i+1) + "," + decimalText(i+1) }

// crafted returns arrays, each of thousands of values, that take a time which grows with
// the square of their length.
func crafted() map[string]string {
	many := each(100, strconv.Itoa)
	return map[string]string{
		"numbers of one hash":         each(2000, integerThenDecimal),
		"arrays of one sum":           each(2000, func(i int) string { return fmt.Sprintf("[%d,%d]", i, 9999-i) }),
		"objects of one hash":         each(2000, func(i int) string { return fmt.Sprintf(`{"a":[%d,%d]}`, i, 9999-i) }),
		"arrays that differ in two":   each(300, func(i int) string { return fmt.Sprintf("[%s,%d,%d]", many[1:len(many)-1], 1000+i, 9000-i) }),
		"many arrays of numbers":      each(1000, func(int) string { return each(20, integerThenDecimal) }),
		"arrays in arrays in objects": `[{"a":{"b":` + each(2000, func(i int) string { return fmt.Sprintf("[[%d],[%d]]", i, 9999-i) }) + `}}]`,
		"short lists of many values":  each(1<<12, func(i int) string { return fmt.Sprintf("[[%d,%d,0],[%d,%d,0]]", i, 9999-i, i+1, 9998-i) }),
	}
}

// TestCraftedBodiesDoNotDecide sends bodies whose values cedar-go compares each with all
// others. They cannot decide, and nothing stays reserved. A Policy that does not read the
// array decides at once.
func TestCraftedBodiesDoNotDecide(t *testing.T) {
	for name, text := range crafted() {
		body := `{"a":` + text + `,"b":1}`
		rec := &decisions{}
		x := onBody(t, body)
		res := handleOn(t, build(t, `permit(principal, action, resource) when { context.request.body.a != [] };`, nil, bodyOnly, rec), x)
		var ee *evalError
		if res.Outcome != filter.CannotDecide || !errors.Is(res.Err, errCompared) || !errors.As(res.Err, &ee) || ee.ErrorType() != errTypeInput {
			t.Errorf("%s: %+v, want errCompared", name, res)
		}
		if rec.allows != 0 || !slices.Equal(rec.denies, []string{"RZ-AUTH-015"}) || x.Budget.Peak == 0 || x.Budget.Reserved != 0 {
			t.Errorf("%s: decisions %+v, %d of %d bytes stay reserved", name, rec, x.Budget.Reserved, x.Budget.Peak)
		}
		if res := handleOn(t, build(t, `permit(principal, action, resource) when { context.request.body.b == 1 && context.request.body has a };`, nil, bodyOnly, nil), onBody(t, body)); res.Outcome != filter.Continue {
			t.Errorf("%s, not read: %+v, want an allow", name, res)
		}
	}
}

// TestCraftedClaimsDoNotDecide checks the same for the other sets of a request: those of
// the claims.
func TestCraftedClaimsDoNotDecide(t *testing.T) {
	v := vars(t)
	v.Auth = &expr.Auth{Method: filter.MethodJWT, Claims: celtest.JSON(t, `{"groups":`+each(2000, integerThenDecimal)+`}`)}
	f := build(t, `permit(principal, action, resource) when { context.auth.claims.groups.contains("admin") };`, nil, headersOnly, nil)
	if res := handle(t, f, v); res.Outcome != filter.CannotDecide || !errors.Is(res.Err, errCompared) {
		t.Errorf("%+v, want errCompared", res)
	}
}

// TestOrdinaryBodiesDecide decides over bodies of tens of thousands of values that
// clients send, read whole.
func TestOrdinaryBodiesDecide(t *testing.T) {
	r := rand.New(rand.NewPCG(1, 2)) //nolint:gosec // G404: the values of a test from a fixed seed.
	for name, text := range map[string]string{
		"consecutive IDs": each(50000, strconv.Itoa),
		"random IDs":      each(50000, func(int) string { return strconv.Itoa(r.IntN(math.MaxInt32)) }),
		"equal numbers":   each(50000, func(int) string { return "7" }),
		"prices":          each(20000, func(int) string { return fmt.Sprintf("%d.%02d", r.IntN(200), r.IntN(100)) }),
		"texts":           each(20000, func(i int) string { return `"ord_` + strconv.Itoa(i) + `"` }),
		"flags":           each(20000, func(int) string { return fmt.Sprintf("[%t,%t,%t]", r.IntN(2) == 0, r.IntN(2) == 0, r.IntN(2) == 0) }),
		"vectors":         each(10000, func(int) string { return each(8, func(int) string { return strconv.Itoa(r.IntN(2)) }) }),
		"rows of digits":  each(1000, func(int) string { return each(5, func(int) string { return strconv.Itoa(r.IntN(10)) }) }),
		"points of a map": each(1000, func(int) string { return fmt.Sprintf("[6.%04d,79.%04d]", r.IntN(1000), r.IntN(1000)) }),
		"orders": each(5000, func(i int) string {
			return fmt.Sprintf(`{"id":"ord_%d","paid":%t,"lines":[{"sku":"SKU-%d","quantity":2,"price":19.95},{"sku":"SKU-1","quantity":1,"price":5}],"total":44.9}`, i, i%2 == 0, i%50)
		}),
		"equal objects": each(20000, func(int) string { return `{"a":1,"b":["x","y"]}` }),
	} {
		f := build(t, `permit(principal, action, resource) when { context.request.body != [] };`, nil, bodyOnly, nil)
		if res := handleOn(t, f, onBody(t, text)); res.Outcome != filter.Continue {
			t.Errorf("%s: %+v, want an allow", name, res)
		}
	}
}

// TestOperatorsAreCounted gives policies that look for values in a set of the request,
// where each search goes past the thousands of values that have the places after the hash
// of the one it looks for. The set takes no comparison to make.
func TestOperatorsAreCounted(t *testing.T) {
	const n = 2000
	numbers := each(n, func(i int) string { return strconv.Itoa(i + 1) })
	body := `{"a":` + numbers + `,"b":` + each(n, func(i int) string { return decimalText(i + 1) }) + `,"same":` + numbers + `}`
	first := func(k int) string {
		tests := make([]string, k)
		for i := range tests {
			tests[i] = `context.request.body.a.contains(decimal("` + decimalText(i+1) + `"))`
		}
		return strings.Join(tests, " || ")
	}
	for name, tt := range map[string]struct {
		when    string
		outcome filter.Outcome
		limited bool
	}{
		"any of others":            {`context.request.body.a.containsAny(context.request.body.b)`, filter.CannotDecide, true},
		"any of others, not asked": {`false && context.request.body.a.containsAny(context.request.body.b)`, filter.CannotDecide, true},
		"any of others in one":     {`(if context.request.body.a.containsAny(context.request.body.b) then context.request.body.a else [1]).contains(1)`, filter.CannotDecide, true},
		"all of others":            {`context.request.body.a.containsAll(context.request.body.b)`, filter.Respond, false},
		"all of the same":          {`context.request.body.a.containsAll(context.request.body.same)`, filter.Continue, false},
		"any of the same":          {`context.request.body.a.containsAny(context.request.body.same)`, filter.Continue, false},
		"one of others":            {first(1), filter.Respond, false},
		"many of others":           {first(400), filter.CannotDecide, true},
		"none in no set":           {`context.request.body.a.contains(1) && ["x"].containsAny(context.request.body.b)`, filter.Respond, false},
		"no such set":              {`context.request.body.none.contains(1)`, filter.CannotDecide, false},
	} {
		rec := &decisions{}
		res := handleOn(t, build(t, `permit(principal, action, resource) when { `+tt.when+` };`, nil, bodyOnly, rec), onBody(t, body))
		if res.Outcome != tt.outcome || errors.Is(res.Err, errCompared) != tt.limited {
			t.Errorf("%s: %+v, want outcome %v, limited %v", name, res, tt.outcome, tt.limited)
		}
	}
}

// comparisons returns how many comparisons a set of the elements of an array counts for.
func comparisons(t *testing.T, text string) int64 {
	t.Helper()
	var vals []types.Value
	for _, e := range decoded(t, text).([]any) {
		v, _ := valueOf(e)
		vals = append(vals, v)
	}
	before := append([]types.Value(nil), vals...)
	w := &work{left: math.MaxInt64}
	w.makeSet(vals)
	for i := range vals {
		if !vals[i].Equal(before[i]) {
			t.Errorf("%s: value %d is a %T, was a %T", text, i, vals[i], before[i])
		}
	}
	return math.MaxInt64 - w.left
}

// TestComparisonsAreCounted checks the count for sets whose elements have the same or the
// next hash: a comparison counts for one, for one more for each 256 bytes of a text, and
// for four more and what is compared in them for arrays and objects of one hash and size.
func TestComparisonsAreCounted(t *testing.T) {
	long := `"` + strings.Repeat("x", 1000) + `"`
	for text, want := range map[string]int64{
		`[]`:                          0,
		`[1,2,3]`:                     0,
		`[5,5,5]`:                     2,
		`[1,0.0001]`:                  1,
		`[1,0.0001,2,0.0002]`:         1 + 1 + 2,
		`[1,0.0001,2,0.0002,1]`:       1 + 1 + 2 + 1,
		`["a","b"]`:                   0,
		`[` + long + `,` + long + `]`: 1 + 3,
		`[[1,9],[2,8]]`:               5,
		`[[1,9],[1,9]]`:               5 + 2,
		`[[1,9],[2,9]]`:               0,
		`[[1,9],[2,8],[3,8]]`:         5 + 1,
		`[[1,9],[2,8],[3,8],[4,8]]`:   5 + 1 + 1,
		`[[1],[1,1]]`:                 5 + 1,
		`[[],[]]`:                     5,
		`[{"a":1},{"a":1}]`:           5 + 1,
		`[{"a":1},{"a":0.0001}]`:      5 + 1,
		`[{"a":[1]},{"a":[0.0001]}]`:  5 + 5 + 1,
		`[{"a":1},{"b":1}]`:           0,
		`[1,[1],[1,2]]`:               1,
	} {
		if got := comparisons(t, text); got != want {
			t.Errorf("%.40s counts %d comparisons, want %d", text, got, want)
		}
	}
}

// TestFewValuesAreNotCounted checks that a request takes no more comparisons than its
// values have pairs, both ways, whatever they are: the values of these trees have next to
// no hash of their own. So a request of so few values is not counted.
func TestFewValuesAreNotCounted(t *testing.T) {
	var tree func(r *rand.Rand, deep int) string
	tree = func(r *rand.Rand, deep int) string {
		switch kind := r.IntN(6); {
		case kind == 0 || deep == 0 && kind > 2:
			return "0.000" + strconv.Itoa(r.IntN(4))
		case kind < 3:
			return strconv.Itoa(r.IntN(4))
		case kind == 3:
			return `{"a":` + tree(r, deep-1) + `}`
		default:
			return each(r.IntN(8), func(int) string { return tree(r, deep-1) })
		}
	}
	most := 0.0
	for seed := range uint64(500) {
		text := "[" + tree(rand.New(rand.NewPCG(seed, 1)), 5) + "]" //nolint:gosec // G404: a test document from a fixed seed.
		v := decoded(t, text)
		w := &work{left: math.MaxInt64}
		w.toValue(v)
		count := sizeOf(v).count
		took := math.MaxInt64 - w.left
		if took > count*count {
			t.Errorf("seed %d: %d comparisons of %d values: %.200s", seed, took, count, text)
		}
		most = max(most, float64(took)/float64(count*count))
	}
	if most == 0 {
		t.Error("no tree took a comparison")
	}
	for _, tt := range []struct {
		values    int64
		operators int
		left      int64
	}{
		{0, 0, 0},
		{1, 0, 0},
		{724, 0, 0},
		{725, 0, 1 << 19},
		{512, 1, 0},
		{513, 1, 1 << 19},
		{22, 1000, 0},
		{23, 1000, 1 << 19},
		{1 << 16, 0, 1 << 19},
		{100000, 0, 800000},
		{1 << 40, 1000, 1 << 43},
	} {
		w := newWork(tt.values, tt.operators)
		if (w == nil) != (tt.left == 0) || w != nil && w.left != tt.left {
			t.Errorf("newWork(%d, %d) = %+v, want %d", tt.values, tt.operators, w, tt.left)
		}
	}
}

// TestWithin checks that within returns the end of the work as an error, and lets every
// other panic pass.
func TestWithin(t *testing.T) {
	w := &work{left: 2}
	if err := within(func() { w.spend(2) }); err != nil || w.left != 0 {
		t.Errorf("all of the work: %v, %d left", err, w.left)
	}
	if err := within(func() { w.spend(1) }); !errors.Is(err, errCompared) {
		t.Errorf("more than the work: %v, want errCompared", err)
	}
	defer func() {
		if r := recover(); r != "other" {
			t.Errorf("recovered %v, want the other panic", r)
		}
	}()
	_ = within(func() { panic("other") })
	t.Error("within returned from another panic")
}

// TestLongTextsCount checks that a text counts for as many values as it takes time to
// compare it.
func TestLongTextsCount(t *testing.T) {
	for n, want := range map[int]int64{0: 1, 255: 1, 256: 2, 1000: 4, 1 << 20: 1 + 1<<12} {
		text := strings.Repeat("7", n)
		if got := sizeOf(text).count; got != want {
			t.Errorf("a text of %d bytes counts for %d, want %d", n, got, want)
		}
		if n > 0 {
			if got := sizeOf(decoded(t, text)).count; got != want {
				t.Errorf("a number of %d digits counts for %d, want %d", n, got, want)
			}
		}
	}
	// Long texts of one hash would be equal ones: each new one is compared with the first.
	long := `"` + strings.Repeat("x", 4096) + `"`
	x := &filtertest.Exchange{VarsV: vars(t), Msg: &filtertest.Message{}}
	x.VarsV.Request.Body = celtest.JSON(t, `{"a":`+each(1000, func(int) string { return long })+`}`)
	if res := handleOn(t, build(t, `permit(principal, action, resource) when { context.request.body.a != [] };`, nil, bodyOnly, nil), x); res.Outcome != filter.Continue {
		t.Errorf("equal long texts: %+v, want an allow", res)
	}
}
