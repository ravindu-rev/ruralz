// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package validate

import (
	"cmp"
	"slices"
	"strconv"
	"strings"

	"github.com/ravindu-rev/ruralz/internal/clientaddr"
	"github.com/ravindu-rev/ruralz/internal/config/diag"
	"github.com/ravindu-rev/ruralz/internal/config/hub"
	"github.com/ravindu-rev/ruralz/internal/config/tree"
	"github.com/ravindu-rev/ruralz/internal/netaddr"
	"github.com/ravindu-rev/ruralz/internal/routematch"
	"github.com/ravindu-rev/ruralz/pkg/config/v1alpha1"
)

// gateway checks the Gateway rules a Node would otherwise refuse or
// ignore at activation: listener ports, listener TLS and HTTP/3, listener
// hostnames, trustedProxies, the OTLP endpoint and client TLS, the chunk
// cap, the client pairs of stateStore.tls and stateStore.cache.tls, the
// zone maps stateStore.zones and stateStore.cache.zones, and
// stateStore.nodes.
func (u *unit) gateway() {
	g, ok := hub.Object[v1alpha1.Gateway](u.r)
	if !ok || g == nil {
		return
	}
	u.listeners(g)
	for _, e := range g.Spec.TrustedProxies {
		u.w.charge(1)
		if _, err := clientaddr.ParsePrefix(e); err != nil {
			msg := "trustedProxies entry " + quote(e) + " is neither a CIDR nor an IP address"
			if strings.Contains(e, "%") {
				msg = "trustedProxies entry " + quote(e) + " has a zone, which a CIDR never has"
			}
			u.report(CodeSchema, specPath(diag.Field("trustedProxies"), diag.Item(e)), msg, "", nil)
		}
	}
	if t := g.Spec.Telemetry; t != nil && t.OTLP != nil {
		u.otlp(t.OTLP)
	}
	if l := g.Spec.Limits; l != nil {
		u.chunkCap(l)
	}
	if s := g.Spec.StateStore; s != nil {
		base := specPath(diag.Field("stateStore"))
		// stateStore.tls and stateStore.cache.tls take the client pair rule
		// of the other client TLS blocks; their cleartext-URL conflict
		// needs the resolved URL, so the Node checks it (RZ-CFG-042).
		if s.TLS != nil {
			u.clientPair(base.Append(diag.Field("tls")), s.TLS.ClientCertificate, s.TLS.ClientKey)
		}
		u.zones("stateStore.zones", base, s.Zones)
		if len(s.Zones) > 0 {
			u.redisOnly(base, s, "zones", "applies to driver redis only, and this State Store uses ", "remove zones or use driver redis")
		}
		// The Nodes share a server of either connection, and the cache
		// connection is always redis.
		if s.Nodes != nil && s.Cache == nil {
			u.redisOnly(base, s, "nodes", "counts the Nodes that share a server, and this State Store names none: it has no cache and uses ",
				"remove nodes, use driver redis or set stateStore.cache")
		}
		if c := s.Cache; c != nil {
			cache := base.Append(diag.Field("cache"))
			if c.TLS != nil {
				u.clientPair(cache.Append(diag.Field("tls")), c.TLS.ClientCertificate, c.TLS.ClientKey)
			}
			// The cache connection is always redis, whatever the main
			// driver: its zone map needs no driver check.
			u.zones("stateStore.cache.zones", cache, c.Zones)
		}
	}
}

// zones checks one connection's zone map (stateStore.zones or
// stateStore.cache.zones, named by field) under base: each host a
// hostname or an IP literal, in the form the State client looks hosts up
// in (netaddr.CanonicalHost), and named once in the map after case
// folding and IP canonicalization. Two hosts equal as written are
// duplicate keyed-list entries, which stage F reports first; a host in
// both maps is each connection's own and no finding. An entry for a host
// the connection never dials is no finding either: URLs are secrets, and
// cluster and sentinel hosts appear only at run time. Of two entries
// naming one host, the later in the source is the finding, whatever the
// key order of the map list.
func (u *unit) zones(field string, base diag.Path, zones []v1alpha1.StateStoreZone) {
	type entry struct {
		written, host string
		path          diag.Path
		loc           diag.Location
	}
	valid := make([]entry, 0, len(zones))
	for _, z := range zones {
		u.w.charge(1)
		hp := base.Append(diag.Field("zones"), diag.Keyed("host", z.Host), diag.Field("host"))
		host, err := netaddr.CanonicalHost(z.Host)
		if err != nil {
			u.report(CodeSchema, hp, field+" host "+quote(z.Host)+" is neither a hostname nor an IP literal",
				"write the host alone, as the URL names it or the topology announces it, without a port or brackets", nil)
			continue
		}
		valid = append(valid, entry{written: z.Host, host: host, path: hp, loc: u.f.path(hp)})
	}
	slices.SortStableFunc(valid, func(a, b entry) int {
		return cmp.Or(strings.Compare(a.loc.File, b.loc.File), cmp.Compare(a.loc.Line, b.loc.Line), cmp.Compare(a.loc.Column, b.loc.Column))
	})
	first := make(map[string]entry, len(valid))
	for _, e := range valid {
		if f, dup := first[e.host]; dup {
			u.reportAt(CodeSchema, e.path, e.loc, field+" names host "+quote(e.written)+" twice, first as "+quote(f.written),
				"name each host once: hosts compare case-insensitively and IP literals in canonical form",
				[]diag.Related{{Location: f.loc, Message: "first named in"}})
			continue
		}
		first[e.host] = e
	}
}

// redisOnly checks that field, a stateStore field that is set, stands beside
// driver redis: the memory driver has no servers for a zone map to name, and
// no other Node shares its store. rule says so in the finding, before the
// driver in use, which is the materialized default memory when unset; hint
// says what to change.
func (u *unit) redisOnly(base diag.Path, s *v1alpha1.StateStore, field, rule, hint string) {
	driver := v1alpha1.StateStoreDriverMemory
	if s.Driver != nil {
		driver = *s.Driver
	}
	if driver == v1alpha1.StateStoreDriverRedis {
		return
	}
	dp := base.Append(diag.Field("driver"))
	uses := "the default driver " + string(driver)
	var related []diag.Related
	if n := u.f.node(dp); n != nil && n.Style != tree.StyleDefaulted {
		uses = "driver " + string(driver)
		related = []diag.Related{{Location: u.f.path(dp), Message: "driver set in"}}
	}
	u.report(CodeSchema, base.Append(diag.Field(field)), "stateStore."+field+" "+rule+uses, hint, related)
}

// otlp checks the OTLP exporter: an endpoint the Node's telemetry
// settings dial (netaddr.ParseOTLPEndpoint), and a tls block only beside
// an https endpoint, since an http one ignores it, with clientCertificate
// and clientKey together.
func (u *unit) otlp(o *v1alpha1.OTLP) {
	base := specPath(diag.Field("telemetry"), diag.Field("otlp"))
	if o.Endpoint != "" {
		ep, err := netaddr.ParseOTLPEndpoint(o.Endpoint)
		switch {
		case err != nil:
			u.report(CodeSchema, base.Append(diag.Field("endpoint")), err.Error(), "", nil)
		case ep.Scheme == "http" && o.TLS != nil:
			u.report(CodeSchema, base.Append(diag.Field("tls")),
				"telemetry.otlp.tls applies to an https endpoint only, and this endpoint is http", "remove tls or use an https endpoint", nil)
		}
	}
	if o.TLS != nil {
		u.clientPair(base.Append(diag.Field("tls")), o.TLS.ClientCertificate, o.TLS.ClientKey)
	}
}

// minChunkBytes is the least cap on one chunk of a stream: a stream copies
// through a buffer of this size and reserves as much at admission
// (docs/architecture/03-data-plane.md "Streaming").
const minChunkBytes = 32 << 10

// chunkCap checks limits.maxChunkBytes: at least minChunkBytes, and at most
// the stream share, a quarter of limits.maxBufferedBytes, out of which a
// chunk is reserved. The Node lowers a default that passes the share, so
// only a value the Bundle sets is checked.
func (u *unit) chunkCap(l *v1alpha1.Limits) {
	if l.MaxChunkBytes == nil {
		return
	}
	limit := gatewaySetting(u.f, int64(*l.MaxChunkBytes), "limits", "maxChunkBytes")
	if !limit.authored && limit.value == u.v.defaults.maxChunk {
		return
	}
	at := specPath(diag.Field("limits"), diag.Field("maxChunkBytes"))
	if limit.value < minChunkBytes {
		u.report(CodeSchema, at, "limits.maxChunkBytes is "+strconv.FormatInt(limit.value, 10)+" bytes, below the least cap of "+
			strconv.Itoa(minChunkBytes)+" bytes (32Ki)", "", nil)
	}
	buffered := setting{value: u.v.defaults.maxBuffered}
	if l.MaxBufferedBytes != nil {
		buffered = gatewaySetting(u.f, int64(*l.MaxBufferedBytes), "limits", "maxBufferedBytes")
	}
	if share := buffered.value / 4; limit.value > share {
		u.report(CodeSchema, at, "limits.maxChunkBytes is "+strconv.FormatInt(limit.value, 10)+" bytes, more than the "+
			strconv.FormatInt(share, 10)+" bytes that streams may hold, 25% of limits.maxBufferedBytes ("+strconv.FormatInt(buffered.value, 10)+")",
			"lower maxChunkBytes or raise maxBufferedBytes", buffered.related("maxBufferedBytes set in"))
	}
}

// listeners checks each listener of g: its own port, not the admin port
// (admin.port, else its default); tls with at least one certificate on an
// https listener and no tls on an http one, which ignores it; http3 on an
// https listener only, and not with proxyProtocol, whose header a QUIC
// connection cannot carry; http3AdvertisedPort only with http3; hostnames
// in the match.hosts forms.
func (u *unit) listeners(g *v1alpha1.Gateway) {
	admin := setting{value: u.v.defaults.adminPort}
	if a := g.Spec.Admin; a != nil && a.Port != nil {
		admin = gatewaySetting(u.f, int64(*a.Port), "admin", "port")
	}
	type firstUse struct {
		name string
		loc  diag.Location
	}
	ports := map[int32]firstUse{}
	for _, li := range g.Spec.Listeners {
		u.w.charge(1)
		lp := specPath(diag.Field("listeners"), diag.Keyed("name", li.Name))
		pp := lp.Append(diag.Field("port"))
		loc := u.f.path(pp)
		port := strconv.FormatInt(int64(li.Port), 10)
		switch first, dup := ports[li.Port]; {
		case int64(li.Port) == admin.value && admin.authored:
			u.reportAt(CodeSchema, pp, loc, "listener "+quote(li.Name)+" uses port "+port+", the admin port (spec.admin.port)",
				"give each listener its own port, apart from the admin port", admin.related("admin port set in"))
		case int64(li.Port) == admin.value:
			u.reportAt(CodeSchema, pp, loc, "listener "+quote(li.Name)+" uses port "+port+", the default admin port (spec.admin.port)",
				"give each listener its own port, apart from the admin port", nil)
		case dup:
			u.reportAt(CodeSchema, pp, loc, "listener "+quote(li.Name)+" uses port "+port+", already used by listener "+quote(first.name),
				"give each listener its own port", []diag.Related{{Location: first.loc, Message: "first used in"}})
		default:
			ports[li.Port] = firstUse{name: li.Name, loc: loc}
		}
		switch {
		case li.Protocol == v1alpha1.ListenerProtocolHTTPS && li.TLS == nil:
			u.report(CodeSchema, lp.Append(diag.Field("tls")), "an https listener needs tls with at least one certificate", "", nil)
		case li.Protocol == v1alpha1.ListenerProtocolHTTPS && len(li.TLS.Certificates) == 0:
			u.report(CodeSchema, lp.Append(diag.Field("tls"), diag.Field("certificates")), "an https listener needs at least one tls.certificates entry", "", nil)
		case li.Protocol == v1alpha1.ListenerProtocolHTTP && li.TLS != nil:
			u.report(CodeSchema, lp.Append(diag.Field("tls")),
				"listener "+quote(li.Name)+" has protocol http, which ignores tls", "remove tls or use protocol https", nil)
		}
		switch http3 := li.HTTP3 != nil && *li.HTTP3; {
		case http3 && li.Protocol != v1alpha1.ListenerProtocolHTTPS:
			u.report(CodeSchema, lp.Append(diag.Field("http3")),
				"listener "+quote(li.Name)+" has protocol "+string(li.Protocol)+", and HTTP/3 runs over TLS only", "use protocol https, or remove http3", nil)
		case http3 && li.ProxyProtocol != nil && *li.ProxyProtocol:
			u.report(CodeSchema, lp.Append(diag.Field("http3")),
				"listener "+quote(li.Name)+" requires a PROXY protocol header on every connection, which an HTTP/3 connection cannot carry",
				"remove http3, or serve it on a listener without proxyProtocol", nil)
		case !http3 && li.HTTP3AdvertisedPort != nil:
			u.report(CodeSchema, lp.Append(diag.Field("http3AdvertisedPort")),
				"listener "+quote(li.Name)+" advertises a port for HTTP/3 without http3: true, which would serve it", "set http3: true, or remove http3AdvertisedPort", nil)
		}
		for _, h := range li.Hostnames {
			u.w.charge(1)
			if err := routematch.CheckHost(h); err != nil {
				u.report(CodeSchema, lp.Append(diag.Field("hostnames"), diag.Item(h)), causeText(err, h), "", nil)
			}
		}
	}
}

// clientPair checks the clientCertificate and clientKey of a client TLS
// block (Upstream.spec.tls, telemetry.otlp.tls, stateStore.tls,
// stateStore.cache.tls): together or neither, reported at the missing one.
func (u *unit) clientPair(base diag.Path, cert, key *v1alpha1.SecretValue) {
	if (cert == nil) == (key == nil) {
		return
	}
	missing, present := "clientKey", "clientCertificate"
	if cert == nil {
		missing, present = present, missing
	}
	u.report(CodeSchema, base.Append(diag.Field(missing)),
		present+" is set without "+missing+": a client certificate needs its key, and the key its certificate", "", nil)
}
