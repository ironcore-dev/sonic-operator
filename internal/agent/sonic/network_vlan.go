// SPDX-License-Identifier: Apache-2.0

package sonic

import (
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"reflect"
	"slices"
	"strconv"
	"strings"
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
const networkKindVLAN = "VLAN"

// networkVLANWriteAttempts bounds the attempts when another writer changes
// CONFIG_DB between the snapshot and the write.
const networkVLANWriteAttempts = 3

type networkVLANPlan struct {
	identity string
	id       uint32
	members  []agent.VLANMember
	desired  vlanChangeDB
	// removeOwned removes members that the record owns and the request no
	// longer lists; otherwise they stay on the switch as foreign ones.
	removeOwned bool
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
	}
	if err := routingDecode(r, networkKindVLAN, &spec, "vlanID members reconcilePolicy"); err != nil {
		return nil, err
	}
	if spec.ReconcilePolicy != "Additive" && spec.ReconcilePolicy != "Owned" {
		return nil, fmt.Errorf("reconcilePolicy must be Additive or Owned")
	}
	p := &networkVLANPlan{identity: fmt.Sprintf("VLAN|%d", spec.VLANID), id: spec.VLANID, removeOwned: spec.ReconcilePolicy == "Owned"}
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

// networkVLANMembers answers whether a port may join a VLAN, from one pass
// over CONFIG_DB.
type networkVLANMembers struct {
	db vlanChangeDB
	// modes is the tagging mode per port and VLAN. Members that this write
	// removes stay in it: SONiC handles the removal and the addition of an
	// untagged port in an order that can leave the port without its PVID, so
	// a port moves to another VLAN only after the removal took effect.
	modes    map[string]map[string]string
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
			if vlan != p.vlan() && mode == "untagged" && m.TaggingMode == "untagged" {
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
	out := &networkRecord{Kind: networkKindVLAN, OwnerID: ownerID, Fields: p.desired, Owned: vlanChangeDB{}}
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
		m.observeNetworkVLANs(ctx, state, plans, results, statuses)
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
	for range networkVLANWriteAttempts {
		db, raw, err := m.vlanChangeSnapshot(ctx)
		if err != nil {
			return -1, err
		}
		next := &networkJournalState{Version: state.Version, Records: maps.Clone(state.Records)}
		index := newNetworkVLANMembers(db)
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
		applied, err := m.casVLANChange(ctx, raw, from, to)
		if err != nil {
			return -1, fmt.Errorf("the CONFIG_DB change failed or its outcome is unknown: %w", err)
		}
		if applied {
			return -1, nil
		}
	}
	return -1, fmt.Errorf("CONFIG_DB kept changing while the VLANs were written; nothing was written")
}

// observeNetworkVLANs fills in results and statuses for the plans that are
// not nil.
func (m *SonicAgent) observeNetworkVLANs(ctx context.Context, state *networkJournalState, plans []*networkVLANPlan, results []*agent.NetworkResult, statuses []*agent.Status) {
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
		out.PersistenceVerified = out.ConfigurationVerified && !unsaved && r != nil && r.Pending == nil && r.Fingerprint == hash && reflect.DeepEqual(r.Fields, p.desired)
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
