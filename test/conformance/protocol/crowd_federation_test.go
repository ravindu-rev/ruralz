// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

//go:build integration

package protocol

import (
	"context"
	"fmt"
	"net/http"
	"path"
	"strconv"
	"strings"
	"testing"

	"github.com/ravindu-rev/ruralz/internal/telemetry/catalog"
	"github.com/ravindu-rev/ruralz/internal/testkit/mockgraph"
)

// crowdBooks is how many books an operation of a crowd asks for: the Node reads the values
// of each in one answer, writes a representation of it, and reads what another subgraph
// knows of it.
const crowdBooks = 1500

// TestCrowdOfFederatedOperations checks a crowd of operations with thousands of entities,
// whose values the Node has in memory while it waits for the second subgraph.
func TestCrowdOfFederatedOperations(t *testing.T) {
	t.Parallel()
	n := newLibrary(t)
	t.Logf("rule: %s", buffersDoc)
	n.start(t, newTopology(t, n.pins), func() []byte {
		var b graphQLBundle
		b.crowdGateway()
		b.policy("generous", "validation.graphql", "{maxComplexity: 100000}")
		for name := range n.origin.library {
			b.upstream(name+"-"+upH1.String(), "graphql", n.origin.addr(upH1), patientUpstream)
		}
		b.route("library", "path: {exact: /library}", n.onGraph(graphFile(version2), upH1, patientRoute()), "generous")
		return []byte(b.text.String())
	}, crowdEnv()...)
	// The library has as many books as somebody asks for, the first two of which are lent.
	n.origin.library[mockgraph.Books].Query["books"] = mockgraph.Field(func(c mockgraph.Call) any {
		take, _ := c.Arguments["take"].(float64)
		list := make([]any, int(take))
		for i := range list {
			list[i] = mockgraph.Object{
				mockgraph.TypeName: "Book", "isbn": strconv.Itoa(i + 1), "title": "T", "weight": 400,
				"size": mockgraph.Object{mockgraph.TypeName: "Size", "height": 20},
			}
		}
		return list
	})
	// Each kind of operation with what the result has of the book with a number.
	kinds := []struct {
		fields string
		of     func(isbn int) string
	}{
		{"title loans { id }", func(isbn int) string {
			if isbn > 2 {
				return `{"title":"T","loans":[]}`
			}
			return fmt.Sprintf(`{"title":"T","loans":[{"id":"l%d"}]}`, isbn)
		}},
		{"isbn postage", func(isbn int) string { return fmt.Sprintf(`{"isbn":"%d","postage":600}`, isbn) }},
	}
	ask := func(kind int, id string, take int, header ...[2]string) request {
		return request{
			Method: http.MethodPost, Target: "/library", Header: withCase(id, append(header, [2]string{"Content-Type", jsonType})...),
			Body: []byte(operationBody("query Shelf($take: Int) { books(take: $take) { "+kinds[kind].fields+" } }", fmt.Sprintf(`"variables":{"take":%d}`, take))),
		}
	}
	data := func(kind, take int) string {
		list := make([]string, take)
		for i := range list {
			list[i] = kinds[kind].of(i + 1)
		}
		return `{"books":[` + strings.Join(list, ",") + `]}`
	}
	id := n.origin.newCase()
	crowd{
		gateway: n.gateway, p: h1, kinds: len(kinds),
		request: func(_ *testing.T, i int, held bool) request {
			if !held {
				return ask(i%len(kinds), n.origin.newCase(), crowdBooks)
			}
			return ask(i%len(kinds), id, crowdBooks, [2]string{subgraphField, mockgraph.Loans + "=" + serviceHolds})
		},
		arrived: func() (all int) {
			for _, s := range n.origin.requests(id) {
				if path.Base(s.RequestURI) == mockgraph.Loans {
					all++
				}
			}
			return all
		},
		release: func() { n.origin.releaseCase(id) },
		answered: func(t *testing.T, i int, r *response) bool {
			t.Helper()
			if r.Status == http.StatusOK {
				wantData(t, r, data(i%len(kinds), crowdBooks))
				return true
			}
			wantProblem(t, r, http.StatusServiceUnavailable, "RZ-RT-004")
			return false
		},
		serves: func(t *testing.T) {
			t.Helper()
			for kind := range kinds {
				wantData(t, n.do(t, h1, ask(kind, n.origin.newCase(), 3)), data(kind, 3))
			}
		},
	}.come(t)
}

// crowdAliases is how many fields the operation of clients with one plan has. The plan
// takes some 500 bytes for each (docs/architecture/07-multi-protocol.md "Planning"), so a
// Node that a crowd comes to has room for no more than two dozen of such operations if each
// has a plan of its own.
const crowdAliases = 900

// TestCrowdOfOnePlan checks clients that run the same large operation together. The Node
// holds its plan once, so there is room for all of them, and nothing stays taken after the
// last one.
func TestCrowdOfOnePlan(t *testing.T) {
	t.Parallel()
	n := newLibrary(t)
	t.Logf("rule: %s", graphPlanning)
	n.start(t, newTopology(t, n.pins), func() []byte {
		var b graphQLBundle
		b.crowdGateway()
		b.policy("generous", "validation.graphql", fmt.Sprintf("{maxAliases: %d, maxComplexity: 100000}", crowdAliases))
		for name := range n.origin.library {
			b.upstream(name+"-"+upH1.String(), "graphql", n.origin.addr(upH1), patientUpstream)
		}
		b.route("library", "path: {exact: /library}", n.onGraph(graphFile(version2), upH1, patientRoute()), "generous")
		return []byte(b.text.String())
	})
	var fields, values []string
	for i := range crowdAliases {
		name := "a" + strconv.Itoa(i)
		fields, values = append(fields, name+": id"), append(values, `"`+name+`":"l1"`)
	}
	type answer struct {
		r   *response
		err error
	}
	id, ctx, answers := n.origin.newCase(), guard(t, 2*holdWait), make(chan answer, crowdSize)
	// No operation has its answer before the last one waits for the subgraph too.
	waits, ended := context.WithCancel(ctx)
	defer ended()
	for i := range crowdSize {
		go func() {
			defer ended()
			r, err := n.send(ctx, h1, request{
				Method: http.MethodPost, Target: "/library",
				Header: withCase(id, [2]string{"Content-Type", jsonType}, [2]string{subgraphField, mockgraph.Loans + "=" + serviceHolds}),
				Body:   []byte(operationBody("{ overdue { " + strings.Join(fields, " ") + " } }")),
			})
			answers <- answer{r, err}
		}()
		if err := n.origin.waitHeld(waits, id, i+1); err != nil {
			a := <-answers
			t.Fatalf("operation %d of %d ends with %v, %v beside the others", i+1, crowdSize, a.r, a.err)
		}
	}
	n.origin.releaseCase(id)
	for range crowdSize {
		a := <-answers
		if a.err != nil {
			t.Fatal(a.err)
		}
		wantData(t, a.r, `{"overdue":[{`+strings.Join(values, ",")+`}]}`)
	}
	for held := 1.0; held != 0; {
		var err error
		if held, err = n.metrics(ctx, t).Value(catalog.NodeBufferedBytes, nil); err != nil {
			t.Fatal(err)
		}
	}
}
