// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package httprule_test

import (
	"math/rand/v2"
	"testing"

	"google.golang.org/protobuf/reflect/protodesc"

	"github.com/ravindu-rev/ruralz/internal/grpc/descriptor"
	"github.com/ravindu-rev/ruralz/internal/grpc/descriptor/descriptortest"
	"github.com/ravindu-rev/ruralz/internal/grpc/httprule"
)

// TestRandomSources holds the sets of other tests to what they promise: the
// protobuf library takes every one of them, and every rule holds.
func TestRandomSources(t *testing.T) {
	bodies := map[httprule.BodyKind]int{}
	variables, additional, responses := 0, 0, 0
	for seed := range uint64(500) {
		source := descriptortest.Random(rand.New(rand.NewPCG(seed, 1))) //nolint:gosec // G404: a fixed seed, no secret.
		files := descriptortest.Files(t, source)
		if _, err := protodesc.NewFiles(files); err != nil {
			t.Fatalf("seed %d: the protobuf library refuses the source: %v\n%s", seed, err, source.Text)
		}
		set, err := descriptor.Parse(t.Context(), descriptortest.Encode(t, files), descriptor.Limits{})
		if err != nil {
			t.Fatalf("seed %d: %v\n%s", seed, err, source.Text)
		}
		all, err := httprule.CompileAll(t.Context(), set)
		if err != nil {
			t.Fatalf("seed %d: %v\n%s", seed, err, source.Text)
		}
		if _, err := httprule.NewTable(all); err != nil {
			t.Fatalf("seed %d: %v\n%s", seed, err, source.Text)
		}
		for _, b := range all {
			bodies[b.Body()]++
			variables += len(b.Template().Variables())
			additional += b.Index()
			if b.ResponseField() != nil {
				responses++
			}
		}
	}
	if bodies[httprule.BodyNone] < 100 || bodies[httprule.BodyAll] < 100 || bodies[httprule.BodyField] < 100 || variables < 500 || additional < 100 || responses < 100 {
		t.Errorf("the rules have %v bodies, %d variables, %d additional bindings and %d response bodies, which is little variety", bodies, variables, additional, responses)
	}
}
