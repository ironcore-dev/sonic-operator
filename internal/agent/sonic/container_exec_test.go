// SPDX-License-Identifier: Apache-2.0

package sonic

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"os"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"
	"time"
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
		{"ip", "-j", "address", "show", "dev", "Loopback0"},
		{"python3", "-c", "print(1)"},
		{"systemctl", "restart", "dhcp_relay.service"},
		{"docker", "ps"},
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
