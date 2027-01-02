// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package kube

import (
	"cmp"
	"context"
	"fmt"
	"net/netip"
	"slices"
	"time"

	corev1 "k8s.io/api/core/v1"
	discoveryv1 "k8s.io/api/discovery/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/watch"
	discoveryv1client "k8s.io/client-go/kubernetes/typed/discovery/v1"
)

// Bounds of what is kept of one Service
// (docs/architecture/09-traffic-management-and-resilience.md "Service
// discovery"), each a target.
const (
	// MaxServiceEndpoints is how many Endpoints one Service adds at most.
	MaxServiceEndpoints = 10_000
	// MaxServiceSlices is how many EndpointSlices of one Service are kept
	// at most.
	MaxServiceSlices = 1_000
)

// needSlices is the permission kubernetes discovery takes in a Service's
// namespace.
const needSlices = "list and watch on endpointslices.discovery.k8s.io"

// EndpointSlice is one EndpointSlice of a Service: what discovery uses of
// it. It is immutable.
type EndpointSlice struct {
	// Name is the EndpointSlice's name.
	Name string
	// Ports are its TCP ports.
	Ports []SlicePort
	// Endpoints are its Endpoints with an IP address; an FQDN slice, whose
	// names Kubernetes gives no meaning, has none.
	Endpoints []SliceEndpoint
}

// SlicePort is a TCP port every Endpoint of an EndpointSlice serves.
type SlicePort struct {
	// Name is the Service port's name, or "".
	Name string
	// Port is the number the Endpoints listen on; 0 stands for every port.
	Port uint16
}

// SliceEndpoint is one Endpoint of an EndpointSlice.
type SliceEndpoint struct {
	// Addr is its first address, the only one with a meaning.
	Addr netip.Addr
	// Target identifies the object behind it, a Pod mostly, so its IPv4
	// and IPv6 Endpoints are known for one; "" when the slice names none.
	Target string
	// Serving reports that it can take traffic, a Pod that passes its
	// readiness check. An EndpointSlice that leaves the condition out says
	// so with its ready condition, and without either it serves.
	Serving bool
	// Terminating reports that it is shutting down.
	Terminating bool
}

// SliceObserver receives what a Follow learns of a Service's
// EndpointSlices, one call at a time on the Follow's goroutine. Every call
// but Failed means that the API server answers and that the EndpointSlices
// the observer knows are the Service's.
type SliceObserver interface {
	// Listed replaces every EndpointSlice known with these, in name order;
	// more reports that the Service has others over the bounds.
	Listed(s []EndpointSlice, more bool)
	// Changed is an EndpointSlice created or changed since.
	Changed(s EndpointSlice)
	// Deleted is the name of an EndpointSlice deleted since.
	Deleted(name string)
	// Current reports that nothing changed.
	Current()
	// Failed reports a list or watch that failed: the EndpointSlices known
	// stay the last good ones, and the Follow tries again.
	Failed(err error)
}

// EndpointSlices reads and follows the EndpointSlices of Services, for
// kubernetes discovery (package documentation "EndpointSlices").
type EndpointSlices struct {
	c      *Client
	client discoveryv1client.DiscoveryV1Interface
}

// EndpointSlices returns the EndpointSlices the client's service account
// may read. They are asked for in protobuf, about half the size of their
// JSON.
func (c *Client) EndpointSlices() (*EndpointSlices, error) {
	cfg := *c.cfg
	cfg.ContentType = runtime.ContentTypeProtobuf
	cfg.AcceptContentTypes = runtime.ContentTypeProtobuf + "," + runtime.ContentTypeJSON
	client, err := discoveryv1client.NewForConfig(&cfg)
	if err != nil {
		return nil, fmt.Errorf("kube: %w", err)
	}
	return &EndpointSlices{c: c, client: client}, nil
}

// Namespace returns the namespace of the client's own Pod, where a Service
// is looked for by default.
func (e *EndpointSlices) Namespace() string { return e.c.namespace }

// List returns the EndpointSlices of service in namespace, in name order
// and within the bounds, with the state a Follow continues from; more
// reports that the Service has others. It lets the API server answer from
// its watch cache: the Follow sees whatever that misses.
func (e *EndpointSlices) List(ctx context.Context, namespace, service string) (s []EndpointSlice, state string, more bool, err error) {
	col := e.collection(namespace, service)
	items, state, more, err := col.read(ctx, e.c, true)
	if err != nil {
		return nil, "", false, col.failure(ctx, err)
	}
	s, over := slicesOf(items)
	return s, state, more || over, nil
}

// Follow keeps o informed of the EndpointSlices of service in namespace
// until ctx ends (package documentation "EndpointSlices"). backoff returns
// how long to wait after the n-th failure in a row.
func (e *EndpointSlices) Follow(ctx context.Context, namespace, service string, from Start, backoff func(failures int) time.Duration, o SliceObserver) {
	e.collection(namespace, service).follow(ctx, e.c, from, true, backoff, sliceObserver{o: o})
}

// collection returns the EndpointSlices of service in namespace: the ones
// whose label names it.
func (e *EndpointSlices) collection(namespace, service string) *collection[*discoveryv1.EndpointSlice] {
	client := e.client.EndpointSlices(namespace)
	selector := labels.Set{discoveryv1.LabelServiceName: service}.String()
	what := "the EndpointSlices of Service " + namespace + "/" + service
	return &collection[*discoveryv1.EndpointSlice]{
		id: namespace + "/" + service,
		list: func(ctx context.Context, o metav1.ListOptions) ([]*discoveryv1.EndpointSlice, metav1.ListInterface, error) {
			o.LabelSelector = selector
			l, err := client.List(ctx, o)
			if err != nil {
				return nil, nil, err
			}
			items := make([]*discoveryv1.EndpointSlice, len(l.Items))
			for i := range l.Items {
				items[i] = &l.Items[i]
			}
			return items, l, nil
		},
		watch: func(ctx context.Context, o metav1.ListOptions) (watch.Interface, error) {
			o.LabelSelector = selector
			return client.Watch(ctx, o)
		},
		decode: func(obj runtime.Object) (*discoveryv1.EndpointSlice, bool) {
			s, ok := obj.(*discoveryv1.EndpointSlice)
			return s, ok
		},
		failure: func(_ context.Context, err error) error { return describe("read", what, needSlices, err) },
		enough: func(items []*discoveryv1.EndpointSlice) bool {
			n := 0
			for _, s := range items {
				n += len(s.Endpoints)
			}
			return len(items) >= MaxServiceSlices || n >= MaxServiceEndpoints
		},
	}
}

// sliceObserver passes what a follower tells on in this package's types.
type sliceObserver struct{ o SliceObserver }

func (s sliceObserver) listed(items []*discoveryv1.EndpointSlice, more bool) {
	list, over := slicesOf(items)
	s.o.Listed(list, more || over)
}

func (s sliceObserver) changed(item *discoveryv1.EndpointSlice) { s.o.Changed(sliceOf(item)) }
func (s sliceObserver) deleted(item *discoveryv1.EndpointSlice) { s.o.Deleted(item.Name) }
func (s sliceObserver) current()                                { s.o.Current() }
func (s sliceObserver) failed(err error)                        { s.o.Failed(err) }

// slicesOf converts items in name order, whose order the API server's
// watch cache does not promise, and keeps the first ones within the
// bounds (TrimSlices).
func slicesOf(items []*discoveryv1.EndpointSlice) ([]EndpointSlice, bool) {
	slices.SortFunc(items, func(a, b *discoveryv1.EndpointSlice) int { return cmp.Compare(a.Name, b.Name) })
	out := make([]EndpointSlice, len(items))
	for i, it := range items {
		out[i] = sliceOf(it)
	}
	return TrimSlices(out)
}

// TrimSlices returns the first of s, which is in name order, that fit
// within MaxServiceSlices and MaxServiceEndpoints, and whether any did
// not. Every Node so keeps the same Endpoints of a Service that has more.
func TrimSlices(s []EndpointSlice) ([]EndpointSlice, bool) {
	n := 0
	for i := range s {
		n += len(s[i].Endpoints)
		if i == MaxServiceSlices || n > MaxServiceEndpoints {
			return slices.Clone(s[:i]), true
		}
	}
	return s, false
}

// sliceOf converts one EndpointSlice.
func sliceOf(s *discoveryv1.EndpointSlice) EndpointSlice {
	out := EndpointSlice{Name: s.Name}
	for _, p := range s.Ports {
		if p.Protocol != nil && *p.Protocol != corev1.ProtocolTCP {
			continue
		}
		port := SlicePort{}
		if p.Name != nil {
			port.Name = *p.Name
		}
		if p.Port != nil {
			n := *p.Port
			if n < 1 || n > 65535 {
				continue
			}
			port.Port = uint16(n)
		}
		out.Ports = append(out.Ports, port)
	}
	if s.AddressType != discoveryv1.AddressTypeIPv4 && s.AddressType != discoveryv1.AddressTypeIPv6 {
		return out
	}
	out.Endpoints = make([]SliceEndpoint, 0, len(s.Endpoints))
	for i := range s.Endpoints {
		ep := &s.Endpoints[i]
		if len(ep.Addresses) == 0 {
			continue
		}
		addr, err := netip.ParseAddr(ep.Addresses[0])
		if err != nil {
			continue
		}
		c := &ep.Conditions
		out.Endpoints = append(out.Endpoints, SliceEndpoint{
			Addr:        addr.Unmap(),
			Target:      targetOf(ep.TargetRef),
			Serving:     condition(c.Serving, condition(c.Ready, true)),
			Terminating: condition(c.Terminating, false),
		})
	}
	return out
}

// condition returns an EndpointSlice condition, def when it is left out.
func condition(c *bool, def bool) bool {
	if c == nil {
		return def
	}
	return *c
}

// targetOf identifies the object an Endpoint stands for: its UID, or its
// kind, namespace and name.
func targetOf(r *corev1.ObjectReference) string {
	switch {
	case r == nil:
		return ""
	case r.UID != "":
		return string(r.UID)
	case r.Name == "":
		return ""
	default:
		return r.Kind + "/" + r.Namespace + "/" + r.Name
	}
}
