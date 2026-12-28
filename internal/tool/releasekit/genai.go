// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"github.com/ravindu-rev/ruralz/internal/milestone"
	"github.com/ravindu-rev/ruralz/internal/telemetry/catalog"
)

// genAIURL is the repository of the OpenTelemetry semantic conventions for
// generative AI.
const genAIURL = "https://github.com/open-telemetry/semantic-conventions-genai"

// genAINote returns the line of the release notes that names the commit of
// the gen_ai conventions whose names the spans of the release follow
// (docs/architecture/10-observability.md "gen_ai attributes and stability"),
// "" for a release serving s that serves no AI Route.
func genAINote(s milestone.Serving) string {
	if !s.Serves(milestone.Item{Milestone: 3, Track: milestone.AI}) {
		return ""
	}
	return "The `gen_ai` attributes of this release's spans follow the OpenTelemetry semantic conventions for generative AI at commit [`" +
		short(catalog.GenAICommit) + "`](" + genAIURL + "/tree/" + catalog.GenAICommit + ")."
}

// releasedGenAINote is genAINote of the release that this tree makes.
func releasedGenAINote() string { return genAINote(milestone.Released()) }
