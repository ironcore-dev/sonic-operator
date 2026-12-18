// SPDX-License-Identifier: Apache-2.0
package host

import (
	"errors"
	"fmt"
	"os/exec"
	"strings"
)

// ErrProgramsMissing refuses a management or system change whose writes
// still start programs the agent image does not have.
var ErrProgramsMissing = errors.New("management and system settings still start programs on the switch that the agent image does not have")

// missingPrograms refuses a host change of kind before anything is written
// when a program its writes or its rollback start is missing: rendering the
// templates (sonic-cfggen), the kernel writes of the management interface
// (ip), the daemon probe (python3) and, for SNMP, the container commands
// with stdin (docker). The reads and the systemd calls no longer need a
// program, so without this a change would get past the checks that failed
// before and stop only at its first write. A Native with Run (tests) starts
// no program and is not refused.
func (n *Native) missingPrograms(kind string, s *System) error {
	if n.Run != nil {
		return nil
	}
	need := []string{"sonic-cfggen"}
	switch kind {
	case "Management":
		need = append(need, "ip")
	case "System":
		need = append(need, "python3")
		if s != nil && s.SNMP != nil {
			need = append(need, "docker")
		}
	}
	look := n.LookPath
	if look == nil {
		look = exec.LookPath
	}
	var missing []string
	for _, p := range need {
		if _, err := look(p); err != nil {
			missing = append(missing, p)
		}
	}
	if len(missing) == 0 {
		return nil
	}
	return fmt.Errorf("%w: %w (%s)", ErrNative, ErrProgramsMissing, strings.Join(missing, ", "))
}
