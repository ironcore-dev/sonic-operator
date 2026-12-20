// SPDX-License-Identifier: Apache-2.0

package sonic

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"regexp"
	"strconv"
	"strings"
)

// This file is a Go port of the child-port calculation of SONiC's dynamic
// port breakout, so that the agent needs neither python3 nor the SONiC Python
// packages. It follows, line by line:
//
//   - sonic-buildimage 202511 (28351e4bccbdf63d51058455be45676d4a436620),
//     src/sonic-config-engine/portconfig.py: BRKOUT_PATTERN, class
//     BreakoutCfg (BreakoutModeEntry, _str_to_entries, get_config) and
//     get_child_ports;
//   - sonic-utilities 202511 (61e324d0fd6f8dfdfbe4729e51a5e4f5a4bf8eaa),
//     config/main.py "config interface breakout": the PORT entries it writes
//     are exactly get_child_ports(interface, target_mode, platform.json),
//     passed through ConfigMgmtDPB._addPorts (config/config_mgmt.py), which
//     adds no fields: sonic_yang prints the data tree without implicit YANG
//     defaults (LYP_WITHSIBLINGS | LYP_FORMAT).
//
// Where Python would raise, the port returns an error. Deliberate
// differences are marked "Differs:".

// breakoutDeviceRoot is where SONiC installs the platform and HwSKU files
// (platform.json, hwsku.json); the agent container mounts it read-only.
const breakoutDeviceRoot = "/usr/share/sonic/device"

// breakoutFileLimit bounds platform.json and hwsku.json; the largest
// platform.json files in sonic-buildimage are well below 1 MiB.
const breakoutFileLimit = 8 << 20

// portconfig.py: BRKOUT_PATTERN = r'(\d{1,6})x(\d{1,6}G?)(\[(\d{1,6}G?,?)*\])?(\((\d{1,6})\))?'
//
// Differs: Python uses re.match, which accepts trailing text after a mode
// segment ("4x25G[10G]junk"); the port requires the whole segment to match.
var breakoutSegment = regexp.MustCompile(`^(\d{1,6})x(\d{1,6}G?)(\[(?:\d{1,6}G?,?)*\])?(?:\((\d{1,6})\))?$`)

// breakoutModeEntry is BreakoutCfg.BreakoutModeEntry.
type breakoutModeEntry struct {
	numPorts      int
	defaultSpeed  int
	supported     map[int]bool
	assignedLanes int
}

// breakoutSpeed is BreakoutModeEntry._speed_to_int: "25G" is 25000, "25000"
// is 25000.
func breakoutSpeed(speed string) (int, error) {
	value := strings.TrimSuffix(speed, "G")
	n, err := strconv.Atoi(value)
	if err != nil || value == "" {
		return 0, fmt.Errorf("unsupported speed format %q", speed)
	}
	if strings.HasSuffix(speed, "G") {
		return n * 1000, nil
	}
	return n, nil
}

// parseBreakoutMode is BreakoutCfg._str_to_entries: segments separated by
// "+", each "<ports>x<speed>[<supported speeds>](<assigned lanes>)". Without
// "(n)" a segment is assigned all of the parent's lanes.
func parseBreakoutMode(mode string, parentLanes int) ([]breakoutModeEntry, error) {
	var out []breakoutModeEntry
	for _, segment := range strings.Split(mode, "+") {
		groups := breakoutSegment.FindStringSubmatch(segment)
		if groups == nil {
			return nil, fmt.Errorf("breakout mode %q validation failed", mode)
		}
		e := breakoutModeEntry{supported: map[int]bool{}}
		var err error
		if e.numPorts, err = strconv.Atoi(groups[1]); err != nil {
			return nil, err
		}
		if e.defaultSpeed, err = breakoutSpeed(groups[2]); err != nil {
			return nil, err
		}
		e.supported[e.defaultSpeed] = true
		if groups[3] != "" {
			for _, s := range strings.Split(groups[3][1:len(groups[3])-1], ",") {
				// Python: self._speed_to_int(s.strip()); "[25G,]" has an
				// empty element, which int('') rejects.
				speed, err := breakoutSpeed(strings.TrimSpace(s))
				if err != nil {
					return nil, err
				}
				e.supported[speed] = true
			}
		}
		e.assignedLanes = parentLanes
		if groups[4] != "" {
			if e.assignedLanes, err = strconv.Atoi(groups[4]); err != nil {
				return nil, err
			}
		}
		out = append(out, e)
	}
	return out, nil
}

// breakoutEntriesEqual is BreakoutModeEntry.__eq__ over the entry lists:
// the number of ports, the set of supported speeds (which includes the
// default speed) and the assigned lanes must match; the default speed itself
// is not compared.
func breakoutEntriesEqual(a, b []breakoutModeEntry) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i].numPorts != b[i].numPorts || a[i].assignedLanes != b[i].assignedLanes || len(a[i].supported) != len(b[i].supported) {
			return false
		}
		for speed := range a[i].supported {
			if !b[i].supported[speed] {
				return false
			}
		}
	}
	return true
}

// breakoutPlatformMode is one key of a port's breakout_modes in platform.json,
// in file order, with its alias list.
type breakoutPlatformMode struct {
	Name    string
	Aliases []string
}

// breakoutPlatformPort is one entry of platform.json "interfaces".
type breakoutPlatformPort struct {
	Index string
	Lanes string
	Modes []breakoutPlatformMode
}

// breakoutChildPorts is get_child_ports(interface, mode, platform.json), that
// is BreakoutCfg(name, bmode, properties).get_config(). The capability (alias
// list) is the first breakout_modes key, in file order, whose entries equal
// those of mode.
func breakoutChildPorts(parent, mode string, port breakoutPlatformPort) (vlanChangeDB, error) {
	base, ok := ethernetNumber(parent)
	if !ok {
		return nil, fmt.Errorf("invalid parent %q", parent)
	}
	lanes := strings.Split(port.Lanes, ",")
	indexes := strings.Split(port.Index, ",")
	entries, err := parseBreakoutMode(mode, len(lanes))
	if err != nil {
		return nil, err
	}
	var aliases []string
	found := false
	for _, supported := range port.Modes {
		candidate, err := parseBreakoutMode(supported.Name, len(lanes))
		if err != nil {
			return nil, err
		}
		if breakoutEntriesEqual(entries, candidate) {
			aliases, found = supported.Aliases, true
			break
		}
	}
	if !found || len(aliases) == 0 {
		// Python: "if not self._breakout_capabilities" also rejects an empty
		// alias list.
		return nil, fmt.Errorf("unsupported breakout mode %s", mode)
	}
	used, total := 0, 0
	for _, e := range entries {
		used += e.assignedLanes
		total += e.numPorts
	}
	if used > len(lanes) {
		return nil, fmt.Errorf("assigned lanes count is more than available")
	}
	ports := vlanChangeDB{}
	laneID, aliasID := 0, 0
	for _, e := range entries {
		if e.numPorts == 0 {
			// Python: integer division by zero.
			return nil, fmt.Errorf("breakout mode %s has a segment without ports", mode)
		}
		perPort := e.assignedLanes / e.numPorts
		if perPort == 0 {
			// Python would emit ports without lanes, which YANG rejects.
			return nil, fmt.Errorf("breakout mode %s assigns no lane to a port", mode)
		}
		for range e.numPorts {
			if aliasID >= len(aliases) || laneID >= len(indexes) || laneID+perPort > len(lanes) {
				// Python: IndexError.
				return nil, fmt.Errorf("platform.json entry of %s is too short for mode %s", parent, mode)
			}
			subport := "0"
			if total != 1 {
				subport = strconv.Itoa(aliasID + 1)
			}
			fields := map[string]string{
				"alias":   aliases[aliasID],
				"lanes":   strings.Join(lanes[laneID:laneID+perPort], ","),
				"speed":   strconv.Itoa(e.defaultSpeed),
				"index":   indexes[laneID],
				"subport": subport,
			}
			// "If the lane speed is greater than 50G, enable FEC".
			if e.defaultSpeed/perPort >= 50000 {
				fields["fec"] = "rs"
			}
			// Python overwrites a duplicate name; the lane walk never repeats one.
			ports["Ethernet"+strconv.Itoa(base+laneID)] = fields
			laneID += perPort
			aliasID++
		}
	}
	return ports, nil
}

// decodeBreakoutModes reads a breakout_modes object keeping the file order of
// its keys, which decides the alias list when two modes compare equal.
func decodeBreakoutModes(raw json.RawMessage) ([]breakoutPlatformMode, error) {
	d := json.NewDecoder(bytes.NewReader(raw))
	if t, err := d.Token(); err != nil || t != json.Delim('{') {
		return nil, fmt.Errorf("breakout_modes is not an object")
	}
	var out []breakoutPlatformMode
	seen := map[string]bool{}
	for d.More() {
		t, err := d.Token()
		if err != nil {
			return nil, err
		}
		name, _ := t.(string)
		var aliases []string
		if err := d.Decode(&aliases); err != nil {
			return nil, fmt.Errorf("breakout mode %q: alias list: %w", name, err)
		}
		if seen[name] {
			return nil, fmt.Errorf("duplicate breakout mode %q", name)
		}
		seen[name] = true
		out = append(out, breakoutPlatformMode{Name: name, Aliases: aliases})
	}
	if _, err := d.Token(); err != nil {
		return nil, err
	}
	return out, nil
}

// parseBreakoutPlatformJSON returns the platform.json entry of port.
func parseBreakoutPlatformJSON(data []byte, port string) (breakoutPlatformPort, error) {
	var file struct {
		Interfaces map[string]json.RawMessage `json:"interfaces"`
	}
	if err := json.Unmarshal(data, &file); err != nil {
		return breakoutPlatformPort{}, fmt.Errorf("invalid platform.json: %w", err)
	}
	raw, ok := file.Interfaces[port]
	if !ok {
		return breakoutPlatformPort{}, fmt.Errorf("%s is not a breakout parent in platform.json", port)
	}
	var entry struct {
		Index         string          `json:"index"`
		Lanes         string          `json:"lanes"`
		BreakoutModes json.RawMessage `json:"breakout_modes"`
	}
	if err := json.Unmarshal(raw, &entry); err != nil {
		return breakoutPlatformPort{}, fmt.Errorf("invalid platform.json entry of %s: %w", port, err)
	}
	if len(entry.BreakoutModes) == 0 {
		return breakoutPlatformPort{}, fmt.Errorf("platform.json entry of %s has no breakout_modes", port)
	}
	modes, err := decodeBreakoutModes(entry.BreakoutModes)
	if err != nil {
		return breakoutPlatformPort{}, fmt.Errorf("platform.json entry of %s: %w", port, err)
	}
	return breakoutPlatformPort{Index: entry.Index, Lanes: entry.Lanes, Modes: modes}, nil
}

// parseBreakoutHwSKUJSON returns default_brkout_mode of port in hwsku.json.
func parseBreakoutHwSKUJSON(data []byte, port string) (string, error) {
	var file struct {
		Interfaces map[string]struct {
			DefaultMode string `json:"default_brkout_mode"`
		} `json:"interfaces"`
	}
	if err := json.Unmarshal(data, &file); err != nil {
		return "", fmt.Errorf("invalid hwsku.json: %w", err)
	}
	entry, ok := file.Interfaces[port]
	if !ok || entry.DefaultMode == "" {
		return "", fmt.Errorf("%s has no default_brkout_mode in hwsku.json", port)
	}
	return entry.DefaultMode, nil
}

// breakoutPlatformFromFiles computes the platform capability of port: every
// breakout mode of platform.json whose children cover exactly the parent's
// lanes, with the PORT entries get_child_ports produces for it.
//
// Differs: a mode that assigns only some of the parent's lanes ("1x100G(4)"
// on an 8-lane port), or that the CLI would fail on, is not offered. The CLI accepts it; the agent's layout
// and lane-overlap checks assume that the children of every mode own all of
// the parent's lanes.
func breakoutPlatformFromFiles(port string, platformJSON, hwskuJSON []byte) (*breakoutPlatform, error) {
	entry, err := parseBreakoutPlatformJSON(platformJSON, port)
	if err != nil {
		return nil, err
	}
	defaultMode, err := parseBreakoutHwSKUJSON(hwskuJSON, port)
	if err != nil {
		return nil, err
	}
	parentLanes, err := breakoutLanes(entry.Lanes)
	if err != nil {
		return nil, fmt.Errorf("platform.json lanes of %s: %w", port, err)
	}
	p := &breakoutPlatform{Port: port, Lanes: entry.Lanes, DefaultMode: defaultMode, Modes: map[string]vlanChangeDB{}}
	for _, mode := range entry.Modes {
		if len(mode.Name) > 64 || !vlanAuthorityBreakoutMode.MatchString(mode.Name) {
			continue // Not a mode string the request validation would accept.
		}
		children, err := breakoutChildPorts(port, mode.Name, entry)
		if err != nil {
			// The CLI fails on this mode only when it is requested; it is
			// not offered.
			continue
		}
		covered := 0
		for _, fields := range children {
			covered += len(strings.Split(fields["lanes"], ","))
		}
		if covered != len(parentLanes) {
			continue
		}
		p.Modes[mode.Name] = children
	}
	// The CLI writes exactly the computed entries (see the file comment), so
	// the native addition model is the platform model.
	p.NativeModes = map[string]vlanChangeDB{}
	for mode, children := range p.Modes {
		p.NativeModes[mode] = cloneVLANChangeDB(children)
	}
	if err := validateBreakoutPlatform(p); err != nil {
		return nil, err
	}
	return p, nil
}

func cloneVLANChangeDB(db vlanChangeDB) vlanChangeDB {
	out := make(vlanChangeDB, len(db))
	for k, v := range db {
		fields := make(map[string]string, len(v))
		for f, value := range v {
			fields[f] = value
		}
		out[k] = fields
	}
	return out
}

// readBreakoutFile reads name below root without following symbolic links
// out of the device tree (os.Root) and with a size limit.
func readBreakoutFile(root *os.Root, name string) ([]byte, error) {
	f, err := root.Open(name)
	if err != nil {
		return nil, err
	}
	defer func() { _ = f.Close() }()
	info, err := f.Stat()
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() {
		return nil, fmt.Errorf("%s is not a regular file", name)
	}
	data, err := io.ReadAll(io.LimitReader(f, breakoutFileLimit+1))
	if err != nil {
		return nil, err
	}
	if len(data) > breakoutFileLimit {
		return nil, fmt.Errorf("%s exceeds the size limit", name)
	}
	return data, nil
}

func (m *SonicAgent) breakoutDeviceDir() string {
	if m.breakoutDeviceRoot != "" {
		return m.breakoutDeviceRoot
	}
	return breakoutDeviceRoot
}

// nativeBreakoutPlatform resolves the platform capability of port from the
// platform files of the platform and HwSKU named in DEVICE_METADATA, as
// sonic_py_common.device_info does for the CLI:
// <root>/<platform>/platform.json and <root>/<platform>/<hwsku>/hwsku.json.
// The CLI uses platform.json only when hwsku.json exists; so does the agent.
func (m *SonicAgent) nativeBreakoutPlatform(ctx context.Context, port string, metadata map[string]string) (*breakoutPlatform, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if metadata["asic_name"] != "" || (metadata["switch_type"] != "" && metadata["switch_type"] != "switch") {
		return nil, fmt.Errorf("native breakout supports single-ASIC switches only")
	}
	for _, name := range []string{metadata["platform"], metadata["hwsku"]} {
		if len(name) > 128 || !breakoutMetadataName.MatchString(name) {
			return nil, fmt.Errorf("invalid platform/HwSKU metadata")
		}
	}
	if _, valid := ethernetNumber(port); !valid {
		return nil, fmt.Errorf("canonical Ethernet parent required")
	}
	root, err := os.OpenRoot(m.breakoutDeviceDir())
	if err != nil {
		return nil, fmt.Errorf("the platform files in %s are not available to the agent: %w", m.breakoutDeviceDir(), err)
	}
	defer func() { _ = root.Close() }()
	platformFile := metadata["platform"] + "/platform.json"
	hwskuFile := metadata["platform"] + "/" + metadata["hwsku"] + "/hwsku.json"
	hwsku, err := readBreakoutFile(root, hwskuFile)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, fmt.Errorf("platform %s, HwSKU %s has no hwsku.json: SONiC offers no breakout on it", metadata["platform"], metadata["hwsku"])
	}
	if err != nil {
		return nil, fmt.Errorf("read %s: %w", hwskuFile, err)
	}
	platform, err := readBreakoutFile(root, platformFile)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, fmt.Errorf("platform %s has no platform.json: SONiC offers no breakout on it", metadata["platform"])
	}
	if err != nil {
		return nil, fmt.Errorf("read %s: %w", platformFile, err)
	}
	return breakoutPlatformFromFiles(port, platform, hwsku)
}
