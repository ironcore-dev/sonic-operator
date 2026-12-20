// SPDX-License-Identifier: Apache-2.0

package agent_server

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/godbus/dbus/v5"
	admissionregistrationv1 "k8s.io/api/admissionregistration/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/envtest"
	"sigs.k8s.io/yaml"

	api "github.com/kubermatic-labs/sonic-operator/api/v1alpha1"
	"github.com/kubermatic-labs/sonic-operator/internal/agent/ceiling"
	"github.com/kubermatic-labs/sonic-operator/internal/agent/sonic"
	agent "github.com/kubermatic-labs/sonic-operator/internal/agent/types"
	"github.com/kubermatic-labs/sonic-operator/internal/kubectlsonic"
	"github.com/kubermatic-labs/sonic-operator/internal/switchcommand"
	"github.com/kubermatic-labs/sonic-operator/internal/switchlet"
)

// commandBackend answers the agent's device read on top of the transaction
// test backend.
type commandBackend struct{ *txBackend }

func (commandBackend) GetDeviceInfo(context.Context) (*agent.SwitchDevice, *agent.Status) {
	return &agent.SwitchDevice{Hwsku: "Force10-S6000", SonicOSVersion: "202511", LocalMacAddress: "aa:bb:cc:00:00:01"}, nil
}

// recordingExec records the argv the commander runs instead of running it.
type recordingExec struct {
	mu    sync.Mutex
	argvs [][]string
}

func (r *recordingExec) run(_ context.Context, argv []string, out io.Writer) error {
	r.mu.Lock()
	r.argvs = append(r.argvs, slices.Clone(argv))
	r.mu.Unlock()
	_, err := io.WriteString(out, `{"default":{"ipv4Unicast":{"peerCount":0}}}`+"\n")
	return err
}

// auditEvent is the part of an audit event the test reads.
type auditEvent struct {
	Stage string `json:"stage"`
	Verb  string `json:"verb"`
	User  struct {
		Username string `json:"username"`
	} `json:"user"`
	ObjectRef struct {
		Resource    string `json:"resource"`
		Subresource string `json:"subresource"`
		Name        string `json:"name"`
	} `json:"objectRef"`
	ResponseStatus struct {
		Code int `json:"code"`
	} `json:"responseStatus"`
	RequestObject json.RawMessage `json:"requestObject"`
}

func readAudit(t *testing.T, path string) []auditEvent {
	t.Helper()
	f, err := os.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = f.Close() }()
	var out []auditEvent
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 1<<20), 16<<20)
	for sc.Scan() {
		var ev auditEvent
		if err := json.Unmarshal(sc.Bytes(), &ev); err != nil {
			t.Fatal(err)
		}
		out = append(out, ev)
	}
	return out
}

// userClient returns a client of a user bound to a ClusterRole of the shipped
// manifests.
func userClient(t *testing.T, e *switchletEnv, user, roleFile string) client.Client {
	t.Helper()
	data, err := os.ReadFile(filepath.Join("..", "..", "..", "config", "rbac", roleFile))
	if err != nil {
		t.Fatal(err)
	}
	role := &rbacv1.ClusterRole{}
	if err := yaml.Unmarshal(data, role); err != nil {
		t.Fatal(err)
	}
	ctx := t.Context()
	if err := e.admin.Create(ctx, role); err != nil {
		t.Fatal(err)
	}
	if err := e.admin.Create(ctx, &rbacv1.ClusterRoleBinding{
		ObjectMeta: metav1.ObjectMeta{Name: user},
		RoleRef:    rbacv1.RoleRef{APIGroup: rbacv1.GroupName, Kind: "ClusterRole", Name: role.Name},
		Subjects:   []rbacv1.Subject{{Kind: rbacv1.UserKind, APIGroup: rbacv1.GroupName, Name: user}},
	}); err != nil {
		t.Fatal(err)
	}
	u, err := e.env.AddUser(envtest.User{Name: user}, e.restConfig)
	if err != nil {
		t.Fatal(err)
	}
	scheme := runtime.NewScheme()
	_ = clientgoscheme.AddToScheme(scheme)
	_ = api.AddToScheme(scheme)
	c, err := client.New(u.Config(), client.Options{Scheme: scheme})
	if err != nil {
		t.Fatal(err)
	}
	return c
}

// A command reaches a switch only through kube-apiserver: a user with write
// access to SwitchCommand runs it with kubectl sonic, the switchlet runs it
// with its own per-switch identity and RBAC and writes the result, a user
// without write access cannot run anything, and the audit log records who
// issued each command. Diff compares the SwitchConfig with the running
// configuration; Reboot outside the write ceiling is refused, and exec
// commands run their fixed argv.
func TestSwitchCommandThroughKubeAPIServer(t *testing.T) {
	auditDir := t.TempDir()
	auditLog := filepath.Join(auditDir, "audit.log")
	exec := &recordingExec{}
	var rebooted bool
	e := newSwitchletEnv(t, "cmd-leaf", switchletEnvOptions{
		env: func(env *envtest.Environment) {
			policy, err := filepath.Abs(filepath.Join("..", "..", "..", "config", "audit", "switchcommand-policy.yaml"))
			if err != nil {
				t.Fatal(err)
			}
			env.ControlPlane.GetAPIServer().Configure().Set("audit-policy-file", policy).Set("audit-log-path", auditLog)
		},
		config: func(e *switchletEnv, c *switchlet.Config) {
			e.server.SwitchAgent = commandBackend{e.backend}
			writes, err := ceiling.Parse("base,network")
			if err != nil {
				t.Fatal(err)
			}
			commander := newSwitchletCommander(e.server, writes)
			commander.exec = exec.run
			commander.reboot = func(context.Context, string) error { rebooted = true; return nil }
			c.Commander, c.MaxCommandOutput = commander, 64*1024
		},
	})
	ctx := t.Context()
	gen := e.setSpec(vrfs("Vrf-red"))
	e.run()
	eventually(t, "generation applied", func() bool { return e.switchConfig().Status.AppliedGeneration == gen })

	alice := userClient(t, e, "alice", "switchcommand_editor_role.yaml")
	bob := userClient(t, e, "bob", "switchcommand_viewer_role.yaml")
	ns, name := switchletTestNamespace, e.sw.Name
	request := func(command api.SwitchCommandName) api.SwitchCommandRequest {
		return api.SwitchCommandRequest{ID: kubectlsonic.NewRequestID(time.Now()), Command: command, TimeoutSeconds: 10}
	}
	run := func(c client.Client, command api.SwitchCommandName) *api.SwitchCommandStatus {
		t.Helper()
		r := request(command)
		if _, err := kubectlsonic.Issue(ctx, c, ns, name, r); err != nil {
			t.Fatal(err)
		}
		st, err := kubectlsonic.Wait(ctx, c, ns, name, r.ID, 20*time.Second, 50*time.Millisecond)
		if err != nil {
			t.Fatal(err)
		}
		return st
	}

	// 1. Without write access to SwitchCommand, bob can run nothing: not by
	// creating the SwitchCommand, and not by writing a request into it.
	if _, err := kubectlsonic.Issue(ctx, bob, ns, name, request(api.SwitchCommandShowVersion)); !apierrors.IsForbidden(err) {
		t.Fatalf("bob created a command: %v", err)
	}

	// 2. alice runs ShowVersion; the switchlet answers from the agent.
	st := run(alice, api.SwitchCommandShowVersion)
	if st.Phase != api.SwitchCommandSucceeded || !strings.Contains(st.Output, "Force10-S6000") || st.ExecutedBy != e.user {
		t.Fatalf("ShowVersion: %+v", st)
	}
	if _, err := kubectlsonic.Issue(ctx, bob, ns, name, request(api.SwitchCommandShowVersion)); !apierrors.IsForbidden(err) {
		t.Fatalf("bob wrote a request: %v", err)
	}
	cmd := &api.SwitchCommand{}
	if err := bob.Get(ctx, client.ObjectKey{Namespace: ns, Name: name}, cmd); err != nil {
		t.Fatalf("bob cannot read the result: %v", err)
	}
	cmd.Spec.Request = &api.SwitchCommandRequest{ID: "bob-1", Command: api.SwitchCommandReboot}
	if err := bob.Update(ctx, cmd); !apierrors.IsForbidden(err) {
		t.Fatalf("bob updated the SwitchCommand: %v", err)
	}
	if err := bob.Status().Update(ctx, cmd); !apierrors.IsForbidden(err) {
		t.Fatalf("bob wrote the status: %v", err)
	}

	// 3. Diff through kubectl sonic: in sync, then missing once the VRF is
	// gone from the running configuration.
	var out bytes.Buffer
	plugin := func(args ...string) error {
		out.Reset()
		cmd := kubectlsonic.NewCommand(&kubectlsonic.Options{Client: alice, Out: &out, PollInterval: 50 * time.Millisecond})
		cmd.SetArgs(args)
		return cmd.ExecuteContext(ctx)
	}
	if err := plugin("diff", name); err != nil {
		t.Fatalf("diff: %v\n%s", err, out.String())
	}
	if strings.Contains(out.String(), "VRF/Vrf-red") || !strings.Contains(out.String(), "1 in sync, 0 drifted, 0 missing") {
		t.Fatalf("diff output:\n%s", out.String())
	}
	e.backend.mu.Lock()
	e.backend.applied[switchlet.OwnerID("VRF", "Vrf-red")] = false
	e.backend.mu.Unlock()
	if err := plugin("diff", name); !errors.Is(err, kubectlsonic.ErrDifferences) {
		t.Fatalf("diff of a missing VRF: %v\n%s", err, out.String())
	}
	if !strings.Contains(out.String(), "Missing  VRF/Vrf-red") || !strings.Contains(out.String(), `+ name: "Vrf-red"`) {
		t.Fatalf("diff output:\n%s", out.String())
	}

	// 4. Status, fleet and per switch.
	if err := plugin("status"); err != nil || !strings.Contains(out.String(), name) || !strings.Contains(out.String(), "Diff Succeeded") {
		t.Fatalf("status: %v\n%s", err, out.String())
	}
	if err := plugin("status", name); err != nil || !strings.Contains(out.String(), "Applied / attempted / failed:") || !strings.Contains(out.String(), "Configured") {
		t.Fatalf("status %s: %v\n%s", name, err, out.String())
	}

	// 5. An exec command runs its fixed argv, without a shell.
	if err := plugin("show", name, "bgp-summary"); err != nil || !strings.Contains(out.String(), "peerCount") {
		t.Fatalf("show bgp-summary: %v\n%s", err, out.String())
	}
	exec.mu.Lock()
	argvs := exec.argvs
	exec.mu.Unlock()
	if len(argvs) != 1 || !slices.Equal(argvs[0], []string{switchcommand.Docker, "exec", "bgp", "vtysh", "-c", "show bgp vrf all summary json"}) {
		t.Fatalf("argv: %q", argvs)
	}

	// 6. Reboot is outside the switch's write ceiling: refused, not run.
	if err := plugin("reboot", name, "--yes"); err == nil || !strings.Contains(err.Error(), api.SwitchCommandReasonOutsideWriteCeiling) {
		t.Fatalf("reboot: %v", err)
	}
	if rebooted {
		t.Fatal("rebooted outside the write ceiling")
	}

	// 6b. With the optional admission policy, alice's editor role runs
	// reads but no longer issues a Reboot; carol, who also holds the reboot
	// role, does (and the switch's ceiling still refuses it).
	installRebootPolicy(t, e)
	carol := userClient(t, e, "carol", "switchcommand_reboot_role.yaml")
	if err := e.admin.Create(ctx, &rbacv1.ClusterRoleBinding{
		ObjectMeta: metav1.ObjectMeta{Name: "carol-editor"},
		RoleRef:    rbacv1.RoleRef{APIGroup: rbacv1.GroupName, Kind: "ClusterRole", Name: "switchcommand-editor-role"},
		Subjects:   []rbacv1.Subject{{Kind: rbacv1.UserKind, APIGroup: rbacv1.GroupName, Name: "carol"}},
	}); err != nil {
		t.Fatal(err)
	}
	eventually(t, "the reboot policy refuses alice", func() bool {
		r := request(api.SwitchCommandReboot)
		_, err := kubectlsonic.Issue(ctx, alice, ns, name, r)
		if err == nil {
			// Admitted before the policy took effect; let the switch finish it.
			_, _ = kubectlsonic.Wait(ctx, alice, ns, name, r.ID, 20*time.Second, 50*time.Millisecond)
			return false
		}
		return strings.Contains(err.Error(), "needs create on switchcommands/reboot")
	})
	if err := plugin("reboot", name, "--yes"); err == nil || !strings.Contains(err.Error(), "switchcommand-reboot-role") {
		t.Fatalf("alice's reboot under the policy: %v", err)
	}
	if st := run(alice, api.SwitchCommandShowVersion); st.Phase != api.SwitchCommandSucceeded {
		t.Fatalf("alice's read under the policy: %+v", st)
	}
	if st := run(carol, api.SwitchCommandReboot); st.Phase != api.SwitchCommandRefused || st.Reason != api.SwitchCommandReasonOutsideWriteCeiling {
		t.Fatalf("carol's reboot: %+v", st)
	}

	// alice cannot turn a request she may issue into a Reboot: not by
	// changing the command under the same id (the CRD keeps a request with
	// an unchanged id immutable, before or after the switch started it), and
	// not by removing the request and setting a Reboot with the same id.
	// Neither the spec write nor a status write changes the request.
	// Removing the request (kubectl sonic cancel) stays allowed under the
	// policy, also when it leaves the spec empty.
	cur := func() *api.SwitchCommand {
		t.Helper()
		c := &api.SwitchCommand{}
		if err := e.admin.Get(ctx, client.ObjectKey{Namespace: ns, Name: name}, c); err != nil {
			t.Fatal(err)
		}
		return c
	}
	x := request(api.SwitchCommandShowVersion)
	if _, err := kubectlsonic.Issue(ctx, alice, ns, name, x); err != nil {
		t.Fatal(err)
	}
	swapped := cur()
	swapped.Spec.Request.Command = api.SwitchCommandReboot
	if err := alice.Update(ctx, swapped); err == nil || !strings.Contains(err.Error(), "a request is immutable") {
		t.Fatalf("alice changed her request to a Reboot under the same id: %v", err)
	}
	if _, err := kubectlsonic.Wait(ctx, alice, ns, name, x.ID, 20*time.Second, 50*time.Millisecond); err != nil {
		t.Fatal(err)
	}
	swapped = cur()
	swapped.Spec.Request.Command = api.SwitchCommandReboot
	if err := alice.Update(ctx, swapped); err == nil || !strings.Contains(err.Error(), "a request is immutable") {
		t.Fatalf("alice changed her finished request to a Reboot under the same id: %v", err)
	}
	if _, err := kubectlsonic.Cancel(ctx, alice, ns, name); err != nil {
		t.Fatal(err)
	}
	// The CRD refuses the reused id before the policy sees the request.
	readded := cur()
	reboot := kubectlsonic.WithValidity(api.SwitchCommandRequest{ID: x.ID, Command: api.SwitchCommandReboot, TimeoutSeconds: 10}, time.Now(), time.Minute)
	readded.Spec.Request = &reboot
	if err := alice.Update(ctx, readded); err == nil || !strings.Contains(err.Error(), "already reported a request with this id") {
		t.Fatalf("alice set a Reboot with a reused id: %v", err)
	}
	statusWrite := cur()
	statusWrite.Spec.Request = readded.Spec.Request
	_ = alice.Status().Update(ctx, statusWrite)
	if c := cur(); c.Spec.Request != nil {
		t.Fatalf("the request changed: %+v", c.Spec.Request)
	}

	// A metadata change of a Reboot request carol issued, with the request
	// unchanged, is not a new reboot: alice may make it.
	y := request(api.SwitchCommandReboot)
	if _, err := kubectlsonic.Issue(ctx, carol, ns, name, y); err != nil {
		t.Fatal(err)
	}
	if _, err := kubectlsonic.Wait(ctx, carol, ns, name, y.ID, 20*time.Second, 50*time.Millisecond); err != nil {
		t.Fatal(err)
	}
	labelled := cur()
	labelled.Labels["example.com/note"] = "checked"
	if err := alice.Update(ctx, labelled); err != nil {
		t.Fatalf("alice's metadata change of carol's reboot: %v", err)
	}
	if rebooted {
		t.Fatal("rebooted outside the write ceiling")
	}

	// 7. The audit log names who issued every command, with the request,
	// and records bob's refused attempts.
	events := readAudit(t, auditLog)
	issued := map[string]int{}
	var bobDenied int
	for _, ev := range events {
		if ev.Stage != "ResponseComplete" || ev.ObjectRef.Resource != "switchcommands" || ev.ObjectRef.Subresource != "" {
			continue
		}
		if ev.User.Username == "bob" && ev.ResponseStatus.Code == 403 {
			bobDenied++
		}
		if ev.User.Username == "alice" && ev.ResponseStatus.Code < 300 {
			var obj api.SwitchCommand
			if err := json.Unmarshal(ev.RequestObject, &obj); err != nil {
				t.Fatalf("request object of %s: %v", ev.Verb, err)
			}
			if obj.Spec.Request != nil {
				issued[string(obj.Spec.Request.Command)]++
			}
		}
	}
	for _, c := range []string{"ShowVersion", "Diff", "ShowBGPSummary", "Reboot"} {
		if issued[c] == 0 {
			t.Fatalf("no audit event of alice issuing %s: %v", c, issued)
		}
	}
	if issued["Diff"] != 2 || bobDenied < 2 {
		t.Fatalf("audit: issued %v, bob denied %d", issued, bobDenied)
	}
}

// installRebootPolicy creates the shipped admission policy that separates
// Reboot from the other commands.
func installRebootPolicy(t *testing.T, e *switchletEnv) {
	t.Helper()
	for _, f := range []struct {
		file string
		obj  client.Object
	}{
		{"policy.yaml", &admissionregistrationv1.ValidatingAdmissionPolicy{}},
		{"binding.yaml", &admissionregistrationv1.ValidatingAdmissionPolicyBinding{}},
	} {
		data, err := os.ReadFile(filepath.Join("..", "..", "..", "config", "switchcommand-reboot", f.file))
		if err != nil {
			t.Fatal(err)
		}
		if err := yaml.UnmarshalStrict(data, f.obj); err != nil {
			t.Fatal(err)
		}
		if err := e.admin.Create(t.Context(), f.obj); err != nil {
			t.Fatal(err)
		}
	}
}

// The commander validates and checks the ceiling itself, also when called
// directly, and asks the host service for a cold reboot only inside the
// ceiling.
func TestSwitchletCommanderGates(t *testing.T) {
	var argvs [][]string
	var reboots []string
	c := newSwitchletCommander(&proxyServer{}, ceiling.Ceiling{})
	c.exec = func(_ context.Context, argv []string, _ io.Writer) error { argvs = append(argvs, argv); return nil }
	c.reboot = func(_ context.Context, m string) error { reboots = append(reboots, m); return nil }
	ctx := t.Context()
	for _, r := range []api.SwitchCommandRequest{
		{ID: "r1", Command: "ShowVersion; reboot"},
		{ID: "r1", Command: api.SwitchCommandShowIPRoute, VRF: "Vrf-a; reboot"},
		{ID: "r1", Command: api.SwitchCommandShowInterface, Interface: "Ethernet0 $(reboot)"},
	} {
		if err := c.Run(ctx, r, io.Discard); !errors.Is(err, switchcommand.ErrInvalid) {
			t.Fatalf("%+v: %v", r, err)
		}
	}
	if err := c.Run(ctx, api.SwitchCommandRequest{ID: "r1", Command: api.SwitchCommandReboot}, io.Discard); !errors.Is(err, switchcommand.ErrOutsideWriteCeiling) {
		t.Fatalf("reboot under observe-only: %v", err)
	}
	if len(argvs) != 0 || len(reboots) != 0 {
		t.Fatalf("ran %q, rebooted %q", argvs, reboots)
	}
	writes, err := ceiling.Parse("reboot")
	if err != nil {
		t.Fatal(err)
	}
	c.writes = writes
	if err := c.Run(ctx, api.SwitchCommandRequest{ID: "r2", Command: api.SwitchCommandReboot}, io.Discard); err != nil || len(reboots) != 1 {
		t.Fatalf("reboot inside the ceiling: %v %q", err, reboots)
	}
	if err := c.Run(ctx, api.SwitchCommandRequest{ID: "r3", Command: api.SwitchCommandShowIPRoute, VRF: "Vrf-a"}, io.Discard); err != nil ||
		!slices.Equal(argvs[0], []string{switchcommand.Docker, "exec", "bgp", "vtysh", "-c", "show ip route vrf Vrf-a json"}) {
		t.Fatalf("ShowIPRoute: %v %q", err, argvs)
	}
}

// The reboot asks SONiC's host service for gNOI's cold reboot.
func TestIssueRebootRequest(t *testing.T) {
	var method string
	var args []any
	call := func(_ context.Context, m string, _ dbus.Flags, a ...any) *dbus.Call {
		method, args = m, a
		return &dbus.Call{Body: []any{int32(0), ""}}
	}
	if err := issueReboot(t.Context(), call, "SwitchCommand request r1"); err != nil {
		t.Fatal(err)
	}
	if method != "org.SONiC.HostService.reboot.issue_reboot" || len(args) != 1 {
		t.Fatalf("%s %v", method, args)
	}
	opts, ok := args[0].([]string)
	if !ok || len(opts) != 1 {
		t.Fatalf("options: %#v", args[0])
	}
	var req map[string]any
	if err := json.Unmarshal([]byte(opts[0]), &req); err != nil || req["method"] != float64(1) || req["message"] != "SwitchCommand request r1" {
		t.Fatalf("request %s: %v", opts[0], err)
	}
	refuse := func(context.Context, string, dbus.Flags, ...any) *dbus.Call {
		return &dbus.Call{Body: []any{int32(1), "reboot in progress"}}
	}
	if err := issueReboot(t.Context(), refuse, "x"); err == nil || !strings.Contains(err.Error(), "reboot in progress") {
		t.Fatalf("refused reboot: %v", err)
	}
}

// The boot ID is the kernel's boot ID from the boot-relative clock, which
// does not follow steps of the wall clock.
func TestBootID(t *testing.T) {
	c := &switchletCommander{clock: &txClock{}}
	if id, err := c.BootID(); err != nil || id != "boot" {
		t.Fatalf("boot ID: %q %v", id, err)
	}
	real := newSwitchletCommander(nil, ceiling.Ceiling{})
	id, err := real.BootID()
	if err != nil {
		t.Skipf("no boot ID here: %v", err)
	}
	if len(id) != 36 {
		t.Fatalf("boot ID %q", id)
	}
}

type fakeContainers struct {
	on    bool
	argvs [][]string
}

func (f *fakeContainers) ContainerAccess() bool { return f.on }
func (f *fakeContainers) RunContainerCommand(_ context.Context, args []string, out io.Writer) error {
	f.argvs = append(f.argvs, args)
	_, err := io.WriteString(out, "{}")
	return err
}

// With SONiC container access a show command in the bgp container goes to
// the Docker Engine API: no docker CLI is started.
func TestSwitchletCommandThroughDockerAPI(t *testing.T) {
	var argvs [][]string
	c := newSwitchletCommander(&proxyServer{}, ceiling.Ceiling{})
	c.exec = func(_ context.Context, argv []string, _ io.Writer) error { argvs = append(argvs, argv); return nil }
	containers := &fakeContainers{on: true}
	c.containers = containers
	var out bytes.Buffer
	for _, r := range []api.SwitchCommandRequest{
		{ID: "r1", Command: api.SwitchCommandShowBGPSummary},
		{ID: "r2", Command: api.SwitchCommandShowIPRoute, VRF: "Vrf-a"},
	} {
		if err := c.Run(t.Context(), r, &out); err != nil {
			t.Fatalf("%+v: %v", r, err)
		}
	}
	if len(argvs) != 0 || len(containers.argvs) != 2 || out.String() != "{}{}" {
		t.Fatalf("programs %q, API %q, out %q", argvs, containers.argvs, out.String())
	}
	if got := containers.argvs[1]; !slices.Equal(got, []string{"docker", "exec", "bgp", "vtysh", "-c", "show ip route vrf Vrf-a json"}) {
		t.Fatalf("argv %q", got)
	}
	// Without container access the docker CLI runs where there is one; in
	// the agent image there is none and the reason says so.
	containers.on = false
	err := c.Run(t.Context(), api.SwitchCommandRequest{ID: "r3", Command: api.SwitchCommandShowBGPSummary}, io.Discard)
	if _, statErr := os.Stat(switchcommand.Docker); statErr != nil {
		if !errors.Is(err, sonic.ErrContainerAccessOff) || len(argvs) != 0 {
			t.Fatalf("without docker: %v %q", err, argvs)
		}
	} else if err != nil || len(argvs) != 1 {
		t.Fatalf("with docker: %v %q", err, argvs)
	}
}
