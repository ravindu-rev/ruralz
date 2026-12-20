// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

// Package validate holds the graphql-go-tools calls of the GraphQL study's
// validation-only size probe: parsing, normalizing and validating an
// operation without planning, the package set Ruralz Control and the CLI
// would link were supergraph planning errors left to Nodes.
package validate

import (
	"errors"

	"github.com/wundergraph/graphql-go-tools/v2/pkg/astnormalization"
	"github.com/wundergraph/graphql-go-tools/v2/pkg/astparser"
	"github.com/wundergraph/graphql-go-tools/v2/pkg/asttransform"
	"github.com/wundergraph/graphql-go-tools/v2/pkg/astvalidation"
)

// Operation parses, normalizes and validates operation against the API
// schema.
func Operation(apiSchema, operation string) error {
	def, report := astparser.ParseGraphqlDocumentString(apiSchema)
	if report.HasErrors() {
		return errors.New(report.Error())
	}
	if err := asttransform.MergeDefinitionWithBaseSchema(&def); err != nil {
		return err
	}
	op, report := astparser.ParseGraphqlDocumentString(operation)
	if report.HasErrors() {
		return errors.New(report.Error())
	}
	astnormalization.NewWithOpts(astnormalization.WithExtractVariables(), astnormalization.WithInlineFragmentSpreads(),
		astnormalization.WithRemoveFragmentDefinitions(), astnormalization.WithRemoveUnusedVariables()).NormalizeOperation(&op, &def, &report)
	astvalidation.DefaultOperationValidator().Validate(&op, &def, &report)
	if report.HasErrors() {
		return errors.New(report.Error())
	}
	return nil
}
