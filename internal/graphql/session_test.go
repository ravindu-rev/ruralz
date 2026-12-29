// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package graphql

import (
	"testing"
	"time"

	"github.com/ravindu-rev/ruralz/pkg/config/v1alpha1"
)

// TestSessionOf checks the bounds of a session that a config sets, and those
// that it leaves out.
func TestSessionOf(t *testing.T) {
	t.Parallel()
	n := func(n int32) *int32 { return &n }
	d := func(d time.Duration) *v1alpha1.Duration { return (*v1alpha1.Duration)(&d) }
	const usual = 15 * time.Second
	for _, tt := range []struct {
		name   string
		config *v1alpha1.ValidationGraphQLConfig
		want   Session
	}{
		{"no config", nil, Session{Operations: 20, PerSecond: 10, KeepAlive: usual}},
		{"nothing set", &v1alpha1.ValidationGraphQLConfig{}, Session{Operations: 20, PerSecond: 10, KeepAlive: usual}},
		{"operations", &v1alpha1.ValidationGraphQLConfig{MaxSessionOperations: n(3)}, Session{Operations: 3, PerSecond: 10, KeepAlive: usual}},
		{"the rate", &v1alpha1.ValidationGraphQLConfig{SessionOperationsPerSecond: n(4)}, Session{Operations: 20, PerSecond: 4, KeepAlive: usual}},
		{"the silence", &v1alpha1.ValidationGraphQLConfig{KeepAlive: d(5 * time.Second)}, Session{Operations: 20, PerSecond: 10, KeepAlive: 5 * time.Second}},
		{"any silence", &v1alpha1.ValidationGraphQLConfig{KeepAlive: d(0)}, Session{Operations: 20, PerSecond: 10}},
		{
			"all", &v1alpha1.ValidationGraphQLConfig{MaxSessionOperations: n(100), SessionOperationsPerSecond: n(200), KeepAlive: d(time.Minute)},
			Session{Operations: 100, PerSecond: 200, KeepAlive: time.Minute},
		},
	} {
		if got := SessionOf(tt.config); got != tt.want {
			t.Errorf("SessionOf with %s = %+v, want %+v", tt.name, got, tt.want)
		}
	}
}

// TestSessionBy checks that the bounds of a session are the least that one of
// its Policies sets, each by itself.
func TestSessionBy(t *testing.T) {
	t.Parallel()
	of := func(operations, perSecond int) Rules {
		return Rules{Session: Session{Operations: operations, PerSecond: perSecond, KeepAlive: time.Second}}
	}
	for _, tt := range []struct {
		name  string
		rules []Rules
		want  Session
	}{
		{"no Policy", nil, Session{Operations: 20, PerSecond: 10, KeepAlive: 15 * time.Second}},
		{"one that allows more than the defaults", []Rules{of(50, 60)}, Session{Operations: 50, PerSecond: 60, KeepAlive: time.Second}},
		{"two", []Rules{of(5, 60), of(50, 6)}, Session{Operations: 5, PerSecond: 6, KeepAlive: time.Second}},
		{"the defaults and more", []Rules{DefaultRules(), of(50, 60)}, Session{Operations: 20, PerSecond: 10, KeepAlive: time.Second}},
	} {
		if got := SessionBy(tt.rules...); got != tt.want {
			t.Errorf("SessionBy with %s = %+v, want %+v", tt.name, got, tt.want)
		}
	}
}

// TestSilence checks how long a session may be silent to which several Policies apply: the
// least that one of them sets, in any order. With 0 one of them asks for nothing, so another
// one decides.
func TestSilence(t *testing.T) {
	t.Parallel()
	for _, tt := range []struct {
		name  string
		rules []time.Duration
		want  time.Duration
	}{
		{"one", []time.Duration{time.Minute}, time.Minute},
		{"none", []time.Duration{0}, 0},
		{"two", []time.Duration{5 * time.Second, time.Minute}, 5 * time.Second},
		{"one and none", []time.Duration{time.Minute, 0}, time.Minute},
		{"none twice", []time.Duration{0, 0}, 0},
		{"three", []time.Duration{time.Minute, 0, time.Second}, time.Second},
	} {
		var rules []Rules
		for _, d := range tt.rules {
			rules = append(rules, Rules{Session: Session{KeepAlive: d}})
		}
		for range rules {
			if got := SessionBy(rules...).KeepAlive; got != tt.want {
				t.Errorf("%s: a session may be silent for %v by %v, want %v", tt.name, got, rules, tt.want)
			}
			rules = append(rules[1:], rules[0])
		}
	}
}

// TestSessionRefusals checks the error for an operation past a bound of its
// session, which names the bound for the operator alone.
func TestSessionRefusals(t *testing.T) {
	t.Parallel()
	s := Session{Operations: 3, PerSecond: 4}
	for _, tt := range []struct {
		name        string
		err         *Error
		limit, text string
	}{
		{
			"too many", s.TooMany(), "maxSessionOperations",
			`{"message":"the session has 3 operations, as many as it may have at once","extensions":{"code":"RZ-RT-033"}}`,
		},
		{
			"too fast", s.TooFast(), "sessionOperationsPerSecond",
			`{"message":"the session begins more than 4 operations in a second","extensions":{"code":"RZ-RT-033"}}`,
		},
	} {
		if tt.err.Limit != tt.limit {
			t.Errorf("%s: the limit is %q, want %q", tt.name, tt.err.Limit, tt.limit)
		}
		if got := string(tt.err.Append(nil)); got != tt.text {
			t.Errorf("%s: the error is %s, want %s", tt.name, got, tt.text)
		}
	}
}
