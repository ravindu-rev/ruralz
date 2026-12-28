// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package lkg

import (
	"encoding/json"
	"slices"

	"github.com/ravindu-rev/ruralz/internal/config/pinned"
	"github.com/ravindu-rev/ruralz/pkg/config/v1alpha1"
)

// Artifacts returns what ruralz.canonical.v1 content needs of the Node's
// artifact cache, sorted, each once: the references of the OCI artifacts it
// names, which are the image of every Plugin, the bundle of every authz.opa
// and authz.cedar Policy and every image it pins, and the digest of every
// file it pins (docs/architecture/02-configuration-model.md "Content pinned
// by digest"). It is nil for content that does not decode, whose Revision
// never boots.
func Artifacts(content []byte) []string {
	var doc struct {
		Resources []struct {
			Kind string          `json:"kind"`
			Spec json.RawMessage `json:"spec"`
		} `json:"resources"`
	}
	if err := json.Unmarshal(content, &doc); err != nil {
		return nil
	}
	var out []string
	add := func(ref string) {
		if ref != "" {
			out = append(out, ref)
		}
	}
	for _, r := range doc.Resources {
		switch r.Kind {
		case string(v1alpha1.KindPlugin):
			var spec struct {
				Image string `json:"image"`
			}
			if err := json.Unmarshal(r.Spec, &spec); err == nil {
				add(spec.Image)
			}
		case string(v1alpha1.KindPolicy):
			var spec struct {
				Type   string          `json:"type"`
				Config json.RawMessage `json:"config"`
			}
			if err := json.Unmarshal(r.Spec, &spec); err != nil {
				continue
			}
			if spec.Type != string(v1alpha1.PolicyTypeAuthzOPA) && spec.Type != string(v1alpha1.PolicyTypeAuthzCedar) {
				continue
			}
			var cfg struct {
				Bundle string `json:"bundle"`
			}
			if err := json.Unmarshal(spec.Config, &cfg); err == nil {
				add(cfg.Bundle)
			}
		}
	}
	pins, err := pinned.InContent(content)
	if err != nil {
		return nil
	}
	for _, f := range pins.Files {
		add(f.Digest.String())
	}
	out = append(out, pins.Images...)
	slices.Sort(out)
	return slices.Compact(out)
}

// Artifacts returns what the Revisions candidate.json and lkg.json name,
// which a restart boots, need of the Node's artifact cache: it keeps that
// beside the active Revision's, since in Control mode Last-Known-Good can be
// older than the active Revision. A pointer that is absent or cannot be read
// adds none.
func (s *Store) Artifacts() []string {
	var out []string
	last := ""
	for _, name := range []string{CandidateFile, LKGFile} {
		e, err := s.read(name)
		if err != nil || e.Digest.String() == last {
			continue
		}
		last = e.Digest.String()
		out = append(out, Artifacts(e.Content)...)
	}
	slices.Sort(out)
	return slices.Compact(out)
}
