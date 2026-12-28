// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package expr

// Residency is what the when of an AIModel candidate has to do with data
// residency (docs/architecture/06-ai-llm-gateway.md "Data residency
// routing"), as ruralz bundle audit tells it from the checked tree of the
// expression (docs/reference/01-cli-and-api-surface.md "Bundle audit").
type Residency struct {
	// Term reports a residency term: one that reads consumer.tags,
	// consumer.tier or route.
	Term bool
	// Others are the inputs that a residency term reads besides those
	// three, other than as a term of their own that narrows it with &&: a
	// variable, such as region, or a field of one, such as request.headers,
	// sorted and unique. A comparison of consumer with null is none.
	Others []string
}
