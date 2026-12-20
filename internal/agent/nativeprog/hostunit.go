// SPDX-License-Identifier: Apache-2.0

package nativeprog

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/netip"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/godbus/dbus/v5"
)

// Host units run the switch's own programs, which the agent image does not
// have (sonic-cfggen, python3, chronyd, chronyc, ntpq, the ip writes), on
// the host: each run is a transient systemd service that systemd starts for
// the agent over D-Bus (StartTransientUnit), the way systemd-run does. The
// agent already runs as root with the host's system bus, so this grants
// nothing new; what it adds is the program.
//
// Only an allowlisted program runs: a fixed absolute path on the host and
// an argv of a fixed form (hostCommand). The agent builds every argv in
// code; request input reaches one only as a value that the form checks
// again (an address, a prefix, a MAC address, a template of a fixed set).
//
// Stdin, stdout and stderr are files in a directory that both the agent and
// the host see (HostDir); systemd opens them for the program. A unit that
// only reads or renders runs sandboxed: the whole file system read-only
// except its own directory (ProtectSystem=strict, ReadWritePaths), no new
// privileges, a private /tmp, and no network where it needs none
// (PrivateNetwork). Only the ip writes have the host's network, and no unit
// may write a file outside its directory.

// HostDir is the directory of the host units' input and output files, as the
// agent sees it (Container) and as systemd on the host opens it (Host). They
// differ when the agent runs in a container that mounts the host's
// directory elsewhere; HostPath maps between them.
type HostDir struct {
	Container string
	Host      string
}

func (d HostDir) valid() error {
	for _, p := range []string{d.Container, d.Host} {
		if !filepath.IsAbs(p) || filepath.Clean(p) != p || p == "/" {
			return fmt.Errorf("host unit directory %q: not an absolute directory path", p)
		}
		if SharedDir(p) {
			return fmt.Errorf("host unit directory %q: a shared system directory, or one under /etc, /home or /root; give the agent a directory of its own, for example /var/lib/sonic-operator-host-units", p)
		}
	}
	return nil
}

// sharedDirs are system directories that others use. The host unit
// directory is never one of them: the runner removes its own entries there
// and needs it private.
var sharedDirs = []string{
	"/bin", "/boot", "/dev", "/dev/shm", "/etc", "/etc/sonic", "/home", "/host", "/lib", "/lib64",
	"/media", "/mnt", "/opt", "/proc", "/root", "/run", "/sbin", "/srv", "/sys", "/tmp",
	"/usr", "/usr/bin", "/usr/lib", "/usr/local", "/usr/local/bin", "/usr/sbin", "/usr/share",
	"/var", "/var/cache", "/var/lib", "/var/local", "/var/log", "/var/opt", "/var/run",
	"/var/spool", "/var/tmp",
}

// othersTrees are trees whose directories belong to users or to the system's
// configuration (a home such as /home/admin, /etc/sonic-operator). No
// directory under them is a host unit directory: the ZTP script makes the
// directory root's and private (install -d -m 0700 -o root -g root).
var othersTrees = []string{"/etc", "/home", "/root"}

// SharedDir reports whether p, a clean absolute path, is a shared system
// directory, or a directory under /etc, /home or /root, that cannot be a
// host unit directory.
func SharedDir(p string) bool {
	if slices.Contains(sharedDirs, p) {
		return true
	}
	for _, tree := range othersTrees {
		if strings.HasPrefix(p, tree+"/") {
			return true
		}
	}
	return false
}

// HostPath returns the host path of p, a path under d.Container, and
// whether p is under d.Container.
func (d HostDir) HostPath(p string) (string, bool) {
	if !filepath.IsAbs(p) {
		return "", false
	}
	rel, err := filepath.Rel(d.Container, filepath.Clean(p))
	if err != nil || rel == "." || rel == ".." || strings.HasPrefix(rel, "../") {
		return "", false
	}
	return filepath.Join(d.Host, rel), true
}

// inputFile returns the host path of p when p is a file InputFile made: an
// .input-* file directly in d.Container. Any other file under the directory
// (another unit's stdin or output, which hold request data) is refused as a
// template, which sonic-cfggen would run as root.
func (d HostDir) inputFile(p string) (string, bool) {
	if !filepath.IsAbs(p) || filepath.Clean(p) != p || filepath.Dir(p) != d.Container || !strings.HasPrefix(filepath.Base(p), inputPrefix) {
		return "", false
	}
	return d.HostPath(p)
}

// ConfigSaveLock is the file in the host unit directory whose flock the
// agent holds while it saves the running configuration, and the generated
// ZTP script while it rewrites the saved configuration's hostname. It is
// neither a unit's directory nor an input file, so removeEnded keeps it.
const ConfigSaveLock = ".config-save.lock"

// inputPrefix names the files InputFile writes.
const inputPrefix = ".input-"

// ErrNotAllowed refuses an argv that is not an allowlisted host program.
var ErrNotAllowed = errors.New("not an allowlisted host program")

// hostProgram is an allowlisted program on the host.
type hostProgram struct {
	// path is the program's absolute path on the host.
	path string
	// timeout bounds one run (TimeoutStartSec, RuntimeMaxSec).
	timeout time.Duration
}

// The host programs. Their paths are those of SONiC's Debian images.
var hostPrograms = map[string]hostProgram{
	"sonic-cfggen": {path: "/usr/local/bin/sonic-cfggen", timeout: 60 * time.Second},
	"python3":      {path: "/usr/bin/python3", timeout: 30 * time.Second},
	"chronyd":      {path: "/usr/sbin/chronyd", timeout: 15 * time.Second},
	"chronyc":      {path: "/usr/bin/chronyc", timeout: 15 * time.Second},
	"ntpq":         {path: "/usr/bin/ntpq", timeout: 15 * time.Second},
	"ip":           {path: "/bin/ip", timeout: 15 * time.Second},
	"test":         {path: "/usr/bin/test", timeout: 10 * time.Second},
}

// HostProgramPath returns the host path of an allowlisted program.
func HostProgramPath(name string) (string, bool) {
	p, ok := hostPrograms[name]
	return p.path, ok
}

// hostCommand is an argv the allowlist accepts.
type hostCommand struct {
	name    string
	program hostProgram
	// args are the arguments after the program, with paths under the
	// container's HostDir mapped to the host.
	args []string
	// network: the program needs the host's network (Redis over TCP, the
	// daemons' UDP control ports, the kernel's routing tables).
	network bool
	// writes: the program changes the host (kernel state). Write units run
	// one at a time, each after every earlier write unit has ended; the
	// units that only read do not hold them up.
	writes bool
	// stopTimeout, when set, is the unit's own TimeoutStopUSec: how long
	// systemd waits after SIGTERM before SIGKILL. A program that ignores
	// SIGTERM to finish its bounded steps sets it, so that a short
	// DefaultTimeoutStopSec of the host cannot kill it between them.
	stopTimeout time.Duration
}

// ChronydCheckScript runs `chronyd -p -f /dev/stdin` with the unit's stdin,
// output and error through pipes (see HostDir.command).
const ChronydCheckScript = `import subprocess,sys
r=subprocess.run(['/usr/sbin/chronyd','-p','-f','/dev/stdin'],input=sys.stdin.buffer.read(),stdout=subprocess.PIPE,stderr=subprocess.PIPE,timeout=10)
sys.stdout.buffer.write(r.stdout)
sys.stderr.buffer.write(r.stderr[-4096:])
sys.exit(r.returncode)
`

// SetMACScript sets eth0's MAC address with the link down, as one host unit:
// `ip link set dev eth0 down`, `... address MAC` (only after the link went
// down) and `... up`, which runs whatever happened before, so the link is not
// left down between the steps. A stop (the caller's deadline, the unit's
// timeout) does not end it between the steps either: it ignores SIGTERM and
// each step is bounded (5 s each, 15 s in all); the unit's own stop timeout
// (setMACStopTimeout) lets all three end before systemd sends SIGKILL.
const SetMACScript = `import signal,subprocess,sys
signal.signal(signal.SIGTERM,signal.SIG_IGN)
def ip(*a):
    try:
        return subprocess.run(['/bin/ip','link','set','dev','eth0']+list(a),timeout=5).returncode
    except Exception:
        return 1
r=ip('down')
if r==0:
    r=ip('address',sys.argv[1])
u=ip('up')
sys.exit(r or u)
`

// setMACStopTimeout is the SetMACScript unit's TimeoutStopUSec: longer than
// its three bounded steps (3 x 5 s), whatever the host's default.
const setMACStopTimeout = 20 * time.Second

// Templates the host renders from stdin.
var hostTemplates = []string{
	"/usr/share/sonic/templates/interfaces.j2",
	"/usr/share/sonic/templates/chrony.conf.j2",
	"/usr/share/sonic/templates/ntp.conf.j2",
}

// hostScript is an allowlisted `python3 -c SCRIPT ARG...`.
type hostScript struct {
	args    func([]string) bool
	network bool
}

var (
	scriptsMu   sync.RWMutex
	hostScripts = map[string]hostScript{}
)

// AllowHostScript allows `python3 -c script ARG...` as a host unit when args
// accepts the arguments. script is a constant of the caller; network says
// whether it needs the host's network. Packages call it from init.
func AllowHostScript(script string, args func([]string) bool, network bool) {
	scriptsMu.Lock()
	defer scriptsMu.Unlock()
	hostScripts[script] = hostScript{args: args, network: network}
}

func lookupScript(script string) (hostScript, bool) {
	scriptsMu.RLock()
	defer scriptsMu.RUnlock()
	s, ok := hostScripts[script]
	return s, ok
}

// command checks args against the allowlist.
//
//nolint:gocyclo // One case per allowlisted argv form.
func (d HostDir) command(args []string) (hostCommand, error) {
	if len(args) == 0 {
		return hostCommand{}, ErrNotAllowed
	}
	program, ok := hostPrograms[args[0]]
	if !ok {
		return hostCommand{}, fmt.Errorf("%s: %w", args[0], ErrNotAllowed)
	}
	c := hostCommand{name: args[0], program: program, args: slices.Clone(args[1:])}
	a := c.args
	allowed := false
	switch c.name {
	case "sonic-cfggen":
		switch {
		case slices.Equal(a, []string{"-d", "--print-data"}):
			// CONFIG_DB; Redis may be reached over TCP.
			allowed, c.network = true, true
		case len(a) == 4 && a[0] == "-j" && a[1] == "/dev/stdin" && a[2] == "-t":
			if slices.Contains(hostTemplates, a[3]) {
				allowed = true
			} else if p, ok := d.inputFile(a[3]); ok {
				c.args[3], allowed = p, true
			}
		}
	case "python3":
		switch {
		case len(a) == 3 && a[0] == "-c" && a[1] == SetMACScript:
			// The MAC change of the management interface: a write.
			allowed = macAddress(a[2])
			c.network, c.writes, c.stopTimeout = true, true, setMACStopTimeout
		case len(a) >= 2 && a[0] == "-c":
			if s, ok := lookupScript(a[1]); ok && s.args(a[2:]) {
				allowed, c.network = true, s.network
			}
		}
	case "chronyd":
		// chronyd's AppArmor profile lets it read no file outside its
		// own directories, and on exec an inherited file it may not read
		// is replaced: the unit's stdin file would be. A pipe is kept, so
		// python3 hands the configuration (and the output) through pipes.
		if slices.Equal(a, []string{"-p", "-f", "/dev/stdin"}) {
			allowed, c.program, c.args = true, hostPrograms["python3"], []string{"-c", ChronydCheckScript}
		}
	case "chronyc":
		// chronyc falls back to chronyd's UDP port on localhost when it
		// cannot bind its Unix socket in the read-only /run/chrony.
		allowed, c.network = slices.Equal(a, []string{"-c", "-N", "sources"}), true
	case "ntpq":
		allowed, c.network = slices.Equal(a, []string{"-pn"}), true
	case "ip":
		allowed = ipWrite(a)
		c.network, c.writes = true, true
	case "test":
		if len(a) == 2 && a[0] == "-x" {
			for _, p := range hostPrograms {
				allowed = allowed || p.path == a[1]
			}
		}
	}
	if !allowed {
		return hostCommand{}, fmt.Errorf("%s with these arguments: %w", c.name, ErrNotAllowed)
	}
	return c, nil
}

// unitDescription names a unit by its program; the arguments, which can be
// a script, stay out of the unit's description.
func (c hostCommand) unitDescription() string {
	return "sonic-operator agent: " + c.program.path
}

// HostUnitError is a host unit that did not succeed. It names the unit,
// the program and how it ended; never its arguments or output.
type HostUnitError struct {
	Unit    string
	Program string
	// JobResult is the result of the start job (failed, timeout, canceled).
	JobResult string
	// Result is the service result (exit-code, signal, timeout, ...), when
	// systemd reported it.
	Result string
	// Status is the main process's exit status (ExecMainStatus).
	Status int
}

func (e *HostUnitError) Error() string {
	if e.Result == resultExitCode && e.Status == 203 {
		return fmt.Sprintf("host unit %s: %s is not on the host", e.Unit, e.Program)
	}
	switch {
	case e.Result == resultExitCode:
		return fmt.Sprintf("host unit %s: %s exited with status %d", e.Unit, e.Program, e.Status)
	case e.Result != "" && e.Result != "success":
		return fmt.Sprintf("host unit %s: %s ended with %s", e.Unit, e.Program, e.Result)
	}
	return fmt.Sprintf("host unit %s: %s: start job %s", e.Unit, e.Program, e.JobResult)
}

// ExitCode is the program's exit status, as *exec.ExitError has it; -1 when
// it did not exit by itself.
func (e *HostUnitError) ExitCode() int {
	if e.Result == resultExitCode {
		return e.Status
	}
	return -1
}

// HostUnits runs allowlisted host programs as transient systemd units.
type HostUnits struct {
	dir HostDir
	// writes serializes the units that change the host.
	writes sync.Mutex
	// cleanup removes, once, the directories of units of an earlier agent
	// process that ended.
	cleanup sync.Once
}

const (
	hostUnitPrefix = "sonic-operator-host-"
	// writeUnitPrefix names the units that change the host. Units named
	// sonic-operator-host-ip-* are the write units of an earlier agent
	// version, which named every unit by its program only.
	writeUnitPrefix = hostUnitPrefix + "write-"
	serviceIface    = "org.freedesktop.systemd1.Service"
	// hostOutputLimit bounds what a unit may print.
	hostOutputLimit = 16 << 20
)

// NewHostUnits returns a runner whose files are in dir. It creates
// dir.Container (mode 0700) when it is missing.
//
// The directory must be the agent's own: the runner removes entries in it
// that look like its own (sonic-operator-host-*, old .input-* files), and the
// host units read their input from it. An existing directory is used only
// when it is a directory (not a link) owned by the agent's user with mode
// 0700. One with another mode is made 0700 only when it is owned by the
// agent's user, has no sticky, setuid or setgid bit and is empty, as a
// container runtime creates a missing bind-mount source (0755); a shared
// directory (/tmp, /var/lib) is refused, never changed.
//
// The checks, the listing and the chmod all go through one descriptor of the
// directory, opened without following a link (O_NOFOLLOW), so a directory
// swapped for a link in between cannot redirect the chmod to the link's
// target. A path that no longer names the checked directory afterwards is
// refused.
func NewHostUnits(dir HostDir) (*HostUnits, error) {
	if err := dir.valid(); err != nil {
		return nil, err
	}
	if err := os.MkdirAll(dir.Container, 0o700); err != nil {
		return nil, fmt.Errorf("host unit directory: %w", err)
	}
	f, err := os.OpenFile(dir.Container, os.O_RDONLY|syscall.O_DIRECTORY|syscall.O_NOFOLLOW|syscall.O_CLOEXEC, 0)
	if err != nil {
		return nil, fmt.Errorf("host unit directory %s: not a directory (a link is refused): %w", dir.Container, err)
	}
	defer func() { _ = f.Close() }()
	info, err := f.Stat()
	if err != nil || !info.IsDir() {
		return nil, fmt.Errorf("host unit directory %s: not a directory", dir.Container)
	}
	if uid, ok := fileOwner(info); ok && uid != os.Geteuid() {
		return nil, fmt.Errorf("host unit directory %s: owned by uid %d, not by the agent (uid %d); it must be the agent's own directory, mode 0700", dir.Container, uid, os.Geteuid())
	}
	if hostDirChecked != nil {
		hostDirChecked()
	}
	if mode := info.Mode(); mode.Perm() != 0o700 || mode&(os.ModeSticky|os.ModeSetuid|os.ModeSetgid) != 0 {
		entries, err := f.ReadDir(-1)
		if err != nil {
			return nil, fmt.Errorf("host unit directory: %w", err)
		}
		if len(entries) != 0 || mode&(os.ModeSticky|os.ModeSetuid|os.ModeSetgid) != 0 {
			return nil, fmt.Errorf("host unit directory %s: mode %s and not empty; it must be the agent's own directory, mode 0700 (the agent does not change a shared directory)", dir.Container, mode)
		}
		if err := f.Chmod(0o700); err != nil {
			return nil, fmt.Errorf("host unit directory: %w", err)
		}
	}
	if now, err := os.Lstat(dir.Container); err != nil || !os.SameFile(info, now) {
		return nil, fmt.Errorf("host unit directory %s: replaced while the agent checked it; it must be the agent's own directory, mode 0700", dir.Container)
	}
	return &HostUnits{dir: dir}, nil
}

// hostDirChecked, when set (by tests), runs after NewHostUnits checked the
// directory and before it reads or changes it.
var hostDirChecked func()

// Dir is the runner's directory.
func (h *HostUnits) Dir() HostDir { return h.dir }

// Allowed reports whether Run accepts args.
func (h *HostUnits) Allowed(args []string) bool {
	_, err := h.dir.command(args)
	return err == nil
}

// InputFile writes data to a new file in the runner's directory, for an
// argv that names a file (a template). It returns the file's path as the
// agent sees it, which the allowlist maps to the host, and a function that
// removes it.
func (h *HostUnits) InputFile(data []byte) (string, func(), error) {
	f, err := os.CreateTemp(h.dir.Container, inputPrefix)
	if err != nil {
		return "", nil, err
	}
	remove := func() { _ = os.Remove(f.Name()) }
	if _, err = f.Write(data); err == nil {
		err = f.Close()
	} else {
		_ = f.Close()
	}
	if err != nil {
		remove()
		return "", nil, err
	}
	return f.Name(), remove, nil
}

// Run runs args, an allowlisted host program, as a transient unit with
// stdin and writes what it printed to stdout. A program that does not exit
// with status 0 is a *HostUnitError.
//
// Durability: a unit keeps running when the agent stops. Every unit is
// bounded by its timeout, and a unit that writes starts only after every
// write unit of this or an earlier agent process has ended, so a restarted
// agent that runs its step again never runs it alongside the one it
// replaced. The units that only read do not hold a write up: a write never
// waits, between two steps of a change, for a slow read of another request.
// The writes the allowlist has are idempotent (set a link state, replace an
// address or route, set the MAC address), so running a step again is safe.
func (h *HostUnits) Run(ctx context.Context, args []string, stdin []byte, stdout io.Writer) error {
	c, err := h.dir.command(args)
	if err != nil {
		if len(args) > 0 {
			log.Printf("host units: %s refused: %v", args[0], err)
		}
		return err
	}
	env := envOf(ctx)
	h.cleanup.Do(func() { h.removeEnded(ctx, env) })
	if c.writes {
		h.writes.Lock()
		defer h.writes.Unlock()
		if err := h.drain(ctx, env); err != nil {
			log.Printf("host units: %s not started: %v", c.program.path, err)
			return err
		}
	}
	err = h.run(ctx, env, c, stdin, stdout)
	// The failure names the unit, the program and its result, never the
	// arguments or the output, which can hold configuration. A missing
	// program (test -x exits 1) is an answer, not a failure.
	var unit *HostUnitError
	if err != nil && (c.name != "test" || !errors.As(err, &unit) || unit.ExitCode() != 1) {
		log.Printf("host units: %v", err)
	}
	return err
}

// Missing returns the names of the allowlisted programs that are not
// executable on the host, checked by `test -x PATH` in a unit.
func (h *HostUnits) Missing(ctx context.Context, names []string) ([]string, error) {
	var missing []string
	for _, name := range names {
		p, ok := hostPrograms[name]
		if !ok {
			return nil, fmt.Errorf("%s: %w", name, ErrNotAllowed)
		}
		err := h.Run(ctx, []string{"test", "-x", p.path}, nil, io.Discard)
		var unit *HostUnitError
		switch {
		case err == nil:
		case errors.As(err, &unit) && unit.Result == resultExitCode && unit.Status == 1:
			missing = append(missing, name)
		default:
			return nil, err
		}
	}
	return missing, nil
}

type unitProperty struct {
	Name  string
	Value dbus.Variant
}

type execCommand struct {
	Path          string
	Argv          []string
	IgnoreFailure bool
}

type auxUnit struct {
	Name       string
	Properties []unitProperty
}

// UnitProperties are the properties of a transient unit, by name, as
// StartTransientUnit receives them. Tests use it.
func UnitProperties(arg any) (map[string]dbus.Variant, bool) {
	props, ok := arg.([]unitProperty)
	if !ok {
		return nil, false
	}
	out := map[string]dbus.Variant{}
	for _, p := range props {
		out[p.Name] = p.Value
	}
	return out, true
}

// ExecStartArgv returns the argv of an ExecStart property. Tests use it.
func ExecStartArgv(v dbus.Variant) (string, []string, bool) {
	cmds, ok := v.Value().([]execCommand)
	if !ok || len(cmds) != 1 {
		return "", nil, false
	}
	return cmds[0].Path, cmds[0].Argv, true
}

func (h *HostUnits) properties(c hostCommand, hostDir string, timeout time.Duration) []unitProperty {
	v := dbus.MakeVariant
	usec := uint64(timeout / time.Microsecond)
	props := []unitProperty{
		{"Description", v(c.unitDescription())},
		{"Type", v("oneshot")},
		{"ExecStart", v([]execCommand{{Path: c.program.path, Argv: append([]string{c.program.path}, c.args...)}})},
		{"StandardInputFile", v(filepath.Join(hostDir, "stdin"))},
		{"StandardOutputFile", v(filepath.Join(hostDir, "stdout"))},
		{"StandardErrorFile", v(filepath.Join(hostDir, "stderr"))},
		{"Environment", v([]string{"PATH=/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin", "LANG=C", "LC_ALL=C"})},
		// The unit is gone once it ended, failed or not; its result
		// arrives with the PropertiesChanged signals before JobRemoved.
		{"CollectMode", v("inactive-or-failed")},
		// A oneshot service's start is bounded by TimeoutStartSec;
		// RuntimeMaxSec bounds it as well should systemd count it as
		// running.
		{"TimeoutStartUSec", v(usec)},
		{"RuntimeMaxUSec", v(usec)},
		{"ProtectSystem", v("strict")},
		{"ReadWritePaths", v([]string{hostDir})},
		{"ProtectHome", v("read-only")},
		{"PrivateTmp", v(true)},
		{"NoNewPrivileges", v(true)},
		{"ProtectKernelModules", v(true)},
		{"ProtectControlGroups", v(true)},
		{"PrivateNetwork", v(!c.network)},
	}
	if c.stopTimeout > 0 {
		props = append(props, unitProperty{"TimeoutStopUSec", v(uint64(c.stopTimeout / time.Microsecond))})
	}
	return props
}

func newUnitName(c hostCommand) (string, error) {
	b := make([]byte, 8)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	prefix := hostUnitPrefix
	if c.writes {
		prefix = writeUnitPrefix
	}
	return prefix + strings.ReplaceAll(c.name, "-", "") + "-" + hex.EncodeToString(b) + ".service", nil
}

func (h *HostUnits) run(ctx context.Context, env Env, c hostCommand, stdin []byte, stdout io.Writer) error {
	name, err := newUnitName(c)
	if err != nil {
		return err
	}
	dir := filepath.Join(h.dir.Container, name)
	if err := os.Mkdir(dir, 0o700); err != nil {
		return fmt.Errorf("host unit %s: %w", name, err)
	}
	defer func() { _ = os.RemoveAll(dir) }()
	for file, data := range map[string][]byte{"stdin": stdin, "stdout": nil, "stderr": nil} {
		if err := os.WriteFile(filepath.Join(dir, file), data, 0o600); err != nil {
			return fmt.Errorf("host unit %s: %w", name, err)
		}
	}
	timeout := c.program.timeout
	if deadline, ok := ctx.Deadline(); ok {
		timeout = min(timeout, max(time.Until(deadline), time.Second))
	}
	// systemd ends the unit at its timeout; the agent waits a little longer
	// for that result.
	wait, cancel := context.WithTimeout(ctx, timeout+5*time.Second)
	defer cancel()
	hostDir := filepath.Join(h.dir.Host, name)
	err = withBus(wait, env, func(conn Bus) error {
		return startAndWait(wait, conn, name, c, h.properties(c, hostDir, timeout))
	})
	if err != nil {
		return err
	}
	return copyOutput(filepath.Join(dir, "stdout"), stdout)
}

func copyOutput(file string, stdout io.Writer) error {
	f, err := os.Open(file)
	if err != nil {
		return err
	}
	defer func() { _ = f.Close() }()
	n, err := io.Copy(stdout, io.LimitReader(f, hostOutputLimit+1))
	if err != nil {
		return err
	}
	if n > hostOutputLimit {
		return fmt.Errorf("host unit output too large")
	}
	return nil
}

// unitResult is what systemd reported of a unit's main process.
type unitResult struct {
	seen   bool
	result string
	status int
}

func (r *unitResult) update(changed map[string]dbus.Variant) {
	if v, ok := changed["Result"]; ok {
		if s, ok := v.Value().(string); ok {
			r.result, r.seen = s, true
		}
	}
	if v, ok := changed["ExecMainStatus"]; ok {
		if s, ok := v.Value().(int32); ok {
			r.status, r.seen = int(s), true
		}
	}
}

func startAndWait(ctx context.Context, conn Bus, name string, c hostCommand, props []unitProperty) error {
	signals := make(chan *dbus.Signal, 64)
	conn.Signal(signals)
	unitPath := UnitPath(name)
	if err := conn.AddMatchSignalContext(ctx, dbus.WithMatchInterface(managerIface), dbus.WithMatchMember("JobRemoved"), dbus.WithMatchArg(2, name)); err != nil {
		return fmt.Errorf("systemd job signal: %w", err)
	}
	if err := conn.AddMatchSignalContext(ctx, dbus.WithMatchInterface("org.freedesktop.DBus.Properties"), dbus.WithMatchMember("PropertiesChanged"), dbus.WithMatchObjectPath(unitPath)); err != nil {
		return fmt.Errorf("systemd unit signal: %w", err)
	}
	manager := conn.Object(systemdDest, systemdPath)
	if err := manager.CallWithContext(ctx, managerIface+".Subscribe", 0).Err; err != nil {
		return fmt.Errorf("systemd subscribe: %w", err)
	}
	var job dbus.ObjectPath
	if err := manager.CallWithContext(ctx, managerIface+".StartTransientUnit", 0, name, "fail", props, []auxUnit{}).Store(&job); err != nil {
		return fmt.Errorf("host unit %s (%s): %w", name, c.program.path, err)
	}
	var result unitResult
	for {
		select {
		case <-ctx.Done():
			stopUnit(conn, name)
			return fmt.Errorf("host unit %s (%s): %w", name, c.program.path, ctx.Err())
		case s, ok := <-signals:
			if !ok {
				return fmt.Errorf("host unit %s (%s): system bus closed", name, c.program.path)
			}
			if s == nil {
				continue
			}
			switch {
			case s.Name == "org.freedesktop.DBus.Properties.PropertiesChanged" && s.Path == unitPath && len(s.Body) >= 2:
				if iface, _ := s.Body[0].(string); iface == serviceIface {
					changed, _ := s.Body[1].(map[string]dbus.Variant)
					result.update(changed)
				}
			case s.Name == jobRemovedName && len(s.Body) == 4:
				if removed, _ := s.Body[1].(dbus.ObjectPath); removed != job {
					continue
				}
				jobResult, _ := s.Body[3].(string)
				return unitOutcome(ctx, conn, name, c, jobResult, result)
			}
		}
	}
}

// unitOutcome decides from the start job's result and the service's
// result. A oneshot service's start job is done only when its process
// exited with status 0.
func unitOutcome(ctx context.Context, conn Bus, name string, c hostCommand, jobResult string, r unitResult) error {
	if !r.seen {
		// The unit may still be there; it is gone once collected.
		props := map[string]dbus.Variant{}
		call := conn.Object(systemdDest, UnitPath(name)).CallWithContext(ctx, propertiesAll, 0, serviceIface)
		if call.Err == nil && len(call.Body) == 1 {
			props, _ = call.Body[0].(map[string]dbus.Variant)
		}
		r.update(props)
	}
	if jobResult == "done" && (!r.seen || r.result == "success" && r.status == 0) {
		return nil
	}
	return &HostUnitError{Unit: name, Program: c.program.path, JobResult: jobResult, Result: r.result, Status: r.status}
}

// stopUnit stops a unit whose caller gave up, so that it does not run on.
func stopUnit(conn Bus, name string) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	_ = conn.Object(systemdDest, systemdPath).CallWithContext(ctx, managerIface+".StopUnit", 0, name, "replace").Err
}

// runningUnits returns the host units systemd still runs whose names match
// one of patterns.
func runningUnits(ctx context.Context, conn Bus, patterns ...string) ([]string, error) {
	var units []struct {
		Name, Description, LoadState, ActiveState, SubState, Following string
		Path                                                           dbus.ObjectPath
		JobID                                                          uint32
		JobType                                                        string
		JobPath                                                        dbus.ObjectPath
	}
	states := []string{"active", "activating", "deactivating", "reloading", "refreshing"}
	if err := conn.Object(systemdDest, systemdPath).CallWithContext(ctx, managerIface+".ListUnitsByPatterns", 0, states, patterns).Store(&units); err != nil {
		return nil, fmt.Errorf("systemd host units: %w", err)
	}
	names := make([]string, 0, len(units))
	for _, u := range units {
		if !slices.Contains(names, u.Name) {
			names = append(names, u.Name)
		}
	}
	return names, nil
}

// drain waits until no host unit that writes runs, of this or of an earlier
// agent process. Each is bounded by its timeout. The units that only read
// are not waited for: a write between two steps of a change does not wait
// for the slow read of another request.
func (h *HostUnits) drain(ctx context.Context, env Env) error {
	return withBus(ctx, env, func(conn Bus) error {
		for {
			running, err := runningUnits(ctx, conn, writeUnitPrefix+"*", hostUnitPrefix+"ip-*")
			if err != nil {
				return err
			}
			if len(running) == 0 {
				return nil
			}
			select {
			case <-ctx.Done():
				return fmt.Errorf("host units %s still run: %w", strings.Join(running, ", "), ctx.Err())
			case <-time.After(100 * time.Millisecond):
			}
		}
	})
}

// removeEnded removes the directories of host units that no longer run:
// those of an earlier agent process. It runs before this process starts a
// unit. A failure leaves them; they hold the output of ended units only.
func (h *HostUnits) removeEnded(ctx context.Context, env Env) {
	_ = withBus(ctx, env, func(conn Bus) error {
		running, err := runningUnits(ctx, conn, hostUnitPrefix+"*")
		if err != nil {
			return err
		}
		entries, err := os.ReadDir(h.dir.Container)
		if err != nil {
			return err
		}
		for _, e := range entries {
			name := e.Name()
			old := strings.HasPrefix(name, inputPrefix)
			if old {
				info, err := e.Info()
				old = err == nil && time.Since(info.ModTime()) > time.Hour
			}
			if (strings.HasPrefix(name, hostUnitPrefix) && !slices.Contains(running, name)) || old {
				_ = os.RemoveAll(path.Join(h.dir.Container, name))
			}
		}
		return nil
	})
}

// ipWrites are the management interface writes: eth0's link state and MAC
// address, its addresses, its routes in table default and the source rules
// of priority 32765. A field in angle brackets is a value (see ipValue);
// FAMILY is -4 or -6 and the values must be of that family.
var ipWrites = [][]string{
	strings.Fields("link set dev eth0 up"),
	strings.Fields("link set dev eth0 down"),
	strings.Fields("link set dev eth0 address <mac>"),
	strings.Fields("FAMILY address replace <cidr> dev eth0"),
	strings.Fields("FAMILY address del <cidr> dev eth0"),
	strings.Fields("FAMILY route replace <prefix> dev eth0 table default"),
	strings.Fields("FAMILY route del <dst> dev eth0 table default"),
	strings.Fields("FAMILY route replace default via <addr> dev eth0 table default metric 201"),
	strings.Fields("FAMILY route del <dst> dev eth0 table default via <addr> metric 201"),
	strings.Fields("FAMILY rule add priority 32765 from <addr> table default"),
	strings.Fields("FAMILY rule del priority 32765 from <addr> table default"),
}

// ipWrite reports whether a is one of ipWrites.
func ipWrite(a []string) bool {
	for _, w := range ipWrites {
		if len(w) == len(a) && ipMatches(w, a) {
			return true
		}
	}
	return false
}

func ipMatches(w, a []string) bool {
	v6 := false
	for i, f := range w {
		switch {
		case f == "FAMILY":
			if a[i] != "-4" && a[i] != "-6" {
				return false
			}
			v6 = a[i] == "-6"
		case strings.HasPrefix(f, "<"):
			if !ipValue(f, a[i], v6) {
				return false
			}
		case f != a[i]:
			return false
		}
	}
	return true
}

// ipValue reports whether s is a value of kind: a MAC address, an address
// with its prefix length, a network prefix (<dst>: or default), or a plain
// address.
func ipValue(kind, s string, v6 bool) bool {
	family := func() bool {
		p, err := parseAddrOrPrefix(s)
		return err == nil && p.Addr().Is6() == v6 && !p.Addr().Is4In6()
	}
	switch kind {
	case "<mac>":
		return macAddress(s)
	case "<cidr>":
		return family() && strings.Contains(s, "/")
	case "<prefix>":
		return prefix(s, v6)
	case "<dst>":
		return s == "default" || prefix(s, v6)
	case "<addr>":
		return family() && !strings.Contains(s, "/")
	}
	return false
}

func parseAddrOrPrefix(s string) (netip.Prefix, error) {
	if strings.Contains(s, "/") {
		return netip.ParsePrefix(s)
	}
	a, err := netip.ParseAddr(s)
	if err != nil {
		return netip.Prefix{}, err
	}
	return netip.PrefixFrom(a, a.BitLen()), nil
}

// prefix reports whether s is a masked prefix of the family.
func prefix(s string, v6 bool) bool {
	p, err := netip.ParsePrefix(s)
	return err == nil && p == p.Masked() && p.Addr().Is6() == v6 && !p.Addr().Is4In6()
}

// macAddress reports whether s is a MAC address as aa:bb:cc:dd:ee:ff.
func macAddress(s string) bool {
	hw, err := net.ParseMAC(s)
	return err == nil && len(hw) == 6 && len(s) == 17
}

// resultExitCode is the Result of a service whose main process exited with
// a status other than 0.
const resultExitCode = "exit-code"
