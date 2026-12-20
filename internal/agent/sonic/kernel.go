// SPDX-License-Identifier: Apache-2.0

package sonic

import (
	"context"
	"fmt"
	"net"
	"net/netip"

	"github.com/vishvananda/netlink"
	"golang.org/x/sys/unix"
)

// kernelReader reads kernel facts (links, addresses, routes) over netlink.
// The agent image contains no programs, iproute2 included, so no check may
// run ip. Tests replace it through kernelReaderKey.
type kernelReader interface {
	LinkByName(name string) (netlink.Link, error)
	LinkByIndex(index int) (netlink.Link, error)
	AddrList(link netlink.Link, family int) ([]netlink.Addr, error)
	RouteGetWithOptions(destination net.IP, options *netlink.RouteGetOptions) ([]netlink.Route, error)
}

type kernelReaderKey struct{}

type netlinkKernel struct{}

func (netlinkKernel) LinkByName(name string) (netlink.Link, error) { return netlink.LinkByName(name) }
func (netlinkKernel) LinkByIndex(index int) (netlink.Link, error)  { return netlink.LinkByIndex(index) }
func (netlinkKernel) AddrList(link netlink.Link, family int) ([]netlink.Addr, error) {
	return netlink.AddrList(link, family)
}
func (netlinkKernel) RouteGetWithOptions(destination net.IP, options *netlink.RouteGetOptions) ([]netlink.Route, error) {
	return netlink.RouteGetWithOptions(destination, options)
}

func kernelOf(ctx context.Context) kernelReader {
	if k, ok := ctx.Value(kernelReaderKey{}).(kernelReader); ok {
		return k
	}
	return netlinkKernel{}
}

// kernelAddress is one address of a link, as `ip -j address show` reports
// it: Global is scope global (universe).
type kernelAddress struct {
	Prefix    netip.Prefix
	Global    bool
	Tentative bool
	DADFailed bool
}

// kernelAddressesOf lists the addresses of link in family (netlink.FAMILY_*).
// An address that does not decode is an error, as it was for the JSON of ip.
func kernelAddressesOf(ctx context.Context, link netlink.Link, family int) ([]kernelAddress, error) {
	if link == nil || link.Attrs() == nil {
		return nil, fmt.Errorf("missing kernel interface")
	}
	addrs, err := kernelOf(ctx).AddrList(link, family)
	if err != nil {
		return nil, fmt.Errorf("kernel address read failed: %w", err)
	}
	out := make([]kernelAddress, 0, len(addrs))
	for _, a := range addrs {
		if a.IPNet == nil {
			return nil, fmt.Errorf("invalid kernel interface address")
		}
		ip, ok := netip.AddrFromSlice(a.IP)
		ones, bits := a.Mask.Size()
		if !ok || ip.Is4In6() || bits != ip.BitLen() || ones < 0 {
			return nil, fmt.Errorf("invalid kernel interface address")
		}
		out = append(out, kernelAddress{
			Prefix:    netip.PrefixFrom(ip, ones),
			Global:    a.Scope == unix.RT_SCOPE_UNIVERSE,
			Tentative: a.Flags&unix.IFA_F_TENTATIVE != 0,
			DADFailed: a.Flags&unix.IFA_F_DADFAILED != 0,
		})
	}
	return out, ctx.Err()
}

// kernelAddresses looks link name up and lists its addresses. A missing link
// is an error, as `ip address show dev` fails for it.
func kernelAddresses(ctx context.Context, name string, family int) (netlink.Link, []kernelAddress, error) {
	link, err := kernelOf(ctx).LinkByName(name)
	if err != nil {
		return nil, nil, fmt.Errorf("kernel link %s unavailable: %w", name, err)
	}
	addrs, err := kernelAddressesOf(ctx, link, family)
	return link, addrs, err
}

// kernelLink is what `ip -j link show` reported and the checks use.
type kernelLink struct {
	Name      string
	Up        bool // IFF_UP, "UP" in the flags
	LowerUp   bool // IFF_LOWER_UP, "LOWER_UP" in the flags: carrier
	OperState string
	Master    int
}

// ipOperStates are the operstate names of iproute2 (RFC 2863), by IF_OPER_*.
var ipOperStates = []string{"UNKNOWN", "NOTPRESENT", "DOWN", "LOWERLAYERDOWN", "TESTING", "DORMANT", "UP"}

func kernelLinkOf(link netlink.Link) (kernelLink, error) {
	if link == nil || link.Attrs() == nil {
		return kernelLink{}, fmt.Errorf("missing kernel interface")
	}
	a := link.Attrs()
	state := "UNKNOWN"
	if int(a.OperState) < len(ipOperStates) {
		state = ipOperStates[a.OperState]
	}
	return kernelLink{Name: a.Name, Up: a.Flags&net.FlagUp != 0, LowerUp: a.RawFlags&unix.IFF_LOWER_UP != 0, OperState: state, Master: a.MasterIndex}, nil
}

func kernelLinkState(ctx context.Context, name string) (kernelLink, error) {
	link, err := kernelOf(ctx).LinkByName(name)
	if err != nil {
		return kernelLink{}, fmt.Errorf("kernel link %s unavailable: %w", name, err)
	}
	l, err := kernelLinkOf(link)
	if err == nil && l.Name != name {
		err = fmt.Errorf("kernel link name mismatch")
	}
	if err == nil {
		err = ctx.Err()
	}
	return l, err
}

// kernelRoute is the answer to `ip route get DESTINATION from SOURCE`.
type kernelRoute struct {
	Destination netip.Addr
	Dev         string
	Unicast     bool
	LinkDown    bool // RTNH_F_LINKDOWN or RTNH_F_DEAD
	Table       int
}

// kernelRouteFrom resolves destination as the kernel would for a packet from
// source. The kernel refuses a source that is not local. Exactly one route
// must come back.
func kernelRouteFrom(ctx context.Context, destination, source netip.Addr) (kernelRoute, error) {
	if !destination.IsValid() || !source.IsValid() || destination.Is4() != source.Is4() {
		return kernelRoute{}, fmt.Errorf("invalid route query")
	}
	k := kernelOf(ctx)
	routes, err := k.RouteGetWithOptions(net.IP(destination.AsSlice()), &netlink.RouteGetOptions{SrcAddr: net.IP(source.AsSlice())})
	if err != nil {
		return kernelRoute{}, fmt.Errorf("kernel route lookup failed: %w", err)
	}
	if len(routes) != 1 {
		return kernelRoute{}, fmt.Errorf("route must resolve unambiguously")
	}
	r := routes[0]
	out := kernelRoute{Unicast: r.Type == unix.RTN_UNICAST, LinkDown: r.Flags&(unix.RTNH_F_LINKDOWN|unix.RTNH_F_DEAD) != 0, Table: r.Table}
	if r.Dst != nil {
		if a, ok := netip.AddrFromSlice(r.Dst.IP); ok {
			out.Destination = a.Unmap()
		}
	}
	if r.LinkIndex > 0 {
		link, err := k.LinkByIndex(r.LinkIndex)
		if err != nil || link == nil || link.Attrs() == nil {
			return kernelRoute{}, fmt.Errorf("route egress link unavailable")
		}
		out.Dev = link.Attrs().Name
	}
	return out, ctx.Err()
}
