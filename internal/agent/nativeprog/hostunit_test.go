// SPDX-License-Identifier: Apache-2.0

package nativeprog_test

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/godbus/dbus/v5"

	"github.com/kubermatic-labs/sonic-operator/internal/agent/nativeprog"
	"github.com/kubermatic-labs/sonic-operator/internal/agent/nativeprog/nativeprogtest"
)

const testScript = "print('probe')"

func init() {
	nativeprog.AllowHostScript(testScript, func(a []string) bool { return len(a) == 1 && a[0] == "chrony" }, false)
}

// hostUnits returns a runner whose directory the host sees at /host-units,
// and a fake systemd that maps that path back.
func hostUnits(t *testing.T, run func(unit string, argv []string, stdin []byte) ([]byte, int, string)) (*nativeprog.HostUnits, *nativeprogtest.Systemd, context.Context) {
	t.Helper()
	dir := filepath.Join(t.TempDir(), "units")
	h, err := nativeprog.NewHostUnits(nativeprog.HostDir{Container: dir, Host: "/host-units"})
	if err != nil {
		t.Fatal(err)
	}
	s := &nativeprogtest.Systemd{HostRoot: func(p string) string {
		rel, ok := strings.CutPrefix(p, "/host-units/")
		if !ok {
			t.Errorf("host path %s outside the host unit directory", p)
			return "/nonexistent"
		}
		return filepath.Join(dir, rel)
	}}
	s.Host = func(unit string, props map[string]dbus.Variant, stdin []byte) ([]byte, int, string) {
		_, argv, ok := nativeprog.ExecStartArgv(props["ExecStart"])
		if !ok {
			t.Errorf("%s: ExecStart %v", unit, props["ExecStart"])
		}
		return run(unit, argv, stdin)
	}
	return h, s, nativeprog.WithEnv(t.Context(), s.Env(nativeprog.Env{}))
}

func TestHostUnitRunsTheProgramOnTheHost(t *testing.T) {
	h, s, ctx := hostUnits(t, func(_ string, argv []string, stdin []byte) ([]byte, int, string) {
		return append([]byte(strings.Join(argv, " ")+"\n"), stdin...), 0, ""
	})
	var out bytes.Buffer
	if err := h.Run(ctx, []string{"sonic-cfggen", "-j", "/dev/stdin", "-t", "/usr/share/sonic/templates/chrony.conf.j2"}, []byte("{}"), &out); err != nil {
		t.Fatal(err)
	}
	if out.String() != "/usr/local/bin/sonic-cfggen -j /dev/stdin -t /usr/share/sonic/templates/chrony.conf.j2\n{}" {
		t.Errorf("stdout %q", out.String())
	}
	units := s.Started()
	if len(units) != 1 {
		t.Fatalf("units %v", units)
	}
	u := units[0]
	if !strings.HasPrefix(u.Name, "sonic-operator-host-soniccfggen-") || !strings.HasSuffix(u.Name, ".service") {
		t.Errorf("unit name %s", u.Name)
	}
	want := map[string]any{
		"Type": "oneshot", "CollectMode": "inactive-or-failed", "ProtectSystem": "strict", "ProtectHome": "read-only",
		"NoNewPrivileges": true, "PrivateTmp": true, "PrivateNetwork": true,
		"StandardInputFile": "/host-units/" + u.Name + "/stdin", "StandardOutputFile": "/host-units/" + u.Name + "/stdout",
		"StandardErrorFile": "/host-units/" + u.Name + "/stderr", "TimeoutStartUSec": uint64(60e6), "RuntimeMaxUSec": uint64(60e6),
	}
	for k, v := range want {
		if got := u.Props[k].Value(); got != v {
			t.Errorf("%s = %v, want %v", k, got, v)
		}
	}
	if rw, _ := u.Props["ReadWritePaths"].Value().([]string); !slices.Equal(rw, []string{"/host-units/" + u.Name}) {
		t.Errorf("ReadWritePaths %v", rw)
	}
	// The unit's files are gone.
	entries, _ := os.ReadDir(h.Dir().Container)
	if len(entries) != 0 {
		t.Errorf("left %v", entries)
	}

	// CONFIG_DB and the ip writes keep the host's network; a write is not
	// sandboxed from the network but is from the file system.
	for _, args := range [][]string{{"sonic-cfggen", "-d", "--print-data"}, {"ip", "link", "set", "dev", "eth0", "down"}, {"chronyc", "-c", "-N", "sources"}} {
		if err := h.Run(ctx, args, nil, &out); err != nil {
			t.Fatal(err)
		}
		u := s.Started()[len(s.Started())-1]
		if u.Props["PrivateNetwork"].Value() != false || u.Props["ProtectSystem"].Value() != "strict" {
			t.Errorf("%v: %v", args, u.Props)
		}
	}
	if err := h.Run(ctx, []string{"python3", "-c", testScript, "chrony"}, nil, &out); err != nil {
		t.Fatal(err)
	}
	if u := s.Started()[len(s.Started())-1]; u.Props["PrivateNetwork"].Value() != true {
		t.Errorf("probe has the network")
	}
}

// A file the agent writes in its directory is named to the host by its
// host path.
func TestHostUnitMapsInputFiles(t *testing.T) {
	var got []string
	h, _, ctx := hostUnits(t, func(_ string, argv []string, _ []byte) ([]byte, int, string) {
		got = argv
		return nil, 0, ""
	})
	p, remove, err := h.InputFile([]byte("template"))
	if err != nil {
		t.Fatal(err)
	}
	defer remove()
	if err := h.Run(ctx, []string{"sonic-cfggen", "-j", "/dev/stdin", "-t", p}, nil, &bytes.Buffer{}); err != nil {
		t.Fatal(err)
	}
	if want := "/host-units/" + filepath.Base(p); got[len(got)-1] != want {
		t.Errorf("template %s, want %s", got[len(got)-1], want)
	}
	d := nativeprog.HostDir{Container: "/c/units", Host: "/var/lib/units"}
	for p, want := range map[string]string{"/c/units/a/b": "/var/lib/units/a/b", "/c/units": "", "/c/unitsx/a": "", "/c/units/../x": "", "c/units/a": ""} {
		if got, ok := d.HostPath(p); got != want || ok != (want != "") {
			t.Errorf("HostPath(%s) = %s %v", p, got, ok)
		}
	}
}

func TestHostUnitAllowlist(t *testing.T) {
	h, s, ctx := hostUnits(t, func(string, []string, []byte) ([]byte, int, string) { return nil, 0, "" })
	for _, args := range [][]string{
		{"docker", "exec", "snmp", "true"},
		{"/usr/bin/python3", "-c", testScript, "chrony"},
		{"python3", "-c", "import os; os.system('x')"},
		{"python3", "-c", testScript, "other"},
		{"python3", testScript},
		{"sonic-cfggen", "-j", "/dev/stdin", "-t", "/etc/shadow"},
		{"sonic-cfggen", "-j", "/dev/stdin", "-t", "/usr/share/sonic/templates/../../../etc/shadow"},
		{"sonic-cfggen", "-d", "--write-to-db"},
		{"chronyd", "-q"},
		{"ip", "link", "set", "dev", "eth1", "down"},
		{"ip", "link", "set", "dev", "eth0", "address", "not-a-mac"},
		{"ip", "-4", "address", "replace", "2001:db8::1/64", "dev", "eth0"},
		{"ip", "-4", "route", "replace", "192.0.2.1/24", "dev", "eth0", "table", "default"},
		{"ip", "-4", "route", "replace", "192.0.2.0/24", "dev", "eth0", "table", "main"},
		{"ip", "-4", "rule", "add", "priority", "1", "from", "192.0.2.1", "table", "default"},
		{"ip", "netns", "exec", "x", "sh"},
		{"ip", "-4", "route", "del", "default", "dev", "eth0", "table", "default", "via", "192.0.2.0/24", "metric", "201"},
		{"ip", "-4", "rule", "add", "priority", "32765", "from", "2001:db8::1", "table", "default"},
		{"ip", "-5", "link", "set", "dev", "eth0", "up"},
		{"ip", "link", "set", "dev", "eth0", "up", "extra"},
		{"test", "-x", "/bin/sh"},
		{"test", "-f", "/usr/bin/python3"},
		{"sh", "-c", "true"},
		{},
	} {
		if err := h.Run(ctx, args, nil, &bytes.Buffer{}); !errors.Is(err, nativeprog.ErrNotAllowed) {
			t.Errorf("%q: %v", args, err)
		}
	}
	for _, args := range [][]string{
		{"ip", "link", "set", "dev", "eth0", "address", "02:00:00:00:00:99"},
		{"ip", "-6", "address", "replace", "2001:db8::1/64", "dev", "eth0"},
		{"ip", "-4", "address", "del", "192.0.2.10/24", "dev", "eth0"},
		{"ip", "-4", "route", "replace", "192.0.2.0/24", "dev", "eth0", "table", "default"},
		{"ip", "-4", "route", "replace", "default", "via", "192.0.2.1", "dev", "eth0", "table", "default", "metric", "201"},
		{"ip", "-4", "route", "del", "default", "dev", "eth0", "table", "default", "via", "192.0.2.1", "metric", "201"},
		{"ip", "-6", "route", "del", "2001:db8::/64", "dev", "eth0", "table", "default"},
		{"ip", "-4", "route", "del", "default", "dev", "eth0", "table", "default"},
		{"ip", "-4", "route", "del", "192.0.2.0/24", "dev", "eth0", "table", "default", "via", "192.0.2.1", "metric", "201"},
		{"ip", "link", "set", "dev", "eth0", "down"},
		{"ip", "-4", "rule", "add", "priority", "32765", "from", "192.0.2.10", "table", "default"},
		{"ip", "-6", "rule", "del", "priority", "32765", "from", "2001:db8::1", "table", "default"},
		{"test", "-x", "/usr/sbin/chronyd"},
		{"ntpq", "-pn"},
		{"chronyd", "-p", "-f", "/dev/stdin"},
	} {
		if !h.Allowed(args) {
			t.Errorf("%q refused", args)
		}
	}
	if len(s.Started()) != 0 {
		t.Errorf("started %v", s.Started())
	}
}

func TestHostUnitFailures(t *testing.T) {
	status, result := 0, ""
	h, s, ctx := hostUnits(t, func(string, []string, []byte) ([]byte, int, string) { return []byte("partial"), status, result })
	run := func() error {
		return h.Run(ctx, []string{"ntpq", "-pn"}, nil, &bytes.Buffer{})
	}
	status = 1
	var unit *nativeprog.HostUnitError
	if err := run(); !errors.As(err, &unit) || unit.ExitCode() != 1 || !strings.Contains(err.Error(), "/usr/bin/ntpq exited with status 1") {
		t.Errorf("exit status: %v", err)
	}
	status = 203
	if err := run(); !errors.As(err, &unit) || !strings.Contains(err.Error(), "/usr/bin/ntpq is not on the host") {
		t.Errorf("missing program: %v", err)
	}
	status, result = 0, "timeout"
	if err := run(); !errors.As(err, &unit) || unit.ExitCode() != -1 || !strings.Contains(err.Error(), "ended with timeout") {
		t.Errorf("timeout: %v", err)
	}
	// A unit whose result never arrives is stopped when the caller gives up.
	status, result = 0, "hang"
	short, cancel := context.WithTimeout(ctx, 200*time.Millisecond)
	defer cancel()
	start := time.Now()
	err := h.Run(short, []string{"ntpq", "-pn"}, nil, &bytes.Buffer{})
	if !errors.Is(err, context.DeadlineExceeded) || time.Since(start) > 3*time.Second {
		t.Errorf("hang: %v after %v", err, time.Since(start))
	}
	last := s.Started()[len(s.Started())-1]
	if got := last.Props["TimeoutStartUSec"].Value().(uint64); got != uint64(time.Second/time.Microsecond) {
		t.Errorf("timeout of a unit under a short deadline: %d", got)
	}
	if !slices.Contains(s.Recorded(), "StopUnit "+last.Name+" replace") {
		t.Errorf("not stopped: %v", s.Recorded())
	}
}

// A write starts only after every host unit of an earlier agent process
// has ended; the directories of ended units are removed.
func TestHostUnitWriteWaitsForEarlierUnits(t *testing.T) {
	var mu sync.Mutex
	var started time.Time
	h, s, ctx := hostUnits(t, func(string, []string, []byte) ([]byte, int, string) {
		mu.Lock()
		started = time.Now()
		mu.Unlock()
		return nil, 0, ""
	})
	stale := filepath.Join(h.Dir().Container, "sonic-operator-host-ip-0000000000000000.service")
	running := filepath.Join(h.Dir().Container, "sonic-operator-host-ip-1111111111111111.service")
	for _, d := range []string{stale, running} {
		if err := os.Mkdir(d, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	s.SetRunning(filepath.Base(running))
	ended := make(chan time.Time, 1)
	go func() {
		time.Sleep(300 * time.Millisecond)
		ended <- time.Now()
		s.SetRunning()
	}()
	if err := h.Run(ctx, []string{"ip", "link", "set", "dev", "eth0", "up"}, nil, &bytes.Buffer{}); err != nil {
		t.Fatal(err)
	}
	end := <-ended
	mu.Lock()
	defer mu.Unlock()
	if started.Before(end) {
		t.Errorf("the write started %v before the earlier unit ended", end.Sub(started))
	}
	if _, err := os.Stat(stale); !os.IsNotExist(err) {
		t.Errorf("stale directory: %v", err)
	}
	if _, err := os.Stat(running); err != nil {
		t.Errorf("running unit's directory removed: %v", err)
	}
	// A write that cannot wait for an earlier unit is not started.
	s.SetRunning(filepath.Base(running))
	short, cancel := context.WithTimeout(ctx, 200*time.Millisecond)
	defer cancel()
	n := len(s.Started())
	if err := h.Run(short, []string{"ip", "link", "set", "dev", "eth0", "up"}, nil, &bytes.Buffer{}); err == nil || len(s.Started()) != n {
		t.Errorf("write next to a running unit: %v", err)
	}
}

func TestHostUnitMissingPrograms(t *testing.T) {
	h, _, ctx := hostUnits(t, func(_ string, argv []string, _ []byte) ([]byte, int, string) {
		if argv[0] != "/usr/bin/test" {
			t.Errorf("argv %v", argv)
		}
		if argv[2] == "/usr/bin/chronyc" || argv[2] == "/bin/ip" {
			return nil, 1, ""
		}
		return nil, 0, ""
	})
	missing, err := h.Missing(ctx, []string{"sonic-cfggen", "chronyc", "python3", "ip"})
	if err != nil || !slices.Equal(missing, []string{"chronyc", "ip"}) {
		t.Errorf("missing %v %v", missing, err)
	}
	if _, err := h.Missing(ctx, []string{"docker"}); !errors.Is(err, nativeprog.ErrNotAllowed) {
		t.Errorf("docker: %v", err)
	}
	// Without test on the host nothing is known.
	h, _, ctx = hostUnits(t, func(string, []string, []byte) ([]byte, int, string) { return nil, 203, "" })
	if _, err := h.Missing(ctx, []string{"ip"}); err == nil {
		t.Error("no test on the host")
	}
}

// chronyd -p reads the candidate configuration through a pipe from python3:
// chronyd's AppArmor profile would deny it the unit's stdin file.
func TestHostUnitChronydCheckThroughPipe(t *testing.T) {
	h, s, ctx := hostUnits(t, func(_ string, argv []string, stdin []byte) ([]byte, int, string) {
		if len(argv) != 3 || argv[0] != "/usr/bin/python3" || argv[1] != "-c" || argv[2] != nativeprog.ChronydCheckScript || string(stdin) != "server 192.0.2.1" {
			t.Errorf("argv %q stdin %q", argv, stdin)
		}
		return []byte("server 192.0.2.1\n"), 0, ""
	})
	var out bytes.Buffer
	if err := h.Run(ctx, []string{"chronyd", "-p", "-f", "/dev/stdin"}, []byte("server 192.0.2.1"), &out); err != nil || out.String() != "server 192.0.2.1\n" {
		t.Fatalf("%q %v", out.String(), err)
	}
	u := s.Started()[0]
	if !strings.Contains(u.Name, "-chronyd-") || u.Props["PrivateNetwork"].Value() != true {
		t.Errorf("unit %s %v", u.Name, u.Props["PrivateNetwork"])
	}
}

// A write waits only for earlier write units: a read unit of another
// request (a slow sonic-cfggen, say) does not hold it up, so a deadline
// does not run out between two writes of one change
// (kubermatic-labs/sonic-operator#183).
func TestHostUnitWriteDoesNotWaitForReads(t *testing.T) {
	h, s, ctx := hostUnits(t, func(string, []string, []byte) ([]byte, int, string) { return nil, 0, "" })
	s.SetRunning("sonic-operator-host-sonicfggen-2222222222222222.service", "sonic-operator-host-python3-3333333333333333.service")
	short, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	start := time.Now()
	if err := h.Run(short, []string{"ip", "link", "set", "dev", "eth0", "up"}, nil, &bytes.Buffer{}); err != nil || time.Since(start) > time.Second {
		t.Fatalf("write next to read units: %v after %v", err, time.Since(start))
	}
	write := s.Started()[len(s.Started())-1].Name
	if !strings.HasPrefix(write, "sonic-operator-host-write-ip-") {
		t.Errorf("write unit name %s", write)
	}
	// An earlier write unit, of this name or of an earlier agent version,
	// is waited for.
	for _, running := range []string{write, "sonic-operator-host-ip-4444444444444444.service"} {
		s.SetRunning(running)
		short, cancel := context.WithTimeout(ctx, 200*time.Millisecond)
		n := len(s.Started())
		if err := h.Run(short, []string{"python3", "-c", nativeprog.SetMACScript, "02:00:00:00:00:99"}, nil, &bytes.Buffer{}); !errors.Is(err, context.DeadlineExceeded) || len(s.Started()) != n {
			t.Errorf("write next to the write unit %s: %v", running, err)
		}
		cancel()
	}
	// A read does not wait at all.
	s.SetRunning(write)
	if err := h.Run(ctx, []string{"ntpq", "-pn"}, nil, &bytes.Buffer{}); err != nil {
		t.Fatal(err)
	}
	if read := s.Started()[len(s.Started())-1].Name; !strings.HasPrefix(read, "sonic-operator-host-ntpq-") {
		t.Errorf("read unit name %s", read)
	}
}

// The MAC change is one write unit: python3 with SetMACScript and a MAC
// address, nothing else.
func TestHostUnitSetMAC(t *testing.T) {
	h, s, ctx := hostUnits(t, func(_ string, argv []string, _ []byte) ([]byte, int, string) {
		if len(argv) > 0 && argv[0] == "/bin/ip" {
			return nil, 0, ""
		}
		if len(argv) != 4 || argv[0] != "/usr/bin/python3" || argv[2] != nativeprog.SetMACScript || argv[3] != "02:00:00:00:00:99" {
			t.Errorf("argv %q", argv)
		}
		return nil, 0, ""
	})
	for _, args := range [][]string{
		{"python3", "-c", nativeprog.SetMACScript},
		{"python3", "-c", nativeprog.SetMACScript, "not-a-mac"},
		{"python3", "-c", nativeprog.SetMACScript, "02:00:00:00:00:99", "eth1"},
		{"python3", "-c", nativeprog.SetMACScript + " ", "02:00:00:00:00:99"},
	} {
		if err := h.Run(ctx, args, nil, &bytes.Buffer{}); !errors.Is(err, nativeprog.ErrNotAllowed) {
			t.Errorf("%q: %v", args[3:], err)
		}
	}
	if err := h.Run(ctx, []string{"python3", "-c", nativeprog.SetMACScript, "02:00:00:00:00:99"}, nil, &bytes.Buffer{}); err != nil {
		t.Fatal(err)
	}
	u := s.Started()[0]
	if !strings.HasPrefix(u.Name, "sonic-operator-host-write-python3-") || u.Props["PrivateNetwork"].Value() != false || u.Props["ProtectSystem"].Value() != "strict" {
		t.Errorf("unit %s: %v", u.Name, u.Props)
	}
	// It ignores SIGTERM until its three 5 s steps ended: its own stop
	// timeout, not the host's default, bounds when systemd sends SIGKILL.
	if got := u.Props["TimeoutStopUSec"].Value(); got != uint64(20e6) {
		t.Errorf("TimeoutStopUSec %v, want 20 s", got)
	}
	if err := h.Run(ctx, []string{"ip", "link", "set", "dev", "eth0", "up"}, nil, &bytes.Buffer{}); err != nil {
		t.Fatal(err)
	}
	if v, ok := s.Started()[1].Props["TimeoutStopUSec"]; ok {
		t.Errorf("ip unit has TimeoutStopUSec %v", v)
	}
}

// The host unit directory is the agent's own: a shared directory is refused,
// and an existing directory is never made private when it holds files or
// has a sticky bit, so a misconfigured flag cannot change /tmp or /var/lib.
func TestHostUnitDirectoryMustBeTheAgents(t *testing.T) {
	for _, p := range []string{"/tmp", "/var/lib", "/var/tmp", "/etc/sonic", "/run"} {
		if _, err := nativeprog.NewHostUnits(nativeprog.HostDir{Container: p, Host: p}); err == nil || !strings.Contains(err.Error(), "shared system directory") {
			t.Errorf("%s: %v", p, err)
		}
		if _, err := nativeprog.NewHostUnits(nativeprog.HostDir{Container: "/var/lib/sonic-operator-host-units-test-nonexistent/x", Host: p}); err == nil {
			t.Errorf("host %s accepted", p)
		}
	}

	base := t.TempDir()
	// A shared directory: other files, mode 0755. Refused and unchanged.
	shared := filepath.Join(base, "shared")
	if err := os.Mkdir(shared, 0o755); err != nil {
		t.Fatal(err)
	}
	foreign := filepath.Join(shared, "sonic-operator-host-foreign")
	if err := os.WriteFile(foreign, []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(shared, 0o755); err != nil {
		t.Fatal(err)
	}
	if _, err := nativeprog.NewHostUnits(nativeprog.HostDir{Container: shared, Host: shared}); err == nil || !strings.Contains(err.Error(), "not empty") {
		t.Errorf("shared directory: %v", err)
	}
	if info, _ := os.Stat(shared); info.Mode().Perm() != 0o755 {
		t.Errorf("shared directory mode changed to %s", info.Mode())
	}
	if _, err := os.Stat(foreign); err != nil {
		t.Errorf("foreign file: %v", err)
	}

	// A sticky directory (as /tmp), even empty: refused and unchanged.
	sticky := filepath.Join(base, "sticky")
	if err := os.Mkdir(sticky, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(sticky, 0o777|os.ModeSticky); err != nil {
		t.Fatal(err)
	}
	if _, err := nativeprog.NewHostUnits(nativeprog.HostDir{Container: sticky, Host: sticky}); err == nil {
		t.Errorf("sticky directory accepted")
	}
	if info, _ := os.Stat(sticky); info.Mode()&os.ModeSticky == 0 {
		t.Errorf("sticky bit removed: %s", info.Mode())
	}

	// A link to a directory: refused.
	link := filepath.Join(base, "link")
	if err := os.Symlink(shared, link); err != nil {
		t.Fatal(err)
	}
	if _, err := nativeprog.NewHostUnits(nativeprog.HostDir{Container: link, Host: link}); err == nil {
		t.Errorf("link accepted")
	}

	// An empty directory a container runtime created (0755): made private.
	fresh := filepath.Join(base, "fresh")
	if err := os.Mkdir(fresh, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(fresh, 0o755); err != nil {
		t.Fatal(err)
	}
	if _, err := nativeprog.NewHostUnits(nativeprog.HostDir{Container: fresh, Host: fresh}); err != nil {
		t.Fatal(err)
	}
	if info, _ := os.Stat(fresh); info.Mode().Perm() != 0o700 {
		t.Errorf("fresh directory mode %s", info.Mode())
	}
	// The agent's own directory, 0700 with files: used as it is.
	if err := os.WriteFile(filepath.Join(fresh, ".input-1"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := nativeprog.NewHostUnits(nativeprog.HostDir{Container: fresh, Host: fresh}); err != nil {
		t.Fatal(err)
	}
}

// A directory swapped for a link after the check: the checks and the chmod go
// through the directory that was checked, never through the link, so the
// link's target is not made private. The swap itself is refused.
func TestHostUnitDirectorySwappedForALink(t *testing.T) {
	base := t.TempDir()
	dir := filepath.Join(base, "units")
	target := filepath.Join(base, "target")
	for _, p := range []string{dir, target} {
		if err := os.Mkdir(p, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.Chmod(p, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	defer nativeprog.SetHostDirCheckedHook(func() {
		if err := os.Rename(dir, dir+".checked"); err != nil {
			t.Error(err)
		}
		if err := os.Symlink(target, dir); err != nil {
			t.Error(err)
		}
	})()
	if _, err := nativeprog.NewHostUnits(nativeprog.HostDir{Container: dir, Host: dir}); err == nil || !strings.Contains(err.Error(), "replaced") {
		t.Errorf("swapped directory: %v", err)
	}
	if info, _ := os.Stat(target); info.Mode().Perm() != 0o755 {
		t.Errorf("link target mode changed to %s", info.Mode())
	}
}

// Directories of others under /home, /etc and /root are refused, not only
// the exact shared directories: the ZTP script would make one root's and
// private.
func TestHostUnitDirectoryUnderHomeEtcRoot(t *testing.T) {
	for _, p := range []string{"/home/admin", "/home/admin/units", "/etc/sonic-operator/units", "/root/units", "/root"} {
		if !nativeprog.SharedDir(p) {
			t.Errorf("%s: not refused", p)
		}
		if _, err := nativeprog.NewHostUnits(nativeprog.HostDir{Container: "/var/lib/sonic-operator-host-units-test-nonexistent", Host: p}); err == nil || !strings.Contains(err.Error(), "shared system directory") {
			t.Errorf("host %s: %v", p, err)
		}
	}
	// The directories switches use today stay accepted.
	for _, p := range []string{"/var/lib/sonic-operator-host-units", "/var/lib/units", "/srv/units", "/units", "/homes", "/etcd/units"} {
		if nativeprog.SharedDir(p) {
			t.Errorf("%s: refused", p)
		}
	}
}

// sonic-cfggen renders, as root, only a template of the host or a file
// InputFile wrote: not another unit's stdin or output in the directory.
func TestHostUnitTemplateIsAnInputFile(t *testing.T) {
	h, s, ctx := hostUnits(t, func(string, []string, []byte) ([]byte, int, string) { return nil, 0, "" })
	dir := h.Dir().Container
	unitDir := filepath.Join(dir, "sonic-operator-host-python3-0000000000000000.service")
	if err := os.Mkdir(unitDir, 0o700); err != nil {
		t.Fatal(err)
	}
	for _, p := range []string{
		filepath.Join(unitDir, "stdin"),
		filepath.Join(unitDir, ".input-1"),
		filepath.Join(dir, "stdin"),
		filepath.Join(dir, "x.input-1"),
		dir + "/./.input-1",
		dir + "/.input-1/../stdin",
		dir,
	} {
		if err := h.Run(ctx, []string{"sonic-cfggen", "-j", "/dev/stdin", "-t", p}, nil, &bytes.Buffer{}); !errors.Is(err, nativeprog.ErrNotAllowed) {
			t.Errorf("template %s: %v", p, err)
		}
	}
	if len(s.Started()) != 0 {
		t.Errorf("started %v", s.Started())
	}
	if !h.Allowed([]string{"sonic-cfggen", "-j", "/dev/stdin", "-t", filepath.Join(dir, ".input-1")}) {
		t.Errorf("input file refused")
	}
}
