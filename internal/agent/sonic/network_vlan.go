// SPDX-License-Identifier: Apache-2.0

package sonic

import (
	"context"
	"encoding/json"
	"fmt"
	"log"
	"maps"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	agenterrors "github.com/kubermatic-labs/sonic-operator/internal/agent/errors"
	"github.com/kubermatic-labs/sonic-operator/internal/agent/txn"
	agent "github.com/kubermatic-labs/sonic-operator/internal/agent/types"
	"github.com/redis/go-redis/v9"
)

// networkKindVLAN is a layer-2 VLAN with its members. It differs from the
// other network kinds in three ways:
//
//   - it is written only inside a transaction. The transaction's snapshot is
//     its recovery point, so its journal records are never pending;
//   - all VLANs of a generation are written by one CONFIG_DB change and
//     observed from one snapshot, because adopting a switch can bring
//     hundreds of them in one generation;
//   - it may lose members. With reconcilePolicy Owned, a member that the
//     record owns and the request no longer lists is removed. Members that
//     were there before (adopted) or that others added are never removed.
//   - with deletionPolicy Delete (Owned only), a generation that drops the
//     claim removes the members and the VLAN that the record owns, but keeps
//     a VLAN that still has other members or is still used (see
//     deleteNetworkVLANClaim).
const networkKindVLAN = "VLAN"

// networkVLANDeletionDelete is the deletionPolicy of a VLAN whose owned
// configuration goes with its claim.
const networkVLANDeletionDelete = "Delete"

// networkVLANWriteAttempts bounds the attempts when another writer changes
// CONFIG_DB between the snapshot and the write.
const networkVLANWriteAttempts = 3

// networkVLANMoveWait bounds the wait for SONiC to take a port out of the VLAN
// it is untagged in before the port is added untagged to another VLAN.
var networkVLANMoveWait = 15 * time.Second

type networkVLANPlan struct {
	identity string
	id       uint32
	members  []agent.VLANMember
	desired  vlanChangeDB
	// removeOwned removes members that the record owns and the request no
	// longer lists; otherwise they stay on the switch as foreign ones.
	removeOwned bool
	// deleteOnDrop: deletionPolicy Delete, recorded with the record.
	deleteOnDrop bool
}

// decodeNetworkVLAN validates a request without looking at the switch.
func decodeNetworkVLAN(r *agent.NetworkRequest) (*networkVLANPlan, error) {
	var spec struct {
		lagL3Selectors
		VLANID  uint32 `json:"vlanID"`
		Members []struct {
			InterfaceName string `json:"interfaceName"`
			TaggingMode   string `json:"taggingMode"`
		} `json:"members"`
		ReconcilePolicy string `json:"reconcilePolicy"`
		DeletionPolicy  string `json:"deletionPolicy"`
	}
	if err := routingDecode(r, networkKindVLAN, &spec, "vlanID members reconcilePolicy deletionPolicy"); err != nil {
		return nil, err
	}
	if spec.ReconcilePolicy != "Additive" && spec.ReconcilePolicy != "Owned" {
		return nil, fmt.Errorf("reconcilePolicy must be Additive or Owned")
	}
	if spec.DeletionPolicy != "" && spec.DeletionPolicy != "Orphan" && (spec.DeletionPolicy != networkVLANDeletionDelete || spec.ReconcilePolicy != "Owned") {
		return nil, fmt.Errorf("deletionPolicy must be Orphan, or Delete with reconcilePolicy Owned")
	}
	p := &networkVLANPlan{identity: fmt.Sprintf("VLAN|%d", spec.VLANID), id: spec.VLANID, removeOwned: spec.ReconcilePolicy == "Owned",
		deleteOnDrop: spec.DeletionPolicy == networkVLANDeletionDelete}
	for _, m := range spec.Members {
		p.members = append(p.members, agent.VLANMember{InterfaceName: m.InterfaceName, TaggingMode: m.TaggingMode})
	}
	request := &agent.VLANAuthorityRequest{OwnerID: "plan", VLAN: &agent.VLAN{ID: p.id, Members: p.members}}
	if err := validateVLANAuthority(request); err != nil {
		return nil, err
	}
	p.desired = vlanAuthorityDesired(request)
	return p, nil
}

func (p *networkVLANPlan) vlan() string { return fmt.Sprintf("Vlan%d", p.id) }

// deletionPolicy is the deletion policy the plan records.
func (p *networkVLANPlan) deletionPolicy() string {
	if p.deleteOnDrop {
		return networkVLANDeletionDelete
	}
	return ""
}

// networkVLANMembers answers whether a port may join a VLAN, from one pass
// over CONFIG_DB.
type networkVLANMembers struct {
	db vlanChangeDB
	// modes is the tagging mode per port and VLAN. Members that this write
	// removes stay in it: SONiC handles the removal and the addition of an
	// untagged port in an order that can leave the port without its PVID, so
	// a port moves to another VLAN only after the removal took effect.
	modes map[string]map[string]string
	// leaving holds the VLAN_MEMBER rows that the same write removes. An
	// untagged member that leaves its VLAN does not keep the port from
	// joining another VLAN untagged: the write removes it first and adds the
	// port only once the removal took effect (see untaggedMoves).
	leaving  vlanChangeDB
	inLAG    map[string]bool
	selector bool             // a legacy member list, which can name ports by alias or range
	safe     map[string]error // per port
}

func newNetworkVLANMembers(db vlanChangeDB) *networkVLANMembers {
	x := &networkVLANMembers{db: db, modes: map[string]map[string]string{}, inLAG: map[string]bool{}, safe: map[string]error{}}
	for key, fields := range db {
		table, row, _ := strings.Cut(key, "|")
		switch table {
		case "PORTCHANNEL_MEMBER":
			_, port, _ := strings.Cut(row, "|")
			x.inLAG[port] = true
		case "VLAN":
			_, list := fields["members"]
			_, leafList := fields["members@"]
			x.selector = x.selector || list || leafList
		case "VLAN_MEMBER":
			vlan, port, _ := strings.Cut(row, "|")
			x.add(vlan, port, fields["tagging_mode"])
		}
	}
	return x
}

func (x *networkVLANMembers) add(vlan, port, mode string) {
	if x.modes[port] == nil {
		x.modes[port] = map[string]string{}
	}
	x.modes[port][vlan] = mode
}

// check refuses a plan that cannot be configured safely.
func (x *networkVLANMembers) check(p *networkVLANPlan) error {
	if row := x.db["VLAN|"+p.vlan()]; row != nil && row["vlanid"] != fmt.Sprint(p.id) {
		return fmt.Errorf("existing VLAN has a missing or conflicting vlanid")
	}
	for _, m := range p.members {
		err, known := x.safe[m.InterfaceName]
		if !known {
			err = x.port(m.InterfaceName)
			x.safe[m.InterfaceName] = err
		}
		if err != nil {
			return err
		}
		for _, vlan := range slices.Sorted(maps.Keys(x.modes[m.InterfaceName])) {
			mode := x.modes[m.InterfaceName][vlan]
			if vlan == p.vlan() && mode != m.TaggingMode {
				return fmt.Errorf("%s is already a member of %s with tagging mode %q; remove it before adding it as %s", m.InterfaceName, vlan, mode, m.TaggingMode)
			}
			if vlan != p.vlan() && mode == "untagged" && m.TaggingMode == "untagged" && x.leaving["VLAN_MEMBER|"+vlan+"|"+m.InterfaceName] == nil {
				return fmt.Errorf("%s is already an untagged member of %s", m.InterfaceName, vlan)
			}
		}
	}
	return nil
}

func (x *networkVLANMembers) port(name string) error {
	if err := vlanLAGMemberSafe(x.db, name); err != nil {
		return err
	}
	if x.inLAG[name] {
		return fmt.Errorf("VLAN member %s belongs to a LAG", name)
	}
	if x.selector && lagL3PortChannelName.MatchString(name) {
		return fmt.Errorf("legacy VLAN member selector requires inspection")
	}
	return nil
}

// record returns the record after the write and the rows the write removes.
func (p *networkVLANPlan) record(db vlanChangeDB, ownerID string, old *networkRecord) (*networkRecord, vlanChangeDB) {
	out := &networkRecord{Kind: networkKindVLAN, OwnerID: ownerID, Fields: p.desired, Owned: vlanChangeDB{}, DeletionPolicy: p.deletionPolicy()}
	removed := vlanChangeDB{}
	for key, fields := range p.desired {
		for field, value := range fields {
			_, exists := db[key][field]
			if !exists || (old != nil && old.Owned[key][field] == value) {
				out.Owned[key] = map[string]string{field: value}
			}
		}
	}
	if old == nil || !p.removeOwned {
		return out, removed
	}
	for key, fields := range old.Owned {
		if p.desired[key] != nil || !strings.HasPrefix(key, "VLAN_MEMBER|") {
			continue
		}
		// A member that somebody changed since is no longer ours to remove.
		if maps.Equal(db[key], fields) {
			removed[key] = fields
		}
	}
	return out, removed
}

// networkVLAN is NetworkVLANs for one request, as networkResource answers
// it for the other kinds.
func (m *SonicAgent) networkVLAN(ctx context.Context, r *agent.NetworkRequest, operation string) (*agent.NetworkResult, *agent.Status) {
	if operation == "recover" {
		return &agent.NetworkResult{Message: "no pending network operation; configuration orphaned unchanged"}, nil
	}
	results, statuses := m.NetworkVLANs(ctx, []*agent.NetworkRequest{r}, operation == "ensure")
	return results[0], statuses[0]
}

// NetworkVLANs observes the VLANs of a generation, or writes them: all of
// them or, if one fails, none. It returns a result or a status, or both, per
// request.
func (m *SonicAgent) NetworkVLANs(ctx context.Context, requests []*agent.NetworkRequest, write bool) ([]*agent.NetworkResult, []*agent.Status) {
	results, statuses := make([]*agent.NetworkResult, len(requests)), make([]*agent.Status, len(requests))
	fail := func(code uint32, err error) ([]*agent.NetworkResult, []*agent.Status) {
		for i := range requests {
			if statuses[i] == nil {
				statuses[i] = agenterrors.NewErrorStatus(code, err.Error())
			}
		}
		return make([]*agent.NetworkResult, len(requests)), statuses
	}
	if write && !txn.IsWithin(ctx) {
		return fail(agenterrors.BAD_REQUEST, fmt.Errorf("VLANs are written only through the transaction engine (--switchconfig-transactions)"))
	}
	timeout := 15 * time.Second
	if write {
		timeout = 120 * time.Second
	}
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	locks, unlock, err := m.lockNetworkVLANs(ctx, write)
	if err != nil {
		if networkNotReady(err) {
			// Nothing was written: another writer was busy.
			return fail(agenterrors.NOT_READY, err)
		}
		return fail(agenterrors.SERVER_ERROR, err)
	}
	defer unlock()
	state := &networkJournalState{Version: 1, Records: map[string]*networkRecord{}}
	if locks.network != nil {
		if state, err = loadNetworkJournal(locks.network); err != nil {
			return fail(agenterrors.SERVER_ERROR, err)
		}
	}
	plans := make([]*networkVLANPlan, len(requests))
	seen := map[string]bool{}
	for i, r := range requests {
		p, code, err := planRecordedVLAN(locks, state, r, write)
		if err == nil && seen[p.identity] {
			code, err = agenterrors.BAD_REQUEST, fmt.Errorf("%s is requested twice", p.vlan())
		}
		if err != nil {
			statuses[i] = agenterrors.NewErrorStatus(code, err.Error())
			if write {
				return fail(agenterrors.SERVER_ERROR, fmt.Errorf("not written: another VLAN of the generation failed: %w", err))
			}
			continue
		}
		seen[p.identity] = true
		plans[i] = p
	}
	if !write {
		m.observeNetworkVLANs(ctx, locks.network, state, plans, results, statuses)
		return results, statuses
	}
	failed, err := m.writeNetworkVLANs(ctx, locks.network, state, requests, plans)
	if err != nil {
		if failed >= 0 {
			statuses[failed] = agenterrors.NewErrorStatus(agenterrors.BAD_REQUEST, err.Error())
			err = fmt.Errorf("not written: another VLAN of the generation failed: %w", err)
		}
		return fail(agenterrors.SERVER_ERROR, err)
	}
	for i, p := range plans {
		// Whether SONiC took them over is for the transaction to verify.
		observed, _ := json.Marshal(p.desired)
		results[i] = &agent.NetworkResult{Exists: true, ConfigurationVerified: true, Observed: observed}
	}
	return results, statuses
}

// lockNetworkVLANs takes the locks every cooperating writer takes, and for a
// write checks that no other operation is unfinished.
func (m *SonicAgent) lockNetworkVLANs(ctx context.Context, write bool) (hostWriterLocks, func(), error) {
	if m.networkJournalDir == "" {
		if write {
			return hostWriterLocks{}, nil, fmt.Errorf("network writes require --network-journal-dir")
		}
		// An agent that only observes may keep no journal.
		m.configMutex.Lock()
		if m.journalDir == "" {
			return hostWriterLocks{}, m.configMutex.Unlock, nil
		}
		j, err := m.lockVLANAuthorityJournal(ctx)
		if err != nil {
			m.configMutex.Unlock()
			return hostWriterLocks{}, nil, err
		}
		return hostWriterLocks{vlan: j}, func() { j.close(); m.configMutex.Unlock() }, nil
	}
	g := &networkGroup{m: m}
	locks, unlock, err := g.lock(ctx)
	if err != nil || !write {
		return locks, unlock, err
	}
	err = m.checkTransactionGuard(ctx)
	if err == nil {
		err = g.checkOtherWriters(ctx, locks)
	}
	if err != nil {
		unlock()
		return hostWriterLocks{}, nil, err
	}
	return locks, unlock, nil
}

// planRecordedVLAN validates a request and its claim to the VLAN.
func planRecordedVLAN(locks hostWriterLocks, state *networkJournalState, r *agent.NetworkRequest, write bool) (*networkVLANPlan, uint32, error) {
	if err := agent.ValidateNetworkRequest(r, write); err != nil {
		return nil, agenterrors.BAD_REQUEST, err
	}
	p, err := decodeNetworkVLAN(r)
	if err != nil {
		return nil, agenterrors.BAD_REQUEST, err
	}
	if locks.vlan != nil {
		record, err := locks.vlan.load(p.id)
		if err != nil {
			return nil, agenterrors.SERVER_ERROR, err
		}
		if record != nil {
			return nil, agenterrors.ALREADY_EXISTS, fmt.Errorf("VLAN has authoritative ownership; release it before another SwitchVLAN manages the VLAN")
		}
	}
	if record := state.Records[p.identity]; record != nil && (record.OwnerID != r.OwnerID || record.Kind != r.Kind) {
		return nil, agenterrors.ALREADY_EXISTS, fmt.Errorf("network identity owned by a different UID or kind; ownership cannot transfer")
	}
	return p, 0, nil
}

// writeNetworkVLANs writes all plans by one CONFIG_DB change. The journal
// gets the new records first: a rollback puts back the fields of every
// record the transaction changed, so the records must cover the change
// before it is made. On an error that belongs to one request, it returns the
// request's index, otherwise -1.
func (m *SonicAgent) writeNetworkVLANs(ctx context.Context, j *vlanAuthorityJournal, state *networkJournalState, requests []*agent.NetworkRequest, plans []*networkVLANPlan) (int, error) {
	for id, r := range state.Records {
		if r.Pending != nil {
			return -1, fmt.Errorf("network operation %s is pending", id)
		}
	}
	// One more attempt for a port that moves: its removal is written first.
	for range networkVLANWriteAttempts + 1 {
		db, raw, err := m.vlanChangeSnapshot(ctx)
		if err != nil {
			return -1, err
		}
		next := &networkJournalState{Version: state.Version, Records: maps.Clone(state.Records)}
		index := newNetworkVLANMembers(db)
		index.leaving = vlanChangeDB{}
		for i, p := range plans {
			_, removed := p.record(db, requests[i].OwnerID, state.Records[p.identity])
			maps.Copy(index.leaving, removed)
		}
		from, to, after := vlanChangeDB{}, vlanChangeDB{}, maps.Clone(db)
		for i, p := range plans {
			if err := index.check(p); err != nil {
				return i, err
			}
			for _, m := range p.members {
				index.add(p.vlan(), m.InterfaceName, m.TaggingMode)
			}
			record, removed := p.record(db, requests[i].OwnerID, state.Records[p.identity])
			next.Records[p.identity] = record
			maps.Copy(from, networkTarget(db, p.desired))
			maps.Copy(to, p.desired)
			for key, fields := range p.desired {
				row := maps.Clone(db[key])
				if row == nil {
					row = map[string]string{}
				}
				maps.Copy(row, fields)
				after[key] = row
			}
			for key, fields := range removed {
				from[key] = fields
				delete(after, key)
			}
		}
		// As after every other write, all records that match the new
		// configuration are part of the next save.
		hash := vlanAuthorityHash(after)
		for id, r := range next.Records {
			qualified := r.Kind != "Port" || r.PortLayout == networkPortLayout(after, &networkPlan{Identity: id})
			if r.Fingerprint == "" || (networkSubset(after, r.Fields) && qualified) {
				r := *r
				r.Fingerprint = hash
				next.Records[id] = &r
			}
		}
		if !reflect.DeepEqual(next.Records, state.Records) {
			if err := storeNetworkJournal(j, next); err != nil {
				return -1, fmt.Errorf("network journal: %w", err)
			}
		}
		if reflect.DeepEqual(from, to) {
			return -1, nil
		}
		m.configDirty = true
		// The rows the records owned before cover a move whose removal was
		// written in an earlier attempt.
		covered := vlanChangeDB{}
		for _, p := range plans {
			if r := state.Records[p.identity]; r != nil {
				maps.Copy(covered, r.Owned)
			}
		}
		applied, done, err := m.casVLANChangeOrdered(ctx, raw, from, to, covered)
		if err != nil {
			return -1, fmt.Errorf("the CONFIG_DB change failed or its outcome is unknown: %w", err)
		}
		if applied && done {
			return -1, nil
		}
	}
	return -1, fmt.Errorf("CONFIG_DB kept changing while the VLANs were written; the transaction's rollback puts back what was written")
}

// casVLANChangeOrdered is casVLANChange for a change that may move a port
// from the VLAN it is untagged in to another VLAN. SONiC must take the port
// out of its old VLAN before it joins the new one untagged, or the port can
// be left without its PVID; writing both at once is not enough. Such a change
// is written in two steps: the removals first, alone. Then done is false and
// the caller computes the rest again from a new snapshot. Before every write
// that adds an untagged member, it waits until SONiC took the port out of
// every other VLAN in which CONFIG_DB no longer lists it, if covered (the
// rows the change may have removed, also in an earlier step) holds the port's
// membership of such a VLAN.
func (m *SonicAgent) casVLANChangeOrdered(ctx context.Context, raw string, from, to, covered vlanChangeDB) (applied, done bool, err error) {
	if firstFrom, firstTo := untaggedMoves(from, to); len(firstFrom) > 0 {
		applied, err := m.casVLANChange(ctx, raw, firstFrom, firstTo)
		return applied, false, err
	}
	if err := m.waitUntaggedLeft(ctx, from, to, covered); err != nil {
		return false, false, &vlanMoveWaitError{err: err}
	}
	applied, err = m.casVLANChange(ctx, raw, from, to)
	return applied, true, err
}

// vlanMoveWaitError is casVLANChangeOrdered's wait for SONiC to take a port
// out of its old VLAN that failed (timed out, or could not read): the step
// wrote nothing, so its outcome is known.
type vlanMoveWaitError struct{ err error }

func (e *vlanMoveWaitError) Error() string { return e.err.Error() }
func (e *vlanMoveWaitError) Unwrap() error { return e.err }

// vlanMemberRow splits a VLAN_MEMBER key into its VLAN and port.
func vlanMemberRow(key string) (vlan, port string, ok bool) {
	table, row, _ := strings.Cut(key, "|")
	if table != "VLAN_MEMBER" {
		return "", "", false
	}
	return strings.Cut(row, "|")
}

// untaggedMoves returns the part of a change from→to that takes a port out
// of a VLAN in which it is untagged, while the same change makes the port an
// untagged member of another VLAN.
func untaggedMoves(from, to vlanChangeDB) (vlanChangeDB, vlanChangeDB) {
	joins := map[string]string{}
	for key, fields := range to {
		if vlan, port, ok := vlanMemberRow(key); ok && fields["tagging_mode"] == "untagged" && from[key]["tagging_mode"] != "untagged" {
			joins[port] = vlan
		}
	}
	firstFrom, firstTo := vlanChangeDB{}, vlanChangeDB{}
	for key, fields := range from {
		vlan, port, ok := vlanMemberRow(key)
		if !ok || fields["tagging_mode"] != "untagged" || to[key]["tagging_mode"] == "untagged" {
			continue
		}
		if other, moves := joins[port]; moves && other != vlan {
			firstFrom[key] = fields
			if to[key] != nil {
				firstTo[key] = to[key]
			}
		}
	}
	return firstFrom, firstTo
}

// waitUntaggedLeft waits until no port that the change from→to adds untagged
// to a VLAN is still untagged, in APPL_DB, in a VLAN in which CONFIG_DB no
// longer lists it untagged. Only ports that leave such a VLAN by an untagged
// row of covered are looked at.
func (m *SonicAgent) waitUntaggedLeft(ctx context.Context, from, to, covered vlanChangeDB) error {
	leaves := map[string]bool{}
	for key, fields := range covered {
		if vlan, port, ok := vlanMemberRow(key); ok && fields["tagging_mode"] == "untagged" && to[key]["tagging_mode"] != "untagged" {
			leaves[vlan+"|"+port] = true
		}
	}
	joins := map[string]string{}
	for key, fields := range to {
		vlan, port, ok := vlanMemberRow(key)
		if !ok || fields["tagging_mode"] != "untagged" || from[key]["tagging_mode"] == "untagged" {
			continue
		}
		for left := range leaves {
			if other, p, _ := strings.Cut(left, "|"); p == port && other != vlan {
				joins[port] = vlan
			}
		}
	}
	if len(joins) == 0 {
		return nil
	}
	deadline := time.Now().Add(networkVLANMoveWait)
	for {
		db, _, err := m.vlanChangeSnapshot(ctx)
		if err != nil {
			return err
		}
		appl, err := m.networkVLANRuntime(ctx)
		if err != nil {
			return err
		}
		var pending []string
		for _, vlan := range slices.Sorted(maps.Keys(appl)) {
			for _, port := range slices.Sorted(maps.Keys(appl[vlan])) {
				target, joining := joins[port]
				if joining && target != vlan && appl[vlan][port] == "untagged" && db["VLAN_MEMBER|"+vlan+"|"+port]["tagging_mode"] != "untagged" {
					pending = append(pending, port+" in "+vlan)
				}
			}
		}
		if len(pending) == 0 {
			return nil
		}
		if time.Now().After(deadline) {
			return fmt.Errorf("SONiC did not take %s out of the VLAN within %s; the port is not added untagged to another VLAN before that", strings.Join(pending, ", "), networkVLANMoveWait)
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(200 * time.Millisecond):
		}
	}
}

// observeNetworkVLANs fills in results and statuses for the plans that are
// not nil. With the network journal j, it also forgets the ownership of the
// rows it keeps seeing missing (forgetMissingVLANRows).
func (m *SonicAgent) observeNetworkVLANs(ctx context.Context, j *vlanAuthorityJournal, state *networkJournalState, plans []*networkVLANPlan, results []*agent.NetworkResult, statuses []*agent.Status) {
	db, raw, err := m.vlanChangeSnapshot(ctx)
	var appl networkVLANRuntime
	var runtimeErr error
	if err == nil {
		appl, runtimeErr = m.networkVLANRuntime(ctx)
		// Both databases must be seen in one configuration state.
		var again string
		if _, again, err = m.vlanChangeSnapshot(ctx); err == nil && again != raw {
			err = fmt.Errorf("configuration changed during the observation; retry")
		}
	}
	if err == nil && j != nil {
		m.forgetMissingVLANRows(ctx, j, state, db)
	}
	index := newNetworkVLANMembers(db)
	hash, unsaved := "", m.transactionUnsaved(ctx)
	if err == nil {
		hash = vlanAuthorityHash(db)
	}
	for i, p := range plans {
		if p == nil {
			continue
		}
		if err != nil {
			statuses[i] = agenterrors.NewErrorStatus(agenterrors.SERVER_ERROR, err.Error())
			continue
		}
		// Each VLAN is judged against the switch as it is, not against the
		// other requests.
		if err := index.check(p); err != nil {
			statuses[i] = agenterrors.NewErrorStatus(agenterrors.BAD_REQUEST, err.Error())
			continue
		}
		out := &agent.NetworkResult{Exists: db["VLAN|"+p.vlan()] != nil, ConfigurationVerified: networkSubset(db, p.desired)}
		out.Observed, _ = json.Marshal(networkTarget(db, p.desired))
		r := state.Records[p.identity]
		// A record with another deletionPolicy is written again, even when
		// CONFIG_DB already matches: the policy is part of the record.
		out.PersistenceVerified = out.ConfigurationVerified && !unsaved && r != nil && r.Pending == nil && r.Fingerprint == hash && reflect.DeepEqual(r.Fields, p.desired) &&
			r.DeletionPolicy == p.deletionPolicy()
		if runtimeErr != nil {
			out.Message = "runtime observation failed: " + runtimeErr.Error()
			statuses[i] = agenterrors.NewErrorStatus(agenterrors.SERVER_ERROR, out.Message)
		} else {
			out.Message = strings.Join(appl.problems(db, p), agent.RuntimeProblemSeparator)
			out.RuntimeVerified = out.Message == ""
		}
		results[i] = out
	}
}

// networkVLANRuntime is what SONiC took over: the tagging modes of the
// members per VLAN in APPL_DB. It is not evidence of forwarding.
type networkVLANRuntime map[string]map[string]string

// problems says what keeps the VLAN from being in effect: APPL_DB must hold it
// with the requested members and no member that CONFIG_DB does not have, which
// would be a removal that is not in effect. A member of somebody else that is
// configured and not in effect does not count against the request. The texts
// tell what is not configured yet from what is configured and not in effect,
// so that a problem from before a write is not taken for one of the write.
func (a networkVLANRuntime) problems(db vlanChangeDB, p *networkVLANPlan) []string {
	missing := func(key, what string) string {
		if db[key] == nil {
			return what + " is not configured"
		}
		return what + " is not in effect"
	}
	members, ok := a[p.vlan()]
	if !ok {
		return []string{missing("VLAN|"+p.vlan(), p.vlan())}
	}
	var out []string
	for _, m := range p.members {
		if members[m.InterfaceName] != m.TaggingMode {
			out = append(out, missing("VLAN_MEMBER|"+p.vlan()+"|"+m.InterfaceName, fmt.Sprintf("%s member %s", m.TaggingMode, m.InterfaceName)))
		}
	}
	for _, name := range slices.Sorted(maps.Keys(members)) {
		if db["VLAN_MEMBER|"+p.vlan()+"|"+name] == nil {
			out = append(out, fmt.Sprintf("removed member %s is still in effect", name))
		}
	}
	return out
}

// networkVLANRuntimeScript returns the VLANs of APPL_DB and their members as
// a flat list of VLAN, port and tagging mode. The port of a VLAN's own row
// is empty.
const networkVLANRuntimeScript = `
local out = {}
for _, key in ipairs(redis.call('KEYS', 'VLAN_TABLE:Vlan*')) do
    for _, v in ipairs({string.sub(key, #'VLAN_TABLE:' + 1), '', ''}) do table.insert(out, v) end
end
for _, key in ipairs(redis.call('KEYS', 'VLAN_MEMBER_TABLE:Vlan*')) do
    local vlan, port = string.match(key, '^VLAN_MEMBER_TABLE:(Vlan%d+):(.+)$')
    if vlan then
        for _, v in ipairs({vlan, port, redis.call('HGET', key, 'tagging_mode') or ''}) do table.insert(out, v) end
    end
end
return out
`

func (m *SonicAgent) networkVLANRuntime(ctx context.Context) (networkVLANRuntime, error) {
	values, err := m.applDB().Eval(ctx, networkVLANRuntimeScript, nil).StringSlice()
	if err != nil {
		return nil, fmt.Errorf("APPL_DB: %w", err)
	}
	if len(values)%3 != 0 {
		return nil, fmt.Errorf("APPL_DB: invalid observation")
	}
	out := networkVLANRuntime{}
	orphans := networkVLANRuntime{}
	for row := range slices.Chunk(values, 3) {
		if row[1] == "" {
			out[row[0]] = map[string]string{}
			continue
		}
		if orphans[row[0]] == nil {
			orphans[row[0]] = map[string]string{}
		}
		orphans[row[0]][row[1]] = row[2]
	}
	for vlan := range out {
		if members := orphans[vlan]; members != nil {
			out[vlan] = members
		}
	}
	return out, nil
}

// applDB returns the pooled APPL_DB client. It connects lazily and honours
// the context's deadline through dialing and I/O, unlike Connect, whose
// health probes run without one.
func (m *SonicAgent) applDB() *redis.Client {
	m.poolMutex.Lock()
	defer m.poolMutex.Unlock()
	if m.clientPool == nil {
		m.clientPool = map[string]*redis.Client{}
	}
	rdb := m.clientPool["APPL_DB"]
	if rdb == nil {
		rdb = redis.NewClient(&redis.Options{Addr: m.redisAddr, DB: getRedisDBIDByName("APPL_DB"),
			DialTimeout: RedisDefaultTimeout, ReadTimeout: RedisReadTimeout, WriteTimeout: RedisWriteTimeout,
			PoolTimeout: RedisDefaultTimeout, MaxRetries: -1, ContextTimeoutEnabled: true, DisableIndentity: true})
		m.clientPool["APPL_DB"] = rdb
	}
	return rdb
}

// validateNetworkVLANFields accepts one VLAN and only its own members.
func validateNetworkVLANFields(desired vlanChangeDB) error {
	var vlan string
	for key, fields := range desired {
		table, name, _ := strings.Cut(key, "|")
		owner, ok := networkVLANTarget(table, name, fields)
		if !ok || (vlan != "" && owner != vlan) {
			return fmt.Errorf("invalid VLAN target %s", key)
		}
		vlan = owner
	}
	if desired["VLAN|"+vlan] == nil {
		return fmt.Errorf("VLAN members without their VLAN")
	}
	return nil
}

// networkVLANTarget reports whether a CONFIG_DB row is a VLAN or a VLAN
// member in canonical form, and the VLAN it belongs to.
func networkVLANTarget(table, name string, fields map[string]string) (string, bool) {
	vlan, port, isMember := strings.Cut(name, "|")
	id, err := strconv.ParseUint(strings.TrimPrefix(vlan, "Vlan"), 10, 32)
	if err != nil || id < 1 || id > 4094 || vlan != fmt.Sprintf("Vlan%d", id) || len(fields) != 1 {
		return "", false
	}
	if table == "VLAN" {
		return vlan, !isMember && fields["vlanid"] == fmt.Sprint(id)
	}
	mode := fields["tagging_mode"]
	return vlan, table == "VLAN_MEMBER" && isMember && vlanMemberNameValid(port) && (mode == "tagged" || mode == "untagged")
}

// networkVLANPlannedKeys returns the rows a request would write or remove.
func networkVLANPlannedKeys(state *networkJournalState, r *agent.NetworkRequest) (map[string][]string, error) {
	p, err := decodeNetworkVLAN(r)
	if err != nil {
		return nil, err
	}
	out := map[string][]string{}
	for key, fields := range p.desired {
		out[key] = slices.Sorted(maps.Keys(fields))
	}
	if record := state.Records[p.identity]; record != nil && p.removeOwned {
		for key, fields := range record.Owned {
			out[key] = slices.Sorted(maps.Keys(fields))
		}
	}
	return out, nil
}

// releaseNetworkVLANRecord refuses authoritative ownership of a VLAN that
// another SwitchVLAN, delivered through a SwitchConfig, owns. A record of the
// same owner is released: its reconcilePolicy changed. The caller holds
// configMutex and the VLAN authority journal, so no such write can start.
func (m *SonicAgent) releaseNetworkVLANRecord(ctx context.Context, id uint32, ownerID string) error {
	if m.networkJournalDir == "" {
		return nil
	}
	j, err := m.lockNetworkJournal(ctx)
	if err != nil {
		return err
	}
	defer j.close()
	state, err := loadNetworkJournal(j)
	if err != nil {
		return err
	}
	identity := fmt.Sprintf("VLAN|%d", id)
	r := state.Records[identity]
	if r == nil {
		return nil
	}
	if r.OwnerID != ownerID {
		return fmt.Errorf("the VLAN is managed by a SwitchVLAN delivered through a SwitchConfig (owner %s); delete that SwitchVLAN, which leaves the VLAN on the switch, before taking authoritative ownership", r.OwnerID)
	}
	if err := m.checkTransactionGuard(ctx); err != nil {
		return err
	}
	delete(state.Records, identity)
	return storeNetworkJournal(j, state)
}

// deleteNetworkVLANClaim is DeleteNetworkClaim for the VLAN records of one
// claim of which at least one has deletionPolicy Delete. For those it removes
// only what the record owns and nobody changed since:
//
//   - a member that the record owns, with the tagging mode it was added
//     with. A member that was there before, that someone else added, or
//     whose tagging mode someone changed stays;
//   - the VLAN itself, when the record created it and its row holds nothing
//     but the vlanid it was created with. Every other row that names the
//     VLAN, by name or by number (vlanMentions), must be a member that this
//     delete removes, or a row of another claim of the operator, which keeps
//     the VLAN (it stays, with what is left in it, as foreign
//     configuration). Anything else fails closed: a DeleteBlockedError (#204).
//
// Everything that can block the delete is checked before anything is
// written: the references, and that SONiC has caught up with the VLAN in
// APPL_DB. A blocked delete writes nothing and keeps the records, so the
// claim stays and the generation goes on. The members are removed first,
// and the VLAN only after SONiC took them out (APPL_DB): SONiC does not
// remove a VLAN that still has members. What happens after the first write
// (SONiC is slow to take the members out, a writer outside the cooperating
// locks changed the VLAN) fails as not ready: the transaction rolls back and
// tries again, and the next attempt sees a new reference before it writes.
// The records are dropped before CONFIG_DB is changed, as in
// DeleteNetworkClaim, so that a rollback restores every field of them. It
// runs inside a transaction.
func (m *SonicAgent) deleteNetworkVLANClaim(ctx context.Context, j *vlanAuthorityJournal, state *networkJournalState, identities []string) error {
	for identity, r := range state.Records {
		if r.Pending != nil {
			return &DeleteBlockedError{Reason: fmt.Sprintf("network operation %s is pending", identity)}
		}
	}
	db, raw, err := m.vlanChangeSnapshot(ctx)
	if err != nil {
		return err
	}
	records := maps.Clone(state.Records)
	members, vlans, err := networkVLANDeletion(db, records, identities)
	if err != nil {
		return err
	}
	if len(vlans) > 0 {
		appl, err := m.networkVLANRuntime(ctx)
		if err != nil {
			return err
		}
		if err := appl.settled(db, vlans); err != nil {
			return err
		}
	}
	for _, identity := range identities {
		delete(state.Records, identity)
	}
	if err := storeNetworkJournal(j, state); err != nil {
		return fmt.Errorf("network journal update before delete: %w", err)
	}
	if len(members) > 0 {
		m.configDirty = true
		applied, err := m.casVLANChange(ctx, raw, members, vlanChangeDB{})
		if err != nil {
			return fmt.Errorf("remove VLAN members: write outcome uncertain: %w", err)
		}
		if !applied {
			return networkNotReadyError{fmt.Errorf("CONFIG_DB changed during the removal of the VLAN members")}
		}
		if len(vlans) > 0 {
			if err := m.waitVLANMembersLeft(ctx, members); err != nil {
				return err
			}
		}
	}
	if len(vlans) > 0 {
		m.configDirty = true
		current, raw, err := m.vlanChangeSnapshot(ctx)
		if err != nil {
			return err
		}
		// The VLAN is checked again: a writer that does not take the
		// cooperating locks may have added a member or a reference. The
		// next attempt sees it before it writes.
		_, again, err := networkVLANDeletion(current, records, identities)
		if err != nil || !reflect.DeepEqual(again, vlans) {
			return networkNotReadyError{fmt.Errorf("the VLAN changed during the delete; it is not deleted")}
		}
		applied, err := m.casVLANChange(ctx, raw, vlans, vlanChangeDB{})
		if err != nil {
			return fmt.Errorf("delete VLAN: write outcome uncertain: %w", err)
		}
		if !applied {
			return networkNotReadyError{fmt.Errorf("CONFIG_DB changed during the delete of the VLAN")}
		}
	}
	after, _, err := m.vlanChangeSnapshot(ctx)
	if err != nil {
		return err
	}
	for _, removed := range []vlanChangeDB{members, vlans} {
		for key := range removed {
			if after[key] != nil {
				return fmt.Errorf("delete of %s not verified in CONFIG_DB", key)
			}
		}
	}
	return nil
}

// networkVLANDeletion returns what deleting the claim of identities removes
// from db: the owned members of its records with deletionPolicy Delete, and
// the VLAN rows they created. It returns a DeleteBlockedError when a VLAN
// that a record created was changed by someone else, or is named by a row
// that the delete does not remove: a foreign one, or one of another claim
// of the operator, which is deleted first once that claim goes.
func networkVLANDeletion(db vlanChangeDB, records map[string]*networkRecord, identities []string) (members, vlans vlanChangeDB, err error) {
	members, vlans = vlanChangeDB{}, vlanChangeDB{}
	var deleting []*networkRecord
	for _, identity := range identities {
		if r := records[identity]; r.DeletionPolicy == networkVLANDeletionDelete {
			deleting = append(deleting, r)
			maps.Copy(members, networkVLANOwnedMembers(db, r))
		}
	}
	// operator returns the other claim of the operator that writes key.
	operator := func(key string) string {
		for _, identity := range slices.Sorted(maps.Keys(records)) {
			if r := records[identity]; !slices.Contains(identities, identity) && (r.Owned[key] != nil || r.Fields[key] != nil) {
				return agent.ClaimID(r.Kind, r.OwnerID)
			}
		}
		return ""
	}
	for _, r := range deleting {
		for _, key := range slices.Sorted(maps.Keys(r.Owned)) {
			table, vlan, _ := strings.Cut(key, "|")
			if table != "VLAN" || db[key] == nil {
				continue
			}
			if !maps.Equal(db[key], r.Owned[key]) {
				return nil, nil, &DeleteBlockedError{Reason: fmt.Sprintf("%s was changed since the operator created it; it is not deleted. Restore it, or delete it by hand", vlan)}
			}
			id, err := strconv.ParseUint(r.Owned[key]["vlanid"], 10, 32)
			if err != nil {
				return nil, nil, &DeleteBlockedError{Reason: fmt.Sprintf("%s has no valid vlanid; it is not deleted", vlan)}
			}
			var foreign, used []string
			for _, ref := range vlanMentions(db, uint32(id)) {
				switch {
				case ref == key || members[ref] != nil:
				case operator(ref) != "":
					used = append(used, fmt.Sprintf("%s (%s)", operator(ref), ref))
				default:
					foreign = append(foreign, ref)
				}
			}
			if len(foreign) > 0 {
				return nil, nil, &DeleteBlockedError{Reason: fmt.Sprintf("%s is not deleted: %s refer to it and are not the operator's. Remove them, or delete the VLAN by hand; the delete is tried again with the next generation", vlan, capped(foreign))}
			}
			if len(used) > 0 {
				return nil, nil, &DeleteBlockedError{Reason: fmt.Sprintf("%s is still used by %s; it is deleted once that is gone", vlan, capped(used))}
			}
			vlans[key] = r.Owned[key]
		}
	}
	return members, vlans, nil
}

// networkVLANOwnedMembers returns the VLAN_MEMBER rows that r owns and that
// are on the switch exactly as r added them.
func networkVLANOwnedMembers(db vlanChangeDB, r *networkRecord) vlanChangeDB {
	out := vlanChangeDB{}
	for key, fields := range r.Owned {
		if _, _, ok := vlanMemberRow(key); ok && maps.Equal(db[key], fields) {
			out[key] = fields
		}
	}
	return out
}

// capped lists up to ten items and says how many more there are.
func capped(items []string) string {
	const most = 10
	if len(items) <= most {
		return strings.Join(items, ", ")
	}
	return fmt.Sprintf("%s and %d more", strings.Join(items[:most], ", "), len(items)-most)
}

// settled refuses to delete a VLAN of vlans while SONiC still has a member
// in it that CONFIG_DB no longer lists: SONiC has not caught up with an
// earlier removal, so it would not take the members out in time either.
func (a networkVLANRuntime) settled(db vlanChangeDB, vlans vlanChangeDB) error {
	for _, key := range slices.Sorted(maps.Keys(vlans)) {
		_, vlan, _ := strings.Cut(key, "|")
		for _, port := range slices.Sorted(maps.Keys(a[vlan])) {
			if db["VLAN_MEMBER|"+vlan+"|"+port] == nil {
				return &DeleteBlockedError{Reason: fmt.Sprintf("%s is not deleted: SONiC still has %s in it, which CONFIG_DB no longer lists; it is deleted once SONiC has caught up", vlan, port)}
			}
		}
	}
	return nil
}

// networkVLANForgetAfter is how long a row that a VLAN record owns must be
// seen missing, by at least two observations, before its ownership ends.
var networkVLANForgetAfter = 5 * time.Second

// networkVLANMissing records, per network journal directory, since when an
// owned field (identity, key and field) has been seen missing.
var networkVLANMissing = struct {
	sync.Mutex
	since map[string]map[string]time.Time
}{since: map[string]map[string]time.Time{}}

// forgetMissingVLANRows drops from the Owned of every VLAN record the
// fields that the observations keep seeing missing: a row the agent has seen
// missing is no longer the operator's, even when someone creates it again
// in the same form, so a later delete leaves it (#204). A record whose
// request still lists the row owns it again when it writes it.
//
// It only shrinks Owned, and only when it cannot get in the way of a
// rollback or a reload:
//   - never while a transaction may hold unsaved writes (inside one, or one
//     in flight): Restore takes every field of a record that differs from
//     its snapshot as touched by the transaction, and would write it back;
//   - never while CONFIG_DB is not initialized (a config reload empties it);
//   - only for a field that two observations at least networkVLANForgetAfter
//     apart have seen missing, and every observation in between.
//
// It is best effort: a journal it cannot store (for example while an
// artifact operation holds its reservation) is logged and tried again.
func (m *SonicAgent) forgetMissingVLANRows(ctx context.Context, j *vlanAuthorityJournal, state *networkJournalState, db vlanChangeDB) {
	networkVLANMissing.Lock()
	defer networkVLANMissing.Unlock()
	dir := m.networkJournalDir
	if m.transactionUnsaved(ctx) || db["CONFIG_DB_INITIALIZED"]["__sonic_string__"] != "1" {
		delete(networkVLANMissing.since, dir)
		return
	}
	now, seen, next := time.Now(), networkVLANMissing.since[dir], map[string]time.Time{}
	records := maps.Clone(state.Records)
	changed := false
	for identity, r := range state.Records {
		if r.Kind != networkKindVLAN || r.Pending != nil {
			continue
		}
		owned := vlanChangeDB{}
		for key, fields := range r.Owned {
			for field, value := range fields {
				if _, ok := db[key][field]; !ok {
					id := identity + "\x00" + key + "\x00" + field
					first, before := seen[id]
					if !before {
						first = now
					}
					next[id] = first
					if before && now.Sub(first) >= networkVLANForgetAfter {
						continue
					}
				}
				if owned[key] == nil {
					owned[key] = map[string]string{}
				}
				owned[key][field] = value
			}
		}
		if !reflect.DeepEqual(owned, r.Owned) {
			copied := *r
			copied.Owned = owned
			records[identity] = &copied
			changed = true
		}
	}
	networkVLANMissing.since[dir] = next
	if !changed {
		return
	}
	forgotten := *state
	forgotten.Records = records
	if err := storeNetworkJournal(j, &forgotten); err != nil {
		log.Printf("network journal: ownership of VLAN rows seen missing not forgotten yet: %v", err)
		return
	}
	state.Records = records
}

// waitVLANMembersLeft waits until SONiC took the removed VLAN_MEMBER rows out
// of APPL_DB. If SONiC has not in time, the delete is not ready: the wait is
// the switch's own work, so it is not metered as waiting for other writers
// (no txn.Backoff), and the generation is applied again (#205).
func (m *SonicAgent) waitVLANMembersLeft(ctx context.Context, removed vlanChangeDB) error {
	deadline := time.Now().Add(networkVLANMoveWait)
	for {
		appl, err := m.networkVLANRuntime(ctx)
		if err != nil {
			return err
		}
		var pending []string
		for _, key := range slices.Sorted(maps.Keys(removed)) {
			if vlan, port, ok := vlanMemberRow(key); ok {
				if _, in := appl[vlan][port]; in {
					pending = append(pending, port+" in "+vlan)
				}
			}
		}
		if len(pending) == 0 {
			return nil
		}
		if time.Now().After(deadline) {
			return networkNotReadyError{fmt.Errorf("SONiC did not take %s out of the VLAN within %s; the VLAN is not deleted before that", strings.Join(pending, ", "), networkVLANMoveWait)}
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(200 * time.Millisecond):
		}
	}
}
