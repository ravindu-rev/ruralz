// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package v1alpha1

// PinnedContent names content that is no resource, such as a supergraph, by
// a digest: exactly one of a file with its digest and an OCI image reference
// that holds one. The pin is part of the Revision; the content travels
// beside it. Content that does not hash to its pin is RZ-CFG-027, and
// content that is unavailable or cannot be verified RZ-CFG-063. Planned
// (M3: gRPC and GraphQL).
// +ruralz:exactlyOneOf=file,image
// +ruralz:exactlyOneOf=digest,image
type PinnedContent struct {
	// File is a path relative to the Bundle root, with / separators and no empty, . or .. segment (RZ-CFG-005); it needs digest. The file is never read as configuration, so one that ends in .json, .yaml or .yml needs a .ruralzignore entry.
	// +ruralz:impact=security
	// +ruralz:since=2
	File string `json:"file,omitempty"`
	// Digest is the SHA-256 digest of the file's bytes, sha256: and 64 hexadecimal digits; with file only, and required there.
	// +ruralz:pattern=^sha256:[0-9a-f]{64}$
	// +ruralz:impact=security
	// +ruralz:since=2
	Digest string `json:"digest,omitempty"`
	// Image is an OCI artifact of one layer holding the content, pinned by digest, as in registry.example/graphs/shop:1.2@sha256:<64 hex>; the tag is informational. It is fetched by digest and verified under the Plugin trust policy.
	// +ruralz:pattern=^[^\s@]+/[^\s@]+@sha256:[0-9a-f]{64}$
	// +ruralz:impact=security
	// +ruralz:since=2
	Image string `json:"image,omitempty"`
}
