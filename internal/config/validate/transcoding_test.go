// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package validate

import (
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/ravindu-rev/ruralz/internal/config/hub"
	"github.com/ravindu-rev/ruralz/internal/grpc/descriptor/descriptortest"
	"github.com/ravindu-rev/ruralz/internal/grpc/transcode"
)

// services are the descriptor sets that the Upstreams of the tests pin, each a
// service shop.v1.Carts by its methods.
func services(t *testing.T) map[string]*transcode.Shared {
	t.Helper()
	var overlaps strings.Builder
	for i := range 34 {
		// Each has one segment that is a name where that of every other is any.
		segments := slices.Repeat([]string{"*"}, 34)
		segments[i] = fmt.Sprintf("s%d", i)
		fmt.Fprintf(&overlaps, "rpc M%d(Cart) returns (Cart) { option (google.api.http) = {get: \"/o/%s\"}; }\n", i, strings.Join(segments, "/"))
	}
	out := map[string]*transcode.Shared{}
	for name, methods := range map[string]string{
		"carts": `
			rpc Get(Cart) returns (Cart) { option (google.api.http) = {get: "/v1/carts/{id}"}; }
			rpc Add(Cart) returns (Cart) { option (google.api.http) = {post: "/v1/carts", body: "*"}; }
			rpc Watch(Cart) returns (stream Cart) { option (google.api.http) = {get: "/v1/carts/{id}/events"}; }
			rpc Count(Cart) returns (Cart);`,
		"streaming": `
			rpc Get(Cart) returns (stream Cart) { option (google.api.http) = {get: "/v1/carts/{id}"}; }
			rpc Add(Cart) returns (Cart) { option (google.api.http) = {post: "/v1/carts", body: "*"}; }`,
		"bare": `rpc Get(Cart) returns (Cart);`,
		"broken": `
			rpc Get(Cart) returns (Cart) { option (google.api.http) = {get: "/v1/carts/{number}"}; }`,
		"equal": `
			rpc Get(Cart) returns (Cart) { option (google.api.http) = {get: "/v1/carts/{id}"}; }
			rpc Find(Cart) returns (Cart) { option (google.api.http) = {get: "/v1/carts/{name}"}; }
			rpc Add(Cart) returns (Cart) { option (google.api.http) = {post: "/v2/carts", body: "*"}; }`,
		"overlapping": overlaps.String(),
	} {
		out[name] = transcode.Share(descriptortest.Parse(t, descriptortest.Source{Name: name + ".proto", Text: `
			syntax = "proto3";
			package shop.v1;
			import "google/api/annotations.proto";
			message Cart { string id = 1; string name = 2; }
			service Carts {` + methods + "}"}))
	}
	return out
}

// setDigest returns the digest that the tests pin the set name with, and setName the
// name of the set of a digest.
func setDigest(name string) string {
	return "sha256:" + strings.Repeat("0", 64-2*len(name)) + fmt.Sprintf("%x", name)
}

func setName(digest string) string {
	var name []byte
	_, _ = fmt.Sscanf(strings.TrimLeft(strings.TrimPrefix(digest, "sha256:"), "0"), "%x", &name)
	return string(name)
}

// pinning returns the Upstream name of a protocol that pins the set of descriptors
// set, and no descriptors for "".
func pinning(name, protocol, set string) string {
	out := "---\napiVersion: ruralz/v1alpha1\nkind: Upstream\nmetadata: {name: " + name + "}\nspec:\n  protocol: " + protocol + "\n  endpoints: [{address: \"cart.shop.svc:9000\"}]\n"
	if set != "" {
		out += "  grpc: {descriptors: {file: " + set + ".binpb, digest: \"" + setDigest(set) + "\"}}\n"
	}
	return out
}

// routeTo returns the Route r with the match match to the Upstreams ups, and with the
// spec lines extra.
func routeTo(match, ups, extra string) string {
	return "---\napiVersion: ruralz/v1alpha1\nkind: Route\nmetadata: {name: r}\nspec:\n  match: " + match + "\n  upstreams: " + ups + "\n" + extra
}

// rewriting returns a transform.request Policy that sets a target of the request.
func rewriting(name, target string) string {
	return "---\napiVersion: ruralz/v1alpha1\nkind: Policy\nmetadata: {name: " + name + "}\nspec:\n  type: transform.request\n  config: {set: [{target: " + target + ", valueExpression: \"'/v1/carts/1'\"}]}\n"
}

// TestTranscodingRoutes covers RZ-CFG-061, the descriptors that a Route needs that
// makes calls of requests or requests of calls (docs/architecture/07-multi-protocol.md
// "Validation rules"): each of its Upstreams pins a set, whose HTTP rules hold, and the
// Route reaches a unary method by one of them, with no two equal rules among those it
// reaches. A set that is not at hand is judged when it is.
func TestTranscodingRoutes(t *testing.T) {
	const (
		cart   = "[{name: cart}]"
		carts  = "[{name: cart}, {name: other}]"
		byPath = "{path: {prefix: /v1/carts}}"
		calls  = "{grpc: {service: shop.v1.Carts}}"
	)
	tests := []struct {
		name string
		docs []string
		want []string
	}{
		{"requests", []string{pinning("cart", "grpc", "carts"), routeTo(byPath, cart, "")}, nil},
		{"requests without descriptors", []string{pinning("cart", "grpc", ""), routeTo(byPath, cart, "")}, []string{
			`extra.yaml:13:15 error RZ-CFG-061 Route/r spec.upstreams[name=cart]: Upstream "cart" pins no grpc.descriptors, whose google.api.http rules say which call an HTTP request is (pin a FileDescriptorSet of the services as grpc.descriptors) (declared in extra.yaml:1:1)`,
		}},
		{"requests to an Upstream without descriptors beside another", []string{pinning("cart", "grpc", "carts"), pinning("other", "grpc", ""), routeTo(byPath, carts, "")}, []string{
			`extra.yaml:21:29 error RZ-CFG-061 Route/r spec.upstreams[name=other]: Upstream "other" pins no grpc.descriptors, whose google.api.http rules say which call an HTTP request is (pin a FileDescriptorSet of the services as grpc.descriptors) (declared in extra.yaml:8:1)`,
		}},
		{"requests by a broken rule", []string{pinning("cart", "grpc", "broken"), pinning("other", "grpc", "unread"), routeTo(byPath, carts, "")}, []string{
			`extra.yaml:22:15 error RZ-CFG-061 Route/r spec.upstreams[name=cart]: the google.api.http rule of method "shop.v1.Carts.Get" binds the field "number" in the path, and message "shop.v1.Cart" has no field "number" (descriptors pinned in extra.yaml:7:23)`,
		}},
		{"requests by a set that is not at hand", []string{pinning("cart", "grpc", "unread"), pinning("other", "grpc", "carts"), routeTo("{path: {prefix: /v9}}", carts, "")}, nil},
		{"requests without a rule", []string{pinning("cart", "grpc", "bare"), routeTo(byPath, cart, "")}, []string{
			`extra.yaml:14:14 error RZ-CFG-061 Route/r spec.upstreams: the descriptors have no google.api.http rule (annotate a unary method with option (google.api.http)) (descriptors pinned in extra.yaml:7:23)`,
		}},
		{"requests that no rule takes", []string{pinning("cart", "grpc", "carts"), routeTo("{path: {prefix: /v1/orders}}", cart, "")}, []string{
			`extra.yaml:14:14 error RZ-CFG-061 Route/r spec.upstreams: no google.api.http rule of the descriptors takes a request that the Route matches (match the requests of a rule, such as GET /v1/carts/{id} of method "shop.v1.Carts.Get") (descriptors pinned in extra.yaml:7:23)`,
		}},
		{"requests whose HTTP methods no rule takes", []string{pinning("cart", "grpc", "carts"), routeTo("{path: {prefix: /v1/carts}, methods: [DELETE, PATCH]}", cart, "")}, []string{
			`extra.yaml:14:14 error RZ-CFG-061 Route/r spec.upstreams: no google.api.http rule of the descriptors takes a request that the Route matches (match the requests of a rule, such as GET /v1/carts/{id} of method "shop.v1.Carts.Get") (descriptors pinned in extra.yaml:7:23)`,
		}},
		{"requests of methods that stream", []string{pinning("cart", "grpc", "carts"), routeTo("{path: {template: \"/v1/carts/{id}/events\"}}", cart, "")}, []string{
			`extra.yaml:14:14 error RZ-CFG-061 Route/r spec.upstreams: the google.api.http rules that take the requests of the Route are those of methods that stream, such as "shop.v1.Carts.Watch" (descriptors pinned in extra.yaml:7:23)`,
		}},
		{"requests of methods that stream elsewhere", []string{pinning("cart", "grpc", "carts"), pinning("other", "grpc", "streaming"), routeTo("{path: {template: \"/v1/carts/{id}\"}}", carts, "")}, []string{
			`extra.yaml:22:14 error RZ-CFG-061 Route/r spec.upstreams: the google.api.http rules that take the requests of the Route are those of methods that not every Upstream has as a unary one, such as "shop.v1.Carts.Get" (descriptors pinned in extra.yaml:7:23)`,
		}},
		{"requests by two equal rules", []string{pinning("cart", "grpc", "equal"), routeTo(byPath, cart, "")}, []string{
			`extra.yaml:14:14 error RZ-CFG-061 Route/r spec.upstreams: the google.api.http rule of method "shop.v1.Carts.Find" has the path template "/v1/carts/{name}" for GET, which matches the same paths as "/v1/carts/{id}" in the google.api.http rule of method "shop.v1.Carts.Get" (give each method a path of its own, or pin a descriptor set without one of them) (descriptors pinned in extra.yaml:7:23)`,
		}},
		{"requests beside two equal rules", []string{pinning("cart", "grpc", "equal"), routeTo("{path: {prefix: /v2}}", cart, "")}, nil},
		{"requests by rules that overlap too much", []string{pinning("cart", "grpc", "overlapping"), routeTo("{path: {prefix: /}}", cart, "")}, []string{
			`extra.yaml:14:14 error RZ-CFG-061 Route/r spec.upstreams: the google.api.http rules of the methods that the Route can reach overlap in too many ways to find a method by its path (narrow the path of the Route, or pin a descriptor set with fewer services) (descriptors pinned in extra.yaml:7:23)`,
		}},
		{"requests whose path a Policy writes", []string{pinning("cart", "grpc", "carts"), rewriting("p", "path"), routeTo("{path: {prefix: /old}}", cart, "  policies: [{name: p}]\n")}, nil},
		{"requests whose header a Policy writes", []string{pinning("cart", "grpc", "carts"), rewriting("p", "header, name: x-cart"), routeTo("{path: {prefix: /old}}", cart, "  policies: [{name: p}]\n")}, []string{
			`extra.yaml:21:14 error RZ-CFG-061 Route/r spec.upstreams: no google.api.http rule of the descriptors takes a request that the Route matches (match the requests of a rule, such as GET /v1/carts/{id} of method "shop.v1.Carts.Get") (descriptors pinned in extra.yaml:7:23)`,
		}},
		{"requests with a path that is no criterion", []string{pinning("cart", "grpc", "carts"), routeTo("{path: {template: \"/v1/{\"}}", cart, "")}, []string{
			`extra.yaml:13:28 error RZ-CFG-005 Route/r spec.match.path.template: path template "/v1/{": segment 2 "{" has a brace outside a whole-segment {name} parameter`,
		}},
		{"requests to an unknown Upstream", []string{pinning("cart", "grpc", "broken"), routeTo(byPath, carts, "")}, []string{
			`extra.yaml:14:15 error RZ-CFG-061 Route/r spec.upstreams[name=cart]: the google.api.http rule of method "shop.v1.Carts.Get" binds the field "number" in the path, and message "shop.v1.Cart" has no field "number" (descriptors pinned in extra.yaml:7:23)`,
			`extra.yaml:14:36 error RZ-CFG-009 Route/r spec.upstreams[name=other].name: Upstream "other" not found`,
		}},
		{"requests that stay requests", []string{pinning("cart", "http", "broken"), routeTo(byPath, cart, "")}, nil},
		{"calls", []string{pinning("cart", "http", "carts"), routeTo(calls, cart, "")}, nil},
		{"calls without descriptors", []string{pinning("cart", "http", ""), routeTo(calls, cart, "")}, []string{
			`extra.yaml:13:15 error RZ-CFG-061 Route/r spec.upstreams[name=cart]: Upstream "cart" pins no grpc.descriptors, whose google.api.http rules say which HTTP request a call is (pin a FileDescriptorSet of the services as grpc.descriptors) (declared in extra.yaml:1:1)`,
		}},
		{"calls by a broken rule", []string{pinning("cart", "http", "broken"), routeTo(calls, cart, "")}, []string{
			`extra.yaml:14:15 error RZ-CFG-061 Route/r spec.upstreams[name=cart]: the google.api.http rule of method "shop.v1.Carts.Get" binds the field "number" in the path, and message "shop.v1.Cart" has no field "number" (descriptors pinned in extra.yaml:7:23)`,
		}},
		{"calls by a set that is not at hand", []string{pinning("cart", "http", "unread"), routeTo(calls, cart, "")}, nil},
		{"calls without a rule", []string{pinning("cart", "http", "carts"), routeTo("{grpc: {service: shop.v1.Carts, method: Count}}", cart, "")}, []string{
			`extra.yaml:14:14 error RZ-CFG-061 Route/r spec.upstreams: no method that the Route matches has an HTTP request, such as "shop.v1.Carts.Count", which has no google.api.http rule that says a whole path (descriptors pinned in extra.yaml:7:23)`,
		}},
		{"calls of methods that stream", []string{pinning("cart", "http", "carts"), routeTo("{grpc: {service: shop.v1.Carts, method: Watch}}", cart, "")}, []string{
			`extra.yaml:14:14 error RZ-CFG-061 Route/r spec.upstreams: no method that the Route matches has an HTTP request, such as "shop.v1.Carts.Watch", which streams (descriptors pinned in extra.yaml:7:23)`,
		}},
		{"calls of methods that stream elsewhere", []string{pinning("cart", "http", "carts"), pinning("other", "http", "streaming"), routeTo("{grpc: {service: shop.v1.Carts, method: Get}}", carts, "")}, []string{
			`extra.yaml:22:14 error RZ-CFG-061 Route/r spec.upstreams: no method that the Route matches has an HTTP request, such as "shop.v1.Carts.Get", which not every Upstream has with a rule to be sent by (descriptors pinned in extra.yaml:7:23)`,
		}},
		{"calls of a service that is not described", []string{pinning("cart", "http", "carts"), routeTo("{grpc: {service: shop.v1.Orders}}", cart, "")}, []string{
			`extra.yaml:14:14 error RZ-CFG-061 Route/r spec.upstreams: the descriptors have no method that the Route matches (descriptors pinned in extra.yaml:7:23)`,
		}},
		{"calls by two equal rules", []string{pinning("cart", "http", "equal"), routeTo(calls, cart, "")}, []string{
			`extra.yaml:14:14 error RZ-CFG-061 Route/r spec.upstreams: the google.api.http rule of method "shop.v1.Carts.Find" has the path template "/v1/carts/{name}" for GET, which matches the same paths as "/v1/carts/{id}" in the google.api.http rule of method "shop.v1.Carts.Get" (give each method a path of its own, or pin a descriptor set without one of them) (descriptors pinned in extra.yaml:7:23)`,
		}},
		{"calls by two equal rules of the second Upstream", []string{pinning("cart", "http", "carts"), pinning("other", "http", "equal"), routeTo(calls, carts, "")}, []string{
			`extra.yaml:22:14 error RZ-CFG-061 Route/r spec.upstreams: the google.api.http rule of method "shop.v1.Carts.Find" has the path template "/v1/carts/{name}" for GET, which matches the same paths as "/v1/carts/{id}" in the google.api.http rule of method "shop.v1.Carts.Get" (give each method a path of its own, or pin a descriptor set without one of them) (descriptors pinned in extra.yaml:15:23)`,
		}},
		{"calls whose method a Policy writes", []string{pinning("cart", "http", "carts"), rewriting("p", "path"), routeTo("{grpc: {service: shop.v1.Orders}}", cart, "  policies: [{name: p}]\n")}, nil},
		{"calls that stay calls", []string{pinning("cart", "grpc", "broken"), routeTo(calls, cart, "")}, nil},
	}
	v := newValidator(t, nil)
	sets := services(t)
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			files := readDirs(t, baseDir)
			files["extra.yaml"] = strings.TrimPrefix(strings.Join(tc.docs, ""), "---\n")
			b, table := loadFiles(t, files)
			_, ds := stageH(t, v, b.WithPinned(pinnedSets(b, sets)), table, 2)
			want := strings.Join(tc.want, "\n")
			if want != "" {
				want += "\n"
			}
			if got := diagText(t, ds); got != want {
				t.Errorf("stage H:\n%s\nwant\n%s", got, want)
			}
		})
	}
}

// TestTranscodingRewrittenPath covers which Policies take the path away from what a
// Route says of its requests: a transform.request that writes the path, of the Route
// itself or of the Gateway, where the Route neither excludes nor replaces it. The path
// that an Upstream-scope Policy writes is that of the call or the request that was made
// already.
func TestTranscodingRewrittenPath(t *testing.T) {
	v := newValidator(t, nil)
	sets := services(t)
	for _, tc := range []struct {
		name    string
		gateway string // a Policy beside those of the base Gateway
		ups     string // the Policies of the Upstream
		extra   string // the spec lines of the Route
		writes  bool
	}{
		{"nobody", "", "", "", false},
		{"the Route", "", "", "  policies: [{name: path}]\n", true},
		{"the Route another value", "", "", "  policies: [{name: header}]\n", false},
		{"the Gateway", "path", "", "", true},
		{"the Gateway another value", "header", "", "", false},
		{"the Gateway, excluded", "path", "", "  excludePolicies: [{name: path}]\n", false},
		{"the Gateway, replaced", "path", "", "  policies: [{name: slot}]\n", false},
		{"the Gateway, beside another slot", "path", "", "  policies: [{name: cors}]\n", true},
		{"the Upstream", "", "path", "", false},
	} {
		for _, dir := range []struct{ name, protocol, match string }{
			{"requests", "grpc", "{path: {prefix: /old}}"}, {"calls", "http", "{grpc: {service: old.Carts}}"},
		} {
			t.Run(tc.name+" of "+dir.name, func(t *testing.T) {
				files := readDirs(t, baseDir)
				if tc.gateway != "" {
					files["ruralz.yaml"] += "    - name: " + tc.gateway + "\n"
				}
				up := pinning("cart", dir.protocol, "carts")
				if tc.ups != "" {
					up += "  policies: [{name: " + tc.ups + "}]\n"
				}
				files["extra.yaml"] = strings.TrimPrefix(up, "---\n") + rewriting("path", "path") + rewriting("header", "header, name: x-cart") +
					rewriting("slot", "header, name: x-cart") + "  slot: path\n" +
					"---\napiVersion: ruralz/v1alpha1\nkind: Policy\nmetadata: {name: cors}\nspec: {type: cors, config: {allowOrigins: [\"https://shop.example\"]}}\n" +
					routeTo(dir.match, "[{name: cart}]", tc.extra)
				b, table := loadFiles(t, files)
				_, ds := stageH(t, v, b.WithPinned(pinnedSets(b, sets)), table, 2)
				if got := diagText(t, ds); (got == "") != tc.writes || got != "" && !strings.Contains(got, "RZ-CFG-061 Route/r spec.upstreams: no ") && !strings.Contains(got, "RZ-CFG-061 Route/r spec.upstreams: the descriptors have no method") {
					t.Errorf("stage H:\n%s\nwant RZ-CFG-061: %t", got, !tc.writes)
				}
			})
		}
	}
}

// pinnedSets returns what the descriptors that b pins are, by their names in sets.
func pinnedSets(b *hub.Bundle, sets map[string]*transcode.Shared) map[hub.PinnedKey]any {
	values := map[hub.PinnedKey]any{}
	for _, p := range b.Pins() {
		name := hub.PinnedName(p.Content)
		if s := sets[setName(name)]; s != nil {
			values[hub.PinnedKey{Field: p.Field, Name: name}] = s
		}
	}
	return values
}
