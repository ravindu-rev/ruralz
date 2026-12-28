// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

// Package price counts what LLM usage costs at the pricing of an
// AIProvider, and what a Token Budget in currency reserves for it and is
// charged. A cost is an exact decimal, and a budget counts whole millionths
// of its currency's unit, so no money ever passes through floating point
// (docs/architecture/06-ai-llm-gateway.md "Cost tracking and attribution",
// "Shared and currency budgets").
package price

import (
	"errors"
	"fmt"
	"strconv"
	"strings"

	"github.com/ravindu-rev/ruralz/internal/jsonval"
	"github.com/ravindu-rev/ruralz/pkg/config/v1alpha1"
)

// Micros is an amount of money in millionths of its currency's unit.
type Micros int64

// decimals is how many decimals of a currency's unit Micros holds.
const decimals = 6

// MaxAmount is the largest amount of a budget: its millionths stay within
// the integer range of every other limit of a Bundle (I-JSON), which the
// State Store counts exactly.
const MaxAmount Micros = jsonval.MaxSafeInteger

// Reasons for which Amount refuses a budget.
var (
	errForm     = errors.New("it is not a decimal number")
	errZero     = errors.New("it is not above zero")
	errDecimals = fmt.Errorf("it has more than %d decimals", decimals)
	errRange    = errors.New("it is above 9007199254.740991, the most a budget counts")
)

// Amount returns the amount d of a budget in currency: a decimal string
// above zero with at most six decimals
// (docs/architecture/02-configuration-model.md "Registered from feature
// documents"), at most MaxAmount.
func Amount(d v1alpha1.Decimal) (Micros, error) {
	whole, fraction, dotted := strings.Cut(string(d), ".")
	if !digits(whole) || (dotted && !digits(fraction)) {
		return 0, errForm
	}
	if len(fraction) > decimals {
		return 0, errDecimals
	}
	all := strings.TrimLeft(whole+fraction+strings.Repeat("0", decimals-len(fraction)), "0")
	if all == "" {
		return 0, errZero
	}
	n, err := strconv.ParseInt(all, 10, 64)
	if err != nil || Micros(n) > MaxAmount {
		return 0, errRange
	}
	return Micros(n), nil
}

// digits reports whether s is one or more decimal digits.
func digits(s string) bool {
	return s != "" && strings.Trim(s, "0123456789") == ""
}
