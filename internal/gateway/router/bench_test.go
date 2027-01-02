// Copyright 2027 Revington
// SPDX-License-Identifier: Apache-2.0

package router

import (
	"fmt"
	"strings"
	"testing"

	"github.com/ravindu-rev/ruralz/internal/expr"
	"github.com/ravindu-rev/ruralz/internal/routematch"
	"github.com/ravindu-rev/ruralz/pkg/config/v1alpha1"
)

// benchRoutes is how many Routes the benchmarked Routers have.
const benchRoutes = 1000

// BenchmarkMatch measures Match on a listener of 1,000 Routes with path templates.
func BenchmarkMatch(b *testing.B) {
	specs := make([]spec, benchRoutes)
	for i := range specs {
		specs[i] = spec{fmt.Sprintf("route-%d", i), v1alpha1.RouteMatch{Path: templatePath(fmt.Sprintf("/shop/r%d/{id}/state", i))}}
	}
	r := newFixture(b, nil, specs...).r
	q := matchRequest("POST", "api.shop.example", "/shop/r777/42/state", nil)
	params := make([]expr.Param, 0, r.MaxParams())
	b.ReportAllocs()
	for b.Loop() {
		if r.Match(q, params).Route != 777 {
			b.Fatal("the Route is another one")
		}
	}
}

// BenchmarkMatchTopic measures the same as BenchmarkMatch for messages: 1,000 Routes
// with a topic of four levels, the third of which has a name.
func BenchmarkMatchTopic(b *testing.B) {
	specs := make([]spec, benchRoutes)
	for i := range specs {
		specs[i] = spec{fmt.Sprintf("route-%d", i), v1alpha1.RouteMatch{Topic: fmt.Sprintf("shop/r%d/{id}/state", i)}}
	}
	r := newTopics(b, routematch.SlashLevels, specs...).r
	q := matchRequest("POST", "", "/shop/r777/42/state", nil)
	params := make([]expr.Param, 0, r.MaxParams())
	b.ReportAllocs()
	for b.Loop() {
		if r.Match(q, params).Route != 777 {
			b.Fatal("the Route is another one")
		}
	}
}

// BenchmarkMatchLongTopic measures a topic of the 65,535 bytes that MQTT allows, in as
// many levels, on a Router that looks at three of them.
func BenchmarkMatchLongTopic(b *testing.B) {
	r := newTopics(b, routematch.SlashLevels,
		spec{"all", v1alpha1.RouteMatch{Topic: "{all...}"}},
		spec{"three", v1alpha1.RouteMatch{Topic: "{a}/{b}/{c}"}},
	).r
	q := matchRequest("POST", "", "/"+strings.Repeat("a/", 65535/2), nil)
	params := make([]expr.Param, 0, r.MaxParams())
	b.ReportAllocs()
	for b.Loop() {
		if r.Match(q, params).Route != 0 {
			b.Fatal("the Route is another one")
		}
	}
}
