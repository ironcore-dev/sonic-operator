// SPDX-License-Identifier: Apache-2.0

package nativeprog

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/netip"
	"strconv"
	"strings"

	"github.com/vishvananda/netlink"
	"golang.org/x/sys/unix"
)

// iproute2's words for every table and for the default route and table.
const (
	tableAll    = "all"
	nameDefault = "default"
)

// The JSON below is what iproute2 (5.x and 6.x) prints for `ip -j ...
// show` without -d: the fields the agent reads, with iproute2's names,
// forms and omissions (no "dev" under a dev filter, no "table" for main or
// under a table filter, no "protocol" for boot, no "type" for unicast).

type ipShow struct {
	object string // address, route, rule
	family int    // netlink.FAMILY_*
	dev    string
	table  int // 0: all
	exact  string
}

func parseIP(args []string) (runFunc, bool) {
	var s ipShow
	s.family = netlink.FAMILY_ALL
	s.table = unix.RT_TABLE_MAIN
	jsonOut := false
	i := 0
	for ; i < len(args) && strings.HasPrefix(args[i], "-"); i++ {
		switch args[i] {
		case "-j", "-json":
			jsonOut = true
		case "-4":
			s.family = netlink.FAMILY_V4
		case "-6":
			s.family = netlink.FAMILY_V6
		default:
			return nil, false
		}
	}
	if !jsonOut || len(args) < i+2 || args[i+1] != "show" {
		return nil, false
	}
	s.object = args[i]
	opts, rest, ok := splitOptions(args[i+2:], "dev", "table", "exact")
	if !ok || len(rest) != 0 {
		return nil, false
	}
	for _, values := range opts {
		if len(values) != 1 {
			return nil, false
		}
	}
	switch s.object {
	case "address":
		if len(opts["table"]) > 0 || len(opts["exact"]) > 0 {
			return nil, false
		}
	case "rule":
		if len(opts) != 0 || s.family == netlink.FAMILY_ALL {
			return nil, false
		}
	case "route":
		if s.family == netlink.FAMILY_ALL {
			return nil, false
		}
		if t, ok := opts["table"]; ok {
			table, ok := tableID(t[0])
			if !ok {
				return nil, false
			}
			s.table = table
		}
		if e, ok := opts["exact"]; ok {
			s.exact = e[0]
		}
	default:
		return nil, false
	}
	if d, ok := opts["dev"]; ok {
		s.dev = d[0]
	}
	return s.run, true
}

func tableID(name string) (int, bool) {
	switch name {
	case tableAll:
		return 0, true
	case nameDefault:
		return unix.RT_TABLE_DEFAULT, true
	case "main":
		return unix.RT_TABLE_MAIN, true
	case "local":
		return unix.RT_TABLE_LOCAL, true
	}
	n, err := strconv.ParseUint(name, 10, 32)
	return int(n), err == nil && n > 0
}

func (s ipShow) run(_ context.Context, env Env, w io.Writer) error {
	var out any
	var err error
	switch s.object {
	case "address":
		out, err = addressJSON(env.Kernel, s.family, s.dev)
	case "rule":
		out, err = ruleJSON(env.Kernel, s.family)
	case "route":
		out, err = routeJSON(env.Kernel, s)
	}
	if err != nil {
		return err
	}
	data, err := json.Marshal(out)
	if err != nil {
		return err
	}
	_, err = w.Write(append(data, '\n'))
	return err
}

// iproute2's names of routing tables, protocols, scopes and route types
// without /etc/iproute2 (the agent image has none). A switch with its own
// names there prints them instead of a number; the agent accepts neither
// for anything but the built-in ones, so the comparisons do not change.

func tableName(id int) string {
	switch id {
	case unix.RT_TABLE_DEFAULT:
		return nameDefault
	case unix.RT_TABLE_MAIN:
		return "main"
	case unix.RT_TABLE_LOCAL:
		return "local"
	}
	return strconv.Itoa(id)
}

var protocolNames = map[int]string{0: "unspec", 1: "redirect", 2: "kernel", 3: "boot", 4: "static", 8: "gated", 9: "ra", 10: "mrt", 11: "zebra", 12: "bird", 13: "dnrouted", 14: "xorp", 15: "ntk", 16: "dhcp", 18: "keepalived", 42: "babel", 99: "openr", 186: "bgp", 187: "isis", 188: "ospf", 189: "rip", 192: "eigrp"}

func protocolName(p int) string {
	if s, ok := protocolNames[p]; ok {
		return s
	}
	return strconv.Itoa(p)
}

func scopeName(s int) string {
	switch s {
	case unix.RT_SCOPE_UNIVERSE:
		return "global"
	case unix.RT_SCOPE_SITE:
		return "site"
	case unix.RT_SCOPE_LINK:
		return "link"
	case unix.RT_SCOPE_HOST:
		return "host"
	case unix.RT_SCOPE_NOWHERE:
		return "nowhere"
	}
	return strconv.Itoa(s)
}

var routeTypeNames = []string{"none", "unicast", "local", "broadcast", "anycast", "multicast", "blackhole", "unreachable", "prohibit", "throw", "nat", "xresolve"}

func routeTypeName(t int) string {
	if t >= 0 && t < len(routeTypeNames) {
		return routeTypeNames[t]
	}
	return strconv.Itoa(t)
}

func familyName(f int) string {
	if f == netlink.FAMILY_V6 {
		return "inet6"
	}
	return "inet"
}

func hostLen(family int) int {
	if family == netlink.FAMILY_V6 {
		return 128
	}
	return 32
}

// linkFlags are iproute2's print_link_flags.
func linkFlags(raw uint32) []string {
	out := []string{}
	if raw&unix.IFF_UP != 0 && raw&unix.IFF_RUNNING == 0 {
		out = append(out, "NO-CARRIER")
	}
	raw &^= unix.IFF_RUNNING
	for _, f := range []struct {
		bit  uint32
		name string
	}{
		{unix.IFF_LOOPBACK, "LOOPBACK"}, {unix.IFF_BROADCAST, "BROADCAST"}, {unix.IFF_POINTOPOINT, "POINTOPOINT"},
		{unix.IFF_MULTICAST, "MULTICAST"}, {unix.IFF_NOARP, "NOARP"}, {unix.IFF_ALLMULTI, "ALLMULTI"},
		{unix.IFF_PROMISC, "PROMISC"}, {unix.IFF_MASTER, "MASTER"}, {unix.IFF_SLAVE, "SLAVE"},
		{unix.IFF_DEBUG, "DEBUG"}, {unix.IFF_DYNAMIC, "DYNAMIC"}, {unix.IFF_AUTOMEDIA, "AUTOMEDIA"},
		{unix.IFF_PORTSEL, "PORTSEL"}, {unix.IFF_NOTRAILERS, "NOTRAILERS"}, {unix.IFF_UP, "UP"},
		{unix.IFF_LOWER_UP, "LOWER_UP"}, {unix.IFF_DORMANT, "DORMANT"}, {unix.IFF_ECHO, "ECHO"},
	} {
		if raw&f.bit != 0 {
			raw &^= f.bit
			out = append(out, f.name)
		}
	}
	if raw != 0 {
		out = append(out, strconv.FormatUint(uint64(raw), 16))
	}
	return out
}

var operStates = []string{"UNKNOWN", "NOTPRESENT", "DOWN", "LOWERLAYERDOWN", "TESTING", "DORMANT", "UP"}

type addrInfo struct {
	Family            string `json:"family"`
	Local             string `json:"local"`
	Address           string `json:"address,omitempty"`
	PrefixLen         int    `json:"prefixlen"`
	Broadcast         string `json:"broadcast,omitempty"`
	Scope             string `json:"scope"`
	Secondary         bool   `json:"secondary,omitempty"`
	Dynamic           bool   `json:"dynamic,omitempty"`
	Deprecated        bool   `json:"deprecated,omitempty"`
	Tentative         bool   `json:"tentative,omitempty"`
	DADFailed         bool   `json:"dadfailed,omitempty"`
	NoPrefixRoute     bool   `json:"noprefixroute,omitempty"`
	Label             string `json:"label,omitempty"`
	ValidLifeTime     uint32 `json:"valid_life_time"`
	PreferredLifeTime uint32 `json:"preferred_life_time"`
}

type linkAddresses struct {
	IfIndex   int        `json:"ifindex"`
	IfName    string     `json:"ifname"`
	Flags     []string   `json:"flags"`
	MTU       int        `json:"mtu"`
	OperState string     `json:"operstate"`
	TxQLen    int        `json:"txqlen"`
	LinkType  string     `json:"link_type"`
	Address   string     `json:"address,omitempty"`
	AddrInfo  []addrInfo `json:"addr_info"`
}

func addressJSON(k Kernel, family int, dev string) ([]linkAddresses, error) {
	var links []netlink.Link
	if dev != "" {
		link, err := k.LinkByName(dev)
		if err != nil {
			return nil, fmt.Errorf("device %s: %w", dev, err)
		}
		links = []netlink.Link{link}
	} else {
		all, err := k.LinkList()
		if err != nil {
			return nil, fmt.Errorf("links: %w", err)
		}
		links = all
	}
	out := make([]linkAddresses, 0, len(links))
	for _, link := range links {
		a := link.Attrs()
		if a == nil {
			return nil, fmt.Errorf("link without attributes")
		}
		row := linkAddresses{IfIndex: a.Index, IfName: a.Name, Flags: linkFlags(a.RawFlags), MTU: a.MTU, TxQLen: a.TxQLen, LinkType: linkType(a), AddrInfo: []addrInfo{}}
		if int(a.OperState) < len(operStates) {
			row.OperState = operStates[a.OperState]
		}
		if len(a.HardwareAddr) > 0 {
			row.Address = a.HardwareAddr.String()
		}
		addrs, err := k.AddrList(link, family)
		if err != nil {
			return nil, fmt.Errorf("addresses of %s: %w", a.Name, err)
		}
		for _, addr := range addrs {
			info, err := addressInfo(addr)
			if err != nil {
				return nil, err
			}
			row.AddrInfo = append(row.AddrInfo, info)
		}
		out = append(out, row)
	}
	return out, nil
}

func linkType(a *netlink.LinkAttrs) string {
	switch {
	case a.RawFlags&unix.IFF_LOOPBACK != 0:
		return "loopback"
	case len(a.HardwareAddr) == 6:
		return "ether"
	}
	return "none"
}

func addressInfo(addr netlink.Addr) (addrInfo, error) {
	if addr.IPNet == nil {
		return addrInfo{}, fmt.Errorf("address without prefix")
	}
	ones, _ := addr.Mask.Size()
	family := netlink.FAMILY_V6
	if addr.IP.To4() != nil {
		family = netlink.FAMILY_V4
	}
	info := addrInfo{
		Family: familyName(family), Local: addr.IP.String(), PrefixLen: ones, Scope: scopeName(addr.Scope),
		Secondary:  addr.Flags&unix.IFA_F_SECONDARY != 0,
		Dynamic:    addr.Flags&unix.IFA_F_PERMANENT == 0,
		Deprecated: addr.Flags&unix.IFA_F_DEPRECATED != 0, Tentative: addr.Flags&unix.IFA_F_TENTATIVE != 0,
		DADFailed: addr.Flags&unix.IFA_F_DADFAILED != 0, NoPrefixRoute: addr.Flags&unix.IFA_F_NOPREFIXROUTE != 0,
		ValidLifeTime: uint32(addr.ValidLft), PreferredLifeTime: uint32(addr.PreferedLft),
	}
	if addr.Peer != nil {
		info.Address = addr.Peer.IP.String()
	}
	if addr.Broadcast != nil {
		info.Broadcast = addr.Broadcast.String()
	}
	if family == netlink.FAMILY_V4 {
		info.Label = addr.Label
	}
	return info, nil
}

type ruleRow struct {
	Priority uint32 `json:"priority"`
	Src      string `json:"src"`
	SrcLen   *int   `json:"srclen,omitempty"`
	Table    string `json:"table,omitempty"`
	Action   string `json:"action,omitempty"`
}

func ruleJSON(k Kernel, family int) ([]ruleRow, error) {
	rules, err := k.Rules(family)
	if err != nil {
		return nil, err
	}
	out := make([]ruleRow, 0, len(rules))
	for _, r := range rules {
		if r.Family != family {
			continue
		}
		row := ruleRow{Priority: r.Priority}
		switch {
		case r.Src != nil:
			row.Src = r.Src.String()
			if r.SrcLen != hostLen(family) {
				n := r.SrcLen
				row.SrcLen = &n
			}
		case r.SrcLen != 0:
			n := r.SrcLen
			row.Src, row.SrcLen = "0", &n
		default:
			row.Src = tableAll
		}
		if r.Table != 0 {
			row.Table = tableName(r.Table)
		}
		// FR_ACT_TO_TBL prints only the table; the others name the action.
		switch r.Action {
		case 1:
		case 2:
			row.Action = "goto"
		case 3:
			row.Action = "nop"
		case 6:
			row.Action = "blackhole"
		case 7:
			row.Action = "unreachable"
		case 8:
			row.Action = "prohibit"
		default:
			row.Action = strconv.Itoa(r.Action)
		}
		out = append(out, row)
	}
	return out, nil
}

type nexthopRow struct {
	Gateway string   `json:"gateway,omitempty"`
	Dev     string   `json:"dev,omitempty"`
	Weight  int      `json:"weight"`
	Flags   []string `json:"flags"`
}

type routeRow struct {
	Type     string       `json:"type,omitempty"`
	Dst      string       `json:"dst"`
	Gateway  string       `json:"gateway,omitempty"`
	Via      string       `json:"via,omitempty"`
	Dev      string       `json:"dev,omitempty"`
	Table    string       `json:"table,omitempty"`
	Protocol string       `json:"protocol,omitempty"`
	Scope    string       `json:"scope,omitempty"`
	PrefSrc  string       `json:"prefsrc,omitempty"`
	Metric   *uint32      `json:"metric,omitempty"`
	Encap    string       `json:"encap,omitempty"`
	Flags    []string     `json:"flags"`
	Nexthops []nexthopRow `json:"nexthops,omitempty"`
}

func routeFlags(flags int) []string {
	out := []string{}
	for _, f := range []struct {
		bit  int
		name string
	}{{unix.RTNH_F_DEAD, "dead"}, {unix.RTNH_F_ONLINK, "onlink"}, {unix.RTNH_F_PERVASIVE, "pervasive"}, {unix.RTNH_F_OFFLOAD, "offload"}, {unix.RTNH_F_TRAP, "trap"}, {unix.RTM_F_NOTIFY, "notify"}, {unix.RTNH_F_LINKDOWN, "linkdown"}, {unix.RTNH_F_UNRESOLVED, "unresolved"}} {
		if flags&f.bit != 0 {
			out = append(out, f.name)
		}
	}
	return out
}

// exactPrefix is the prefix of `exact P` for family.
func exactPrefix(p string, family int) (netip.Prefix, bool) {
	if p == nameDefault || p == tableAll {
		if family == netlink.FAMILY_V6 {
			return netip.PrefixFrom(netip.IPv6Unspecified(), 0), true
		}
		return netip.PrefixFrom(netip.IPv4Unspecified(), 0), true
	}
	if prefix, err := netip.ParsePrefix(p); err == nil {
		return prefix.Masked(), prefix.Addr().Is6() == (family == netlink.FAMILY_V6)
	}
	a, err := netip.ParseAddr(p)
	if err != nil || a.Is6() != (family == netlink.FAMILY_V6) {
		return netip.Prefix{}, false
	}
	return netip.PrefixFrom(a, a.BitLen()), true
}

//nolint:gocyclo // One check per iproute2 filter and field.
func routeJSON(k Kernel, s ipShow) ([]routeRow, error) {
	var exact netip.Prefix
	if s.exact != "" {
		p, ok := exactPrefix(s.exact, s.family)
		if !ok {
			return nil, fmt.Errorf("invalid prefix %q", s.exact)
		}
		exact = p
	}
	oif := 0
	if s.dev != "" {
		link, err := k.LinkByName(s.dev)
		if err != nil || link.Attrs() == nil {
			return nil, fmt.Errorf("device %s: %w", s.dev, err)
		}
		oif = link.Attrs().Index
	}
	routes, err := k.Routes(s.family)
	if err != nil {
		return nil, err
	}
	names := map[int]string{}
	if links, err := k.LinkList(); err == nil {
		for _, l := range links {
			if a := l.Attrs(); a != nil {
				names[a.Index] = a.Name
			}
		}
	} else {
		return nil, fmt.Errorf("links: %w", err)
	}
	dev := func(index int) string {
		if name, ok := names[index]; ok {
			return name
		}
		return "if" + strconv.Itoa(index)
	}
	out := []routeRow{}
	for _, r := range routes {
		if r.Family != s.family || r.Flags&unix.RTM_F_CLONED != 0 {
			continue
		}
		if s.table != 0 && r.Table != s.table {
			continue
		}
		if oif != 0 && r.OIF != oif {
			continue
		}
		dst := netip.Prefix{}
		if r.Dst != nil {
			a, ok := netip.AddrFromSlice(r.Dst)
			if !ok {
				return nil, fmt.Errorf("invalid route destination")
			}
			dst = netip.PrefixFrom(a.Unmap(), r.DstLen)
		}
		if s.exact != "" {
			if r.DstLen != exact.Bits() {
				continue
			}
			addr := exact.Addr()
			if r.Dst != nil {
				addr = dst.Masked().Addr()
			} else if !exact.Addr().IsUnspecified() {
				continue
			}
			if addr != exact.Addr() {
				continue
			}
		}
		row := routeRow{Flags: routeFlags(r.Flags)}
		if r.Type != unix.RTN_UNICAST {
			row.Type = routeTypeName(r.Type)
		}
		switch {
		case r.Dst != nil && r.DstLen != hostLen(s.family):
			row.Dst = dst.Addr().String() + "/" + strconv.Itoa(r.DstLen)
		case r.Dst != nil:
			row.Dst = dst.Addr().String()
		case r.DstLen != 0:
			row.Dst = "0/" + strconv.Itoa(r.DstLen)
		default:
			row.Dst = nameDefault
		}
		if r.Gateway != nil {
			row.Gateway = r.Gateway.String()
		}
		if r.Via != nil {
			row.Via = r.Via.String()
		}
		if r.OIF != 0 && oif == 0 {
			row.Dev = dev(r.OIF)
		}
		if r.Table != unix.RT_TABLE_MAIN && s.table == 0 {
			row.Table = tableName(r.Table)
		}
		if r.Protocol != unix.RTPROT_BOOT {
			row.Protocol = protocolName(r.Protocol)
		}
		if r.Scope != unix.RT_SCOPE_UNIVERSE {
			row.Scope = scopeName(r.Scope)
		}
		if r.PrefSrc != nil {
			row.PrefSrc = r.PrefSrc.String()
		}
		if r.HasMetric {
			m := r.Metric
			row.Metric = &m
		}
		if r.Encap != 0 {
			row.Encap = encapName(r.Encap)
		}
		for _, h := range r.Nexthops {
			hop := nexthopRow{Weight: h.Weight, Flags: routeFlags(h.Flags)}
			if h.Gateway != nil {
				hop.Gateway = h.Gateway.String()
			}
			if h.OIF != 0 {
				hop.Dev = dev(h.OIF)
			}
			row.Nexthops = append(row.Nexthops, hop)
		}
		out = append(out, row)
	}
	return out, nil
}

func encapName(t int) string {
	names := map[int]string{1: "mpls", 2: "ip", 3: "ila", 4: "ip6", 5: "seg6", 6: "bpf", 7: "seg6local", 8: "rpl", 9: "ioam6", 10: "xfrm"}
	if s, ok := names[t]; ok {
		return s
	}
	return "unknown"
}
