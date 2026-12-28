// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package httprule_test

import (
	"errors"
	"slices"
	"strings"
	"testing"

	"github.com/ravindu-rev/ruralz/internal/errcode"
	"github.com/ravindu-rev/ruralz/internal/grpc/descriptor"
	"github.com/ravindu-rev/ruralz/internal/grpc/httprule"
	"github.com/ravindu-rev/ruralz/internal/routematch"
)

// FuzzTemplate holds the template parser, the table and the expansion of
// variables to their promises on any template and path: a template is parsed
// or refused with one sentence under RZ-CFG-061, a table finds it for the
// paths that the words of the specification give it, and what its variables
// hold for such a path expands to a path that holds the same.
func FuzzTemplate(f *testing.F) {
	for _, seed := range [][2]string{
		{"/v1/{name=messages/*}", "/v1/messages/123456"},
		{"/v1/messages/{message_id}/{sub.subfield}", "/v1/messages/a%2Fb/%C3%A9"},
		{"/v1/{name=**}:undelete", "/v1/a%2Fb//c/:undelete"},
		{"/v1/{name=a%2Fb/*/**}", "/v1/a%2fb/%252F/x/"},
		{"/v1/a:b:c", "/v1/a:b:c"},
		{"/{a}/*/{b.c=x/**}", "/1/2/x"},
		{"/", "/"},
		{"/v1/%7E/{x}:%c3%a9", "/v1/~/%2E%2E:é"},
		{"/v1/" + strings.Repeat("\x14", 80), "/v1"},
	} {
		f.Add(seed[0], seed[1])
	}
	f.Fuzz(func(t *testing.T, text, path string) {
		template, err := httprule.ParseTemplate(text)
		if err != nil {
			var e *httprule.Error
			code, _ := errcode.CodeOf(err)
			if !errors.As(err, &e) || code != descriptor.CodeUnusable || template != nil {
				t.Fatalf("ParseTemplate(%q) = %v, %v, want an *Error under %s", text, template, err, descriptor.CodeUnusable)
			}
			if e.Msg == "" || len(e.Msg) > 2048 || strings.ContainsAny(e.Msg, "\r\n") {
				t.Errorf("ParseTemplate(%q) says %q, which is no short sentence", text, e.Msg)
			}
			return
		}
		if template.String() != text {
			t.Errorf("String() = %q, want %q", template.String(), text)
		}
		path, err = routematch.NormalizePath(path)
		if err != nil {
			return
		}
		binding := httprule.BindingOf("GET", template)
		table, err := httprule.NewTable([]*httprule.Binding{binding})
		if err != nil {
			t.Fatalf("NewTable of %q: %v", text, err)
		}
		found, answer := table.Find("GET", path)
		if want := (entry{binding: binding, segments: template.Segments()}).slowMatch(path); (answer == httprule.Found) != want || (found == binding) != want {
			t.Fatalf("Find(GET %s) = %v, %d, want a match of %q: %t", path, found, answer, text, want)
		}
		if other, answer := table.Find("PUT", path); other != nil || (answer == httprule.NoMethod) != (found != nil) {
			t.Errorf("Find(PUT %s) = %v, %d", path, other, answer)
		}
		if raw, ok := template.Match(path, nil); ok != (found != nil) || (!ok && len(raw) > 0) {
			t.Fatalf("Match(%s) of %q = %q, %t, want a match: %t", path, text, raw, ok, found != nil)
		}
		if found == nil || !template.Expandable() {
			return
		}
		held := values(t, template, path)
		again, bad := template.Expand(nil, held)
		if len(path) > httprule.MaxPath/3 && bad >= 0 {
			return
		}
		if bad >= 0 {
			t.Fatalf("Expand(%q) of %q has no path for value %d, want one like %s", held, text, bad, path)
		}
		if norm, err := routematch.NormalizePath(string(again)); err != nil || norm != string(again) {
			t.Errorf("Expand(%q) of %q = %s, which is not normal: %q, %v", held, text, again, norm, err)
		}
		if b, _ := table.Find("GET", string(again)); b != binding {
			t.Errorf("Expand(%q) of %q = %s, which the template does not match", held, text, again)
		} else if got := values(t, template, string(again)); !slices.Equal(got, held) {
			t.Errorf("the path %s that %q expands to holds %q", again, held, got)
		}
	})
}
