// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package validate

import (
	"net/url"
	"path"
	"slices"
	"strings"

	"github.com/ravindu-rev/ruralz/internal/ai/provider"
	"github.com/ravindu-rev/ruralz/internal/config/diag"
	"github.com/ravindu-rev/ruralz/internal/config/hub"
	"github.com/ravindu-rev/ruralz/internal/config/schemaidx"
	"github.com/ravindu-rev/ruralz/internal/config/tree"
	"github.com/ravindu-rev/ruralz/internal/egress"
	"github.com/ravindu-rev/ruralz/internal/secret"
	"github.com/ravindu-rev/ruralz/pkg/config/v1alpha1"
)

// destRule says where a secret field's value goes
// (docs/architecture/02-configuration-model.md "Secret-to-destination
// binding").
type destRule uint8

const (
	// destLocal is verification material and keys that never leave the
	// Node.
	destLocal destRule = iota
	// destStateStore is a State Store URL, sent only to the State Store it
	// names.
	destStateStore
	// destTokenURL is an auth.upstream-oauth2 clientSecret or
	// subjectToken, sent only to the origin of its Policy's tokenUrl.
	destTokenURL
	// destUpstream is an auth.upstream-sigv4 sessionToken, sent only to
	// the Upstreams its Policy signs for.
	destUpstream
	// destProvider is an AIProvider credentials.apiKey or
	// credentials.sigv4.sessionToken, sent only to the origin of the
	// provider's base URL.
	destProvider
	// destProviderTokenURL is an AIProvider credentials.oauth2 clientSecret
	// or subjectToken, sent only to the origin of its tokenUrl.
	destProviderTokenURL
	// destBrokers is a password, token or sigv4.sessionToken of
	// messaging.credentials, sent only to the brokers of its Upstream.
	destBrokers
	// destBrokersTokenURL is a messaging.credentials.oauth2 clientSecret or
	// subjectToken, sent only to the origin of its tokenUrl.
	destBrokersTokenURL
)

// secretClass is what one x-ruralz-secret field holds and where it goes.
type secretClass struct {
	kind secret.Kind
	dest destRule
}

// classify returns the class of the secret field whose key is
// "<kind>|<Policy type or empty>|<schema path>", as secretKey builds it.
// Every x-ruralz-secret field of the hub schema has a row;
// TestEverySecretFieldClassified fails when one is added without. An
// auth.jwt-sign signingKey is local, as every signing key is, and opaque
// to the resolver: the Filter parses it as a JWK or a PEM key fitting its
// Policy's algorithm, at Build and on every rotation.
func classify(key string) (secretClass, bool) {
	switch key {
	case "Gateway||spec.listeners[].tls.certificates[].certificate",
		"Gateway||spec.telemetry.otlp.tls.clientCertificate",
		"Gateway||spec.stateStore.tls.clientCertificate",
		"Gateway||spec.stateStore.cache.tls.clientCertificate",
		"Upstream||spec.tls.clientCertificate":
		return secretClass{kind: secret.KindPEMCertificate, dest: destLocal}, true
	case "Gateway||spec.listeners[].tls.certificates[].privateKey",
		"Gateway||spec.telemetry.otlp.tls.clientKey",
		"Gateway||spec.stateStore.tls.clientKey",
		"Gateway||spec.stateStore.cache.tls.clientKey",
		"Upstream||spec.tls.clientKey":
		return secretClass{kind: secret.KindPEMPrivateKey, dest: destLocal}, true
	case "Gateway||spec.telemetry.otlp.tls.caCertificate",
		"Gateway||spec.stateStore.tls.caCertificate",
		"Gateway||spec.stateStore.cache.tls.caCertificate",
		"Upstream||spec.tls.caCertificate",
		"Policy|auth.mtls|spec.config.caCertificate":
		return secretClass{kind: secret.KindPEMCertPool, dest: destLocal}, true
	case "Policy|auth.mtls|spec.config.crl":
		return secretClass{kind: secret.KindPEMCRL, dest: destLocal}, true
	case "Gateway||spec.stateStore.url", "Gateway||spec.stateStore.cache.url":
		return secretClass{kind: secret.KindStateStoreURL, dest: destStateStore}, true
	case "Policy|auth.upstream-oauth2|spec.config.clientSecret",
		"Policy|auth.upstream-oauth2|spec.config.subjectToken":
		return secretClass{kind: secret.KindOpaque, dest: destTokenURL}, true
	case "AIProvider||spec.credentials.oauth2.clientSecret",
		"AIProvider||spec.credentials.oauth2.subjectToken":
		return secretClass{kind: secret.KindOpaque, dest: destProviderTokenURL}, true
	case "Upstream||spec.messaging.credentials.basic.password",
		"Upstream||spec.messaging.credentials.token",
		"Upstream||spec.messaging.credentials.sigv4.sessionToken":
		return secretClass{kind: secret.KindOpaque, dest: destBrokers}, true
	case "Upstream||spec.messaging.credentials.oauth2.clientSecret",
		"Upstream||spec.messaging.credentials.oauth2.subjectToken":
		return secretClass{kind: secret.KindOpaque, dest: destBrokersTokenURL}, true
	case "Policy|auth.jwt-sign|spec.config.signingKey",
		"Policy|auth.upstream-sigv4|spec.config.secretAccessKey",
		"AIProvider||spec.credentials.sigv4.secretAccessKey",
		"Upstream||spec.messaging.credentials.sigv4.secretAccessKey",
		"Upstream||spec.messaging.credentials.nkey",
		"Upstream||spec.messaging.credentials.jwt":
		// A signing key, such as the seed that answers a NATS server's
		// challenge, signs on the Node and never leaves it.
		return secretClass{kind: secret.KindOpaque, dest: destLocal}, true
	case "Policy|auth.upstream-sigv4|spec.config.sessionToken":
		return secretClass{kind: secret.KindOpaque, dest: destUpstream}, true
	case "Policy|auth.upstream-oauth2|spec.config.serviceAccountKey",
		"AIProvider||spec.credentials.oauth2.serviceAccountKey",
		"Upstream||spec.messaging.credentials.oauth2.serviceAccountKey":
		// The key signs jwt-bearer assertions on the Node; the assertion,
		// never the key, goes to the tokenUrl.
		return secretClass{kind: secret.KindServiceAccountKey, dest: destLocal}, true
	case "Consumer||spec.credentials.apiKeys[].secretRef":
		return secretClass{kind: secret.KindAPIKey, dest: destLocal}, true
	case "AIProvider||spec.credentials.apiKey",
		"AIProvider||spec.credentials.sigv4.sessionToken":
		return secretClass{kind: secret.KindOpaque, dest: destProvider}, true
	default:
		return secretClass{kind: secret.KindOpaque, dest: destLocal}, false
	}
}

// secretKey returns the classify key of the field at the instance path p
// of a resource of kind k: list elements become "[]", as in schema paths.
func secretKey(k v1alpha1.Kind, policyType string, p diag.Path) string {
	var b strings.Builder
	b.WriteString(string(k))
	b.WriteByte('|')
	if k == v1alpha1.KindPolicy {
		b.WriteString(policyType)
	}
	b.WriteByte('|')
	for i, e := range p {
		if e.Kind != diag.ElemField {
			b.WriteString("[]")
			continue
		}
		if i > 0 {
			b.WriteByte('.')
		}
		b.WriteString(e.Name)
	}
	return b.String()
}

// secretUse records the secretRef of the x-ruralz-secret field at c: a
// SecretValue holding secretRef, or a SecretRef itself (a Consumer API
// key), with the kind of value it holds and its destination.
func (u *unit) secretUse(c *schemaidx.Cursor, policyType string) {
	node := c.Node
	if node == nil || node.Kind != tree.KindMap {
		return
	}
	refNode := node
	if inner, ok := node.Get("secretRef"); ok && inner != nil && inner.Kind == tree.KindMap {
		refNode = inner
	}
	ref := v1alpha1.SecretRef{
		Provider: v1alpha1.SecretProvider(text(refNode, "provider")),
		Name:     text(refNode, "name"),
		Key:      text(refNode, "key"),
	}
	p := c.Path()
	cls, _ := classify(secretKey(u.r.Kind, policyType, p))
	u.secrets = append(u.secrets, hub.SecretUse{
		Ref: ref, Kind: cls.kind, Resource: *u.r.ResourceID(), Path: p,
		Loc: u.l.position(u.r, refNode.Pos), Destination: u.destination(cls),
	})
}

// text returns the string member name of the map n, or "".
func text(n *tree.Node, name string) string {
	if v, ok := n.Get(name); ok && v != nil && v.Kind == tree.KindString {
		return v.Text
	}
	return ""
}

// destination returns the destination of a secret of class cls in the
// unit's resource: hub.DestinationLocal, hub.DestinationStateStore, the
// Upstreams its Policy signs for, the brokers of its Upstream, or the origin
// ("https://host:port", egress.Origin) of a tokenUrl or of a provider's base
// URL.
func (u *unit) destination(cls secretClass) string {
	switch cls.dest {
	case destStateStore:
		return hub.DestinationStateStore
	case destProvider, destProviderTokenURL:
		p, ok := hub.Object[v1alpha1.AIProvider](u.r)
		switch {
		case !ok || p == nil:
			return ""
		case cls.dest == destProvider:
			return urlOrigin(provider.BaseURL(&p.Spec))
		case p.Spec.Credentials != nil && p.Spec.Credentials.OAuth2 != nil && p.Spec.Credentials.OAuth2.TokenURL != nil:
			return urlOrigin(*p.Spec.Credentials.OAuth2.TokenURL)
		default:
			return ""
		}
	case destBrokers, destBrokersTokenURL:
		p, ok := hub.Object[v1alpha1.Upstream](u.r)
		switch {
		case !ok || p == nil || p.Spec.Messaging == nil || p.Spec.Messaging.Credentials == nil:
			return ""
		case cls.dest == destBrokers:
			return brokers(p.Spec.Endpoints)
		case p.Spec.Messaging.Credentials.OAuth2 != nil && p.Spec.Messaging.Credentials.OAuth2.TokenURL != nil:
			return urlOrigin(*p.Spec.Messaging.Credentials.OAuth2.TokenURL)
		default:
			return ""
		}
	case destTokenURL:
		raw := ""
		if cfg, ok := u.r.Config.(*v1alpha1.AuthUpstreamOAuth2Config); ok && cfg != nil && cfg.TokenURL != nil {
			raw = *cfg.TokenURL
		} else if n := u.f.node(specPath(diag.Field("config"), diag.Field("tokenUrl"))); n != nil {
			raw = n.Text
		}
		return urlOrigin(raw)
	case destUpstream:
		// The Upstreams whose spec.policies attach the Policy, together
		// one destination: the same token anywhere else must name the
		// same set. A Policy no Upstream attaches sends it nowhere.
		ups := u.ix.upstreamsOf[u.r.Name]
		if len(ups) == 0 {
			return hub.DestinationLocal
		}
		return hub.DestinationUpstreamPrefix + strings.Join(ups, ",")
	default:
		return hub.DestinationLocal
	}
}

// brokers returns the destination of what is sent to the brokers at endpoints:
// their addresses, in whichever order the Upstream has them.
func brokers(endpoints []v1alpha1.Endpoint) string {
	at := make([]string, len(endpoints))
	for i := range endpoints {
		at[i] = strings.ToLower(endpoints[i].Address)
	}
	slices.Sort(at)
	return hub.DestinationBrokersPrefix + strings.Join(slices.Compact(at), ",")
}

// urlOrigin returns the origin of a tokenUrl or a baseUrl in the form the
// Node binds a secret to (egress.Origin); one without a host, which is
// RZ-CFG-037 or RZ-CFG-058, is its own text, so it still differs from every
// other destination.
func urlOrigin(raw string) string {
	u, err := url.Parse(raw)
	if err != nil || u.Host == "" {
		return raw
	}
	return egress.Origin(u)
}

// secretSlot holds the first two uses, in canonical order, of one secret
// with distinct destinations: enough to find, for any later use, the
// earliest earlier use with another destination.
type secretSlot struct {
	first, second int
}

// newSlot returns an empty slot.
func newSlot() *secretSlot { return &secretSlot{first: -1, second: -1} }

// conflict returns the earliest recorded use whose destination is not
// dest, or -1.
func (s *secretSlot) conflict(uses []hub.SecretUse, dest string) int {
	switch {
	case s.first < 0:
		return -1
	case uses[s.first].Destination != dest:
		return s.first
	default:
		return s.second
	}
}

// record adds use i.
func (s *secretSlot) record(uses []hub.SecretUse, i int) {
	switch {
	case s.first < 0:
		s.first = i
	case s.second < 0 && uses[i].Destination != uses[s.first].Destination:
		s.second = i
	}
}

// secretSource is every use of one secret source: an env variable, a
// file, or a kubernetes or vault secret.
type secretSource struct {
	// whole holds the uses of a file without key, which read the whole
	// file; anyKeyed the uses with a key, whatever it is.
	whole, anyKeyed *secretSlot
	// keyed holds the uses per key.
	keyed map[string]*secretSlot
}

// sourceOf returns the source a reference reads and the key within it,
// and whether a use without key overlaps every key of the source. An env
// reference ignores its key; a file reference names its cleaned absolute
// path, and without key reads the whole file, so it overlaps each of its
// keys; kubernetes and vault references match by name and key.
func sourceOf(r v1alpha1.SecretRef) (src, key string, overlaps bool) {
	switch r.Provider {
	case v1alpha1.SecretProviderEnv:
		return "env\x00" + r.Name, "", false
	case v1alpha1.SecretProviderFile:
		name := r.Name
		if path.IsAbs(name) {
			name = path.Clean(name)
		}
		return "file\x00" + name, r.Key, true
	default:
		return string(r.Provider) + "\x00" + r.Name, r.Key, false
	}
}

// checkSecrets reports each secret use whose secret an earlier use, in
// canonical order, sends to another destination (RZ-CFG-041), naming the
// earliest such use: one secret has one destination, so no Bundle can
// send a Consumer API key or a TLS key to a tokenUrl. Two uses read one
// secret when sourceOf gives them one source and the same key, or when
// one reads a whole file and the other a key of it.
func checkSecrets(uses []hub.SecretUse, w *work, out *sink) {
	sources := map[string]*secretSource{}
	for i := range uses {
		w.charge(1)
		src, key, overlaps := sourceOf(uses[i].Ref)
		s := sources[src]
		if s == nil {
			s = &secretSource{whole: newSlot(), anyKeyed: newSlot(), keyed: map[string]*secretSlot{}}
			sources[src] = s
		}
		// against holds the slots of the uses that read the same secret;
		// own those this use joins.
		var against, own [2]*secretSlot
		switch {
		case overlaps && key == "":
			against, own = [2]*secretSlot{s.whole, s.anyKeyed}, [2]*secretSlot{s.whole}
		case overlaps:
			k := s.slot(key)
			against, own = [2]*secretSlot{k, s.whole}, [2]*secretSlot{k, s.anyKeyed}
		default:
			k := s.slot(key)
			against, own = [2]*secretSlot{k}, [2]*secretSlot{k}
		}
		j := -1
		for _, sl := range against {
			if sl == nil {
				continue
			}
			if c := sl.conflict(uses, uses[i].Destination); c >= 0 && (j < 0 || c < j) {
				j = c
			}
		}
		if j >= 0 {
			out.add(secretFinding(uses, i, j))
		}
		for _, sl := range own {
			if sl != nil {
				sl.record(uses, i)
			}
		}
	}
}

// slot returns the slot of the uses with key, created on first use.
func (s *secretSource) slot(key string) *secretSlot {
	sl := s.keyed[key]
	if sl == nil {
		sl = newSlot()
		s.keyed[key] = sl
	}
	return sl
}

// secretFinding returns the RZ-CFG-041 finding at use i, whose secret use
// j sends elsewhere.
func secretFinding(uses []hub.SecretUse, i, j int) diag.Diagnostic {
	this, other := uses[i], uses[j]
	thisRef, otherRef := secret.RefOf(this.Ref).String(), secret.RefOf(other.Ref).String()
	at := other.Resource.Kind + "/" + other.Resource.Name + " " + other.Path.String()
	var msg string
	if thisRef == otherRef {
		msg = "secretRef " + quote(thisRef) + " has destination " + quote(this.Destination) +
			" here and " + quote(other.Destination) + " at " + at
	} else {
		msg = "secretRef " + quote(thisRef) + " has destination " + quote(this.Destination) +
			" here, and " + quote(otherRef) + " reads the same secret with destination " + quote(other.Destination) + " at " + at
	}
	res := this.Resource
	return diag.Diagnostic{
		Code: CodeDestination, Severity: diag.SeverityError, Location: this.Loc,
		Resource: &res, Path: this.Path, Message: limitMessage(msg),
		Hint:    "one secret is sent to one destination; use a separate secret for each",
		Related: []diag.Related{{Location: other.Loc, Message: "first used in"}},
	}
}
