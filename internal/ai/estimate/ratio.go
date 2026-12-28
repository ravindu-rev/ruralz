// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package estimate

import (
	"errors"
	"fmt"
	"math"
	"math/bits"
	"strconv"
	"strings"

	"github.com/ravindu-rev/ruralz/internal/jsonval"
	"github.com/ravindu-rev/ruralz/pkg/config/v1alpha1"
)

// Ratio is how many tokens of a provider one token of o200k_base stands
// for, in billionths. The larger of two is the larger number, so the ratio
// of an AIModel is the max of its candidates'. The zero Ratio is one that
// nobody set, and counts as One.
type Ratio int64

// One is the ratio 1.0.
const One Ratio = 1_000_000_000

// ratioDecimals is how many decimals a Ratio holds.
const ratioDecimals = 9

var errRatio = errors.New("it is not a decimal number above zero")

// RatioOf returns the ratio that the tokenEstimate of an AIProvider, nil
// when it has none, gives one of its models: that of the model's own entry,
// else the provider's, else One. A ratio with more than nine decimals is
// rounded up, since an estimate that is too low overshoots a budget.
func RatioOf(t *v1alpha1.TokenEstimate, model string) (Ratio, error) {
	if t == nil {
		return One, nil
	}
	for i := range t.Models {
		if t.Models[i].Model == model {
			return parseRatio("models["+model+"].ratio", t.Models[i].Ratio)
		}
	}
	if t.Ratio == nil {
		return One, nil
	}
	return parseRatio("ratio", *t.Ratio)
}

// parseRatio reads the ratio in field, which validation has checked
// (RZ-CFG-005).
func parseRatio(field string, d v1alpha1.Decimal) (Ratio, error) {
	whole, fraction, dotted := strings.Cut(string(d), ".")
	if !digitsOnly(whole) || (dotted && !digitsOnly(fraction)) || strings.Trim(whole+fraction, "0") == "" {
		return 0, fmt.Errorf("%s %q: %w", field, string(d), errRatio)
	}
	fraction += strings.Repeat("0", ratioDecimals)
	// Beyond the range of an int64 this is the largest one.
	n, _ := strconv.ParseInt(whole+fraction[:ratioDecimals], 10, 64)
	if strings.Trim(fraction[ratioDecimals:], "0") != "" && n < math.MaxInt64 {
		n++
	}
	return Ratio(n), nil
}

// digitsOnly reports whether s is one or more decimal digits.
func digitsOnly(s string) bool { return s != "" && strings.Trim(s, "0123456789") == "" }

// tokens returns how many whole tokens of the provider units, thirds of a
// token of o200k_base, stand for, rounded up, and at most the largest
// amount that a budget counts.
func (r Ratio) tokens(units int64) int64 {
	if units <= 0 {
		return 0
	}
	if r <= 0 {
		r = One
	}
	const per = bytesPerToken * uint64(One)
	hi, lo := bits.Mul64(uint64(units), uint64(r))
	if hi >= per {
		return jsonval.MaxSafeInteger
	}
	n, rest := bits.Div64(hi, lo, per)
	if rest != 0 {
		n++
	}
	if n > jsonval.MaxSafeInteger {
		return jsonval.MaxSafeInteger
	}
	return int64(n)
}
