// SPDX-License-Identifier: Apache-2.0

package agent_server

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os/exec"
	"strings"
	"time"

	"github.com/godbus/dbus/v5"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/proto"

	api "github.com/kubermatic-labs/sonic-operator/api/v1alpha1"
	"github.com/kubermatic-labs/sonic-operator/internal/agent/ceiling"
	"github.com/kubermatic-labs/sonic-operator/internal/agent/sonic"
	"github.com/kubermatic-labs/sonic-operator/internal/agent/txn"
	agent "github.com/kubermatic-labs/sonic-operator/internal/agent/types"
	"github.com/kubermatic-labs/sonic-operator/internal/switchcommand"
	pb "github.com/kubermatic-labs/sonic-operator/pkg/agent/proto"
)

var (
	switchletCommands      = flag.Bool("switchlet-commands", false, "In switchlet mode, run the pending request of this switch's SwitchCommand and write the result to its status. Only the fixed allowlist runs; Reboot also needs the write ceiling group reboot")
	switchletCommandRecord = flag.String("switchlet-command-record-dir", DefaultSwitchletCommandRecordDir, "Private (0700) directory of the switch's record of the Reboot requests it started: an id it holds never runs again. Created with its missing parents; no parent may be writable by its group or others unless sticky. It must be on host storage that survives a reboot, a replacement of the agent (mount it from the host in a container) and a change of the SONiC image: /host, not /var/lib, which is in the per-image overlay. A new record refuses every Reboot issued before it was created plus 1h2m; a record that comes back older across a restart of the agent (another SONiC image, a restored snapshot) is covered by refusing every Reboot issued before the switchlet started plus 7m. Without a usable record no Reboot runs")
	switchletCommandOutput = flag.Int("switchlet-command-output-bytes", 64*1024, "Output kept of one SwitchCommand request, at most 262144 bytes; the rest is counted and cut")
)

// DefaultSwitchletCommandRecordDir is the default record directory: on
// SONiC's /host, the partition that holds every installed image, so that
// it is the same record whichever image boots. /var/lib is in the overlay
// of one image: after an upgrade or a fallback to another image it holds
// another, older record, or none.
const DefaultSwitchletCommandRecordDir = "/host/sonic-operator-switchlet-commands"

// switchletCommander runs SwitchCommand requests through the agent's own
// read handlers, a fixed argv for the exec commands, and SONiC's host
// service for a reboot. It never writes configuration.
type switchletCommander struct {
	server *proxyServer
	writes ceiling.Ceiling
	// exec runs a fixed argv without a shell.
	exec func(ctx context.Context, argv []string, out io.Writer) error
	// containers runs `docker exec` through the Docker Engine API when the
	// agent has SONiC container access (-sonic-container-socket); nil
	// without it.
	containers containerRunner
	// reboot asks the switch for a cold reboot.
	reboot func(ctx context.Context, message string) error
	// clock reads the kernel's boot ID.
	clock txn.Clock
}

// containerRunner is the agent's SONiC container access.
type containerRunner interface {
	ContainerAccess() bool
	RunContainerCommand(ctx context.Context, args []string, stdout io.Writer) error
}

func newSwitchletCommander(server *proxyServer, writes ceiling.Ceiling) *switchletCommander {
	c := &switchletCommander{server: server, writes: writes, exec: runArgv, reboot: rebootViaHostService, clock: txn.SystemClock{}}
	if server == nil {
		return c
	}
	if r, ok := server.SwitchAgent.(containerRunner); ok {
		c.containers = r
	}
	return c
}

// runExec runs the argv of an exec command. A command in a SONiC container
// goes to the Docker Engine API when the agent has container access, so it
// needs no docker CLI (the agent image has none). Without container access
// it runs the docker CLI where there is one, and fails with the reason
// where there is none.
func (c *switchletCommander) runExec(ctx context.Context, argv []string, out io.Writer) error {
	if len(argv) >= 4 && argv[0] == switchcommand.Docker && argv[1] == "exec" && c.containers != nil {
		if c.containers.ContainerAccess() {
			return c.containers.RunContainerCommand(ctx, append([]string{"docker"}, argv[1:]...), out)
		}
		if _, err := exec.LookPath(argv[0]); err != nil {
			return fmt.Errorf("%s needs %s, which is not here: %w", strings.Join(argv[3:], " "), argv[0], sonic.ErrContainerAccessOff)
		}
	}
	return c.exec(ctx, argv, out)
}

// BootID returns the kernel's boot ID, /proc/sys/kernel/random/boot_id: it
// changes with every boot and, unlike btime of /proc/stat, not with steps
// of the wall clock.
func (c *switchletCommander) BootID() (string, error) {
	now, err := c.clock.Now()
	if err != nil {
		return "", err
	}
	return now.ID, nil
}

// Permits checks the local write ceiling. Reads are permitted under every
// ceiling, observe-only included.
func (c *switchletCommander) Permits(d switchcommand.Definition) error {
	if d.Writes != "" && !c.writes.Allows(d.Writes) {
		return fmt.Errorf("%w (%s): %s needs the group %s", switchcommand.ErrOutsideWriteCeiling, c.writes, d.Name, d.Writes)
	}
	return nil
}

// Run runs one request. It validates the request and checks the ceiling
// again, independently of the caller.
func (c *switchletCommander) Run(ctx context.Context, req api.SwitchCommandRequest, out io.Writer) error {
	d, err := switchcommand.Validate(&req)
	if err != nil {
		return err
	}
	if err := c.Permits(d); err != nil {
		return err
	}
	if d.Kind == switchcommand.Exec {
		argv, err := switchcommand.Argv(&req)
		if err != nil {
			return err
		}
		return c.runExec(ctx, argv, out)
	}
	switch d.Name {
	case api.SwitchCommandShowVersion:
		resp, err := c.server.GetDeviceInfo(ctx, &pb.GetDeviceInfoRequest{})
		return writeResponse(out, resp, resp.GetStatus(), err)
	case api.SwitchCommandShowInterfaces:
		resp, err := c.server.ListInterfaces(ctx, &pb.ListInterfacesRequest{})
		return writeResponse(out, resp, resp.GetStatus(), err)
	case api.SwitchCommandShowPorts:
		resp, err := c.server.ListPorts(ctx, &pb.ListPortsRequest{})
		return writeResponse(out, resp, resp.GetStatus(), err)
	case api.SwitchCommandShowInterface:
		resp, err := c.server.GetInterface(ctx, &pb.GetInterfaceRequest{InterfaceName: req.Interface})
		if err := writeResponse(out, resp, resp.GetStatus(), err); err != nil {
			return err
		}
		neighbor, err := c.server.GetInterfaceNeighbor(ctx, &pb.GetInterfaceNeighborRequest{InterfaceName: req.Interface})
		if err != nil || neighbor.GetStatus().GetCode() != 0 {
			// An interface without an LLDP neighbor is not a failure.
			return nil
		}
		return writeResponse(out, neighbor, neighbor.GetStatus(), nil)
	case api.SwitchCommandReboot:
		if err := c.reboot(ctx, "SwitchCommand request "+req.ID); err != nil {
			return err
		}
		_, err := fmt.Fprintln(out, "reboot accepted by the switch")
		return err
	}
	return fmt.Errorf("%w: %s", switchcommand.ErrNotSupported, d.Name)
}

// Observe reads one entry through GetNetworkResource, which never writes.
func (c *switchletCommander) Observe(ctx context.Context, e agent.SwitchConfigEntry) (*agent.NetworkResult, error) {
	if e.Network == nil {
		return nil, errors.New("entry without a network request")
	}
	resp, err := c.server.GetNetworkResource(ctx, &pb.NetworkRequest{Kind: e.Network.Kind, OwnerId: e.Network.OwnerID, SpecJson: e.Network.Spec})
	if err != nil {
		return nil, err
	}
	if st := resp.GetStatus(); st.GetCode() != 0 {
		return nil, fmt.Errorf("code %d: %s", st.GetCode(), st.GetMessage())
	}
	r := resp.GetResult()
	return &agent.NetworkResult{Exists: r.GetExists(), ConfigurationVerified: r.GetConfigurationVerified(), RuntimeVerified: r.GetRuntimeVerified(),
		PersistenceVerified: r.GetPersistenceVerified(), Observed: r.GetObservedJson(), Message: r.GetMessage()}, nil
}

// writeResponse writes a handler's response as indented JSON, or the
// handler's error.
func writeResponse(out io.Writer, m proto.Message, st *pb.Status, err error) error {
	if err != nil {
		return err
	}
	if st.GetCode() != 0 {
		return fmt.Errorf("code %d: %s", st.GetCode(), st.GetMessage())
	}
	raw, err := protojson.Marshal(m)
	if err != nil {
		return err
	}
	// protojson's spacing is not stable; compact and indent it.
	var compact, buf bytes.Buffer
	if err := json.Compact(&compact, raw); err != nil {
		return err
	}
	if err := json.Indent(&buf, compact.Bytes(), "", "  "); err != nil {
		return err
	}
	buf.WriteByte('\n')
	_, err = out.Write(buf.Bytes())
	return err
}

// runArgv runs argv directly, without a shell and with an empty
// environment. stdout goes to out; stderr is kept short for the error.
func runArgv(ctx context.Context, argv []string, out io.Writer) error {
	if len(argv) == 0 {
		return errors.New("empty argv")
	}
	cmd := exec.CommandContext(ctx, argv[0], argv[1:]...)
	cmd.Env = []string{}
	cmd.Stdin = nil
	cmd.Stdout = out
	stderr := &switchcommand.LimitedBuffer{Limit: 2048}
	cmd.Stderr = stderr
	cmd.WaitDelay = 2 * time.Second
	if err := cmd.Run(); err != nil {
		if s := stderr.String(); s != "" {
			return fmt.Errorf("%w: %s", err, s)
		}
		return err
	}
	return nil
}

// rebootViaHostService asks SONiC's host service for a cold reboot. The host
// service runs SONiC's reboot script in its own thread and answers before
// the switch goes down.
func rebootViaHostService(ctx context.Context, message string) error {
	conn, err := dbus.ConnectSystemBus()
	if err != nil {
		return fmt.Errorf("connect to D-Bus: %w", err)
	}
	defer func() { _ = conn.Close() }()
	return issueReboot(ctx, conn.Object("org.SONiC.HostService", "/org/SONiC/HostService/reboot").CallWithContext, message)
}

// rebootMethodCold is gNOI's RebootMethod COLD, which the host service's
// reboot module takes.
const rebootMethodCold = 1

func issueReboot(ctx context.Context, call func(context.Context, string, dbus.Flags, ...any) *dbus.Call, message string) error {
	request, err := json.Marshal(map[string]any{"method": rebootMethodCold, "message": message})
	if err != nil {
		return err
	}
	var code int32
	var output string
	if err := call(ctx, "org.SONiC.HostService.reboot.issue_reboot", 0, []string{string(request)}).Store(&code, &output); err != nil {
		return fmt.Errorf("reboot through the SONiC host service: %w", err)
	}
	if code != 0 {
		return fmt.Errorf("the SONiC host service refused the reboot (code %d): %s", code, output)
	}
	return nil
}
