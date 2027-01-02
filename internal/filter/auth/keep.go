// Copyright 2027 Revington
// SPDX-License-Identifier: Apache-2.0

package auth

import (
	"github.com/ravindu-rev/ruralz/internal/expr"
	"github.com/ravindu-rev/ruralz/internal/filter"
)

// NameOf returns the name of the Consumer c, "" for none: what a Filter keeps of the Consumer of
// a device, whose view belongs to one snapshot.
func NameOf(c *expr.Consumer) string {
	if c == nil {
		return ""
	}
	return c.Name
}

// Standing returns what it means for a device whose Consumer had the name was, "" for none, that
// the credential index binds its credential to c, or to two Consumers with ambiguous. No Policy
// takes a credential of two.
func Standing(c *expr.Consumer, ambiguous bool, was string) filter.Standing {
	switch {
	case ambiguous:
		return filter.Withdrawn
	case NameOf(c) != was:
		return filter.Rebound
	default:
		return filter.Kept
	}
}
