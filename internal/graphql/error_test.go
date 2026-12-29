// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package graphql

import (
	"errors"
	"maps"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/ravindu-rev/ruralz/internal/errcode"
	"github.com/ravindu-rev/ruralz/internal/graphql/syntax"
)

// TestErrorAnswer checks the GraphQL answer of a refusal and its status, for
// each code.
func TestErrorAnswer(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name   string
		err    Error
		status int
		body   string
	}{
		{"a refusal at a place", Error{Code: CodeRefused, Message: `a "b"`, Position: syntax.Position{Line: 3, Column: 7}}, http.StatusBadRequest, `{"errors":[{"message":"a \"b\"","locations":[{"line":3,"column":7}],"extensions":{"code":"RZ-RT-033"}}]}`},
		{"a refusal without one", Error{Code: CodeRefused, Message: "a"}, http.StatusBadRequest, `{"errors":[{"message":"a","extensions":{"code":"RZ-RT-033"}}]}`},
		{"a body that is no JSON", Error{Code: CodeNotJSON, Message: "a"}, http.StatusBadRequest, `{"errors":[{"message":"a","extensions":{"code":"RZ-RT-028"}}]}`},
		{"an operation beyond the prefix", Error{Code: CodeBeyondPrefix, Message: "a"}, http.StatusRequestEntityTooLarge, `{"errors":[{"message":"a","extensions":{"code":"RZ-RT-032"}}]}`},
		{"a request that grows too large", Error{Code: CodeTooLarge, Message: "a"}, http.StatusRequestEntityTooLarge, `{"errors":[{"message":"a","extensions":{"code":"RZ-RT-003"}}]}`},
		{"a result without a value", Error{Code: CodeResult, Message: "a"}, http.StatusBadGateway, `{"errors":[{"message":"a","extensions":{"code":"RZ-RT-015"}}]}`},
		{"a first event over the cap", Error{Code: CodeChunk, Message: "a"}, http.StatusBadGateway, `{"errors":[{"message":"a","extensions":{"code":"RZ-RT-013"}}]}`},
		{"an unknown hash", Error{Code: CodeQueryNotFound, Message: messageQueryNotFound}, http.StatusOK, `{"errors":[{"message":"PersistedQueryNotFound","extensions":{"code":"PERSISTED_QUERY_NOT_FOUND"}}]}`},
		{"a hash where none is taken", Error{Code: CodeQueryNotSupported, Message: messageQueryNotSupported}, http.StatusOK, `{"errors":[{"message":"PersistedQueryNotSupported","extensions":{"code":"PERSISTED_QUERY_NOT_SUPPORTED"}}]}`},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			if s := tt.err.Status(); s != tt.status {
				t.Errorf("Status() = %d, want %d", s, tt.status)
			}
			if b := string(tt.err.AppendResult(nil)); b != tt.body {
				t.Errorf("AppendResult = %s, want %s", b, tt.body)
			}
		})
	}
}

// TestErrorStatusIsTheRegistered checks that each registered code an Error
// has gives the status the registry gives it.
func TestErrorStatusIsTheRegistered(t *testing.T) {
	t.Parallel()
	for _, code := range []string{CodeNotJSON, CodeBeyondPrefix, CodeRefused, CodeTooLarge, CodeResult, CodeUpstream, CodeChunk} {
		c, ok := errcode.Lookup(code)
		if !ok {
			t.Errorf("%s is not registered", code)
			continue
		}
		want := c.StatusNote
		if c.Status != 0 {
			want = strconv.Itoa(c.Status)
		}
		if got := strconv.Itoa((&Error{Code: code}).Status()); !strings.HasPrefix(want, got) {
			t.Errorf("%s: Status() = %s, and the registry says %s", code, got, want)
		}
	}
}

// TestErrorText checks the text of an Error, and that it leads to what it
// wraps.
func TestErrorText(t *testing.T) {
	t.Parallel()
	cause := errors.New("no connection")
	e := &Error{Code: CodeRefused, Message: "a", Position: syntax.Position{Line: 1, Column: 2}, Cause: cause}
	if got, want := e.Error(), "RZ-RT-033: a at 1:2"; got != want {
		t.Errorf("Error() = %q, want %q", got, want)
	}
	if !errors.Is(e, cause) {
		t.Error("the error does not lead to its cause")
	}
	if got, want := e.Explain(), "a: no connection"; got != want {
		t.Errorf("Explain() = %q, want %q", got, want)
	}
	if got := string(e.AppendResult(nil)); strings.Contains(got, "connection") {
		t.Errorf("a client gets the cause: %s", got)
	}
	if got, want := (&Error{Message: "a"}).Explain(), "a"; got != want {
		t.Errorf("Explain() without a cause = %q, want %q", got, want)
	}
}

// TestAnswer checks the response that a refusal is, and the code that a Node
// records of it: none for the answers of the persisted queries protocol.
func TestAnswer(t *testing.T) {
	t.Parallel()
	for _, tt := range []struct {
		name     string
		e        *Error
		accept   []string
		status   int
		media    string
		body     string
		recorded string
	}{
		{
			"a refusal", refuse("no"),
			[]string{MediaTypeResult},
			http.StatusBadRequest, MediaTypeResult,
			`{"errors":[{"message":"no","extensions":{"code":"RZ-RT-033"}}]}`, CodeRefused,
		},
		{
			"a refusal beyond the prefix", &Error{Code: CodeBeyondPrefix, Message: "no"}, nil, http.StatusRequestEntityTooLarge, MediaTypeJSON,
			`{"errors":[{"message":"no","extensions":{"code":"RZ-RT-032"}}]}`, CodeBeyondPrefix,
		},
		{
			"an unknown hash", Unknown(), nil, http.StatusOK, MediaTypeJSON,
			`{"errors":[{"message":"PersistedQueryNotFound","extensions":{"code":"PERSISTED_QUERY_NOT_FOUND"}}]}`, "",
		},
		{
			"a hash that no one takes", Unknown(Rules{}),
			[]string{"*/*"},
			http.StatusOK, MediaTypeJSON,
			`{"errors":[{"message":"PersistedQueryNotSupported","extensions":{"code":"PERSISTED_QUERY_NOT_SUPPORTED"}}]}`, "",
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			status, header, body := tt.e.Answer(tt.accept)
			want := http.Header{"Content-Type": {tt.media}, "Cache-Control": {"no-store"}}
			if status != tt.status || !maps.EqualFunc(header, want, slices.Equal) || string(body) != tt.body {
				t.Errorf("Answer = %d, %v, %s, want %d, %v, %s", status, header, body, tt.status, want, tt.body)
			}
			if got := tt.e.Registered(); got != tt.recorded {
				t.Errorf("Registered() = %q, want %q", got, tt.recorded)
			}
		})
	}
}

// TestErrorAppendWithoutCode checks the one error without extensions: a word of the
// Node that refuses no operation.
func TestErrorAppendWithoutCode(t *testing.T) {
	t.Parallel()
	if got, want := string((&Error{Message: "no"}).Append([]byte("["))), `[{"message":"no"}`; got != want {
		t.Errorf("Append = %s, want %s", got, want)
	}
}

// TestAcceptsEvents checks which clients take a stream of events, the ones that say so by
// its own name, and which of them take nothing else.
func TestAcceptsEvents(t *testing.T) {
	t.Parallel()
	for _, tt := range []struct {
		name   string
		accept []string
		// want says that the client takes events, and alone that it takes nothing else.
		want, alone bool
	}{
		{"no Accept", nil, false, false},
		{"an empty one", []string{""}, false, false},
		{"anything", []string{"*/*"}, false, false},
		{"text/*", []string{"text/*"}, false, false},
		{"a result", []string{"application/graphql-response+json, application/json"}, false, false},
		{"events", []string{"text/event-stream"}, true, true},
		{"events with parameters", []string{" Text/Event-Stream ; charset=utf-8;q=0.5 "}, true, true},
		{"events among empty elements", []string{"", ", text/event-stream,"}, true, true},
		{"events twice", []string{"text/event-stream", "text/event-stream;q=0.1"}, true, true},
		{"events and nothing else that is not refused", []string{"text/event-stream, */*;q=0, application/json;q=0.0"}, true, true},
		{"events before a result", []string{"text/event-stream, application/json;q=0.1"}, true, false},
		{"events before anything", []string{"text/event-stream", "*/*;q=0.1"}, true, false},
		{"events among others", []string{"application/json", "text/html, Text/Event-Stream;q=0.5"}, true, false},
		{"events refused", []string{"application/json, text/event-stream;q=0"}, false, false},
		{"nothing but events refused", []string{"text/event-stream;q=0"}, false, false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			if got := AcceptsEvents(tt.accept); got != tt.want {
				t.Errorf("AcceptsEvents(%q) = %t, want %t", tt.accept, got, tt.want)
			}
			if got := OnlyEvents(tt.accept); got != tt.alone {
				t.Errorf("OnlyEvents(%q) = %t, want %t", tt.accept, got, tt.alone)
			}
		})
	}
}

// TestResultMediaType checks which media type answers which Accept.
func TestResultMediaType(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name   string
		accept []string
		want   string
	}{
		{"no Accept", nil, MediaTypeJSON},
		{"anything", []string{"*/*"}, MediaTypeJSON},
		{"application/*", []string{"application/*"}, MediaTypeJSON},
		{"JSON alone", []string{"application/json"}, MediaTypeJSON},
		{"the GraphQL type", []string{"application/graphql-response+json"}, MediaTypeResult},
		{"the GraphQL type among others", []string{"text/html", "application/json;q=0.9, Application/GraphQL-Response+JSON ; charset=utf-8;q=0.8"}, MediaTypeResult},
		{"the GraphQL type refused", []string{"application/graphql-response+json;q=0, application/json"}, MediaTypeJSON},
		{"the GraphQL type refused with zeros", []string{"application/graphql-response+json; Q=0.000"}, MediaTypeJSON},
		{"the least quality that is not zero", []string{"application/graphql-response+json;q=0.001"}, MediaTypeResult},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			if got := ResultMediaType(tt.accept); got != tt.want {
				t.Errorf("ResultMediaType(%q) = %q, want %q", tt.accept, got, tt.want)
			}
		})
	}
}
