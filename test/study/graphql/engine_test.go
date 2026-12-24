// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

// Package graphql is the GraphQL half of the gRPC and GraphQL study (R-1,
// docs/roadmap/01-roadmap-and-milestones.md "M2 scope"). It measures the
// decisions of docs/adr/0012-graphql-engine-graphql-go-tools.md on
// graphql-go-tools v2 as tests, and ADR-0012 and
// docs/architecture/07-multi-protocol.md "GraphQL" state what they found:
// planning without a client, as Ruralz Control and the CLI would plan;
// subgraph fetches and subscription upgrades through an http.Client Ruralz
// supplies per upstream leg; entity batching; how subscriptions share
// subgraph triggers and sockets; the subgraph read limit. Two federated
// subgraphs, products and reviews, run in process, the reviews one also
// serving graphql-transport-ws.
package graphql

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/coder/websocket"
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

// The subgraphs' SDLs: products owns Product; reviews extends it, in the
// federation version 2 form and the version 1 form, and serves the
// subscription.
const (
	productsSDL = `
extend schema @link(url: "https://specs.apollo.dev/federation/v2.3", import: ["@key"])

type Query {
	topProducts(first: Int = 5): [Product]
}

type Product @key(fields: "upc") {
	upc: String!
	name: String
	price: Int
}`

	reviewsSDL = `
extend schema @link(url: "https://specs.apollo.dev/federation/v2.3", import: ["@key"])

type Product @key(fields: "upc") {
	upc: String!
	reviews: [Review]
}

type Review {
	body: String!
	author: String
}

type Subscription {
	reviewAdded(upc: String!): Review
}`

	// reviewsV1SDL is the version 1 subgraph's SDL, its _service SDL.
	reviewsV1SDL = `
extend type Product @key(fields: "upc") {
	upc: String! @external
	reviews: [Review]
}

type Review {
	body: String!
	author: String
}

type Subscription {
	reviewAdded(upc: String!): Review
}`

	// reviewsV1Upstream is the version 1 subgraph's schema with its entity
	// extension made a definition, as composition gives each subgraph:
	// planning against the _service SDL alone fails, since the engine
	// validates the subgraph's operation against a schema without Product.
	reviewsV1Upstream = `
type Product @key(fields: "upc") {
	upc: String! @external
	reviews: [Review]
}

type Review {
	body: String!
	author: String
}

type Subscription {
	reviewAdded(upc: String!): Review
}`

	// apiSchema is the supergraph's API schema, composed outside Ruralz.
	apiSchema = `
type Query {
	topProducts(first: Int = 5): [Product]
}

type Subscription {
	reviewAdded(upc: String!): Review
}

type Product {
	upc: String!
	name: String
	price: Int
	reviews: [Review]
}

type Review {
	body: String!
	author: String
}`
)

// factory is the planner factory of one subgraph.
type factory = plan.PlannerFactory[graphql_datasource.Configuration]

// leg is a subgraph's endpoints and the planner factory carrying its
// upstream leg's clients.
type leg struct {
	url, wsURL string
	factory    factory
}

// planConfig returns the planner configuration of the two subgraphs, the
// reviews one in the version 1 form when v1 is set.
func planConfig(tb testing.TB, products, reviews leg, v1 bool) plan.Configuration {
	tb.Helper()
	if v1 {
		return planConfigWith(tb, products, reviews, reviewsV1Upstream, reviewsV1SDL, true)
	}
	return planConfigWith(tb, products, reviews, reviewsSDL, reviewsSDL, false)
}

// planConfigWith returns the planner configuration with the reviews
// subgraph's upstream schema and _service SDL given.
func planConfigWith(tb testing.TB, products, reviews leg, reviewsUpstream, reviewsService string, v1 bool) plan.Configuration {
	tb.Helper()
	var external []string
	if v1 {
		external = []string{"upc"}
	}
	key := plan.FederationMetaData{Keys: plan.FederationFieldConfigurations{{TypeName: "Product", SelectionSet: "upc"}}}
	productsDS := dataSource(tb, "products", products.factory, &plan.DataSourceMetadata{
		RootNodes: plan.TypeFields{
			{TypeName: "Query", FieldNames: []string{"topProducts"}},
			{TypeName: "Product", FieldNames: []string{"upc", "name", "price"}},
		},
		FederationMetaData: key,
	}, graphql_datasource.ConfigurationInput{
		Fetch:               &graphql_datasource.FetchConfiguration{URL: products.url, Method: http.MethodPost},
		SchemaConfiguration: schema(tb, productsSDL, productsSDL),
	})
	reviewsDS := dataSource(tb, "reviews", reviews.factory, &plan.DataSourceMetadata{
		RootNodes: plan.TypeFields{
			{TypeName: "Product", FieldNames: []string{"upc", "reviews"}, ExternalFieldNames: external},
			{TypeName: "Subscription", FieldNames: []string{"reviewAdded"}},
		},
		ChildNodes:         plan.TypeFields{{TypeName: "Review", FieldNames: []string{"body", "author"}}},
		FederationMetaData: key,
	}, graphql_datasource.ConfigurationInput{
		Fetch:               &graphql_datasource.FetchConfiguration{URL: reviews.url, Method: http.MethodPost},
		Subscription:        &graphql_datasource.SubscriptionConfiguration{URL: reviews.wsURL, WsSubProtocol: "graphql-transport-ws"},
		SchemaConfiguration: schema(tb, reviewsUpstream, reviewsService),
	})
	return plan.Configuration{
		DataSources: []plan.DataSource{productsDS, reviewsDS},
		Fields: plan.FieldConfigurations{
			{TypeName: "Query", FieldName: "topProducts", Arguments: plan.ArgumentsConfigurations{{Name: "first", SourceType: plan.FieldArgumentSource}}},
			{TypeName: "Subscription", FieldName: "reviewAdded", Arguments: plan.ArgumentsConfigurations{{Name: "upc", SourceType: plan.FieldArgumentSource}}},
		},
		DisableResolveFieldPositions: true,
	}
}

// schema is a federated subgraph's schema configuration: its upstream
// schema and its _service SDL.
func schema(tb testing.TB, upstream, service string) *graphql_datasource.SchemaConfiguration {
	tb.Helper()
	s, err := graphql_datasource.NewSchemaConfiguration(upstream, &graphql_datasource.FederationConfiguration{Enabled: true, ServiceSDL: service})
	if err != nil {
		tb.Fatal(err)
	}
	return s
}

// dataSource is one subgraph's data source.
func dataSource(tb testing.TB, id string, f factory, md *plan.DataSourceMetadata, in graphql_datasource.ConfigurationInput) plan.DataSource {
	tb.Helper()
	cfg, err := graphql_datasource.NewConfiguration(in)
	if err != nil {
		tb.Fatal(err)
	}
	ds, err := plan.NewDataSourceConfiguration[graphql_datasource.Configuration](id, f, md, cfg)
	if err != nil {
		tb.Fatal(err)
	}
	return ds
}

// planned is a planned operation and its extracted variables.
type planned struct {
	plan      plan.Plan
	variables []byte
}

// planOperation parses, normalizes, validates and plans an operation
// against the API schema, as every binary would.
func planOperation(tb testing.TB, cfg plan.Configuration, operation, name string) planned {
	tb.Helper()
	def, op := documents(tb, operation)
	p, err := planDocument(cfg, &def, &op, name)
	if err != nil {
		tb.Fatal(err)
	}
	return planned{plan: p, variables: op.Input.Variables}
}

// documents parses the API schema, merged with the base schema, and the
// operation.
func documents(tb testing.TB, operation string) (def, op ast.Document) {
	tb.Helper()
	def, report := astparser.ParseGraphqlDocumentString(apiSchema)
	if report.HasErrors() {
		tb.Fatal(report.Error())
	}
	if err := asttransform.MergeDefinitionWithBaseSchema(&def); err != nil {
		tb.Fatal(err)
	}
	op, report = astparser.ParseGraphqlDocumentString(operation)
	if report.HasErrors() {
		tb.Fatal(report.Error())
	}
	return def, op
}

// planDocument normalizes, validates and plans op.
func planDocument(cfg plan.Configuration, def, op *ast.Document, name string) (plan.Plan, error) {
	var report operationreport.Report
	astnormalization.NewWithOpts(
		astnormalization.WithExtractVariables(),
		astnormalization.WithInlineFragmentSpreads(),
		astnormalization.WithRemoveFragmentDefinitions(),
		astnormalization.WithRemoveUnusedVariables(),
	).NormalizeOperation(op, def, &report)
	astvalidation.DefaultOperationValidator().Validate(op, def, &report)
	if report.HasErrors() {
		return nil, errors.New(report.Error())
	}
	planner, err := plan.NewPlanner(cfg)
	if err != nil {
		return nil, err
	}
	p := planner.Plan(op, def, name, &report)
	if report.HasErrors() {
		return nil, errors.New(report.Error())
	}
	postprocess.NewProcessor().Process(p)
	return p, nil
}

// resolveQuery resolves a planned query or mutation.
func resolveQuery(ctx context.Context, r *resolve.Resolver, p planned) (string, error) {
	sp, ok := p.plan.(*plan.SynchronousResponsePlan)
	if !ok {
		return "", fmt.Errorf("plan %T", p.plan)
	}
	rctx := resolve.NewContext(ctx)
	if len(p.variables) > 0 {
		rctx.Variables = astjson.MustParseBytes(p.variables)
	}
	var buf bytes.Buffer
	if _, err := r.ResolveGraphQLResponse(rctx, sp.Response, nil, &buf); err != nil {
		return "", err
	}
	return buf.String(), nil
}

// recorder is the http.Client a leg supplies: its transport records each
// request, as a leg's Phases would see it, then sends it.
type recorder struct {
	mu       sync.Mutex
	requests []recorded
}

// recorded is one request a leg saw.
type recorded struct {
	url, body string
	upgrade   bool
	header    http.Header
}

// client returns an http.Client over the recorder.
func (rec *recorder) client() *http.Client {
	return &http.Client{Transport: rec}
}

// RoundTrip records req and sends it on a transport of its own.
func (rec *recorder) RoundTrip(req *http.Request) (*http.Response, error) {
	r := recorded{url: req.URL.String(), upgrade: strings.EqualFold(req.Header.Get("Upgrade"), "websocket"), header: req.Header.Clone()}
	if req.Body != nil {
		b, err := io.ReadAll(req.Body)
		_ = req.Body.Close()
		if err != nil {
			return nil, err
		}
		r.body = string(b)
		req.Body = io.NopCloser(bytes.NewReader(b))
	}
	rec.mu.Lock()
	rec.requests = append(rec.requests, r)
	rec.mu.Unlock()
	return http.DefaultTransport.RoundTrip(req)
}

// take returns the requests recorded since the last take.
func (rec *recorder) take() []recorded {
	rec.mu.Lock()
	defer rec.mu.Unlock()
	r := rec.requests
	rec.requests = nil
	return r
}

// refusing is the transport of a binary that plans without a client: it
// refuses every request.
type refusing struct{ calls atomic.Int64 }

func (r *refusing) RoundTrip(*http.Request) (*http.Response, error) {
	r.calls.Add(1)
	return nil, errors.New("this binary plans; it sends no request")
}

// gqlRequest is a GraphQL request body.
type gqlRequest struct {
	Query     string          `json:"query"`
	Variables json.RawMessage `json:"variables"`
}

// productsHandler is the products subgraph.
func productsHandler(w http.ResponseWriter, r *http.Request) {
	var req gqlRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil || !strings.Contains(req.Query, "topProducts") {
		http.Error(w, "unexpected query", http.StatusBadRequest)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	_, _ = io.WriteString(w, `{"data":{"topProducts":[{"__typename":"Product","upc":"1","name":"Table","price":100},{"__typename":"Product","upc":"2","name":"Chair","price":50}]}}`)
}

// reviewsHandler is the reviews subgraph's HTTP side: _entities answers a
// review per representation.
func reviewsHandler(w http.ResponseWriter, r *http.Request) {
	var req gqlRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil || !strings.Contains(req.Query, "_entities") {
		http.Error(w, "unexpected query", http.StatusBadRequest)
		return
	}
	var vars struct {
		Representations []struct {
			UPC string `json:"upc"`
		} `json:"representations"`
	}
	if err := json.Unmarshal(req.Variables, &vars); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	entities := make([]string, 0, len(vars.Representations))
	for _, rep := range vars.Representations {
		entities = append(entities, fmt.Sprintf(`{"__typename":"Product","reviews":[{"body":"review of %s","author":"ann"}]}`, rep.UPC))
	}
	w.Header().Set("Content-Type", "application/json")
	_, _ = fmt.Fprintf(w, `{"data":{"_entities":[%s]}}`, strings.Join(entities, ","))
}

// wsSubgraph is the reviews subgraph's graphql-transport-ws side: it
// acknowledges connection_init, counts sockets and subscribe messages, and
// sends next messages a test publishes to every active subscription.
type wsSubgraph struct {
	sockets    atomic.Int64
	subscribes atomic.Int64
	mu         sync.Mutex
	active     map[string]*websocket.Conn
	// subscribed receives each subscribe message's id and headers.
	subscribed chan wsSubscribe
}

// wsSubscribe is one subscribe message and its socket's upgrade headers.
type wsSubscribe struct {
	id     string
	header http.Header
}

// newWSSubgraph returns an empty wsSubgraph.
func newWSSubgraph() *wsSubgraph {
	return &wsSubgraph{active: map[string]*websocket.Conn{}, subscribed: make(chan wsSubscribe, 16)}
}

// wsMessage is a graphql-transport-ws message.
type wsMessage struct {
	ID      string          `json:"id,omitempty"`
	Type    string          `json:"type"`
	Payload json.RawMessage `json:"payload,omitempty"`
}

// ServeHTTP serves one socket.
func (s *wsSubgraph) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	c, err := websocket.Accept(w, r, &websocket.AcceptOptions{Subprotocols: []string{"graphql-transport-ws"}})
	if err != nil {
		return
	}
	s.sockets.Add(1)
	c.SetReadLimit(1 << 20)
	ctx := r.Context()
	for {
		_, b, err := c.Read(ctx)
		if err != nil {
			s.drop(c)
			return
		}
		var m wsMessage
		if json.Unmarshal(b, &m) != nil {
			continue
		}
		switch m.Type {
		case "connection_init":
			_ = c.Write(ctx, websocket.MessageText, []byte(`{"type":"connection_ack"}`))
		case "ping":
			_ = c.Write(ctx, websocket.MessageText, []byte(`{"type":"pong"}`))
		case "subscribe":
			s.subscribes.Add(1)
			s.mu.Lock()
			s.active[fmt.Sprintf("%p/%s", c, m.ID)] = c
			s.mu.Unlock()
			s.subscribed <- wsSubscribe{id: m.ID, header: r.Header.Clone()}
		case "complete":
			s.mu.Lock()
			delete(s.active, fmt.Sprintf("%p/%s", c, m.ID))
			s.mu.Unlock()
		}
	}
}

// drop forgets c's subscriptions.
func (s *wsSubgraph) drop(c *websocket.Conn) {
	s.mu.Lock()
	defer s.mu.Unlock()
	prefix := fmt.Sprintf("%p/", c)
	for k := range s.active {
		if strings.HasPrefix(k, prefix) {
			delete(s.active, k)
		}
	}
}

// publish sends a next message of data to every active subscription.
func (s *wsSubgraph) publish(ctx context.Context, data string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	for k, c := range s.active {
		_, id, _ := strings.Cut(k, "/")
		msg := fmt.Sprintf(`{"id":%q,"type":"next","payload":{"data":%s}}`, id, data)
		if err := c.Write(ctx, websocket.MessageText, []byte(msg)); err != nil {
			return err
		}
	}
	return nil
}

// subgraphServers starts the products and reviews subgraphs.
func subgraphServers(tb testing.TB) (products, reviews *httptest.Server, ws *wsSubgraph) {
	tb.Helper()
	ws = newWSSubgraph()
	products = httptest.NewServer(http.HandlerFunc(productsHandler))
	tb.Cleanup(products.Close)
	mux := http.NewServeMux()
	mux.HandleFunc("POST /graphql", reviewsHandler)
	mux.Handle("GET /graphql", ws)
	reviews = httptest.NewServer(mux)
	tb.Cleanup(reviews.Close)
	return products, reviews, ws
}

// subWriter is a subscription's response writer: each flushed payload
// goes to events.
type subWriter struct {
	mu        sync.Mutex
	buf       bytes.Buffer
	events    chan string
	completed chan struct{}
	once      sync.Once
}

func newSubWriter() *subWriter {
	return &subWriter{events: make(chan string, 16), completed: make(chan struct{})}
}

func (w *subWriter) Write(p []byte) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.buf.Write(p)
}

func (w *subWriter) Flush() error {
	w.mu.Lock()
	s := w.buf.String()
	w.buf.Reset()
	w.mu.Unlock()
	if s != "" {
		w.events <- s
	}
	return nil
}

func (w *subWriter) Complete() { w.once.Do(func() { close(w.completed) }) }

func (*subWriter) Heartbeat() error { return nil }

func (w *subWriter) Error(data []byte) {
	w.events <- "error: " + string(data)
}

var _ resolve.SubscriptionResponseWriter = (*subWriter)(nil)
