// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

// Package openapi embeds the hand-authored OpenAPI 3.1 document of Ruralz
// Control's REST API (docs/reference/01-cli-and-api-surface.md "REST API
// on 8090"), which the API serves and a drift test holds to its routes
// and roles.
package openapi

import (
	"bytes"
	_ "embed"
)

//go:embed ruralz-control-v1.yaml
var document []byte

// Document returns the OpenAPI document.
func Document() []byte { return bytes.Clone(document) }
