// SPDX-License-Identifier: Apache-2.0

package sonic

import (
	"archive/tar"
	"bytes"
	"context"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/godbus/dbus/v5"

	"github.com/kubermatic-labs/sonic-operator/internal/agent/nativeprog"
	"github.com/kubermatic-labs/sonic-operator/internal/agent/nativeprog/nativeprogtest"
)

var dockerTestSockets atomic.Int64

// fakeDocker serves handler on an abstract Unix socket, as dockerd does on
// /var/run/docker.sock, and returns a client for it.
func fakeDocker(t *testing.T, handler http.Handler) *dockerClient {
	t.Helper()
	socket := fmt.Sprintf("@sonic-agent-docker-test-%d-%d", os.Getpid(), dockerTestSockets.Add(1))
	l, err := net.Listen("unix", socket)
	if err != nil {
		t.Fatal(err)
	}
	server := &http.Server{Handler: handler, ReadHeaderTimeout: 5 * time.Second}
	go func() { _ = server.Serve(l) }()
	t.Cleanup(func() { _ = server.Close() })
	return newDockerClient(socket)
}

// dockerFrame is one frame of the multiplexed stream of an exec.
func dockerFrame(stream byte, payload string) []byte {
	header := make([]byte, 8)
	header[0] = stream
	binary.BigEndian.PutUint32(header[4:], uint32(len(payload)))
	return append(header, payload...)
}

// dockerExecAPI answers one exec of argv in container bgp with frames and exit
// code, the way dockerd does: the start request takes over the connection.
func dockerExecAPI(t *testing.T, argv []string, frames [][]byte, code int) http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("POST /containers/{name}/exec", func(w http.ResponseWriter, r *http.Request) {
		if r.PathValue("name") != "bgp" {
			w.WriteHeader(http.StatusNotFound)
			_, _ = w.Write([]byte(`{"message":"No such container"}`))
			return
		}
		var spec struct {
			Cmd               []string
			AttachStdout, Tty bool
			Privileged        bool
		}
		if err := json.NewDecoder(r.Body).Decode(&spec); err != nil || !reflect.DeepEqual(spec.Cmd, argv) || !spec.AttachStdout || spec.Tty || spec.Privileged {
			t.Errorf("exec spec %+v: %v", spec, err)
		}
		w.WriteHeader(http.StatusCreated)
		_, _ = w.Write([]byte(`{"Id":"e1"}`))
	})
	mux.HandleFunc("POST /exec/e1/start", func(w http.ResponseWriter, _ *http.Request) {
		conn, buf, err := w.(http.Hijacker).Hijack()
		if err != nil {
			t.Error(err)
			return
		}
		defer func() { _ = conn.Close() }()
		_, _ = buf.WriteString("HTTP/1.1 200 OK\r\nContent-Type: application/vnd.docker.multiplexed-stream\r\n\r\n")
		for _, f := range frames {
			_, _ = buf.Write(f)
		}
		_ = buf.Flush()
	})
	mux.HandleFunc("GET /exec/e1/json", func(w http.ResponseWriter, _ *http.Request) {
		_, _ = fmt.Fprintf(w, `{"Running":false,"ExitCode":%d}`, code)
	})
	return mux
}

func TestRunProgramRefusesProgramsNotInImage(t *testing.T) {
	t.Parallel()
	for _, args := range [][]string{
		{"ip", "link", "set", "dev", "Loopback0", "up"},
		{"python3", "-c", "print(1)"},
		{"systemctl", "enable", "dhcp_relay.service"},
		{"cat", "/etc/sonic/config_db.json"},
		{"docker", "ps"},
		{"docker", "exec", "-i", "snmp", "sonic-cfggen"},
		{"docker", "cp", "-a", "-", "abc:/etc/snmp"},
		{},
	} {
		var out bytes.Buffer
		err := runProgram(withContainerAccess(t.Context(), newDockerClient("@unused")), args, &out)
		if err == nil || out.Len() != 0 {
			t.Fatalf("%v: started a program that is not in the image: %v", args, err)
		}
	}
}

func TestRunProgramWithoutContainerAccess(t *testing.T) {
	t.Parallel()
	for _, ctx := range []context.Context{t.Context(), withContainerAccess(t.Context(), nil)} {
		for _, args := range [][]string{
			{"docker", "exec", "bgp", "vtysh", "-c", "show running-config"},
			{"docker", "inspect", "--format", "{{json .Id}}", "dhcp_relay"},
			{"docker", "cp", "-L", "abc:/etc/snmp/snmpd.conf", "-"},
			{"docker", "start", "abc"},
		} {
			err := runProgram(ctx, args, &bytes.Buffer{})
			if !errors.Is(err, ErrContainerAccessOff) || !strings.Contains(err.Error(), "-sonic-container-socket") {
				t.Fatalf("%v: %v", args, err)
			}
		}
	}
}

func TestDockerExec(t *testing.T) {
	t.Parallel()
	argv := []string{"supervisorctl", "status"}
	frames := [][]byte{dockerFrame(1, "bgpd RUNNING\n"), dockerFrame(2, "a password on stderr\n"), dockerFrame(1, "zebra STOPPED\n")}
	c := fakeDocker(t, dockerExecAPI(t, argv, frames, 3))
	ctx := withContainerAccess(t.Context(), c)
	var out routingBoundedOutput
	err := runProgram(ctx, append([]string{"docker", "exec", "bgp"}, argv...), &out)
	if code, ok := exitCode(err); !ok || code != 3 {
		t.Fatalf("exit status: %v", err)
	}
	if out.buffer.String() != "bgpd RUNNING\nzebra STOPPED\n" {
		t.Fatalf("stdout %q", out.buffer.String())
	}
	// supervisorctl exits 3 when a program is not running; the EVPN
	// check reads that from the exit status.
	if evpnSupervisorError(out.buffer.Bytes(), err) == nil {
		t.Fatal("a stopped zebra passed")
	}

	ok := fakeDocker(t, dockerExecAPI(t, argv, [][]byte{dockerFrame(1, "bgpd RUNNING\n")}, 0))
	out = routingBoundedOutput{}
	if err := runProgram(withContainerAccess(t.Context(), ok), append([]string{"docker", "exec", "bgp"}, argv...), &out); err != nil || out.buffer.String() != "bgpd RUNNING\n" {
		t.Fatalf("%q %v", out.buffer.String(), err)
	}
	if err := runProgram(withContainerAccess(t.Context(), ok), []string{"docker", "exec", "swss", "true"}, &out); err == nil || !strings.Contains(err.Error(), "No such container") {
		t.Fatalf("missing container: %v", err)
	}
}

func TestDockerExecBounds(t *testing.T) {
	t.Parallel()
	// The caller's bounded writer stops a stream that is too large.
	c := fakeDocker(t, dockerExecAPI(t, []string{"vtysh"}, [][]byte{dockerFrame(1, strings.Repeat("x", 1<<20+1))}, 0))
	if err := runProgram(withContainerAccess(t.Context(), c), []string{"docker", "exec", "bgp", "vtysh"}, &lagL3BoundedOutput{}); err == nil {
		t.Fatal("unbounded output accepted")
	}
	// A truncated frame is an error, not a short answer.
	frame := dockerFrame(1, "complete")
	c = fakeDocker(t, dockerExecAPI(t, []string{"vtysh"}, [][]byte{frame[:12]}, 0))
	if err := runProgram(withContainerAccess(t.Context(), c), []string{"docker", "exec", "bgp", "vtysh"}, &bytes.Buffer{}); err == nil {
		t.Fatal("truncated stream accepted")
	}
}

func TestDockerExecCancellation(t *testing.T) {
	t.Parallel()
	release := make(chan struct{})
	t.Cleanup(func() { close(release) })
	mux := http.NewServeMux()
	mux.HandleFunc("POST /containers/iccpd/exec", func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusCreated)
		_, _ = w.Write([]byte(`{"Id":"e1"}`))
	})
	mux.HandleFunc("POST /exec/e1/start", func(http.ResponseWriter, *http.Request) { <-release })
	c := fakeDocker(t, mux)
	ctx, cancel := context.WithTimeout(withContainerAccess(t.Context(), c), 100*time.Millisecond)
	defer cancel()
	start := time.Now()
	_, err := mlagCommand(ctx, "docker", "exec", "iccpd", "timeout", "4", "python3", "-c", "pass")
	if !errors.Is(err, context.DeadlineExceeded) || time.Since(start) > 3*time.Second {
		t.Fatalf("deadline not propagated: %v", err)
	}
}

func TestDockerInspectFormat(t *testing.T) {
	t.Parallel()
	mux := http.NewServeMux()
	mux.HandleFunc("GET /containers/dhcp_relay/json", func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`{"Id":"4f2a","Name":"/dhcp_relay","State":{"Status":"running","Running":true,"StartedAt":"2026-12-18T01:02:03.456Z"}}`))
	})
	c := fakeDocker(t, mux)
	// The format of runRoutingRead(routingRelayContainer).
	format := "[{\"Id\":{{json .Id}},\"State\":{\"Running\":{{json .State.Running}},\"StartedAt\":{{json .State.StartedAt}}}}]"
	var out bytes.Buffer
	if err := runProgram(withContainerAccess(t.Context(), c), []string{"docker", "inspect", "--format", format, "dhcp_relay"}, &out); err != nil {
		t.Fatal(err)
	}
	if out.String() != `[{"Id":"4f2a","State":{"Running":true,"StartedAt":"2026-12-18T01:02:03.456Z"}}]`+"\n" {
		t.Fatalf("%q", out.String())
	}
	if err := runProgram(withContainerAccess(t.Context(), c), []string{"docker", "inspect", "--format", "{{json .Missing.Field}}", "dhcp_relay"}, &out); err == nil {
		t.Fatal("a missing field rendered")
	}
}

func TestSetContainerAccess(t *testing.T) {
	t.Parallel()
	m := &SonicAgent{}
	if err := m.SetContainerAccess(t.Context(), ""); err != nil || m.ContainerAccess() {
		t.Fatalf("off: %v", err)
	}
	if err := m.SetContainerAccess(t.Context(), "@sonic-agent-no-docker-here"); err == nil || m.ContainerAccess() {
		t.Fatal("a socket nobody serves was accepted")
	}
	mux := http.NewServeMux()
	mux.HandleFunc("GET /_ping", func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte("OK")) })
	c := fakeDocker(t, mux)
	if err := c.ping(t.Context()); err != nil {
		t.Fatal(err)
	}
}

// dockerArchiveAPI serves the snmp container's files as GET
// /containers/{id}/archive does, with /etc/snmp/snmpd.conf a symbolic link
// to snmpd.conf.real, and records the paths asked for.
func dockerArchiveAPI(asked *[]string) http.Handler {
	files := map[string]string{"/etc/snmp/snmpd.conf.real": "rocommunity public\n"}
	links := map[string]string{"/etc/snmp/snmpd.conf": "snmpd.conf.real"}
	mux := http.NewServeMux()
	stat := func(w http.ResponseWriter, p string) bool {
		mode, target := uint32(0o644), ""
		if l, ok := links[p]; ok {
			mode, target = uint32(os.ModeSymlink|0o777), l
		} else if _, ok := files[p]; !ok {
			w.WriteHeader(http.StatusNotFound)
			return false
		}
		b, _ := json.Marshal(map[string]any{"name": p[strings.LastIndex(p, "/")+1:], "mode": mode, "linkTarget": target})
		w.Header().Set("X-Docker-Container-Path-Stat", base64.StdEncoding.EncodeToString(b))
		return true
	}
	mux.HandleFunc("HEAD /containers/snmpid/archive", func(w http.ResponseWriter, r *http.Request) {
		*asked = append(*asked, "HEAD "+r.URL.Query().Get("path"))
		stat(w, r.URL.Query().Get("path"))
	})
	mux.HandleFunc("GET /containers/snmpid/archive", func(w http.ResponseWriter, r *http.Request) {
		p := r.URL.Query().Get("path")
		*asked = append(*asked, "GET "+p)
		if !stat(w, p) {
			return
		}
		w.Header().Set("Content-Type", "application/x-tar")
		tw := tar.NewWriter(w)
		name := p[strings.LastIndex(p, "/")+1:]
		if l, ok := links[p]; ok {
			_ = tw.WriteHeader(&tar.Header{Name: name, Typeflag: tar.TypeSymlink, Linkname: l, Mode: 0o777})
		} else {
			_ = tw.WriteHeader(&tar.Header{Name: name, Mode: 0o644, Size: int64(len(files[p]))})
			_, _ = tw.Write([]byte(files[p]))
		}
		_ = tw.Close()
	})
	mux.HandleFunc("POST /containers/snmpid/start", func(w http.ResponseWriter, _ *http.Request) {
		*asked = append(*asked, "START")
		w.WriteHeader(http.StatusNoContent)
	})
	mux.HandleFunc("GET /containers/snmp/json", func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`{"Id":"snmpid","Image":"sha256:00","State":{"Running":false,"Status":"exited"},"Config":{"Entrypoint":["/usr/bin/docker-snmp-init.sh"],"Cmd":null}}`))
	})
	mux.HandleFunc("POST /containers/running/start", func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusNotModified)
	})
	return mux
}

func untar(t *testing.T, b []byte) map[string]string {
	t.Helper()
	out := map[string]string{}
	tr := tar.NewReader(bytes.NewReader(b))
	for {
		h, err := tr.Next()
		if err == io.EOF {
			return out
		}
		if err != nil {
			t.Fatal(err)
		}
		data, _ := io.ReadAll(tr)
		out[h.Name] = string(data) + h.Linkname
	}
}

// docker cp ID:PATH - is GET /containers/{id}/archive; with -L a symbolic
// link is followed first, as the docker CLI does.
func TestDockerCopyAndStart(t *testing.T) {
	t.Parallel()
	var asked []string
	ctx := withContainerAccess(t.Context(), fakeDocker(t, dockerArchiveAPI(&asked)))
	var out bytes.Buffer
	if err := runProgram(ctx, []string{"docker", "cp", "-L", "snmpid:/etc/snmp/snmpd.conf", "-"}, &out); err != nil {
		t.Fatal(err)
	}
	if got := untar(t, out.Bytes()); !reflect.DeepEqual(got, map[string]string{"snmpd.conf.real": "rocommunity public\n"}) {
		t.Errorf("followed archive %v", got)
	}
	out.Reset()
	if err := runProgram(ctx, []string{"docker", "cp", "snmpid:/etc/snmp/snmpd.conf", "-"}, &out); err != nil {
		t.Fatal(err)
	}
	if got := untar(t, out.Bytes()); !reflect.DeepEqual(got, map[string]string{"snmpd.conf": "snmpd.conf.real"}) {
		t.Errorf("link archive %v", got)
	}
	if err := runProgram(ctx, []string{"docker", "cp", "snmpid:/missing", "-"}, &out); err == nil {
		t.Error("a missing path copied")
	}
	if err := runProgram(ctx, []string{"docker", "start", "snmpid"}, &out); err != nil {
		t.Error(err)
	}
	if err := runProgram(ctx, []string{"docker", "start", "running"}, &out); err != nil {
		t.Errorf("a running container: %v", err)
	}
	if err := runProgram(ctx, []string{"docker", "start", "gone"}, &out); err == nil {
		t.Error("a missing container started")
	}
	want := []string{"HEAD /etc/snmp/snmpd.conf", "GET /etc/snmp/snmpd.conf.real", "GET /etc/snmp/snmpd.conf", "GET /missing", "START"}
	if !reflect.DeepEqual(asked, want) {
		t.Errorf("asked %q, want %q", asked, want)
	}
}

// systemctl, ip reads and ping are answered without a program.
func TestRunProgramAnswersHostReads(t *testing.T) {
	t.Parallel()
	s := nativeprogtest.RecoveryUnits()
	s.Units["bgp.service"] = map[string]dbus.Variant{"Id": dbus.MakeVariant("bgp.service"), "ActiveState": dbus.MakeVariant("active")}
	ctx := nativeprog.WithEnv(t.Context(), s.Env(nativeprog.Env{Kernel: nativeprogtest.ManagementKernel()}))
	var out bytes.Buffer
	if err := runProgram(ctx, []string{"systemctl", "is-active", "bgp.service"}, &out); err != nil || out.String() != "active\n" {
		t.Errorf("is-active %q %v", out.String(), err)
	}
	if err := runProgram(ctx, []string{"systemctl", "restart", "bgp.service"}, &out); err != nil {
		t.Error(err)
	}
	out.Reset()
	if err := runProgram(ctx, []string{"ip", "-j", "-4", "route", "show", "table", "all"}, &out); err != nil || !strings.HasPrefix(out.String(), `[{"dst":"default"`) {
		t.Errorf("routes %q %v", out.String(), err)
	}
	if got := s.Recorded(); !strings.Contains(strings.Join(got, ","), "RestartUnit bgp.service replace") {
		t.Errorf("calls %q", got)
	}
}

// The host checks answer the docker commands through the API with
// container access and leave them programs without it.
func TestHostPrograms(t *testing.T) {
	t.Parallel()
	var asked []string
	on := &SonicAgent{containers: fakeDocker(t, dockerArchiveAPI(&asked))}
	var out bytes.Buffer
	handled, err := on.hostPrograms(t.Context(), []string{"docker", "start", "snmpid"}, nil, &out)
	if !handled || err != nil {
		t.Errorf("start: %v %v", handled, err)
	}
	out.Reset()
	handled, err = on.hostPrograms(t.Context(), []string{"docker", "inspect", "--format", "{{json .}}", "snmp"}, nil, &out)
	var c struct {
		ID     string `json:"Id"`
		Config struct{ Entrypoint []string }
	}
	if !handled || err != nil || json.Unmarshal(out.Bytes(), &c) != nil || c.ID != "snmpid" || len(c.Config.Entrypoint) != 1 {
		t.Errorf("inspect: %v %v %q", handled, err, out.String())
	}
	if handled, _ := on.hostPrograms(t.Context(), []string{"docker", "start", "snmpid"}, []byte("x"), &out); handled {
		t.Error("stdin for a command that does not read it")
	}
	off := &SonicAgent{}
	if handled, _ := off.hostPrograms(t.Context(), []string{"docker", "start", "snmpid"}, nil, &out); handled {
		t.Error("handled without container access")
	}
	ctx := nativeprog.WithEnv(t.Context(), nativeprog.Env{Kernel: nativeprogtest.ManagementKernel()})
	if handled, err := off.hostPrograms(ctx, []string{"ip", "-j", "address", "show", "dev", "eth0"}, nil, &out); !handled || err != nil {
		t.Errorf("ip read: %v %v", handled, err)
	}
	if handled, _ := off.hostPrograms(ctx, []string{"ip", "link", "set", "dev", "eth0", "up"}, nil, &out); handled {
		t.Error("ip write handled")
	}
}

func TestRunContainerCommand(t *testing.T) {
	t.Parallel()
	argv := []string{"vtysh", "-c", "show bgp summary json"}
	m := &SonicAgent{containers: fakeDocker(t, dockerExecAPI(t, argv, [][]byte{dockerFrame(1, "{}")}, 0))}
	var out bytes.Buffer
	if err := m.RunContainerCommand(t.Context(), append([]string{"docker", "exec", "bgp"}, argv...), &out); err != nil || out.String() != "{}" {
		t.Errorf("%q %v", out.String(), err)
	}
	if err := m.RunContainerCommand(t.Context(), []string{"systemctl", "restart", "bgp"}, &out); err == nil {
		t.Error("a host command ran")
	}
	if err := (&SonicAgent{}).RunContainerCommand(t.Context(), append([]string{"docker", "exec", "bgp"}, argv...), &out); !errors.Is(err, ErrContainerAccessOff) {
		t.Errorf("without access: %v", err)
	}
}

// dockerInputAPI answers `docker exec -i snmp ...` and `docker cp -a -
// ID:/var/lib/snmp` the way dockerd does: the exec start takes over its
// connection after an upgrade, reads stdin until the client closes its
// side and then sends the output; the archive is extracted with its owners.
func dockerInputAPI(t *testing.T, archives *[]*tar.Header, contents *[]string) http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("POST /containers/snmp/exec", func(w http.ResponseWriter, r *http.Request) {
		var spec struct {
			Cmd                                    []string
			AttachStdin, AttachStdout, Tty, Detach bool
		}
		if err := json.NewDecoder(r.Body).Decode(&spec); err != nil || !reflect.DeepEqual(spec.Cmd, []string{"sonic-cfggen", "-j", "/dev/stdin", "-t", "/usr/share/sonic/templates/snmpd.conf.j2"}) || !spec.AttachStdin || !spec.AttachStdout || spec.Tty {
			t.Errorf("exec spec %+v: %v", spec, err)
		}
		w.WriteHeader(http.StatusCreated)
		_, _ = w.Write([]byte(`{"Id":"in1"}`))
	})
	mux.HandleFunc("POST /exec/in1/start", func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Upgrade") != "tcp" || r.Header.Get("Connection") != "Upgrade" {
			t.Errorf("exec start without upgrade: %v", r.Header)
		}
		if _, err := io.ReadAll(r.Body); err != nil {
			t.Error(err)
		}
		conn, buf, err := w.(http.Hijacker).Hijack()
		if err != nil {
			t.Error(err)
			return
		}
		defer func() { _ = conn.Close() }()
		_, _ = buf.WriteString("HTTP/1.1 101 UPGRADED\r\nContent-Type: application/vnd.docker.raw-stream\r\nConnection: Upgrade\r\nUpgrade: tcp\r\n\r\n")
		_ = buf.Flush()
		stdin, err := io.ReadAll(buf)
		if err != nil {
			t.Error(err)
		}
		_, _ = buf.Write(dockerFrame(2, "warning: secret"))
		_, _ = buf.Write(dockerFrame(1, "rendered:"+string(stdin)))
		_ = buf.Flush()
	})
	mux.HandleFunc("GET /exec/in1/json", func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`{"Running":false,"ExitCode":0}`))
	})
	mux.HandleFunc("PUT /containers/{id}/archive", func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()
		if r.PathValue("id") != "snmpid" || q.Get("path") != "/var/lib/snmp" || q.Get("copyUIDGID") != "true" || q.Get("noOverwriteDirNonDir") != "true" || r.Header.Get("Content-Type") != "application/x-tar" {
			t.Errorf("archive PUT %s %v %v", r.PathValue("id"), q, r.Header)
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		tr := tar.NewReader(r.Body)
		for {
			h, err := tr.Next()
			if errors.Is(err, io.EOF) {
				break
			}
			if err != nil {
				t.Error(err)
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			data, _ := io.ReadAll(tr)
			*archives = append(*archives, h)
			*contents = append(*contents, string(data))
		}
		w.WriteHeader(http.StatusOK)
	})
	return mux
}

// The SNMP scrub's archive upload and the SNMP render with stdin go
// through the Docker Engine API: no docker CLI is needed with container
// access (kubermatic-labs/sonic-operator#165).
func TestHostDockerCommandsWithStdin(t *testing.T) {
	t.Parallel()
	var headers []*tar.Header
	var contents []string
	m := &SonicAgent{containers: fakeDocker(t, dockerInputAPI(t, &headers, &contents))}
	var out bytes.Buffer
	handled, err := m.hostPrograms(t.Context(), []string{"docker", "exec", "-i", "snmp", "sonic-cfggen", "-j", "/dev/stdin", "-t", "/usr/share/sonic/templates/snmpd.conf.j2"}, []byte(`{"SNMP":{}}`), &out)
	if !handled || err != nil || out.String() != `rendered:{"SNMP":{}}` {
		t.Errorf("exec with stdin: %v %v %q", handled, err, out.String())
	}

	var archive bytes.Buffer
	w := tar.NewWriter(&archive)
	_ = w.WriteHeader(&tar.Header{Name: "snmpd.conf", Typeflag: tar.TypeReg, Mode: 0o600, Uid: 110, Gid: 120, Size: 14})
	_, _ = w.Write([]byte("engineBoots 1\n"))
	_ = w.Close()
	out.Reset()
	handled, err = m.hostPrograms(t.Context(), []string{"docker", "cp", "-a", "-", "snmpid:/var/lib/snmp"}, archive.Bytes(), &out)
	if !handled || err != nil || len(headers) != 1 || headers[0].Uid != 110 || headers[0].Gid != 120 || contents[0] != "engineBoots 1\n" {
		t.Errorf("archive upload: %v %v %+v %q", handled, err, headers, contents)
	}

	// Without container access they are not answered; the host write
	// path's gate refuses an SNMP change before it gets here.
	off := &SonicAgent{}
	if handled, _ := off.hostPrograms(t.Context(), []string{"docker", "cp", "-a", "-", "snmpid:/var/lib/snmp"}, archive.Bytes(), &out); handled {
		t.Error("answered without container access")
	}
	// A command that reads stdin is not answered without it, and the
	// container checks (runProgram) never send any.
	if handled, _ := m.hostPrograms(t.Context(), []string{"docker", "cp", "-a", "-", "snmpid:/var/lib/snmp"}, nil, &out); handled {
		t.Error("archive upload without an archive")
	}
	if err := runProgram(withContainerAccess(t.Context(), m.containers), []string{"docker", "exec", "-i", "snmp", "sonic-cfggen"}, &out); err == nil {
		t.Error("runProgram ran a command that reads stdin")
	}
}
