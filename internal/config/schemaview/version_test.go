// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package schemaview

import (
	"strings"
	"testing"

	"github.com/ravindu-rev/ruralz/internal/config/tree"
	"github.com/ravindu-rev/ruralz/internal/testkit/versions"
	"github.com/ravindu-rev/ruralz/pkg/config/v1alpha1"
	"github.com/ravindu-rev/ruralz/pkg/config/v1beta1"
)

// TestVersionsValidateAlike validates every document of everyDoc in each
// apiVersion with the view of that version: the same findings at the same
// places, for the same work and memory. The bounds the other tests of this
// package prove on the view of ruralz/v1alpha1 are therefore those of every
// view, and of a Bundle that mixes the versions, whose resources are
// validated one by one.
func TestVersionsValidateAlike(t *testing.T) {
	s, err := embedded()
	if err != nil {
		t.Fatal(err)
	}
	// check returns the findings, then the work units, the steps and texts
	// held at once and the secret findings pending at once.
	check := func(t *testing.T, apiVersion, src string, limit int) (string, [3]int) {
		t.Helper()
		files := &tree.FileTable{}
		body, stripped := strings.CutPrefix(src, "stripped:")
		res := resourceAsWritten(t, files, "r.json", body)
		if stripped {
			stripPositions(res)
		}
		v, ok := s.View(apiVersion)
		if !ok || res.APIVersion != apiVersion {
			t.Fatalf("a resource in %q for the view of %q", res.APIVersion, apiVersion)
		}
		m := v.check(res, files, limit, Options{Yield: func() {}})
		return strings.ReplaceAll(texts(m.result()), apiVersion, v1alpha1.APIVersion), [3]int{m.work.total, m.memo.peak, m.secretPeak}
	}
	n := 0
	for name, src := range everyDoc(t) {
		src = versions.In(v1alpha1.APIVersion, src)
		// The space keeps every later position of the line.
		newer := strings.ReplaceAll(src, `"`+v1alpha1.APIVersion+`"`, `"`+v1beta1.APIVersion+`" `)
		if newer == src {
			continue // a document that names no apiVersion.
		}
		n++
		for _, limit := range []int{MaxDiagnostics, memoryCap} {
			want, before := check(t, v1alpha1.APIVersion, src, limit)
			got, after := check(t, v1beta1.APIVersion, newer, limit)
			if got != want {
				t.Errorf("%s at cap %d: ruralz/v1beta1 gives\n%s\nruralz/v1alpha1\n%s", name, limit, got, want)
			}
			for i, what := range []string{"work units", "steps and texts held at once", "secret findings pending at once"} {
				// The validator reports the errors of one object in map order,
				// which the comparisons that sort them depend on.
				if spread := before[i]/4 + 16; after[i] > before[i]+spread || after[i] < before[i]-spread {
					t.Errorf("%s at cap %d: %d %s in ruralz/v1beta1, %d in ruralz/v1alpha1", name, limit, after[i], what, before[i])
				}
			}
		}
	}
	if n < 40 {
		t.Errorf("%d documents compared, want nearly every one of everyDoc", n)
	}
}
