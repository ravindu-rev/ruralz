// Copyright 2027 Revington
// SPDX-License-Identifier: Apache-2.0

package compile

import (
	"crypto/tls"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/ravindu-rev/ruralz/internal/gateway/snapshot"
	"github.com/ravindu-rev/ruralz/internal/phase"
	"github.com/ravindu-rev/ruralz/internal/testkit/pki"
	"github.com/ravindu-rev/ruralz/pkg/config/v1alpha1"
)

// deviceHarness returns a harness for a build that serves listeners for devices, with the
// secrets that certificateLines and mtlsConfig name.
func deviceHarness(t *testing.T) *harness {
	t.Helper()
	ca, err := pki.NewCA(pki.CAOptions{NotBefore: t0.Add(-time.Hour), NotAfter: t0.Add(time.Hour)})
	if err != nil {
		t.Fatal(err)
	}
	h := newHarnessOf(t, previewToolchain)
	for _, n := range []string{"A", "B"} {
		h.env.set("RURALZ_SECRET_"+n+"_CRT", string(ca.CertPEM))
		h.env.set("RURALZ_SECRET_"+n+"_KEY", string(ca.KeyPEM))
	}
	h.env.set("RURALZ_SECRET_DEVICE_CA", string(ca.CertPEM))
	return h
}

// mtlsConfig is the config of an auth.mtls Policy, and keyConfig one of an auth.api-key Policy.
const (
	mtlsConfig = `{"caCertificate":{"secretRef":{"provider":"env","name":"RURALZ_SECRET_DEVICE_CA"}}}`
	keyConfig  = `{}`
)

// certificateLines returns an entry of tls.certificates named name with the secrets of n.
func certificateLines(name, n string) string {
	return "          - name: " + name + "\n            certificate: {secretRef: {provider: env, name: RURALZ_SECRET_" + n + "_CRT}}\n" +
		"            privateKey: {secretRef: {provider: env, name: RURALZ_SECRET_" + n + "_KEY}}\n"
}

// deviceListener returns the lines of the listener name on port, whose devices policy signs
// in, with further lines of it and of its mqtt block.
func deviceListener(name, protocol, port, policy, extra, mqtt string) string {
	return "    - name: " + name + "\n      protocol: " + protocol + "\n      port: " + port + "\n" + extra + "      mqtt:\n        authentication: " + policy + "\n" + mqtt
}

// tlsLines is the tls block of a listener with one certificate.
func tlsLines() string { return "      tls:\n        certificates:\n" + certificateLines("a", "A") }

// listenerOf returns the listener name of s.
func listenerOf(t *testing.T, s *snapshot.Snapshot, name string) *snapshot.Listener {
	t.Helper()
	i := slices.IndexFunc(s.Listeners, func(l *snapshot.Listener) bool { return l.Name == name })
	if i < 0 {
		t.Fatalf("no listener %q", name)
	}
	return s.Listeners[i]
}

// TestDeviceListeners covers what the snapshot says of a listener for devices: the limits of its
// mqtt block, by default 10,000 connections, a keep-alive of 30 minutes and 16 messages at once;
// its sign-in, a chain of the one Policy that mqtt.authentication names, which runs in
// onRequestHeaders and is counted as an authentication Policy, with that Policy's metric handles,
// and its Filter as the one that judges open connections; and the tls of an mqtts listener, that of
// an https one, which asks for the certificate of a device where auth.mtls signs it in. The metric
// label sets know which listeners devices connect to.
func TestDeviceListeners(t *testing.T) {
	h := deviceHarness(t)
	s := h.mustCompile(h.validate(
		gateway(
			deviceListener("devices", "mqtt", "1883", "keys", "      proxyProtocol: true\n", "")+
				deviceListener("secure", "mqtts", "8883", "certificates", "      tls:\n        minVersion: \"1.2\"\n        certificates:\n"+certificateLines("b", "B")+certificateLines("a", "A"),
					"        maxConnections: 7\n        maxKeepAlive: 90s\n        receiveMaximum: 3\n")+
				deviceListener("sealed", "mqtts", "8884", "keys", tlsLines(), ""),
		),
		upstreamDoc("up", "127.0.0.1:9000", ""), routeDoc("r", "/", "up", "  listeners: [http]\n"),
		policyDoc("keys", "auth.api-key", keyConfig, "  when: source.ip != \"\"\n"),
		policyDoc("certificates", "auth.mtls", mtlsConfig, ""),
	), nil).Snapshot

	for _, tt := range []struct {
		name, policy   string
		connections    int
		keepAlive      time.Duration
		receive        int
		when           bool
		tls            uint16
		certificates   []string
		askCertificate bool
	}{
		{"devices", "keys", 10_000, 30 * time.Minute, 16, true, 0, nil, false},
		{"secure", "certificates", 7, 90 * time.Second, 3, false, tls.VersionTLS12, []string{"a", "b"}, true},
		{"sealed", "keys", 10_000, 30 * time.Minute, 16, true, tls.VersionTLS13, []string{"a"}, false},
	} {
		l := listenerOf(t, s, tt.name)
		m := l.MQTT
		if m == nil {
			t.Errorf("%s: no MQTT", tt.name)
			continue
		}
		if m.MaxConnections != tt.connections || m.MaxKeepAlive != tt.keepAlive || m.ReceiveMaximum != tt.receive {
			t.Errorf("%s: %d connections, keep-alive %s, %d at once; want %d, %s, %d", tt.name, m.MaxConnections, m.MaxKeepAlive, m.ReceiveMaximum, tt.connections, tt.keepAlive, tt.receive)
		}
		c := m.SignIn
		if len(c.Policies) != 1 || c.AuthPolicies != 1 || len(c.Legs) != 0 || len(c.Client[phase.OnRequestHeaders]) != 1 || c.Client[phase.OnRequestHeaders][0] != c.Policies[0] {
			t.Fatalf("%s: sign-in chain %+v, want the one Policy in onRequestHeaders", tt.name, c)
		}
		for ph := range phase.Count {
			if ph != phase.OnRequestHeaders && len(c.Client[ph]) != 0 {
				t.Errorf("%s: %v holds %d Policies", tt.name, ph, len(c.Client[ph]))
			}
		}
		p := c.Policies[0]
		if p.Name != tt.policy || p.Scope != phase.ScopeGateway || p.Class != phase.ClassAuth || p.FailureMode != v1alpha1.FailureModeClosed || p.FirstPhase != phase.OnRequestHeaders ||
			p.Phases != phase.Of(phase.OnRequestHeaders) || p.Metrics == nil || p.Metrics != s.Metrics.Policy(tt.policy) || (p.When != nil) != tt.when {
			t.Errorf("%s: sign-in Policy %+v", tt.name, *p)
		}
		if m.Keeper == nil || any(m.Keeper) != any(p.Filter) {
			t.Errorf("%s: %v judges open connections, want the Filter of the sign-in", tt.name, m.Keeper)
		}
		if (l.TLS != nil) != (tt.tls != 0) {
			t.Fatalf("%s: TLS %+v", tt.name, l.TLS)
		}
		if l.TLS == nil {
			continue
		}
		var certs []string
		for _, c := range l.TLS.Certificates {
			certs = append(certs, c.Name)
		}
		if l.TLS.MinVersion != tt.tls || !slices.Equal(certs, tt.certificates) || l.TLS.RequestClientCert != tt.askCertificate {
			t.Errorf("%s: TLS %+v, want version %x, certificates %v, a client certificate asked for: %v", tt.name, *l.TLS, tt.tls, tt.certificates, tt.askCertificate)
		}
	}
	if l := listenerOf(t, s, "http"); l.MQTT != nil || l.TLS != nil {
		t.Errorf("the http listener: %+v", *l)
	}
	if l := listenerOf(t, s, "devices"); !l.ProxyProtocol || l.Port != 1883 || l.Protocol != v1alpha1.ListenerProtocolMQTT {
		t.Errorf("devices: %+v", *l)
	}

	shape := h.meter.lastShape(t)
	if want := []string{"devices", "http", "sealed", "secure"}; !slices.Equal(shape.Listeners, want) {
		t.Errorf("listeners of the label sets = %v, want %v", shape.Listeners, want)
	}
	if want := []string{"devices", "sealed", "secure"}; !slices.Equal(shape.DeviceListeners, want) {
		t.Errorf("listeners of devices of the label sets = %v, want %v", shape.DeviceListeners, want)
	}
	var policies []string
	for _, p := range shape.Policies {
		policies = append(policies, p.Name)
	}
	if want := []string{"certificates", "keys"}; !slices.Equal(policies, want) {
		t.Errorf("Policies of the label sets = %v, want %v", policies, want)
	}
}

// TestSignInFilter covers which Filter signs devices in: one for all the listeners that name the
// Policy and for the Gateway's spec.policies, where it is attached too, and another one than that of a
// Route, whose scope is another. Its environment is that of a Policy of the Gateway.
func TestSignInFilter(t *testing.T) {
	two := deviceListener("devices", "mqtt", "1883", "keys", "", "") + deviceListener("more", "mqtt", "1884", "keys", "", "")
	for _, tt := range []struct {
		name, gateway, route string
		scopes               []phase.Scope
	}{
		{"only listeners name it", two, "", []phase.Scope{phase.ScopeGateway}},
		{"the Gateway attaches it too", two + attach("keys"), "", []phase.Scope{phase.ScopeGateway}},
		{"a Route attaches it too", two, attach("keys"), []phase.Scope{phase.ScopeGateway, phase.ScopeRoute}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			h := deviceHarness(t)
			s := h.mustCompile(h.validate(
				gateway(tt.gateway), upstreamDoc("up", "127.0.0.1:9000", ""), routeDoc("r", "/", "up", "  listeners: [http]\n"+tt.route),
				policyDoc("keys", "auth.api-key", keyConfig, ""),
			), nil).Snapshot
			var scopes []phase.Scope
			for _, e := range h.buildsOf("keys") {
				scopes = append(scopes, e.Scope)
				if e.Phases != phase.Of(phase.OnRequestHeaders) {
					t.Errorf("built for %v", e.Phases)
				}
			}
			if !slices.Equal(scopes, tt.scopes) {
				t.Errorf("Filters built for %v, want %v", scopes, tt.scopes)
			}
			signIn := listenerOf(t, s, "devices").MQTT.SignIn.Policies[0].Filter
			if other := listenerOf(t, s, "more").MQTT.SignIn.Policies[0].Filter; other != signIn {
				t.Error("each listener has a Filter of its own")
			}
			for _, p := range s.Routes[0].Chain.Policies {
				if same := p.Filter == signIn; same != (p.Scope == phase.ScopeGateway) {
					t.Errorf("the Filter of scope %v is that of the sign-in: %v", p.Scope, same)
				}
			}
		})
	}
}

// TestSignInCarriesOver covers the Filter of a sign-in over a Hot Reload, as TestCarryOver does for a
// Route's: the next one is built with the one before it while the Policy's config is the same, which a
// Factory may return again and a discarded compile leaves open, and without it where the config is another.
func TestSignInCarriesOver(t *testing.T) {
	h := deviceHarness(t)
	h.behave(v1alpha1.PolicyTypeAuthAPIKey, "keys", behavior{reuse: true})
	docs := func(config string) []string {
		return []string{
			gateway(deviceListener("devices", "mqtt", "1883", "keys", "", "")),
			upstreamDoc("up", "127.0.0.1:9000", ""), routeDoc("r", "/", "up", "  listeners: [http]\n"),
			policyDoc("keys", "auth.api-key", config, ""),
		}
	}
	prev := h.mustCompile(h.validate(docs(keyConfig)...), nil)
	signIn := listenerOf(t, prev.Snapshot, "devices").MQTT.SignIn.Policies[0].Filter

	same := h.mustCompile(h.validate(docs(keyConfig)...), prev.Snapshot)
	envs := h.buildsOf("keys")
	if got := envs[len(envs)-1].Previous; got != signIn {
		t.Errorf("Previous = %v, want the Filter of the snapshot before %v", got, signIn)
	}
	if got := listenerOf(t, same.Snapshot, "devices").MQTT.Keeper; any(got) != any(signIn) {
		t.Errorf("the carried Filter does not judge the open connections: %v", got)
	}
	same.Discard()
	if n := fakeOf(signIn).closes.Load(); n != 0 {
		t.Errorf("a discarded compile closed the Filter of the active snapshot %d times", n)
	}

	h.mustCompile(h.validate(docs(`{"header":"x-device-key"}`)...), prev.Snapshot)
	envs = h.buildsOf("keys")
	if got := envs[len(envs)-1].Previous; got != nil {
		t.Errorf("Previous of another config = %v, want none", got)
	}
}

// TestListenerDigest covers by what an open connection tells that its sign-in no longer stands: the Digest
// of its listener is another one where the port, the protocol, proxyProtocol, anything of tls, the name in
// mqtt.authentication or anything in the spec of that Policy is, and the same one where a limit of the mqtt
// block is, another listener, a Route, a label of the Policy or the order that somebody wrote a list in, and
// where a default is spelled out.
func TestListenerDigest(t *testing.T) {
	h := deviceHarness(t)
	const jwt = `{"issuers":[{"issuer":"https://id.example.com","jwksUrl":"https://id.example.com/jwks","audiences":["devices"]}]}`
	type bundle struct {
		gateway string
		docs    []string
	}
	of := func(b bundle) snapshot.Digest {
		t.Helper()
		docs := append([]string{gateway(b.gateway), upstreamDoc("up", "127.0.0.1:9000", ""), routeDoc("r", "/", "up", "  listeners: [http]\n")}, b.docs...)
		return listenerOf(t, h.mustCompile(h.validate(docs...), nil).Snapshot, "devices").MQTT.Digest
	}
	keys := policyDoc("keys", "auth.api-key", keyConfig, "")
	plain := bundle{deviceListener("devices", "mqtt", "1883", "keys", "", ""), []string{keys}}
	sealed := func(tls string) bundle {
		return bundle{deviceListener("devices", "mqtts", "1883", "keys", "      tls:\n"+tls, ""), []string{keys}}
	}
	both := "        certificates:\n" + certificateLines("a", "A") + certificateLines("b", "B")
	jwtKeys := bundle{plain.gateway, []string{policyDoc("keys", "auth.jwt", jwt, "")}}
	for _, tt := range []struct {
		name    string
		from    bundle
		to      bundle
		another bool
	}{
		{"port", plain, bundle{deviceListener("devices", "mqtt", "1884", "keys", "", ""), []string{keys}}, true},
		{"protocol", plain, sealed(both), true},
		{"proxyProtocol", plain, bundle{deviceListener("devices", "mqtt", "1883", "keys", "      proxyProtocol: true\n", ""), []string{keys}}, true},
		{"tls.minVersion", sealed(both), sealed("        minVersion: \"1.2\"\n" + both), true},
		{"a certificate more", sealed("        certificates:\n" + certificateLines("a", "A")), sealed(both), true},
		{"another certificate under the name", sealed("        certificates:\n" + certificateLines("a", "A")), sealed("        certificates:\n" + certificateLines("a", "B")), true},
		{"another Policy of the same content", plain, bundle{deviceListener("devices", "mqtt", "1883", "other", "", ""), []string{policyDoc("other", "auth.api-key", keyConfig, "")}}, true},
		{"the type of the Policy", plain, jwtKeys, true},
		{"the config of the Policy", plain, bundle{plain.gateway, []string{policyDoc("keys", "auth.api-key", `{"header":"x-device-key"}`, "")}}, true},
		{"the audiences of the Policy", jwtKeys, bundle{plain.gateway, []string{policyDoc("keys", "auth.jwt", strings.Replace(jwt, `["devices"]`, `["machines"]`, 1), "")}}, true},
		{"the condition of the Policy", plain, bundle{plain.gateway, []string{policyDoc("keys", "auth.api-key", keyConfig, "  when: source.ip != \"\"\n")}}, true},

		{"nothing", plain, plain, false},
		{"the order of the certificates", sealed(both), sealed("        certificates:\n" + certificateLines("b", "B") + certificateLines("a", "A")), false},
		{"the limits", plain, bundle{deviceListener("devices", "mqtt", "1883", "keys", "", "        maxConnections: 5\n        maxKeepAlive: 1m\n        receiveMaximum: 1\n"), []string{keys}}, false},
		{"defaults that are spelled out", plain, bundle{deviceListener("devices", "mqtt", "1883", "keys", "      proxyProtocol: false\n", ""), []string{policyDoc("keys", "auth.api-key", `{"header":"x-api-key"}`, "  failureMode: closed\n")}}, false},
		{"another listener", plain, bundle{plain.gateway + deviceListener("more", "mqtt", "1999", "keys", "", ""), []string{keys}}, false},
		{"a Route and another Policy", plain, bundle{plain.gateway, []string{keys, routeDoc("s", "/s", "up", "  listeners: [http]\n"+attach("other")), policyDoc("other", "auth.api-key", keyConfig, "")}}, false},
		{"a label of the Policy", plain, bundle{plain.gateway, []string{strings.Replace(keys, "  name: keys\n", "  name: keys\n  labels:\n    team: iot\n", 1)}}, false},
	} {
		if from, to := of(tt.from), of(tt.to); (from != to) != tt.another {
			t.Errorf("%s: another Digest = %v, want %v", tt.name, from != to, tt.another)
		}
	}
}

// TestConsumerDigests covers by what an open connection tells that its Consumer is another one: the Digest
// of a Consumer is where its labels are, its tier, its quotas or any other field of its spec, and it is the same
// one where its credentials are, which the Policy judges by themselves, and another Consumer. A Revision
// without a listener for devices has none.
func TestConsumerDigests(t *testing.T) {
	h := deviceHarness(t)
	key := func(name, digit string) string {
		return "      - name: " + name + "\n        hash: \"sha256:" + strings.Repeat(digit, 64) + "\"\n"
	}
	consumer := func(name, labels, spec string) string {
		d := doc("Consumer", name, spec)
		if labels != "" {
			d = strings.Replace(d, "  name: "+name+"\n", "  name: "+name+"\n  labels: "+labels+"\n", 1)
		}
		return d
	}
	credentials := "  credentials:\n    apiKeys:\n" + key("k1", "a")
	of := func(listener string, docs ...string) map[string]snapshot.Digest {
		t.Helper()
		docs = append([]string{
			gateway(listener), upstreamDoc("up", "127.0.0.1:9000", ""), routeDoc("r", "/", "up", "  listeners: [http]\n"+attach("keys")),
			policyDoc("keys", "auth.api-key", keyConfig, ""),
		}, docs...)
		return h.mustCompile(h.validate(docs...), nil).Snapshot.ConsumerDigests
	}
	devices := deviceListener("devices", "mqtt", "1883", "keys", "", "")
	base := of(devices, consumer("press-4", "{site: north}", credentials+"  tier: basic\n"), consumer("press-5", "", credentials))
	if len(base) != 2 || base["press-4"] == base["press-5"] {
		t.Fatalf("Digests = %v, want one for each of two Consumers", base)
	}
	for _, tt := range []struct {
		name    string
		doc     string
		another bool
	}{
		{"a label", consumer("press-4", "{site: south}", credentials+"  tier: basic\n"), true},
		{"no label", consumer("press-4", "", credentials+"  tier: basic\n"), true},
		{"the tier", consumer("press-4", "{site: north}", credentials+"  tier: gold\n"), true},
		{"a quota", consumer("press-4", "{site: north}", credentials+"  tier: basic\n  quotas:\n    - name: daily\n      unit: requests\n      limit: 1000\n      window: 24h\n"), true},
		{"a key more", consumer("press-4", "{site: north}", credentials+key("k2", "b")+"  tier: basic\n"), false},
		{"another key", consumer("press-4", "{site: north}", "  credentials:\n    apiKeys:\n"+key("k1", "c")+"  tier: basic\n"), false},
	} {
		got := of(devices, tt.doc, consumer("press-5", "", "  credentials:\n    apiKeys:\n"+key("k1", "d")))
		if (got["press-4"] != base["press-4"]) != tt.another {
			t.Errorf("%s: another Digest = %v, want %v", tt.name, got["press-4"] != base["press-4"], tt.another)
		}
		if got["press-5"] != base["press-5"] {
			t.Errorf("%s of another Consumer changed the Digest of press-5", tt.name)
		}
	}
	if got := of("", consumer("press-4", "", credentials)); got != nil {
		t.Errorf("without a listener for devices: %v, want no Digests", got)
	}
}

// TestSignInNeedsAKeeper covers a Filter that cannot judge the sign-in of an open connection: no device
// could be signed in with it safely, so the compile fails as a fault of the release.
func TestSignInNeedsAKeeper(t *testing.T) {
	h := deviceHarness(t)
	h.behave(v1alpha1.PolicyTypeAuthAPIKey, "keys", behavior{plain: true})
	c, ds, err := h.compile(h.validate(
		gateway(deviceListener("devices", "mqtt", "1883", "keys", "", "")), upstreamDoc("up", "127.0.0.1:9000", ""),
		routeDoc("r", "/", "up", "  listeners: [http]\n"), policyDoc("keys", "auth.api-key", keyConfig, ""),
	), nil)
	if c != nil || len(ds) != 0 || err == nil || !strings.Contains(err.Error(), `the auth.api-key Policy "keys" cannot judge an open connection`) {
		t.Errorf("Compile = %v, %s, %v; want the fault", c, text(ds), err)
	}
}
