// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

// Package engine holds the graphql-go-tools calls the GraphQL study's size
// probes link (docs/adr/0012-graphql-engine-graphql-go-tools.md): Plan,
// the package set Ruralz Control and the CLI would link to check a
// supergraph, and Serve, the set ruralzd would link to serve GraphQL. The
// probes reach them only behind a flag no test passes.
package engine

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net/http"

	"github.com/wundergraph/astjson"
	"github.com/wundergraph/graphql-go-tools/v2/pkg/ast"
	"github.com/wundergraph/graphql-go-tools/v2/pkg/astnormalization"
	"github.com/wundergraph/graphql-go-tools/v2/pkg/astparser"
	"github.com/wundergraph/graphql-go-tools/v2/pkg/asttransform"
	"github.com/wundergraph/graphql-go-tools/v2/pkg/astvalidation"
	"github.com/wundergraph/graphql-go-tools/v2/pkg/engine/datasource/graphql_datasource"
	"github.com/wundergraph/graphql-go-tools/v2/pkg/engine/plan"
	"github.com/wundergraph/graphql-go-tools/v2/pkg/engine/postprocess"
	"github.com/wundergraph/graphql-go-tools/v2/pkg/engine/resolve"
	"github.com/wundergraph/graphql-go-tools/v2/pkg/operationreport"
)

// Plan plans operation against the API schema and one subgraph of the
// SDL given, with a planner factory holding no client.
func Plan(apiSchema, subgraphSDL, operation string) error {
	_, _, err := planned(&graphql_datasource.Factory[graphql_datasource.Configuration]{}, apiSchema, subgraphSDL, operation)
	return err
}

// Serve plans operation with a factory over client and resolves it, a
// subscription through a subscription client upgrading over client.
func Serve(ctx context.Context, client *http.Client, apiSchema, subgraphSDL, operation string, w io.Writer) error {
	sub := graphql_datasource.NewGraphQLSubscriptionClient(ctx, graphql_datasource.WithUpgradeClient(client), graphql_datasource.WithReadLimit(1<<20))
	f, err := graphql_datasource.NewFactory(ctx, client, sub)
	if err != nil {
		return err
	}
	p, vars, err := planned(f, apiSchema, subgraphSDL, operation)
	if err != nil {
		return err
	}
	r := resolve.New(ctx, resolve.ResolverOptions{MaxConcurrency: 32})
	rctx := resolve.NewContext(ctx)
	if len(vars) > 0 {
		rctx.Variables = astjson.MustParseBytes(vars)
	}
	switch p := p.(type) {
	case *plan.SynchronousResponsePlan:
		var buf bytes.Buffer
		if _, err := r.ResolveGraphQLResponse(rctx, p.Response, nil, &buf); err != nil {
			return err
		}
		_, err := w.Write(buf.Bytes())
		return err
	case *plan.SubscriptionResponsePlan:
		return r.AsyncResolveGraphQLSubscription(rctx, p.Response, nil, resolve.SubscriptionIdentifier{ConnectionID: 1, SubscriptionID: 1}, nil)
	}
	return errors.New("unsupported plan")
}

// planned parses, normalizes, validates and plans operation.
func planned(f plan.PlannerFactory[graphql_datasource.Configuration], apiSchema, subgraphSDL, operation string) (plan.Plan, []byte, error) {
	def, report := astparser.ParseGraphqlDocumentString(apiSchema)
	if report.HasErrors() {
		return nil, nil, errors.New(report.Error())
	}
	if err := asttransform.MergeDefinitionWithBaseSchema(&def); err != nil {
		return nil, nil, err
	}
	op, report := astparser.ParseGraphqlDocumentString(operation)
	if report.HasErrors() {
		return nil, nil, errors.New(report.Error())
	}
	schema, err := graphql_datasource.NewSchemaConfiguration(subgraphSDL, &graphql_datasource.FederationConfiguration{Enabled: true, ServiceSDL: subgraphSDL})
	if err != nil {
		return nil, nil, err
	}
	cfg, err := graphql_datasource.NewConfiguration(graphql_datasource.ConfigurationInput{
		Fetch:               &graphql_datasource.FetchConfiguration{URL: "http://subgraph/graphql", Method: http.MethodPost},
		Subscription:        &graphql_datasource.SubscriptionConfiguration{URL: "ws://subgraph/graphql", WsSubProtocol: "graphql-transport-ws"},
		SchemaConfiguration: schema,
	})
	if err != nil {
		return nil, nil, err
	}
	ds, err := plan.NewDataSourceConfiguration[graphql_datasource.Configuration]("subgraph", f, rootNodes(&def), cfg)
	if err != nil {
		return nil, nil, err
	}
	p, err := planDocument(plan.Configuration{DataSources: []plan.DataSource{ds}}, &def, &op)
	if err != nil {
		return nil, nil, err
	}
	return p, op.Input.Variables, nil
}

// rootNodes makes every field of every object type a root node.
func rootNodes(def *ast.Document) *plan.DataSourceMetadata {
	md := &plan.DataSourceMetadata{}
	for _, n := range def.ObjectTypeDefinitions {
		tf := plan.TypeField{TypeName: def.Input.ByteSliceString(n.Name)}
		for _, ref := range n.FieldsDefinition.Refs {
			tf.FieldNames = append(tf.FieldNames, def.FieldDefinitionNameString(ref))
		}
		md.RootNodes = append(md.RootNodes, tf)
	}
	return md
}

// planDocument normalizes, validates and plans op.
func planDocument(cfg plan.Configuration, def, op *ast.Document) (plan.Plan, error) {
	var report operationreport.Report
	astnormalization.NewWithOpts(astnormalization.WithExtractVariables(), astnormalization.WithInlineFragmentSpreads(),
		astnormalization.WithRemoveFragmentDefinitions(), astnormalization.WithRemoveUnusedVariables()).NormalizeOperation(op, def, &report)
	astvalidation.DefaultOperationValidator().Validate(op, def, &report)
	if report.HasErrors() {
		return nil, errors.New(report.Error())
	}
	planner, err := plan.NewPlanner(cfg)
	if err != nil {
		return nil, err
	}
	p := planner.Plan(op, def, "", &report)
	if report.HasErrors() {
		return nil, errors.New(report.Error())
	}
	postprocess.NewProcessor().Process(p)
	return p, nil
}
