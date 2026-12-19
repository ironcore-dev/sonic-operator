// SPDX-License-Identifier: Apache-2.0
package host

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os/exec"
	"slices"
	"strings"

	"github.com/kubermatic-labs/sonic-operator/internal/agent/nativeprog"
)

// ErrProgramsMissing refuses a management or system change, or its restore,
// whose writes or checks need a program that the switch does not have (or,
// without Host, that the agent's own file system does not have).
var ErrProgramsMissing = errors.New("management and system settings need programs that are not available")

// containerAccessProgram names the missing access to the SNMP container in
// ErrProgramsMissing: with Host, its docker commands go only through the
// Docker Engine API.
const containerAccessProgram = "SONiC container access for the snmp container (-sonic-container-socket)"

func init() {
	// The daemon probe runs on the host: host root reads the daemons'
	// /proc entries, which container root cannot.
	nativeprog.AllowHostScript(nativeDaemonProbe, func(a []string) bool {
		return len(a) == 1 && slices.Contains([]string{"snmp", "chrony", "ntpsec"}, a[0])
	}, false)
}

// neededPrograms returns the programs that a change of kind starts, in its
// writes, checks and rollback: rendering the templates (sonic-cfggen), the
// kernel writes of the management interface (ip), the daemon probe
// (python3), the NTP checks (chronyd and chronyc, or ntpq) and, for SNMP,
// the SNMP container's commands. The reads and the systemd calls need no
// program.
func (n *Native) neededPrograms(kind string, s *System) ([]string, bool) {
	need := []string{"sonic-cfggen"}
	snmp := false
	switch kind {
	case "Management":
		need = append(need, "ip")
	case "System":
		need = append(need, "python3")
		if s != nil && s.NTP != nil {
			switch n.ntpBackend() {
			case "chrony":
				need = append(need, "chronyd", "chronyc")
			case "ntpsec":
				need = append(need, "ntpq")
			}
		}
		snmp = s != nil && s.SNMP != nil
	}
	return need, snmp
}

// ntpBackend is the NTP backend of the installed host profile; empty when
// it cannot be read, which the profile check then refuses.
func (n *Native) ntpBackend() string {
	b, err := n.read(profileFile)
	if err != nil {
		return ""
	}
	var p struct {
		NTPBackend string `json:"ntpBackend"`
	}
	if json.Unmarshal(b, &p) != nil {
		return ""
	}
	return p.NTPBackend
}

// missingPrograms refuses a host change of kind before anything is written
// when a program its writes, checks or rollback start is missing. The reads
// and the systemd calls no longer need a program, so without this a change
// would get past the checks that failed before and stop only at its first
// write. A Native with Run and without Host (tests) starts no program and
// is not refused.
func (n *Native) missingPrograms(ctx context.Context, kind string, s *System) error {
	need, snmp := n.neededPrograms(kind, s)
	return n.requirePrograms(ctx, need, snmp)
}

// snmpRestartPrograms refuses an SNMP daemon restart (prepareSNMPActivation)
// before it stops snmpd when a step it needs is missing: the SNMP
// container's commands and the daemon probe.
func (n *Native) snmpRestartPrograms(ctx context.Context) error {
	return n.requirePrograms(ctx, []string{"python3"}, true)
}

// requirePrograms checks that need, and with snmp the SNMP container's
// commands, are available: on the host through Host, or in this process's
// file system without Host.
func (n *Native) requirePrograms(ctx context.Context, need []string, snmp bool) error {
	if n.Run != nil && n.Host == nil {
		return nil
	}
	var missing []string
	if n.Host != nil {
		m, err := n.Host.Missing(ctx, need)
		if err != nil {
			return fmt.Errorf("%w: the switch's programs could not be checked: %w", ErrNative, err)
		}
		missing = m
		if snmp && (n.ContainerAccess == nil || !n.ContainerAccess()) {
			missing = append(missing, containerAccessProgram)
		}
	} else {
		look := n.LookPath
		if look == nil {
			look = exec.LookPath
		}
		if snmp {
			need = append(slices.Clone(need), "docker")
		}
		for _, p := range need {
			if _, err := look(p); err != nil {
				missing = append(missing, p)
			}
		}
	}
	if len(missing) == 0 {
		return nil
	}
	return fmt.Errorf("%w: %w (%s)", ErrNative, ErrProgramsMissing, strings.Join(missing, ", "))
}
