// SPDX-License-Identifier: Apache-2.0

package sonic

import (
	"bufio"
	"bytes"
	"context"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"net/url"
	"os"
	"path"
	"slices"
	"strings"
	"text/template"
	"time"

	"github.com/kubermatic-labs/sonic-operator/internal/agent/nativeprog"
)

// The agent image contains only the agent binaries: no docker CLI, no ip, no
// python3. Checks that need a SONiC container (vtysh in bgp, mclagdctl in
// iccpd, scripts in swss or dhcp_relay) go to the Docker Engine API over its
// Unix socket instead, and only when the operator of the switch has given
// the agent that socket (-sonic-container-socket). Access to that socket is
// root on the switch, so it is off by default. Without it those checks fail
// with ErrContainerAccessOff, never with a generic error or a hang.

// ErrContainerAccessOff marks a check that needs a SONiC container while the
// agent has no container access.
var ErrContainerAccessOff = errors.New("needs SONiC container access, which is off: start the agent with -sonic-container-socket (see docs/usage/agent.md)")

// ContainerKinds are the network kinds whose checks need a SONiC container,
// with what for. Without container access a write of one is refused before
// anything is written, and its runtime is reported as not verifiable, with
// ErrContainerAccessOff. Recovery of a pending write is not refused.
var ContainerKinds = map[string]string{
	"StaticRoute":   "FRR route state (vtysh in bgp)",
	"BGP":           "FRR configuration and daemons (vtysh, supervisorctl in bgp); the traditional mode also renders and hashes its templates in bgp",
	"BGPPeer":       "FRR configuration and sessions (vtysh in bgp)",
	"DHCPRelay":     "relay processes and rendered configuration (dhcp_relay)",
	"MLAG":          "iccpd/mclagsyncd release and session state (iccpd)",
	"EVPN":          "FRR release and EVPN configuration (bgp, swss)",
	"EVPNPeer":      "FRR configuration and session (bgp)",
	"VXLANTunnel":   "FRR release and EVPN configuration (bgp, swss)",
	"VLANVNI":       "FRR VNI configuration (bgp)",
	"Scheduler":     "orchagent scheduler staging check (swss)",
	"BufferPool":    "buffer consumer check (swss)",
	"BufferProfile": "buffer consumer check (swss)",
	"BufferPG":      "buffer consumer check (swss)",
	"BufferQueue":   "buffer consumer check (swss)",
	"FRRMigration":  "FRR configuration, daemons, routes and rendered startup files (vtysh, supervisorctl, python3 in bgp)",
}

// uncheckedWithoutContainer are the ContainerKinds whose preflight can pass
// without a container (a StaticRoute, a BGPPeer created down, BGP fields
// already in CONFIG_DB, a DHCPRelay before its activation probe). Without
// container access a write of one is refused before anything is written
// (networkResource); the other kinds' preflight already fails then.
var uncheckedWithoutContainer = map[string]bool{"StaticRoute": true, "BGP": true, "BGPPeer": true, "DHCPRelay": true}

type containerAccessKey struct{}

// programHookKey lets tests see every program a check would start.
type programHookKey struct{}

func withContainerAccess(ctx context.Context, c *dockerClient) context.Context {
	return context.WithValue(ctx, containerAccessKey{}, c)
}

// SetContainerAccess gives the agent the Docker Engine API socket of the
// switch, for the checks that need a SONiC container. It checks that the
// socket answers. Empty leaves container access off.
func (m *SonicAgent) SetContainerAccess(ctx context.Context, socket string) error {
	if socket == "" {
		m.containers = nil
		return nil
	}
	c := newDockerClient(socket)
	if err := c.ping(ctx); err != nil {
		return fmt.Errorf("SONiC container socket %s: %w", socket, err)
	}
	m.containers = c
	return nil
}

// containerAccessOn reports whether checks under ctx may use SONiC containers.
func containerAccessOn(ctx context.Context) bool {
	c, _ := ctx.Value(containerAccessKey{}).(*dockerClient)
	return c != nil
}

// containerChecksOn reports whether the container checks of the network
// kinds can run under ctx: container access is on, or the checks' commands
// go to a runner of their own (routingCommandRunnerKey: tests and the exec
// path).
func containerChecksOn(ctx context.Context) bool {
	_, runner := ctx.Value(routingCommandRunnerKey{}).(routingCommandRunner)
	return containerAccessOn(ctx) || runner
}

// ContainerAccess reports whether the agent has SONiC container access.
func (m *SonicAgent) ContainerAccess() bool { return m.containers != nil }

// runProgram answers a fixed, allowlisted argv without starting a program;
// it never starts one. `docker exec CONTAINER ARGV...` (no stdin),
// `docker inspect --format FORMAT NAME`, `docker cp [-L] ID:PATH -` and
// `docker start ID` go to the Docker Engine API; systemctl, `ip ... show`
// and ping go to systemd, netlink and an ICMP socket (nativeprog). Every
// other program is not in the agent image and is refused. stdout receives
// the program's output; stderr is discarded (it can contain secrets such as
// FRR passwords).
func runProgram(ctx context.Context, args []string, stdout io.Writer) error {
	if hook, ok := ctx.Value(programHookKey{}).(func([]string) error); ok {
		if err := hook(args); err != nil {
			return err
		}
	}
	if handled, err := runDocker(ctx, args, nil, stdout); handled {
		return err
	}
	if handled, err := nativeprog.Run(ctx, args, stdout); handled {
		return err
	}
	name := "nothing"
	if len(args) > 0 {
		name = args[0]
	}
	return fmt.Errorf("%s is not in the agent image; this check cannot run", name)
}

// dockerForm reports whether args is a docker command the Docker Engine API
// answers in runDocker: `docker exec [-i] CONTAINER ARGV...`, `docker
// inspect --format FORMAT NAME`, `docker cp [-L] ID:PATH -`, `docker cp -a -
// ID:PATH` and `docker start ID`.
func dockerForm(args []string) bool {
	if len(args) < 3 || args[0] != "docker" {
		return false
	}
	switch args[1] {
	case "exec":
		_, _, ok := execTarget(args)
		return ok
	case "inspect":
		return len(args) == 5 && args[2] == "--format"
	case "cp":
		_, _, ok := copySource(args)
		if !ok {
			_, _, ok = copyDestination(args)
		}
		return ok
	case "start":
		return len(args) == 3 && !strings.HasPrefix(args[2], "-")
	}
	return false
}

// execTarget returns the container and argv of `docker exec [-i] CONTAINER
// ARGV...` and whether args is that form.
func execTarget(args []string) (string, []string, bool) {
	rest := args[2:]
	if len(rest) > 0 && rest[0] == "-i" {
		rest = rest[1:]
	}
	if len(rest) < 2 || strings.HasPrefix(rest[0], "-") {
		return "", nil, false
	}
	return rest[0], rest[1:], true
}

// copyDestination returns the container and directory of `docker cp -a -
// ID:PATH` (a tar archive on stdin extracted into PATH, keeping its owners)
// and whether args is that form.
func copyDestination(args []string) (string, string, bool) {
	if len(args) != 5 || args[2] != "-a" || args[3] != "-" {
		return "", "", false
	}
	id, p, ok := strings.Cut(args[4], ":")
	if !ok || id == "" || strings.HasPrefix(id, "-") || !strings.HasPrefix(p, "/") {
		return "", "", false
	}
	return id, p, true
}

// copySource returns the container and path of `docker cp [-L] ID:PATH -`
// and whether args is that form.
func copySource(args []string) (string, string, bool) {
	rest := args[2:]
	if len(rest) == 3 && rest[0] == "-L" {
		rest = rest[1:]
	}
	if len(rest) != 2 || rest[1] != "-" {
		return "", "", false
	}
	id, p, ok := strings.Cut(rest[0], ":")
	if !ok || id == "" || strings.HasPrefix(id, "-") || !strings.HasPrefix(p, "/") {
		return "", "", false
	}
	return id, p, true
}

// runDocker answers a docker command (dockerForm). stdin goes to `docker
// exec -i` and `docker cp -a -` only; a command that does not read it gets
// none.
func runDocker(ctx context.Context, args []string, stdin []byte, stdout io.Writer) (bool, error) {
	if !dockerForm(args) {
		return false, nil
	}
	c, _ := ctx.Value(containerAccessKey{}).(*dockerClient)
	// Only the commands that read stdin get it, and only those with stdin
	// (the host write path's) are the forms that read it; runProgram,
	// which has none, refuses them.
	input := args[1] == "exec" && args[2] == "-i" || args[1] == "cp" && args[2] == "-a"
	if input != (stdin != nil) {
		return false, nil
	}
	switch args[1] {
	case "exec":
		container, argv, _ := execTarget(args)
		if c == nil {
			return true, fmt.Errorf("%s in container %s: %w", argv[0], container, ErrContainerAccessOff)
		}
		var code int
		var err error
		if input {
			code, err = c.execInput(ctx, container, argv, stdin, stdout)
		} else {
			code, err = c.exec(ctx, container, argv, stdout)
		}
		if err != nil {
			return true, err
		}
		if code != 0 {
			return true, &containerExitError{code: code}
		}
		return true, nil
	case "inspect":
		if c == nil {
			return true, fmt.Errorf("inspect of container %s: %w", args[4], ErrContainerAccessOff)
		}
		return true, c.inspectFormat(ctx, args[4], args[3], stdout)
	case "cp":
		if id, p, ok := copyDestination(args); ok {
			if c == nil {
				return true, fmt.Errorf("copy to container %s: %w", id, ErrContainerAccessOff)
			}
			return true, c.putArchive(ctx, id, p, stdin)
		}
		id, p, _ := copySource(args)
		if c == nil {
			return true, fmt.Errorf("copy from container %s: %w", id, ErrContainerAccessOff)
		}
		return true, c.archive(ctx, id, p, args[2] == "-L", stdout)
	case "start":
		if c == nil {
			return true, fmt.Errorf("start of container %s: %w", args[2], ErrContainerAccessOff)
		}
		return true, c.start(ctx, args[2])
	}
	return false, nil
}

// containerExitError is a nonzero exit status of a program in a container.
// It has ExitCode like *exec.ExitError.
type containerExitError struct{ code int }

func (e *containerExitError) Error() string { return fmt.Sprintf("exit status %d", e.code) }
func (e *containerExitError) ExitCode() int { return e.code }

// exitCode returns the exit status carried by err, from a program on the host
// (*exec.ExitError) or in a container.
func exitCode(err error) (int, bool) {
	var exit interface{ ExitCode() int }
	if errors.As(err, &exit) {
		return exit.ExitCode(), true
	}
	return 0, false
}

// dockerClient is the part of the Docker Engine API the checks need. Paths
// carry no API version, so they mean the daemon's own: a pinned version can
// fall below the daemon's minimum (Docker 29 refuses anything below 1.44).
// The endpoints and fields used here are the same in every version since
// Docker 1.13.
type dockerClient struct {
	http *http.Client
	// dial opens a connection to the API socket, for an exec whose
	// connection carries stdin.
	dial func(context.Context) (net.Conn, error)
}

const dockerAPI = "http://docker"

// Bounds the bytes read from one exec, stdout and stderr together. Each
// caller bounds stdout further.
const dockerMaxStream = 16 << 20

func newDockerClient(socket string) *dockerClient {
	dial := func(ctx context.Context) (net.Conn, error) {
		var d net.Dialer
		return d.DialContext(ctx, "unix", socket)
	}
	transport := &http.Transport{
		DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) { return dial(ctx) },
		// An exec start takes over its connection; never reuse one.
		DisableKeepAlives: true,
	}
	return &dockerClient{http: &http.Client{Transport: transport}, dial: dial}
}

func (c *dockerClient) request(ctx context.Context, method, target string, body any) (*http.Response, error) {
	var reader io.Reader
	if body != nil {
		data, err := json.Marshal(body)
		if err != nil {
			return nil, err
		}
		reader = bytes.NewReader(data)
	}
	req, err := http.NewRequestWithContext(ctx, method, dockerAPI+target, reader)
	if err != nil {
		return nil, err
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := c.http.Do(req)
	if err != nil {
		return nil, fmt.Errorf("docker API: %w", err)
	}
	return resp, nil
}

// call sends one request and decodes a JSON answer with status want.
func (c *dockerClient) call(ctx context.Context, method, target string, body any, want int, out any) error {
	resp, err := c.request(ctx, method, target, body)
	if err != nil {
		return err
	}
	defer func() { _ = resp.Body.Close() }()
	data, err := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
	if err != nil {
		return fmt.Errorf("docker API: %w", err)
	}
	if resp.StatusCode != want {
		var e struct {
			Message string `json:"message"`
		}
		_ = json.Unmarshal(data, &e)
		return fmt.Errorf("docker API %s %s: status %d: %s", method, strings.SplitN(target, "?", 2)[0], resp.StatusCode, e.Message)
	}
	if out == nil {
		return nil
	}
	if err := json.Unmarshal(data, out); err != nil {
		return fmt.Errorf("docker API: invalid answer: %w", err)
	}
	return nil
}

func (c *dockerClient) ping(ctx context.Context) error {
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	resp, err := c.request(ctx, http.MethodGet, "/_ping", nil)
	if err != nil {
		return err
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("docker API ping: status %d", resp.StatusCode)
	}
	return nil
}

// exec runs argv in container like `docker exec` without a terminal and
// returns its exit status.
func (c *dockerClient) exec(ctx context.Context, container string, argv []string, stdout io.Writer) (int, error) {
	var created struct {
		ID string `json:"Id"`
	}
	spec := map[string]any{"AttachStdout": true, "AttachStderr": true, "Tty": false, "Cmd": argv}
	if err := c.call(ctx, http.MethodPost, "/containers/"+url.PathEscape(container)+"/exec", spec, http.StatusCreated, &created); err != nil {
		return 0, err
	}
	if created.ID == "" || strings.ContainsAny(created.ID, "/?#") {
		return 0, fmt.Errorf("docker API: invalid exec id")
	}
	resp, err := c.request(ctx, http.MethodPost, "/exec/"+created.ID+"/start", map[string]any{"Detach": false, "Tty": false})
	if err != nil {
		return 0, err
	}
	err = func() error {
		defer func() { _ = resp.Body.Close() }()
		if resp.StatusCode != http.StatusOK {
			return fmt.Errorf("docker API exec start: status %d", resp.StatusCode)
		}
		return demuxDockerStream(io.LimitReader(resp.Body, dockerMaxStream), stdout)
	}()
	if err != nil {
		return 0, err
	}
	// The stream ends when the program exits.
	return c.execExit(ctx, created.ID)
}

// execInput runs argv in container like `docker exec -i`: the program reads
// stdin, and its stdout is written to stdout. The start request takes over
// its connection (an HTTP upgrade, as the docker CLI does it): stdin goes
// out on it and is closed, and the multiplexed output comes back.
func (c *dockerClient) execInput(ctx context.Context, container string, argv []string, stdin []byte, stdout io.Writer) (int, error) {
	var created struct {
		ID string `json:"Id"`
	}
	spec := map[string]any{"AttachStdin": true, "AttachStdout": true, "AttachStderr": true, "Tty": false, "Cmd": argv}
	if err := c.call(ctx, http.MethodPost, "/containers/"+url.PathEscape(container)+"/exec", spec, http.StatusCreated, &created); err != nil {
		return 0, err
	}
	if created.ID == "" || strings.ContainsAny(created.ID, "/?#") {
		return 0, fmt.Errorf("docker API: invalid exec id")
	}
	conn, err := c.dial(ctx)
	if err != nil {
		return 0, fmt.Errorf("docker API: %w", err)
	}
	defer func() { _ = conn.Close() }()
	stop := context.AfterFunc(ctx, func() { _ = conn.Close() })
	defer stop()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, dockerAPI+"/exec/"+created.ID+"/start", strings.NewReader(`{"Detach":false,"Tty":false}`))
	if err != nil {
		return 0, err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Connection", "Upgrade")
	req.Header.Set("Upgrade", "tcp")
	if err := req.Write(conn); err != nil {
		return 0, fmt.Errorf("docker API exec start: %w", err)
	}
	reader := bufio.NewReader(conn)
	resp, err := http.ReadResponse(reader, req)
	if err != nil {
		return 0, fmt.Errorf("docker API exec start: %w", err)
	}
	if resp.StatusCode != http.StatusSwitchingProtocols && resp.StatusCode != http.StatusOK {
		_ = resp.Body.Close()
		return 0, fmt.Errorf("docker API exec start: status %d", resp.StatusCode)
	}
	written := make(chan error, 1)
	go func() {
		_, err := conn.Write(stdin)
		if closer, ok := conn.(interface{ CloseWrite() error }); ok && err == nil {
			err = closer.CloseWrite()
		}
		written <- err
	}()
	if err := demuxDockerStream(io.LimitReader(reader, dockerMaxStream), stdout); err != nil {
		return 0, err
	}
	if err := <-written; err != nil {
		return 0, fmt.Errorf("docker exec stdin: %w", err)
	}
	return c.execExit(ctx, created.ID)
}

// execExit waits for the exit status of an exec whose stream ended; it can
// lag a moment.
func (c *dockerClient) execExit(ctx context.Context, id string) (int, error) {
	for {
		var state struct {
			Running  bool `json:"Running"`
			ExitCode int  `json:"ExitCode"`
		}
		if err := c.call(ctx, http.MethodGet, "/exec/"+id+"/json", nil, http.StatusOK, &state); err != nil {
			return 0, err
		}
		if !state.Running {
			return state.ExitCode, nil
		}
		select {
		case <-ctx.Done():
			return 0, ctx.Err()
		case <-time.After(20 * time.Millisecond):
		}
	}
}

// putArchive is `docker cp -a - ID:PATH`: the tar archive is extracted into
// the directory PATH of the container, which may be stopped, with the
// owners its entries have (copyUIDGID) and without replacing a directory by
// a file or the reverse, as the docker CLI asks.
func (c *dockerClient) putArchive(ctx context.Context, container, dir string, archive []byte) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodPut, dockerAPI+"/containers/"+url.PathEscape(container)+"/archive?path="+url.QueryEscape(dir)+"&noOverwriteDirNonDir=true&copyUIDGID=true", bytes.NewReader(archive))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/x-tar")
	resp, err := c.http.Do(req)
	if err != nil {
		return fmt.Errorf("docker API: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 64<<10))
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("docker API archive to %s: status %d", container, resp.StatusCode)
	}
	return nil
}

// archive is `docker cp [-L] ID:PATH -`: the tar archive of PATH in the
// container, as GET /containers/{id}/archive returns it. With follow, a
// symbolic link is resolved first, as the docker CLI does for -L: the
// archive is that of the link's target, under the target's name.
func (c *dockerClient) archive(ctx context.Context, container, p string, follow bool, out io.Writer) error {
	base := "/containers/" + url.PathEscape(container) + "/archive?path="
	if follow {
		// The CLI ignores a failed stat; the archive request then fails.
		resp, err := c.request(ctx, http.MethodHead, base+url.QueryEscape(p), nil)
		if err == nil {
			_ = resp.Body.Close()
			var stat struct {
				Mode       uint32 `json:"mode"`
				LinkTarget string `json:"linkTarget"`
			}
			raw, decodeErr := base64.StdEncoding.DecodeString(resp.Header.Get("X-Docker-Container-Path-Stat"))
			if resp.StatusCode == http.StatusOK && decodeErr == nil && json.Unmarshal(raw, &stat) == nil && os.FileMode(stat.Mode)&os.ModeSymlink != 0 && stat.LinkTarget != "" {
				target := stat.LinkTarget
				if !path.IsAbs(target) {
					target = path.Join(path.Dir(p), target)
				}
				p = target
			}
		}
	}
	resp, err := c.request(ctx, http.MethodGet, base+url.QueryEscape(p), nil)
	if err != nil {
		return err
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("docker API archive of %s: status %d", container, resp.StatusCode)
	}
	n, err := io.Copy(out, io.LimitReader(resp.Body, dockerMaxStream+1))
	if err != nil {
		return err
	}
	if n > dockerMaxStream {
		return fmt.Errorf("docker API archive of %s: too large", container)
	}
	return nil
}

// start is `docker start ID`. A running container is not an error.
func (c *dockerClient) start(ctx context.Context, container string) error {
	resp, err := c.request(ctx, http.MethodPost, "/containers/"+url.PathEscape(container)+"/start", nil)
	if err != nil {
		return err
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusNoContent && resp.StatusCode != http.StatusNotModified {
		return fmt.Errorf("docker API start of %s: status %d", container, resp.StatusCode)
	}
	return nil
}

// RunContainerCommand runs `docker exec CONTAINER ARGV...` (args[0] is
// "docker") through the Docker Engine API. Without container access it
// fails with ErrContainerAccessOff.
func (m *SonicAgent) RunContainerCommand(ctx context.Context, args []string, stdout io.Writer) error {
	if len(args) < 4 || args[0] != "docker" || args[1] != "exec" || args[2] == "-i" {
		return fmt.Errorf("not a container command")
	}
	return runProgram(withContainerAccess(ctx, m.containers), args, stdout)
}

// hostPrograms answers the argv of the host checks without starting a
// program where it can (host.Native.Programs): the docker commands through
// the Docker Engine API when container access is on (with stdin for `docker
// exec -i` and `docker cp -a -`), systemctl, `ip ... show` and ping
// natively. Anything else, and a docker command without container access,
// is not handled: it runs on the host as an allowlisted host unit, or is
// refused.
func (m *SonicAgent) hostPrograms(ctx context.Context, args []string, stdin []byte, stdout io.Writer) (bool, error) {
	if dockerForm(args) {
		if m.containers == nil {
			return false, nil
		}
		return runDocker(withContainerAccess(ctx, m.containers), args, stdin, stdout)
	}
	if len(stdin) != 0 {
		return false, nil
	}
	return nativeprog.Run(ctx, args, stdout)
}

// demuxDockerStream splits the multiplexed stream of an exec without a
// terminal: frames of an 8-byte header (stream, 0, 0, 0, big-endian size)
// and the payload. stdout gets stream 1; stream 2 (stderr) is dropped.
func demuxDockerStream(r io.Reader, stdout io.Writer) error {
	header := make([]byte, 8)
	for {
		if _, err := io.ReadFull(r, header); err != nil {
			if errors.Is(err, io.EOF) {
				return nil
			}
			return fmt.Errorf("docker exec stream: %w", err)
		}
		size := int64(binary.BigEndian.Uint32(header[4:]))
		var sink io.Writer
		switch header[0] {
		case 1:
			sink = stdout
		case 2:
			sink = io.Discard
		default:
			return fmt.Errorf("docker exec stream: unknown stream %d", header[0])
		}
		if n, err := io.CopyN(sink, r, size); err != nil {
			if n < size && errors.Is(err, io.EOF) {
				return fmt.Errorf("docker exec stream truncated")
			}
			return err
		}
	}
}

// inspectFormat is `docker inspect --format FORMAT NAME` for a container: the
// Go template runs on the inspect JSON, with the json function of the CLI.
func (c *dockerClient) inspectFormat(ctx context.Context, name, format string, stdout io.Writer) error {
	tmpl, err := template.New("inspect").Option("missingkey=error").Funcs(template.FuncMap{"json": func(v any) (string, error) {
		data, err := json.Marshal(v)
		return string(data), err
	}}).Parse(format)
	if err != nil {
		return err
	}
	var info map[string]any
	if err := c.call(ctx, http.MethodGet, "/containers/"+url.PathEscape(name)+"/json", nil, http.StatusOK, &info); err != nil {
		return err
	}
	if err := tmpl.Execute(stdout, info); err != nil {
		return err
	}
	_, err = io.WriteString(stdout, "\n")
	return err
}

// LogContainerAccess reports at start which kinds cannot be checked.
func LogContainerAccess(on bool) {
	if on {
		log.Printf("SONiC container access on: the checks of %s use the Docker Engine API", strings.Join(containerKindNames(), ", "))
		return
	}
	log.Printf("SONiC container access off: the checks of %s need a SONiC container, so writes of these kinds are refused before anything is written and their runtime is not verified (see -sonic-container-socket)", strings.Join(containerKindNames(), ", "))
}

func containerKindNames() []string {
	names := make([]string, 0, len(ContainerKinds))
	for kind := range ContainerKinds {
		names = append(names, kind)
	}
	slices.Sort(names)
	return names
}
