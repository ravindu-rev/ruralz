// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package graphql

import (
	"context"
	"errors"

	"github.com/ravindu-rev/ruralz/internal/config/hub"
	"github.com/ravindu-rev/ruralz/internal/errcode"
	"github.com/ravindu-rev/ruralz/internal/filter"
	"github.com/ravindu-rev/ruralz/internal/filter/validation/graphql/check"
	gql "github.com/ravindu-rev/ruralz/internal/graphql"
	"github.com/ravindu-rev/ruralz/internal/phase"
	"github.com/ravindu-rev/ruralz/pkg/config/v1alpha1"
)

// Type is the Policy type this package implements.
const Type = v1alpha1.PolicyTypeValidationGraphQL

// CodeConfig is RZ-CFG-005: a config that breaks a rule of its fields.
const CodeConfig = check.CodeConfig

// errNoDocuments is a pin of trusted documents without a value. Validation refuses
// a file that is no map of documents, and a Node fetches an image before it
// compiles, so it is a fault of the release and no finding about the config.
var errNoDocuments = errors.New("validation.graphql: the documents of config.trustedDocuments are not at hand")

// Factory builds validation.graphql Filters (filter.Factory).
type Factory struct{}

var _ filter.Factory = Factory{}

// Build returns the Filter of env's config. A config of another type and a number
// below its least are RZ-CFG-005.
func (Factory) Build(ctx context.Context, env filter.BuildEnv) (filter.Filter, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	cfg, ok := env.Config.(*v1alpha1.ValidationGraphQLConfig)
	if !ok {
		return nil, errcode.Errorf(CodeConfig, "validation.graphql: config is %T, want *v1alpha1.ValidationGraphQLConfig", env.Config)
	}
	if err := check.Problem(cfg); err != nil {
		return nil, err
	}
	if cfg == nil || cfg.TrustedDocuments == nil {
		return &Filter{rules: gql.RulesOf(cfg, nil)}, nil
	}
	if env.Bundle == nil {
		return nil, errNoDocuments
	}
	v, _ := env.Bundle.PinnedValue(hub.PinnedTrustedDocuments, cfg.TrustedDocuments)
	trusted, _ := v.(*gql.Trusted)
	if trusted == nil {
		return nil, errNoDocuments
	}
	return &Filter{rules: gql.RulesOf(cfg, trusted)}, nil
}

// Filter is a compiled validation.graphql Policy at one attachment.
type Filter struct{ rules gql.Rules }

var _ filter.Filter = (*Filter)(nil)

// Rules returns what the Policy asks of an operation.
func (f *Filter) Rules() gql.Rules { return f.rules }

// Handle holds the operation of the request to the rules of the Policy, in
// onRequestBody.
func (f *Filter) Handle(_ context.Context, p phase.Phase, x filter.Exchange) filter.Result {
	if p != phase.OnRequestBody {
		return filter.Next()
	}
	operation, ok := x.Protocol().(gql.Checker)
	if !ok {
		return filter.Next()
	}
	err := operation.Check(f.rules)
	if err == nil {
		return filter.Next()
	}
	var refused *gql.Error
	if !errors.As(err, &refused) {
		return filter.Undecided("", err)
	}
	status, h, b := refused.Answer(x.Header()["Accept"])
	return filter.Reply(&filter.Response{Status: status, Header: h, Body: b, Code: refused.Registered(), Words: true})
}
