// SPDX-License-Identifier: Apache-2.0

package sonic

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/kubermatic-labs/sonic-operator/internal/agent/txn"
	agent "github.com/kubermatic-labs/sonic-operator/internal/agent/types"
)

// ConflictingFieldMessage starts the refusal of a network write whose field
// holds a foreign value. The foreign value is left untouched.
const ConflictingFieldMessage = "conflicting network field"

// TrackedFieldMessage starts the refusal of a network write whose field is
// recorded for another object.
const TrackedFieldMessage = "network field already tracked by another identity"

// DeleteBlockedError is a claim whose owned configuration the switch did
// not delete. Nothing was written for it.
type DeleteBlockedError struct{ Reason string }

func (e *DeleteBlockedError) Error() string { return e.Reason }

// IsDeleteBlocked reports whether err is a DeleteBlockedError.
func IsDeleteBlocked(err error) bool {
	var b *DeleteBlockedError
	return errors.As(err, &b)
}

// networkDeleteOrder lists the kinds whose owned configuration the switch
// deletes when a generation drops their claim, dependents first. Kinds that
// are not listed are never deleted by the switch:
//   - Port: the port row is hardware and its fields were adopted; only the
//     record goes.
//   - BufferPool, BufferProfile, BufferPG, BufferQueue: adoption makes equal
//     pre-existing values owned, so a delete could remove foreign buffers.
//   - BGP: the traditional mode keeps FRR state that CONFIG_DB does not undo.
//   - DHCPRelay: its runtime activation is not undone by CONFIG_DB.
//   - MLAG, EVPN, EVPNPeer and FRRMigration: their writes are bound to
//     peer, mapping or migration state outside the record.
//
// VLAN is listed for its deletionPolicy Delete: after the L2VNI mappings and
// VLAN interfaces that use the VLAN, before the port channels that are its
// members. With deletionPolicy Orphan the VLAN and its members stay on the
// switch; only the record goes.
var networkDeleteOrder = []string{"ACLBinding", "QoSBinding", "ACLPolicy", "Scheduler", "QoSMap", "VLANVNI", "VXLANTunnel", "BGPPeer", "StaticRoute", "L3Interface", networkKindVLAN, "PortChannel", "VRF"}

// NetworkDeleteRank orders claims for deletion: dependents first. Kinds the
// switch does not delete rank last.
func NetworkDeleteRank(kind string) int {
	if i := slices.Index(networkDeleteOrder, kind); i >= 0 {
		return i
	}
	return len(networkDeleteOrder)
}

// NetworkClaims returns the claims ("<kind>/<owner>") of every record in the
// network journal.
func (m *SonicAgent) NetworkClaims(ctx context.Context) (map[string]bool, error) {
	locks, unlock, err := (&networkGroup{m: m}).lock(ctx)
	if err != nil {
		return nil, err
	}
	defer unlock()
	state, err := loadNetworkJournal(locks.network)
	if err != nil {
		return nil, err
	}
	out := map[string]bool{}
	for _, r := range state.Records {
		out[agent.ClaimID(r.Kind, r.OwnerID)] = true
	}
	return out, nil
}

// NetworkPlannedKeys returns the CONFIG_DB keys and fields that the request
// would write, as the write path plans them now. It writes nothing.
func (m *SonicAgent) NetworkPlannedKeys(ctx context.Context, r *agent.NetworkRequest) (map[string][]string, error) {
	if err := agent.ValidateNetworkRequest(r, true); err != nil {
		return nil, err
	}
	identity, err := networkIdentity(r)
	if err != nil {
		return nil, err
	}
	locks, unlock, err := (&networkGroup{m: m}).lock(ctx)
	if err != nil {
		return nil, err
	}
	defer unlock()
	state, err := loadNetworkJournal(locks.network)
	if err != nil {
		return nil, err
	}
	if r.Kind == networkKindVLAN {
		return networkVLANPlannedKeys(state, r)
	}
	db, _, err := m.vlanChangeSnapshot(ctx)
	if err != nil {
		return nil, err
	}
	planner := m.planNetwork
	if planner == nil {
		planner = planNetworkResource
	}
	p, err := planner(bufferPlanningDB(db, state.Records[identity]), r)
	if err != nil {
		return nil, err
	}
	if p == nil {
		return nil, fmt.Errorf("no network plan")
	}
	out := map[string][]string{}
	for key, fields := range p.Desired {
		out[key] = slices.Sorted(maps.Keys(fields))
	}
	return out, nil
}

var physicalPortName = regexp.MustCompile(`^Ethernet[0-9]+$`)

// vlanL2Fields are the fields of a VLAN row that are layer 2 only. A VLAN
// row that holds nothing else does not depend on its VLAN interface (SVI);
// one with, say, dhcp_servers, dhcpv6_servers or proxy_arp does.
var vlanL2Fields = map[string]bool{"vlanid": true, "mtu": true, "admin_status": true, "description": true, "members@": true}

// interfaceParent reports whether the row key, with fields, is the object
// that the interface removed is on and does not depend on it: a VLAN member,
// or a VLAN row with layer-2 fields only, for the VLAN interface. Such rows
// carry the interface's name, and stay when the VLAN interface goes.
//
// Only the VLAN interface is handled: a VLAN with deletionPolicy Delete is
// deleted after its VLAN interface in the same generation, which its own
// rows would otherwise block for good.
func interfaceParent(removed, key string, fields map[string]string) bool {
	table, _, _ := strings.Cut(removed, "|")
	if table != "VLAN_INTERFACE" {
		return false
	}
	switch other, _, _ := strings.Cut(key, "|"); other {
	case "VLAN_MEMBER":
		return true
	case "VLAN":
		for field := range fields {
			if !vlanL2Fields[field] {
				return false
			}
		}
		return true
	}
	return false
}

// keyReferences returns a key of db that still depends on the fully removed
// key: a child in the same table, a key in another table named after it, or
// a field that refers to it by name. Physical port names are present
// throughout CONFIG_DB, so for them only children count.
func keyReferences(db vlanChangeDB, removed string) string {
	table, name, ok := strings.Cut(removed, "|")
	if !ok || name == "" {
		return ""
	}
	physical := physicalPortName.MatchString(name)
	keys := slices.Sorted(maps.Keys(db))
	for _, key := range keys {
		if key == removed {
			continue
		}
		if strings.HasPrefix(key, removed+"|") {
			return key
		}
		if physical {
			continue
		}
		otherTable, rest, _ := strings.Cut(key, "|")
		segments := strings.Split(rest, "|")
		if otherTable != table && slices.Contains(segments, name) && !interfaceParent(removed, key, db[key]) {
			return key
		}
		if name == "default" {
			continue
		}
		for _, value := range db[key] {
			if value == name || strings.Contains(value, "|"+name+"]") || slices.Contains(strings.Split(value, ","), name) {
				return key
			}
		}
	}
	return ""
}

// vlanMentionItem is one VLAN reference in a text: a name (vlan followed by
// an optional separator and the number: Vlan100, intfVlan100, vlan-100,
// vlan.100, vlan:100, vlan=100) or a bare number, either one alone or as the
// low end of a range up to another number or name (100-200, 100..200,
// 100:200, 100 - 200, Vlan100-200, Vlan100-Vlan200).
var vlanMentionItem = regexp.MustCompile(`(?i)(vlan[ _.:=-]?)?([0-9]+)(?:\s*(?:-|\.\.|:)\s*(vlan[ _.:=-]?)?([0-9]+))?`)

// vlanMentionAddresses are IPv4 and IPv6 addresses and MAC addresses, whose
// numbers are not VLAN numbers.
var vlanMentionAddresses = regexp.MustCompile(`[0-9]{1,3}(?:\.[0-9]{1,3}){3}(?:/[0-9]+)?|[0-9A-Fa-f]*(?::[0-9A-Fa-f]*){2,}(?:/[0-9]+)?`)

// textMentionsVLAN reports whether s names VLAN id by name, or, with bare,
// also by a bare number or range. Names are looked for in s as it is; bare
// numbers only once addresses are taken out, and only as a token of their
// own: not preceded by a letter or digit (Ethernet10 is not VLAN 10).
func textMentionsVLAN(s string, id uint32, bare bool) bool {
	return scanVLANMentions(s, id, false) || bare && scanVLANMentions(vlanMentionAddresses.ReplaceAllString(s, " "), id, true)
}

// scanVLANMentions is one pass of textMentionsVLAN: names only, or names and
// bare numbers. A range names id when it holds id, and either end of it
// names id on its own, also when the range is not one (Vlan10-2 or
// Vlan10 - 3rd floor still name VLAN 10).
func scanVLANMentions(s string, id uint32, bare bool) bool {
	for _, m := range vlanMentionItem.FindAllStringSubmatchIndex(s, -1) {
		named := m[2] >= 0
		if !named {
			if !bare {
				continue
			}
			if start := m[0]; start > 0 {
				if r := s[start-1]; r >= '0' && r <= '9' || r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' {
					continue
				}
			}
		}
		low, err := strconv.ParseUint(s[m[4]:m[5]], 10, 64)
		if err != nil {
			continue
		}
		high := low
		if m[8] >= 0 {
			if high, err = strconv.ParseUint(s[m[8]:m[9]], 10, 64); err != nil {
				high = low
			}
		}
		want := uint64(id)
		if low == want || high == want || low <= want && want <= high {
			return true
		}
	}
	return false
}

// vlanNonVLANFields are fields of the VLAN-named tables whose values are
// never VLAN numbers, so a bare number in them (mtu 1500) is not read as
// one. Names in them still count.
var vlanNonVLANFields = map[string]bool{
	"mtu": true, "admin_status": true, "autostate": true, "description": true, "alias": true, "mac": true,
	"tagging_mode": true, "proxy_arp": true, "dhcp_servers": true, "dhcpv6_servers": true, "index": true,
	"speed": true, "fec": true, "lanes": true, "priority": true, "cost": true, "path_cost": true,
	"hello_time": true, "max_age": true, "forward_delay": true, "bridge_priority": true,
}

// vlanMentions returns the keys of db, sorted, that name VLAN id. Every key,
// field name and value is searched for the VLAN's name in any of its forms
// (vlanMentionItem), also as an end of a range. Bare numbers and ranges
// ("10", "5,10,20", "[1-200]") count in the values of fields whose name says
// VLAN or VID (vlan@, VLAN_ID, vlanid, pvid, vid), and in the key and every
// value of a table whose name says VLAN. It errs on the side of naming too
// much: a VLAN delete fails closed on every key it returns that is not the
// operator's.
func vlanMentions(db vlanChangeDB, id uint32) []string {
	var out []string
	for _, key := range slices.Sorted(maps.Keys(db)) {
		table, rest, _ := strings.Cut(key, "|")
		vlanTable := strings.Contains(strings.ToUpper(table), "VLAN")
		mentions := textMentionsVLAN(key, id, false) || vlanTable && textMentionsVLAN(rest, id, true)
		for field, value := range db[key] {
			if mentions {
				break
			}
			name := strings.ToLower(strings.TrimSuffix(field, "@"))
			bare := strings.Contains(name, "vlan") || strings.HasSuffix(name, "vid") || vlanTable && !vlanNonVLANFields[name]
			mentions = textMentionsVLAN(field, id, false) || textMentionsVLAN(value, id, bare)
		}
		if mentions {
			out = append(out, key)
		}
	}
	return out
}

// DeleteNetworkClaim deletes the owned configuration of every network
// record of one claim and drops the records. Owned fields are those the
// records created; adopted fields that existed before stay. It deletes
// nothing and returns a DeleteBlockedError when the kind is not deleted by
// the switch, a record is pending, an owned field drifted, or a key it would
// remove is still referenced by configuration that stays. It must run
// inside a transaction: the journal is updated before CONFIG_DB, so that a
// rollback restores every field of the dropped records.
//
// An error that only says the switch was busy (the network locks or a wait
// for SONiC ran out of the apply time, an artifact operation holds its
// reservation, SONiC has not caught up yet) wraps txn.ErrNotReady: the
// transaction rolls back and applies the generation again, up to its
// MaxNotReady, instead of latching it on the first attempt (#205).
func (m *SonicAgent) DeleteNetworkClaim(ctx context.Context, kind, ownerID string) error {
	err := m.deleteNetworkClaim(ctx, kind, ownerID)
	if err != nil && !IsDeleteBlocked(err) && !errors.Is(err, txn.ErrNotReady) && networkNotReady(err) {
		return fmt.Errorf("%w: %w", txn.ErrNotReady, err)
	}
	return err
}

//nolint:gocyclo // Ordered safety-check sequence.
func (m *SonicAgent) deleteNetworkClaim(ctx context.Context, kind, ownerID string) error {
	j, unlock, err := m.lockNetworkWriters(ctx)
	if err != nil {
		return err
	}
	defer unlock()
	if err := m.checkTransactionGuard(ctx); err != nil {
		return err
	}
	state, err := loadNetworkJournal(j)
	if err != nil {
		return err
	}
	var identities []string
	for identity, r := range state.Records {
		if r.Kind == kind && r.OwnerID == ownerID {
			identities = append(identities, identity)
		}
	}
	if len(identities) == 0 {
		return nil
	}
	sort.Strings(identities)
	if kind == networkKindVLAN && slices.ContainsFunc(identities, func(id string) bool { return state.Records[id].DeletionPolicy == networkVLANDeletionDelete }) {
		return m.deleteNetworkVLANClaim(ctx, j, state, identities)
	}
	if kind == networkKindVLAN || kind == "Port" {
		// A SwitchVLAN leaves its VLAN on the switch (deletionPolicy Orphan),
		// and a SwitchInterface its port: they become foreign configuration.
		for _, identity := range identities {
			delete(state.Records, identity)
		}
		return storeNetworkJournal(j, state)
	}
	if NetworkDeleteRank(kind) == len(networkDeleteOrder) {
		return &DeleteBlockedError{Reason: fmt.Sprintf("%s configuration is not deleted by the switch; release or remove it manually", kind)}
	}
	for identity, r := range state.Records {
		if r.Pending != nil {
			return &DeleteBlockedError{Reason: fmt.Sprintf("network operation %s is pending", identity)}
		}
	}
	db, _, err := m.vlanChangeSnapshot(ctx)
	if err != nil {
		return err
	}
	remove := vlanChangeDB{}
	for _, identity := range identities {
		for key, fields := range state.Records[identity].Owned {
			for field, value := range fields {
				current, ok := db[key][field]
				if !ok {
					continue
				}
				if current != value {
					return &DeleteBlockedError{Reason: fmt.Sprintf("owned field %s %s drifted; inspect before deleting", key, field)}
				}
				if remove[key] == nil {
					remove[key] = map[string]string{}
				}
				remove[key][field] = value
			}
		}
	}
	// Fields recorded for another identity stay; the journal forbids that
	// overlap, so this only guards against a damaged journal.
	for identity, r := range state.Records {
		if slices.Contains(identities, identity) {
			continue
		}
		for key, fields := range remove {
			for field := range fields {
				if _, ok := r.Fields[key][field]; ok {
					return &DeleteBlockedError{Reason: fmt.Sprintf("field %s %s is also recorded for %s", key, field, identity)}
				}
			}
		}
	}
	post := vlanChangeDB{}
	for key, fields := range db {
		kept := maps.Clone(fields)
		for field := range remove[key] {
			delete(kept, field)
		}
		if len(kept) > 0 {
			post[key] = kept
		}
	}
	keys := slices.Collect(maps.Keys(remove))
	// Children (more key segments) before their parents.
	sort.Slice(keys, func(a, b int) bool {
		if na, nb := strings.Count(keys[a], "|"), strings.Count(keys[b], "|"); na != nb {
			return na > nb
		}
		return keys[a] < keys[b]
	})
	for _, key := range keys {
		if post[key] != nil {
			continue
		}
		if ref := keyReferences(post, key); ref != "" {
			return &DeleteBlockedError{Reason: fmt.Sprintf("%s is still referenced by %s", key, ref)}
		}
	}
	for _, identity := range identities {
		delete(state.Records, identity)
	}
	if err := storeNetworkJournal(j, state); err != nil {
		return fmt.Errorf("network journal update before delete: %w", err)
	}
	m.configDirty = true
	for _, key := range keys {
		current, raw, err := m.vlanChangeSnapshot(ctx)
		if err != nil {
			return err
		}
		from := vlanChangeDB{key: {}}
		for field, value := range remove[key] {
			if v, ok := current[key][field]; ok {
				if v != value {
					return fmt.Errorf("owned field %s %s changed during delete", key, field)
				}
				from[key][field] = v
			}
		}
		if len(from[key]) == 0 {
			continue
		}
		applied, err := m.casVLANChange(ctx, raw, from, vlanChangeDB{})
		if err != nil {
			return fmt.Errorf("delete %s: write outcome uncertain: %w", key, err)
		}
		if !applied {
			return fmt.Errorf("CONFIG_DB changed during the delete of %s", key)
		}
	}
	after, _, err := m.vlanChangeSnapshot(ctx)
	if err != nil {
		return err
	}
	for key, fields := range remove {
		for field := range fields {
			if _, ok := after[key][field]; ok {
				return fmt.Errorf("delete of %s %s not verified in CONFIG_DB", key, field)
			}
		}
	}
	return nil
}

// lockNetworkWriters takes configMutex and the cooperating journal locks in
// the order every writer uses, refuses while a VLAN or breakout operation
// is pending, and returns the locked network journal.
func (m *SonicAgent) lockNetworkWriters(ctx context.Context) (*vlanAuthorityJournal, func(), error) {
	for !m.configMutex.TryLock() {
		if err := txn.Backoff(ctx, 5*time.Millisecond); err != nil {
			return nil, nil, err
		}
	}
	var closers []func()
	unlock := func() {
		for i := len(closers) - 1; i >= 0; i-- {
			closers[i]()
		}
		m.configMutex.Unlock()
	}
	fail := func(err error) (*vlanAuthorityJournal, func(), error) {
		unlock()
		return nil, nil, err
	}
	if m.journalDir != "" {
		vj, err := m.lockVLANAuthorityJournal(ctx)
		if err != nil {
			return fail(err)
		}
		closers = append(closers, vj.close)
		if err := vj.checkPending(0); err != nil {
			return fail(err)
		}
	}
	if m.breakoutJournalDir != "" {
		bj, err := m.lockBreakoutJournal(ctx)
		if err != nil {
			return fail(err)
		}
		closers = append(closers, bj.close)
		record, err := loadBreakoutRecord(bj)
		if err != nil {
			return fail(err)
		}
		if record != nil && record.Pending {
			return fail(fmt.Errorf("pending breakout blocks network writes"))
		}
	}
	nj, err := m.lockNetworkJournal(ctx)
	if err != nil {
		return fail(err)
	}
	closers = append(closers, nj.close)
	return nj, unlock, nil
}
