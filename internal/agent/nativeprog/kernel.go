// SPDX-License-Identifier: Apache-2.0

package nativeprog

import (
	"errors"
	"fmt"
	"net"

	"github.com/vishvananda/netlink"
	"github.com/vishvananda/netlink/nl"
	"golang.org/x/sys/unix"
)

// Kernel reads what `ip ... show` prints. Routes and rules are decoded from
// the raw netlink messages, so that what iproute2 prints from attributes the
// netlink library does not keep (a metric of 0, an encapsulation of an
// unknown type) is kept too.
type Kernel interface {
	LinkList() ([]netlink.Link, error)
	LinkByName(name string) (netlink.Link, error)
	AddrList(link netlink.Link, family int) ([]netlink.Addr, error)
	Routes(family int) ([]Route, error)
	Rules(family int) ([]Rule, error)
}

// Route is one route of a netlink dump, with the attributes iproute2 prints.
type Route struct {
	Family, Table, Type, Protocol, Scope, Flags int
	DstLen                                      int
	// Dst is nil without RTA_DST (a default route).
	Dst, Gateway, PrefSrc net.IP
	// Via is RTA_VIA: a gateway of another family.
	Via net.IP
	// OIF is RTA_OIF; 0 without it.
	OIF int
	// Metric is RTA_PRIORITY; HasMetric is false without it.
	Metric    uint32
	HasMetric bool
	Nexthops  []Nexthop
	// Encap is RTA_ENCAP_TYPE; 0 without it.
	Encap int
}

// Nexthop is one hop of a multipath route.
type Nexthop struct {
	Gateway net.IP
	OIF     int
	Weight  int
	Flags   int
}

// Rule is one rule of a netlink dump.
type Rule struct {
	Family, Action, SrcLen, Table int
	// Priority is FRA_PRIORITY; 0 without it, as iproute2 prints it.
	Priority uint32
	// Src is nil without FRA_SRC.
	Src net.IP
}

type netlinkKernel struct{}

func (netlinkKernel) LinkList() ([]netlink.Link, error) { return netlink.LinkList() }
func (netlinkKernel) LinkByName(name string) (netlink.Link, error) {
	return netlink.LinkByName(name)
}
func (netlinkKernel) AddrList(link netlink.Link, family int) ([]netlink.Addr, error) {
	return netlink.AddrList(link, family)
}

// dump runs a netlink dump of kind for family. An interrupted dump is an
// error: its result may be incomplete.
func dump(request int, family uint8, response uint16) ([][]byte, error) {
	req := nl.NewNetlinkRequest(request, unix.NLM_F_DUMP)
	msg := nl.NewRtMsg()
	msg.Family = family
	req.AddData(msg)
	msgs, err := req.Execute(unix.NETLINK_ROUTE, response)
	if err != nil {
		if errors.Is(err, nl.ErrDumpInterrupted) {
			return nil, fmt.Errorf("netlink dump interrupted: %w", err)
		}
		return nil, fmt.Errorf("netlink dump: %w", err)
	}
	return msgs, nil
}

func (netlinkKernel) Routes(family int) ([]Route, error) {
	msgs, err := dump(unix.RTM_GETROUTE, uint8(family), unix.RTM_NEWROUTE)
	if err != nil {
		return nil, err
	}
	out := make([]Route, 0, len(msgs))
	for _, m := range msgs {
		r, err := ParseRoute(m)
		if err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, nil
}

func (netlinkKernel) Rules(family int) ([]Rule, error) {
	msgs, err := dump(unix.RTM_GETRULE, uint8(family), unix.RTM_NEWRULE)
	if err != nil {
		return nil, err
	}
	out := make([]Rule, 0, len(msgs))
	for _, m := range msgs {
		r, err := ParseRule(m)
		if err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, nil
}

func u32(b []byte) (uint32, error) {
	if len(b) < 4 {
		return 0, fmt.Errorf("short netlink attribute")
	}
	return nl.NativeEndian().Uint32(b[:4]), nil
}

// ParseRoute decodes one RTM_NEWROUTE message.
//
//nolint:gocyclo // One case per attribute.
func ParseRoute(m []byte) (Route, error) {
	if len(m) < unix.SizeofRtMsg {
		return Route{}, fmt.Errorf("short route message")
	}
	msg := nl.DeserializeRtMsg(m)
	attrs, err := nl.ParseRouteAttr(m[msg.Len():])
	if err != nil {
		return Route{}, err
	}
	r := Route{Family: int(msg.Family), Table: int(msg.Table), Type: int(msg.Type), Protocol: int(msg.Protocol), Scope: int(msg.Scope), Flags: int(msg.Flags), DstLen: int(msg.Dst_len)}
	for _, a := range attrs {
		switch a.Attr.Type {
		case unix.RTA_DST:
			r.Dst = net.IP(a.Value)
		case unix.RTA_GATEWAY:
			r.Gateway = net.IP(a.Value)
		case unix.RTA_PREFSRC:
			r.PrefSrc = net.IP(a.Value)
		case unix.RTA_VIA:
			if len(a.Value) < 2 {
				return r, fmt.Errorf("short route via")
			}
			r.Via = net.IP(a.Value[2:])
		case unix.RTA_OIF:
			v, err := u32(a.Value)
			if err != nil {
				return r, err
			}
			r.OIF = int(v)
		case unix.RTA_PRIORITY:
			v, err := u32(a.Value)
			if err != nil {
				return r, err
			}
			r.Metric, r.HasMetric = v, true
		case unix.RTA_TABLE:
			v, err := u32(a.Value)
			if err != nil {
				return r, err
			}
			r.Table = int(v)
		case unix.RTA_ENCAP_TYPE:
			if len(a.Value) < 2 {
				return r, fmt.Errorf("short route encapsulation")
			}
			r.Encap = int(nl.NativeEndian().Uint16(a.Value[:2]))
			if r.Encap == 0 {
				// LWTUNNEL_ENCAP_NONE is still printed by iproute2 as an encapsulation.
				r.Encap = -1
			}
		case unix.RTA_MULTIPATH:
			hops, err := parseNexthops(a.Value)
			if err != nil {
				return r, err
			}
			r.Nexthops = hops
		}
	}
	return r, nil
}

func parseNexthops(b []byte) ([]Nexthop, error) {
	var out []Nexthop
	for len(b) > 0 {
		if len(b) < unix.SizeofRtNexthop {
			return nil, fmt.Errorf("short route nexthop")
		}
		nh := nl.DeserializeRtNexthop(b)
		size := int(nh.RtNexthop.Len)
		if size < unix.SizeofRtNexthop || size > len(b) {
			return nil, fmt.Errorf("invalid route nexthop")
		}
		hop := Nexthop{OIF: int(nh.Ifindex), Weight: int(nh.Hops) + 1, Flags: int(nh.Flags)}
		attrs, err := nl.ParseRouteAttr(b[unix.SizeofRtNexthop:size])
		if err != nil {
			return nil, err
		}
		for _, a := range attrs {
			if a.Attr.Type == unix.RTA_GATEWAY {
				hop.Gateway = net.IP(a.Value)
			}
		}
		out = append(out, hop)
		// Each hop is aligned to 4 bytes.
		next := (size + 3) &^ 3
		if next > len(b) {
			next = len(b)
		}
		b = b[next:]
	}
	return out, nil
}

// ParseRule decodes one RTM_NEWRULE message.
func ParseRule(m []byte) (Rule, error) {
	if len(m) < unix.SizeofRtMsg {
		return Rule{}, fmt.Errorf("short rule message")
	}
	// struct fib_rule_hdr has the layout of struct rtmsg: family, dst_len,
	// src_len, tos, table, res1, res2, action, flags.
	msg := nl.DeserializeRtMsg(m)
	attrs, err := nl.ParseRouteAttr(m[msg.Len():])
	if err != nil {
		return Rule{}, err
	}
	r := Rule{Family: int(msg.Family), Action: int(msg.Type), SrcLen: int(msg.Src_len), Table: int(msg.Table)}
	for _, a := range attrs {
		switch a.Attr.Type {
		case nl.FRA_SRC:
			r.Src = net.IP(a.Value)
		case nl.FRA_PRIORITY:
			v, err := u32(a.Value)
			if err != nil {
				return r, err
			}
			r.Priority = v
		case nl.FRA_TABLE:
			v, err := u32(a.Value)
			if err != nil {
				return r, err
			}
			r.Table = int(v)
		}
	}
	return r, nil
}
