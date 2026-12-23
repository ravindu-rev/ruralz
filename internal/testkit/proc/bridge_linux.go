// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package proc

import (
	"encoding/binary"
	"fmt"
	"net"
	"net/netip"

	"golang.org/x/sys/unix"
)

// PodDevice is the network device a NewNetNS namespace has besides the
// loopback interface, as a pod has it.
const PodDevice = "eth0"

// AddBridge gives the caller's network namespace a bridge named name with
// the IPv4 address of prefix: the network of the namespaces NewNetNS joins
// to it, which reach each other and the caller by address. It is meant for
// a RunInNetNS child, as AddDevice is.
func AddBridge(name string, prefix netip.Prefix) error {
	if err := checkDevice(name, prefix); err != nil {
		return err
	}
	// A bridge without a hardware address of its own takes the lowest of
	// its ports, so it would change as namespaces join, and the neighbors
	// that know the old one would lose it.
	ip := prefix.Addr().As4()
	mac := append([]byte{0x02, 0}, ip[:]...)
	err := newLink(name, "bridge", nil, rtAttr(unix.IFLA_ADDRESS, mac))
	if err == nil {
		err = addAddress(name, prefix)
	}
	if err == nil {
		err = linkUp(name)
	}
	if err != nil {
		return fmt.Errorf("proc: AddBridge %s: %w", name, err)
	}
	return nil
}

// NewNetNS creates a network namespace with the IPv4 address of prefix on
// its device PodDevice, joined to a bridge of the caller's namespace by a
// veth pair, whose end there is named name. Close lets go of it.
func NewNetNS(bridge, name string, prefix netip.Prefix) (*NetNS, error) {
	if err := checkDevice(name, prefix); err != nil {
		return nil, err
	}
	type result struct {
		ns  *NetNS
		err error
	}
	done := make(chan result, 1)
	onSpareThread(func() {
		ns, err := newNetNS(bridge, name, prefix)
		done <- result{ns, err}
	})
	r := <-done
	if r.err != nil {
		return nil, fmt.Errorf("proc: NewNetNS %s: %w", name, r.err)
	}
	return r.ns, nil
}

// AddRoute gives the caller's network namespace a route to the IPv4 address
// to by way of its neighbor via, as a host reaches what its gateway knows.
// NetNS.Do adds one to the namespace of NewNetNS.
func AddRoute(to, via netip.Addr) error {
	if !to.Is4() || !via.Is4() {
		return fmt.Errorf("proc: AddRoute %s via %s: IPv4 addresses are required", to, via)
	}
	dst, gateway := to.As4(), via.As4()
	msg := make([]byte, unix.SizeofRtMsg)
	msg[0], msg[1] = unix.AF_INET, 8*uint8(len(dst))
	msg[4], msg[5], msg[6], msg[7] = unix.RT_TABLE_MAIN, unix.RTPROT_STATIC, unix.RT_SCOPE_UNIVERSE, unix.RTN_UNICAST
	msg = append(msg, rtAttr(unix.RTA_DST, dst[:])...)
	msg = append(msg, rtAttr(unix.RTA_GATEWAY, gateway[:])...)
	if err := netlinkDo(unix.RTM_NEWROUTE, unix.NLM_F_CREATE|unix.NLM_F_EXCL, msg); err != nil {
		return fmt.Errorf("proc: AddRoute %s via %s: %w", to, via, err)
	}
	return nil
}

// newNetNS creates the namespace on the calling thread, which it leaves in
// it.
func newNetNS(bridge, name string, prefix netip.Prefix) (*NetNS, error) {
	home, err := threadNetNS()
	if err != nil {
		return nil, err
	}
	defer func() { _ = home.Close() }()
	if err := unix.Unshare(unix.CLONE_NEWNET); err != nil {
		return nil, fmt.Errorf("unshare: %w", err)
	}
	ns, err := threadNetNS()
	if err != nil {
		return nil, err
	}
	if err := joinBridge(home, ns, bridge, name, prefix); err != nil {
		_ = ns.Close()
		return nil, err
	}
	return ns, nil
}

// joinBridge brings the loopback interface of ns up, creates the veth pair
// between it and the bridge in home, and gives the end in ns its address.
// The thread starts and ends in ns.
func joinBridge(home, ns *NetNS, bridge, name string, prefix netip.Prefix) error {
	if err := SetupNetNS(); err != nil {
		return err
	}
	if err := home.enter(); err != nil {
		return err
	}
	br, err := net.InterfaceByName(bridge)
	if err != nil {
		return err
	}
	peer := append(ifInfo(0, 0, 0), rtAttr(unix.IFLA_IFNAME, append([]byte(PodDevice), 0))...)
	peer = append(peer, rtAttr(unix.IFLA_NET_NS_FD, native32(uint32(ns.fd)))...) //nolint:gosec // G115: a file descriptor.
	pair := rtAttr(unix.IFLA_INFO_DATA, rtAttr(vethInfoPeer, peer))
	if err := newLink(name, "veth", pair, rtAttr(unix.IFLA_MASTER, native32(uint32(br.Index)))); err != nil { //nolint:gosec // G115: an interface index.
		return err
	}
	if err := linkUp(name); err != nil {
		return err
	}
	if err := ns.enter(); err != nil {
		return err
	}
	if err := addAddress(PodDevice, prefix); err != nil {
		return err
	}
	return linkUp(PodDevice)
}

// threadNetNS opens the network namespace of the calling thread.
func threadNetNS() (*NetNS, error) {
	fd, err := unix.Open("/proc/thread-self/ns/net", unix.O_RDONLY|unix.O_CLOEXEC, 0)
	if err != nil {
		return nil, fmt.Errorf("open the thread's network namespace: %w", err)
	}
	return &NetNS{fd: fd}, nil
}

// native32 encodes v as netlink attributes hold integers.
func native32(v uint32) []byte { return binary.NativeEndian.AppendUint32(nil, v) }
