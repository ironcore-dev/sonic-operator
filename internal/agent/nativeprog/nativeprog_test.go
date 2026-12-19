// SPDX-License-Identifier: Apache-2.0

package nativeprog_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net"
	"net/netip"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/godbus/dbus/v5"
	"github.com/vishvananda/netlink/nl"
	"golang.org/x/sys/unix"

	"github.com/kubermatic-labs/sonic-operator/internal/agent/nativeprog"
	"github.com/kubermatic-labs/sonic-operator/internal/agent/nativeprog/nativeprogtest"
)

func run(t *testing.T, ctx context.Context, args ...string) (string, error) {
	t.Helper()
	var out bytes.Buffer
	handled, err := nativeprog.Run(ctx, args, &out)
	if !handled {
		t.Fatalf("%v not handled", args)
	}
	return out.String(), err
}

func TestHandlesOnlyTheReadAndSystemdForms(t *testing.T) {
	for _, args := range [][]string{
		{"ip", "link", "set", "dev", "eth0", "up"},
		{"ip", "-4", "address", "replace", "192.0.2.1/24", "dev", "eth0"},
		{"ip", "-4", "route", "replace", "default", "via", "192.0.2.254", "dev", "eth0", "table", "default", "metric", "201"},
		{"ip", "-4", "rule", "add", "priority", "32765", "from", "192.0.2.1", "table", "default"},
		{"ip", "-4", "route", "del", "192.0.2.0/24", "dev", "eth0", "table", "default"},
		{"ip", "address", "show", "dev", "eth0"},
		{"systemctl", "show", "unit"},
		{"systemctl", "enable", "unit"},
		{"systemctl", "restart", "a", "b"},
		{"ping", "-c", "3", "-W", "2", "-I", "eth0", "192.0.2.1"},
		{"python3", "-c", "print(1)"},
		{"sonic-cfggen", "-d", "--print-data"},
		{"docker", "inspect", "snmp"},
		{},
	} {
		if nativeprog.Handles(args) {
			t.Errorf("%v must stay a program", args)
		}
		var out bytes.Buffer
		if handled, err := nativeprog.Run(t.Context(), args, &out); handled || err != nil || out.Len() != 0 {
			t.Errorf("%v: handled=%v err=%v", args, handled, err)
		}
	}
}

func TestFormatTimespan(t *testing.T) {
	for in, want := range map[uint64]string{
		0: "0", 45 * 1e6: "45s", 1e6: "1s", 5e6: "5s", 90 * 1e6: "1min 30s", 1500000: "1.500000s",
		3600 * 1e6: "1h", 1500: "1.500ms", 7: "7us", ^uint64(0): "infinity", 86400*1e6 + 1e6: "1d 1s",
	} {
		if got := nativeprog.FormatTimespan(in); got != want {
			t.Errorf("%d: %q, want %q", in, got, want)
		}
	}
}

func recoveryUnits() *nativeprogtest.Systemd { return nativeprogtest.RecoveryUnits() }

// The values are what systemctl prints for the same properties.
func TestSystemctlShow(t *testing.T) {
	s := recoveryUnits()
	ctx := nativeprog.WithEnv(t.Context(), s.Env(nativeprog.Env{}))
	for _, tc := range []struct {
		unit, property, want string
	}{
		{"sonic-operator-host-recovery.service", "FragmentPath", "/etc/systemd/system/sonic-operator-host-recovery.service\n"},
		{"sonic-operator-host-recovery.service", "DropInPaths", "\n"},
		{"sonic-operator-host-recovery.service", "NeedDaemonReload", "no\n"},
		{"sonic-operator-host-recovery.service", "UMask", "0077\n"},
		{"sonic-operator-host-recovery.service", "TimeoutStartUSec", "45s\n"},
		{"sonic-operator-host-recovery.service", "RequiresMountsFor", "/host\n"},
		{"sonic-operator-host-recovery.service", "After", "database.service basic.target\n"},
		{"sonic-operator-host-recovery.service", "ExecStart", "{ path=/usr/local/sbin/sonic-operator-host-recovery ; argv[]=/usr/local/sbin/sonic-operator-host-recovery ; ignore_errors=no ; start_time=[n/a] ; stop_time=[n/a] ; pid=0 ; code=(null) ; status=0/0 }\n"},
		{"sonic-operator-host-recovery.service", "ExecStartPre", ""},
		{"sonic-operator-host-recovery.service", "InvocationID", "abcd\n"},
		{"sonic-operator-host-recovery.service", "EnvironmentFiles", "/etc/default/x (ignore_errors=yes)\n"},
		{"sonic-operator-host-recovery.service", "Missing", ""},
		{"sonic-operator-host-recovery.timer", "AccuracyUSec", "1s\n"},
		{"sonic-operator-host-recovery.timer", "TimersCalendar", ""},
		{"sonic-operator-host-recovery.timer", "TimersMonotonic", "{ OnBootUSec=1s ; next_elapse=0 }\n{ OnUnitActiveUSec=5s ; next_elapse=1min 5s }\n"},
	} {
		got, err := run(t, ctx, "systemctl", "show", "--property="+tc.property, "--value", tc.unit)
		if err != nil || got != tc.want {
			t.Errorf("%s %s: %q %v, want %q", tc.unit, tc.property, got, err, tc.want)
		}
	}
	got, err := run(t, ctx, "systemctl", "show", "sonic-operator-host-recovery.timer", "-p", "ActiveState", "-p", "Unit")
	if err != nil || got != "ActiveState=active\nUnit=sonic-operator-host-recovery.service\n" {
		t.Errorf("show without --value: %q %v", got, err)
	}
	got, err = run(t, ctx, "systemctl", "show", "--all", "--type=service", "--property=Id,ExecStart,ExecStartPre,ExecStartPost", "*.service")
	if err != nil || !strings.HasPrefix(got, "Id=sonic-operator-host-recovery.service\nExecStart={ path=/usr/local/sbin/sonic-operator-host-recovery ;") || strings.Contains(got, ".timer") {
		t.Errorf("show of the loaded services: %q %v", got, err)
	}
	// A type systemctl prints in a form not reproduced fails closed.
	s.Units["x.service"] = map[string]dbus.Variant{"Id": nativeprogtest.Variant("s", "x.service"), "ExecMainStartTimestampMonotonic": nativeprogtest.Variant("a(ss)", [][]any{})}
	if _, err := run(t, ctx, "systemctl", "show", "--property=ExecMainStartTimestampMonotonic", "--value", "x.service"); !errors.Is(err, nativeprog.ErrUnsupported) {
		t.Errorf("unsupported type: %v", err)
	}
}

func TestSystemctlJobsAndStates(t *testing.T) {
	s := recoveryUnits()
	ctx := nativeprog.WithEnv(t.Context(), s.Env(nativeprog.Env{}))
	for _, args := range [][]string{{"systemctl", "restart", "bgp.service"}, {"systemctl", "stop", "snmp.service"}, {"systemctl", "start", "snmp.service"}, {"systemctl", "daemon-reload"}} {
		if out, err := run(t, ctx, args...); err != nil || out != "" {
			t.Errorf("%v: %q %v", args, out, err)
		}
	}
	if got := s.Recorded(); !slices.Equal(got, []string{"RestartUnit bgp.service replace", "StopUnit snmp.service replace", "StartUnit snmp.service replace", "Reload"}) {
		t.Errorf("calls %q", got)
	}
	s.JobResult = "failed"
	if _, err := run(t, ctx, "systemctl", "restart", "bgp.service"); err == nil {
		t.Error("a failed job is not an error")
	}
	s.Fail = map[string]error{"Reload": errors.New("access denied")}
	if _, err := run(t, ctx, "systemctl", "daemon-reload"); err == nil {
		t.Error("a failed reload is not an error")
	}
	if out, err := run(t, ctx, "systemctl", "is-active", "sonic-operator-host-recovery.timer"); err != nil || out != "active\n" {
		t.Errorf("is-active: %q %v", out, err)
	}
	if out, err := run(t, ctx, "systemctl", "is-active", "sonic-operator-host-recovery.service"); err == nil || out != "inactive\n" {
		t.Errorf("is-active of an inactive unit: %q %v", out, err)
	}
	if out, err := run(t, ctx, "systemctl", "is-enabled", "sonic-operator-host-recovery.timer"); err != nil || out != "enabled\n" {
		t.Errorf("is-enabled: %q %v", out, err)
	}
	if out, err := run(t, ctx, "systemctl", "is-enabled", "other.service"); err == nil || out != "disabled\n" {
		t.Errorf("is-enabled of a disabled unit: %q %v", out, err)
	}
}

func TestUnitPath(t *testing.T) {
	for in, want := range map[string]dbus.ObjectPath{
		"bgp.service":                        "/org/freedesktop/systemd1/unit/bgp_2eservice",
		"sonic-operator-host-recovery.timer": "/org/freedesktop/systemd1/unit/sonic_2doperator_2dhost_2drecovery_2etimer",
		"1x.service":                         "/org/freedesktop/systemd1/unit/_31x_2eservice",
	} {
		if got := nativeprog.UnitPath(in); got != want {
			t.Errorf("%s: %s", in, got)
		}
	}
}

func kernel() *nativeprogtest.Kernel { return nativeprogtest.ManagementKernel() }

func decode(t *testing.T, s string) []map[string]any {
	t.Helper()
	var v []map[string]any
	if err := json.Unmarshal([]byte(s), &v); err != nil {
		t.Fatalf("%v: %s", err, s)
	}
	return v
}

func TestIPShow(t *testing.T) {
	ctx := nativeprog.WithEnv(t.Context(), nativeprog.Env{Kernel: kernel()})
	out, err := run(t, ctx, "ip", "-j", "address", "show", "dev", "eth0")
	if err != nil {
		t.Fatal(err)
	}
	want := `[{"ifindex":2,"ifname":"eth0","flags":["BROADCAST","MULTICAST","UP","LOWER_UP"],"mtu":1500,"operstate":"UP","txqlen":0,"link_type":"ether","address":"52:54:00:12:34:56","addr_info":[` +
		`{"family":"inet","local":"192.0.2.10","prefixlen":24,"scope":"global","label":"eth0","valid_life_time":4294967295,"preferred_life_time":4294967295},` +
		`{"family":"inet6","local":"fe80::1","prefixlen":64,"scope":"link","valid_life_time":4294967295,"preferred_life_time":4294967295}]}]` + "\n"
	if out != want {
		t.Errorf("address:\n%s\nwant\n%s", out, want)
	}
	if rows := decode(t, mustRun(t, ctx, "ip", "-j", "address", "show")); len(rows) != 2 || rows[0]["ifname"] != "lo" || len(rows[0]["addr_info"].([]any)) != 0 {
		t.Errorf("all addresses: %v", rows)
	}
	if _, err := run(t, ctx, "ip", "-j", "address", "show", "dev", "eth9"); err == nil {
		t.Error("a missing device is not an error")
	}

	rules := decode(t, mustRun(t, ctx, "ip", "-4", "-j", "rule", "show"))
	if len(rules) != 3 || rules[0]["priority"] != 0.0 || rules[0]["src"] != "all" || rules[0]["table"] != "local" ||
		rules[1]["priority"] != 32765.0 || rules[1]["src"] != "192.0.2.10" || rules[1]["srclen"] != nil || rules[1]["table"] != "default" ||
		rules[2]["src"] != "192.0.2.0" || rules[2]["srclen"] != 24.0 || rules[2]["table"] != "1000" {
		t.Errorf("rules: %v", rules)
	}

	all := decode(t, mustRun(t, ctx, "ip", "-j", "-4", "route", "show", "table", "all"))
	if len(all) != 6 {
		t.Fatalf("routes of all tables (no cloned): %v", all)
	}
	if r := all[0]; r["dst"] != "default" || r["gateway"] != "192.0.2.254" || r["dev"] != "eth0" || r["table"] != "default" || r["metric"] != 201.0 || r["protocol"] != nil || r["type"] != nil {
		t.Errorf("default route: %v", r)
	}
	if r := all[2]; r["dst"] != "192.0.2.0/24" || r["table"] != nil || r["protocol"] != "kernel" || r["scope"] != "link" || r["prefsrc"] != "192.0.2.10" || r["metric"] != nil {
		t.Errorf("connected route: %v", r)
	}
	if r := all[3]; r["dst"] != "192.0.2.10" || r["type"] != "local" || r["table"] != "local" {
		t.Errorf("local route: %v", r)
	}
	if r := all[4]; r["nexthops"] == nil || r["dev"] != nil || r["protocol"] != "bgp" {
		t.Errorf("multipath route: %v", r)
	}
	if r := all[5]; r["encap"] != "ip" {
		t.Errorf("encapsulated route: %v", r)
	}
	dev := decode(t, mustRun(t, ctx, "ip", "-4", "-j", "route", "show", "table", "all", "dev", "eth0"))
	if len(dev) != 5 || dev[0]["dev"] != nil {
		t.Errorf("routes of eth0 (no multipath, no dev field): %v", dev)
	}
	exact := decode(t, mustRun(t, ctx, "ip", "-4", "-j", "route", "show", "table", "default", "exact", "192.0.2.0/24", "dev", "eth0"))
	if len(exact) != 1 || exact[0]["dst"] != "192.0.2.0/24" || exact[0]["table"] != nil {
		t.Errorf("exact route: %v", exact)
	}
	def := decode(t, mustRun(t, ctx, "ip", "-4", "-j", "route", "show", "table", "default", "exact", "default", "dev", "eth0"))
	if len(def) != 1 || def[0]["gateway"] != "192.0.2.254" || def[0]["metric"] != 201.0 {
		t.Errorf("exact default route: %v", def)
	}
	if none := decode(t, mustRun(t, ctx, "ip", "-4", "-j", "route", "show", "table", "default", "exact", "192.0.2.0/25", "dev", "eth0")); len(none) != 0 {
		t.Errorf("exact matches a different length: %v", none)
	}
	six := decode(t, mustRun(t, ctx, "ip", "-6", "-j", "route", "show", "table", "all", "dev", "eth0"))
	if len(six) != 1 || six[0]["dst"] != "fe80::/64" || six[0]["metric"] != 256.0 {
		t.Errorf("IPv6 routes: %v", six)
	}
}

func mustRun(t *testing.T, ctx context.Context, args ...string) string {
	t.Helper()
	out, err := run(t, ctx, args...)
	if err != nil {
		t.Fatalf("%v: %v", args, err)
	}
	return out
}

// ParseRoute keeps what the netlink library drops: whether RTA_PRIORITY is
// there and an encapsulation of any type.
func TestParseRoute(t *testing.T) {
	msg := nl.NewRtMsg()
	msg.Family, msg.Table, msg.Type, msg.Protocol, msg.Dst_len = unix.AF_INET, unix.RT_TABLE_MAIN, unix.RTN_UNICAST, unix.RTPROT_STATIC, 24
	native := nl.NativeEndian()
	u32 := func(v uint32) []byte { b := make([]byte, 4); native.PutUint32(b, v); return b }
	u16 := func(v uint16) []byte { b := make([]byte, 2); native.PutUint16(b, v); return b }
	data := msg.Serialize()
	for _, a := range []*nl.RtAttr{
		nl.NewRtAttr(unix.RTA_DST, net.ParseIP("10.0.0.0").To4()),
		nl.NewRtAttr(unix.RTA_OIF, u32(2)),
		nl.NewRtAttr(unix.RTA_PRIORITY, u32(0)),
		nl.NewRtAttr(unix.RTA_TABLE, u32(1000)),
		nl.NewRtAttr(unix.RTA_ENCAP_TYPE, u16(99)),
	} {
		data = append(data, a.Serialize()...)
	}
	r, err := nativeprog.ParseRoute(data)
	if err != nil {
		t.Fatal(err)
	}
	if !r.HasMetric || r.Metric != 0 || r.Encap != 99 || r.Table != 1000 || r.OIF != 2 || r.DstLen != 24 || !r.Dst.Equal(net.ParseIP("10.0.0.0")) {
		t.Errorf("route %+v", r)
	}
	if _, err := nativeprog.ParseRoute(data[:4]); err == nil {
		t.Error("a short message is not an error")
	}
	rule := nl.NewRtMsg()
	rule.Family, rule.Src_len, rule.Table, rule.Type = unix.AF_INET, 32, unix.RT_TABLE_UNSPEC, 1
	data = rule.Serialize()
	for _, a := range []*nl.RtAttr{nl.NewRtAttr(nl.FRA_SRC, net.ParseIP("192.0.2.10").To4()), nl.NewRtAttr(nl.FRA_PRIORITY, u32(32765)), nl.NewRtAttr(nl.FRA_TABLE, u32(253))} {
		data = append(data, a.Serialize()...)
	}
	got, err := nativeprog.ParseRule(data)
	if err != nil || got.Priority != 32765 || got.Table != 253 || got.SrcLen != 32 || got.Action != 1 || !got.Src.Equal(net.ParseIP("192.0.2.10")) {
		t.Errorf("rule %+v %v", got, err)
	}
}

// The real kernel answers, read-only, as ip would.
func TestKernelReads(t *testing.T) {
	ctx := t.Context()
	rows := decode(t, mustRun(t, ctx, "ip", "-j", "address", "show", "dev", "lo"))
	if len(rows) != 1 || rows[0]["ifname"] != "lo" || !slices.Contains(rows[0]["flags"].([]any), any("LOOPBACK")) {
		t.Fatalf("lo: %v", rows)
	}
	local := decode(t, mustRun(t, ctx, "ip", "-4", "-j", "route", "show", "table", "local", "exact", "127.0.0.1", "dev", "lo"))
	if len(local) != 1 || local[0]["type"] != "local" || local[0]["dst"] != "127.0.0.1" {
		t.Errorf("local route of 127.0.0.1: %v", local)
	}
	rules := decode(t, mustRun(t, ctx, "ip", "-4", "-j", "rule", "show"))
	found := false
	for _, r := range rules {
		found = found || r["priority"] == 0.0 && r["table"] == "local" && r["src"] == "all"
	}
	if !found {
		t.Errorf("no local rule: %v", rules)
	}
}

func TestPing(t *testing.T) {
	var got nativeprog.PingRequest
	fail := false
	ctx := nativeprog.WithEnv(t.Context(), nativeprog.Env{Ping: func(_ context.Context, req nativeprog.PingRequest) error {
		got = req
		if fail {
			return errors.New("no reply")
		}
		return nil
	}})
	if _, err := run(t, ctx, "ping", "-4", "-n", "-c", "1", "-W", "2", "-I", "eth0", "192.0.2.254"); err != nil {
		t.Fatal(err)
	}
	if got.Device != "eth0" || got.Address != netip.MustParseAddr("192.0.2.254") || got.Timeout != 2*time.Second {
		t.Errorf("request %+v", got)
	}
	fail = true
	if _, err := run(t, ctx, "ping", "-6", "-n", "-c", "1", "-W", "2", "-I", "eth0", "2001:db8::1"); err == nil {
		t.Error("no reply is not an error")
	}
	if nativeprog.Handles([]string{"ping", "-4", "-n", "-c", "1", "-W", "2", "-I", "eth0", "2001:db8::1"}) {
		t.Error("a family mismatch is handled")
	}
}

// One real echo over lo, where the kernel allows an ICMP socket.
func TestPingLoopback(t *testing.T) {
	fd, err := unix.Socket(unix.AF_INET, unix.SOCK_DGRAM, unix.IPPROTO_ICMP)
	if err != nil {
		if fd, err = unix.Socket(unix.AF_INET, unix.SOCK_RAW, unix.IPPROTO_ICMP); err != nil {
			t.Skip("no ICMP socket here")
		}
	}
	_ = unix.Close(fd)
	if _, err := run(t, t.Context(), "ping", "-4", "-n", "-c", "1", "-W", "2", "-I", "lo", "127.0.0.1"); err != nil {
		t.Fatalf("ping of 127.0.0.1 on lo: %v", err)
	}
	start := time.Now()
	if _, err := run(t, t.Context(), "ping", "-4", "-n", "-c", "1", "-W", "1", "-I", "lo", "192.0.2.77"); err == nil || time.Since(start) > 3*time.Second {
		t.Fatalf("ping of an address that does not answer: %v after %v", err, time.Since(start))
	}
}
