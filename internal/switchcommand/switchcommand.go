// SPDX-License-Identifier: Apache-2.0

// Package switchcommand is the allowlist of SwitchCommand requests. It is a
// security boundary: every command maps to a fixed operation on the switch,
// commands that run a program use a fixed argv without a shell, and the only
// user-supplied values (an interface name and a VRF name) are checked
// against strict patterns before they are used, also when kube-apiserver's
// CRD validation already checked them.
package switchcommand

import (
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strings"
	"time"

	api "github.com/kubermatic-labs/sonic-operator/api/v1alpha1"
	"github.com/kubermatic-labs/sonic-operator/internal/agent/ceiling"
)

// Kind is how the switch runs a command.
type Kind int

const (
	// Builtin commands are answered by the agent itself, without running a
	// program.
	Builtin Kind = iota
	// Exec commands run one fixed program with a fixed argv; never a shell.
	Exec
)

// Definition describes one command of the allowlist.
type Definition struct {
	Name api.SwitchCommandName
	Kind Kind
	// Interface and VRF report which arguments the command takes.
	Interface, VRF bool
	// InterfaceRequired is set when the command needs Interface.
	InterfaceRequired bool
	// Writes is the write ceiling group the command needs; empty for reads.
	Writes ceiling.Group
	// Help is a one-line description.
	Help string
}

// Docker is the program the exec commands run, by absolute path.
const Docker = "/usr/bin/docker"

var definitions = []Definition{
	{Name: api.SwitchCommandShowVersion, Kind: Builtin, Help: "device, platform and SONiC version"},
	{Name: api.SwitchCommandShowInterfaces, Kind: Builtin, Help: "interfaces and their state"},
	{Name: api.SwitchCommandShowInterface, Kind: Builtin, Interface: true, InterfaceRequired: true, Help: "one interface and its LLDP neighbor"},
	{Name: api.SwitchCommandShowPorts, Kind: Builtin, Help: "front panel ports"},
	{Name: api.SwitchCommandShowBGPSummary, Kind: Exec, Help: "BGP summary of every VRF"},
	{Name: api.SwitchCommandShowIPRoute, Kind: Exec, VRF: true, Help: "IPv4 routes of the default VRF or of --vrf"},
	{Name: api.SwitchCommandDiff, Kind: Builtin, Help: "desired SwitchConfig against the running configuration"},
	{Name: api.SwitchCommandReboot, Kind: Builtin, Writes: ceiling.Reboot, Help: "cold reboot; needs the write ceiling group reboot on the switch"},
}

// Definitions returns the allowlist.
func Definitions() []Definition { return slices.Clone(definitions) }

// Lookup returns the definition of a command.
func Lookup(name api.SwitchCommandName) (Definition, bool) {
	for _, d := range definitions {
		if d.Name == name {
			return d, true
		}
	}
	return Definition{}, false
}

// The same patterns as the CRD's.
var (
	idPattern        = regexp.MustCompile(`^[a-z0-9]([-a-z0-9]*[a-z0-9])?$`)
	interfacePattern = regexp.MustCompile(`^(Ethernet|PortChannel|Vlan|Loopback|Eth|Po)[0-9]{1,5}(\.[0-9]{1,4})?$`)
	vrfPattern       = regexp.MustCompile(`^(default|mgmt|Vrf[A-Za-z0-9_-]{1,12})$`)
)

// Limits on a request.
const (
	DefaultTimeout = 30 * time.Second
	MaxTimeout     = 300 * time.Second
)

// ErrInvalid marks a request that is not on the allowlist or has arguments
// the allowlist does not accept.
var ErrInvalid = errors.New("invalid SwitchCommand request")

// ErrOutsideWriteCeiling marks a command that needs a write ceiling group
// the switch does not permit.
var ErrOutsideWriteCeiling = errors.New("outside the local write ceiling")

// ErrNotSupported marks a command the switch cannot run.
var ErrNotSupported = errors.New("command not supported by this switch")

func invalid(format string, args ...any) error {
	return fmt.Errorf("%w: %s", ErrInvalid, fmt.Sprintf(format, args...))
}

// Validate checks a request against the allowlist.
func Validate(r *api.SwitchCommandRequest) (Definition, error) {
	if r == nil {
		return Definition{}, invalid("no request")
	}
	if len(r.ID) > 63 || !idPattern.MatchString(r.ID) {
		return Definition{}, invalid("id %q must be a DNS label", r.ID)
	}
	d, ok := Lookup(r.Command)
	if !ok {
		return Definition{}, invalid("command %q is not on the allowlist", r.Command)
	}
	switch {
	case r.Interface != "" && !d.Interface:
		return Definition{}, invalid("%s takes no interface", d.Name)
	case r.Interface == "" && d.InterfaceRequired:
		return Definition{}, invalid("%s needs an interface", d.Name)
	case r.Interface != "" && (len(r.Interface) > 24 || !interfacePattern.MatchString(r.Interface)):
		return Definition{}, invalid("interface %q is not an interface name", r.Interface)
	case r.VRF != "" && !d.VRF:
		return Definition{}, invalid("%s takes no vrf", d.Name)
	case r.VRF != "" && (len(r.VRF) > 15 || !vrfPattern.MatchString(r.VRF)):
		return Definition{}, invalid("vrf %q is not a VRF name", r.VRF)
	case r.TimeoutSeconds < 0 || time.Duration(r.TimeoutSeconds)*time.Second > MaxTimeout:
		return Definition{}, invalid("timeoutSeconds %d is outside 1 to %d", r.TimeoutSeconds, int(MaxTimeout/time.Second))
	case (r.IssuedAt == nil) != (r.NotAfter == nil):
		return Definition{}, invalid("issuedAt and notAfter are set together")
	case r.NotAfter != nil && !r.NotAfter.After(r.IssuedAt.Time):
		return Definition{}, invalid("notAfter %s does not lie after issuedAt %s", stamp(r.NotAfter.Time), stamp(r.IssuedAt.Time))
	case r.NotAfter != nil && r.NotAfter.Sub(r.IssuedAt.Time) > api.SwitchCommandMaxValidity:
		return Definition{}, invalid("notAfter lies more than %s after issuedAt", api.SwitchCommandMaxValidity)
	}
	return d, nil
}

// Validity limits of a request (see CheckValidity).
const (
	// DefaultValidity is how long after it was issued kubectl sonic lets the
	// switch start a request.
	DefaultValidity = 5 * time.Minute
	// ClockSkew is how far in the future the switch accepts a request's
	// issuedAt: the issuer's and the switch's clocks may differ by that much.
	ClockSkew = 2 * time.Minute
)

// ErrExpired marks a request the switch may no longer start.
var ErrExpired = errors.New("the request expired")

// ErrNotYetValid marks a request issued in the future on the switch's clock.
var ErrNotYetValid = errors.New("the request was issued in the future")

// CheckValidity reports whether the switch may start r at now, on its own
// clock: not after notAfter, and not when issuedAt lies more than ClockSkew
// in the future. A Reboot without a validity is taken as expired; another
// command without one is valid. Together with the CRD's bound of notAfter
// to at most api.SwitchCommandMaxValidity after issuedAt, a request starts
// no later than SwitchCommandMaxValidity plus ClockSkew after the time the
// switch's clock read when the request was issued.
func CheckValidity(r *api.SwitchCommandRequest, now time.Time) error {
	if r.NotAfter == nil || r.IssuedAt == nil {
		if r.Command == api.SwitchCommandReboot {
			return fmt.Errorf("%w: the Reboot carries no issuedAt and notAfter, so the switch cannot tell whether it is still wanted; it did not run. Issue it again with kubectl sonic reboot", ErrExpired)
		}
		return nil
	}
	if r.IssuedAt.Sub(now) > ClockSkew {
		return fmt.Errorf("%w: issuedAt %s lies more than %s after the switch's clock (%s); the request did not run. Fix the clock of the switch or of the issuer (NTP) and issue it again with a new id",
			ErrNotYetValid, stamp(r.IssuedAt.Time), ClockSkew, stamp(now))
	}
	if now.After(r.NotAfter.Time) {
		return fmt.Errorf("%w: the switch's clock read %s when it came to the request, after its notAfter %s; it did not run. Issue it again if it is still wanted",
			ErrExpired, stamp(now), stamp(r.NotAfter.Time))
	}
	return nil
}

// ErrClockMismatch marks a destructive request refused because the switch's
// clock and kube-apiserver's disagree by more than ClockSkew.
var ErrClockMismatch = errors.New("the switch's clock disagrees with kube-apiserver's")

// CheckServerClock checks a destructive request against kube-apiserver's
// clock, serverNow, read at switchNow on the switch's clock within
// uncertainty (half the round trip and the one-second resolution of the
// HTTP Date header). CheckValidity trusts the switch's clock alone, and a switch
// whose clock is behind would start a request that really expired; issuedAt
// is set by the issuer and bounds nothing on its own. The clocks must agree
// within ClockSkew, and the request must be valid on kube-apiserver's clock
// too.
func CheckServerClock(r *api.SwitchCommandRequest, switchNow, serverNow time.Time, uncertainty time.Duration) error {
	if d := switchNow.Sub(serverNow).Abs(); d > ClockSkew+uncertainty {
		return fmt.Errorf("%w: the switch's clock read %s and kube-apiserver's %s, %s apart, more than the %s the switch tolerates; the request did not run. Fix the switch's time (NTP) and issue it again",
			ErrClockMismatch, stamp(switchNow), stamp(serverNow), d.Round(time.Second), ClockSkew)
	}
	if r.NotAfter == nil || r.IssuedAt == nil {
		return nil
	}
	if serverNow.After(r.NotAfter.Add(uncertainty)) {
		return fmt.Errorf("%w: kube-apiserver's clock read %s, after the request's notAfter %s; it did not run. Issue it again if it is still wanted",
			ErrExpired, stamp(serverNow), stamp(r.NotAfter.Time))
	}
	if r.IssuedAt.Sub(serverNow) > ClockSkew+uncertainty {
		return fmt.Errorf("%w: issuedAt %s lies more than %s after kube-apiserver's clock (%s); the request did not run. Fix the issuer's clock (NTP) and issue it again with a new id",
			ErrNotYetValid, stamp(r.IssuedAt.Time), ClockSkew, stamp(serverNow))
	}
	return nil
}

func stamp(t time.Time) string { return t.UTC().Format(time.RFC3339) }

// RunningGrace is how long after a request's run time limit its switch is
// expected to have reported it (see ReportDue): enough for a Reboot to take
// the switch down and for the switch to boot and report it.
const RunningGrace = 15 * time.Minute

// ReportDue is when a request that its switch started at start should have
// been reported: start plus its timeout plus RunningGrace. A request still
// Running after that is stuck: its switchlet finishes it as interrupted if
// it is alive and gave up its result, and kubectl sonic cancel --abandon
// removes it from the SwitchCommand.
func ReportDue(r *api.SwitchCommandRequest, start time.Time) time.Time {
	return start.Add(Timeout(r) + RunningGrace)
}

// Timeout returns the request's timeout.
func Timeout(r *api.SwitchCommandRequest) time.Duration {
	if r == nil || r.TimeoutSeconds <= 0 {
		return DefaultTimeout
	}
	return min(time.Duration(r.TimeoutSeconds)*time.Second, MaxTimeout)
}

// Argv returns the fixed argv of an exec command. The program is run
// directly, never through a shell. The VRF is the only value from the
// request that reaches the argv; Validate checked it, and Argv checks it
// again so that no caller can skip that.
func Argv(r *api.SwitchCommandRequest) ([]string, error) {
	d, err := Validate(r)
	if err != nil {
		return nil, err
	}
	if d.Kind != Exec {
		return nil, invalid("%s does not run a program", d.Name)
	}
	vtysh := func(command string) []string {
		return []string{Docker, "exec", "bgp", "vtysh", "-c", command}
	}
	switch d.Name {
	case api.SwitchCommandShowBGPSummary:
		return vtysh("show bgp vrf all summary json"), nil
	case api.SwitchCommandShowIPRoute:
		if r.VRF == "" || r.VRF == "default" {
			return vtysh("show ip route json"), nil
		}
		if !vrfPattern.MatchString(r.VRF) || strings.ContainsAny(r.VRF, " \t\r\n;|&$`'\"\\") {
			return nil, invalid("vrf %q is not a VRF name", r.VRF)
		}
		return vtysh("show ip route vrf " + r.VRF + " json"), nil
	}
	return nil, invalid("%s has no argv", d.Name)
}

// LimitedBuffer keeps the first Limit bytes written to it and counts the rest.
type LimitedBuffer struct {
	Limit int
	buf   []byte
	total int64
}

// Write never fails, so that a command whose output is cut keeps running to
// its end instead of failing on a broken pipe.
func (b *LimitedBuffer) Write(p []byte) (int, error) {
	b.total += int64(len(p))
	if room := b.Limit - len(b.buf); room > 0 {
		b.buf = append(b.buf, p[:min(room, len(p))]...)
	}
	return len(p), nil
}

// Bytes returns the kept output.
func (b *LimitedBuffer) Bytes() []byte { return b.buf }

// Total returns the size of the whole output.
func (b *LimitedBuffer) Total() int64 { return b.total }

// Truncated reports whether output was cut.
func (b *LimitedBuffer) Truncated() bool { return b.total > int64(len(b.buf)) }

// String returns the kept output as valid UTF-8.
func (b *LimitedBuffer) String() string { return strings.ToValidUTF8(string(b.buf), "�") }
