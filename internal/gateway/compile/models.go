// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package compile

import (
	"cmp"
	"crypto/rand"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"time"

	"github.com/ravindu-rev/ruralz/internal/ai/dialect/isolation"
	"github.com/ravindu-rev/ruralz/internal/ai/modelcall"
	"github.com/ravindu-rev/ruralz/internal/ai/provider"
	"github.com/ravindu-rev/ruralz/internal/config/canonical"
	"github.com/ravindu-rev/ruralz/internal/config/diag"
	"github.com/ravindu-rev/ruralz/internal/config/hub"
	"github.com/ravindu-rev/ruralz/internal/egress"
	"github.com/ravindu-rev/ruralz/internal/errcode"
	"github.com/ravindu-rev/ruralz/internal/expr"
	"github.com/ravindu-rev/ruralz/internal/filter/auth/upstreamcred"
	"github.com/ravindu-rev/ruralz/internal/gateway/ai"
	"github.com/ravindu-rev/ruralz/internal/gateway/ai/credential"
	"github.com/ravindu-rev/ruralz/internal/gateway/ai/routing"
	"github.com/ravindu-rev/ruralz/internal/gateway/body"
	"github.com/ravindu-rev/ruralz/internal/gateway/snapshot"
	"github.com/ravindu-rev/ruralz/internal/gateway/upstream"
	"github.com/ravindu-rev/ruralz/internal/gateway/upstream/resilience"
	"github.com/ravindu-rev/ruralz/internal/netaddr"
	"github.com/ravindu-rev/ruralz/internal/phase"
	"github.com/ravindu-rev/ruralz/internal/telemetry/genai"
	"github.com/ravindu-rev/ruralz/pkg/config/v1alpha1"
)

// ModelDeps are what the calls that a Node makes to LLM providers take of it
// (docs/architecture/06-ai-llm-gateway.md).
type ModelDeps struct {
	// Credentials builds what authenticates the Node to each AIProvider. Its
	// Registry is that of the auth.upstream-* Policies, so all tokens of a Node
	// are refreshed in one place.
	Credentials credential.Factory
	// Keeper tags the IDs of the state that a provider stores, and is nil on a Node
	// without RURALZ_STATE_STORE_MAC_KEY_FILE.
	Keeper *isolation.Keeper
	// Budget is the Node's limits.maxBufferedBytes, which a Revision with an ai
	// Upstream requires.
	Budget *body.Budget
	// Random makes the IDs of answers whose provider gives none; nil means
	// crypto/rand.
	Random io.Reader
}

// modelSet is what the AI Routes of a Revision call providers with: the AIProviders,
// the AIModels and the ai Upstreams that some Route reaches, each once. One that was
// refused is nil.
type modelSet struct {
	env ai.Env
	// spans is what the spans of the calls to each model say of it.
	spans map[*modelcall.Model]*genai.Model
	// routing is what the snapshot names of the model routing of the Node.
	routing   *routing.Set
	accounts  map[string]*account
	models    map[string]*modelcall.Model
	upstreams map[string]*ai.Upstream
	// guards are the digests of the guardrails of the Routes with a Semantic Cache, by
	// the name of the Route.
	guards map[string][sha256.Size]byte
	// calls is how many AIProviders the Policies call themselves.
	calls int
}

// account is an AIProvider as the Node calls it.
type account struct {
	provider   *modelcall.Provider
	credential *credential.Credential
	base       *url.URL
	// address is the Endpoint that serves base.
	address string
}

// errNoBudget reports a Node that serves AI Routes without the Deps for them.
var errNoBudget = errors.New("compile: an ai Upstream needs Deps.Models.Budget")

// compileModels compiles what the ai Upstreams of the Revision name, recording each
// refusal. A Revision without such an Upstream has none of it.
func (b *build) compileModels() error {
	for _, name := range b.upstreams {
		res, _ := b.b.Get(hub.ID{Kind: v1alpha1.KindUpstream, Name: name})
		u, ok := hub.Object[v1alpha1.Upstream](res)
		if !ok || u == nil || u.Spec.Protocol != v1alpha1.UpstreamProtocolAI {
			continue
		}
		if b.ai == nil {
			if err := b.openModels(); err != nil {
				return err
			}
		}
		up, err := b.modelUpstream(u)
		if err != nil {
			return err
		}
		b.ai.upstreams[name] = up
	}
	if b.ai == nil {
		return nil
	}
	if err := b.guardrails(); err != nil {
		return err
	}
	return b.policyAccounts()
}

// guardrails computes the digest of what inspects the calls of each Route that has a
// Semantic Cache, which shares no answer with a request that others inspect
// (docs/architecture/06-ai-llm-gateway.md "Semantic Cache").
func (b *build) guardrails() error {
	for _, rt := range b.b.Routes() {
		ch := b.v.Chains[rt.Metadata.Name]
		if ch == nil || !holds(ch, v1alpha1.PolicyTypeAISemanticCache) {
			continue
		}
		digest, err := b.guardsOf(ch)
		if err != nil {
			return fmt.Errorf("compile: the guardrails of Route %q: %w", rt.Metadata.Name, err)
		}
		b.ai.guards[rt.Metadata.Name] = digest
	}
	return nil
}

// guardsOf returns the digest of the specs of the Policies on the client leg of ch that
// are guardrails, in the order in which they run: each ai.guardrail, and each plugin of
// class validation with the spec of its Plugin, which pins the module.
func (b *build) guardsOf(ch *hub.Chain) (digest [sha256.Size]byte, err error) {
	h := sha256.New()
	add := func(kind v1alpha1.Kind, name string) error {
		r, _ := b.b.Get(hub.ID{Kind: kind, Name: name})
		if r == nil {
			return fmt.Errorf("the Bundle has no %s %q", kind, name)
		}
		n, ok := r.Tree.At(specPath())
		if !ok {
			return fmt.Errorf("%s %q has no spec", kind, name)
		}
		// No canonical form holds a line break, so one ends it.
		spec, err := canonical.AppendNode(nil, n)
		if err != nil {
			return err
		}
		_, _ = h.Write(append(spec, '\n'))
		return nil
	}
	for _, e := range distinct(&ch.Client) {
		if !guards(e) {
			continue
		}
		if err := add(v1alpha1.KindPolicy, e.Policy); err != nil {
			return digest, err
		}
		if p, ok := b.b.Policy(e.Policy); ok && e.Type == v1alpha1.PolicyTypePlugin {
			if err := add(v1alpha1.KindPlugin, p.Spec.Plugin); err != nil {
				return digest, err
			}
		}
	}
	h.Sum(digest[:0])
	return digest, nil
}

// guards reports whether the Policy of e is a guardrail
// (docs/architecture/06-ai-llm-gateway.md "Guardrails").
func guards(e hub.Entry) bool {
	return e.Type == v1alpha1.PolicyTypeAIGuardrail || e.Type == v1alpha1.PolicyTypePlugin && e.Class == phase.ClassValidation
}

// cachesLeg reports whether the Semantic Cache of ch keeps what the provider has sent,
// and not what the client gets of it: a Policy that is no guardrail may change the body
// of an answer, a transform.response, an auth.jwt-sign or the onChunk Phase of a
// Plugin, and it runs again on what the cache answers with.
func (b *build) cachesLeg(ch *hub.Chain) bool {
	return holds(ch, v1alpha1.PolicyTypeAISemanticCache) && slices.ContainsFunc(distinct(&ch.Client), func(e hub.Entry) bool {
		if guards(e) {
			return false
		}
		a := b.attachmentOf(e)
		return a != nil && a.readsResponse || e.Type == v1alpha1.PolicyTypePlugin && e.Phases.Has(phase.OnChunk)
	})
}

// policyAccounts compiles the AIProviders that the Policies of an AI Route call
// themselves, for the vector of a prompt or for a moderation, each with connections of
// its own.
func (b *build) policyAccounts() error {
	d, limit := b.c.d.Models.Credentials, b.ai.env.Limits
	of := map[string]*ai.Account{}
	for _, rt := range b.b.Routes() {
		ch := b.v.Chains[rt.Metadata.Name]
		if ch == nil || len(aiUpstreams(b.b, rt)) == 0 {
			continue
		}
		for _, e := range distinct(&ch.Client) {
			at := b.attachmentOf(e)
			if at == nil {
				continue
			}
			for _, call := range b.providerCalls(at.res) {
				a, err := b.accountOf(call.Provider)
				if err != nil {
					return err
				}
				if _, ok := of[call.Provider]; ok || a == nil {
					continue
				}
				client := d.Guard.Client(egress.ClientOptions{
					TLS: d.TLS, Destination: egress.Origin(a.base), MaxBodyBytes: limit.ResponseBody, MaxConns: accountConnections,
				})
				b.opened.models = append(b.opened.models, idleConnections{client})
				of[call.Provider] = &ai.Account{Provider: a.provider, Credential: a.credential, Base: a.base, Client: client}
			}
		}
	}
	b.ai.calls = len(of)
	b.ai.env.Accounts = ai.NewAccounts(b.c.clk, limit, b.ai.env.Budget, of)
	return nil
}

// accountConnections bounds the connections over which the Policies of a snapshot call
// one AIProvider. No field sets it, so it is the default of an Upstream.
const accountConnections = resilience.DefaultMaxConnections

// idleConnections closes the connections of the Policies to an AIProvider once their
// last request has let go of the snapshot.
type idleConnections struct{ *http.Client }

// Close implements io.Closer.
func (c idleConnections) Close() error {
	c.CloseIdleConnections()
	return nil
}

// openModels prepares what all AI Routes of the snapshot share.
func (b *build) openModels() error {
	d := b.c.d.Models
	if d.Budget == nil {
		return errNoBudget
	}
	estimator, err := b.c.estimator()
	if err != nil {
		return fmt.Errorf("compile: the token estimator: %w", err)
	}
	b.ai = &modelSet{
		env: ai.Env{
			Clock: b.c.clk, Region: b.c.d.Region, Estimator: estimator, Keeper: d.Keeper, Budget: d.Budget, Random: d.Random,
			Limits: modelcall.Limits{
				RequestBody: b.limits.MaxRequestBodyBytes, ResponseBody: b.limits.MaxResponseBodyBytes, Chunk: b.limits.MaxChunkBytes,
			},
			Created: b.c.clk.Now(),
		},
		spans:    map[*modelcall.Model]*genai.Model{},
		routing:  b.c.routing.NewSet(),
		accounts: map[string]*account{}, models: map[string]*modelcall.Model{}, upstreams: map[string]*ai.Upstream{},
		guards: map[string][sha256.Size]byte{},
	}
	b.opened.models = append(b.opened.models, b.ai.routing)
	if b.ai.env.Random == nil {
		b.ai.env.Random = rand.Reader
	}
	return nil
}

// modelUpstream compiles the ai Upstream u but for the runtimes of its candidates
// (bindModels). It is nil where a model or a provider was refused.
func (b *build) modelUpstream(u *v1alpha1.Upstream) (*ai.Upstream, error) {
	up := &ai.Upstream{
		Upstream: &modelcall.Upstream{Name: u.Metadata.Name, Surface: v1alpha1.AISurfaceOpenAI, Dialect: v1alpha1.AIDialectOpenAI},
		Targets:  map[*modelcall.Candidate]*ai.Target{},
	}
	if t := u.Spec.Timeout; t != nil {
		up.Timeout = time.Duration(*t)
	}
	if u.Spec.AI == nil {
		// The schema demands one of an ai Upstream.
		return up, nil
	}
	refused := false
	for _, ref := range u.Spec.AI.Models {
		m, err := b.modelOf(ref.Name)
		if err != nil {
			return nil, err
		}
		if m == nil {
			refused = true
			continue
		}
		up.Models = append(up.Models, m)
		for _, c := range m.Candidates {
			a := b.ai.accounts[c.Provider.Name]
			up.Targets[c] = &ai.Target{Credential: a.credential, Base: a.base}
		}
	}
	if refused {
		return nil, nil
	}
	if s := u.Spec.AI.Surface; s != nil && *s == v1alpha1.AISurfaceNative && len(up.Models) > 0 {
		up.Surface, up.Dialect = v1alpha1.AISurfaceNative, up.Models[0].Dialect()
	}
	b.routeModels(up, &u.Spec)
	return up, nil
}

// modelOf compiles the AIModel name with the AIProviders of its candidates, once. It is
// nil where one of them was refused.
func (b *build) modelOf(name string) (*modelcall.Model, error) {
	if m, ok := b.ai.models[name]; ok {
		return m, nil
	}
	b.ai.models[name] = nil
	res, _ := b.b.Get(hub.ID{Kind: v1alpha1.KindAIModel, Name: name})
	m, ok := hub.Object[v1alpha1.AIModel](res)
	if !ok || m == nil {
		return nil, fmt.Errorf("compile: AIModel %q has no typed view", name)
	}
	providers := map[string]*modelcall.Provider{}
	conditions := make([]expr.Program, len(m.Spec.Candidates))
	refused := false
	for i, c := range m.Spec.Candidates {
		a, err := b.accountOf(c.Provider)
		switch {
		case err != nil:
			return nil, err
		case a == nil:
			refused = true
		default:
			providers[c.Provider] = a.provider
		}
		if c.When == "" {
			continue
		}
		prg, iss := b.builder.Compile(expr.Site{Place: expr.PlaceCandidateWhen}, c.When)
		if prg == nil {
			refused = true
			path := specPath("candidates").Append(diag.Keyed("name", c.Name), diag.Field("when"))
			if err := b.refuse(refusal{res: res, path: path, err: celError(iss)}); err != nil {
				return nil, err
			}
			continue
		}
		conditions[i] = prg
	}
	if refused {
		return nil, nil
	}
	out, err := modelcall.NewModel(name, &m.Spec, providers, conditions)
	if err != nil {
		return nil, b.refuse(refusal{res: res, path: specPath(), err: err})
	}
	b.ai.models[name] = out
	account := func(name string) *v1alpha1.AIProviderSpec { return providers[name].Spec }
	b.ai.spans[out] = genai.NewModel(&m.Spec, account, b.c.d.Meter.Node().AICaptures)
	return out, nil
}

// accountOf compiles the AIProvider name, once: its prices, the address of its base URL
// and its credentials, of which nothing is fetched before the first attempt. It is nil
// where the provider was refused.
func (b *build) accountOf(name string) (*account, error) {
	if a, ok := b.ai.accounts[name]; ok {
		return a, nil
	}
	b.ai.accounts[name] = nil
	res, _ := b.b.Get(hub.ID{Kind: v1alpha1.KindAIProvider, Name: name})
	p, ok := hub.Object[v1alpha1.AIProvider](res)
	if !ok || p == nil {
		return nil, fmt.Errorf("compile: AIProvider %q has no typed view", name)
	}
	refuse := func(path diag.Path, err error) (*account, error) {
		return nil, b.refuse(refusal{res: res, path: path, err: err})
	}
	a := &account{}
	var err error
	if a.provider, err = modelcall.NewProvider(name, &p.Spec); err != nil {
		return refuse(specPath("pricing"), err)
	}
	if a.base, err = provider.ParseBaseURL(provider.BaseURL(&p.Spec)); err != nil {
		return refuse(specPath("baseUrl"), errcode.Wrap(credential.CodeURL, fmt.Errorf("baseUrl %w", err)))
	}
	a.address = net.JoinHostPort(a.base.Hostname(), cmp.Or(a.base.Port(), "443"))
	if _, err := netaddr.ParseHostPort(a.address); err != nil {
		return refuse(specPath("baseUrl"), errcode.Wrap(credential.CodeURL, err))
	}
	m := b.plan.AICredential(name)
	a.credential, err = b.c.d.Models.Credentials.Build(name, &p.Spec, upstreamcred.Holder{Secrets: b.secrets, Log: b.c.log, Age: m.Age, Reasons: m.Failures})
	if err != nil {
		return refuse(specPath("credentials"), err)
	}
	b.opened.models = append(b.opened.models, a.credential)
	b.ai.accounts[name] = a
	return a, nil
}

// runtimeOf returns the name of the runtime of a candidate, which is that of no
// Upstream: no name holds a slash.
func runtimeOf(up string, m *modelcall.Model, c *modelcall.Candidate) string {
	return up + "/" + m.Name + "/" + c.Name
}

// candidateConfigs returns what each candidate of the ai Upstream of cfg is called
// through: an http Upstream of its own, whose one Endpoint is the host of the base URL
// of its provider, since retries, circuitBreaker, healthCheck and the connections apply
// for each candidate (docs/architecture/06-ai-llm-gateway.md "Model routing"). The
// timeout of the Upstream bounds the whole call, so the Forwarder has it (ai.Upstream).
func (b *build) candidateConfigs(cfg upstream.Config) []upstream.Config {
	up := b.ai.upstreams[cfg.Upstream.Metadata.Name]
	if up == nil {
		return nil
	}
	sp := &cfg.Upstream.Spec
	tls := sp.TLS
	if tls == nil {
		// Every call to a provider runs over TLS, by default with the system roots.
		tls = &v1alpha1.UpstreamTLS{}
	}
	var out []upstream.Config
	for _, m := range up.Models {
		for _, c := range m.Candidates {
			of := cfg
			of.Runtime = runtimeOf(up.Name, m, c)
			of.Upstream = &v1alpha1.Upstream{Metadata: cfg.Upstream.Metadata, Spec: v1alpha1.UpstreamSpec{
				Protocol:  v1alpha1.UpstreamProtocolHTTP,
				Endpoints: []v1alpha1.Endpoint{{Address: b.ai.accounts[c.Provider.Name].address}},
				TLS:       tls, HealthCheck: sp.HealthCheck, Retries: sp.Retries, CircuitBreaker: sp.CircuitBreaker,
				ConnectTimeout: sp.ConnectTimeout,
			}}
			out = append(out, of)
		}
	}
	return out
}

// bindModels gives every candidate its runtime of the compiled Upstream set.
func (b *build) bindModels() error {
	if b.ai == nil || b.set == nil {
		return nil
	}
	for _, up := range b.ai.upstreams {
		for _, m := range up.Models {
			for _, c := range m.Candidates {
				rt, ok := b.set.Upstream(runtimeOf(up.Name, m, c))
				if !ok {
					return fmt.Errorf("compile: the Upstream set holds no %s", runtimeOf(up.Name, m, c))
				}
				up.Targets[c].Runtime = rt
			}
		}
	}
	return nil
}

// modelServing returns the serving of a Route to an ai Upstream, the one entry of its
// upstreams: the surface decoder, which reads the body before the first onRequestBody
// Policy, and the Forwarder that calls the providers.
func (b *build) modelServing(rt *v1alpha1.Route) serving {
	if b.ai == nil || len(rt.Spec.Upstreams) == 0 {
		return serving{}
	}
	up := b.ai.upstreams[rt.Spec.Upstreams[0].Name]
	if up == nil {
		return serving{}
	}
	r := ai.NewRoute(b.modelEnv(rt), up, b.modelOptions(rt))
	return serving{forward: r, decoder: r}
}

// callsModels reports whether name is an ai Upstream of the Revision that was compiled.
func (b *build) callsModels(name string) bool { return b.ai != nil && b.ai.upstreams[name] != nil }

// modelSteps returns those steps of the composition of rt that call ai Upstreams, which
// decode the request of each of them when it runs, and nil where none does.
func (b *build) modelSteps(rt *v1alpha1.Route) *ai.Steps {
	var steps *ai.Steps
	for i := range rt.Spec.Composition.Steps {
		st := &rt.Spec.Composition.Steps[i]
		if !b.callsModels(st.Upstream) {
			continue
		}
		if steps == nil {
			steps = ai.NewSteps(b.modelEnv(rt), b.modelOptions(rt))
		}
		steps.Add(ai.Step{Name: st.Name, Upstream: b.ai.upstreams[st.Upstream], Method: st.Method, Path: b.stepPath(rt, st)})
	}
	return steps
}

// stepPath returns the path of the request of st, a step of rt, without the query, and ""
// where only the run tells it: an expression computes it, or a Policy of the Upstream
// sets it.
func (b *build) stepPath(rt *v1alpha1.Route, st *v1alpha1.CompositionStep) string {
	if ch := b.v.Chains[rt.Metadata.Name]; ch != nil {
		if leg, ok := ch.Leg(st.Upstream); ok && slices.ContainsFunc(distinct(&leg.Phases), b.setsPath) {
			return ""
		}
	}
	path, _, _ := strings.Cut(st.Path, "?")
	return path
}

// setsPath reports whether the Policy of e may give a request another path, which only a
// transform.request can.
func (b *build) setsPath(e hub.Entry) bool {
	a := b.attachmentOf(e)
	if a == nil {
		return false
	}
	c, ok := a.res.Config.(*v1alpha1.TransformRequestConfig)
	return ok && c != nil && slices.ContainsFunc(c.Set, func(s v1alpha1.TransformRequestSet) bool {
		return s.Target == v1alpha1.TransformRequestTargetPath
	})
}

// modelOptions returns what the Policies and the expressions of rt ask of its model
// calls.
func (b *build) modelOptions(rt *v1alpha1.Route) ai.Options {
	ch := b.v.Chains[rt.Metadata.Name]
	if ch == nil {
		return ai.Options{}
	}
	needs := b.bodyNeeds(ch, true)
	// A stream that a Policy of an Upstream reads whole is held by that alone.
	return ai.Options{
		Budgeted:  holds(ch, v1alpha1.PolicyTypeAITokenBudget),
		Estimated: b.estimatesInput(ch),
		Isolated: slices.ContainsFunc(distinct(&ch.Client), func(e hub.Entry) bool {
			return (&snapshot.Policy{Class: e.Class, Phases: e.Phases}).Authenticates()
		}),
		HoldStreams:   needs.ResponseGate,
		HoldDocuments: needs.DocumentGate || b.gatesResponse(ch),
		Chunks:        needs.Chunks,
		Rewritten:     b.cachesLeg(ch),
		Guards:        b.ai.guards[rt.Metadata.Name],
	}
}

// estimatesInput reports whether a CEL field of a Policy on the client leg of ch, or on
// one of its Upstream legs, reads ai.estimatedInputTokens. No field of the Route itself
// has ai.
func (b *build) estimatesInput(ch *hub.Chain) bool {
	reads := func(e hub.Entry) bool {
		a := b.attachmentOf(e)
		return a != nil && a.readsEstimate
	}
	return slices.ContainsFunc(distinct(&ch.Client), reads) || slices.ContainsFunc(ch.Legs, func(l hub.Leg) bool {
		return slices.ContainsFunc(distinct(&l.Phases), reads)
	})
}
