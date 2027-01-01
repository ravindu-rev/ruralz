// Copyright 2027 Revington
// SPDX-License-Identifier: Apache-2.0

package compile

import (
	"crypto/sha256"
	"fmt"
	"slices"
	"time"

	"github.com/ravindu-rev/ruralz/internal/config/canonical"
	"github.com/ravindu-rev/ruralz/internal/config/diag"
	"github.com/ravindu-rev/ruralz/internal/config/hub"
	"github.com/ravindu-rev/ruralz/internal/config/tree"
	"github.com/ravindu-rev/ruralz/internal/filter"
	"github.com/ravindu-rev/ruralz/internal/gateway/snapshot"
	"github.com/ravindu-rev/ruralz/internal/phase"
	"github.com/ravindu-rev/ruralz/pkg/config/v1alpha1"
)

// The schema defaults of listeners[].mqtt, for a field that is absent
// (docs/architecture/07-multi-protocol.md "MQTT listeners").
const (
	defaultMQTTConnections    = 10_000
	defaultMQTTKeepAlive      = 30 * time.Minute
	defaultMQTTReceiveMaximum = 16
)

// signInEntry returns the entry of the Policy that signs the devices of listener l in, its
// mqtt.authentication: one that is attached to the Gateway and runs in onRequestHeaders
// alone. Where the Gateway's spec.policies holds the same Policy, both are one attachment
// with one Filter, so a device and the client of a request use up the same failures of an
// auth.basic Policy. ok is false for a listener that takes no devices; validation holds the
// name to an existing Policy of a type that can.
func (b *build) signInEntry(l *v1alpha1.Listener) (e hub.Entry, ok bool) {
	if l.MQTT == nil || !hub.TakesDevices(l.Protocol) {
		return hub.Entry{}, false
	}
	p, ok := b.b.Policy(l.MQTT.Authentication)
	if !ok {
		return hub.Entry{}, false
	}
	t, ok := b.c.reg.Lookup(p.Spec.Type)
	if !ok {
		return hub.Entry{}, false
	}
	return hub.Entry{
		Policy: p.Metadata.Name, Type: p.Spec.Type, Class: t.EffectiveClass(p), Slot: t.EffectiveSlot(p),
		Scope: phase.ScopeGateway, FailureMode: t.EffectiveFailureMode(p), Phases: phase.Of(phase.OnRequestHeaders),
	}, true
}

// devicesOf returns what listener l needs to serve devices: its limits, the chain with the
// one Policy that signs them in, and the Digest by which the open connections of a former
// snapshot tell whether their sign-in still stands. A Policy whose Filter cannot judge an
// open connection is a fault of the release.
func (b *build) devicesOf(l *v1alpha1.Listener) (*snapshot.ListenerMQTT, error) {
	e, ok := b.signInEntry(l)
	if !ok {
		return nil, fmt.Errorf("compile: no Policy signs the devices of listener %q in", l.Name)
	}
	var ch hub.Chain
	ch.Client[phase.OnRequestHeaders] = []hub.Entry{e}
	m := &snapshot.ListenerMQTT{
		MaxConnections: defaultMQTTConnections, MaxKeepAlive: defaultMQTTKeepAlive, ReceiveMaximum: defaultMQTTReceiveMaximum,
		SignIn: b.chainOf(&ch),
	}
	if v := l.MQTT.MaxConnections; v != nil {
		m.MaxConnections = int(*v)
	}
	if v := l.MQTT.MaxKeepAlive; v != nil {
		m.MaxKeepAlive = time.Duration(*v)
	}
	if v := l.MQTT.ReceiveMaximum; v != nil {
		m.ReceiveMaximum = int(*v)
	}
	if m.Keeper, ok = m.SignIn.Policies[0].Filter.(filter.Keeper); !ok {
		return nil, fmt.Errorf("compile: the Filter of the %s Policy %q cannot judge an open connection", e.Type, e.Policy)
	}
	var err error
	m.Digest, err = b.listenerDigest(l, e.Policy)
	return m, err
}

// listenerDigest returns the Digest of listener l, whose devices the Policy named policy
// signs in: of its port, protocol, proxyProtocol and tls, that name, and the spec of the
// Policy, each with its defaults. A Revision that changes any of them ends the open
// connections of the listener, and one that changes its limits, or what else it has, does
// not (docs/architecture/07-multi-protocol.md "Life of a connection").
func (b *build) listenerDigest(l *v1alpha1.Listener, policy string) (snapshot.Digest, error) {
	is := &tree.Node{Kind: tree.KindMap}
	at, _ := b.gwRes.Tree.At(specPath("listeners").Append(diag.Keyed("name", l.Name)))
	for _, field := range []string{"port", "protocol", "proxyProtocol", "tls"} {
		if v, ok := at.Get(field); ok {
			is.Set(field, tree.Pos{}, v)
		}
	}
	r, _ := b.b.Get(hub.ID{Kind: v1alpha1.KindPolicy, Name: policy})
	spec, _ := r.Tree.At(specPath())
	is.Set("authentication", tree.Pos{}, &tree.Node{Kind: tree.KindMap, Members: []tree.Member{{Key: policy, Value: spec}}})
	return digestOf(is)
}

// consumerDigests returns the Digest of each Consumer of the Revision by its name: of its
// labels and its spec but for the credentials. Whether a credential is still one of its
// Consumer is for the Policy that read it to say (filter.Keeper), so a second API key of a
// Consumer, for a rotation, ends no connection of the first. It is nil for a Revision
// without a listener for devices, whose connections are the only ones to ask for it.
func (b *build) consumerDigests() (map[string]snapshot.Digest, error) {
	if !slices.ContainsFunc(b.gw.Spec.Listeners, func(l v1alpha1.Listener) bool { return hub.TakesDevices(l.Protocol) }) {
		return nil, nil
	}
	out := make(map[string]snapshot.Digest, len(b.consumers))
	for _, r := range b.b.Resources() {
		if r.Kind != v1alpha1.KindConsumer {
			continue
		}
		is := &tree.Node{Kind: tree.KindMap}
		if labels, ok := r.Tree.At(diag.Path{diag.Field("metadata"), diag.Field("labels")}); ok {
			is.Set("labels", tree.Pos{}, labels)
		}
		if spec, ok := r.Tree.At(specPath()); ok {
			kept := slices.DeleteFunc(slices.Clone(spec.Members), func(m tree.Member) bool { return m.Key == "credentials" })
			is.Set("spec", tree.Pos{}, &tree.Node{Kind: tree.KindMap, Members: kept})
		}
		d, err := digestOf(is)
		if err != nil {
			return nil, err
		}
		out[r.Name] = d
	}
	return out, nil
}

// digestOf returns the Digest of the value n, which depends neither on the order of its
// members nor on where it was written.
func digestOf(n *tree.Node) (snapshot.Digest, error) {
	out, err := canonical.AppendNode(nil, n)
	if err != nil {
		return snapshot.Digest{}, fmt.Errorf("compile: digest: %w", err)
	}
	return sha256.Sum256(out), nil
}
