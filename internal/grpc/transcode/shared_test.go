// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package transcode_test

import (
	"context"
	"errors"
	"sync"
	"testing"

	"github.com/ravindu-rev/ruralz/internal/grpc/descriptor/descriptortest"
	"github.com/ravindu-rev/ruralz/internal/grpc/transcode"
)

// TestSharedTranscoder has everybody who shares a set get one Transcoder, or the
// error of its rules, whoever asks first and however many ask at once.
func TestSharedTranscoder(t *testing.T) {
	good := descriptortest.Parse(t, descriptortest.Text(imports+forms))
	bad := descriptortest.Parse(t, descriptortest.Text(imports+`
		service S { rpc Do(Request) returns (Request) { option (google.api.http) = { get: "/{nobody}" }; } }
		message Request { string name = 1; }`))
	s := transcode.Share(good)
	if s.Set() != good {
		t.Error("Set() is another set than the one that is shared")
	}

	// The end of a context is that of one call.
	ended, cancel := context.WithCancel(t.Context())
	cancel()
	if tr, err := s.Transcoder(ended); tr != nil || !errors.Is(err, context.Canceled) {
		t.Errorf("Transcoder() with an ended context = %v, %v, want its error", tr, err)
	}

	got := make([]*transcode.Transcoder, 8)
	var wg sync.WaitGroup
	for i := range got {
		wg.Go(func() {
			tr, err := s.Transcoder(t.Context())
			if err != nil {
				t.Error(err)
			}
			got[i] = tr
		})
	}
	wg.Wait()
	for _, tr := range got {
		if tr == nil || tr != got[0] {
			t.Fatalf("the callers got the Transcoders %v, want one", got)
		}
	}
	// What is there needs no time any more.
	if tr, err := s.Transcoder(ended); tr != got[0] || err != nil {
		t.Errorf("Transcoder() with an ended context = %v, %v, want the one that is there", tr, err)
	}

	broken := transcode.Share(bad)
	_, first := broken.Transcoder(t.Context())
	checkError(t, first, "RZ-CFG-061", `the google.api.http rule of method "t.S.Do" binds the field "nobody" in the path, and message "t.Request" has no field "nobody"`)
	if tr, err := broken.Transcoder(t.Context()); tr != nil || err != first { //nolint:errorlint // One error for all.
		t.Errorf("the second call = %v, %v, want the error of the first one", tr, err)
	}
}
