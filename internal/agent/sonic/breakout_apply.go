// SPDX-License-Identifier: Apache-2.0

package sonic

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"reflect"
	"slices"
	"strings"
	"time"

	"github.com/redis/go-redis/v9"
	"github.com/vishvananda/netlink"
)

// The native apply follows ConfigMgmtDPB.breakOutPort of sonic-utilities
// 202511 (config/config_mgmt.py) and the breakout command around it
// (config/main.py):
//
//  1. read the port OIDs (port_util.get_interface_oid_map, COUNTERS_DB
//     COUNTERS_PORT_NAME_MAP) of the ports to delete;
//  2. _shutdownIntf: admin_status down on every port to delete;
//  3. writeConfigDB(delConfigToLoad): delete the PORT entries (with -f, also
//     their dependencies; the agent deletes only per-port defaults, see
//     breakout_deps.go);
//  4. _verifyAsicDB: wait, up to MAX_WAIT = 60 s, until orchagent has removed
//     every deleted port from ASIC_DB (ASIC_STATE:SAI_OBJECT_TYPE_PORT:oid:0x<oid>);
//  5. writeConfigDB(addConfigtoLoad): add the new PORT entries; then the CLI
//     sets BREAKOUT_CFG|<parent> brkout_mode.
//
// Differs: the agent writes the new PORT entries together with the
// attributes it carries over (admin state, MTU, description; see
// breakoutTargets) and BREAKOUT_CFG in one atomic CONFIG_DB write, PORT rows
// first. The CLI leaves the new ports at the SONiC defaults and the agent's
// former CLI path restored the attributes in a second write. Where the OID of
// a deleted port is unknown, the agent waits for APPL_DB PORT_TABLE instead.
// The agent also waits for APPL_DB, STATE_DB and the kernel netdevs of the new
// ports (verify) before it confirms.
//
// Rollback restores the previous layout in the same order: shut down and
// delete the ports that are not in the previous layout, wait for their
// removal, then add the previous PORT entries, defaults and BREAKOUT_CFG,
// and verify. It runs when the apply or the verification fails, and, after
// an agent restart, on the next breakout request while a record is pending
// and not confirmed. Nothing is saved before confirmation.

// breakoutRemovalTimeout is ConfigMgmtDPB.breakOutPort MAX_WAIT.
const breakoutRemovalTimeout = 60 * time.Second

// breakoutRollbackTimeout bounds a rollback, which also runs after the
// request was cancelled.
const breakoutRollbackTimeout = 2 * time.Minute

const (
	breakoutPhaseApplying    = "applying"
	breakoutPhaseConfirmed   = "confirmed"
	breakoutPhaseRollingBack = "rolling-back"
	breakoutPhaseRolledBack  = "rolled-back"
)

// breakoutFailure latches a request whose transition was rolled back: the
// same request is not attempted again until it changes.
type breakoutFailure struct {
	Request breakoutFailedRequest `json:"request"`
	Reason  string                `json:"reason"`
}

type breakoutFailedRequest struct {
	Port            string `json:"port"`
	Mode            string `json:"mode"`
	ChildAdminState string `json:"child_admin_state"`
}

func breakoutPortKeys(children vlanChangeDB) []string {
	keys := make([]string, 0, len(children))
	for name := range children {
		keys = append(keys, "PORT|"+name)
	}
	slices.SortFunc(keys, breakoutKeyOrder)
	return keys
}

func breakoutKeyOrder(a, b string) int {
	x, _ := ethernetNumber(strings.TrimPrefix(a, "PORT|"))
	y, _ := ethernetNumber(strings.TrimPrefix(b, "PORT|"))
	if x != y {
		return x - y
	}
	return strings.Compare(a, b)
}

// breakoutRows returns the rows of keys in db.
func breakoutRows(db vlanChangeDB, keys []string) vlanChangeDB {
	out := vlanChangeDB{}
	for _, k := range keys {
		if f, ok := db[k]; ok {
			out[k] = maps.Clone(f)
		}
	}
	return out
}

// breakoutReplace replaces the rows of the keys of before and after in one
// atomic CONFIG_DB write, if CONFIG_DB is still the snapshot raw: a key
// missing from after is deleted. order lists the keys in write order.
func (m *SonicAgent) breakoutReplace(ctx context.Context, raw string, before, after vlanChangeDB, order []string) (bool, error) {
	if err := m.artifactAdmission(ctx); err != nil {
		return false, err
	}
	if m.breakoutCAS != nil {
		return m.breakoutCAS(ctx, raw, before, after)
	}
	type delta struct {
		Key    string            `json:"key"`
		Remove []string          `json:"remove"`
		Set    map[string]string `json:"set"`
	}
	changes := []delta{}
	for _, key := range order {
		d := delta{Key: key, Remove: []string{}, Set: map[string]string{}}
		for field := range before[key] {
			if _, ok := after[key][field]; !ok {
				d.Remove = append(d.Remove, field)
			}
		}
		for field, value := range after[key] {
			if old, ok := before[key][field]; !ok || old != value {
				d.Set[field] = value
			}
		}
		slices.Sort(d.Remove)
		if len(d.Remove) > 0 || len(d.Set) > 0 {
			changes = append(changes, d)
		}
	}
	data, err := json.Marshal(changes)
	if err != nil {
		return false, err
	}
	cmd := &vlanCommand{redis.NewCmd(ctx, "eval", vlanChangeCASScript, 0, raw, string(data))}
	if err := m.breakoutDB("CONFIG_DB").Process(ctx, cmd); err != nil {
		return false, err
	}
	n, err := cmd.Int64()
	return n == 1, err
}

// breakoutStep writes, in order, the rows plan returns for the current rows
// of order (a key missing from the result is deleted). plan may refuse. It
// retries when another writer changed CONFIG_DB between read and write.
func (m *SonicAgent) breakoutStep(ctx context.Context, order []string, plan func(current vlanChangeDB) (vlanChangeDB, error)) error {
	return m.breakoutStepFull(ctx, order, func(current, _ vlanChangeDB) (vlanChangeDB, error) { return plan(current) })
}

// breakoutStepFull is breakoutStep with a plan that also sees the full
// CONFIG_DB snapshot it read. The write applies only if CONFIG_DB is still
// that snapshot (the CAS compares all of it), so a check plan makes on full
// holds at the moment of the write.
func (m *SonicAgent) breakoutStepFull(ctx context.Context, order []string, plan func(current, full vlanChangeDB) (vlanChangeDB, error)) error {
	var last vlanChangeDB
	for range 5 {
		db, raw, err := m.readBreakoutDB(ctx)
		if err != nil {
			return err
		}
		last = db
		current := breakoutRows(db, order)
		want, err := plan(current, db)
		if err != nil {
			return err
		}
		want = breakoutRows(want, order)
		if reflect.DeepEqual(current, want) {
			return nil
		}
		applied, err := m.breakoutReplace(ctx, raw, current, want, order)
		if err != nil {
			return fmt.Errorf("CONFIG_DB write outcome unknown: %w", err)
		}
		if applied {
			return nil
		}
	}
	// Name what changed between the last read and now.
	if latest, _, err := m.readBreakoutDB(ctx); err == nil && last != nil {
		var changed []string
		for key := range maps.Keys(latest) {
			if !reflect.DeepEqual(latest[key], last[key]) {
				changed = append(changed, key)
			}
		}
		for key := range maps.Keys(last) {
			if _, ok := latest[key]; !ok {
				changed = append(changed, key)
			}
		}
		if len(changed) > 0 {
			slices.Sort(changed)
			if len(changed) > 10 {
				changed = append(changed[:10], fmt.Sprintf("and %d more", len(changed)-10))
			}
			return fmt.Errorf("CONFIG_DB kept changing during the breakout write (last: %s)", strings.Join(changed, ", "))
		}
	}
	return fmt.Errorf("CONFIG_DB kept changing during the breakout write")
}

// breakoutPortOIDs reads the SAI OIDs of ports from COUNTERS_DB
// COUNTERS_PORT_NAME_MAP, as port_util.get_interface_oid_map does. A port
// without an entry is left out; a failed read returns the error.
func (m *SonicAgent) breakoutPortOIDs(ctx context.Context, names []string) (map[string]string, error) {
	if m.breakoutOIDs != nil {
		return m.breakoutOIDs(ctx, names), nil
	}
	out := map[string]string{}
	if len(names) == 0 {
		return out, nil
	}
	values, err := m.breakoutDB("COUNTERS_DB").HMGet(ctx, "COUNTERS_PORT_NAME_MAP", names...).Result()
	if err != nil {
		return out, err
	}
	for i, v := range values {
		if s, ok := v.(string); ok && strings.HasPrefix(s, "oid:0x") {
			out[names[i]] = s
		}
	}
	return out, nil
}

// breakoutRequireOIDs returns the OIDs of every port in names, or an error
// naming the ports without one. Without the OID the removal wait cannot
// check ASIC_DB, and the runtime precheck cannot see what orchagent holds
// on the port, so a transition does not start.
func (m *SonicAgent) breakoutRequireOIDs(ctx context.Context, names []string) (map[string]string, error) {
	oids, err := m.breakoutPortOIDs(ctx, names)
	if err != nil {
		return nil, fmt.Errorf("cannot read the port OIDs from COUNTERS_DB COUNTERS_PORT_NAME_MAP: %w", err)
	}
	var missing []string
	for _, name := range names {
		if oids[name] == "" {
			missing = append(missing, name)
		}
	}
	if len(missing) > 0 {
		return nil, fmt.Errorf("COUNTERS_DB COUNTERS_PORT_NAME_MAP has no OID for %s, so the agent cannot check that orchagent removed the port from ASIC_DB", strings.Join(missing, ","))
	}
	return oids, nil
}

// breakoutPortsRemoved reports whether orchagent has removed the ports:
// ASIC_DB has no port object for a known OID (ConfigMgmtDPB._checkNoPortsInAsicDb),
// APPL_DB and STATE_DB have no PORT_TABLE entry, and the kernel has no
// netdev of the name. While a port remains, the error names
// where.
func (m *SonicAgent) breakoutPortsRemoved(ctx context.Context, names []string, oids map[string]string) (bool, error) {
	if m.breakoutRemoved != nil {
		return m.breakoutRemoved(ctx, names, oids)
	}
	for _, name := range names {
		if oid := oids[name]; oid != "" {
			n, err := m.breakoutDB("ASIC_DB").Exists(ctx, "ASIC_STATE:SAI_OBJECT_TYPE_PORT:"+oid).Result()
			if err != nil {
				return false, err
			}
			if n != 0 {
				return false, fmt.Errorf("ASIC_DB still has port %s (%s)", name, oid)
			}
		}
		n, err := m.breakoutDB("APPL_DB").Exists(ctx, "PORT_TABLE:"+name).Result()
		if err != nil {
			return false, err
		}
		if n != 0 {
			return false, fmt.Errorf("APPL_DB still has PORT_TABLE:%s", name)
		}
		// The host interface goes after the port object. A port added again
		// under the same name must not meet the old netdev: orchagent cannot
		// create its host interface then, and aborts when it later removes a
		// port without one ("Remove hostif for the port failed").
		n, err = m.breakoutDB("STATE_DB").Exists(ctx, "PORT_TABLE|"+name).Result()
		if err != nil {
			return false, err
		}
		if n != 0 {
			return false, fmt.Errorf("STATE_DB still has PORT_TABLE|%s", name)
		}
		if _, err := m.getLinkByName(name); err == nil {
			return false, fmt.Errorf("the kernel still has %s", name)
		} else if notFound := (netlink.LinkNotFoundError{}); !errors.As(err, &notFound) {
			return false, fmt.Errorf("kernel link %s: %w", name, err)
		}
	}
	return true, nil
}

// breakoutRuntimeUsers lists what orchagent still holds on the ports before
// a transition starts: router interfaces and neighbours in APPL_DB, and
// router interfaces, bridge ports and LAG members on the port OIDs in
// ASIC_DB. orchagent does not remove a port that is still referenced, so a
// breakout started meanwhile would wait for the removal, time out and roll
// back. The CLI does not check this; ConfigMgmtDPB checks CONFIG_DB only.
func (m *SonicAgent) breakoutRuntimeUsers(ctx context.Context, names []string, oids map[string]string) ([]string, error) {
	if m.breakoutBusy != nil {
		return m.breakoutBusy(ctx, names, oids)
	}
	var users []string
	appl := m.breakoutDB("APPL_DB")
	for _, name := range names {
		patterns := []string{"INTF_TABLE:" + name, "INTF_TABLE:" + name + ":*", "NEIGH_TABLE:" + name + ":*"}
		// Sub-interfaces, by the long and the short parent name.
		for _, parent := range []string{name, breakoutShortName(name)} {
			if parent != "" {
				patterns = append(patterns, "INTF_TABLE:"+parent+".*", "NEIGH_TABLE:"+parent+".*")
			}
		}
		for _, pattern := range patterns {
			keys, err := appl.Keys(ctx, pattern).Result()
			if err != nil {
				return nil, err
			}
			for _, k := range keys {
				users = append(users, "APPL_DB "+k)
			}
		}
	}
	byOID := map[string]string{}
	for name, oid := range oids {
		byOID[oid] = name
	}
	if len(byOID) == 0 {
		slices.Sort(users)
		return users, nil
	}
	asic := m.breakoutDB("ASIC_DB")
	for _, ref := range []struct{ kind, attr string }{
		{"ROUTER_INTERFACE", "SAI_ROUTER_INTERFACE_ATTR_PORT_ID"},
		{"BRIDGE_PORT", "SAI_BRIDGE_PORT_ATTR_PORT_ID"},
		{"LAG_MEMBER", "SAI_LAG_MEMBER_ATTR_PORT_ID"},
	} {
		keys, err := asic.Keys(ctx, "ASIC_STATE:SAI_OBJECT_TYPE_"+ref.kind+":*").Result()
		if err != nil {
			return nil, err
		}
		for _, k := range keys {
			v, err := asic.HGet(ctx, k, ref.attr).Result()
			if err != nil && !errors.Is(err, redis.Nil) {
				return nil, err
			}
			if name := byOID[v]; name != "" {
				users = append(users, fmt.Sprintf("ASIC_DB %s on %s", strings.ToLower(strings.ReplaceAll(ref.kind, "_", " ")), name))
			}
		}
	}
	slices.Sort(users)
	return users, nil
}

func (m *SonicAgent) waitBreakoutRemoval(ctx context.Context, names []string, oids map[string]string) error {
	ctx, cancel := context.WithTimeout(ctx, breakoutRemovalTimeout)
	defer cancel()
	for {
		removed, err := m.breakoutPortsRemoved(ctx, names, oids)
		if err == nil && removed {
			return nil
		}
		select {
		case <-ctx.Done():
			// Name every port that remains, and where.
			var remain []string
			last, stop := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
			for _, name := range names {
				if ok, err := m.breakoutPortsRemoved(last, []string{name}, oids); err != nil {
					remain = append(remain, err.Error())
				} else if !ok {
					remain = append(remain, name+" still present")
				}
			}
			stop()
			if len(remain) == 0 {
				if err == nil {
					err = fmt.Errorf("still present")
				}
				remain = []string{err.Error()}
			}
			return fmt.Errorf("ports %s were not removed from ASIC_DB/APPL_DB within %s: %s", strings.Join(names, ","), breakoutRemovalTimeout, strings.Join(remain, "; "))
		case <-time.After(200 * time.Millisecond):
		}
	}
}

// breakoutCableRow returns the CABLE_LENGTH row key with fields removed and
// added.
func breakoutCableRow(current map[string]string, remove, add map[string]string) map[string]string {
	out := maps.Clone(current)
	if out == nil {
		out = map[string]string{}
	}
	for f := range remove {
		delete(out, f)
	}
	maps.Copy(out, add)
	if len(out) == 0 {
		return nil
	}
	return out
}

// breakoutDefaultKeys returns the default keys of rows, CABLE_LENGTH last.
func breakoutDefaultKeys(rows vlanChangeDB) []string {
	keys := slices.Sorted(maps.Keys(rows))
	slices.SortStableFunc(keys, func(a, b string) int {
		ca, cb := strings.HasPrefix(a, "CABLE_LENGTH|"), strings.HasPrefix(b, "CABLE_LENGTH|")
		switch {
		case ca && !cb:
			return 1
		case cb && !ca:
			return -1
		}
		return 0
	})
	return keys
}

// breakoutRemoveDefaults returns want for removing defaults from current.
func breakoutRemoveDefaults(current vlanChangeDB, defaults vlanChangeDB, want vlanChangeDB) {
	for key, fields := range defaults {
		if strings.HasPrefix(key, "CABLE_LENGTH|") {
			if row := breakoutCableRow(current[key], fields, nil); row != nil {
				want[key] = row
			}
			continue
		}
		delete(want, key)
	}
}

// breakoutAddDefaults returns want for adding defaults to current.
func breakoutAddDefaults(current vlanChangeDB, defaults vlanChangeDB, want vlanChangeDB) {
	for key, fields := range defaults {
		if strings.HasPrefix(key, "CABLE_LENGTH|") {
			want[key] = breakoutCableRow(current[key], nil, fields)
			continue
		}
		want[key] = maps.Clone(fields)
	}
}

func breakoutMode(target vlanChangeDB, p *breakoutPlatform) string {
	return target["BREAKOUT_CFG|"+p.Port]["brkout_mode"]
}

// applyBreakout runs the transition of r in the upstream order. It does not
// verify, confirm or save.
//
//nolint:gocyclo // The upstream sequence, one step after the other.
func (m *SonicAgent) applyBreakout(ctx context.Context, r *breakoutRecord) error {
	p := &r.Platform
	oldChildren := p.Modes[breakoutMode(r.Before, p)]
	oldKeys := breakoutPortKeys(oldChildren)
	oldNames := slices.Sorted(maps.Keys(oldChildren))
	defaults := r.Defaults
	if defaults == nil {
		defaults = &breakoutDefaults{}
	}
	// r.OIDs were journalled with the record, before the first write.
	// 2. shutdown.
	before := breakoutRows(r.Before, oldKeys)
	down := cloneVLANChangeDB(before)
	for _, f := range down {
		f["admin_status"] = "down"
	}
	if err := m.breakoutStep(ctx, oldKeys, func(current vlanChangeDB) (vlanChangeDB, error) {
		if !reflect.DeepEqual(current, before) && !reflect.DeepEqual(current, down) {
			return nil, fmt.Errorf("ports to delete changed before shutdown")
		}
		return down, nil
	}); err != nil {
		return fmt.Errorf("shut down %s: %w", strings.Join(oldNames, ","), err)
	}
	// 3. delete the per-port defaults, then the PORT entries.
	removeOrder := append(breakoutDefaultKeys(defaults.Remove), oldKeys...)
	if err := m.breakoutStep(ctx, removeOrder, func(current vlanChangeDB) (vlanChangeDB, error) {
		gone := true
		for _, key := range oldKeys {
			if current[key] != nil {
				gone = false
				if !reflect.DeepEqual(current[key], down[key]) {
					return nil, fmt.Errorf("%s changed after shutdown", key)
				}
			}
		}
		if !gone {
			for key, fields := range defaults.Remove {
				if strings.HasPrefix(key, "CABLE_LENGTH|") {
					for f, v := range fields {
						if current[key][f] != v {
							return nil, fmt.Errorf("%s field %s changed", key, f)
						}
					}
				} else if !reflect.DeepEqual(current[key], fields) {
					return nil, fmt.Errorf("%s changed", key)
				}
			}
		}
		want := cloneVLANChangeDB(current)
		for _, key := range oldKeys {
			delete(want, key)
		}
		breakoutRemoveDefaults(current, defaults.Remove, want)
		return want, nil
	}); err != nil {
		return fmt.Errorf("delete %s: %w", strings.Join(oldNames, ","), err)
	}
	// 4. wait for orchagent.
	if err := m.waitBreakoutRemoval(ctx, oldNames, r.OIDs); err != nil {
		return err
	}
	// 5. add the new PORT entries, defaults and BREAKOUT_CFG.
	newKeys := breakoutPortKeys(p.Modes[r.Request.Mode])
	cfg := "BREAKOUT_CFG|" + p.Port
	addOrder := append(append(slices.Clone(newKeys), breakoutDefaultKeys(defaults.Create)...), cfg)
	if err := m.breakoutStep(ctx, addOrder, func(current vlanChangeDB) (vlanChangeDB, error) {
		for _, key := range newKeys {
			if current[key] != nil && !reflect.DeepEqual(current[key], r.After[key]) {
				return nil, fmt.Errorf("%s appeared while the old ports were removed", key)
			}
		}
		if !reflect.DeepEqual(current[cfg], r.Before[cfg]) && !reflect.DeepEqual(current[cfg], r.After[cfg]) {
			return nil, fmt.Errorf("%s changed", cfg)
		}
		// A default row someone else wrote meanwhile is not overwritten.
		if conflicts := breakoutDefaultConflicts(current, defaults.Create); len(conflicts) > 0 {
			return nil, fmt.Errorf("%s appeared with other content while the old ports were removed", strings.Join(conflicts, ", "))
		}
		want := cloneVLANChangeDB(current)
		for _, key := range newKeys {
			want[key] = maps.Clone(r.After[key])
		}
		breakoutAddDefaults(current, defaults.Create, want)
		want[cfg] = maps.Clone(r.After[cfg])
		return want, nil
	}); err != nil {
		return fmt.Errorf("add the new ports: %w", err)
	}
	return nil
}

// verifyBreakoutApplied checks CONFIG_DB (layout, recorded target, defaults)
// and waits for the runtime (APPL_DB, STATE_DB, kernel) of the target.
func (m *SonicAgent) verifyBreakoutApplied(ctx context.Context, r *breakoutRecord, target vlanChangeDB, mode string, defaults vlanChangeDB) error {
	p := &r.Platform
	db, _, err := m.readBreakoutDB(ctx)
	if err != nil {
		return err
	}
	if err := breakoutConfigMatches(db, p, mode); err != nil {
		return fmt.Errorf("CONFIG_DB layout not verified: %w", err)
	}
	if !reflect.DeepEqual(breakoutTarget(db, p), target) {
		return fmt.Errorf("CONFIG_DB port entries differ from the recorded target")
	}
	if scope := breakoutDefaultScope(db, p); !breakoutDefaultsMatch(scope, defaults) {
		var differ []string
		for _, key := range slices.Sorted(maps.Keys(scope)) {
			if !reflect.DeepEqual(scope[key], defaults[key]) && !breakoutLosslessRow(key, scope[key]) {
				differ = append(differ, key)
			}
		}
		for _, key := range slices.Sorted(maps.Keys(defaults)) {
			if scope[key] == nil && !breakoutLosslessRow(key, defaults[key]) {
				differ = append(differ, key)
			}
		}
		return fmt.Errorf("CONFIG_DB per-port defaults differ from the recorded target: %s", strings.Join(differ, ", "))
	}
	ctx, cancel := context.WithTimeout(ctx, breakoutConvergenceTimeout)
	defer cancel()
	for {
		err := m.checkBreakoutRuntime(ctx, p, target)
		if err == nil {
			return nil
		}
		select {
		case <-ctx.Done():
			return fmt.Errorf("runtime not converged within %s: %v", breakoutConvergenceTimeout, err)
		case <-time.After(100 * time.Millisecond):
		}
	}
}

// breakoutDefaultScope returns the per-port default rows of every name the
// platform can produce (CABLE_LENGTH restricted to those fields).
func breakoutDefaultScope(db vlanChangeDB, p *breakoutPlatform) vlanChangeDB {
	names := breakoutNames(p)
	out := vlanChangeDB{}
	for key, fields := range db {
		table, identity, _ := strings.Cut(key, "|")
		switch {
		case breakoutDefaultTables[table]:
			port, _, _ := strings.Cut(identity, "|")
			if names[port] {
				out[key] = maps.Clone(fields)
			}
		case table == "CABLE_LENGTH":
			for f, v := range fields {
				if names[f] {
					if out[key] == nil {
						out[key] = map[string]string{}
					}
					out[key][f] = v
				}
			}
		}
	}
	return out
}

// breakoutDefaultsMatch compares default scopes, ignoring the lossless
// priority groups buffermgrd writes (breakoutLosslessRow).
func breakoutDefaultsMatch(a, b vlanChangeDB) bool {
	strip := func(db vlanChangeDB) vlanChangeDB {
		out := vlanChangeDB{}
		for key, fields := range db {
			if !breakoutLosslessRow(key, fields) {
				out[key] = fields
			}
		}
		return out
	}
	return reflect.DeepEqual(strip(a), strip(b))
}

// breakoutDefaultsAfter returns the default scope after the transition.
func breakoutDefaultsAfter(before vlanChangeDB, d *breakoutDefaults) vlanChangeDB {
	out := cloneVLANChangeDB(before)
	if d == nil {
		return out
	}
	for key, fields := range d.Remove {
		if strings.HasPrefix(key, "CABLE_LENGTH|") {
			for f := range fields {
				delete(out[key], f)
			}
			if len(out[key]) == 0 {
				delete(out, key)
			}
			continue
		}
		delete(out, key)
	}
	for key, fields := range d.Create {
		if out[key] == nil {
			out[key] = map[string]string{}
		}
		maps.Copy(out[key], fields)
	}
	return out
}

// breakoutLosslessRow reports a row buffermgrd writes itself: a BUFFER_PG
// row whose only field is profile, naming a lossless priority-group profile.
// A row with any other field, or in another table, is not buffermgrd's, even
// if one of its values looks like a lossless profile.
func breakoutLosslessRow(key string, fields map[string]string) bool {
	return strings.HasPrefix(key, "BUFFER_PG|") && len(fields) == 1 && breakoutLossless.MatchString(fields["profile"])
}

// breakoutDefaultConflicts lists the default rows of want (CABLE_LENGTH:
// the fields) that current already holds with other content. Only a current
// row that is buffermgrd's (breakoutLosslessRow) is waived: want overwrites
// it with the recorded one. A row of want being lossless waives nothing, so
// that a foreign lossy priority group is never overwritten with the recorded
// lossless one.
func breakoutDefaultConflicts(current, want vlanChangeDB) []string {
	var out []string
	for _, key := range slices.Sorted(maps.Keys(want)) {
		fields := want[key]
		if strings.HasPrefix(key, "CABLE_LENGTH|") {
			for _, f := range slices.Sorted(maps.Keys(fields)) {
				if v, ok := current[key][f]; ok && v != fields[f] {
					out = append(out, key+" field "+f)
				}
			}
			continue
		}
		if current[key] != nil && !reflect.DeepEqual(current[key], fields) && !breakoutLosslessRow(key, current[key]) {
			out = append(out, key)
		}
	}
	return out
}

// breakoutStaleDefaults splits the default rows of the ports the rollback
// deletes (scope is breakoutDefaultScope) into the rows it deletes with
// them, which are the rows the transition created (created), unchanged, and
// buffermgrd's lossless rows, and the other rows, which it never deletes.
func breakoutStaleDefaults(scope vlanChangeDB, stale []string, created vlanChangeDB) (vlanChangeDB, []string) {
	remove := vlanChangeDB{}
	var foreign []string
	for _, key := range slices.Sorted(maps.Keys(scope)) {
		fields := scope[key]
		table, identity, _ := strings.Cut(key, "|")
		if table == "CABLE_LENGTH" {
			for _, f := range slices.Sorted(maps.Keys(fields)) {
				if !slices.Contains(stale, f) {
					continue
				}
				if v, ok := created[key][f]; !ok || v != fields[f] {
					foreign = append(foreign, key+" field "+f)
					continue
				}
				if remove[key] == nil {
					remove[key] = map[string]string{}
				}
				remove[key][f] = fields[f]
			}
			continue
		}
		port, _, _ := strings.Cut(identity, "|")
		if !slices.Contains(stale, port) {
			continue
		}
		if reflect.DeepEqual(created[key], fields) || breakoutLosslessRow(key, fields) {
			remove[key] = maps.Clone(fields)
			continue
		}
		foreign = append(foreign, key)
	}
	return remove, foreign
}

// breakoutStaleReferences lists the CONFIG_DB entries outside the default
// scope that refer to the ports the rollback deletes or deleted (stale), by
// name, short sub-interface name or alias, the way breakoutDependencies
// scans before a transition: a VLAN_MEMBER, INTERFACE, VLAN_SUB_INTERFACE, ACL binding and
// so on. The transition refused to start while any existed, so each one was
// written since, by someone else. orchagent does not remove a port that is
// still referenced, and the rollback deletes none of them. The PORT entries
// of the parent, BREAKOUT_CFG and the default rows of the stale ports, which
// breakoutStaleDefaults classifies, are not listed.
func breakoutStaleReferences(db vlanChangeDB, p *breakoutPlatform, stale, aliases []string) []string {
	if len(stale) == 0 {
		return nil
	}
	ref := breakoutDependencyPattern(stale, aliases)
	names := breakoutNames(p)
	var out []string
	for _, key := range slices.Sorted(maps.Keys(db)) {
		table, identity, _ := strings.Cut(key, "|")
		switch {
		case table == "PORT" && names[identity], table == "BREAKOUT_CFG", table == "CABLE_LENGTH":
			continue
		case breakoutDefaultTables[table]:
			if port, _, _ := strings.Cut(identity, "|"); slices.Contains(stale, port) {
				continue
			}
		}
		referred := ref.MatchString(key)
		for field, value := range db[key] {
			referred = referred || ref.MatchString(field) || ref.MatchString(value)
		}
		if referred {
			out = append(out, key)
		}
	}
	return out
}

// breakoutAdminDown returns row with admin_status down, or nil for nil.
func breakoutAdminDown(row map[string]string) map[string]string {
	if row == nil {
		return nil
	}
	down := maps.Clone(row)
	down["admin_status"] = "down"
	return down
}

// breakoutRecordedPort reports whether cur is one of the forms the
// transition or its rollback writes for a PORT row: one of rows (the value
// before the transition, the value after it) or its admin-down form.
func breakoutRecordedPort(cur map[string]string, rows ...map[string]string) bool {
	for _, row := range rows {
		if row != nil && (reflect.DeepEqual(cur, row) || reflect.DeepEqual(cur, breakoutAdminDown(row))) {
			return true
		}
	}
	return false
}

// breakoutForeignPortChanges lists the PORT rows of keys that current holds
// with content other than every form the transition and the rollback write
// for them: someone else changed them after the record was written (an MTU,
// a description). The rollback would revert or delete that change.
//
// For a port the rollback deletes (stale), the accepted forms are
// r.After[key] and its admin-down form. For a port of the previous layout
// they are r.Before[key], and r.After[key] only where the transition kept
// the lanes (a same-lanes child whose subport, speed or fec it changed), with
// their admin-down forms; a row with the content of r.After[key] on other
// lanes is not overwritten in place. It returns the rows with the differing
// fields, and the manual step that restores them to the value the rollback
// expects (r.After for stale ports, r.Before otherwise).
func breakoutForeignPortChanges(current vlanChangeDB, r *breakoutRecord, keys []string, stale bool) (changed []string, restore []string) {
	for _, key := range keys {
		cur := current[key]
		before, accepted := r.Before[key], []map[string]string{r.Before[key]}
		if stale {
			before, accepted = r.After[key], []map[string]string{r.After[key]}
		} else if after := r.After[key]; after != nil && r.Before[key] != nil && after["lanes"] == r.Before[key]["lanes"] {
			accepted = append(accepted, after)
		}
		if cur == nil || breakoutRecordedPort(cur, accepted...) {
			continue
		}
		all := maps.Clone(cur)
		maps.Copy(all, before)
		var fields, values []string
		for _, f := range slices.Sorted(maps.Keys(all)) {
			c, cok := cur[f]
			b, bok := before[f]
			if cok == bok && c == b {
				continue
			}
			fields = append(fields, f)
			if bok {
				values = append(values, fmt.Sprintf("%s=%q", f, b))
			} else {
				values = append(values, "remove field "+f)
			}
		}
		changed = append(changed, fmt.Sprintf("%s changed since the breakout started (%s)", key, strings.Join(fields, ",")))
		if before == nil {
			restore = append(restore, "delete "+key)
		} else {
			restore = append(restore, fmt.Sprintf("%s %s", key, strings.Join(values, " ")))
		}
	}
	return changed, restore
}

// breakoutRollbackProgress says what earlier rollback attempts already did,
// for the report of a stop in the pre-checks of a later attempt, which
// changes nothing itself: the new ports deleted and BREAKOUT_CFG set back
// (after a stop in the restore step), the ports to delete shut down (after
// a stop in the delete step), or nothing.
func breakoutRollbackProgress(db vlanChangeDB, r *breakoutRecord, p *breakoutPlatform, stale []string) string {
	cfg := "BREAKOUT_CFG|" + p.Port
	mode := breakoutMode(r.Before, p)
	deleted := slices.Sorted(maps.Keys(r.RollbackOIDs))
	if len(deleted) > 0 && len(stale) == 0 && reflect.DeepEqual(db[cfg], r.Before[cfg]) {
		return fmt.Sprintf("an earlier attempt already deleted the new ports %s and set %s back to %s, and the previous ports %s are not added back yet; this attempt changed nothing", strings.Join(deleted, ","), cfg, mode, strings.Join(slices.Sorted(maps.Keys(p.Modes[mode])), ","))
	}
	var down []string
	for _, name := range stale {
		if db["PORT|"+name]["admin_status"] == "down" && r.After["PORT|"+name]["admin_status"] != "down" {
			down = append(down, name)
		}
	}
	if len(deleted) > 0 || len(down) > 0 {
		names := stale
		if len(names) == 0 {
			names = deleted
		}
		return fmt.Sprintf("an earlier attempt may already have shut %s down; this attempt changed nothing", strings.Join(names, ","))
	}
	return "this attempt changed nothing"
}

// breakoutRemovalHint is the manual step when orchagent does not remove
// ports during a rollback.
const breakoutRemovalHint = "orchagent has not removed these ports, so the previous ports cannot be added back yet. Check that swss and orchagent run (docker ps; orchagent in the syslog) and remove what still holds the ports; the agent retries the rollback, and other writes stay frozen until it finishes"

// rollbackBreakout restores r.Before and r.DefaultsBefore in the upstream
// order and records the outcome. It returns nil when the previous layout is
// restored and verified; then configDirty returns to its value before the
// transition, r.WasDirty (wasDirty for a record without it). When the
// rollback does not finish, the reason is journaled with the pending record,
// for GetPortBreakout.
func (m *SonicAgent) rollbackBreakout(ctx context.Context, j *vlanAuthorityJournal, r *breakoutRecord, reason string, wasDirty bool) error {
	// The flag journaled with the record is the one of before the
	// transition; the current flag may have been set by an earlier attempt.
	// wasDirty is the fallback for a record written without it.
	if r.WasDirty != nil {
		wasDirty = *r.WasDirty
	}
	err := m.rollbackBreakoutSteps(ctx, j, r, reason)
	if err != nil {
		if r.Pending && r.RollbackError != err.Error() {
			r.RollbackError = err.Error()
			// Best effort: the record stays pending either way.
			_ = storeBreakoutRecord(j, r)
		}
		return err
	}
	m.configDirty = wasDirty
	return nil
}

//nolint:gocyclo // The upstream sequence in reverse, one step after the other.
func (m *SonicAgent) rollbackBreakoutSteps(ctx context.Context, j *vlanAuthorityJournal, r *breakoutRecord, reason string) error {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), breakoutRollbackTimeout)
	defer cancel()
	p := &r.Platform
	if r.Phase != breakoutPhaseRollingBack {
		r.Phase = breakoutPhaseRollingBack
		r.Failure = &breakoutFailure{Request: breakoutFailedRequest{Port: r.Request.Port, Mode: r.Request.Mode, ChildAdminState: r.Request.ChildAdminState}, Reason: reason}
		if err := storeBreakoutRecord(j, r); err != nil {
			return fmt.Errorf("record the rollback: %w", err)
		}
	}
	m.configDirty = true
	db, _, err := m.readBreakoutDB(ctx)
	if err != nil {
		return err
	}
	names := breakoutNames(p)
	var stale []string
	for name := range names {
		key := "PORT|" + name
		current, ok := db[key]
		if !ok {
			continue
		}
		before, existed := r.Before[key]
		if existed && before["lanes"] == current["lanes"] {
			continue // Same port: only its attributes are restored below.
		}
		stale = append(stale, name)
	}
	slices.SortFunc(stale, func(a, b string) int { return breakoutKeyOrder("PORT|"+a, "PORT|"+b) })
	oldKeys := breakoutPortKeys(p.Modes[breakoutMode(r.Before, p)])
	created, restoreDefaults := vlanChangeDB{}, vlanChangeDB{}
	if r.Defaults != nil {
		created, restoreDefaults = r.Defaults.Create, r.Defaults.Remove
	}
	// Only the default rows the transition created go with the stale ports,
	// and only the rows it removed come back, where nobody wrote others
	// meanwhile. Anything else stops the rollback before its first write.
	progress := breakoutRollbackProgress(db, r, p, stale)
	staleDefaults, foreign := breakoutStaleDefaults(breakoutDefaultScope(db, p), stale, created)
	if len(foreign) > 0 {
		return fmt.Errorf("rollback incomplete: %s refer to the ports %s the rollback deletes, and the breakout did not create them; %s; remove or move them, and the rollback is retried", strings.Join(foreign, ", "), strings.Join(stale, ","), progress)
	}
	// Nor does anything outside the default tables (a VLAN member, an IP, a
	// sub-interface) that someone wrote on a stale port meanwhile: orchagent
	// would not remove the port, and the rollback deletes none of it.
	var staleAliases []string
	for _, name := range stale {
		if alias := db["PORT|"+name]["alias"]; alias != "" {
			staleAliases = append(staleAliases, alias)
		}
	}
	if refs := breakoutStaleReferences(db, p, stale, staleAliases); len(refs) > 0 {
		return fmt.Errorf("rollback incomplete: %s refer to the ports %s the rollback deletes, and the breakout did not create them; orchagent does not remove a port that is still referenced, and the rollback deletes no configuration it does not own; %s; remove them, and the rollback is retried", strings.Join(refs, ", "), strings.Join(stale, ","), progress)
	}
	afterStale := cloneVLANChangeDB(db)
	breakoutRemoveDefaults(db, staleDefaults, afterStale)
	if conflicts := breakoutDefaultConflicts(afterStale, restoreDefaults); len(conflicts) > 0 {
		return fmt.Errorf("rollback incomplete: %s hold other content than before the breakout; the rollback does not overwrite them; %s; restore or remove them, and the rollback is retried", strings.Join(conflicts, ", "), progress)
	}
	// A previous port still in place is restored only from its recorded
	// value or the shut-down form the apply wrote; a change someone else
	// made since is not reverted.
	var kept []string
	for _, key := range oldKeys {
		if _, ok := db[key]; ok && !slices.Contains(stale, strings.TrimPrefix(key, "PORT|")) {
			kept = append(kept, key)
		}
	}
	if changed, restore := breakoutForeignPortChanges(db, r, kept, false); len(changed) > 0 {
		return fmt.Errorf("rollback incomplete: %s; the rollback does not overwrite a change it did not make; %s; set the rows back to their values before the breakout (%s), and the rollback is retried", strings.Join(changed, ", "), progress, strings.Join(restore, "; "))
	}
	// The PORT rows the rollback deletes are the ones the transition wrote
	// (r.After), or their shut-down form; a change someone else made to them
	// is not deleted.
	staleKeys := make([]string, 0, len(stale))
	for _, name := range stale {
		staleKeys = append(staleKeys, "PORT|"+name)
	}
	if changed, restore := breakoutForeignPortChanges(db, r, staleKeys, true); len(changed) > 0 {
		return fmt.Errorf("rollback incomplete: %s; the rollback deletes these ports and does not delete a change it did not make; %s; set the rows back to their values after the breakout (%s), and the rollback is retried", strings.Join(changed, ", "), progress, strings.Join(restore, "; "))
	}
	// Shut down and delete the ports that are not in the previous layout,
	// with the defaults created for them.
	if len(stale) > 0 {
		// Their OIDs go into the journal before the first rollback write, so
		// that a rollback resumed after a crash waits for ASIC_DB too. A port
		// without an OID is still waited for in APPL_DB, STATE_DB and the
		// kernel.
		oids, _ := m.breakoutPortOIDs(ctx, stale)
		changed := false
		if r.RollbackOIDs == nil {
			r.RollbackOIDs = map[string]string{}
		}
		for _, name := range stale {
			if v, has := r.RollbackOIDs[name]; !has || (oids[name] != "" && v != oids[name]) {
				r.RollbackOIDs[name] = oids[name]
				changed = true
			}
		}
		if changed {
			if err := storeBreakoutRecord(j, r); err != nil {
				return fmt.Errorf("rollback: journal the OIDs of %s: %w", strings.Join(stale, ","), err)
			}
		}
		if err := m.breakoutStep(ctx, staleKeys, func(current vlanChangeDB) (vlanChangeDB, error) {
			if changed, restore := breakoutForeignPortChanges(current, r, staleKeys, true); len(changed) > 0 {
				return nil, fmt.Errorf("rollback incomplete: %s; the rollback does not delete a change it did not make; %s; set the rows back to their values after the breakout (%s), and the rollback is retried", strings.Join(changed, ", "), progress, strings.Join(restore, "; "))
			}
			down := vlanChangeDB{}
			for _, key := range staleKeys {
				if current[key] != nil {
					down[key] = breakoutAdminDown(current[key])
				}
			}
			return down, nil
		}); err != nil {
			return fmt.Errorf("rollback: shut down %s: %w", strings.Join(stale, ","), err)
		}
		// Checked again against the snapshot the delete is written on:
		// whatever was written since the checks above stops it too.
		stopped := fmt.Sprintf("the rollback shut %s down and stopped before it deleted them", strings.Join(stale, ","))
		order := append(breakoutDefaultKeys(staleDefaults), staleKeys...)
		order = append(order, "BREAKOUT_CFG|"+p.Port)
		if err := m.breakoutStepFull(ctx, order, func(current, full vlanChangeDB) (vlanChangeDB, error) {
			if _, foreign := breakoutStaleDefaults(breakoutDefaultScope(full, p), stale, created); len(foreign) > 0 {
				return nil, fmt.Errorf("rollback incomplete: %s refer to the ports %s the rollback deletes, and the breakout did not create them; %s; remove or move them, and the rollback is retried", strings.Join(foreign, ", "), strings.Join(stale, ","), stopped)
			}
			if refs := breakoutStaleReferences(full, p, stale, staleAliases); len(refs) > 0 {
				return nil, fmt.Errorf("rollback incomplete: %s refer to the ports %s the rollback deletes, and the breakout did not create them; orchagent does not remove a port that is still referenced; %s; remove them, and the rollback is retried", strings.Join(refs, ", "), strings.Join(stale, ","), stopped)
			}
			if changed, restore := breakoutForeignPortChanges(current, r, staleKeys, true); len(changed) > 0 {
				return nil, fmt.Errorf("rollback incomplete: %s; the rollback does not delete a change it did not make; %s; set the rows back to their values after the breakout (%s), and the rollback is retried", strings.Join(changed, ", "), stopped, strings.Join(restore, "; "))
			}
			for key, fields := range staleDefaults {
				if strings.HasPrefix(key, "CABLE_LENGTH|") {
					for f, v := range fields {
						if cur, ok := current[key][f]; ok && cur != v {
							return nil, fmt.Errorf("rollback incomplete: %s field %s changed during the rollback; %s; set it back to %q, and the rollback is retried", key, f, stopped, v)
						}
					}
				} else if current[key] != nil && !reflect.DeepEqual(current[key], fields) {
					return nil, fmt.Errorf("rollback incomplete: %s changed during the rollback; %s; restore or remove it, and the rollback is retried", key, stopped)
				}
			}
			want := cloneVLANChangeDB(current)
			for _, key := range staleKeys {
				delete(want, key)
			}
			breakoutRemoveDefaults(current, staleDefaults, want)
			want["BREAKOUT_CFG|"+p.Port] = maps.Clone(r.Before["BREAKOUT_CFG|"+p.Port])
			return want, nil
		}); err != nil {
			return fmt.Errorf("rollback: delete %s: %w", strings.Join(stale, ","), err)
		}
	}
	// Wait until orchagent has removed every port the rollback deleted, now
	// or in an attempt before a crash (journaled in RollbackOIDs), ...
	var gone []string
	for _, name := range slices.Sorted(maps.Keys(r.RollbackOIDs)) {
		if _, ok := db["PORT|"+name]; !ok || slices.Contains(stale, name) {
			gone = append(gone, name)
		}
	}
	if len(gone) > 0 {
		// orchagent does not remove a port that is still referenced. A
		// reference written after the delete, or before a resumed attempt,
		// is named here instead of a timeout.
		latest, _, err := m.readBreakoutDB(ctx)
		if err != nil {
			return err
		}
		var goneAliases []string
		for _, name := range gone {
			for _, row := range []map[string]string{r.After["PORT|"+name], latest["PORT|"+name]} {
				if alias := row["alias"]; alias != "" {
					goneAliases = append(goneAliases, alias)
				}
			}
		}
		if refs := breakoutStaleReferences(latest, p, gone, goneAliases); len(refs) > 0 {
			return fmt.Errorf("rollback incomplete: %s refer to the ports %s the rollback deleted, and the breakout did not create them; orchagent does not remove a port that is still referenced, so the previous ports cannot be added back; remove them, and the rollback is retried", strings.Join(refs, ", "), strings.Join(gone, ","))
		}
		if err := m.waitBreakoutRemoval(ctx, gone, r.RollbackOIDs); err != nil {
			return fmt.Errorf("rollback: %w; %s", err, breakoutRemovalHint)
		}
	}
	// ... and the ports of the previous layout that the apply deleted.
	var missing []string
	for _, key := range oldKeys {
		if _, ok := db[key]; !ok {
			missing = append(missing, strings.TrimPrefix(key, "PORT|"))
		}
	}
	if len(missing) > 0 {
		if err := m.waitBreakoutRemoval(ctx, missing, r.OIDs); err != nil {
			return fmt.Errorf("rollback: %w; %s", err, breakoutRemovalHint)
		}
	}
	// Add the previous PORT entries, defaults and BREAKOUT_CFG. A stop here
	// comes after the new ports were deleted and BREAKOUT_CFG was set back.
	restoreStopped := fmt.Sprintf("the new ports are already deleted and BREAKOUT_CFG|%s is set back to %s; the rollback stopped before it added the previous ports %s back", p.Port, breakoutMode(r.Before, p), strings.Join(slices.Sorted(maps.Keys(p.Modes[breakoutMode(r.Before, p)])), ","))
	order := append(append(slices.Clone(oldKeys), breakoutDefaultKeys(restoreDefaults)...), "BREAKOUT_CFG|"+p.Port)
	if err := m.breakoutStep(ctx, order, func(current vlanChangeDB) (vlanChangeDB, error) {
		if conflicts := breakoutDefaultConflicts(current, restoreDefaults); len(conflicts) > 0 {
			return nil, fmt.Errorf("rollback incomplete: %s appeared with other content during the rollback; the rollback does not overwrite them; %s; restore or remove them, and the rollback is retried", strings.Join(conflicts, ", "), restoreStopped)
		}
		if changed, restore := breakoutForeignPortChanges(current, r, oldKeys, false); len(changed) > 0 {
			return nil, fmt.Errorf("rollback incomplete: %s; the rollback does not overwrite a change it did not make; %s; set the rows back to their values before the breakout (%s) or delete them, and the rollback is retried", strings.Join(changed, ", "), restoreStopped, strings.Join(restore, "; "))
		}
		want := cloneVLANChangeDB(current)
		for _, key := range oldKeys {
			want[key] = maps.Clone(r.Before[key])
		}
		breakoutAddDefaults(current, restoreDefaults, want)
		want["BREAKOUT_CFG|"+p.Port] = maps.Clone(r.Before["BREAKOUT_CFG|"+p.Port])
		return want, nil
	}); err != nil {
		return fmt.Errorf("rollback: restore the previous ports: %w", err)
	}
	if err := m.verifyBreakoutApplied(ctx, r, r.Before, breakoutMode(r.Before, p), r.DefaultsBefore); err != nil {
		return fmt.Errorf("rollback not verified: %w", err)
	}
	r.Pending = false
	r.Phase = breakoutPhaseRolledBack
	r.RollbackOIDs, r.RollbackError, r.WasDirty = nil, "", nil
	if err := storeBreakoutRecord(j, r); err != nil {
		return fmt.Errorf("rollback verified, but its record was not stored: %w", err)
	}
	return nil
}
