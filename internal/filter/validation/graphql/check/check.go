// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

// Package check is the offline check of the validation.graphql Policy type
// (docs/architecture/07-multi-protocol.md "Depth, complexity and persisted
// queries"; docs/architecture/02-configuration-model.md "Registered from
// feature documents"), which every binary links through checks.Table(). It is
// a package of its own beside the Filter, whose Build refuses the same configs
// through Problem (docs/engineering/02-repository-layout-and-conventions.md
// "Package layers").
//
// It holds the numbers of the config and its keepAlive to their bounds. What trustedDocuments
// pins is checked where its content is at hand: graphql.ParseTrusted reads the
// map, and stage K holds each document against the limits of the Routes that
// run it.
package check

import (
	"errors"
	"iter"
	"strconv"
	"time"

	"github.com/ravindu-rev/ruralz/internal/config/diag"
	"github.com/ravindu-rev/ruralz/internal/config/hub"
	"github.com/ravindu-rev/ruralz/internal/errcode"
	"github.com/ravindu-rev/ruralz/pkg/config/v1alpha1"
)

// CodeConfig is RZ-CFG-005: a limit below the least it may be.
const CodeConfig = "RZ-CFG-005"

// leastKeepAlive is the shortest keepAlive but 0, which stands for none
// (docs/architecture/07-multi-protocol.md "Silence toward a client").
const leastKeepAlive = time.Second

// bound is a number of the config, nil for one that has its default, with the
// least it may be.
type bound struct {
	field string
	value *int32
	least int32
}

// bounds returns the numbers of cfg in the order of its fields. An operation
// has a field at least, and may have no alias.
func bounds(cfg *v1alpha1.ValidationGraphQLConfig) []bound {
	return []bound{
		{"maxDepth", cfg.MaxDepth, 1},
		{"maxAliases", cfg.MaxAliases, 0},
		{"maxFields", cfg.MaxFields, 1},
		{"maxComplexity", cfg.MaxComplexity, 1},
		{"defaultListSize", cfg.DefaultListSize, 1},
		{"maxSessionOperations", cfg.MaxSessionOperations, 1},
		{"sessionOperationsPerSecond", cfg.SessionOperationsPerSecond, 1},
	}
}

// wrong says what is wrong with b, or "".
func (b bound) wrong() string {
	if b.value == nil || *b.value >= b.least {
		return ""
	}
	return "config." + b.field + " is " + strconv.Itoa(int(*b.value)) + ", and the least it may be is " + strconv.Itoa(int(b.least))
}

// rushed says what is wrong with the keepAlive d, or "".
func rushed(d *v1alpha1.Duration) string {
	if d == nil || *d == 0 || time.Duration(*d) >= leastKeepAlive {
		return ""
	}
	return "config.keepAlive is " + time.Duration(*d).String() + ", and the least it may be is " + leastKeepAlive.String() + ", or 0 for none"
}

// problems yields each field of cfg that breaks a rule, in the order of the fields, with
// what is wrong with it.
func problems(cfg *v1alpha1.ValidationGraphQLConfig) iter.Seq2[string, string] {
	return func(yield func(field, wrong string) bool) {
		for _, b := range bounds(cfg) {
			if wrong := b.wrong(); wrong != "" && !yield(b.field, wrong) {
				return
			}
		}
		if wrong := rushed(cfg.KeepAlive); wrong != "" {
			yield("keepAlive", wrong)
		}
	}
}

// Problem returns the first rule cfg breaks as the RZ-CFG-005 with which the
// Filter's Factory refuses it, nil for a config that Check accepts.
func Problem(cfg *v1alpha1.ValidationGraphQLConfig) error {
	if cfg == nil {
		return nil
	}
	for _, wrong := range problems(cfg) {
		return errcode.Wrap(CodeConfig, errors.New(wrong))
	}
	return nil
}

var _ hub.PolicyCheck = Check

// Check is the offline check of a validation.graphql Policy (a
// hub.PolicyCheck run at stage H by every binary): a number of its config
// below its least, or a keepAlive below its own, is RZ-CFG-005 at the field. The
// schema has the bounds of the numbers, so a Bundle meets them at stage F already.
// A resource whose Config is not a decoded ValidationGraphQLConfig yields nothing.
// A nil loc places the findings at no location.
func Check(r *hub.Resource, loc func(diag.Path) diag.Location, add func(diag.Diagnostic)) {
	if r == nil || add == nil {
		return
	}
	cfg, ok := r.Config.(*v1alpha1.ValidationGraphQLConfig)
	if !ok || cfg == nil {
		return
	}
	for field, wrong := range problems(cfg) {
		p := diag.Path{diag.Field("spec"), diag.Field("config"), diag.Field(field)}
		var l diag.Location
		if loc != nil {
			l = loc(p)
		}
		add(diag.Diagnostic{
			Code: CodeConfig, Severity: diag.SeverityError, Location: l,
			Resource: r.ResourceID(), Path: p, Message: wrong,
		})
	}
}
