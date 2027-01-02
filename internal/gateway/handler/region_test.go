// Copyright 2027 Revington
// SPDX-License-Identifier: Apache-2.0

package handler

import (
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"github.com/ravindu-rev/ruralz/internal/gateway/ingress"
	"github.com/ravindu-rev/ruralz/internal/telemetry/emit"
	"github.com/ravindu-rev/ruralz/pkg/config/v1alpha1"
)

// The variable region, the Region of the Node, in what a Node evaluates over a
// request (docs/architecture/02-configuration-model.md "Variables"): every path that
// a request, a message or an answer of the Response Cache takes gives it.

// home is the Region of the Nodes in this file.
const home = "eu-west-1"

// inHome puts a Node in home.
func inHome(o *kitOptions) { o.region = home }

// itemsRoute returns the Route name on /items/{id} with the lines match of its match and
// the spec lines extra.
func itemsRoute(name, match, extra string) string {
	return resource("Route", name, "  match:\n    path:\n      template: \"/items/{id}\"\n"+match+extra)
}

// toUpstream are the spec.upstreams lines of a Route to the Upstream name.
func toUpstream(name string) string { return "  upstreams:\n    - name: " + name + "\n" }

// plainUpstream returns the http Upstream name with the spec lines extra.
func plainUpstream(name, extra string) string {
	return resource("Upstream", name, "  protocol: http\n  endpoints:\n    - address: \""+name+".example:80\"\n"+extra)
}

// TestRegionOfARequest covers every kind of expression over the request of a client,
// on a Node in a Region and on one without.
func TestRegionOfARequest(t *testing.T) {
	tell := policy("tell", v1alpha1.PolicyTypeHeaders, `{"request":{"set":[{"name":"X-Region","valueExpression":"region"}]}}`, "")
	for _, tt := range []struct {
		name string
		docs []string
		// want and without are what the Upstreams get, or what the client gets where
		// they get nothing, on a Node in home and on one without a Region.
		want, without string
	}{
		{
			"match.when",
			[]string{
				itemsRoute("here", "    when: region == \"eu-west-1\"\n", toUpstream("here")), itemsRoute("else", "", toUpstream("else")),
				plainUpstream("here", ""), plainUpstream("else", ""),
			},
			"GET here.example:80/items/7", "GET else.example:80/items/7",
		},
		{
			"the config of a Policy of the Route",
			[]string{itemsRoute("items", "", toUpstream("web")+attached("tell")), plainUpstream("web", ""), tell},
			"GET web.example:80/items/7 eu-west-1", "GET web.example:80/items/7 ",
		},
		{
			"the config of a Policy of the Upstream",
			[]string{itemsRoute("items", "", toUpstream("web")), plainUpstream("web", attached("tell")), tell},
			"GET web.example:80/items/7 eu-west-1", "GET web.example:80/items/7 ",
		},
		{
			"Policy.spec.when",
			[]string{
				itemsRoute("items", "", toUpstream("web")+attached("abroad")), plainUpstream("web", ""),
				policy("abroad", v1alpha1.PolicyTypeHeaders, `{"request":{"set":[{"name":"X-Region","value":"none"}]}}`, "  when: region == \"\"\n"),
			},
			"GET web.example:80/items/7", "GET web.example:80/items/7 none",
		},
		{
			"the steps of a composition",
			[]string{
				itemsRoute("items", "", "  composition:\n    mode: sequential\n    steps:\n"+
					"      - {name: one, upstream: web, pathExpression: '\"/of/\" + region'}\n"+
					"      - {name: two, upstream: web, when: 'region == \"\"', pathExpression: '\"/none\"'}\n"),
				plainUpstream("web", ""),
			},
			"GET web.example:80/of/eu-west-1", "GET web.example:80/of/, GET web.example:80/none",
		},
		{
			"the variables of a GraphQL operation",
			[]string{
				itemsRoute("items", "", toUpstream("shop")+"  graphql:\n    operation:\n      document: \"query Q($r: String) { items(region: $r) }\"\n      variables: {r: region}\n"),
				graphUpstream("shop", ""),
			},
			`POST shop.example:4000/graphql {"query":"query Q($r:String){items(region:$r)}","operationName":"Q","variables":{"r":"eu-west-1"}}`,
			`POST shop.example:4000/graphql {"query":"query Q($r:String){items(region:$r)}","operationName":"Q","variables":{"r":""}}`,
		},
		{
			"the location of a redirect",
			[]string{itemsRoute("items", "", "  redirect:\n    locationExpression: '\"https://web.example/\" + region + request.path'\n")},
			"302 https://web.example/eu-west-1/items/7", "302 https://web.example//items/7",
		},
		{
			"a rule of authz.cel",
			[]string{
				itemsRoute("items", "", toUpstream("web")+attached("at-home")), plainUpstream("web", ""),
				policy("at-home", v1alpha1.PolicyTypeAuthzCEL, `{"rule":"region == \"eu-west-1\""}`, ""),
			},
			"GET web.example:80/items/7", "403 ",
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			for region, want := range map[string]string{home: tt.want, "": tt.without} {
				n := newServed(t, nil, func(sent) reply { return jsonReply(`{"data":{"items":[]}}`) }, func(o *kitOptions) { o.region = region })
				n.apply(nil, append([]string{edge("")}, tt.docs...)...)
				res := n.get("/items/7")
				var got []string
				for _, s := range n.ups.take() {
					line := s.method + " " + s.host + s.uri
					if v, ok := s.header["X-Region"]; ok {
						line += " " + strings.Join(v, ",")
					}
					if s.body != "" {
						line += " " + s.body
					}
					got = append(got, line)
				}
				if got == nil {
					got = []string{fmt.Sprintf("%d %s", res.Code, res.Header().Get("Location"))}
				}
				if text := strings.Join(got, ", "); text != want {
					t.Errorf("on a Node in %q: %s, want %s", region, text, want)
				}
			}
		})
	}
}

// TestRegionInTheAccessLog checks that accessLog.when reads the Region of the Node once the
// exchange has ended.
func TestRegionInTheAccessLog(t *testing.T) {
	for when, want := range map[string]int{`region == "eu-west-1"`: 1, `region != "eu-west-1"`: 0} {
		n := newServed(t, nil, func(sent) reply { return jsonReply(`{}`) }, inHome)
		n.apply(nil, edge("  telemetry:\n    accessLog:\n      when: '"+when+"'\n"), itemsRoute("items", "", toUpstream("web")), plainUpstream("web", ""))
		if res := n.get("/items/7"); res.Code != http.StatusOK {
			t.Fatalf("answered %d %s", res.Code, res.Body)
		}
		if got := len(n.alog.Records()); got != want {
			t.Errorf("accessLog.when %s lets %d records through, want %d", when, got, want)
		}
	}
}

// TestRegionInAHashKey checks that loadBalancing.hashKey reads the Region of the Node, for
// a leg of the Route and for the copy that its mirror gets: both go where the same text
// written into the key sends them, and not where an empty one does.
func TestRegionInAHashKey(t *testing.T) {
	ring := func(name, key string) string {
		spec := "  protocol: http\n  loadBalancing: {algorithm: ring-hash, hashKey: '" + key + "'}\n  endpoints:\n"
		for i := range 64 {
			spec += fmt.Sprintf("    - address: \"%s-%d.example:80\"\n", name, i)
		}
		return resource("Upstream", name, spec)
	}
	hosts := func(key string) string {
		n := newServed(t, nil, func(sent) reply { return jsonReply(`{}`) }, inHome, func(o *kitOptions) { o.mirrors = true })
		n.apply(nil, edge(""), ring("web", key), ring("shadow", key), itemsRoute("items", "", toUpstream("web")+"  mirrors:\n    - upstream: shadow\n"))
		if res := n.get("/items/7"); res.Code != http.StatusOK {
			t.Fatalf("answered %d %s", res.Code, res.Body)
		}
		var legs []sent
		waitUntil(t, "the copy for the mirror", func() bool { legs = append(legs, n.ups.take()...); return len(legs) == 2 })
		of := map[bool]string{}
		for _, s := range legs {
			of[strings.HasPrefix(s.host, "shadow-")] = s.host
		}
		return of[false] + " " + of[true]
	}
	got, same, empty := hosts("region"), hosts(`"eu-west-1"`), hosts(`""`)
	if got != same || got == empty {
		t.Errorf("the key region sends a request to %s, the key \"eu-west-1\" to %s and an empty one to %s", got, same, empty)
	}
}

// TestRegionOfARefresh checks that the Response Cache refreshes an answer with the Region of
// the Node in the expressions of its request, when no client waits for it.
func TestRegionOfARefresh(t *testing.T) {
	n := newServed(t, nil, numbered(func(i int) string { return fmt.Sprintf(`{"n":%d}`, i) }), inHome)
	s := n.apply(nil, edge(""), itemsRoute("items", "", toUpstream("web")+attached("keep")), plainUpstream("web", attached("tell")),
		policy("keep", v1alpha1.PolicyTypeCache, `{}`, ""),
		policy("tell", v1alpha1.PolicyTypeHeaders, `{"request":{"set":[{"name":"X-Region","valueExpression":"region"}]}}`, ""))
	jobs := revalidationsOf(s.Routes[0])
	if res := n.get("/items/7"); res.Code != http.StatusOK {
		t.Fatalf("answered %d %s", res.Code, res.Body)
	}
	n.stored("/items/7")
	n.ups.take()
	n.staleHit("/items/7", `{"n":1}`)
	jobs.one(t, emit.RevalidationRefreshed)
	if got := n.one().header.Get("X-Region"); got != home {
		t.Errorf("the refresh says the Region %q, want %q", got, home)
	}
}

// TestRegionOfAMessage checks that the Region of the Node is there for a request that
// becomes a message, in each of its expressions, and for a message that becomes a request.
func TestRegionOfAMessage(t *testing.T) {
	n, b := newPublishing(t, nil, inHome)
	n.apply(nil, edge(""), brokerUpstream("kafka",
		"    topicExpression: '\"orders.\" + region'\n    key: region\n    messageId: '\"id-\" + region'\n    headers: {region: region}\n", ""), brokerRoute(""))
	if res := n.ask("/orders/7", `{}`); res.Code != http.StatusAccepted {
		t.Fatalf("answered %d %s, want 202", res.Code, res.Body)
	}
	if got, want := messageText(t, b), "orders.eu-west-1 eu-west-1 {} id-eu-west-1 region:eu-west-1 traceparent:"+firstTrace; got != want {
		t.Errorf("the broker got\n\t%s\nwant\n\t%s", got, want)
	}

	in, _ := newIngress(t, nil, func(sent) reply { return reply{status: http.StatusNoContent} }, inHome)
	in.apply(nil, ingressEdge("", kafkaSource), webWith(attached("tell")),
		resource("Route", "here", "  match: {topic: orders.created, when: 'region == \"eu-west-1\"'}\n  upstreams: [{name: web}]\n  eventSources: ["+kafkaSource+"]\n"),
		policy("tell", v1alpha1.PolicyTypeHeaders, `{"request":{"set":[{"name":"X-Region","valueExpression":"region"}]}}`, ""))
	if got, want := in.arrives(kafkaMessage("1")), (ingress.Ending{Status: http.StatusNoContent, Reached: true}); got != want {
		t.Fatalf("Run() = %+v, want %+v", got, want)
	}
	if got := in.one().header.Get("X-Region"); got != home {
		t.Errorf("the Upstream of a message gets the Region %q, want %q", got, home)
	}
}

// tenantOfOneRegion returns the Consumer and the Policy with which the document keeps a tenant
// in its Region, the digest of the Consumer's key replaced by that of key.
func tenantOfOneRegion(t *testing.T, key string) string {
	t.Helper()
	b, err := os.ReadFile(filepath.Join("..", "..", "..", "docs", "architecture", "08-security-and-identity.md"))
	if err != nil {
		t.Fatal(err)
	}
	_, section, _ := strings.Cut(string(b), "\n### A tenant of one Region\n")
	_, section, _ = strings.Cut(section, "```yaml\n")
	docs, _, ok := strings.Cut(section, "```\n")
	digest := regexp.MustCompile(`sha256:[0-9a-f]{64}`)
	if !ok || len(digest.FindAllString(docs, -1)) != 1 {
		t.Fatal("the document shows no Consumer with one key of a tenant of one Region")
	}
	return digest.ReplaceAllString(docs, "sha256:"+digestOf(key))
}

// TestTenantOfOneRegion serves the example of docs/architecture/08-security-and-identity.md
// "A tenant of one Region": a Node of another Region refuses the tenant, and so does one without
// a Region. A Consumer without the label is admitted everywhere, and a request without a Consumer
// nowhere.
func TestTenantOfOneRegion(t *testing.T) {
	const tenantKey, otherKey = "rk-tenant-of-one-region", "rk-tenant-of-every-region"
	example := tenantOfOneRegion(t, tenantKey)
	for _, tt := range []struct {
		region                string
		tenant, other, nobody string
	}{
		{"eu-west-1", "", "", "RZ-AUTH-015"},
		{"us-east-1", "RZ-AUTH-010", "", "RZ-AUTH-015"},
		{"", "RZ-AUTH-010", "", "RZ-AUTH-015"},
	} {
		n := newServed(t, nil, func(sent) reply { return jsonReply(`{}`) }, func(o *kitOptions) { o.region = tt.region })
		n.apply(nil, edge(""), itemsRoute("items", "", toUpstream("web")+attached("keys", "authz-home-region")), itemsRoute("open", "    headers:\n      - {name: x-open, exact: \"1\"}\n", toUpstream("web")+attached("authz-home-region")),
			plainUpstream("web", ""), policy("keys", v1alpha1.PolicyTypeAuthAPIKey, "{}", ""),
			resource("Consumer", "other", "  credentials:\n    apiKeys: [{name: one, hash: \"sha256:"+digestOf(otherKey)+"\"}]\n"), example)
		for _, c := range []struct{ who, field, value, code string }{
			{"the tenant", "X-Api-Key", tenantKey, tt.tenant}, {"another Consumer", "X-Api-Key", otherKey, tt.other}, {"nobody", "X-Open", "1", tt.nobody},
		} {
			res := n.do(n.request(http.MethodGet, "/items/7", "", c.field, c.value))
			if c.code == "" {
				if res.Code != http.StatusOK {
					t.Errorf("a Node in %q answers %s %d %s, want 200", tt.region, c.who, res.Code, res.Body)
				}
				n.one()
				continue
			}
			wantProblem(t, res, http.StatusForbidden, c.code)
			if got := n.ups.take(); len(got) != 0 {
				t.Errorf("a Node in %q refuses %s and sends %d requests", tt.region, c.who, len(got))
			}
		}
	}
}
