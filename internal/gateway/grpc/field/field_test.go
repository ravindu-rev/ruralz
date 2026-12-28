// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package field

import (
	"maps"
	"net/http"
	"reflect"
	"slices"
	"testing"
)

func TestName(t *testing.T) {
	for _, tc := range []struct {
		in, want string
		ok       bool
	}{
		{"X-Request-Id", "x-request-id", true},
		{"x_trace.id-1", "x_trace.id-1", true},
		{"Grpc-Trace-Bin", "grpc-trace-bin", true},
		{"Grpc-Previous-Rpc-Attempts", "grpc-previous-rpc-attempts", true},
		{"Authorization", "authorization", true},
		{"", "", false},
		{"X-Name!", "", false},
		{"X-Naïve", "", false},
		{"Content-Type", "", false},
		{"Te", "", false},
		{"User-Agent", "", false},
		{"Grpc-Timeout", "", false},
		{"Grpc-Status-Details-Bin", "", false},
		{"Connect-Timeout-Ms", "", false},
		{"Connect-Anything", "", false},
		{"X-Grpc-Web", "", false},
	} {
		got, ok := Name(tc.in)
		if got != tc.want || ok != tc.ok {
			t.Errorf("Name(%q) = %q, %v, want %q, %v", tc.in, got, ok, tc.want, tc.ok)
		}
	}
}

func TestMetadata(t *testing.T) {
	h := http.Header{
		"X-Text":       {"one", "two words"},
		"X-Mixed":      {"good", "caf\xc3\xa9", "tab\tin", "again"},
		"X-Bad":        {"\x00"},
		"X-Key-Bin":    {"AAEC", "AQ==,Ag", " /w== , +w"},
		"X-Broken-Bin": {"not base64!"},
		"X-Partly-Bin": {"!", "QQ"},
		"X-Empty-Bin":  {""},
		"X-Empty":      {""},
		"Bad!Name":     {"v"},
		"Content-Type": {"application/grpc"},
		"Grpc-Timeout": {"1S"},
	}
	want := map[string][]string{
		"x-text":       {"one", "two words"},
		"x-mixed":      {"good", "again"},
		"x-key-bin":    {"\x00\x01\x02", "\x01", "\x02", "\xff", "\xfb"},
		"x-partly-bin": {"A"},
		"x-empty-bin":  {""},
		"x-empty":      {""},
	}
	in := maps.Clone(h)
	if got := Metadata(h); !reflect.DeepEqual(got, want) {
		t.Errorf("Metadata() = %q, want %q", got, want)
	}
	if !reflect.DeepEqual(h, in) || h["X-Mixed"][1] != "caf\xc3\xa9" {
		t.Errorf("Metadata changed its header to %q", h)
	}
}

func TestAdd(t *testing.T) {
	h := http.Header{"X-Text": {"first"}}
	Add(h, map[string][]string{
		"x-text":       {"second"},
		"x-key-bin":    {"\x00\x01\x02", "\xff"},
		"x-bad":        {"\x7f"},
		"content-type": {"application/grpc"},
		"grpc-status":  {"0"},
		":authority":   {"a"},
		"UPPER":        {"v"},
	})
	want := http.Header{"X-Text": {"first", "second"}, "X-Key-Bin": {"AAEC", "/w"}, "Upper": {"v"}}
	if !reflect.DeepEqual(h, want) {
		t.Errorf("Add() = %q, want %q", h, want)
	}
}

// TestAddOwnsValues proves that a header Add filled can be appended to without
// a write into the metadata it came from.
func TestAddOwnsValues(t *testing.T) {
	values := append(make([]string, 0, 4), "one")
	h := http.Header{}
	Add(h, map[string][]string{"x-a": values})
	h["X-A"] = append(h["X-A"], "two")
	if got := values[:2][1]; got != "" {
		t.Errorf("an append to the header wrote %q into the metadata", got)
	}
}

func TestClean(t *testing.T) {
	h := http.Header{
		"X-Text":           {"one", "caf\xc3\xa9"},
		"X-Bad":            {"\x01"},
		"X-Key-Bin":        {"AAEC,/w==", "!"},
		"X-Broken-Bin":     {"%"},
		"Bad!Name":         {"v"},
		"Content-Type":     {"application/grpc"},
		"Content-Encoding": {"caf\xc3\xa9"},
	}
	Clean(h)
	want := http.Header{
		"X-Text":           {"one"},
		"X-Key-Bin":        {"AAEC", "/w"},
		"Content-Type":     {"application/grpc"},
		"Content-Encoding": {"caf\xc3\xa9"},
	}
	if !reflect.DeepEqual(h, want) {
		t.Errorf("Clean() = %q, want %q", h, want)
	}
}

// FuzzMetadata proves that whatever fields a peer sends, what is taken for
// metadata is what gRPC can carry, and that it survives the way back into
// fields and out of them again.
func FuzzMetadata(f *testing.F) {
	f.Add("X-Text", "one", "two")
	f.Add("X-Key-Bin", "AAEC,AQ==", "!")
	f.Add("Content-Type", "application/grpc", "")
	f.Add("X-Naïve", "a", "b")
	f.Fuzz(func(t *testing.T, name, a, b string) {
		md := Metadata(http.Header{name: {a, b}})
		for key, values := range md {
			if again, ok := Name(key); !ok || again != key {
				t.Fatalf("Metadata gave the name %q", key)
			}
			if len(values) == 0 {
				t.Fatalf("Metadata gave %q without a value", key)
			}
		}
		h := http.Header{}
		Add(h, md)
		if got := Metadata(h); len(md) > 0 && !maps.EqualFunc(got, md, slices.Equal) {
			t.Fatalf("Metadata(Add(%q)) = %q", md, got)
		}
		cleaned := http.Header{name: {a, b}}
		Clean(cleaned)
		if got := Metadata(cleaned); !maps.EqualFunc(got, md, slices.Equal) {
			t.Fatalf("Metadata after Clean = %q, want %q", got, md)
		}
	})
}
