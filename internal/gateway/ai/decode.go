// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package ai

import (
	"context"
	"errors"
	"fmt"
	"iter"
	"net/http"
	"slices"

	"github.com/ravindu-rev/ruralz/internal/ai/dialect"
	"github.com/ravindu-rev/ruralz/internal/ai/estimate"
	"github.com/ravindu-rev/ruralz/internal/ai/modelcall"
	"github.com/ravindu-rev/ruralz/internal/errcode"
	"github.com/ravindu-rev/ruralz/internal/filter"
	"github.com/ravindu-rev/ruralz/pkg/config/v1alpha1"
)

// decoder reads the request of one call as the surface decoder does
// (docs/architecture/06-ai-llm-gateway.md "Surface decoder"), in the order that
// the document gives, so of several faults a request has the client learns the
// first.
type decoder struct {
	env *Env
	up  *Upstream
	o   Options
	// memory is where the memory of the decoded request is reserved.
	memory modelcall.Budget
	// principal is the caller on an isolated Route, "" for none.
	principal string
	// step reports a step of a composition, whose answer is merged with others: it
	// cannot stream, and what it may use of a Token Budget is fixed before it has a
	// request.
	step bool
}

// decode reads in and records it in call. The error of a refused request is one
// that Call.Refuse knows, or filter.ErrBudget.
func (d *decoder) decode(call *modelcall.Call, in dialect.Input) (*dialect.Request, error) {
	endpoint, err := d.up.Endpoint(in.Method, in.Path)
	call.Addressed(endpoint)
	if err != nil {
		return nil, err
	}
	r, err := d.read(call, in)
	if err != nil {
		return nil, err
	}
	out, err := d.resolve(call, in, r)
	if err != nil {
		d.memory.Release(r.Cost())
		return nil, err
	}
	call.Decode(out)
	return r, nil
}

// read decodes in within the memory that a request may take beside its body, and
// leaves what the decoded request holds reserved.
func (d *decoder) read(call *modelcall.Call, in dialect.Input) (r *dialect.Request, err error) {
	most := filter.DecodedLimitFactor * d.env.Limits.RequestBody
	// Where the models of a native surface speak several dialects, the one that the
	// request names says whose API this is, for a refusal too.
	speaks := func(named func(string) bool) v1alpha1.AIDialect {
		to := d.up.Speaks(named)
		if e, err := dialect.Match(to, in.Method, in.Path); err == nil {
			call.Addressed(e)
		}
		return to
	}
	err = modelcall.Reserving(d.memory, func(m dialect.Memory) (int64, error) {
		if r, err = d.up.Decode(in, dialect.Options{MaxCost: most, Memory: m, Dialect: speaks}); err != nil {
			return 0, err
		}
		return r.Cost(), nil
	})
	return r, err
}

// resolve finds the model and the candidates of r, checks what the Route allows,
// and computes C and, where something reads it, E.
func (d *decoder) resolve(call *modelcall.Call, in dialect.Input, r *dialect.Request) (modelcall.Decoded, error) {
	out := modelcall.Decoded{In: in, Request: r}
	if r.Operation == dialect.OpModels {
		if r.Facade {
			// The Node knows the only names that a client can use, so it answers.
			return out, nil
		}
		// Behind a native surface the list is the provider's, and the request names
		// no model that would say whose: it is that of the first candidate of the first
		// model with this API.
		i := slices.IndexFunc(d.up.Models, func(m *modelcall.Model) bool { return m.Dialect() == r.Dialect })
		out.Model = d.up.Models[max(i, 0)]
		out.Candidates = out.Model.Candidates[:1]
	} else if out.Model = d.up.Model(r.Model); out.Model == nil {
		return out, unknownModel(r, "names no model of this Route")
	} else if !r.Facade && out.Model.Dialect() != r.Dialect {
		return out, unknownModel(r, "names a model of this Route that has another API")
	}
	out.Check = d.check(call, out.Model)
	if allowed := out.Model.Spec.AllowedRegions; allowed != nil && !inRegion(allowed, d.env.Region) {
		return out, wrongRegion()
	}
	if d.o.Isolated {
		provider, err := d.env.Keeper.Holder(d.principal, providers(out.Model.Candidates), r)
		if err != nil {
			return out, err
		}
		if provider != "" {
			out.Candidates = ofProvider(out.Model.Candidates, provider)
		}
	}
	if err := out.Check(r); err != nil {
		return out, err
	}
	if r.Operation == dialect.OpGenerate {
		out.Output = r.CapOutput(out.Model.MaxOutputTokens())
		if d.step && d.o.Budgeted {
			share := call.Share().Output
			out.Output = r.CapOutput(least(out.Model.MaxOutputTokens(), &share))
		}
	}
	if r.Operation != dialect.OpModels && d.estimates(out.Model) {
		n, err := d.estimate(r, out.Model)
		if err != nil {
			return out, err
		}
		out.Input, out.Estimated = n, true
	}
	return out, nil
}

// least returns the smaller of two caps, the first of which nobody may have set.
func least(a, b *int64) *int64 {
	if a != nil && *a < *b {
		return a
	}
	return b
}

// inRegion reports whether a Node in region may serve a model that allows the
// Regions of allowed: a Node without a Region may not.
func inRegion(allowed []v1alpha1.RegionName, region string) bool {
	return region != "" && slices.Contains(allowed, v1alpha1.RegionName(region))
}

// providers returns the names of the AIProviders of the candidates, each once.
func providers(candidates []*modelcall.Candidate) []string {
	names := make([]string, 0, len(candidates))
	for _, c := range candidates {
		if !slices.Contains(names, c.Provider.Name) {
			names = append(names, c.Provider.Name)
		}
	}
	return names
}

// ofProvider returns the candidates of the AIProvider named provider.
func ofProvider(candidates []*modelcall.Candidate, provider string) []*modelcall.Candidate {
	var out []*modelcall.Candidate
	for _, c := range candidates {
		if c.Provider.Name == provider {
			out = append(out, c)
		}
	}
	return out
}

// errUnbounded refuses input by reference for a model without limits.maxInputTokens.
const errUnbounded = "is input by reference, for whose size a Token Budget can only reserve limits.maxInputTokens, which the model does not set"

// check returns what refuses a request of call for the model m that the API allows and the
// Route does not.
func (d *decoder) check(call *modelcall.Call, m *modelcall.Model) func(*dialect.Request) error {
	return func(r *dialect.Request) error {
		if d.step && r.Stream {
			field := "stream"
			if r.Endpoint.Stream {
				field = "path"
			}
			return dialect.Refuse(field, "asks for a stream, which no step of a composition can merge")
		}
		if m.Spec.AllowedRegions != nil && r.InferenceGeo.End > 0 {
			return dialect.Refuse(r.Field(r.InferenceGeo), "chooses where the provider runs the model, which is up to the operator for a model with allowedRegions")
		}
		if !d.o.Budgeted {
			return nil
		}
		for _, t := range r.Tools {
			if t.Server {
				return dialect.Refuse(r.Field(t.Value), "is a tool that the provider runs, for whose calls no Token Budget can reserve")
			}
		}
		if p, ok := byReference(r); ok && d.step {
			// The Token Budget has reserved the limit of the model for the step, unless the body
			// of the client has no such part.
			switch limit := m.MaxInputTokens(); {
			case limit == 0:
				return dialect.Refuse(r.Field(p.Value), errUnbounded)
			case call.Share().Input < limit:
				return dialect.Refuse(r.Field(p.Value), "is input by reference that a Policy has added, for whose size the Token Budget of the Route has nothing reserved")
			}
		}
		return nil
	}
}

// byReference returns the first part of r that the body only names.
func byReference(r *dialect.Request) (dialect.Part, bool) {
	i := slices.IndexFunc(r.Parts, func(p dialect.Part) bool { return p.Kind == dialect.KindReference })
	if i < 0 {
		return dialect.Part{}, false
	}
	return r.Parts[i], true
}

// estimates reports whether anything reads E of a request for m.
func (d *decoder) estimates(m *modelcall.Model) bool {
	return d.o.Budgeted || d.o.Estimated || m.MaxInputTokens() > 0 || m.Spec.Strategy == v1alpha1.AIModelStrategyCost ||
		slices.ContainsFunc(m.Candidates, func(c *modelcall.Candidate) bool { return c.When != nil && c.When.Refs().InputTokens })
}

// estimate returns E of r (docs/architecture/06-ai-llm-gateway.md "Authoritative
// usage and estimates").
func (d *decoder) estimate(r *dialect.Request, m *modelcall.Model) (int64, error) {
	if err := d.memory.Reserve(estimate.MaxBytes); err != nil {
		return 0, err
	}
	defer d.memory.Release(estimate.MaxBytes)
	in := d.env.Estimator.Input(estimate.InputOptions{
		Ratio: m.Ratio, MaxTokens: m.MaxInputTokens(), Budgeted: d.o.Budgeted, Size: r.Size(), Random: d.env.Random,
	})
	n, err := int64(0), count(in, r.Pieces(), r.Parts)
	if err == nil {
		n, err = in.Tokens()
	}
	switch {
	case errors.Is(err, estimate.ErrReference):
		p, _ := byReference(r)
		return 0, dialect.Refuse(r.Field(p.Value), errUnbounded)
	case errors.Is(err, estimate.ErrInput):
		return 0, &modelcall.StatusError{
			Status: http.StatusBadRequest, Err: errcode.Wrap(codeInput, err),
			Detail: fmt.Sprintf("the input is estimated at more than the %d tokens that the model accepts", m.MaxInputTokens()),
		}
	default:
		return n, err
	}
}

// count has in read all parts of a request, whose texts pieces yields, up to the one that
// is too much.
func count(in *estimate.Input, pieces iter.Seq2[[]byte, bool], parts []dialect.Part) error {
	for text, end := range pieces {
		if err := in.Piece(text, end); err != nil {
			return err
		}
	}
	for i := range parts {
		var err error
		switch p := &parts[i]; p.Kind {
		case dialect.KindMedia:
			err = in.Media()
		case dialect.KindReference:
			err = in.Reference()
		case dialect.KindTokens:
			err = in.TokenIDs(p.Tokens)
		default:
			// Pieces has its text.
		}
		if err != nil {
			return err
		}
	}
	return nil
}

// unknownModel refuses r, whose model is none that it can ask for, as says tells.
func unknownModel(r *dialect.Request, says string) error {
	field := "model"
	if r.ModelInPath {
		field = "path"
	}
	return &modelcall.StatusError{
		Status: http.StatusNotFound, Err: errcode.Errorf(codeNoModel, "the request names no AIModel of the Upstream that has its API"),
		Field: field, Detail: field + " " + says,
	}
}

// wrongRegion refuses a request for a model whose data this Node may not process
// (docs/architecture/06-ai-llm-gateway.md "Data residency routing").
func wrongRegion() error {
	return &modelcall.StatusError{
		Status: http.StatusForbidden, Err: errcode.Errorf(codeRegion, "allowedRegions of the AIModel does not hold the Region of the Node"),
		Detail: "the data of the model may not be processed in the Region of this Node",
	}
}

// refusal returns the response to a request that err refuses, or for which the Node
// has no memory. Anything else is a fault of the Node.
func refusal(call *modelcall.Call, err error) *filter.Response {
	if r, ok := call.Refuse(err); ok {
		return r
	}
	switch {
	case errors.Is(err, filter.ErrBudget):
		return &filter.Response{Status: http.StatusServiceUnavailable, Code: codeMemory}
	case errors.Is(err, filter.ErrTooLarge):
		return &filter.Response{Status: http.StatusRequestEntityTooLarge, Code: codeRequest}
	default:
		return &filter.Response{Status: http.StatusInternalServerError, Code: codeFault}
	}
}

// principal returns who has sent x, for whom the caches of a provider and what it
// stores are kept apart, and "" for a request that nobody has authenticated.
func principal(x filter.Exchange) string {
	if id := x.Identity(); id != nil {
		return id.Principal
	}
	return ""
}

// path returns the escaped path that the request Phases have left, or that of the
// client.
func path(x filter.Exchange) string {
	if p := x.Message().Path(); p != "" {
		return p
	}
	return x.Path()
}

// Decode implements snapshot.Decoder: the value is the modelcall.Calls of the
// request, with a refusal too, so that this has the shape of its API.
func (r *Route) Decode(ctx context.Context, x filter.Exchange) (v any, refused *filter.Response) {
	calls := modelcall.New(modelcall.Options{
		Limits: r.env.Limits, Budgeted: r.o.Budgeted, Accounts: r.env.Accounts, Rewritten: r.o.Rewritten, Guards: r.o.Guards,
	})
	call := calls.Add("", r.up.Upstream)
	body, err := x.Message().Body(ctx)
	if err == nil {
		d := decoder{env: r.env, up: r.up, o: r.o, memory: x, principal: principal(x)}
		_, err = d.decode(call, dialect.Input{
			Method: x.Method(), Path: path(x), Query: x.Message().RawQuery(), Header: x.Header(), Body: body,
		})
	}
	if err != nil {
		return calls, refusal(call, err)
	}
	x.Vars().AI = call.Vars()
	return calls, nil
}
