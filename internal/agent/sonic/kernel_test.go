// SPDX-License-Identifier: Apache-2.0

package sonic

import (
	"context"
	"fmt"
	"net"
	"net/netip"
	"testing"

	"github.com/vishvananda/netlink"
	"golang.org/x/sys/unix"
)

// fakeKernel answers the netlink reads of the checks.
type fakeKernel struct {
	links  map[string]netlink.Link
	addrs  map[string][]netlink.Addr
	routes map[string]netlink.Route // by "DESTINATION from SOURCE"
	err    error                    // returned by every read when set
}

func withKernel(ctx context.Context, k *fakeKernel) context.Context {
	return context.WithValue(ctx, kernelReaderKey{}, kernelReader(k))
}

func (k *fakeKernel) LinkByName(name string) (netlink.Link, error) {
	if k.err != nil {
		return nil, k.err
	}
	if l, ok := k.links[name]; ok {
		return l, nil
	}
	return nil, netlink.LinkNotFoundError{}
}

func (k *fakeKernel) LinkByIndex(index int) (netlink.Link, error) {
	if k.err != nil {
		return nil, k.err
	}
	for _, l := range k.links {
		if l.Attrs().Index == index {
			return l, nil
		}
	}
	return nil, netlink.LinkNotFoundError{}
}

func (k *fakeKernel) AddrList(link netlink.Link, family int) ([]netlink.Addr, error) {
	if k.err != nil {
		return nil, k.err
	}
	var out []netlink.Addr
	for _, a := range k.addrs[link.Attrs().Name] {
		if family == netlink.FAMILY_ALL || (family == netlink.FAMILY_V4) == (a.IP.To4() != nil) {
			out = append(out, a)
		}
	}
	return out, nil
}

func (k *fakeKernel) RouteGetWithOptions(destination net.IP, options *netlink.RouteGetOptions) ([]netlink.Route, error) {
	if k.err != nil {
		return nil, k.err
	}
	key := destination.String() + " from " + options.SrcAddr.String()
	r, ok := k.routes[key]
	if !ok {
		return nil, fmt.Errorf("network is unreachable")
	}
	return []netlink.Route{r}, nil
}

// kernelLinkFixture is an up link with carrier.
func kernelLinkFixture(name string, index int) netlink.Link {
	return &netlink.Device{LinkAttrs: netlink.LinkAttrs{Name: name, Index: index, Flags: net.FlagUp, RawFlags: unix.IFF_UP | unix.IFF_LOWER_UP, OperState: netlink.OperUp}}
}

// kernelAddr is a scope global address; flags are IFA_F_* bits.
func kernelAddr(t *testing.T, prefix string, flags int) netlink.Addr {
	t.Helper()
	p := netip.MustParsePrefix(prefix)
	ip := net.IP(p.Addr().AsSlice())
	return netlink.Addr{IPNet: &net.IPNet{IP: ip, Mask: net.CIDRMask(p.Bits(), p.Addr().BitLen())}, Flags: flags, Scope: unix.RT_SCOPE_UNIVERSE}
}

// kernelRouteFixture is a unicast route in main through link index dev.
func kernelRouteFixture(destination string, dev int) netlink.Route {
	ip := net.ParseIP(destination)
	bits := 128
	if ip.To4() != nil {
		ip, bits = ip.To4(), 32
	}
	return netlink.Route{Dst: &net.IPNet{IP: ip, Mask: net.CIDRMask(bits, bits)}, LinkIndex: dev, Type: unix.RTN_UNICAST, Table: unix.RT_TABLE_MAIN}
}

func TestKernelAddressesStrict(t *testing.T) {
	t.Parallel()
	lo := &netlink.Dummy{LinkAttrs: netlink.LinkAttrs{Name: "Loopback0", Index: 5}}
	for _, tc := range []struct {
		name string
		addr netlink.Addr
		want bool
	}{
		{"global", kernelAddr(t, "10.1.0.1/32", 0), true},
		{"wrong prefix", kernelAddr(t, "10.1.0.1/24", 0), false},
		{"tentative", kernelAddr(t, "10.1.0.1/32", unix.IFA_F_TENTATIVE), false},
		{"dad failed", kernelAddr(t, "10.1.0.1/32", unix.IFA_F_DADFAILED), false},
		{"host scope", func() netlink.Addr { a := kernelAddr(t, "10.1.0.1/32", 0); a.Scope = unix.RT_SCOPE_HOST; return a }(), false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := withKernel(t.Context(), &fakeKernel{addrs: map[string][]netlink.Addr{"Loopback0": {tc.addr}}})
			ok, err := loopbackKernelAddresses(ctx, lo, []string{"10.1.0.1/32"})
			if err != nil || ok != tc.want {
				t.Fatalf("verified=%v err=%v, want %v", ok, err, tc.want)
			}
		})
	}
	// An address that does not decode is an error, not a mismatch.
	bad := netlink.Addr{IPNet: &net.IPNet{IP: net.IP{1, 2, 3}, Mask: net.CIDRMask(32, 32)}}
	ctx := withKernel(t.Context(), &fakeKernel{addrs: map[string][]netlink.Addr{"Loopback0": {bad}}})
	if _, err := loopbackKernelAddresses(ctx, lo, []string{"10.1.0.1/32"}); err == nil {
		t.Fatal("accepted an address that does not decode")
	}
	ctx = withKernel(t.Context(), &fakeKernel{err: fmt.Errorf("permission denied")})
	if _, err := loopbackKernelAddresses(ctx, lo, []string{"10.1.0.1/32"}); err == nil {
		t.Fatal("a failed netlink read verified")
	}
}

func TestKernelLinkState(t *testing.T) {
	t.Parallel()
	down := &netlink.Device{LinkAttrs: netlink.LinkAttrs{Name: "Ethernet4", Index: 3, Flags: net.FlagUp, RawFlags: unix.IFF_UP, OperState: netlink.OperLowerLayerDown}}
	ctx := withKernel(t.Context(), &fakeKernel{links: map[string]netlink.Link{"Ethernet0": kernelLinkFixture("Ethernet0", 2), "Ethernet4": down}})
	up, err := kernelLinkState(ctx, "Ethernet0")
	if err != nil || !up.Up || !up.LowerUp || up.OperState != "UP" {
		t.Fatalf("%+v %v", up, err)
	}
	l, err := kernelLinkState(ctx, "Ethernet4")
	if err != nil || l.LowerUp || l.OperState != "LOWERLAYERDOWN" {
		t.Fatalf("%+v %v", l, err)
	}
	if _, err := kernelLinkState(ctx, "Ethernet8"); err == nil {
		t.Fatal("a missing link has a state")
	}
}
