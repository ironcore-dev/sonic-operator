// SPDX-License-Identifier: Apache-2.0
package host

import (
	"bytes"
	"context"
	"errors"
	"io"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"testing"

	"github.com/godbus/dbus/v5"

	"github.com/kubermatic-labs/sonic-operator/internal/agent/nativeprog"
	"github.com/kubermatic-labs/sonic-operator/internal/agent/nativeprog/nativeprogtest"
	"github.com/kubermatic-labs/sonic-operator/internal/agent/txn"
)

// missingHost is a Host whose Missing reports the programs in missing; it
// runs nothing.
type missingHost struct {
	missing []string
	checked [][]string
}

func (h *missingHost) Run(context.Context, []string, []byte, io.Writer) error {
	return errors.New("missingHost runs nothing")
}
func (h *missingHost) Missing(_ context.Context, names []string) ([]string, error) {
	h.checked = append(h.checked, slices.Clone(names))
	var out []string
	for _, n := range names {
		if slices.Contains(h.missing, n) {
			out = append(out, n)
		}
	}
	return out, nil
}
func (h *missingHost) InputFile([]byte) (string, func(), error) { return "", nil, errors.New("none") }

// hostProgramName is the program name of an allowlisted host path.
func hostProgramName(t *testing.T, path string) string {
	for _, name := range []string{"sonic-cfggen", "python3", "chronyd", "chronyc", "ntpq", "ip", "test"} {
		if p, _ := nativeprog.HostProgramPath(name); p == path {
			return name
		}
	}
	t.Errorf("unexpected host program %s", path)
	return ""
}

// onTheHost makes f's Native run like the agent in its image: systemctl
// answered without a program (here by the fixture, as systemd would), every
// other program a host unit, run by the fixture's run on the "host". No
// program is on PATH. It returns the fake systemd and the context to use.
func onTheHost(t *testing.T, n *Native, run func(context.Context, []string, []byte) ([]byte, error), missing ...string) (*nativeprogtest.Systemd, context.Context) {
	t.Helper()
	t.Setenv("PATH", t.TempDir())
	dir := filepath.Join(t.TempDir(), "units")
	units, err := nativeprog.NewHostUnits(nativeprog.HostDir{Container: dir, Host: "/var/lib/sonic-operator-host-units"})
	if err != nil {
		t.Fatal(err)
	}
	s := &nativeprogtest.Systemd{HostRoot: func(p string) string {
		return filepath.Join(dir, strings.TrimPrefix(p, "/var/lib/sonic-operator-host-units/"))
	}}
	s.Host = func(_ string, props map[string]dbus.Variant, stdin []byte) ([]byte, int, string) {
		path, argv, _ := nativeprog.ExecStartArgv(props["ExecStart"])
		if len(argv) == 3 && argv[2] == nativeprog.ChronydCheckScript {
			// chronyd -p, through python3's pipes.
			path, argv = "/usr/sbin/chronyd", []string{"/usr/sbin/chronyd", "-p", "-f", "/dev/stdin"}
		}
		name := hostProgramName(t, path)
		if name == "test" {
			if slices.Contains(missing, hostProgramName(t, argv[2])) {
				return nil, 1, ""
			}
			return nil, 0, ""
		}
		out, err := run(t.Context(), append([]string{name}, argv[1:]...), stdin)
		if err != nil {
			return nil, 1, ""
		}
		return out, 0, ""
	}
	n.Run = nil
	n.Host = units
	n.Programs = func(ctx context.Context, args []string, stdin []byte, stdout io.Writer) (bool, error) {
		if args[0] != "systemctl" {
			return false, nil
		}
		out, err := run(ctx, args, stdin)
		_, _ = stdout.Write(out)
		return true, err
	}
	return s, nativeprog.WithEnv(t.Context(), s.Env(nativeprog.Env{}))
}

// startedPrograms returns "program [network]" of the units s started.
func startedPrograms(s *nativeprogtest.Systemd) []string {
	var out []string
	for _, u := range s.Started() {
		path, _, _ := nativeprog.ExecStartArgv(u.Props["ExecStart"])
		if u.Props["PrivateNetwork"].Value() == false {
			path += " network"
		}
		out = append(out, path)
	}
	return out
}

// A SwitchSystem NTP change applies and verifies with no program in the
// agent: sonic-cfggen renders, chronyd checks and chronyc and the daemon
// probe read on the host, as host units; only those that need the network
// have it.
func TestSystemChangeRunsTheSwitchProgramsAsHostUnits(t *testing.T) {
	f := newChronyFixture(t)
	s, ctx := onTheHost(t, f.n, f.run)
	q := ntpRequest("1", &NTPMakeStep{ThresholdSeconds: 1, Limit: 3})
	result, err := f.engine.Ensure(ctx, q, "writer")
	if err != nil || !result.Ready() {
		t.Fatalf("%+v %v", result, err)
	}
	if f.restarts != 1 {
		t.Fatalf("chronyd restarts %d", f.restarts)
	}
	started := slices.Compact(slices.Sorted(slices.Values(startedPrograms(s))))
	// chronyd -p runs through python3 (its AppArmor profile).
	want := []string{"/usr/bin/chronyc network", "/usr/bin/python3", "/usr/bin/test", "/usr/local/bin/sonic-cfggen", "/usr/local/bin/sonic-cfggen network"}
	if !slices.Equal(started, want) {
		t.Errorf("host units %q, want %q", started, want)
	}
	for _, u := range s.Started() {
		if u.Props["ProtectSystem"].Value() != "strict" || u.Props["NoNewPrivileges"].Value() != true {
			t.Errorf("%s not sandboxed: %v", u.Name, u.Props)
		}
	}
	// Each check ran: sonic-cfggen, python3, chronyd and chronyc.
	var checked []string
	for _, u := range s.Started() {
		if path, argv, _ := nativeprog.ExecStartArgv(u.Props["ExecStart"]); path == "/usr/bin/test" {
			checked = append(checked, argv[2])
		}
	}
	for _, p := range []string{"/usr/local/bin/sonic-cfggen", "/usr/bin/python3", "/usr/sbin/chronyd", "/usr/bin/chronyc"} {
		if !slices.Contains(checked, p) {
			t.Errorf("%s not checked: %v", p, checked)
		}
	}
	entries, _ := os.ReadDir(f.n.Host.(*nativeprog.HostUnits).Dir().Container)
	if len(entries) != 0 {
		t.Errorf("unit files left: %v", entries)
	}
}

// A host without chronyc refuses an NTP change before anything is written,
// with ErrProgramsMissing naming it (kubermatic-labs/sonic-operator#166).
func TestSystemChangeRefusedWithoutChronyc(t *testing.T) {
	f := newChronyFixture(t)
	_, ctx := onTheHost(t, f.n, f.run, "chronyc")
	files, db := maps.Clone(f.files), cloneDB(f.db)
	q := ntpRequest("1", &NTPMakeStep{ThresholdSeconds: 1, Limit: 3})
	_, err := f.engine.Ensure(ctx, q, "writer")
	if !errors.Is(err, ErrProgramsMissing) || !strings.Contains(err.Error(), "chronyc") || strings.Contains(err.Error(), "chronyd") {
		t.Fatalf("refusal: %v", err)
	}
	if !maps.EqualFunc(files, f.files, bytes.Equal) || !scopedEqual(db, f.db, HostTables...) || f.restarts != 0 {
		t.Error("written before the refusal")
	}
}

// Every program the host write path starts goes to Host; nothing is started
// in the agent, and an argv the allowlist does not have is refused.
func TestHostWritePathStartsNoProgramInTheAgent(t *testing.T) {
	var ran []string
	n := &Native{}
	s, ctx := onTheHost(t, n, func(_ context.Context, args []string, stdin []byte) ([]byte, error) {
		ran = append(ran, strings.Join(args, " ")+"|"+string(stdin))
		return []byte("ok"), nil
	})
	for _, args := range [][]string{
		{"sonic-cfggen", "-d", "--print-data"},
		{"ip", "link", "set", "dev", "eth0", "down"},
		{"ip", "link", "set", "dev", "eth0", "address", "02:00:00:00:00:99"},
		{"ip", "-4", "rule", "add", "priority", "32765", "from", "192.0.2.10", "table", "default"},
		{"python3", "-c", nativeDaemonProbe, "snmp"},
		{"ntpq", "-pn"},
	} {
		if out, err := n.run(ctx, args...); err != nil || string(out) != "ok" {
			t.Errorf("%v: %q %v", args, out, err)
		}
	}
	if out, err := n.runner()(ctx, []string{"chronyd", "-p", "-f", "/dev/stdin"}, []byte("server 192.0.2.1")); err != nil || string(out) != "ok" {
		t.Errorf("chronyd: %q %v", out, err)
	}
	// A stopped SNMP container's template is rendered from a file in the
	// host unit directory, which the host sees under its own path.
	path, remove, err := n.templateFile([]byte("template"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := n.runner()(ctx, []string{"sonic-cfggen", "-j", "/dev/stdin", "-t", path}, []byte("{}")); err != nil {
		t.Fatal(err)
	}
	remove()
	if got := ran[len(ran)-1]; got != "sonic-cfggen -j /dev/stdin -t /var/lib/sonic-operator-host-units/"+filepath.Base(path)+"|{}" {
		t.Errorf("template %q", got)
	}
	n0 := len(s.Started())
	for _, args := range [][]string{{"docker", "exec", "-i", "snmp", "sonic-cfggen"}, {"sh", "-c", "true"}, {"python3", "-c", "print(1)"}} {
		if _, err := n.runner()(ctx, args, []byte("x")); !errors.Is(err, ErrNative) || !errors.Is(err, nativeprog.ErrNotAllowed) {
			t.Errorf("%v: %v", args, err)
		}
	}
	if len(s.Started()) != n0 {
		t.Error("a refused argv started a unit")
	}
	// A failed unit names the unit and the program, never the arguments.
	failing := &Native{}
	_, ctx = onTheHost(t, failing, func(context.Context, []string, []byte) ([]byte, error) { return nil, errors.New("fail") })
	_, err = failing.run(ctx, "python3", "-c", nativeDaemonProbe, "snmp")
	var unit *nativeprog.HostUnitError
	if !errors.As(err, &unit) || !errors.Is(err, ErrNative) || strings.Contains(err.Error(), "import") || !strings.Contains(err.Error(), "/usr/bin/python3") {
		t.Errorf("failure: %v", err)
	}
}

// RestoreManagement is refused before the CAS and every write when a
// program it needs is missing (kubermatic-labs/sonic-operator#166).
func TestRestoreManagementRefusedWithoutPrograms(t *testing.T) {
	host := &missingHost{missing: []string{"ip"}}
	locked := 0
	n := &Native{Host: host, WithMutation: func(context.Context, func() error) error { locked++; return nil }, dirWritable: func(string) error { return nil }}
	m := validManagement()
	err := n.RestoreManagement(t.Context(), RecoveryScope{Before: Snapshot{Management: m, ActiveMAC: m.MAC}, Candidate: m})
	if !errors.Is(err, ErrProgramsMissing) || !strings.Contains(err.Error(), "(ip)") {
		t.Fatalf("restore: %v", err)
	}
	if locked != 0 {
		t.Error("the restore went on to its writes")
	}
	host.missing = nil
	if err := n.RestoreManagement(t.Context(), RecoveryScope{Before: Snapshot{Management: m, ActiveMAC: m.MAC}, Candidate: m}); err != nil || locked != 1 {
		t.Errorf("with the programs: %v %d", err, locked)
	}
}

// With Host, the SNMP container's commands go only through the Docker
// Engine API: without container access an SNMP change is refused, and says
// so.
func TestSNMPNeedsContainerAccessWithHostUnits(t *testing.T) {
	n := &Native{Host: &missingHost{}, dirWritable: func(string) error { return nil }}
	err := n.missingPrograms(t.Context(), "System", &System{SNMP: &SNMP{}})
	if !errors.Is(err, ErrProgramsMissing) || !strings.Contains(err.Error(), "-sonic-container-socket") {
		t.Fatalf("without access: %v", err)
	}
	n.ContainerAccess = func() bool { return true }
	if err := n.missingPrograms(t.Context(), "System", &System{SNMP: &SNMP{}}); err != nil {
		t.Errorf("with access: %v", err)
	}
	if err := n.snmpRestartPrograms(t.Context()); err != nil {
		t.Errorf("restart with access: %v", err)
	}
}

// A rollback whose SNMP restore would stop snmpd stops before it writes
// anything when a step of the restart is missing, and says which; snmpd
// keeps running. With the step available it finishes
// (kubermatic-labs/sonic-operator#165).
func TestSNMPRollbackDoesNotStopSnmpdWithoutEveryStep(t *testing.T) {
	s := newSystemTransaction(t)
	ctx := t.Context()
	db, files := s.state()
	user := fixtureUSMUser(SNMPAuthPriv)
	q := s.f.request(SNMP{Location: "rack-7", Users: []SNMPUser{user}})
	if r, err := s.engine.Apply(ctx, s.plan(1, q), "c1"); err != nil || r.Outcome != txn.OutcomeAwaitingConfirmation {
		t.Fatalf("%+v %v", r, err)
	}
	applied, appliedFiles := s.state()
	var commands []string
	run := s.f.n.Run
	s.f.n.Run = func(ctx context.Context, args []string, input []byte) ([]byte, error) {
		commands = append(commands, strings.Join(args, " "))
		return run(ctx, args, input)
	}
	access := false
	s.f.n.Host = &missingHost{}
	s.f.n.ContainerAccess = func() bool { return access }

	s.clock.seconds += txn.DefaultDeadline.Seconds()
	done, err := s.engine.Expire(ctx)
	if done || err == nil {
		t.Fatalf("expire without the SNMP container's commands: %v %v", done, err)
	}
	for _, c := range commands {
		if strings.HasPrefix(c, "systemctl stop") || strings.HasPrefix(c, "docker cp -a") {
			t.Errorf("ran %q", c)
		}
	}
	after, afterFiles := s.state()
	if !scopedEqual(applied, after, HostTables...) || !maps.EqualFunc(appliedFiles, afterFiles, bytes.Equal) {
		t.Error("the refused restore wrote")
	}
	if marked, _ := s.f.n.runtimeMarked(snmpRestartOwed); marked {
		t.Error("the refused restore recorded an owed restart")
	}
	if !s.f.running {
		t.Error("snmpd was stopped")
	}

	access = true
	if done, err := s.engine.Expire(ctx); !done || err != nil {
		t.Fatalf("expire with the steps: %v %v", done, err)
	}
	after, afterFiles = s.state()
	if !scopedEqual(db, after, HostTables...) || !bytes.Equal(files[snmpBootstrapPath], afterFiles[snmpBootstrapPath]) {
		t.Error("not restored")
	}
	if _, ok := s.f.usm[user.Name]; ok {
		t.Error("the rolled-back user is still loaded")
	}
}

// readOnly is a dirWritable that refuses the directories in dirs, as a
// read-only mount of the agent's container does.
func readOnly(dirs ...string) func(string) error {
	return func(dir string) error {
		if slices.Contains(dirs, dir) {
			return syscall.EROFS
		}
		return nil
	}
}

// With Host, a management change and its restore are refused before the
// CAS and every write when a directory they write a file into is read-only
// or missing in the agent's container, with an error that names it: the
// write would fail after the CAS, and the rollback the same way
// (kubermatic-labs/sonic-operator#183).
func TestManagementRefusedWhenADestinationIsNotWritable(t *testing.T) {
	locked := 0
	var checked []string
	n := &Native{Host: &missingHost{}, WithMutation: func(context.Context, func() error) error { locked++; return nil }}
	n.dirWritable = func(dir string) error {
		checked = append(checked, dir)
		return readOnly("/etc/sonic")(dir)
	}
	m := validManagement()
	before := Snapshot{Management: m, ActiveMAC: m.MAC}
	for name, change := range map[string]func() error{
		"apply":   func() error { return n.ApplyManagement(t.Context(), before, m) },
		"restore": func() error { return n.RestoreManagement(t.Context(), RecoveryScope{Before: before, Candidate: m}) },
		"validate": func() error {
			q := managementRequest()
			q.Management = &m
			return n.Validate(t.Context(), q)
		},
	} {
		err := change()
		if !errors.Is(err, ErrDestinationNotWritable) || !errors.Is(err, ErrNative) || !strings.Contains(err.Error(), "/etc/sonic: read-only file system") {
			t.Errorf("%s: %v", name, err)
		}
	}
	if locked != 0 {
		t.Error("a refused change went on to its writes")
	}
	for _, dir := range []string{"/etc/network", "/etc/sonic", "/etc/systemd/system/interfaces-config.service.d"} {
		if !slices.Contains(checked, dir) {
			t.Errorf("%s not checked: %v", dir, checked)
		}
	}
	n.dirWritable = readOnly()
	if err := n.RestoreManagement(t.Context(), RecoveryScope{Before: before, Candidate: m}); err != nil || locked != 1 {
		t.Errorf("with writable directories: %v %d", err, locked)
	}
	// Without Host the agent runs on the host: nothing to check.
	n.Host, n.dirWritable, n.Run = nil, readOnly("/etc/sonic"), func(context.Context, []string, []byte) ([]byte, error) { return nil, nil }
	if err := n.missingPrograms(t.Context(), "Management", nil); err != nil {
		t.Errorf("without Host: %v", err)
	}
}

// The directories a system change writes into: the NTP backend's, the
// chrony drop-in's when it has one, and /etc/sonic for SNMP's snmp.yml.
func TestSystemDestinationDirectories(t *testing.T) {
	f := newChronyFixture(t)
	n := f.n
	n.Host = &missingHost{}
	n.ContainerAccess = func() bool { return true }
	var checked []string
	n.dirWritable = func(dir string) error { checked = append(checked, dir); return nil }
	for _, tc := range []struct {
		s    *System
		want []string
	}{
		{&System{NTP: &NTP{Servers: []string{"192.0.2.1"}}}, []string{"/etc/chrony"}},
		{&System{NTP: &NTP{Servers: []string{"192.0.2.1"}, MakeStep: &NTPMakeStep{ThresholdSeconds: 1, Limit: 3}}}, []string{"/etc/chrony", "/etc/chrony/conf.d"}},
		{&System{SNMP: &SNMP{}}, []string{"/etc/sonic"}},
	} {
		checked = nil
		if err := n.missingPrograms(t.Context(), "System", tc.s); err != nil {
			t.Fatal(err)
		}
		if !slices.Equal(checked, tc.want) {
			t.Errorf("%+v: checked %v, want %v", tc.s, checked, tc.want)
		}
	}
	// A change that drops makeStep removes a drop-in that is there: its
	// directory is checked as well, so a read-only conf.d refuses the change
	// before chrony.conf is written (kubermatic-labs/sonic-operator#192).
	f.files[chronyStepFile] = []byte("makestep 1 3\n")
	checked = nil
	n.dirWritable = func(dir string) error {
		checked = append(checked, dir)
		return readOnly("/etc/chrony/conf.d")(dir)
	}
	err := n.missingPrograms(t.Context(), "System", &System{NTP: &NTP{Servers: []string{"192.0.2.1"}}})
	if !errors.Is(err, ErrDestinationNotWritable) || !strings.Contains(err.Error(), "/etc/chrony/conf.d: read-only file system") {
		t.Errorf("drop-in removal with a read-only conf.d: %v (checked %v)", err, checked)
	}
}

// A system rollback whose snmp.yml goes back to a read-only /etc/sonic
// stops before it writes anything, names the directory, and finishes once
// the directory is writable (kubermatic-labs/sonic-operator#183).
func TestSystemRollbackRefusedWhenADestinationIsNotWritable(t *testing.T) {
	s := newSystemTransaction(t)
	ctx := t.Context()
	db, files := s.state()
	q := s.f.request(SNMP{Location: "rack-7", Users: []SNMPUser{fixtureUSMUser(SNMPAuthPriv)}})
	if r, err := s.engine.Apply(ctx, s.plan(1, q), "c1"); err != nil || r.Outcome != txn.OutcomeAwaitingConfirmation {
		t.Fatalf("%+v %v", r, err)
	}
	applied, appliedFiles := s.state()
	s.f.n.Host = &missingHost{}
	s.f.n.ContainerAccess = func() bool { return true }
	s.f.n.dirWritable = readOnly("/etc/sonic")

	s.clock.seconds += txn.DefaultDeadline.Seconds()
	done, err := s.engine.Expire(ctx)
	if done || err == nil || !strings.Contains(err.Error(), "/etc/sonic: read-only file system") {
		t.Fatalf("expire with a read-only /etc/sonic: %v %v", done, err)
	}
	after, afterFiles := s.state()
	if !scopedEqual(applied, after, HostTables...) || !maps.EqualFunc(appliedFiles, afterFiles, bytes.Equal) {
		t.Error("the refused restore wrote")
	}
	// Not even the agent's own owed-restart marker is written before the
	// gate (kubermatic-labs/sonic-operator#192).
	if marked, err := s.f.n.runtimeMarked(snmpRestartOwed); marked || err != nil {
		t.Errorf("the refused restore recorded an owed SNMP restart: %v %v", marked, err)
	}

	s.f.n.dirWritable = readOnly()
	if done, err := s.engine.Expire(ctx); !done || err != nil {
		t.Fatalf("expire with a writable /etc/sonic: %v %v", done, err)
	}
	after, afterFiles = s.state()
	if !scopedEqual(db, after, HostTables...) || !bytes.Equal(files[snmpBootstrapPath], afterFiles[snmpBootstrapPath]) {
		t.Error("not restored")
	}
}

// The probe creates and removes a file; a missing or read-only directory
// fails it.
func TestWritableDirProbe(t *testing.T) {
	dir := t.TempDir()
	if err := writableDir(dir); err != nil {
		t.Fatal(err)
	}
	if entries, _ := os.ReadDir(dir); len(entries) != 0 {
		t.Errorf("probe left %v", entries)
	}
	if err := writableDir(filepath.Join(dir, "missing")); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("missing: %v", err)
	}
	if os.Geteuid() != 0 {
		ro := filepath.Join(dir, "ro")
		if err := os.Mkdir(ro, 0o500); err != nil {
			t.Fatal(err)
		}
		if err := writableDir(ro); err == nil {
			t.Error("read-only directory accepted")
		}
	}
}

// A write that fails names its file, and a directory it cannot write in is
// ErrDestinationNotWritable, as the refusal before a change.
func TestNativeWriteNamesTheDestination(t *testing.T) {
	n := &Native{}
	path := filepath.Join(t.TempDir(), "missing", "sonic-operator-management.json")
	err := n.write(path, []byte("{}"), 0o600)
	if !errors.Is(err, ErrNative) || !errors.Is(err, ErrDestinationNotWritable) || !strings.Contains(err.Error(), filepath.Dir(path)) {
		t.Errorf("write: %v", err)
	}
}

// On the host, a MAC change is one write unit that takes the link down,
// sets the address and brings it up again, not three units with a gap in
// which a deadline could leave eth0 down (kubermatic-labs/sonic-operator#183).
func TestMACChangeIsOneHostUnit(t *testing.T) {
	old := "02:00:00:00:00:99"
	m := validManagement()
	db := Database{"MGMT_INTERFACE": {"eth0|10.0.0.11/24": {"gwaddr": "10.0.0.1"}}}
	n := &Native{Load: func(context.Context) (Database, error) { return db, nil }, CAS: func(_ context.Context, _, after Database) error { db = after; return nil }, Save: func(context.Context) error { return nil }, WriteFile: func(string, []byte, os.FileMode) error { return nil }}
	var ran []string
	output := func(args []string) []byte {
		s := strings.Join(args, " ")
		ran = append(ran, s)
		switch {
		case s == "sonic-cfggen -d --print-data":
			return []byte(`{}`)
		case strings.HasPrefix(s, "sonic-cfggen"):
			return []byte("generated")
		case strings.Contains(s, "-j address"):
			return []byte(`[{"addr_info":[{"local":"10.0.0.11","prefixlen":24}]}]`)
		case strings.Contains(s, "-j"):
			return []byte(`[]`)
		}
		return nil
	}
	s, ctx := onTheHost(t, n, func(_ context.Context, args []string, _ []byte) ([]byte, error) { return output(args), nil })
	// The reads are answered through netlink, as on the switch.
	n.Programs = func(ctx context.Context, args []string, stdin []byte, stdout io.Writer) (bool, error) {
		if args[0] != "systemctl" && !slices.Contains(args, "-j") {
			return false, nil
		}
		_, _ = stdout.Write(output(args))
		return true, nil
	}
	if err := n.applyManagement(ctx, Snapshot{Management: m, ActiveMAC: old}, m, m.MAC); err != nil {
		t.Fatal(err)
	}
	var cycles []string
	for _, u := range s.Started() {
		path, argv, _ := nativeprog.ExecStartArgv(u.Props["ExecStart"])
		if path == "/usr/bin/python3" && len(argv) == 4 && argv[2] == nativeprog.SetMACScript {
			cycles = append(cycles, argv[3])
			if !strings.HasPrefix(u.Name, "sonic-operator-host-write-") || u.Props["PrivateNetwork"].Value() != false {
				t.Errorf("MAC unit %s: %v", u.Name, u.Props)
			}
		}
	}
	if !slices.Equal(cycles, []string{m.MAC}) {
		t.Errorf("MAC units %v", cycles)
	}
	for _, c := range ran {
		if strings.HasPrefix(c, "ip link set dev eth0 down") || strings.HasPrefix(c, "ip link set dev eth0 address") {
			t.Errorf("ran %q as its own unit", c)
		}
	}
	if need, _ := n.neededPrograms("Management", nil); !slices.Contains(need, "python3") {
		t.Error("python3 not checked for a management change")
	}
}
