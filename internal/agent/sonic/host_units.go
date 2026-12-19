// SPDX-License-Identifier: Apache-2.0

package sonic

import (
	"context"
	"log"

	"github.com/kubermatic-labs/sonic-operator/internal/agent/nativeprog"
)

func init() {
	// The traditional BGP host check reads CONFIG_DB (Redis may be reached
	// over TCP), the bgp container's inspect and the bgp unit.
	nativeprog.AllowHostScript(traditionalHostScript, func(a []string) bool { return len(a) == 0 }, true)
}

// SetHostUnits makes the agent run the switch's own programs that its image
// does not have (sonic-cfggen, python3, chronyd, chronyc, ntpq, the
// management ip writes) on the host as systemd transient units, with their
// files in dir. A zero dir leaves it off: the programs are then started in
// the agent's own file system, where the image has none.
func (m *SonicAgent) SetHostUnits(dir nativeprog.HostDir) error {
	if dir == (nativeprog.HostDir{}) {
		m.hostUnits = nil
		return nil
	}
	h, err := nativeprog.NewHostUnits(dir)
	if err != nil {
		return err
	}
	m.hostUnits = h
	return nil
}

// HostUnits reports whether the agent runs host programs as host units.
func (m *SonicAgent) HostUnits() bool { return m.hostUnits != nil }

// LogHostUnits reports at start how the switch's programs run.
func LogHostUnits(dir *nativeprog.HostDir) {
	if dir == nil {
		log.Printf("host units off: the switch's programs (sonic-cfggen, python3, chronyd, chronyc, ntpq, ip writes) are started in the agent's file system; in the agent image management and system settings are refused (see -host-unit-dir)")
		return
	}
	log.Printf("host units on: the switch's programs run on the host as systemd transient units, with their files in %s (%s on the host)", dir.Container, dir.Host)
}

type hostUnitsKey struct{}

func withHostUnits(ctx context.Context, h *nativeprog.HostUnits) context.Context {
	if h == nil {
		return ctx
	}
	return context.WithValue(ctx, hostUnitsKey{}, h)
}

func hostUnitsOf(ctx context.Context) *nativeprog.HostUnits {
	h, _ := ctx.Value(hostUnitsKey{}).(*nativeprog.HostUnits)
	return h
}
