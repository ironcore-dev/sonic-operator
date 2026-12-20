// SPDX-License-Identifier: Apache-2.0

// Package nativeprogtest has fakes of systemd's D-Bus API and of the kernel
// for tests of code that answers commands through nativeprog.
package nativeprogtest

import (
	"context"
	"fmt"
	"maps"
	"net"
	"os"
	pathpkg "path"
	"slices"
	"strings"
	"sync"

	"github.com/godbus/dbus/v5"
	"github.com/vishvananda/netlink"
	"golang.org/x/sys/unix"

	"github.com/kubermatic-labs/sonic-operator/internal/agent/nativeprog"
)

// Systemd answers the systemd D-Bus calls nativeprog makes.
type Systemd struct {
	mu sync.Mutex
	// Units holds the properties of each unit, of every interface.
	Units map[string]map[string]dbus.Variant
	// FileStates holds what GetUnitFileState returns.
	FileStates map[string]string
	// JobResult is the result of every job; empty is "done".
	JobResult string
	// Fail makes a method fail.
	Fail map[string]error
	// Calls records "Method arg..." of every call but Subscribe and
	// StartTransientUnit.
	Calls []string
	// Host runs the program of a transient unit (StartTransientUnit). It
	// gets the unit's properties and its stdin, and returns its stdout, its
	// exit status and the service result ("" is success, or exit-code
	// when status is not 0; "hang" never ends the unit). Nil: every
	// transient unit fails to start.
	Host func(unit string, props map[string]dbus.Variant, stdin []byte) (stdout []byte, status int, result string)
	// HostRoot maps a host path of a transient unit's files to this
	// process's path. Nil: the same path.
	HostRoot func(string) string
	// Transient records the units StartTransientUnit started, with their
	// properties.
	Transient []TransientUnit
	// Running are host units systemd still runs (ListUnitsByPatterns); a
	// test removes them to end them.
	Running []string
	signals chan<- *dbus.Signal
	jobs    uint32
}

// TransientUnit is a unit StartTransientUnit started.
type TransientUnit struct {
	Name  string
	Props map[string]dbus.Variant
}

// Started returns the transient units started so far.
func (s *Systemd) Started() []TransientUnit {
	s.mu.Lock()
	defer s.mu.Unlock()
	return slices.Clone(s.Transient)
}

// SetRunning replaces the host units systemd still runs.
func (s *Systemd) SetRunning(units ...string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.Running = units
}

// Env returns an Env whose bus is s.
func (s *Systemd) Env(env nativeprog.Env) nativeprog.Env {
	env.Bus = func(context.Context) (nativeprog.Bus, func(), error) { return s, func() {}, nil }
	return env
}

// Recorded returns the calls so far.
func (s *Systemd) Recorded() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return slices.Clone(s.Calls)
}

func (s *Systemd) AddMatchSignalContext(context.Context, ...dbus.MatchOption) error { return nil }
func (s *Systemd) Signal(ch chan<- *dbus.Signal)                                    { s.signals = ch }
func (s *Systemd) Object(dest string, path dbus.ObjectPath) dbus.BusObject {
	return &object{s: s, dest: dest, path: path}
}

func (s *Systemd) unitAt(path dbus.ObjectPath) (string, bool) {
	for name := range s.Units {
		if nativeprog.UnitPath(name) == path {
			return name, true
		}
	}
	return "", false
}

type object struct {
	dbus.BusObject
	s    *Systemd
	dest string
	path dbus.ObjectPath
}

func (o *object) CallWithContext(_ context.Context, method string, _ dbus.Flags, args ...any) *dbus.Call {
	s := o.s
	s.mu.Lock()
	defer s.mu.Unlock()
	short := method[strings.LastIndex(method, ".")+1:]
	if short != "Subscribe" && short != "StartTransientUnit" {
		s.Calls = append(s.Calls, strings.TrimSpace(strings.TrimSuffix(fmt.Sprintln(append([]any{short}, args...)...), "\n")))
	}
	if err := s.Fail[short]; err != nil {
		return &dbus.Call{Err: err}
	}
	if o.dest != "org.freedesktop.systemd1" {
		return &dbus.Call{Err: fmt.Errorf("destination %s", o.dest)}
	}
	switch short {
	case "Subscribe", "Reload":
		return &dbus.Call{}
	case "RestartUnit", "StartUnit", "StopUnit":
		s.jobs++
		job := dbus.ObjectPath(fmt.Sprintf("/org/freedesktop/systemd1/job/%d", s.jobs))
		result := s.JobResult
		if result == "" {
			result = "done"
		}
		if s.signals != nil {
			s.signals <- &dbus.Signal{Name: "org.freedesktop.systemd1.Manager.JobRemoved", Body: []any{s.jobs, job, args[0], result}}
		}
		return &dbus.Call{Body: []any{job}}
	case "GetUnitFileState":
		state, ok := s.FileStates[args[0].(string)]
		if !ok {
			return &dbus.Call{Err: dbus.Error{Name: "org.freedesktop.systemd1.NoSuchUnit"}}
		}
		return &dbus.Call{Body: []any{state}}
	case "StartTransientUnit":
		return s.startTransient(args)
	case "ListUnitsByPatterns":
		patterns := args[1].([]string)
		var units [][]any
		for _, name := range s.Running {
			for _, p := range patterns {
				if ok, _ := pathpkg.Match(p, name); ok && strings.Contains(p, "*") && !strings.HasPrefix(p, "*") {
					units = append(units, []any{name, "", "loaded", "active", "running", "", nativeprog.UnitPath(name), uint32(0), "", dbus.ObjectPath("/")})
				}
			}
		}
		for _, name := range slices.Sorted(maps.Keys(s.Units)) {
			for _, p := range patterns {
				if p == "*.service" && strings.HasSuffix(name, ".service") || p == name {
					units = append(units, []any{name, "", "loaded", "active", "running", "", nativeprog.UnitPath(name), uint32(0), "", dbus.ObjectPath("/")})
				}
			}
		}
		return &dbus.Call{Body: []any{units}}
	case "GetAll":
		unit, ok := s.unitAt(o.path)
		if !ok {
			return &dbus.Call{Err: dbus.Error{Name: "org.freedesktop.systemd1.NoSuchUnit"}}
		}
		if args[0] != "org.freedesktop.systemd1.Unit" {
			return &dbus.Call{Body: []any{map[string]dbus.Variant{}}}
		}
		return &dbus.Call{Body: []any{s.Units[unit]}}
	case "Get":
		unit, ok := s.unitAt(o.path)
		if !ok {
			return &dbus.Call{Err: dbus.Error{Name: "org.freedesktop.systemd1.NoSuchUnit"}}
		}
		v, ok := s.Units[unit][args[1].(string)]
		if !ok {
			return &dbus.Call{Err: dbus.Error{Name: "org.freedesktop.DBus.Error.UnknownProperty"}}
		}
		return &dbus.Call{Body: []any{v}}
	}
	return &dbus.Call{Err: fmt.Errorf("unexpected method %s", method)}
}

func (s *Systemd) hostPath(p string) string {
	if s.HostRoot != nil {
		return s.HostRoot(p)
	}
	return p
}

// startTransient runs the unit's program through Host, writes its stdout
// to the unit's StandardOutputFile and sends the signals systemd sends: the
// service's PropertiesChanged and then JobRemoved.
func (s *Systemd) startTransient(args []any) *dbus.Call {
	name, _ := args[0].(string)
	props, ok := nativeprog.UnitProperties(args[2])
	if !ok || s.Host == nil {
		return &dbus.Call{Err: dbus.Error{Name: "org.freedesktop.systemd1.UnitExists"}}
	}
	s.Transient = append(s.Transient, TransientUnit{Name: name, Props: props})
	str := func(key string) string { v, _ := props[key].Value().(string); return v }
	stdin, err := os.ReadFile(s.hostPath(str("StandardInputFile")))
	if err != nil {
		return &dbus.Call{Err: err}
	}
	s.mu.Unlock()
	stdout, status, result := s.Host(name, props, stdin)
	s.mu.Lock()
	if err := os.WriteFile(s.hostPath(str("StandardOutputFile")), stdout, 0o600); err != nil {
		return &dbus.Call{Err: err}
	}
	s.jobs++
	job := dbus.ObjectPath(fmt.Sprintf("/org/freedesktop/systemd1/job/%d", s.jobs))
	if result == "hang" {
		// The unit never ends.
		return &dbus.Call{Body: []any{job}}
	}
	if result == "" {
		result = "success"
		if status != 0 {
			result = "exit-code"
		}
	}
	jobResult := "done"
	if result != "success" {
		jobResult = "failed"
	}
	if s.signals != nil {
		s.signals <- &dbus.Signal{Name: "org.freedesktop.DBus.Properties.PropertiesChanged", Path: nativeprog.UnitPath(name), Body: []any{"org.freedesktop.systemd1.Service", map[string]dbus.Variant{
			"Result": dbus.MakeVariant(result), "ExecMainStatus": dbus.MakeVariant(int32(status)), "ExecMainCode": dbus.MakeVariant(int32(1)),
		}, []string{}}}
		s.signals <- &dbus.Signal{Name: "org.freedesktop.systemd1.Manager.JobRemoved", Body: []any{s.jobs, job, name, jobResult}}
	}
	return &dbus.Call{Body: []any{job}}
}

// Exec is one entry of an Exec* property.
func Exec(path string, argv ...string) []any {
	return []any{path, argv, false, uint64(0), uint64(0), uint64(0), uint64(0), uint32(0), int32(0), int32(0)}
}

// Variant makes a property value of D-Bus type sig.
func Variant(sig string, v any) dbus.Variant {
	return dbus.MakeVariantWithSignature(v, dbus.ParseSignatureMust(sig))
}

// Kernel answers nativeprog's netlink reads.
type Kernel struct {
	Links     []netlink.Link
	Addrs     map[string][]netlink.Addr
	RouteList []nativeprog.Route
	RuleList  []nativeprog.Rule
}

func (k *Kernel) LinkList() ([]netlink.Link, error) { return k.Links, nil }
func (k *Kernel) LinkByName(name string) (netlink.Link, error) {
	for _, l := range k.Links {
		if l.Attrs().Name == name {
			return l, nil
		}
	}
	return nil, netlink.LinkNotFoundError{}
}
func (k *Kernel) AddrList(link netlink.Link, family int) ([]netlink.Addr, error) {
	var out []netlink.Addr
	for _, a := range k.Addrs[link.Attrs().Name] {
		v4 := a.IP.To4() != nil
		if family == netlink.FAMILY_ALL || v4 == (family == netlink.FAMILY_V4) {
			out = append(out, a)
		}
	}
	return out, nil
}
func (k *Kernel) Routes(family int) ([]nativeprog.Route, error) {
	var out []nativeprog.Route
	for _, r := range k.RouteList {
		if r.Family == family {
			out = append(out, r)
		}
	}
	return out, nil
}
func (k *Kernel) Rules(family int) ([]nativeprog.Rule, error) {
	var out []nativeprog.Rule
	for _, r := range k.RuleList {
		if r.Family == family {
			out = append(out, r)
		}
	}
	return out, nil
}

// RecoveryUnits is the recovery service and timer as installed, with an
// active timer.
func RecoveryUnits() *Systemd {
	v := Variant
	return &Systemd{Units: map[string]map[string]dbus.Variant{
		"sonic-operator-host-recovery.service": {
			"Id": v("s", "sonic-operator-host-recovery.service"), "FragmentPath": v("s", "/etc/systemd/system/sonic-operator-host-recovery.service"),
			"DropInPaths": v("as", []string{}), "NeedDaemonReload": v("b", false), "Type": v("s", "oneshot"), "User": v("s", "root"),
			"UMask": v("u", uint32(0o077)), "TimeoutStartUSec": v("t", uint64(45e6)), "RequiresMountsFor": v("as", []string{"/host"}),
			"ExecStart":    v("a(sasbttttuii)", [][]any{Exec("/usr/local/sbin/sonic-operator-host-recovery", "/usr/local/sbin/sonic-operator-host-recovery")}),
			"ExecStartPre": v("a(sasbttttuii)", [][]any{}),
			"After":        v("as", []string{"database.service", "basic.target"}),
			"ActiveState":  v("s", "inactive"), "InvocationID": v("ay", []byte{0xab, 0xcd}),
			"EnvironmentFiles": v("a(sb)", [][]any{{"/etc/default/x", true}}),
		},
		"sonic-operator-host-recovery.timer": {
			"Id": v("s", "sonic-operator-host-recovery.timer"), "Unit": v("s", "sonic-operator-host-recovery.service"),
			"FragmentPath": v("s", "/etc/systemd/system/sonic-operator-host-recovery.timer"), "DropInPaths": v("as", []string{}), "NeedDaemonReload": v("b", false),
			"AccuracyUSec": v("t", uint64(1e6)), "TimersCalendar": v("a(sst)", [][]any{}),
			"TimersMonotonic": v("a(stt)", [][]any{{"OnBootUSec", uint64(1e6), uint64(0)}, {"OnUnitActiveUSec", uint64(5e6), uint64(65e6)}}),
			"ActiveState":     v("s", "active"),
		},
	}, FileStates: map[string]string{"sonic-operator-host-recovery.timer": "enabled", "sonic-operator-host-recovery.service": "static", "other.service": "disabled"}}
}

// ManagementKernel is eth0 with 192.0.2.10/24, its management route, rule and
// default route in table default, and routes of other kinds.
func ManagementKernel() *Kernel {
	mac, _ := net.ParseMAC("52:54:00:12:34:56")
	eth0 := &netlink.Device{LinkAttrs: netlink.LinkAttrs{Index: 2, Name: "eth0", MTU: 1500, HardwareAddr: mac, RawFlags: unix.IFF_UP | unix.IFF_BROADCAST | unix.IFF_RUNNING | unix.IFF_MULTICAST | unix.IFF_LOWER_UP, OperState: netlink.OperUp}}
	lo := &netlink.Device{LinkAttrs: netlink.LinkAttrs{Index: 1, Name: "lo", MTU: 65536, RawFlags: unix.IFF_UP | unix.IFF_LOOPBACK | unix.IFF_RUNNING | unix.IFF_LOWER_UP}}
	addr := func(p string, scope int) netlink.Addr {
		ip, n, _ := net.ParseCIDR(p)
		n.IP = ip
		return netlink.Addr{IPNet: n, Scope: scope, Flags: unix.IFA_F_PERMANENT, ValidLft: -1, PreferedLft: -1, Label: "eth0"}
	}
	ip := func(s string) net.IP { return net.ParseIP(s).To4() }
	return &Kernel{
		Links: []netlink.Link{lo, eth0},
		Addrs: map[string][]netlink.Addr{"eth0": {addr("192.0.2.10/24", 0), addr("fe80::1/64", unix.RT_SCOPE_LINK)}},
		RouteList: []nativeprog.Route{
			{Family: unix.AF_INET, Table: unix.RT_TABLE_DEFAULT, Type: unix.RTN_UNICAST, Protocol: unix.RTPROT_BOOT, DstLen: 0, Gateway: ip("192.0.2.254"), OIF: 2, Metric: 201, HasMetric: true},
			{Family: unix.AF_INET, Table: unix.RT_TABLE_DEFAULT, Type: unix.RTN_UNICAST, Protocol: unix.RTPROT_BOOT, Scope: unix.RT_SCOPE_LINK, DstLen: 24, Dst: ip("192.0.2.0"), OIF: 2},
			{Family: unix.AF_INET, Table: unix.RT_TABLE_MAIN, Type: unix.RTN_UNICAST, Protocol: unix.RTPROT_KERNEL, Scope: unix.RT_SCOPE_LINK, DstLen: 24, Dst: ip("192.0.2.0"), OIF: 2, PrefSrc: ip("192.0.2.10")},
			{Family: unix.AF_INET, Table: unix.RT_TABLE_LOCAL, Type: unix.RTN_LOCAL, Protocol: unix.RTPROT_KERNEL, Scope: unix.RT_SCOPE_HOST, DstLen: 32, Dst: ip("192.0.2.10"), OIF: 2},
			{Family: unix.AF_INET, Table: unix.RT_TABLE_MAIN, Type: unix.RTN_UNICAST, Protocol: 186, DstLen: 8, Dst: ip("10.0.0.0"), Nexthops: []nativeprog.Nexthop{{Gateway: ip("192.0.2.1"), OIF: 2, Weight: 1}}},
			{Family: unix.AF_INET, Table: unix.RT_TABLE_MAIN, Type: unix.RTN_UNICAST, Protocol: unix.RTPROT_STATIC, DstLen: 16, Dst: ip("10.1.0.0"), OIF: 2, Encap: 2},
			{Family: unix.AF_INET, Table: unix.RT_TABLE_MAIN, Flags: unix.RTM_F_CLONED, DstLen: 32, Dst: ip("10.2.0.1"), OIF: 2},
			{Family: unix.AF_INET6, Table: unix.RT_TABLE_MAIN, Type: unix.RTN_UNICAST, Protocol: unix.RTPROT_KERNEL, DstLen: 64, Dst: net.ParseIP("fe80::"), OIF: 2, Metric: 256, HasMetric: true},
		},
		RuleList: []nativeprog.Rule{
			{Family: unix.AF_INET, Action: 1, Table: unix.RT_TABLE_LOCAL},
			{Family: unix.AF_INET, Action: 1, Priority: 32765, SrcLen: 32, Src: ip("192.0.2.10"), Table: unix.RT_TABLE_DEFAULT},
			{Family: unix.AF_INET, Action: 1, Priority: 32766, SrcLen: 24, Src: ip("192.0.2.0"), Table: 1000},
			{Family: unix.AF_INET6, Action: 1, Priority: 32766, Table: unix.RT_TABLE_MAIN},
		},
	}
}
