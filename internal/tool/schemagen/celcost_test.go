// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"errors"
	"math"
	"strings"
	"testing"
)

// costSchema is the value the rules of the cost tests read.
const costSchema = `{"type": "object", "required": ["name"], "properties": {
  "name": {"type": "string"}, "short": {"type": "string", "maxLength": 63},
  "mode": {"type": "string", "enum": ["a", "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"]},
  "min": {"type": "integer"}, "max": {"type": "integer"}, "ratio": {"type": "number"}, "on": {"type": "boolean"},
  "size": {"x-kubernetes-int-or-string": true},
  "any": {"x-kubernetes-preserve-unknown-fields": true},
  "tags": {"type": "array", "items": {"type": "string"}},
  "few": {"type": "array", "maxItems": 8, "items": {"type": "string", "maxLength": 16}},
  "ports": {"type": "array", "items": {"type": "object", "required": ["name", "port"], "properties": {
    "name": {"type": "string"}, "port": {"type": "integer"}, "tls": {"type": "boolean"}}}},
  "fewPorts": {"type": "array", "maxItems": 16, "items": {"type": "object", "required": ["name", "port"], "properties": {
    "name": {"type": "string", "maxLength": 63}, "port": {"type": "integer"}, "tls": {"type": "boolean"}}}},
  "labels": {"type": "object", "additionalProperties": {"type": "string"}},
  "fewLabels": {"type": "object", "maxProperties": 10, "additionalProperties": {"type": "string", "maxLength": 20}},
  "inner": {"type": "object", "properties": {"namespace": {"type": "string"}, "x-y": {"type": "string"},
    "deep": {"type": "object", "properties": {"x": {"type": "integer"}}}}},
  "open": {"type": "object", "x-kubernetes-preserve-unknown-fields": true}
}}`

// TestRuleCost holds the bound against the estimate the API server's own
// library, k8s.io/apiextensions-apiserver v0.37.4, gives for each rule: a
// bound below it would let through a rule the API server refuses with its
// whole CustomResourceDefinition, and one far above it would keep a cheap
// rule out.
func TestRuleCost(t *testing.T) {
	cases := []struct {
		rule string
		api  uint64
	}{
		{"true", 0},
		{"self.on", 2},
		{"!self.on", 3},
		{"has(self.on) && self.on", 3},
		{"has(self.inner.deep.x)", 3},
		{"self.inner.deep.x + 1 > 2", 6},
		{"self.min <= self.max", 5},
		{"self.min + self.max * 2 - 1 > 0", 8},
		{"-self.min < 0", 4},
		{"self.min % 2 == 0", 4},
		{"self.ratio > 0.5", 3},
		{"self.name == 'abc'", 3},
		{"self.name != self.short", 30},
		{"self.name == self.name", 314577},
		{"self.mode == 'a'", 3},
		{"self.mode == self.short", 8},
		{"self.size == 'abc'", 3},
		{"self.name.size() > 3", 4},
		{"size(self.name) > 3", 4},
		{"self.name + self.short == 'x'", 314603},
		{"self.name.startsWith('abc')", 3},
		{"self.name.startsWith(self.short)", 30},
		{"self.name.endsWith(self.name)", 314577},
		{"self.short.contains('abcdefghijklmnop')", 54},
		{"self.name.contains(self.name)", 98956172333},
		{"self.short.matches('^[a-z0-9]([-a-z0-9]*[a-z0-9])?$')", 210},
		{"self.name.matches('^[a-z]+$')", 629148},
		{"self.mode in ['a', 'b', 'c']", 15},
		{"'a' in self.tags", 1048577},
		{"'a' in self.labels", 3},
		{"self.name in self.few", 12},
		{"self.tags.size() == 1", 4},
		{"self.tags[0] == 'a'", 4},
		{"self.labels['a'] == 'b'", 4},
		{"self.tags.all(t, t != '')", 4194303},
		{"self.tags.exists(t, t == 'abc')", 6291453},
		{"self.tags.exists_one(t, t.startsWith('abc'))", 4194304},
		{"self.few.all(t, t.matches('^[a-z]+$'))", 147},
		{"self.few.all(t, self.few.exists_one(u, u == t))", 763},
		{"self.ports.all(p, self.ports.exists_one(q, q.port == p.port))", 122672693926},
		{"self.fewPorts.all(p, self.fewPorts.exists_one(q, q.port == p.port))", 1651},
		{"self.fewPorts.all(p, !has(p.tls) || p.port == 443)", 115},
		{"self.ports.filter(p, has(p.tls) && p.tls).size() <= 1", 2287807},
		{"self.fewPorts.filter(p, p.port > 1).all(p, p.name != 'x')", 366},
		{"self.fewPorts.map(p, p.name).all(n, n.startsWith('a'))", 318},
		{"self.fewPorts.map(p, p.port > 5, p.name).size() < 4", 287},
		{"self.tags.map(t, t + 'x').size() > 1", 329867014965},
		{"self.labels.all(k, k.startsWith('a'))", 1966078},
		{"self.fewLabels.all(k, k != 'x' && self.fewLabels[k] != 'y')", 93},
		{"[self.name, self.short].all(s, s != 'x')", 23},
		{"[has(self.on), has(self.min), has(self.max)].exists_one(x, x)", 24},
		{"[has(self.on), has(self.min), has(self.max)].filter(x, x).size() == 1", 68},
		{"(has(self.on) ? 1 : 0) + (has(self.min) ? 1 : 0) + (has(self.max) ? 1 : 0) == 1", 6},
		{"self.on ? self.name == 'abcdefghijklmnopqrstuvwxyz' : self.short == 'x'", 7},
		{"(self.on ? self.name : self.short) == self.name", 314579},
		{"(self.tags + self.few).size() > 1", 7},
		{"(self.few + self.few).all(x, x != 'a')", 70},
		{`r'a\d' == self.name`, 3},
		{`"""a'b""" == self.name`, 3},
	}
	self := jsonValue(t, costSchema)
	for _, c := range cases {
		lowered, cost, err := lowerRule(c.rule, self)
		if err != nil {
			t.Errorf("%s: %v", c.rule, err)
			continue
		}
		if cost < c.api || cost > 2*c.api+2 {
			t.Errorf("%s: cost %d, want %d to %d", c.rule, cost, c.api, 2*c.api+2)
		}
		if lowered != c.rule {
			t.Errorf("%s: rewritten to %s", c.rule, lowered)
		}
	}
}

// TestRuleRenames checks that a rule reaches a field whose name CEL cannot
// hold, or reserves, under the name Kubernetes gives it.
func TestRuleRenames(t *testing.T) {
	self := jsonValue(t, costSchema)
	cases := []struct{ rule, want string }{
		{"self.inner.namespace == 'default'", "self.inner.__namespace__ == 'default'"},
		{"self.inner.__namespace__ == 'default'", "self.inner.__namespace__ == 'default'"},
		{"self.inner.x__dash__y == self.inner.namespace", "self.inner.x__dash__y == self.inner.__namespace__"},
		{"has(self.inner.namespace) && self.inner.namespace != 'namespace'", "has(self.inner.__namespace__) && self.inner.__namespace__ != 'namespace'"},
	}
	for _, c := range cases {
		if got, _, err := lowerRule(c.rule, self); err != nil || got != c.want {
			t.Errorf("lowerRule(%s) = %s, %v, want %s", c.rule, got, err, c.want)
		}
	}
	names := []struct {
		prop, want string
		ok         bool
	}{
		{"name", "name", true},
		{"in", "__in__", true},
		{"a.b", "a__dot__b", true},
		{"a/b-c", "a__slash__b__dash__c", true},
		{"a__b", "a__underscores__b", true},
		{"2xx", "", false},
		{"a b", "", false},
		{"", "", false},
	}
	for _, c := range names {
		if got, ok := celName(c.prop); got != c.want || ok != c.ok {
			t.Errorf("celName(%q) = %q, %v, want %q, %v", c.prop, got, ok, c.want, c.ok)
		}
	}
}

// TestRuleRefusals checks which rules run only in Ruralz Control, with the
// reason the generated list prints, and which fail generation.
func TestRuleRefusals(t *testing.T) {
	self := jsonValue(t, costSchema)
	cases := []struct {
		rule, want  string
		controlOnly bool
	}{
		{"request.path == '/'", "reads the variable request, which only Ruralz has", true},
		{"self.ratio >= double(1)", "calls double(), whose cost", true},
		{"self.name.lowerAscii() == 'a'", "calls lowerAscii(), whose cost", true},
		{"self.tags == self.few", "compares whole lists or objects", true},
		{"self.inner != self.open", "compares whole lists or objects", true},
		{"[1] == [1]", "compares whole lists or objects", true},
		{"{'a': 1}.size() == 1", "builds a map", true},
		{"self.any == 1", "reads any, a value of any type", true},
		{"self.open.x == 1", "reads x inside a value the CRD stores without a schema", true},
		{"self.missing", "reads the field missing, which its schema does not have", false},
		{"self.name.size", "reads the field size", false},
		{"self.on.all(x, x)", "reads an element of a value that is no list or map", false},
		{"self.min[0] == 1", "reads an element of a value that is no list or map", false},
		{"self.min <=", "a rule ends early", false},
		{"self.min self.max", `unexpected "self" in a rule`, false},
		{"(self.on", "a rule ends early", false},
		{"[1, 2", "a rule ends early", false},
		{"self.on ? 1", "a rule ends early", false},
		{"self.name == 'abc", "a string in a rule has no end", false},
		{"self.min & 1", `unexpected "&" in a rule`, false},
		{"self.tags.all(1, true)", `unexpected "1" in a rule`, false},
		{"", "a rule ends early", false},
	}
	for _, c := range cases {
		_, _, err := lowerRule(c.rule, self)
		if err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%q: err = %v, want %q", c.rule, err, c.want)
			continue
		}
		if _, ok := errors.AsType[controlOnlyError](err); ok != c.controlOnly {
			t.Errorf("%q: %v is control-only: %v, want %v", c.rule, err, ok, c.controlOnly)
		}
	}
}

// TestCostSaturates checks that an estimate past 64 bits stays over every
// budget instead of wrapping to a small one.
func TestCostSaturates(t *testing.T) {
	if got := addCost(math.MaxUint64, 2, 5); got != math.MaxUint64 {
		t.Errorf("addCost past the maximum = %d", got)
	}
	if got := mulCost(math.MaxUint64/2, 3); got != math.MaxUint64 {
		t.Errorf("mulCost past the maximum = %d", got)
	}
	if got := mulCost(0, 7) + mulCost(7, 0); got != 0 {
		t.Errorf("mulCost by zero = %d", got)
	}
	self := jsonValue(t, costSchema)
	_, cost, err := lowerRule("self.tags.all(a, self.tags.all(b, self.tags.all(c, self.tags.all(d, a + b == c + d))))", self)
	if err != nil || cost != math.MaxUint64 {
		t.Errorf("four nested loops cost %d, %v, want the largest", cost, err)
	}
}
