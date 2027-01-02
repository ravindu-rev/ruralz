// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package planner

import (
	"context"
	"errors"
	"fmt"

	"github.com/wundergraph/graphql-go-tools/v2/pkg/ast"
	"github.com/wundergraph/graphql-go-tools/v2/pkg/astnormalization"
	"github.com/wundergraph/graphql-go-tools/v2/pkg/astparser"
	"github.com/wundergraph/graphql-go-tools/v2/pkg/engine/plan"
	"github.com/wundergraph/graphql-go-tools/v2/pkg/engine/postprocess"
	"github.com/wundergraph/graphql-go-tools/v2/pkg/engine/resolve"
	"github.com/wundergraph/graphql-go-tools/v2/pkg/operationreport"

	"github.com/ravindu-rev/ruralz/internal/goroutine"
	"github.com/ravindu-rev/ruralz/internal/graphql"
	"github.com/ravindu-rev/ruralz/internal/graphql/supergraph"
	"github.com/ravindu-rev/ruralz/internal/graphql/syntax"
)

// MaxRequests is how many requests to subgraphs one result of an operation may
// take (target), once those that ask one subgraph for the same are joined.
const MaxRequests = 100

// Plan is how an operation runs: what each subgraph is asked and in which
// order, and what the result is made of. All requests with the operation
// share it, so it holds nothing of any of them, and nothing changes it.
type Plan struct {
	Type syntax.OperationType
	// Subgraphs are those the plan asks, by their places in the supergraph's
	// list, and Requests is how many requests to them one result takes at
	// most, without the one that opens a subscription.
	Subgraphs []int
	Requests  int

	// response is what the engine runs for a result, and opening what opens a
	// subscription, nil for a query and a mutation.
	response *resolve.GraphQLResponse
	opening  *opening
	// sources are the requests for a result, by their numbers.
	sources []*source
	size    int64
}

// bytes returns how many bytes the requests have with the values of the
// variables: the one that opens a subscription, and those for one result
// without the objects that they are for.
func (p *Plan) bytes(values map[string][]byte) (opens, each int64) {
	if p.opening != nil {
		opens = lengthOf(p.opening.parts, values)
	}
	for _, s := range p.sources {
		each += lengthOf(s.head, values) + lengthOf(s.foot, values)
	}
	return opens, each
}

// refused is why an operation has no plan. message is for clients and cause
// for the log. A refusal holds for every request with the operation.
type refused struct {
	message string
	cause   error
}

func (r *refused) Error() string { return r.message }
func (r *refused) Unwrap() error { return r.cause }

// of returns r as the refusal of the operation o. Two documents that share a
// plan differ in where the operation is.
func (r *refused) of(o *graphql.Operation) error {
	return &graphql.Error{
		Code: graphql.CodeRefused, Message: r.message, Cause: r.cause,
		Position: syntax.PositionOf(o.Document.Source, o.Definition.Offset),
	}
}

// size returns the bytes of the texts of r, none for no refusal.
func (r *refused) size() int64 {
	if r == nil {
		return 0
	}
	n := len(r.message)
	if r.cause != nil {
		n += len(r.cause.Error())
	}
	return int64(n)
}

// The messages for operations that are valid and have no plan.
const (
	messageWork     = "the operation takes more work to plan than one may"
	messageRequests = "the operation takes more requests to subgraphs than one may"
	messageNoPlan   = "the operation has no plan across the subgraphs"
)

// plan plans the operation p, first with the subgraphs that it can need, then
// once it is settled whom to ask, and then so with all subgraphs. m counts the
// work of all of them. Its error is a *refused, for what is wrong with the last
// attempt, or that of ctx.
func (e *engine) plan(ctx context.Context, p *supergraph.Prepared, m *meter) (*Plan, error) {
	with, err := p.Participants()
	if err != nil {
		return nil, &refused{messageWork, errors.Unwrap(err)}
	}
	made, err := e.attempt(p, with, m)
	no := (*refused)(nil)
	for _, all := range [...]bool{false, true} {
		if err == nil || stop(m.reason.Load()) != goesOn || errors.As(err, &no) {
			break
		}
		if with, more := p.Settled(all); more {
			made, err = e.attempt(p, with, m)
		}
	}
	switch stop(m.reason.Load()) {
	case ended:
		return nil, ctx.Err()
	case tooLong:
		return nil, &refused{messageWork, fmt.Errorf("it takes more than %d steps", maxSteps)}
	case tooLarge:
		return nil, &refused{messageWork, fmt.Errorf("it has more than %d fields with those that lead from one subgraph to another", maxWritten)}
	default:
	}
	switch {
	case errors.As(err, &no):
		return nil, no
	case err != nil:
		return nil, &refused{messageNoPlan, errors.New(line(err.Error()))}
	default:
		return made, nil
	}
}

// attempt plans p with some subgraphs, or says why it cannot.
func (e *engine) attempt(p *supergraph.Prepared, with supergraph.Participants, m *meter) (made *Plan, err error) {
	defer func() {
		if r := recover(); r != nil {
			// The engine is a large library that works on what a client
			// chose, and an operation it stumbles over must not end the Node.
			made, err = nil, fmt.Errorf("the engine stopped: it %w", goroutine.Recovered(r).Err())
		}
	}()
	raw, err := e.arrange(p, with, m)
	if err != nil {
		return nil, err
	}
	return e.finish(p, raw)
}

// arrange returns what the engine plans for p with some subgraphs, with the
// requests joined and in their order, and each name of the result once.
func (e *engine) arrange(p *supergraph.Prepared, with supergraph.Participants, m *meter) (plan.Plan, error) {
	raw, err := e.raw(with, m)
	if err != nil {
		return nil, err
	}
	response := responseOf(raw)
	if response == nil {
		return nil, fmt.Errorf("the engine has a plan of the kind %T", raw)
	}
	response.RawFetches = join(response.RawFetches)
	if n := len(response.RawFetches); n > MaxRequests {
		// What the engine does with them now grows with their square and more.
		return nil, &refused{messageRequests, fmt.Errorf("it takes %d requests, and %d are allowed", n, MaxRequests)}
	}
	if err := order(response.RawFetches, p.Type == syntax.Mutation); err != nil {
		return nil, err
	}
	if err := tidy(response.Data, false); err != nil {
		return nil, err
	}
	postprocess.NewProcessor(postprocess.DisableDeduplicateSingleFetches(), postprocess.DisableMergeFields()).Process(raw)
	return raw, nil
}

// raw returns what the engine itself plans for the text of with.
func (e *engine) raw(with supergraph.Participants, m *meter) (plan.Plan, error) {
	doc, report := astparser.ParseGraphqlDocumentString(with.Text)
	if report.HasErrors() {
		return nil, &report
	}
	m.operation = &doc
	report = operationreport.Report{}
	astnormalization.NewWithOpts(
		astnormalization.WithInlineFragmentSpreads(),
		astnormalization.WithRemoveFragmentDefinitions(),
		astnormalization.WithRemoveUnusedVariables(),
	).NormalizeOperation(&doc, e.definition, &report)
	if report.HasErrors() {
		return nil, &report
	}
	planner, err := plan.NewPlanner(plan.Configuration{
		DataSources: e.participants(with, m), Fields: e.fieldsOf(&doc), DisableResolveFieldPositions: true,
		DisableIncludeFieldDependencies: true, DisableCalculateFieldDependencies: true,
	})
	if err != nil {
		return nil, err
	}
	made := planner.Plan(&doc, e.definition, "", &report)
	if report.HasErrors() {
		return nil, &report
	}
	return made, nil
}

// responseOf returns what one result of the plan raw is made of, or nil for a
// kind of plan that no operation of a client gets.
func responseOf(raw plan.Plan) *resolve.GraphQLResponse {
	switch raw := raw.(type) {
	case *plan.SynchronousResponsePlan:
		return raw.Response
	case *plan.SubscriptionResponsePlan:
		return raw.Response.Response
	default:
		return nil
	}
}

// participants returns the data sources of the subgraphs of with, whose
// questions m counts.
func (e *engine) participants(with supergraph.Participants, m *meter) []plan.DataSource {
	var out []plan.DataSource
	for _, i := range with.Subgraphs {
		if ds := e.sources[i]; ds != nil {
			out = append(out, meteredBy(m, ds, ds.CreatePlannerConfiguration).with(i, with))
		}
	}
	return out
}

// fieldsOf returns what the engine has to know of the fields with arguments
// that doc has or may come to have.
func (e *engine) fieldsOf(doc *ast.Document) plan.FieldConfigurations {
	var out plan.FieldConfigurations
	seen := map[string]bool{}
	add := func(name string) {
		if !seen[name] {
			seen[name] = true
			out = append(out, e.fields[name]...)
		}
	}
	for i := range doc.Fields {
		add(doc.FieldNameString(i))
	}
	for _, name := range e.required {
		add(name)
	}
	return out
}
