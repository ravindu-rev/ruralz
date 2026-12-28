// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package graphql

import (
	"testing"

	"github.com/ravindu-rev/ruralz/pkg/config/v1alpha1"
)

// TestSessionOf checks the bounds of a session that a config sets, and those
// that it leaves out.
func TestSessionOf(t *testing.T) {
	t.Parallel()
	n := func(n int32) *int32 { return &n }
	for _, tt := range []struct {
		name   string
		config *v1alpha1.ValidationGraphQLConfig
		want   Session
	}{
		{"no config", nil, Session{Operations: 20, PerSecond: 10}},
		{"nothing set", &v1alpha1.ValidationGraphQLConfig{}, Session{Operations: 20, PerSecond: 10}},
		{"operations", &v1alpha1.ValidationGraphQLConfig{MaxSessionOperations: n(3)}, Session{Operations: 3, PerSecond: 10}},
		{"the rate", &v1alpha1.ValidationGraphQLConfig{SessionOperationsPerSecond: n(4)}, Session{Operations: 20, PerSecond: 4}},
		{"both", &v1alpha1.ValidationGraphQLConfig{MaxSessionOperations: n(100), SessionOperationsPerSecond: n(200)}, Session{Operations: 100, PerSecond: 200}},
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
		return Rules{Session: Session{Operations: operations, PerSecond: perSecond}}
	}
	for _, tt := range []struct {
		name  string
		rules []Rules
		want  Session
	}{
		{"no Policy", nil, Session{Operations: 20, PerSecond: 10}},
		{"one that allows more than the defaults", []Rules{of(50, 60)}, Session{Operations: 50, PerSecond: 60}},
		{"two", []Rules{of(5, 60), of(50, 6)}, Session{Operations: 5, PerSecond: 6}},
		{"the defaults and more", []Rules{DefaultRules(), of(50, 60)}, Session{Operations: 20, PerSecond: 10}},
	} {
		if got := SessionBy(tt.rules...); got != tt.want {
			t.Errorf("SessionBy with %s = %+v, want %+v", tt.name, got, tt.want)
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
