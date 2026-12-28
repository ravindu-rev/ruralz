// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package grpc_test

import (
	"cmp"
	"crypto/pbkdf2"
	"crypto/sha256"
	"crypto/tls"
	"encoding/base64"
	"encoding/json"
	"io"
	"net/http"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"google.golang.org/protobuf/encoding/protowire"

	"github.com/ravindu-rev/ruralz/internal/config/registry"
	"github.com/ravindu-rev/ruralz/internal/errcode"
	"github.com/ravindu-rev/ruralz/internal/filter/authz/geoip/geoiptest"
	"github.com/ravindu-rev/ruralz/internal/gateway/setting"
	"github.com/ravindu-rev/ruralz/internal/milestone"
	"github.com/ravindu-rev/ruralz/internal/testkit/mockgrpc"
	"github.com/ravindu-rev/ruralz/internal/testkit/mockidp"
	"github.com/ravindu-rev/ruralz/internal/testkit/pki"
	"github.com/ravindu-rev/ruralz/pkg/config/v1alpha1"
)

// ask is a request of a client that sends an item, whose name is pen for "", and the
// code that it ends with, "" for one that passes.
type ask struct {
	name   string
	fields http.Header
	// over returns the wire of the client; nil is HTTP/2 in cleartext.
	over func(n *node) wire
	code string
}

// told is what a client learns of its ask: the name of the item that it gets, or the
// code of the refusal.
type told struct {
	name, code string
	header     http.Header
}

// way is a direction in which a Route transcodes.
type way struct {
	name string
	// bundle starts a server that gives back the item that it gets, and notes its name
	// and the fields with it. It returns the bundle of a Route to the server with more
	// fields of the Route and of the Upstream.
	bundle func(t *testing.T, got *notes, route, upstream string) bundle
	// ask sends the item of a to a method that takes one whole.
	ask func(t *testing.T, w wire, a ask) told
}

// ways returns both directions.
func ways() []way {
	return []way{
		{"a request that becomes a call", func(t *testing.T, got *notes, route, upstream string) bundle {
			s := serve(t, mockgrpc.Unary(func(c *mockgrpc.Call, m []byte) ([]byte, error) {
				got.section(nameOf(string(m)), c.Metadata)
				return m, nil
			}))
			b := rest(t, route, s.Addr())
			b.docs[0] = upstreamDoc("shop", described(b.files[shopFile])+upstream, s.Addr())
			return b
		}, func(t *testing.T, w wire, a ask) told {
			h := http.Header{"Content-Type": {mediaJSON}}
			add(h, a.fields)
			r := w.send(t, http.MethodPost, "/v1/items", strings.NewReader(`{"name":"`+a.name+`"}`), h)
			if r.status == http.StatusOK {
				return told{name: named(t, []byte(r.body)), header: r.header}
			}
			code := r.problem(t).Code
			if r.status != errcode.Status(code) {
				t.Errorf("a refusal with %s has the status %d", code, r.status)
			}
			return told{code: code, header: r.header}
		}},
		{"a call that becomes a request", func(t *testing.T, got *notes, route, upstream string) bundle {
			addr := api(t, func(w http.ResponseWriter, r *http.Request) {
				b, err := io.ReadAll(r.Body)
				if err != nil {
					t.Errorf("the body of the request breaks off: %v", err)
				}
				got.section(named(t, b), r.Header)
				answers(http.StatusOK, http.Header{"Content-Type": {mediaJSON}}, string(b))(w, r)
			})
			b := calls(t, route, addr)
			b.docs[0] = apiDoc("api", described(b.files[shopFile])+upstream, addr)
			return b
		}, func(t *testing.T, w wire, a ask) told {
			r := w.client(connectRPC).call(within(t), storeAdd, unaryKind, a.fields, item(a.name, 0))
			if r.err == nil {
				return told{name: nameOf(r.msgs[0]), header: r.header}
			}
			code, _, _ := strings.Cut(r.message, ":")
			return told{code: code, header: r.trailer}
		}},
	}
}

// nameOf returns the name of the item msg.
func nameOf(msg string) string {
	_, _, n := protowire.ConsumeTag([]byte(msg))
	name, _ := protowire.ConsumeString([]byte(msg)[max(n, 0):])
	return name
}

// named returns the name of the item in the JSON text.
func named(tb testing.TB, text []byte) string {
	tb.Helper()
	var of struct {
		Name string `json:"name"`
	}
	if err := json.Unmarshal(text, &of); err != nil {
		tb.Errorf("%q is no item: %v", text, err)
	}
	return of.Name
}

// section notes the name of an item and the fields that came with it.
func (n *notes) section(name string, fields map[string][]string) {
	of := []string{name}
	for field, values := range fields {
		for _, v := range values {
			of = append(of, http.CanonicalHeaderKey(field)+": "+v)
		}
	}
	n.add(of...)
}

// begins reports whether a line of lines begins with text.
func begins(lines []string, text string) bool {
	return slices.ContainsFunc(lines, func(line string) bool { return strings.HasPrefix(line, text) })
}

// Names of variables that hold a secret of one case.
const (
	envClientCA = "RURALZ_SECRET_CLIENT_CA"
	envJWTKey   = "RURALZ_SECRET_JWT_KEY"
)

// fromEnv returns the reference to the secret in the variable name.
func fromEnv(name string) string { return "{secretRef: {provider: env, name: " + name + "}}" }

// The address of the identity provider in the config of a Policy, and a token of it in
// the fields of a client.
const (
	theIDP   = "<idp>"
	theToken = "<token>"
)

// typeCase is a Policy of one type on a Route that transcodes.
type typeCase struct {
	name string
	typ  v1alpha1.PolicyType
	// config is that of the Policy, and upstream tells that the Upstream attaches it,
	// and not the Route.
	config   string
	upstream bool
	// ahead are Policies that the Route attaches before it, and docs more resources.
	ahead []string
	docs  []string
	// asks are what clients ask for, one after the other.
	asks []ask
	// server is the item that the server gets for one that passes, and client what that
	// of the client begins with; "" is the item that was sent.
	server, client string
	// sent are fields that the server gets, kept those that it does not get, and got
	// fields of the answer, each by what its line begins with.
	sent, kept, got []string
}

// typeCases returns the cases of TestPolicyTypes. acme is a Consumer with the
// credentials key and basic and one request a day, leaf the certificate of a client, and
// exp a time of the next day.
func typeCases(acme, key, basic string, leaf *pki.Leaf, exp time.Time) []typeCase {
	byKey := http.Header{"X-Api-Key": {key}}
	cases := []typeCase{
		{
			typ: v1alpha1.PolicyTypeAuthAPIKey, config: "{header: x-api-key}", docs: []string{acme},
			asks: []ask{{code: "RZ-AUTH-001"}, {fields: byKey}}, kept: []string{"X-Api-Key"},
		},
		{
			typ: v1alpha1.PolicyTypeAuthBasic, config: "{}", docs: []string{acme},
			asks: []ask{{code: "RZ-AUTH-001"}, {fields: http.Header{"Authorization": {basic}}}}, kept: []string{"Authorization"},
		},
		{
			typ: v1alpha1.PolicyTypeAuthJWT, config: `{issuers: [{issuer: "` + theIDP + `", jwksUrl: "` + theIDP + mockidp.JWKSPath + `", audiences: [shop]}]}`,
			asks: []ask{{code: "RZ-AUTH-001"}, {fields: http.Header{"Authorization": {"Bearer " + theToken}}}}, sent: []string{"Authorization: Bearer "},
		},
		{
			typ: v1alpha1.PolicyTypeAuthMTLS, config: "{caCertificate: " + fromEnv(envClientCA) + "}",
			asks: []ask{{over: func(n *node) wire { return n.secure(2) }, code: "RZ-AUTH-001"}, {over: func(n *node) wire { return n.showing(leaf) }}},
		},
		{
			typ: v1alpha1.PolicyTypeAuthJWTSign, asks: []ask{{}}, client: "eyJ",
			config: `{claims: '{"sub": response.body.name, "exp": ` + strconv.FormatInt(exp.Unix(), 10) + `}', target: name, algorithm: ES256, signingKey: ` + fromEnv(envJWTKey) + `}`,
		},
		{typ: v1alpha1.PolicyTypeAuthzCEL, config: `{rule: 'request.body.name == "pen"'}`, asks: []ask{{name: "ink", code: "RZ-AUTH-010"}, {}}},
		{
			typ: v1alpha1.PolicyTypeAuthzOPA, config: `{query: data.shop.allow, module: "package shop\nallow if input.request.body.name == \"pen\""}`,
			asks: []ask{{name: "ink", code: "RZ-AUTH-011"}, {}},
		},
		{
			typ: v1alpha1.PolicyTypeAuthzCedar, config: `{policies: 'permit(principal, action, resource) when { context.request.body.name == "pen" };'}`,
			asks: []ask{{name: "ink", code: "RZ-AUTH-012"}, {}},
		},
		{name: "allow", typ: v1alpha1.PolicyTypeAuthzIP, config: `{allow: ["127.0.0.0/8"]}`, asks: []ask{{}}},
		{name: "deny", typ: v1alpha1.PolicyTypeAuthzIP, config: `{deny: ["127.0.0.0/8"]}`, asks: []ask{{code: "RZ-AUTH-013"}}},
		{name: "allow", typ: v1alpha1.PolicyTypeAuthzGeoIP, config: "{allow: [DE]}", asks: []ask{{}}},
		{name: "deny", typ: v1alpha1.PolicyTypeAuthzGeoIP, config: "{deny: [DE]}", asks: []ask{{code: "RZ-AUTH-014"}}},
		{
			typ: v1alpha1.PolicyTypeRateLimit, config: "{limits: [{requests: 1, window: 1h}]}",
			asks: []ask{{}, {code: "RZ-RL-001"}}, got: []string{"Ratelimit"},
		},
		{
			typ: v1alpha1.PolicyTypeQuota, config: "{consumerQuota: daily}", ahead: []string{"key"},
			docs: []string{acme, policyDoc("key", "auth.api-key", "{header: x-api-key}", "")}, asks: []ask{{fields: byKey}, {fields: byKey, code: "RZ-RL-003"}},
		},
		{
			typ: v1alpha1.PolicyTypeValidationJSONSchema, config: "{schema: {type: object, properties: {name: {const: pen}}}}",
			asks: []ask{{name: "ink", code: "RZ-RT-009"}, {}},
		},
		{
			typ: v1alpha1.PolicyTypeCORS, config: `{allowOrigins: ["https://shop.example"], allowMethods: [POST]}`,
			asks: []ask{{fields: http.Header{"Origin": {"https://shop.example"}}}}, got: []string{"Access-Control-Allow-Origin: https://shop.example"},
		},
		{
			typ: v1alpha1.PolicyTypeAuthUpstreamOAuth2, upstream: true, asks: []ask{{}}, sent: []string{"Authorization: Bearer eyJ"},
			config: `{tokenUrl: "` + theIDP + mockidp.TokenPath + `", clientId: shop, clientSecret: ` + fromEnv(envSigning) + `}`,
		},
		{
			typ: v1alpha1.PolicyTypeAuthUpstreamSigV4, upstream: true, asks: []ask{{}}, sent: []string{"Authorization: AWS4-HMAC-SHA256 "},
			config: "{region: us-east-1, service: lambda, credentials: static, accessKeyId: AKIDEXAMPLE, secretAccessKey: " + fromEnv(envSigning) + "}",
		},
	}
	const ink = `{set: [{target: body, name: name, valueExpression: '"ink"'}]}`
	for _, upstream := range []bool{false, true} {
		cases = append(
			cases,
			typeCase{
				typ: v1alpha1.PolicyTypeHeaders, upstream: upstream, config: "{request: {set: [{name: x-policy, value: a}]}, response: {set: [{name: x-policy, value: b}]}}",
				asks: []ask{{}}, sent: []string{"X-Policy: a"}, got: []string{"X-Policy: b"},
			},
			typeCase{typ: v1alpha1.PolicyTypeTransformRequest, upstream: upstream, config: ink, asks: []ask{{}}, server: "ink", client: "ink"},
			typeCase{typ: v1alpha1.PolicyTypeTransformResponse, upstream: upstream, config: ink, asks: []ask{{}}, client: "ink"},
		)
	}
	return cases
}

// TestPolicyTypes: a Policy of every type that a Route to http or grpc Upstreams may have
// does its work on one that transcodes, in both directions. It reads and changes what
// comes, and refuses what it refuses elsewhere before the server gets anything
// (docs/architecture/07-multi-protocol.md "HTTP/JSON transcoding and reflection" and
// "Reverse transcoding").
func TestPolicyTypes(t *testing.T) {
	const key, password, salt = "the key of acme", "the password of acme", "0123456789abcdef"
	hash, err := pbkdf2.Key(sha256.New, password, []byte(salt), 600_000, sha256.Size)
	if err != nil {
		t.Fatal(err)
	}
	b64 := base64.RawURLEncoding
	acme := doc("Consumer", "acme", "  credentials:\n    apiKeys: [{name: first, hash: \"sha256:"+digest(key)+"\"}]\n"+
		"    basic: [{username: acme, hash: \"pbkdf2-sha256:"+b64.EncodeToString([]byte(salt))+":"+b64.EncodeToString(hash)+"\"}]\n"+
		"  quotas: [{name: daily, unit: requests, limit: 1, window: 24h}]\n")
	basic := "Basic " + base64.StdEncoding.EncodeToString([]byte("acme:"+password))

	// The Node checks the certificates of clients by its own clock.
	day := time.Date(2026, 6, 1, 0, 0, 0, 0, time.UTC)
	ca, err := pki.NewCA(pki.CAOptions{NotBefore: day, NotAfter: day.AddDate(1, 0, 0)})
	if err != nil {
		t.Fatal(err)
	}
	leaf, err := ca.Issue(pki.LeafOptions{CommonName: "acme", Client: true, NotBefore: day, NotAfter: day.AddDate(0, 1, 0)})
	if err != nil {
		t.Fatal(err)
	}
	places := filepath.Join(t.TempDir(), "country.mmdb")
	geoiptest.Write(t, places, geoiptest.New(geoiptest.Options{}).Insert("127.0.0.0/8", geoiptest.Country("DE")))
	env := map[string]string{envClientCA: string(ca.CertPEM), envJWTKey: string(leaf.KeyPEM), setting.EnvGeoIPDatabaseFile: places}

	cases := typeCases(acme, key, basic, leaf, day.AddDate(0, 0, 1))
	for _, typ := range registry.NewFor(milestone.Preview()).Types() {
		switch typ {
		case v1alpha1.PolicyTypeCache, v1alpha1.PolicyTypePlugin:
			// TestCachedRequests and TestReverseCache have the first, and TestTranscodedPhases
			// and TestReversePhases what a Plugin gets in each Phase.
		case v1alpha1.PolicyTypeValidationGraphQL, v1alpha1.PolicyTypeAITokenBudget, v1alpha1.PolicyTypeAISemanticCache, v1alpha1.PolicyTypeAIGuardrail, v1alpha1.PolicyTypeAIMCP:
			// These belong to Routes of other protocols.
		default:
			if !slices.ContainsFunc(cases, func(tc typeCase) bool { return tc.typ == typ }) {
				t.Errorf("no case has a Policy of the type %s", typ)
			}
		}
	}
	for _, w := range ways() {
		for _, tc := range cases {
			name := w.name + "/" + string(tc.typ)
			if tc.upstream {
				name += " of the Upstream"
			}
			if tc.name != "" {
				name += " " + tc.name
			}
			t.Run(name, func(t *testing.T) { w.try(t, tc, env) })
		}
	}
}

// try has a Node serve the case and asks what its clients do.
func (w way) try(t *testing.T, tc typeCase, env map[string]string) {
	t.Helper()
	var got notes
	n := newNode(t, bundle{env: env, docs: []string{apiDoc("none", "", "127.0.0.1:9")}})
	fill := strings.NewReplacer()
	if strings.Contains(tc.config, theIDP) {
		idp := n.identity()
		token, err := idp.Mint(mockidp.ES256, map[string]any{"sub": "acme", "aud": "shop"})
		if err != nil {
			t.Fatal(err)
		}
		fill = strings.NewReplacer(theIDP, idp.Issuer(), theToken, token)
	}
	route, upstream := append(slices.Clone(tc.ahead), "it"), ""
	if tc.upstream {
		route, upstream = tc.ahead, attached("it")
	}
	of := ""
	if len(route) > 0 {
		of = attached(route...)
	}
	n.load(w.bundle(t, &got, of, upstream).with(append(slices.Clone(tc.docs), policyDoc("it", string(tc.typ), fill.Replace(tc.config), ""))...))

	for i, a := range tc.asks {
		over := n.plain(2)
		if a.over != nil {
			over = a.over(n)
		}
		fields := http.Header{}
		for name, values := range a.fields {
			fields.Set(name, fill.Replace(values[0]))
		}
		sent := ask{name: cmp.Or(a.name, "pen"), fields: fields}
		if tc.typ == v1alpha1.PolicyTypeAuthJWT && a.code == "" {
			// The Node gets the keys of the issuer beside the requests.
			n.eventually("the keys of the identity provider", func() bool { return w.ask(t, over, sent).code == "" })
			got.take()
		}
		r := w.ask(t, over, sent)
		at := got.take()
		if r.code != a.code {
			t.Fatalf("ask %d ended with %q, want %q", i, r.code, a.code)
		}
		if a.code != "" {
			if len(at) != 0 {
				t.Errorf("the server got %q of a request that is refused", at)
			}
			continue
		}
		if want := cmp.Or(tc.server, sent.name); len(at) == 0 || at[0] != want {
			t.Fatalf("the server got %q, want the item %s", at, want)
		}
		if want := cmp.Or(tc.client, sent.name); !strings.HasPrefix(r.name, want) {
			t.Errorf("the client got the item %q, want %s", r.name, want)
		}
		var back notes
		back.section("", r.header)
		for _, check := range []struct {
			what  string
			lines []string
			of    []string
			want  bool
		}{{"the server got", at[1:], tc.sent, true}, {"the server got", at[1:], tc.kept, false}, {"the client got", back.take(), tc.got, true}} {
			for _, text := range check.of {
				if begins(check.lines, text) != check.want {
					t.Errorf("%s the fields %q, want one that begins with %q: %t", check.what, check.lines, text, check.want)
				}
			}
		}
	}
}

// identity starts an identity provider that the Node trusts, on its clock.
func (n *node) identity() *mockidp.Server {
	n.t.Helper()
	leaf, err := n.ca.Server("127.0.0.1")
	if err != nil {
		n.t.Fatal(err)
	}
	cfg, err := leaf.ServerTLS(nil)
	if err != nil {
		n.t.Fatal(err)
	}
	s, err := mockidp.Start(n.t.Context(), mockidp.Config{TLS: cfg, Now: n.clk.Now})
	if err != nil {
		n.t.Fatal(err)
	}
	n.t.Cleanup(func() { _ = s.Close() })
	return s
}

// showing returns the wire of a client with the certificate leaf.
func (n *node) showing(leaf *pki.Leaf) wire {
	n.t.Helper()
	cert, err := leaf.TLSCertificate()
	if err != nil {
		n.t.Fatal(err)
	}
	cfg := n.clientTLS()
	cfg.Certificates = []tls.Certificate{cert}
	var p http.Protocols
	p.SetHTTP2(true)
	return n.wire("HTTP/2 over TLS with a certificate", "https://127.0.0.1:"+strconv.Itoa(n.ports[1]), 2,
		&http.Transport{Protocols: &p, TLSClientConfig: cfg, DisableCompression: true})
}
