// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package topology

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/netip"
	"os"
	"strconv"
	"sync"

	"github.com/ravindu-rev/ruralz/internal/testkit/faultproxy"
	"github.com/ravindu-rev/ruralz/internal/testkit/proc"
)

// Bounds of the networks of one topology.
const (
	// maxNetworks is how many networks a topology has at most, one per
	// third octet of networkBase.
	maxNetworks = 16
	// maxHosts is how many hosts a network has at most, from firstHost on.
	maxHosts  = 64
	firstHost = 10
)

// networkBase returns the prefix of the topology's networks, 10.77.K.0/24
// each.
func networkBase() netip.Addr { return netip.AddrFrom4([4]byte{10, 77, 0, 0}) }

// Network is a network of a topology: hosts with an address, and so every
// port, of their own, on a bridge in the network namespace of the test
// (proc.RunInNetNS). The harness has the network's first address, where the
// dependencies of its hosts listen: mocks, the proxies in front of a State
// Store and balancers. Two networks have no route to one another, so what
// joins them is only a balancer the test starts, or a dependency that it lets
// a host Reach.
type Network struct {
	t      *Topology
	name   string
	index  int
	addr   netip.Addr
	bridge string

	mu    sync.Mutex
	hosts []*Host
}

// Host is a host of a Network, a network namespace. Its processes share the
// files of the harness's host.
type Host struct {
	network *Network
	name    string
	addr    netip.Addr
	ns      *proc.NetNS
}

// AddNetwork adds the network name to the topology. The test runs in a
// network namespace of its own (proc.RunInNetNS), so nothing of it reaches
// the machine's.
func (t *Topology) AddNetwork(name string) (*Network, error) {
	if os.Getenv(proc.EnvInNetNS) != "1" {
		return nil, errors.New("topology: AddNetwork needs a test in a network namespace of its own (proc.RunInNetNS)")
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.torn {
		return nil, errTorn
	}
	index := len(t.networks)
	if index == maxNetworks {
		return nil, fmt.Errorf("topology: more than %d networks", maxNetworks)
	}
	base := networkBase().As4()
	base[2], base[3] = byte(index+1), 1 //nolint:gosec // G115: at most maxNetworks.
	n := &Network{t: t, name: name, index: index, addr: netip.AddrFrom4(base), bridge: "rzn" + strconv.Itoa(index)}
	if err := addBridge(n.bridge, netip.PrefixFrom(n.addr, networkBits)); err != nil {
		return nil, fmt.Errorf("topology: network %s: %w", name, err)
	}
	t.networks = append(t.networks, n)
	return n, nil
}

// networkBits is the prefix length of a Network.
const networkBits = 24

// Addr returns the harness's address in the network.
func (n *Network) Addr() string { return n.addr.String() }

// Prefix returns the network's addresses.
func (n *Network) Prefix() netip.Prefix { return netip.PrefixFrom(n.addr, networkBits).Masked() }

// AddHost adds the host name to the network. It ends with the topology.
func (n *Network) AddHost(name string) (*Host, error) {
	n.t.mu.Lock()
	torn := n.t.torn
	n.t.mu.Unlock()
	if torn {
		return nil, errTorn
	}
	n.mu.Lock()
	defer n.mu.Unlock()
	if len(n.hosts) == maxHosts {
		return nil, fmt.Errorf("topology: more than %d hosts in network %s", maxHosts, n.name)
	}
	addr := n.addr.As4()
	addr[3] = byte(firstHost + len(n.hosts)) //nolint:gosec // G115: at most firstHost+maxHosts.
	h := &Host{network: n, name: name, addr: netip.AddrFrom4(addr)}
	veth := "rzh" + strconv.Itoa(n.index) + "x" + strconv.Itoa(len(n.hosts))
	ns, err := newNetNS(n.bridge, veth, netip.PrefixFrom(h.addr, networkBits))
	if err != nil {
		return nil, fmt.Errorf("topology: host %s of network %s: %w", name, n.name, err)
	}
	h.ns = ns
	n.hosts = append(n.hosts, h)
	return h, nil
}

// StartBalancer starts an L4 balancer at port of the harness's address in
// the network, which passes each connection on as it is to one of upstreams
// in turn, and to the next one where that does not take it. It is the only
// way from the network's hosts to upstreams of another network. SetMode takes
// it away and brings it back, and SetUpstreams changes what it balances over.
func (n *Network) StartBalancer(port int, first string, further ...string) (*faultproxy.Proxy, error) {
	p, err := faultproxy.Start(n.t.ctx, faultproxy.Config{Listen: net.JoinHostPort(n.Addr(), strconv.Itoa(port)), Upstream: first})
	if err != nil {
		return nil, fmt.Errorf("topology: balancer of network %s: %w", n.name, err)
	}
	p.SetUpstreams(first, further...)
	if !n.t.track(func() { n.t.balancers = append(n.t.balancers, p) }) {
		_ = p.Close()
		return nil, errTorn
	}
	return p, nil
}

// close ends the network's hosts.
func (n *Network) close() {
	n.mu.Lock()
	defer n.mu.Unlock()
	for _, h := range n.hosts {
		_ = h.ns.Close()
	}
}

// Name returns the host's name.
func (h *Host) Name() string { return h.name }

// Network returns the network the host is in.
func (h *Host) Network() *Network { return h.network }

// Addr returns the host's address.
func (h *Host) Addr() string { return h.addr.String() }

// Port returns the address of a port of the host, HOST:PORT.
func (h *Host) Port(port int) string { return net.JoinHostPort(h.Addr(), strconv.Itoa(port)) }

// Do runs f in the host's network namespace (proc.NetNS.Do).
func (h *Host) Do(f func() error) error { return h.ns.Do(f) }

// Dial connects to addr from the host, as a process on it does.
func (h *Host) Dial(ctx context.Context, addr string) (net.Conn, error) {
	var c net.Conn
	err := h.ns.Do(func() error {
		var err error
		// One address and no fallback, so the dial stays on the goroutine
		// that is in the namespace.
		c, err = (&net.Dialer{FallbackDelay: -1}).DialContext(ctx, "tcp4", addr)
		return err
	})
	return c, err
}

// Reach gives the host a route to the harness's address in the network to,
// where dependencies listen that hosts of several networks use, such as a
// Git forge. It leads to no host of that network.
func (h *Host) Reach(to *Network) error {
	if err := h.ns.Do(func() error { return addRoute(to.addr, h.network.addr) }); err != nil {
		return fmt.Errorf("topology: host %s of network %s: %w", h.name, h.network.name, err)
	}
	return nil
}

// netNS returns the host's network namespace, nil for the harness's own.
func (h *Host) netNS() *proc.NetNS {
	if h == nil {
		return nil
	}
	return h.ns
}
