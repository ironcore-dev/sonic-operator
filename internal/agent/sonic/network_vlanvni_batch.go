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

	"github.com/kubermatic-labs/sonic-operator/internal/agent/artifactstate"
	agenterrors "github.com/kubermatic-labs/sonic-operator/internal/agent/errors"
	"github.com/kubermatic-labs/sonic-operator/internal/agent/txn"
	agent "github.com/kubermatic-labs/sonic-operator/internal/agent/types"
)

// networkKindVLANVNI maps a VLAN to an L2 VNI. A Subnet produces one next
// to each VLAN, so a generation can carry hundreds of them (#142). One at a
// time, each runs its EVPN checks (about 16 container commands) and its own
// CONFIG_DB snapshots, which does not fit a transaction's deadline.
// NetworkVLANVNIs checks and writes them together.
const networkKindVLANVNI = "VLANVNI"

// vlanVNIWrite is one checked request of a batched write.
type vlanVNIWrite struct {
	index   int
	request *agent.NetworkRequest
	plan    *vlanVNIPlan
	// record is the journal record before the write, if any.
	record *networkRecord
	// owned is the record's Owned after the write.
	owned vlanChangeDB
	// resave: the record already holds exactly these fields and CONFIG_DB
	// has them. Nothing is written for it, so nothing is checked either, as
	// for one entry (networkResource).
	resave bool
}

// vlanVNIChange writes a batch; tests replace it to fail a write part way.
var vlanVNIChange = func(ctx context.Context, m *SonicAgent, raw string, from, to vlanChangeDB) (bool, error) {
	return m.casVLANChange(ctx, raw, from, to)
}

// vlanVNIBatchError is an error of a batched write. index is the request it
// belongs to, or -1 when it belongs to all of them.
type vlanVNIBatchError struct {
	index int
	code  uint32
	err   error
}

func (e *vlanVNIBatchError) Error() string { return e.err.Error() }
func (e *vlanVNIBatchError) Unwrap() error { return e.err }

// vlanVNIWriteError is an error from the batch's CONFIG_DB write on: its
// outcome may be unknown, so it is never NOT_READY ("nothing was
// written"), whatever it was caused by (a deadline, a reservation). It does
// not unwrap for that reason; its text names the cause.
type vlanVNIWriteError struct{ message string }

func (e *vlanVNIWriteError) Error() string { return e.message }

func vlanVNIWriteFailed(format string, args ...any) *vlanVNIWriteError {
	return &vlanVNIWriteError{message: fmt.Sprintf(format, args...)}
}

func vlanVNIRefused(index int, code uint32, format string, args ...any) *vlanVNIBatchError {
	return &vlanVNIBatchError{index: index, code: code, err: fmt.Errorf(format, args...)}
}

// NetworkVLANVNIs observes the VLANVNI entries of a generation, or writes
// them: all of them or, if one fails its checks, none. Like NetworkVLANs it
// takes the locks once, reads CONFIG_DB once, runs the EVPN checks that the
// entries share once (native consumers, underlay, one FRR read) and writes
// every row by one CONFIG_DB change. It returns a result or a status, or
// both, per request.
//
// A write is made only inside a transaction. The journal records of every
// entry are stored before the write, so a rollback of the transaction puts
// back every row of the batch, also when the write's outcome is unknown.
func (m *SonicAgent) NetworkVLANVNIs(ctx context.Context, requests []*agent.NetworkRequest, write bool) ([]*agent.NetworkResult, []*agent.Status) {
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
		return fail(agenterrors.BAD_REQUEST, fmt.Errorf("VLANVNI entries are written together only through the transaction engine"))
	}
	ctx = withHostUnits(withContainerAccess(ctx, m.containers), m.hostUnits)
	timeout := 15 * time.Second
	if write {
		timeout = 120 * time.Second
	}
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	locks, unlock, err := m.lockNetworkVLANs(ctx, write)
	if err != nil {
		if networkNotReady(err) {
			return fail(agenterrors.NOT_READY, fmt.Errorf("not written, the switch is busy: %w", err))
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
	if !write {
		m.observeNetworkVLANVNIs(ctx, state, requests, results, statuses)
		return results, statuses
	}
	writes, err := m.writeNetworkVLANVNIs(ctx, locks.network, state, requests)
	if err != nil {
		code := uint32(agenterrors.SERVER_ERROR)
		var written *vlanVNIWriteError
		if !errors.As(err, &written) && networkNotReady(err) {
			// Failed before the write, so nothing was written: a runtime
			// precondition such as the underlay, or another writer, was
			// not ready.
			code = agenterrors.NOT_READY
		}
		var e *vlanVNIBatchError
		if errors.As(err, &e) && code != agenterrors.NOT_READY {
			code = e.code
		}
		if e != nil && e.index >= 0 {
			statuses[e.index] = agenterrors.NewErrorStatus(code, err.Error())
			err = fmt.Errorf("not written: another VLANVNI of the generation failed: %w", err)
			if code != agenterrors.NOT_READY {
				code = agenterrors.SERVER_ERROR
			}
		}
		return fail(code, err)
	}
	for _, w := range writes {
		// Whether SONiC and FRR took them over is for the transaction to
		// verify (GetNetworkResource, batched by NetworkVLANVNIs).
		observed, _ := json.Marshal(w.plan.desired)
		results[w.index] = &agent.NetworkResult{Exists: true, ConfigurationVerified: true, Observed: observed}
	}
	return results, statuses
}

// planVLANVNIBatch checks every request against db as it will be after the
// requests before it, and against the journal, as networkResource checks one
// entry. The keys of the entries must be disjoint.
//
//nolint:gocyclo // The ownership checks of networkResource, for many entries.
func planVLANVNIBatch(db vlanChangeDB, state *networkJournalState, requests []*agent.NetworkRequest) ([]*vlanVNIWrite, vlanChangeDB, error) {
	after := maps.Clone(db)
	writes := make([]*vlanVNIWrite, 0, len(requests))
	claimed := map[string]map[string]string{}
	for i, r := range requests {
		if err := agent.ValidateNetworkRequest(r, true); err != nil {
			return nil, nil, vlanVNIRefused(i, agenterrors.BAD_REQUEST, "%v", err)
		}
		if r.Kind != networkKindVLANVNI {
			return nil, nil, vlanVNIRefused(i, agenterrors.BAD_REQUEST, "kind %s is not written with the VLANVNI entries", r.Kind)
		}
		identity, err := networkIdentity(r)
		if err != nil {
			return nil, nil, vlanVNIRefused(i, agenterrors.BAD_REQUEST, "%v", err)
		}
		record := state.Records[identity]
		if record != nil && (record.OwnerID != r.OwnerID || record.Kind != r.Kind) {
			return nil, nil, vlanVNIRefused(i, agenterrors.ALREADY_EXISTS, "network identity owned by a different UID or kind; ownership cannot transfer")
		}
		v, err := planVLANVNI(after, r)
		if err != nil {
			return nil, nil, vlanVNIRefused(i, agenterrors.BAD_REQUEST, "%v", err)
		}
		if v.identity != identity {
			return nil, nil, vlanVNIRefused(i, agenterrors.SERVER_ERROR, "invalid network plan identity")
		}
		if err := validateNetworkFields(r.Kind, v.desired); err != nil {
			return nil, nil, vlanVNIRefused(i, agenterrors.SERVER_ERROR, "%v", err)
		}
		for key, fields := range v.desired {
			for field := range fields {
				if other := claimed[key][field]; other != "" {
					return nil, nil, vlanVNIRefused(i, agenterrors.BAD_REQUEST, "%s is requested twice (also by %s)", key, other)
				}
				for id, other := range state.Records {
					if _, ok := other.Fields[key][field]; ok && id != identity {
						return nil, nil, vlanVNIRefused(i, agenterrors.ALREADY_EXISTS, "%s", TrackedFieldMessage)
					}
				}
			}
		}
		if record != nil {
			for key, fields := range record.Fields {
				for field := range fields {
					if _, ok := v.desired[key][field]; !ok {
						return nil, nil, vlanVNIRefused(i, agenterrors.ALREADY_EXISTS, "network field removal is outside additive scope; orphan/manual cleanup required")
					}
				}
			}
		}
		owned := vlanChangeDB{}
		if record != nil {
			for key, fields := range record.Owned {
				owned[key] = maps.Clone(fields)
			}
		}
		for key, fields := range v.desired {
			for field, value := range fields {
				old, exists := db[key][field]
				previous, ours := owned[key][field]
				if exists && ours && previous != old {
					return nil, nil, vlanVNIRefused(i, agenterrors.ALREADY_EXISTS, "owned network field drifted; inspect before reconciliation")
				}
				if exists && old != value && (!ours || previous != old) {
					return nil, nil, vlanVNIRefused(i, agenterrors.ALREADY_EXISTS, "%s; only qualified owned-field updates are allowed", ConflictingFieldMessage)
				}
				if !exists || old != value {
					if owned[key] == nil {
						owned[key] = map[string]string{}
					}
					owned[key][field] = value
				}
			}
		}
		for key, fields := range v.desired {
			if claimed[key] == nil {
				claimed[key] = map[string]string{}
			}
			row := maps.Clone(after[key])
			if row == nil {
				row = map[string]string{}
			}
			for field, value := range fields {
				claimed[key][field] = identity
				row[field] = value
			}
			after[key] = row
		}
		resave := record != nil && reflect.DeepEqual(record.Fields, v.desired) && networkSubset(db, v.desired)
		writes = append(writes, &vlanVNIWrite{index: i, request: r, plan: v, record: record, owned: owned, resave: resave})
	}
	return writes, after, nil
}

// vlanVNIPreflight runs the checks of networkPlan.Preflight for the
// entries that write something, sharing what they share: the native EVPN
// consumers, the underlay of each source and one FRR read.
func (m *SonicAgent) vlanVNIPreflight(ctx context.Context, state *networkJournalState, writes []*vlanVNIWrite) error {
	var checked []*vlanVNIWrite
	for _, w := range writes {
		if !w.resave {
			checked = append(checked, w)
		}
	}
	if len(checked) == 0 {
		return nil
	}
	db, _, err := m.vlanChangeSnapshot(ctx)
	if err != nil {
		return err
	}
	if err := vlanVNIInitializedPreflight(ctx, db, state, checked); err != nil {
		return err
	}
	sources := map[string]bool{}
	for _, w := range checked {
		if sources[w.plan.source] {
			continue
		}
		sources[w.plan.source] = true
		if err := evpnBootstrapPreflight(ctx, m, w.plan.source); err != nil {
			return err
		}
	}
	config, err := runRoutingRead(ctx, routingBGPConfig)
	if err != nil {
		return err
	}
	for _, w := range checked {
		if err := evpnFRRVNI(config, db["BGP_GLOBALS|default"]["local_asn"], w.plan.spec, false); err != nil {
			return &vlanVNIBatchError{index: w.index, code: agenterrors.ALREADY_EXISTS, err: err}
		}
	}
	return nil
}

// vlanVNIInitializedPreflight is evpnInitializedMappingPreflight for many
// mappings: once global EVPN advertisement is on, a new mapping must be
// declared by the global EVPN owner, and every session must be shut down.
func vlanVNIInitializedPreflight(ctx context.Context, db vlanChangeDB, state *networkJournalState, writes []*vlanVNIWrite) error {
	if db[evpnGlobalKey]["advertise-all-vni"] != "true" {
		return nil
	}
	var changed []*vlanVNIWrite
	for _, w := range writes {
		if !networkSubset(db, w.plan.desired) {
			changed = append(changed, w)
		}
	}
	if len(changed) == 0 {
		return nil
	}
	global := state.Records["EVPN|default"]
	if global == nil || global.Kind != "EVPN" || global.Pending != nil || !reflect.DeepEqual(global.Fields, vlanChangeDB{evpnGlobalKey: evpnGlobalFields(true)}) || !networkSubset(db, global.Fields) {
		return fmt.Errorf("global EVPN initialization must be durably recorded")
	}
	for _, w := range changed {
		s, matched := w.plan.spec, false
		for _, ref := range global.EVPNMappings {
			if ref.UID != w.request.OwnerID || ref.Tunnel != s.Tunnel || ref.VLANID != s.VLANID || ref.VNI != s.VNI || ref.RouteDistinguisher != s.RouteDistinguisher {
				continue
			}
			imports, err := evpnRTs(ref.ImportRouteTargets)
			if err != nil {
				return err
			}
			exports, err := evpnRTs(ref.ExportRouteTargets)
			if err != nil {
				return err
			}
			matched = reflect.DeepEqual(imports, s.ImportRouteTargets) && reflect.DeepEqual(exports, s.ExportRouteTargets)
		}
		if !matched {
			return &vlanVNIBatchError{index: w.index, code: agenterrors.ALREADY_EXISTS, err: fmt.Errorf("mapping is outside the initialized EVPN owner's declared set")}
		}
	}
	config, err := runRoutingRead(ctx, routingBGPConfig)
	if err != nil {
		return err
	}
	return evpnInitializationShutdown(config, db)
}

// writeNetworkVLANVNIs checks every request and writes them all by one
// CONFIG_DB change. The journal gets the records of every entry first: a
// rollback puts back the fields of every record the transaction changed, so
// the records cover the whole change before any of it is made.
func (m *SonicAgent) writeNetworkVLANVNIs(ctx context.Context, j *vlanAuthorityJournal, state *networkJournalState, requests []*agent.NetworkRequest) ([]*vlanVNIWrite, error) {
	for id, r := range state.Records {
		if r.Pending != nil {
			return nil, fmt.Errorf("network operation %s is pending", id)
		}
	}
	for range networkVLANWriteAttempts {
		db, raw, err := m.vlanChangeSnapshot(ctx)
		if err != nil {
			return nil, err
		}
		writes, after, err := planVLANVNIBatch(db, state, requests)
		if err != nil {
			return nil, err
		}
		// Read-only checks, repeated within the transaction's shared budget
		// while the switch converges, as networkPreflight does for one.
		check := &networkPlan{Preflight: func(ctx context.Context, m *SonicAgent) error { return m.vlanVNIPreflight(ctx, state, writes) }}
		if err := m.networkPreflight(ctx, check); err != nil {
			return nil, vlanVNIPreflightError(err)
		}
		hash := vlanAuthorityHash(after)
		next := &networkJournalState{Version: state.Version, Records: maps.Clone(state.Records)}
		mine := map[string]bool{}
		from, to := vlanChangeDB{}, vlanChangeDB{}
		for _, w := range writes {
			record := &networkRecord{}
			if w.record != nil {
				*record = *w.record
			}
			record.Kind, record.OwnerID = w.request.Kind, w.request.OwnerID
			record.Fields, record.Owned, record.Fingerprint, record.Pending = w.plan.desired, w.owned, hash, nil
			next.Records[w.plan.identity] = record
			mine[w.plan.identity] = true
			maps.Copy(from, networkTarget(db, w.plan.desired))
			maps.Copy(to, w.plan.desired)
		}
		// As after every other write, all records that match the new
		// configuration are part of the next save.
		for id, r := range next.Records {
			qualified := r.Kind != "Port" || r.PortLayout == networkPortLayout(after, &networkPlan{Identity: id})
			if !mine[id] && r.Pending == nil && networkSubset(after, r.Fields) && qualified {
				r := *r
				r.Fingerprint = hash
				next.Records[id] = &r
			}
		}
		if !reflect.DeepEqual(next.Records, state.Records) {
			if err := storeNetworkJournal(j, next); err != nil {
				if errors.Is(err, artifactstate.ErrReserved) {
					return nil, fmt.Errorf("not written, an artifact operation started: %w", err)
				}
				return nil, fmt.Errorf("network journal: %w", err)
			}
		}
		if reflect.DeepEqual(from, to) {
			return writes, nil
		}
		m.configDirty = true
		applied, err := vlanVNIChange(ctx, m, raw, from, to)
		if err != nil {
			return nil, vlanVNIWriteFailed("the CONFIG_DB change failed or its outcome is unknown; the transaction's rollback puts back every VLANVNI entry: %v", err)
		}
		if !applied {
			// Redis wrote nothing: put the journal back and try again
			// from a new snapshot.
			if err := storeNetworkJournal(j, state); err != nil {
				return nil, vlanVNIWriteFailed("CONFIG_DB changed before the VLANVNI write, which wrote nothing; the journal could not be put back (%v), so it still records these keys, which the transaction's rollback resets to their values before the transaction: %s", err, restoreKeys(slices.Sorted(maps.Keys(to))))
			}
			continue
		}
		db, _, err = m.vlanChangeSnapshot(ctx)
		if err != nil || vlanAuthorityHash(db) != hash {
			return nil, vlanVNIWriteFailed("the VLANVNI write is not verified in CONFIG_DB; the transaction's rollback puts back every VLANVNI entry")
		}
		return writes, nil
	}
	return nil, fmt.Errorf("CONFIG_DB kept changing while the VLANVNI entries were written; nothing was written")
}

// vlanVNIPreflightError words a failed check as networkResource does.
func vlanVNIPreflightError(err error) error {
	var e *vlanVNIBatchError
	if errors.As(err, &e) {
		return &vlanVNIBatchError{index: e.index, code: e.code, err: fmt.Errorf("network preflight failed: %w", e.err)}
	}
	// A check that all entries share fails each of them, as it would one.
	return &vlanVNIBatchError{index: -1, code: agenterrors.ALREADY_EXISTS, err: fmt.Errorf("network preflight failed: %w", err)}
}

// observeNetworkVLANVNIs fills in a result and a status per request, as
// GetNetworkResource answers one, from one CONFIG_DB snapshot, one FRR read
// and one read of each ASIC_DB and APPL_DB row the mappings look at.
func (m *SonicAgent) observeNetworkVLANVNIs(ctx context.Context, state *networkJournalState, requests []*agent.NetworkRequest, results []*agent.NetworkResult, statuses []*agent.Status) {
	db, raw, err := m.vlanChangeSnapshot(ctx)
	if err != nil {
		for i := range requests {
			statuses[i] = agenterrors.NewErrorStatus(agenterrors.SERVER_ERROR, err.Error())
		}
		return
	}
	plans := make([]*vlanVNIPlan, len(requests))
	for i, r := range requests {
		plan, code, err := planObservedVLANVNI(db, state, r)
		if err != nil {
			statuses[i] = agenterrors.NewErrorStatus(code, err.Error())
			continue
		}
		plans[i] = plan
	}
	config, readErr := runRoutingRead(ctx, routingBGPConfig)
	var parsed error
	if readErr == nil {
		_, parsed = evpnFRRParse(config, db)
	}
	read := &cachedQoSRead{read: qosRedisRead{m}, db: db}
	underlay := map[string]error{}
	probes := make([]error, len(requests))
	for i, v := range plans {
		if v == nil {
			continue
		}
		out := &agent.NetworkResult{ConfigurationVerified: networkSubset(db, v.desired)}
		for key := range v.desired {
			if db[key] != nil {
				out.Exists = true
				break
			}
		}
		out.Observed, _ = json.Marshal(networkTarget(db, v.desired))
		out.PersistenceVerified = out.ConfigurationVerified && m.networkRecordSaved(ctx, db, &networkPlan{Desired: v.desired}, state.Records[v.identity])
		var verified bool
		var observed json.RawMessage
		var err error
		if readErr != nil {
			verified, observed, err = evpnObservation(false, "FRR read failed", nil, readErr)
		} else {
			verified, observed, err = vlanVNIRuntime(ctx, read, db, config, parsed, v, func(ctx context.Context) (map[string]any, error) {
				return evpnForwardingEvidence(ctx, read, db, v.spec)
			})
		}
		out.RuntimeVerified = verified && err == nil
		if err != nil {
			out.Message = "runtime observation failed: " + err.Error()
			probes[i] = err
		}
		if len(observed) != 0 && json.Valid(observed) {
			out.Observed = observed
		} else if len(observed) != 0 {
			// As observeNetwork: evidence that cannot be read verifies
			// nothing.
			out.RuntimeVerified = false
			probes[i] = fmt.Errorf("invalid runtime observation JSON")
		}
		if _, known := underlay[v.source]; !known {
			underlay[v.source] = evpnUnderlay(ctx, db, v.source, "")
		}
		out.Observed = withUnderlay(out.Observed, underlay[v.source])
		results[i] = out
	}
	// Every observation must be of one configuration state.
	if _, again, err := m.vlanChangeSnapshot(ctx); err != nil || again != raw {
		for i, out := range results {
			if out == nil {
				continue
			}
			out.ConfigurationVerified, out.RuntimeVerified, out.PersistenceVerified = false, false, false
			out.Message = "configuration changed or could not be read after runtime observation; retry"
			probes[i] = errors.New(out.Message)
		}
	}
	for i, err := range probes {
		if err != nil {
			statuses[i] = agenterrors.NewErrorStatus(agenterrors.SERVER_ERROR, "runtime observation failed: "+err.Error())
		}
	}
}

// planObservedVLANVNI checks a request to observe one mapping, as
// networkResource does before it observes.
func planObservedVLANVNI(db vlanChangeDB, state *networkJournalState, r *agent.NetworkRequest) (*vlanVNIPlan, uint32, error) {
	if err := agent.ValidateNetworkRequest(r, false); err != nil {
		return nil, agenterrors.BAD_REQUEST, err
	}
	if r.Kind != networkKindVLANVNI {
		return nil, agenterrors.BAD_REQUEST, fmt.Errorf("kind %s is not observed with the VLANVNI entries", r.Kind)
	}
	identity, err := networkIdentity(r)
	if err != nil {
		return nil, agenterrors.BAD_REQUEST, err
	}
	if record := state.Records[identity]; record != nil && (record.OwnerID != r.OwnerID || record.Kind != r.Kind) {
		return nil, agenterrors.ALREADY_EXISTS, fmt.Errorf("network identity owned by a different UID or kind; ownership cannot transfer")
	}
	v, err := planVLANVNI(db, r)
	if err != nil {
		return nil, agenterrors.BAD_REQUEST, err
	}
	if v.identity != identity {
		return nil, agenterrors.SERVER_ERROR, fmt.Errorf("invalid network plan identity")
	}
	if err := validateNetworkFields(r.Kind, v.desired); err != nil {
		return nil, agenterrors.SERVER_ERROR, err
	}
	return v, 0, nil
}

// evpnForwardingEvidence is evpnForwardingObservation of one mapping from a
// given CONFIG_DB snapshot and reader.
func evpnForwardingEvidence(ctx context.Context, read qosRead, db vlanChangeDB, ref evpnMapSpec) (map[string]any, error) {
	entries := []map[string]any{}
	imet := []map[string]any{}
	fdb := fmt.Sprintf("VXLAN_FDB_TABLE:Vlan%d:", ref.VLANID)
	keys, err := read.keys(ctx, "APPL_DB", fdb+"*")
	if err != nil {
		return nil, err
	}
	if len(keys) > 256 {
		return nil, fmt.Errorf("EVPN FDB observation exceeds bounded sample")
	}
	for _, key := range keys {
		row, err := read.hash(ctx, "APPL_DB", key)
		if err != nil {
			return nil, err
		}
		mac := strings.TrimPrefix(key, fdb)
		ok, err := evpnRemoteFDBASIC(ctx, read, ref.Tunnel, db["VXLAN_TUNNEL|"+ref.Tunnel]["src_ip"], ref.VLANID, ref.VNI, mac, row["remote_vtep"])
		if err != nil {
			return nil, err
		}
		entries = append(entries, map[string]any{"mac": mac, "vlanID": ref.VLANID, "vni": ref.VNI, "remoteVTEP": row["remote_vtep"], "hardwareCorrelated": ok})
	}
	remote := fmt.Sprintf("VXLAN_REMOTE_VNI_TABLE:Vlan%d:", ref.VLANID)
	keys, err = read.keys(ctx, "APPL_DB", remote+"*")
	if err != nil {
		return nil, err
	}
	if len(keys) > 256 {
		return nil, fmt.Errorf("EVPN replication observation exceeds bounded sample")
	}
	for _, key := range keys {
		row, err := read.hash(ctx, "APPL_DB", key)
		if err != nil {
			return nil, err
		}
		if row["vni"] == fmt.Sprint(ref.VNI) {
			imet = append(imet, map[string]any{"vni": ref.VNI, "remoteVTEP": strings.TrimPrefix(key, remote), "source": "APPL_DB"})
		}
	}
	return map[string]any{"remoteFDB": entries, "replication": imet, "forwardingTested": false}, nil
}

// cachedQoSRead reads each row and key pattern once. One observation of
// many mappings looks at the same tunnel, mapper and VIDTORID rows for each
// of them; read once, the observation is also of one state.
type cachedQoSRead struct {
	read   qosRead
	db     vlanChangeDB
	hashes map[string]map[string]string
	keyset map[string][]string
}

func (c *cachedQoSRead) hash(ctx context.Context, db, key string) (map[string]string, error) {
	id := db + "\x00" + key
	if row, ok := c.hashes[id]; ok {
		return row, nil
	}
	row, err := c.read.hash(ctx, db, key)
	if err != nil {
		return nil, err
	}
	if c.hashes == nil {
		c.hashes = map[string]map[string]string{}
	}
	c.hashes[id] = row
	return row, nil
}

func (c *cachedQoSRead) keys(ctx context.Context, db, pattern string) ([]string, error) {
	id := db + "\x00" + pattern
	if keys, ok := c.keyset[id]; ok {
		return keys, nil
	}
	keys, err := c.read.keys(ctx, db, pattern)
	if err != nil {
		return nil, err
	}
	if c.keyset == nil {
		c.keyset = map[string][]string{}
	}
	c.keyset[id] = keys
	return keys, nil
}

func (c *cachedQoSRead) configSnapshot(context.Context) (vlanChangeDB, error) { return c.db, nil }
