// SPDX-License-Identifier: Apache-2.0

package sonic

import (
	"fmt"
	"os"
	"regexp"
	"strings"
	"time"
)

const breakoutConvergenceTimeout = 30 * time.Second

// breakoutHostPrograms checks, before anything is read, recorded or changed,
// that what breakout needs from the switch is available to the agent: only
// the platform files under /usr/share/sonic/device (platform.json,
// hwsku.json), mounted read-only into the agent container. Breakout runs no
// program on the switch: the agent computes the ports itself
// (breakout_platform.go) and writes CONFIG_DB directly (breakout_apply.go).
func (m *SonicAgent) breakoutHostPrograms() error {
	if m.resolveBreakout != nil {
		return nil
	}
	info, err := os.Stat(m.breakoutDeviceDir())
	if err == nil && info.IsDir() {
		return nil
	}
	return fmt.Errorf("port breakout reads the platform files in %[1]s (platform.json, hwsku.json), which are not available to the agent: mount them read-only into the agent container (-v %[1]s:%[1]s:ro); nothing was changed", m.breakoutDeviceDir())
}

type breakoutPlatform struct {
	Port        string                  `json:"port"`
	Lanes       string                  `json:"lanes"`
	DefaultMode string                  `json:"default_mode"`
	Modes       map[string]vlanChangeDB `json:"modes"`
	NativeModes map[string]vlanChangeDB `json:"native_modes"`
}

var breakoutMetadataName = regexp.MustCompile(`^[a-zA-Z0-9_][a-zA-Z0-9_.-]*$`)

func breakoutLanes(value string) (map[string]bool, error) {
	lanes := map[string]bool{}
	for _, lane := range strings.Split(value, ",") {
		if !breakoutDecimal.MatchString(lane) || lanes[lane] {
			return nil, fmt.Errorf("invalid or duplicate lane")
		}
		lanes[lane] = true
	}
	return lanes, nil
}

var breakoutDecimal = regexp.MustCompile(`^(0|[1-9][0-9]*)$`)

func validateBreakoutPlatform(p *breakoutPlatform) error {
	if p == nil {
		return fmt.Errorf("missing platform capability")
	}
	if _, valid := ethernetNumber(p.Port); !valid {
		return fmt.Errorf("invalid platform parent")
	}
	lanes, err := breakoutLanes(p.Lanes)
	if err != nil {
		return err
	}
	if len(p.Modes) == 0 || p.Modes[p.DefaultMode] == nil {
		return fmt.Errorf("missing HwSKU default mode")
	}
	for mode, children := range p.Modes {
		if len(mode) > 64 || !vlanAuthorityBreakoutMode.MatchString(mode) || len(children) == 0 {
			return fmt.Errorf("invalid platform mode")
		}
		seen := map[string]bool{}
		for name, fields := range children {
			if _, valid := ethernetNumber(name); !valid {
				return fmt.Errorf("invalid generated child name")
			}
			if !breakoutDecimal.MatchString(fields["speed"]) || fields["speed"] == "0" {
				return fmt.Errorf("invalid generated speed")
			}
			childLanes, err := breakoutLanes(fields["lanes"])
			if err != nil {
				return err
			}
			for lane := range childLanes {
				if !lanes[lane] || seen[lane] {
					return fmt.Errorf("overlapping or foreign generated lanes")
				}
				seen[lane] = true
			}
		}
		if len(seen) != len(lanes) {
			return fmt.Errorf("mode does not cover exact parent lanes")
		}
		if p.NativeModes != nil {
			native := p.NativeModes[mode]
			if len(native) != len(children) {
				return fmt.Errorf("native addition child set differs from platform")
			}
			for name, fields := range children {
				for key, value := range fields {
					if native[name][key] != value {
						return fmt.Errorf("native addition changes generated %s %s", name, key)
					}
				}
			}
		}
	}
	if p.NativeModes != nil && len(p.NativeModes) != len(p.Modes) {
		return fmt.Errorf("native addition mode set differs from platform")
	}
	return nil
}
