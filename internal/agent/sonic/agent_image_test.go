// SPDX-License-Identifier: Apache-2.0

package sonic

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os/exec"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/godbus/dbus/v5"

	"github.com/kubermatic-labs/sonic-operator/internal/agent/nativeprog"
	"github.com/kubermatic-labs/sonic-operator/internal/agent/nativeprog/nativeprogtest"
)

// noCommands fails the test when a check would start a program. The agent
// image contains none: no ip, no docker CLI, no python3. It covers every
// command seam of the package and runProgram. runProgram itself never starts
// a program (it answers through the Docker Engine API, systemd's D-Bus API,
// netlink or an ICMP socket, or refuses); the hook sees every argv it is
// asked for. The traditional BGP host check runs python3 on the host as a
// systemd transient unit (host units); without them it is refused. Port
// breakout starts no program either (breakout_host_programs_test.go).
func noCommands(t *testing.T) context.Context {
	t.Helper()
	fail := func(cmd *exec.Cmd) ([]byte, error) {
		t.Errorf("unexpected command %v", cmd.Args)
		return nil, fmt.Errorf("unexpected command %v", cmd.Args)
	}
	ctx := t.Context()
	ctx = context.WithValue(ctx, routingCommandRunnerKey{}, routingCommandRunner(fail))
	ctx = context.WithValue(ctx, evpnCommandRunnerKey{}, evpnCommandRunner(fail))
	ctx = context.WithValue(ctx, mlagRunnerKey{}, mlagRunner(fail))
	ctx = context.WithValue(ctx, qosStageRunnerKey{}, qosStageRunner(fail))
	ctx = context.WithValue(ctx, bufferConsumerRunnerKey{}, bufferConsumerRunner(fail))
	return context.WithValue(ctx, programHookKey{}, func(args []string) error {
		t.Errorf("unexpected program %v", args)
		return fmt.Errorf("unexpected program %v", args)
	})
}

// dockerExecAny answers every exec in container bgp with answer(argv) and
// inspect of bgp, the way dockerd does, and records the argv.
func dockerExecAny(t *testing.T, answer func([]string) (string, int), seen *[]string) http.Handler {
	var mu sync.Mutex
	execs := map[string][]string{}
	mux := http.NewServeMux()
	mux.HandleFunc("POST /containers/bgp/exec", func(w http.ResponseWriter, r *http.Request) {
		var spec struct{ Cmd []string }
		if err := json.NewDecoder(r.Body).Decode(&spec); err != nil {
			t.Error(err)
		}
		mu.Lock()
		id := fmt.Sprintf("e%d", len(execs))
		execs[id] = spec.Cmd
		*seen = append(*seen, strings.Join(spec.Cmd[:min(2, len(spec.Cmd))], " "))
		mu.Unlock()
		w.WriteHeader(http.StatusCreated)
		_, _ = fmt.Fprintf(w, `{"Id":%q}`, id)
	})
	mux.HandleFunc("POST /exec/{id}/start", func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		argv := execs[r.PathValue("id")]
		mu.Unlock()
		out, _ := answer(argv)
		conn, buf, err := w.(http.Hijacker).Hijack()
		if err != nil {
			t.Error(err)
			return
		}
		defer func() { _ = conn.Close() }()
		_, _ = buf.WriteString("HTTP/1.1 200 OK\r\nContent-Type: application/vnd.docker.multiplexed-stream\r\n\r\n")
		_, _ = buf.Write(dockerFrame(1, out))
		_ = buf.Flush()
	})
	mux.HandleFunc("GET /exec/{id}/json", func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		argv := execs[r.PathValue("id")]
		mu.Unlock()
		_, code := answer(argv)
		_, _ = fmt.Fprintf(w, `{"Running":false,"ExitCode":%d}`, code)
	})
	mux.HandleFunc("GET /containers/bgp/json", func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`{"Id":"b9","State":{"Running":true,"StartedAt":"2026-12-18T01:02:03Z"},"Mounts":[{"Type":"bind","Source":"/etc/sonic/frr","Destination":"/etc/frr","RW":true}]}`))
	})
	return mux
}

// The FRR migration and traditional BGP evidence and the switch's saved
// configuration are read without a program: the bgp container through the
// Docker Engine API, systemd through D-Bus, routes and addresses through
// netlink, the saved configuration as a file. No program is on PATH here.
func TestNativePathsStartNoProgram(t *testing.T) {
	t.Setenv("PATH", t.TempDir())
	var execs []string
	docker := fakeDocker(t, dockerExecAny(t, func(argv []string) (string, int) {
		if slices.Equal(argv, []string{"supervisorctl", "status"}) {
			// supervisorctl exits 3 when a program has exited.
			return "bgpd RUNNING\nzsocket EXITED\n", 3
		}
		return "{}", 0
	}, &execs))
	s := &nativeprogtest.Systemd{Units: map[string]map[string]dbus.Variant{"bgp.service": {
		"Id": dbus.MakeVariant("bgp.service"), "ActiveState": dbus.MakeVariant("active"), "SubState": dbus.MakeVariant("running"),
		"Result": dbus.MakeVariant("success"), "InvocationID": dbus.MakeVariant([]byte{0x0a, 0xbc}),
	}}}
	ctx := withContainerAccess(nativeprog.WithEnv(t.Context(), s.Env(nativeprog.Env{Kernel: nativeprogtest.ManagementKernel()})), docker)
	for command := frrMigrationConfig; command <= frrMigrationAddresses; command++ {
		out, err := runFRRMigration(ctx, command)
		if err != nil || (len(out) == 0) != (command == frrMigrationRestart) {
			t.Errorf("FRR migration probe %d: %q %v", command, out, err)
		}
	}
	if out, _ := runFRRMigration(ctx, frrMigrationService); string(out) != "ActiveState=active\nSubState=running\nResult=success\nInvocationID=0abc\n" {
		t.Errorf("bgp.service %q", out)
	}
	if got := s.Recorded(); !slices.Contains(got, "RestartUnit bgp.service replace") {
		t.Errorf("systemd calls %q", got)
	}
	for _, args := range [][]string{{"docker", "exec", "bgp", "python3", "-c", "pass"}, {"docker", "inspect", "--format", "{{json .Mounts}}", "bgp"}} {
		if out, err := traditionalCommand(ctx, args...); err != nil || len(out) == 0 {
			t.Errorf("%v: %q %v", args, out, err)
		}
	}
	if len(execs) != 11 {
		t.Errorf("container commands %q", execs)
	}
	// Without host units the host check of traditional BGP needs python3
	// in the agent, and says so.
	if _, err := traditionalCommand(ctx, "python3", "-c", traditionalHostScript); err == nil || !strings.Contains(err.Error(), "agent image does not have") || !strings.Contains(err.Error(), "--host-unit-dir") {
		t.Errorf("host python3: %v", err)
	}
	// With host units it runs on the host, as a transient unit with the
	// network (CONFIG_DB may be read over TCP); any other script is refused.
	units, err := nativeprog.NewHostUnits(nativeprog.HostDir{Container: t.TempDir() + "/units", Host: "/var/lib/sonic-operator-host-units"})
	if err != nil {
		t.Fatal(err)
	}
	s.Host = func(_ string, props map[string]dbus.Variant, _ []byte) ([]byte, int, string) {
		path, argv, _ := nativeprog.ExecStartArgv(props["ExecStart"])
		if path != "/usr/bin/python3" || len(argv) != 3 || argv[2] != traditionalHostScript || props["PrivateNetwork"].Value() != false {
			t.Errorf("host unit %s %q %v", path, argv, props["PrivateNetwork"])
		}
		return []byte(traditionalHostDigest + "\n"), 0, ""
	}
	s.HostRoot = func(p string) string { return units.Dir().Container + strings.TrimPrefix(p, units.Dir().Host) }
	onHost := withHostUnits(ctx, units)
	if out, err := traditionalCommand(onHost, "python3", "-c", traditionalHostScript); err != nil || strings.TrimSpace(string(out)) != traditionalHostDigest {
		t.Errorf("host python3 as a unit: %q %v", out, err)
	}
	if _, err := traditionalCommand(onHost, "python3", "-c", "pass"); err == nil {
		t.Error("an unregistered script ran on the host")
	}
	if len(s.Started()) != 1 {
		t.Errorf("host units %d", len(s.Started()))
	}
	m := &SonicAgent{readSavedPortConfig: func() ([]byte, error) { return []byte(`{}`), nil }}
	if persisted, err := traditionalPersistence(ctx, m, routingBGPSpec{}); err != nil || persisted {
		t.Errorf("saved configuration: %v %v", persisted, err)
	}
	m.readSavedPortConfig = func() ([]byte, error) { return nil, errors.New("gone") }
	if _, err := traditionalPersistence(ctx, m, routingBGPSpec{}); err == nil {
		t.Error("an unreadable saved configuration passed")
	}

	// Without container access the reason stays the fixed diagnostic and
	// names the missing access.
	off := nativeprog.WithEnv(t.Context(), s.Env(nativeprog.Env{Kernel: nativeprogtest.ManagementKernel()}))
	_, err = runFRRMigration(off, frrMigrationConfig)
	if !errors.Is(err, ErrContainerAccessOff) || frrMigrationReason(err) != "RunningConfigReadFailed" {
		t.Errorf("without container access: %v (%s)", err, frrMigrationReason(err))
	}
	if _, err := runFRRMigration(off, frrMigrationKernel4); err != nil {
		t.Errorf("kernel routes need no container: %v", err)
	}
	if _, err := traditionalCommand(off, "docker", "exec", "bgp", "python3", "-c", "pass"); !errors.Is(err, ErrContainerAccessOff) {
		t.Errorf("traditional without container access: %v", err)
	}
}

// Every fixed argv of the FRR migration and BGP checks is answered without
// starting a program: through the Docker Engine API, or by nativeprog
// (systemd over D-Bus, netlink). A new argv that is neither would fail only
// on a switch, where runProgram refuses it as "not in the agent image".
func TestFRRMigrationArgvNeedsNoProgram(t *testing.T) {
	for command := frrMigrationConfig; command <= frrMigrationStartLimitProbe; command++ {
		argv := frrMigrationArgv(command)
		if argv == nil {
			t.Errorf("command %d has no argv", command)
			continue
		}
		if !dockerForm(argv) && !nativeprog.Handles(argv) {
			t.Errorf("command %d: %q needs a program the agent image does not have", command, argv)
		}
	}
}
