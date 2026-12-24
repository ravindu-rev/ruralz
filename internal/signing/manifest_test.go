// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package signing

import (
	"errors"
	"fmt"
	"reflect"
	"strings"
	"testing"

	"github.com/ravindu-rev/ruralz/internal/config/revision"
)

func TestParseManifest(t *testing.T) {
	a, b := revision.Sum([]byte("a")), revision.Sum([]byte("b"))
	blob := func(d revision.Digest) string {
		return fmt.Sprintf(`{"mediaType":"application/wasm","digest":%q,"size":3}`, d.String())
	}
	want := func(ds ...revision.Digest) []Descriptor {
		var out []Descriptor
		for _, d := range ds {
			out = append(out, Descriptor{MediaType: "application/wasm", Digest: d, Size: 3})
		}
		return out
	}
	for _, tc := range []struct {
		name, raw string
		mediaType string
		blobs     []Descriptor
	}{
		{
			"image manifest", `{"schemaVersion":2,"mediaType":"` + MediaTypeImageManifest + `","config":` + blob(a) + `,"layers":[` + blob(b) + `]}`,
			MediaTypeImageManifest, want(a, b),
		},
		{
			"no media type, one blob twice", `{"schemaVersion":2,"config":` + blob(a) + `,"layers":[` + blob(a) + `,` + blob(b) + `]}`,
			MediaTypeImageManifest, want(a, b),
		},
		{"index", `{"schemaVersion":2,"mediaType":"` + MediaTypeImageIndex + `","manifests":[` + blob(a) + `]}`, MediaTypeImageIndex, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := ParseManifest([]byte(tc.raw))
			if err != nil || got.MediaType != tc.mediaType || !reflect.DeepEqual(got.Blobs, tc.blobs) {
				t.Errorf("ParseManifest = %+v, %v, want %s with %+v", got, err, tc.mediaType, tc.blobs)
			}
		})
	}
	for name, raw := range map[string]string{
		"not JSON":        `x`,
		"not an object":   `[]`,
		"no config":       `{"schemaVersion":2,"layers":[]}`,
		"another digest":  `{"config":{"digest":"sha512:00","size":1}}`,
		"negative size":   `{"config":{"digest":"` + a.String() + `","size":-1}}`,
		"too many layers": `{"config":` + blob(a) + `,"layers":[` + strings.Repeat(blob(b)+",", maxArtifactLayers) + blob(b) + `]}`,
	} {
		if got, err := ParseManifest([]byte(raw)); !errors.Is(err, ErrArtifactLayout) {
			t.Errorf("%s: ParseManifest = %+v, %v, want ErrArtifactLayout", name, got, err)
		}
	}
}

func TestReferrersIndex(t *testing.T) {
	list := []Descriptor{
		{MediaType: MediaTypeImageManifest, Digest: revision.Sum([]byte("r1")), Size: 10, ArtifactType: MediaTypeSigstoreBundle, Annotations: map[string]string{"k": "v"}},
		{MediaType: MediaTypeImageManifest, Digest: revision.Sum([]byte("r2")), Size: 20, ArtifactType: MediaTypeSigstoreBundle},
	}
	raw, err := EncodeReferrers(list)
	if err != nil {
		t.Fatal(err)
	}
	if got, err := ParseReferrers(raw); err != nil || !reflect.DeepEqual(got, list) {
		t.Errorf("ParseReferrers(EncodeReferrers(list)) = %+v, %v, want %+v", got, err, list)
	}
	// A client reads an empty list only from an empty array.
	raw, err = EncodeReferrers(nil)
	if err != nil || !strings.Contains(string(raw), `"manifests":[]`) {
		t.Errorf("EncodeReferrers(nil) = %s, %v, want an empty array", raw, err)
	}
	for name, raw := range map[string]string{
		"not JSON":     `x`,
		"a manifest":   `{"schemaVersion":2,"mediaType":"` + MediaTypeImageManifest + `"}`,
		"other schema": `{"schemaVersion":1,"mediaType":"` + MediaTypeImageIndex + `"}`,
		"bad digest":   `{"schemaVersion":2,"mediaType":"` + MediaTypeImageIndex + `","manifests":[{"digest":"x"}]}`,
	} {
		if got, err := ParseReferrers([]byte(raw)); !errors.Is(err, ErrInvalidManifest) {
			t.Errorf("%s: ParseReferrers = %+v, %v, want ErrInvalidManifest", name, got, err)
		}
	}
}
