// SPDX-License-Identifier: Apache-2.0

package sonic

import (
	"context"
	"fmt"
	"maps"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"time"

	agenterrors "github.com/kubermatic-labs/sonic-operator/internal/agent/errors"
	agent "github.com/kubermatic-labs/sonic-operator/internal/agent/types"
)

var _ agent.PortBreakoutAgent = (*SonicAgent)(nil)

func (m *SonicAgent) breakoutCapability(ctx context.Context, port string, db vlanChangeDB) (*breakoutPlatform, error) {
	resolve := m.resolveBreakout
	if resolve == nil {
		resolve = m.nativeBreakoutPlatform
	}
	p, err := resolve(ctx, port, db["DEVICE_METADATA|localhost"])
	if err != nil {
		return nil, err
	}
	if err := validateBreakoutPlatform(p); err != nil {
		return nil, err
	}
	if p.Port != port {
		return nil, fmt.Errorf("resolver returned a different parent")
	}
	return p, nil
}

func (m *SonicAgent) GetPortBreakout(ctx context.Context, port string) (*agent.PortBreakout, *agent.Status) {
	if _, valid := ethernetNumber(port); !valid {
		return nil, agenterrors.NewErrorStatus(agenterrors.BAD_REQUEST, "canonical Ethernet parent required")
	}
	if err := m.breakoutHostPrograms(); err != nil {
		return nil, agenterrors.NewErrorStatus(agenterrors.BAD_REQUEST, err.Error())
	}
	m.configMutex.Lock()
	defer m.configMutex.Unlock()
	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	// Same cross-process order as all writers. No file creation on observation.
	if m.journalDir != "" {
		j, err := m.lockVLANAuthorityJournal(ctx)
		if err != nil {
			return nil, agenterrors.NewErrorStatus(agenterrors.SERVER_ERROR, err.Error())
		}
		defer j.close()
	}
	var r *breakoutRecord
	if m.breakoutJournalDir != "" {
		j, err := m.lockBreakoutJournal(ctx)
		if err != nil {
			return nil, agenterrors.NewErrorStatus(agenterrors.SERVER_ERROR, err.Error())
		}
		defer j.close()
		r, err = loadBreakoutRecord(j)
		if err != nil {
			return nil, agenterrors.NewErrorStatus(agenterrors.SERVER_ERROR, err.Error())
		}
	}
	db, _, err := m.readBreakoutDB(ctx)
	if err != nil {
		return nil, agenterrors.NewErrorStatus(agenterrors.SERVER_ERROR, err.Error())
	}
	p, err := m.breakoutCapability(ctx, port, db)
	if err != nil {
		return nil, agenterrors.NewErrorStatus(agenterrors.BAD_REQUEST, err.Error())
	}
	out := breakoutResult(db, p, r)
	if pending := breakoutRollbackPending(r, port); pending != "" {
		// An unconfirmed transition is reported as such, whatever the
		// layout looks like meanwhile.
		defer func() {
			if out.Message != "" && !strings.HasPrefix(out.Message, "pending breakout blocks") {
				pending += "; observed: " + out.Message
			}
			out.Message = pending
		}()
	}
	if err := breakoutConfigMatches(db, p, out.Mode); err != nil {
		out.Message = err.Error()
		return out, nil
	}
	runtimeErr := m.checkBreakoutRuntime(ctx, p, breakoutTarget(db, p))
	latest, _, err := m.readBreakoutDB(ctx)
	if err != nil || vlanAuthorityHash(latest) != vlanAuthorityHash(db) {
		out.Message = "CONFIG_DB changed during runtime observation; retry"
		return out, nil
	}
	out.ConfigurationVerified = true
	if runtimeErr != nil {
		out.Message = runtimeErr.Error()
		return out, nil
	}
	out.RuntimeVerified = true
	out.PersistenceVerified = r != nil && !r.Pending && r.Request.Port == port && reflect.DeepEqual(r.Platform, *p) && reflect.DeepEqual(r.After, breakoutTarget(db, p)) && r.UnrelatedHash == breakoutUnrelatedHash(db, p)
	if out.PersistenceVerified {
		out.PersistenceVerified = m.breakoutPersisted(p, r.After)
		latest, _, err := m.readBreakoutDB(ctx)
		if err != nil || vlanAuthorityHash(latest) != vlanAuthorityHash(db) {
			out.ConfigurationVerified, out.RuntimeVerified, out.PersistenceVerified = false, false, false
			out.Message = "CONFIG_DB changed during persistence observation; retry"
			return out, nil
		}
	}
	if out.Pending {
		out.Message = "pending breakout blocks configuration writes; reconcile the recorded request or inspect manually"
	} else if r != nil && r.Failure != nil && r.Request.Port == port {
		out.Message = fmt.Sprintf("the breakout of %s to %s was rolled back: %s", port, r.Request.Mode, r.Failure.Reason)
	}
	return out, nil
}

// breakoutRollbackPending describes a pending, unconfirmed transition of
// port in r, which only a rollback resolves; "" otherwise.
func breakoutRollbackPending(r *breakoutRecord, port string) string {
	if r == nil || !r.Pending || r.Version < breakoutRecordVersion || r.Phase == breakoutPhaseConfirmed || r.Request.Port != port {
		return ""
	}
	reason := "the agent stopped before the transition was confirmed"
	if r.Failure != nil {
		reason = r.Failure.Reason
	}
	if r.RollbackError != "" {
		return fmt.Sprintf("unconfirmed breakout of %s to %s, rollback incomplete: %s (the breakout failed: %s); the agent retries the rollback; other writes stay frozen until it finishes", port, r.Request.Mode, r.RollbackError, reason)
	}
	return fmt.Sprintf("unconfirmed breakout of %s to %s, rollback pending: %s; other writes stay frozen until it finishes", port, r.Request.Mode, reason)
}

// ReconcilePortBreakout brings the parent port of request to its mode. A
// transition runs the transaction sequence of the agent: freeze (the config
// mutex, the VLAN, breakout and network journal locks, the transaction
// engine's write guard), snapshot (the PORT and BREAKOUT_CFG entries and the
// per-port defaults of every name the parent can produce, and a fingerprint
// of everything else), journal (fsynced, before any write), apply (the
// upstream order, breakout_apply.go), verify (CONFIG_DB, APPL_DB, STATE_DB,
// kernel), confirm (journaled; from here on the transition is finished, not
// rolled back), persist (config save) and report. A failure before
// confirmation, within the request or after an agent restart, rolls the
// previous layout back in the same safe order; the request is then latched
// as failed until it changes.
//
//nolint:gocyclo // Existing safety-check sequence; split only with dedicated tests.
func (m *SonicAgent) ReconcilePortBreakout(ctx context.Context, request *agent.PortBreakoutRequest) (*agent.PortBreakout, *agent.Status) {
	if err := validateBreakoutRequest(request); err != nil {
		return nil, agenterrors.NewErrorStatus(agenterrors.BAD_REQUEST, err.Error())
	}
	if err := m.breakoutHostPrograms(); err != nil {
		return nil, agenterrors.NewErrorStatus(agenterrors.BAD_REQUEST, err.Error())
	}
	r := *request
	m.configMutex.Lock()
	defer m.configMutex.Unlock()
	// A rollback restores the dirty flag of before the transition, so that
	// an earlier failed save stays reported. The record journals it: a
	// rollback that needs another attempt finds the flag the failed one set.
	wasDirty := m.configDirty
	ctx, cancel := context.WithTimeout(ctx, 180*time.Second)
	defer cancel()
	var vlanRecords map[uint32]*vlanAuthorityRecord
	if m.journalDir != "" {
		j, err := m.lockVLANAuthorityJournal(ctx)
		if err != nil {
			return nil, agenterrors.NewErrorStatus(agenterrors.SERVER_ERROR, err.Error())
		}
		defer j.close()
		if err := j.checkPending(0); err != nil {
			return nil, agenterrors.NewErrorStatus(agenterrors.ALREADY_EXISTS, err.Error())
		}
		if vlanRecords, err = loadVLANAuthorityRecords(j); err != nil {
			return nil, agenterrors.NewErrorStatus(agenterrors.SERVER_ERROR, err.Error())
		}
	}
	j, err := m.lockBreakoutJournal(ctx)
	if err != nil {
		return nil, agenterrors.NewErrorStatus(agenterrors.SERVER_ERROR, err.Error())
	}
	defer j.close()
	record, err := loadBreakoutRecord(j)
	if err != nil {
		return nil, agenterrors.NewErrorStatus(agenterrors.SERVER_ERROR, err.Error())
	}
	if record != nil && record.Pending {
		ctx = context.WithValue(ctx, artifactRecoveryKey{}, true)
	}
	networkState, networkUnlock, err := m.guardNetworkWriteState(ctx)
	if err != nil {
		return nil, agenterrors.NewErrorStatus(agenterrors.ALREADY_EXISTS, err.Error())
	}
	defer networkUnlock()
	owners := breakoutOwners(networkState, vlanRecords)
	if record != nil && record.Pending && record.Version >= breakoutRecordVersion && record.Phase != breakoutPhaseConfirmed {
		// Interrupted before confirmation (agent restart, lost request):
		// roll the previous layout back, whatever is requested now.
		reason := "the agent stopped before the transition was confirmed"
		if record.Failure != nil {
			reason = record.Failure.Reason
		}
		return m.reportRollback(ctx, j, record, reason, wasDirty)
	}
	db, raw, err := m.readBreakoutDB(ctx)
	if err != nil {
		return nil, agenterrors.NewErrorStatus(agenterrors.SERVER_ERROR, err.Error())
	}
	p, err := m.breakoutCapability(ctx, r.Port, db)
	if err != nil {
		return nil, agenterrors.NewErrorStatus(agenterrors.BAD_REQUEST, err.Error())
	}
	fail := func(message string) (*agent.PortBreakout, *agent.Status) {
		out := breakoutResult(db, p, record)
		out.Message = message
		return out, agenterrors.NewErrorStatus(agenterrors.SERVER_ERROR, message)
	}
	if record != nil && record.Pending {
		if record.Request != r || !reflect.DeepEqual(record.Platform, *p) {
			return fail("another request/platform has pending breakout; recover the exact recorded request first")
		}
		return m.finishBreakout(ctx, j, record, networkState, owners, db, raw)
	}
	if p.Modes[r.Mode] == nil {
		return fail("requested mode is not an exact platform capability")
	}
	currentMode := db["BREAKOUT_CFG|"+p.Port]["brkout_mode"]
	if err := breakoutConfigMatches(db, p, currentMode); err != nil {
		return fail("current breakout configuration is not exact: " + err.Error())
	}
	before := breakoutTarget(db, p)
	native, after := before, before
	transition := currentMode != r.Mode
	if r.AdoptOnly && transition {
		return fail("adoption requires the existing exact requested layout; native transition forbidden")
	}
	if transition && record != nil && record.Failure != nil && record.Failure.Request == (breakoutFailedRequest{Port: r.Port, Mode: r.Mode, ChildAdminState: r.ChildAdminState}) {
		return fail(fmt.Sprintf("the breakout of %s to %s was rolled back (%s); it is not attempted again until the request changes", r.Port, r.Mode, record.Failure.Reason))
	}
	var defaults *breakoutDefaults
	var oids map[string]string
	if transition {
		if err := breakoutNetworkDependencies(p, networkState); err != nil {
			return fail(err.Error())
		}
		if defaults, err = breakoutDependencies(db, p, currentMode, r.Mode, owners); err != nil {
			return fail(err.Error())
		}
		native, after, err = breakoutTargets(db, p, r)
		if err != nil {
			return fail(err.Error())
		}
		oldNames := slices.Sorted(maps.Keys(p.Modes[currentMode]))
		// The OIDs go into the journal before the first write, so that a
		// rollback after a crash still waits for ASIC_DB. Every port to
		// delete needs one.
		if oids, err = m.breakoutRequireOIDs(ctx, oldNames); err != nil {
			return fail(fmt.Sprintf("breakout of %s waits: %v; nothing was changed; retry", r.Port, err))
		}
		users, err := m.breakoutRuntimeUsers(ctx, oldNames, oids)
		if err != nil {
			return fail("cannot read what orchagent holds on the ports: " + err.Error())
		}
		if len(users) > 0 {
			return fail(fmt.Sprintf("breakout of %s waits: orchagent still holds %s, so it would not remove the ports; nothing was changed; retry once they are gone", r.Port, strings.Join(users, ", ")))
		}
	}
	// Verify the old runtime before deleting anything. First adoption still
	// journals and saves, without resetting existing interface admin state.
	if err := m.checkBreakoutRuntime(ctx, p, before); err != nil {
		return fail("current runtime is not verified: " + err.Error())
	}
	if !transition && record != nil && !record.Pending && record.NativeSucceeded &&
		record.Request == r && reflect.DeepEqual(record.Platform, *p) &&
		reflect.DeepEqual(record.After, before) && record.UnrelatedHash == breakoutUnrelatedHash(db, p) &&
		m.breakoutPersisted(p, record.After) {
		// Saved/native probes may take time. Revalidate the full live snapshot
		// and platform before returning the existing durable confirmation.
		latest, _, err := m.readBreakoutDB(ctx)
		if err != nil || vlanAuthorityHash(latest) != vlanAuthorityHash(db) {
			return fail("CONFIG_DB changed during confirmed breakout verification; retry")
		}
		latestPlatform, err := m.breakoutCapability(ctx, r.Port, latest)
		if err != nil || !reflect.DeepEqual(latestPlatform, p) || ctx.Err() != nil {
			return fail("platform changed or request canceled during confirmed breakout verification; retry")
		}
		out := breakoutResult(latest, p, record)
		out.ConfigurationVerified, out.RuntimeVerified, out.PersistenceVerified = true, true, true
		return out, nil
	}
	phase := breakoutPhaseConfirmed
	if transition {
		phase = breakoutPhaseApplying
	}
	defaultsBefore := breakoutDefaultScope(db, p)
	record = &breakoutRecord{Version: breakoutRecordVersion, Request: r, Platform: *p, Before: before, Native: native, After: after, UnrelatedHash: breakoutUnrelatedHash(db, p), Pending: true, NativeSucceeded: !transition, Phase: phase, Defaults: defaults, DefaultsBefore: defaultsBefore}
	if transition {
		// Only a transition journals it, so that an adoption-only record
		// stays readable by older agents.
		dirtyBefore := wasDirty
		record.WasDirty = &dirtyBefore
	}
	if len(oids) > 0 {
		record.OIDs = oids
	}
	if err := storeBreakoutRecord(j, record); err != nil {
		return fail("breakout intent durability uncertain; inspect/recover before retry: " + err.Error())
	}
	// Recheck the complete pre-state and platform immediately before the apply.
	latest, _, err := m.readBreakoutDB(ctx)
	if err != nil || vlanAuthorityHash(latest) != vlanAuthorityHash(db) {
		return m.reportRollback(ctx, j, record, "CONFIG_DB changed before the apply", wasDirty)
	}
	latestPlatform, err := m.breakoutCapability(ctx, r.Port, latest)
	if err != nil || !reflect.DeepEqual(latestPlatform, p) {
		return m.reportRollback(ctx, j, record, "the platform changed before the apply", wasDirty)
	}
	if transition {
		m.configDirty = true
		if err := m.applyBreakout(ctx, record); err != nil {
			return m.reportRollback(ctx, j, record, "apply failed: "+err.Error(), wasDirty)
		}
		if err := m.verifyBreakoutApplied(ctx, record, record.After, r.Mode, breakoutDefaultsAfter(defaultsBefore, defaults)); err != nil {
			return m.reportRollback(ctx, j, record, "verification failed: "+err.Error(), wasDirty)
		}
		// Confirm: from here on a failure is finished (persisted), never
		// rolled back.
		record.Phase = breakoutPhaseConfirmed
		record.NativeSucceeded = true
		if err := storeBreakoutRecord(j, record); err != nil {
			return m.reportRollback(ctx, j, record, "the confirmation was not stored: "+err.Error(), wasDirty)
		}
	}
	db, raw, err = m.readBreakoutDB(ctx)
	if err != nil {
		return fail("post-apply observation failed; breakout pending")
	}
	return m.finishBreakout(ctx, j, record, networkState, owners, db, raw)
}

// reportRollback rolls record back and reports the outcome.
func (m *SonicAgent) reportRollback(ctx context.Context, j *vlanAuthorityJournal, record *breakoutRecord, reason string, wasDirty bool) (*agent.PortBreakout, *agent.Status) {
	p := &record.Platform
	err := m.rollbackBreakout(ctx, j, record, reason, wasDirty)
	db, _, readErr := m.readBreakoutDB(context.WithoutCancel(ctx))
	if readErr != nil {
		db = vlanChangeDB{}
	}
	out := breakoutResult(db, p, record)
	if err != nil {
		out.Message = fmt.Sprintf("the breakout of %s to %s failed (%s) and its rollback is incomplete: %v; the agent retries the rollback in the background and on the next breakout request; other writes stay frozen until it finishes", p.Port, record.Request.Mode, reason, err)
	} else {
		out.Message = fmt.Sprintf("the breakout of %s to %s was rolled back: %s; the previous layout %s is restored and verified; nothing was saved; the request is not attempted again until it changes", p.Port, record.Request.Mode, reason, breakoutMode(record.Before, p))
	}
	return out, agenterrors.NewErrorStatus(agenterrors.SERVER_ERROR, out.Message)
}

// loadVLANAuthorityRecords returns every record of the VLAN authority journal.
func loadVLANAuthorityRecords(j *vlanAuthorityJournal) (map[uint32]*vlanAuthorityRecord, error) {
	d, err := j.root.Open(".")
	if err != nil {
		return nil, err
	}
	defer func() { _ = d.Close() }()
	files, err := d.ReadDir(-1)
	if err != nil {
		return nil, err
	}
	out := map[uint32]*vlanAuthorityRecord{}
	for _, f := range files {
		name, ok := strings.CutPrefix(f.Name(), "vlan-")
		if !ok || !strings.HasSuffix(name, ".json") {
			continue
		}
		n, err := strconv.ParseUint(strings.TrimSuffix(name, ".json"), 10, 32)
		if err != nil || vlanAuthorityFile(uint32(n)) != f.Name() {
			continue
		}
		r, err := j.load(uint32(n))
		if err != nil {
			return nil, err
		}
		if r != nil {
			out[uint32(n)] = r
		}
	}
	return out, nil
}

// Every caller retains the validated network state under its existing flock.
// Recovery must apply typed ownership checks even after native CLI completion.
//
//nolint:gocyclo // Existing safety-check sequence; split only with dedicated tests.
func (m *SonicAgent) finishBreakout(ctx context.Context, j *vlanAuthorityJournal, r *breakoutRecord, networkState *networkJournalState, owners map[string]string, db vlanChangeDB, raw string) (*agent.PortBreakout, *agent.Status) {
	p := &r.Platform
	runtimeVerified := false
	configurationVerified := false
	fail := func(message string) (*agent.PortBreakout, *agent.Status) {
		out := breakoutResult(db, p, r)
		out.RuntimeVerified = runtimeVerified
		out.ConfigurationVerified = configurationVerified
		out.Message = message
		return out, agenterrors.NewErrorStatus(agenterrors.SERVER_ERROR, message)
	}
	if breakoutUnrelatedHash(db, p) != r.UnrelatedHash {
		return fail("unrelated configuration changed during pending breakout; manual inspection required")
	}
	// Only an exactly recorded no-op can coexist with populated dependencies.
	// A transition remains subject to dependency checks even after its CLI ran.
	if !reflect.DeepEqual(r.Before, r.After) || !reflect.DeepEqual(r.Native, r.After) {
		if err := breakoutNetworkDependencies(p, networkState); err != nil {
			return fail("pending breakout unsafe: " + err.Error())
		}
		if _, err := breakoutDependencies(db, p, r.Request.Mode, r.Request.Mode, owners); err != nil {
			return fail("pending breakout unsafe: " + err.Error())
		}
	}
	target := breakoutTarget(db, p)
	if !reflect.DeepEqual(target, r.After) {
		if r.Version >= breakoutRecordVersion {
			return fail("pending breakout configuration differs from its confirmed target; manual inspection required")
		}
		if !r.NativeSucceeded || !reflect.DeepEqual(target, r.Native) {
			return fail("pending breakout is before, partial or foreign state; native command will not be repeated; manual inspection required")
		}
		if err := breakoutConfigMatches(db, p, r.Request.Mode); err != nil {
			return fail(err.Error())
		}
		m.configDirty = true
		applied, err := m.restoreBreakoutAttributes(ctx, raw, target, r.After)
		if err != nil || !applied {
			return fail("attribute restoration outcome uncertain or CONFIG_DB changed; breakout remains pending")
		}
	}
	// Prove the final exact target in two full snapshots before runtime waiting.
	// Runtime failure must not erase independently established config evidence.
	first, _, err := m.readBreakoutDB(ctx)
	if err != nil || breakoutConfigMatches(first, p, r.Request.Mode) != nil || breakoutUnrelatedHash(first, p) != r.UnrelatedHash || !reflect.DeepEqual(breakoutTarget(first, p), r.After) {
		return fail("configuration not exact after native command/attribute restoration")
	}
	second, _, err := m.readBreakoutDB(ctx)
	if err != nil || vlanAuthorityHash(first) != vlanAuthorityHash(second) {
		return fail("configuration unstable after native command/attribute restoration")
	}
	db = second
	configurationVerified = true
	// One shared convergence budget covers pre-save and post-save verification.
	convergenceCtx, cancel := context.WithTimeout(ctx, breakoutConvergenceTimeout)
	defer cancel()
	if err := m.waitBreakoutRuntime(convergenceCtx, p, r.After, r.UnrelatedHash); err != nil {
		latest, _, readErr := m.readBreakoutDB(ctx)
		configurationVerified = readErr == nil && vlanAuthorityHash(latest) == vlanAuthorityHash(db)
		return fail(err.Error())
	}
	runtimeVerified = true
	db, _, err = m.readBreakoutDB(ctx)
	if err != nil || breakoutUnrelatedHash(db, p) != r.UnrelatedHash || !reflect.DeepEqual(breakoutTarget(db, p), r.After) {
		runtimeVerified = false
		configurationVerified = false
		return fail("CONFIG_DB changed before save; breakout remains pending")
	}
	m.configDirty = true
	if status := m.saveConfigLocked(ctx); status != nil && status.Code != 0 {
		latest, _, readErr := m.readBreakoutDB(ctx)
		configurationVerified = readErr == nil && vlanAuthorityHash(latest) == vlanAuthorityHash(db)
		runtimeVerified = runtimeVerified && configurationVerified
		if readErr == nil {
			db = latest
		}
		return fail("persistence pending; save failed or outcome uncertain")
	}
	if !m.breakoutPersisted(p, r.After) {
		return fail("persistence pending; saved port layout does not match recorded target")
	}
	runtimeVerified = false
	if err := m.waitBreakoutRuntime(convergenceCtx, p, r.After, r.UnrelatedHash); err != nil {
		latest, _, readErr := m.readBreakoutDB(ctx)
		configurationVerified = readErr == nil && vlanAuthorityHash(latest) == vlanAuthorityHash(db)
		return fail("post-save verification failed: " + err.Error())
	}
	runtimeVerified = true
	db, _, err = m.readBreakoutDB(ctx)
	if err != nil || ctx.Err() != nil || breakoutUnrelatedHash(db, p) != r.UnrelatedHash || !reflect.DeepEqual(breakoutTarget(db, p), r.After) {
		runtimeVerified = false
		configurationVerified = false
		return fail("configuration changed during save; breakout remains pending")
	}
	r.Pending = false
	wasDirty := r.WasDirty
	r.WasDirty = nil
	if err := storeBreakoutRecord(j, r); err != nil {
		r.Pending, r.WasDirty = true, wasDirty
		return fail("save acknowledged but journal completion durability uncertain; retry verification")
	}
	m.configDirty = false
	out := breakoutResult(db, p, r)
	out.RuntimeVerified, out.PersistenceVerified = true, true
	out.ConfigurationVerified = true
	return out, nil
}

func (m *SonicAgent) breakoutPersisted(p *breakoutPlatform, target vlanChangeDB) bool {
	saved, err := m.savedPortConfig()
	return err == nil && breakoutConfigMatches(saved, p, target["BREAKOUT_CFG|"+p.Port]["brkout_mode"]) == nil && reflect.DeepEqual(breakoutTarget(saved, p), target)
}

// RecoverBreakout rolls back a breakout transition that was journaled but not
// confirmed when the agent stopped. It runs at agent start, so the previous
// layout returns without waiting for a request: the controller observes the
// port before it sends one, and a half-applied layout is not observable. It
// takes the locks of ReconcilePortBreakout. It reports whether it rolled a
// transition back; an error means the record is still pending (for example
// behind an open SwitchConfig transaction) and the call can be repeated.
func (m *SonicAgent) RecoverBreakout(ctx context.Context) (bool, error) {
	if m.breakoutJournalDir == "" {
		return false, nil
	}
	m.configMutex.Lock()
	defer m.configMutex.Unlock()
	ctx, cancel := context.WithTimeout(ctx, 180*time.Second)
	defer cancel()
	if m.journalDir != "" {
		vj, err := m.lockVLANAuthorityJournal(ctx)
		if err != nil {
			return false, err
		}
		defer vj.close()
		if err := vj.checkPending(0); err != nil {
			return false, err
		}
	}
	j, err := m.lockBreakoutJournal(ctx)
	if err != nil {
		return false, err
	}
	defer j.close()
	record, err := loadBreakoutRecord(j)
	if err != nil {
		return false, err
	}
	if record == nil || !record.Pending || record.Version < breakoutRecordVersion || record.Phase == breakoutPhaseConfirmed {
		return false, nil
	}
	ctx = context.WithValue(ctx, artifactRecoveryKey{}, true)
	_, networkUnlock, err := m.guardNetworkWriteState(ctx)
	if err != nil {
		return false, err
	}
	defer networkUnlock()
	reason := "the agent stopped before the transition was confirmed"
	if record.Failure != nil {
		reason = record.Failure.Reason
	}
	if err := m.rollbackBreakout(ctx, j, record, reason, m.configDirty); err != nil {
		return false, err
	}
	return true, nil
}
