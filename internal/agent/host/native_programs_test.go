// SPDX-License-Identifier: Apache-2.0
package host

import (
	"context"
	"errors"
	"io"
	"io/fs"
	"net/netip"
	"os"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/godbus/dbus/v5"

	"github.com/kubermatic-labs/sonic-operator/internal/agent/nativeprog"
	"github.com/kubermatic-labs/sonic-operator/internal/agent/nativeprog/nativeprogtest"
)

// noPrograms fails the test on every program the host write path would
// start: the reads and systemd calls below are answered without one.
func noPrograms(t *testing.T, ctx context.Context) context.Context {
	t.Helper()
	return context.WithValue(ctx, programHookKey{}, func(args []string) error {
		t.Errorf("program started: %v", args)
		return errors.New("no program")
	})
}

// nativeCtx answers systemctl from s, ip from the management kernel fixture
// and ping from ping, and starts no program.
func nativeCtx(t *testing.T, s *nativeprogtest.Systemd, ping func(context.Context, nativeprog.PingRequest) error) context.Context {
	env := nativeprog.Env{Kernel: nativeprogtest.ManagementKernel(), Ping: ping}
	if s != nil {
		env = s.Env(env)
	}
	return noPrograms(t, nativeprog.WithEnv(t.Context(), env))
}

// The recovery units are qualified from systemd's D-Bus API, formatted as
// systemctl prints them, through the unchanged parsing.
func TestWatchdogReadyThroughSystemd(t *testing.T) {
	files := map[string][]byte{}
	p := NativeProfile{ImageSHA256: digestForTest("image"), SNMPSHA256: digestForTest("snmp"), ConsumerSHA256: map[string]string{}}
	for _, c := range consumerPaths("snmp") {
		p.ConsumerSHA256[c.key] = digestForTest(c.key)
	}
	installFixtureSuite(files, p)
	n := &Native{ReadFile: func(path string) ([]byte, error) {
		b, ok := files[path]
		if !ok {
			return nil, os.ErrNotExist
		}
		return b, nil
	}}
	s := nativeprogtest.RecoveryUnits()
	if err := n.WatchdogReady(nativeCtx(t, s, nil)); err != nil {
		t.Fatalf("installed units: %v", err)
	}
	for name, change := range map[string]func(*nativeprogtest.Systemd){
		"timer disabled": func(s *nativeprogtest.Systemd) { s.FileStates["sonic-operator-host-recovery.timer"] = "disabled" },
		"timer inactive": func(s *nativeprogtest.Systemd) {
			s.Units["sonic-operator-host-recovery.timer"]["ActiveState"] = dbus.MakeVariant("inactive")
		},
		"drop-in": func(s *nativeprogtest.Systemd) {
			s.Units["sonic-operator-host-recovery.service"]["DropInPaths"] = dbus.MakeVariant([]string{"/etc/x.conf"})
		},
		"reload needed": func(s *nativeprogtest.Systemd) {
			s.Units["sonic-operator-host-recovery.service"]["NeedDaemonReload"] = dbus.MakeVariant(true)
		},
		"timeout": func(s *nativeprogtest.Systemd) {
			s.Units["sonic-operator-host-recovery.service"]["TimeoutStartUSec"] = dbus.MakeVariant(uint64(90e6))
		},
		"umask": func(s *nativeprogtest.Systemd) {
			s.Units["sonic-operator-host-recovery.service"]["UMask"] = dbus.MakeVariant(uint32(0o022))
		},
		"interval": func(s *nativeprogtest.Systemd) {
			s.Units["sonic-operator-host-recovery.timer"]["AccuracyUSec"] = dbus.MakeVariant(uint64(60e6))
		},
		"executable": func(s *nativeprogtest.Systemd) {
			s.Units["sonic-operator-host-recovery.service"]["ExecStart"] = nativeprogtest.Variant("a(sasbttttuii)", [][]any{nativeprogtest.Exec("/bin/true", "/bin/true")})
		},
		"unit missing":        func(s *nativeprogtest.Systemd) { delete(s.Units, "sonic-operator-host-recovery.service") },
		"systemd unreachable": func(s *nativeprogtest.Systemd) { s.Fail = map[string]error{"GetAll": errors.New("no bus")} },
	} {
		s := nativeprogtest.RecoveryUnits()
		change(s)
		if n.WatchdogReady(nativeCtx(t, s, nil)) == nil {
			t.Errorf("%s: ready", name)
		}
	}
}

// The management runtime reads come from netlink in iproute2's JSON and
// satisfy the unchanged parsers.
func TestManagementReadsThroughNetlink(t *testing.T) {
	ctx := nativeCtx(t, nil, nil)
	n := &Native{}
	m := Management{Addresses: []Address{{Prefix: "192.0.2.10/24", Gateway: "192.0.2.254"}}}
	addresses, err := n.run(ctx, "ip", "-j", "address", "show", "dev", "eth0")
	if err != nil {
		t.Fatal(err)
	}
	routes, err := n.managementRoutes(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if !managementRuntimeMatches(m, addresses, routes) {
		t.Errorf("runtime does not match:\n%s\n%s", addresses, routes)
	}
	if managementRuntimeMatches(Management{Addresses: []Address{{Prefix: "192.0.2.11/24", Gateway: "192.0.2.254"}}}, addresses, routes) {
		t.Error("another address matches")
	}
	rules, err := n.run(ctx, "ip", "-4", "-j", "rule", "show")
	if err != nil || !managementRuleMatches(m.Addresses[0], rules) {
		t.Errorf("rule: %s %v", rules, err)
	}
	if managementRuleMatches(Address{Prefix: "192.0.2.11/24"}, rules) {
		t.Error("rule of another source matches")
	}
	if present, err := n.addressPresent(ctx, "192.0.2.10/24"); err != nil || !present {
		t.Errorf("address present: %v %v", present, err)
	}
	if present, err := n.addressPresent(ctx, "192.0.2.10/25"); err != nil || present {
		t.Errorf("other prefix present: %v %v", present, err)
	}
	// The route read of a delete finds the management route; only a
	// gateway that differs leaves it, and no write is started.
	if err := n.deleteManagementRoute(ctx, m.Addresses[0], "default", "192.0.2.1"); err != nil {
		t.Errorf("delete of another gateway: %v", err)
	}
	exact, err := n.run(ctx, "ip", "-4", "-j", "route", "show", "table", "default", "exact", "192.0.2.0/24", "dev", "eth0")
	if err != nil || strings.Count(string(exact), `"dst"`) != 1 {
		t.Errorf("exact route: %s %v", exact, err)
	}
	if err := n.verifyRestoredScope(ctx, RecoveryScope{Before: Snapshot{Management: m}, Candidate: Management{Addresses: []Address{{Prefix: "198.51.100.5/24"}}}}); err != nil {
		t.Errorf("restored scope with nothing of the candidate left: %v", err)
	}
}

func TestGatewayPingThroughICMP(t *testing.T) {
	var got []nativeprog.PingRequest
	reply := true
	ctx := nativeCtx(t, nil, func(_ context.Context, req nativeprog.PingRequest) error {
		got = append(got, req)
		if !reply {
			return errors.New("timeout")
		}
		return nil
	})
	n := &Native{}
	if _, err := n.run(ctx, "ping", "-4", "-n", "-c", "1", "-W", "2", "-I", "eth0", "192.0.2.254"); err != nil {
		t.Fatal(err)
	}
	reply = false
	if _, err := n.run(ctx, "ping", "-6", "-n", "-c", "1", "-W", "2", "-I", "eth0", "2001:db8::1"); !errors.Is(err, ErrNative) {
		t.Errorf("no reply: %v", err)
	}
	want := []nativeprog.PingRequest{{Device: "eth0", Address: netip.MustParseAddr("192.0.2.254"), Timeout: 2 * time.Second}, {Device: "eth0", Address: netip.MustParseAddr("2001:db8::1"), Timeout: 2 * time.Second}}
	if !slices.Equal(got, want) {
		t.Errorf("pings %+v", got)
	}
}

// Daemon restarts, the reload after a restored drop-in and the service
// state checks go to systemd's D-Bus API.
func TestSystemdJobsThroughDBus(t *testing.T) {
	s := nativeprogtest.RecoveryUnits()
	s.Units["chrony.service"] = map[string]dbus.Variant{"Id": dbus.MakeVariant("chrony.service"), "ActiveState": dbus.MakeVariant("active")}
	ctx := nativeCtx(t, s, nil)
	n := &Native{}
	for _, args := range [][]string{{"systemctl", "daemon-reload"}, {"systemctl", "restart", "chrony.service"}, {"systemctl", "stop", "chrony.service"}, {"systemctl", "start", "chrony.service"}} {
		if _, err := n.run(ctx, args...); err != nil {
			t.Errorf("%v: %v", args, err)
		}
	}
	if b, err := n.run(ctx, "systemctl", "is-active", "chrony.service"); err != nil || strings.TrimSpace(string(b)) != "active" {
		t.Errorf("is-active: %q %v", b, err)
	}
	// Inactive is exit status 3, which the host reads as not active.
	if _, err := n.run(ctx, "systemctl", "is-active", "sonic-operator-host-recovery.service"); !errors.Is(err, ErrNative) {
		t.Errorf("inactive: %v", err)
	}
	want := []string{"Reload", "RestartUnit chrony.service replace", "StopUnit chrony.service replace", "StartUnit chrony.service replace"}
	var jobs []string
	for _, c := range s.Recorded() {
		if c == "Reload" || strings.HasSuffix(c, "Unit chrony.service replace") {
			jobs = append(jobs, c)
		}
	}
	if !slices.Equal(jobs, want) {
		t.Errorf("jobs %q, want %q", jobs, want)
	}
	s.JobResult = "failed"
	if _, err := n.run(ctx, "systemctl", "restart", "chrony.service"); !errors.Is(err, ErrNative) {
		t.Errorf("failed job: %v", err)
	}
}

type unitFileInfo struct{ size int64 }

func (i unitFileInfo) Name() string       { return "unit" }
func (i unitFileInfo) Size() int64        { return i.size }
func (i unitFileInfo) Mode() fs.FileMode  { return 0o644 }
func (i unitFileInfo) ModTime() time.Time { return time.Time{} }
func (i unitFileInfo) IsDir() bool        { return false }
func (i unitFileInfo) Sys() any           { return &syscall.Stat_t{Nlink: 1} }

// interfaces-config.service is qualified from the D-Bus API, and the
// listing of the loaded services parses as systemctl's.
func TestImportedUnitThroughSystemd(t *testing.T) {
	v := nativeprogtest.Variant
	s := nativeprogtest.RecoveryUnits()
	s.Units["interfaces-config.service"] = map[string]dbus.Variant{
		"Id": v("s", "interfaces-config.service"), "FragmentPath": v("s", importedFragmentPath),
		"Environment": v("as", []string{"NUM_DPU=0", "IS_DPU_DEVICE=false"}), "EnvironmentFiles": v("a(sb)", [][]any{}),
		"PassEnvironment": v("as", []string{}), "UnsetEnvironment": v("as", []string{}), "User": v("s", ""), "Group": v("s", ""),
		"SupplementaryGroups": v("as", []string{}), "DynamicUser": v("b", false), "RootDirectory": v("s", ""), "RootImage": v("s", ""),
		"WorkingDirectory": v("s", ""), "ExecSearchPath": v("as", []string{}),
		"ExecStartPre": v("a(sasbttttuii)", [][]any{}), "ExecStart": v("a(sasbttttuii)", [][]any{nativeprogtest.Exec("/usr/bin/interfaces-config.sh", "/usr/bin/interfaces-config.sh")}),
		"ExecStartPost": v("a(sasbttttuii)", [][]any{nativeprogtest.Exec(RecoveryBinaryFile, RecoveryBinaryFile, "--apply-imported-boot-mac="+ImportedKindPython)}),
		"ExecReload":    v("a(sasbttttuii)", [][]any{}), "ExecStop": v("a(sasbttttuii)", [][]any{}), "ExecStopPost": v("a(sasbttttuii)", [][]any{}),
		"Type": v("s", "oneshot"), "RemainAfterExit": v("b", true),
	}
	n := &Native{ReadUnitFile: func(path string) ([]byte, os.FileInfo, error) {
		b := map[string]string{importedEnvironmentPath: importedEnvironment, importedFragmentPath: importedFragment}[path]
		return []byte(b), unitFileInfo{int64(len(b))}, nil
	}}
	p := NativeProfile{ImportedMACEnvironment: ImportedMACEnvironmentNone, LegacyMACHooks: []LegacyMACHook{{Kind: ImportedKindPython}}}
	ctx := nativeCtx(t, s, nil)
	if err := n.qualifyImportedEnvironment(ctx, p); err != nil {
		t.Fatalf("native unit: %v", err)
	}
	units, err := n.run(ctx, "systemctl", "show", "--all", "--type=service", "--property=Id,ExecStart,ExecStartPre,ExecStartPost", "*.service")
	if err != nil {
		t.Fatal(err)
	}
	if err := qualifyLoadedImportedUnits(units, ImportedKindPython, false); err != nil {
		t.Errorf("loaded units: %v\n%s", err, units)
	}
	s.Units["interfaces-config.service"]["Environment"] = v("as", []string{"NUM_DPU=1"})
	if n.qualifyImportedEnvironment(ctx, p) == nil {
		t.Error("changed environment qualified")
	}
}

// A management or system change that would still start a program the
// agent image does not have is refused before anything is written, and
// says which.
func TestMissingProgramsRefuseHostWrites(t *testing.T) {
	missing := func(string) (string, error) { return "", errors.New("not found") }
	wrote := false
	n := &Native{LookPath: missing, WriteFile: func(string, []byte, os.FileMode) error { wrote = true; return nil }, CAS: func(context.Context, Database, Database) error { wrote = true; return nil }}
	ctx := noPrograms(t, t.Context())
	for _, q := range []Request{
		{Owner: "o", Kind: "Management", Management: &Management{Addresses: []Address{{Prefix: "192.0.2.10/24"}}}},
		{Owner: "o", Kind: "System", System: &System{SNMP: &SNMP{}}},
	} {
		if err := n.missingPrograms(t.Context(), q.Kind, q.System); !errors.Is(err, ErrProgramsMissing) || !errors.Is(err, ErrNative) {
			t.Fatalf("%s: %v", q.Kind, err)
		}
	}
	err := n.missingPrograms(t.Context(), "System", &System{SNMP: &SNMP{}})
	for _, p := range []string{"sonic-cfggen", "python3", "docker"} {
		if !strings.Contains(err.Error(), p) {
			t.Errorf("%q does not name %s", err, p)
		}
	}
	if err := n.ApplyManagement(ctx, Snapshot{}, Management{Interface: "eth0", Addresses: []Address{{Prefix: "192.0.2.10/24"}}}); !errors.Is(err, ErrProgramsMissing) {
		t.Errorf("apply management: %v", err)
	}
	if wrote {
		t.Error("written before the refusal")
	}
	// With the programs, and with Run (tests), nothing is refused.
	found := &Native{LookPath: func(p string) (string, error) { return "/usr/bin/" + p, nil }}
	if err := found.missingPrograms(t.Context(), "System", &System{SNMP: &SNMP{}}); err != nil {
		t.Error(err)
	}
	if err := (&Native{LookPath: missing, Run: func(context.Context, []string, []byte) ([]byte, error) { return nil, nil }}).missingPrograms(t.Context(), "Management", nil); err != nil {
		t.Error(err)
	}
}

// StartPrograms keeps every argv a program, as cmd/host-recovery needs.
func TestStartProgramsStartsTheProgram(t *testing.T) {
	var started []string
	ctx := context.WithValue(t.Context(), programHookKey{}, func(args []string) error {
		started = append(started, args[0])
		return errors.New("stop")
	})
	n := &Native{Programs: StartPrograms}
	_, _ = n.run(ctx, "systemctl", "daemon-reload")
	_, _ = n.run(ctx, "ip", "-j", "address", "show", "dev", "eth0")
	if !slices.Equal(started, []string{"systemctl", "ip"}) {
		t.Errorf("started %v", started)
	}
	// Programs that answer stay programs only when they decline. The
	// docker commands with stdin are asked too (the Docker Engine API
	// takes it).
	var out []string
	var inputs []string
	n.Programs = func(_ context.Context, args []string, stdin []byte, w io.Writer) (bool, error) {
		out = append(out, args[0])
		inputs = append(inputs, string(stdin))
		return args[0] == "docker", nil
	}
	started = nil
	_, _ = n.run(ctx, "docker", "start", "abc")
	_, _ = n.runner()(ctx, []string{"docker", "cp", "-a", "-", "abc:/x"}, []byte("tar"))
	_, _ = n.run(ctx, "chronyc", "-c", "-N", "sources")
	if !slices.Equal(out, []string{"docker", "docker", "chronyc"}) || !slices.Equal(started, []string{"chronyc"}) || !slices.Equal(inputs, []string{"", "tar", ""}) {
		t.Errorf("answered %v, started %v", out, started)
	}
}

// The engine reports which programs are missing instead of its generic
// refusal, and applies nothing.
func TestEngineReportsMissingPrograms(t *testing.T) {
	e, f, _ := newTestEngine(t)
	f.validateErr = (&Native{LookPath: func(string) (string, error) { return "", errors.New("no") }}).missingPrograms(t.Context(), "Management", nil)
	q := managementRequest()
	q.Management.MAC = "02:00:00:00:00:99"
	_, err := e.Ensure(t.Context(), q, "c")
	if !errors.Is(err, ErrProgramsMissing) || !strings.Contains(err.Error(), "sonic-cfggen, ip") {
		t.Errorf("refusal: %v", err)
	}
	if f.apply != 0 {
		t.Error("applied")
	}
}
