// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"reflect"
	"slices"
	"sort"
	"strings"
	"time"

	api "github.com/kubermatic-labs/sonic-operator/api/v1alpha1"
	switchutil "github.com/kubermatic-labs/sonic-operator/internal/switch_util"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/builder"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	"sigs.k8s.io/controller-runtime/pkg/predicate"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"
)

// switchConfigRevision identifies a SwitchConfig spec. The compiler output is
// deterministic, so the same input always has the same revision.
func switchConfigRevision(spec *api.SwitchConfigSpec) string {
	data, err := json.Marshal(spec)
	if err != nil {
		// A spec that cannot be encoded is never written either.
		return ""
	}
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])[:16]
}

// switchConfigHealthy reports whether the switch applied the SwitchConfig's
// current generation and reports Configured, Running and Persisted for it.
func switchConfigHealthy(sc *api.SwitchConfig) bool {
	if sc.Generation <= 0 || sc.Status.AppliedGeneration != sc.Generation {
		return false
	}
	for _, t := range []string{api.SwitchConfigConditionConfigured, api.SwitchConfigConditionRunning, api.SwitchConfigConditionPersisted} {
		c := meta.FindStatusCondition(sc.Status.Conditions, t)
		if c == nil || c.Status != metav1.ConditionTrue || c.ObservedGeneration != sc.Generation {
			return false
		}
	}
	return true
}

// switchConfigFailed reports whether the switch rolled back the current
// generation.
func switchConfigFailed(sc *api.SwitchConfig) bool {
	return sc.Generation > 0 && sc.Status.FailedGeneration == sc.Generation
}

// switchConfigSent reports whether the manager may have sent the
// SwitchConfig's current generation to the switch, or the switch applied it.
// The push delivery raises attemptedGeneration to a generation only once the
// agent answered a read-only probe, and persists it before the call that may
// change the switch; it never lowers it. A refusal by a switchlet, an agent
// without the SwitchConfig service and a lost response count as sent; no
// connection, no probe answer, an unreadable Switch or a not-transactional
// block do not.
func switchConfigSent(sc *api.SwitchConfig) bool {
	return sc.Generation > 0 && (sc.Status.AttemptedGeneration >= sc.Generation || sc.Status.AppliedGeneration >= sc.Generation)
}

// supersededWritten reports whether the switch's SwitchConfig carries the
// released revision, neither applied nor rolled back, while the compiler
// holds a newer revision for the switch. The compiler does not deliver the
// current generation while it holds a newer one: the delivery stages the
// live source objects, which already carry the newer change.
func supersededWritten(sw *api.Switch, sc *api.SwitchConfig, revision, fabric string) bool {
	p := pendingRevision(sw, fabric)
	return p != "" && p != revision && sw.Status.SwitchConfigRevision == revision &&
		sc != nil && switchConfigRevision(&sc.Spec) == revision && !switchConfigHealthy(sc) && !switchConfigFailed(sc)
}

// pendingRevision is the revision the compiler holds for a switch of this
// fabric, or "".
func pendingRevision(sw *api.Switch, fabric string) string {
	if p := sw.Status.PendingSwitchConfig; p != nil && p.Fabric == fabric {
		return p.Revision
	}
	return ""
}

type memberState int

const (
	memberWaiting memberState = iota
	memberDone
	memberFailed
	memberSuperseded
)

// releaseState evaluates one released switch. The compiler writes the
// SwitchConfig before it records the revision on the Switch, and the cache
// of each object only moves forward, so a revision recorded on the Switch
// whose SwitchConfig is not yet in the cache is waited for, never mistaken
// for a superseded one.
func releaseState(sw *api.Switch, sc *api.SwitchConfig, revision, fabric string) memberState {
	switch {
	case sw.Status.SwitchConfigRevision == revision:
		if sc == nil || switchConfigRevision(&sc.Spec) != revision {
			return memberWaiting
		}
		if switchConfigFailed(sc) {
			return memberFailed
		}
		if switchConfigHealthy(sc) {
			return memberDone
		}
		return memberWaiting
	case pendingRevision(sw, fabric) == revision:
		return memberWaiting
	default:
		return memberSuperseded
	}
}

// maxStalledListed is the most switches status.rollout.stalled lists (its
// MaxItems), so that the status write never fails on a large fabric.
const maxStalledListed = 500

// maxBatchListed is the most releases status.rollout.batch lists (its
// MaxItems). A release never picks more than batchSize, which is at most
// this; only switches that join the batch (see joinOutOfOrderApplies) could
// take it further, and those that do not fit are listed as stalled instead.
const maxBatchListed = 500

// maxFailedListed is the most failures status.rollout.failed lists (its
// MaxItems). The failures that do not fit are counted in failedNotListed,
// and failedNotListedDigest identifies them (see recordFailures).
const maxFailedListed = 500

// failedDigest is a digest of a set of failures, "" for none. It does not
// depend on the order of the list.
func failedDigest(list []api.FabricRolloutRelease) string {
	if len(list) == 0 {
		return ""
	}
	keys := make([]string, 0, len(list))
	for _, r := range list {
		keys = append(keys, r.Switch+"\x00"+r.Revision)
	}
	sort.Strings(keys)
	sum := sha256.Sum256([]byte(strings.Join(keys, "\n")))
	return hex.EncodeToString(sum[:])
}

// failure is the entry of status.rollout.failed for a release: only the
// switch and the revision identify a failure.
func failure(r api.FabricRolloutRelease) api.FabricRolloutRelease {
	return api.FabricRolloutRelease{Switch: r.Switch, Revision: r.Revision}
}

// rolloutInput is everything one rollout step reads.
type rolloutInput struct {
	fabric  string
	spec    *api.FabricRollout
	members map[string]*api.Switch
	configs map[string]*api.SwitchConfig
	peers   map[string][]string
	// inputs is the digest of each member's current compile inputs (see
	// compileInputs). A member whose Switch records another digest has not
	// been compiled against its current inputs yet.
	inputs map[string]string
	now    time.Time
	// push is set when the manager's compiler delivers each SwitchConfig
	// itself, so only that delivery reports a generation as applied. See
	// pushes for a switchlet switch.
	push bool
}

// pushes reports whether the manager delivers the switch's SwitchConfig
// itself. A switchlet switch watches its SwitchConfig: writing a generation
// delivers it, and the switchlet applies it whatever the compiler holds, so
// it is never "written but not sent", and a superseded revision still
// converges.
func (in *rolloutInput) pushes(sw *api.Switch) bool {
	return in.push && !switchutil.DeliveredBySwitchlet(sw)
}

func (in *rolloutInput) batchSize() int {
	if in.spec.BatchSize < 1 {
		return 1
	}
	return int(in.spec.BatchSize)
}

func (in *rolloutInput) pauseOnFailure() bool {
	return in.spec.PauseOnFailure == nil || *in.spec.PauseOnFailure
}

func (in *rolloutInput) deadline() time.Duration {
	if in.spec.ProgressDeadlineSeconds < 1 {
		return 10 * time.Minute
	}
	return time.Duration(in.spec.ProgressDeadlineSeconds) * time.Second
}

func (in *rolloutInput) settle() time.Duration {
	if in.spec.SettleSeconds == nil {
		return 10 * time.Second
	}
	return time.Duration(max(*in.spec.SettleSeconds, 0)) * time.Second
}

func containsRelease(list []api.FabricRolloutRelease, sw, revision string) bool {
	return slices.ContainsFunc(list, func(r api.FabricRolloutRelease) bool { return r.Switch == sw && r.Revision == revision })
}

// pushedSinceRelease reports whether the switch of release r was delivered
// by push from the release until now, so that a generation the manager
// never sent (see switchConfigSent) was applied by nobody. A switchlet
// applies whatever its SwitchConfig carries and reports it only once it
// confirmed it, so the generation may be applying when spec.configDelivery
// asks for Switchlet now, asked for it at the release, or asked for it at
// any rollout step since (r.Switchlet records the last two, see
// evaluateBatch). The spec is read without the manager flag
// --enable-switchlet-delivery: the flag changes what the manager does, not
// what runs on the switch, and a restart that toggles it changes no
// generation. A change of the spec that no rollout step observed (to
// Switchlet and back between two steps) is not seen; other spec changes,
// such as spec.management.host, do not matter.
func (in *rolloutInput) pushedSinceRelease(sw *api.Switch, r api.FabricRolloutRelease) bool {
	return in.pushes(sw) && !sw.UsesSwitchlet() && !r.Switchlet
}

// refusesPush reports whether the last delivery round the manager recorded
// on the SwitchConfig, of any generation, found the switch's agent running
// as switchlet (reason SwitchletRefusesPush). Such an agent watches its
// SwitchConfig and applies whatever it carries, whatever spec.configDelivery
// says, so a generation the manager never sent may be applying. An older
// generation's refusal counts as well: the conditions keep it until the next
// round, and a generation written since may not have been tried yet.
func refusesPush(sc *api.SwitchConfig) bool {
	if sc == nil {
		return false
	}
	for _, t := range []string{api.SwitchConfigConditionConfigured, api.SwitchConfigConditionRunning, api.SwitchConfigConditionPersisted} {
		if c := meta.FindStatusCondition(sc.Status.Conditions, t); c != nil && c.Reason == networkReasonSwitchletRefusesPush {
			return true
		}
	}
	return false
}

// switchletApplies reports whether a switchlet may apply whatever the
// switch's SwitchConfig carries: the manager delivers it by switchlet, or
// its agent runs as switchlet although spec.configDelivery says Push (see
// refusesPush).
func (in *rolloutInput) switchletApplies(sw *api.Switch, sc *api.SwitchConfig) bool {
	return switchutil.DeliveredBySwitchlet(sw) || refusesPush(sc)
}

// unsentPushGeneration reports whether the manager delivers the switch's
// SwitchConfig by push (push is --deliver-switchconfig) and never sent its
// written generation (other than the first). The compiler holds such a
// generation like a change unless the rollout releases it or lists the
// switch as stalled (see rolloutDecision), and the rollout decides with the
// same predicate whether listing a switch as stalled would make the compiler
// send it (see idleUnsent): one predicate, so that the two cannot disagree.
// A refusal recorded for an earlier round (see refusesPush) does not change
// it: the compiler sends such a generation once it is no longer held.
func unsentPushGeneration(push bool, sw *api.Switch, sc *api.SwitchConfig) bool {
	return push && sw != nil && sc != nil && !switchutil.DeliveredBySwitchlet(sw) && sc.Generation > 1 && !switchConfigSent(sc)
}

// idleUnsent reports whether the manager's push delivery never sent the
// switch's written generation (see unsentPushGeneration): listed as stalled,
// the switch would be sent it by the compiler, outside any batch. Its agent
// may still run as switchlet and apply it on its own (spec.configDelivery
// Switchlet without --enable-switchlet-delivery, or reason
// SwitchletRefusesPush recorded): holding the generation does not stop that,
// but sending it would make a push agent apply it, so the rollout neither
// lists such a switch next to a changing group member nor lets the compiler
// send it; joinOutOfOrderApplies reports a switchlet that applies it.
func (in *rolloutInput) idleUnsent(name string) bool {
	return unsentPushGeneration(in.push, in.members[name], in.configs[name])
}

// mayBeApplying reports whether the switch may be changing now: its
// SwitchConfig neither applied nor rolled back its current generation, and a
// switchlet applies it (see switchletApplies) or the manager may have sent
// it (attemptedGeneration, raised just before the first mutating call). A
// switch the manager could not reach never had its attemptedGeneration
// raised, so it is not changing.
func (in *rolloutInput) mayBeApplying(name string) bool {
	sw, sc := in.members[name], in.configs[name]
	if sw == nil || sc == nil || sc.Generation <= 0 || switchConfigHealthy(sc) || switchConfigFailed(sc) {
		return false
	}
	return in.switchletApplies(sw, sc) || switchConfigSent(sc)
}

func releaseNames(list []api.FabricRolloutRelease) []string {
	names := make([]string, 0, len(list))
	for _, r := range list {
		names = append(names, r.Switch)
	}
	return names
}

// reasonDeliveryChanged is api.FabricRolloutReasonDeliveryChanged, the
// earlier name of FabricRolloutReasonOutOfOrderApply (deprecated there). A
// status a previous manager paused with it stays paused until an operator
// resumes.
const reasonDeliveryChanged = "DeliveryChanged"

func stickyPause(st *api.FabricRolloutStatus) bool {
	return st.Phase == api.FabricRolloutPaused && (st.Reason == api.FabricRolloutReasonFailed ||
		st.Reason == api.FabricRolloutReasonDeadlineExceeded || st.Reason == api.FabricRolloutReasonSuperseded ||
		st.Reason == api.FabricRolloutReasonOutOfOrderApply || st.Reason == reasonDeliveryChanged)
}

// addStalled lists a switch as stalled if the list has room.
func addStalled(st *api.FabricRolloutStatus, name string) bool {
	if slices.Contains(st.Stalled, name) {
		return true
	}
	if len(st.Stalled) >= maxStalledListed {
		return false
	}
	st.Stalled = append(st.Stalled, name)
	return true
}

// addStalledFirst lists switches of the batch as stalled, making room by
// dropping the oldest entries if needed: the batch is never larger than
// the list, and a switch that is dropped and still unconverged is counted
// in stalledNotListed.
func addStalledFirst(st *api.FabricRolloutStatus, names ...string) {
	for _, n := range names {
		if slices.Contains(st.Stalled, n) {
			continue
		}
		if len(st.Stalled) >= maxStalledListed {
			st.Stalled = slices.Delete(st.Stalled, 0, len(st.Stalled)-maxStalledListed+1)
		}
		st.Stalled = append(st.Stalled, n)
	}
}

// addFailed records a failure if the list has room.
func addFailed(st *api.FabricRolloutStatus, r api.FabricRolloutRelease) bool {
	r = failure(r)
	if slices.Contains(st.Failed, r) {
		return true
	}
	if len(st.Failed) >= maxFailedListed {
		return false
	}
	st.Failed = append(st.Failed, r)
	return true
}

func inBatch(st *api.FabricRolloutStatus, name string) bool {
	return slices.ContainsFunc(st.Batch, func(r api.FabricRolloutRelease) bool { return r.Switch == name })
}

// unconverged reports whether the switch's SwitchConfig carries the revision
// recorded on the Switch and neither applied it nor rolled it back.
func (in *rolloutInput) unconverged(name string) bool {
	sw, sc := in.members[name], in.configs[name]
	return sw != nil && sc != nil && sw.Status.SwitchConfigRevision != "" && switchConfigRevision(&sc.Spec) == sw.Status.SwitchConfigRevision &&
		!switchConfigHealthy(sc) && !switchConfigFailed(sc)
}

// unsettled says why a member must not be the reason another switch is
// considered safe to update: it is listed as stalled, or its current
// SwitchConfig has not applied or was rolled back. It returns "" for a
// member whose SwitchConfig is healthy, and for a switch outside the fabric
// or without a SwitchConfig.
func (in *rolloutInput) unsettled(st *api.FabricRolloutStatus, name string) string {
	sc := in.configs[name]
	if in.members[name] == nil || sc == nil {
		return ""
	}
	switch {
	case switchConfigFailed(sc):
		return "rolled back its revision"
	case slices.Contains(st.Stalled, name):
		return "is stalled"
	case inBatch(st, name):
		return "is in the current batch"
	case !switchConfigHealthy(sc):
		return "has not applied its revision"
	}
	return ""
}

// compiled reports whether the compiler compiled the switch against its
// current inputs.
func (in *rolloutInput) compiled(name string) bool {
	sw := in.members[name]
	return sw != nil && sw.Status.SwitchConfigInputs != "" && sw.Status.SwitchConfigInputs == in.inputs[name]
}

// notCompiled names the members up to stage last (all members when last is
// negative) that the compiler has not compiled against their current
// inputs, with the reason the compiler reported, if any.
func (in *rolloutInput) notCompiled(names []string, stages []labels.Selector, last int) []string {
	var out []string
	for _, name := range names {
		if in.compiled(name) || (last >= 0 && in.stageOf(name, stages) > last) {
			continue
		}
		if c := meta.FindStatusCondition(in.members[name].Status.Conditions, ConditionCompiled); c != nil && c.Status == metav1.ConditionFalse {
			name = fmt.Sprintf("%s (Compiled=False: %s)", name, c.Reason)
		}
		out = append(out, name)
	}
	return out
}

func (in *rolloutInput) stageOf(name string, stages []labels.Selector) int {
	set := labels.Set(in.members[name].Labels)
	for i, sel := range stages {
		if sel.Matches(set) {
			return i
		}
	}
	return len(stages)
}

// newestPending returns when the newest pending revision of the fabric was
// first held.
func (in *rolloutInput) newestPending() time.Time {
	var newest time.Time
	for _, sw := range in.members {
		if p := sw.Status.PendingSwitchConfig; p != nil && p.Fabric == in.fabric && p.Since.After(newest) {
			newest = p.Since.Time
		}
	}
	return newest
}

// rolloutWait is why no batch is released although switches wait for one.
type rolloutWait struct {
	phase   api.FabricRolloutPhase
	reason  string
	message string
}

// stepRollout advances a rollout by one step. It is a function of the
// previous status and the API objects only, so a restarted manager
// continues where the previous one stopped. It returns the new status and
// when the step must run again even without an event.
func stepRollout(in rolloutInput, prev *api.FabricRolloutStatus) (*api.FabricRolloutStatus, time.Duration) {
	st := &api.FabricRolloutStatus{}
	if prev != nil {
		st = prev.DeepCopy()
	}
	names := make([]string, 0, len(in.members))
	for name := range in.members {
		names = append(names, name)
	}
	sort.Strings(names)
	// Failures already recorded were reported, and possibly resumed past.
	prevFailures := failureRecord{
		listed: map[api.FabricRolloutRelease]bool{}, notListed: st.FailedNotListed, notListedDigest: st.FailedNotListedDigest,
	}
	for _, f := range st.Failed {
		prevFailures.listed[failure(f)] = true
	}

	// A status written with a longer list (an older MaxItems) is cut down;
	// the failures cut are known ones.
	for _, f := range in.prune(st) {
		prevFailures.listed[failure(f)] = true
	}
	in.operatorActions(st)
	waiting, blocked := in.evaluateBatch(st)
	failedNow, unlisted, unknown := in.recordFailures(st, names, prevFailures)
	in.pauseForFailures(st, failedNow, unlisted, unknown)
	joined, untracked := in.joinOutOfOrderApplies(st, names)
	waiting = append(waiting, joined...)
	if withdrawn := in.withdrawUnsent(st, names); len(withdrawn) > 0 {
		waiting = slices.DeleteFunc(waiting, func(n string) bool { return slices.Contains(withdrawn, n) })
		note := fmt.Sprintf("the release of %s is withdrawn before the manager sent it, as another member of its MLAG pair or of the spines may be changing; it is released again after that member", summarizeIDs(withdrawn))
		if untracked != "" {
			note = untracked + "; " + note
		}
		untracked = note
	}
	if len(blocked) > 0 && !stickyPause(st) {
		// Waiting for the deadline would not help: nothing sends the
		// released revision again.
		st.Phase, st.Reason = api.FabricRolloutPaused, api.FabricRolloutReasonSuperseded
		addStalledFirst(st, blocked...)
		st.Message = fmt.Sprintf("Batch %d: %s did not apply the revision it was sent, and a newer revision is held for it, so it cannot converge; resume the rollout to continue without waiting for them (they get the newest revision in their batch)", st.BatchNumber, summarizeIDs(blocked))
	}
	var requeue time.Duration
	if len(st.Batch) > 0 && st.BatchStartedAt != nil && !stickyPause(st) {
		remaining := st.BatchStartedAt.Add(in.deadline()).Sub(in.now)
		if remaining <= 0 {
			st.Phase, st.Reason = api.FabricRolloutPaused, api.FabricRolloutReasonDeadlineExceeded
			addStalledFirst(st, waiting...)
			st.Message = fmt.Sprintf("Batch %d did not converge within %s: %s; resume the rollout to continue without waiting for them", st.BatchNumber, in.deadline(), summarizeIDs(waiting))
			if refused := in.refusedUnsent(waiting); len(refused) > 0 {
				st.Message += fmt.Sprintf(". The agent of %s refused a push as switchlet (reason %s) and the manager never sent the written generation; "+
					"a switchlet may be applying it, so the rollout waited for it. If the agent runs as push agent again, nothing applies it: "+
					"after the resume its newest revision is released, and sent", summarizeIDs(refused), networkReasonSwitchletRefusesPush)
			}
			if paused := in.pausedSwitches(waiting); len(paused) > 0 {
				st.Message += fmt.Sprintf(". Paused by spec.paused: %s; the compiler holds the revision of a paused switch until it is resumed (spec.paused: false), "+
					"so it cannot converge while paused", summarizeIDs(paused))
			}
		} else {
			requeue = remaining + time.Second
		}
	}
	in.trackUnconverged(st, names)

	candidates, pendingCount := in.candidates(st, names)
	st.PendingSwitches = int32(pendingCount)
	stages, spines, err := rolloutSelectors(in.spec)
	if err != nil {
		st.Phase, st.Reason, st.Message = api.FabricRolloutPaused, "InvalidSpec", err.Error()
		in.countFailures(st, names)
		return st, requeue
	}
	if stickyPause(st) {
		// The phase, reason and message stay until an operator resumes.
		if untracked != "" && !strings.Contains(st.Message, untracked) {
			noteWhilePaused(st, untracked)
		}
		in.countFailures(st, names)
		return st, 0
	}
	var wait *rolloutWait
	var held []string
	switch {
	case st.Aborted || in.spec.Paused || len(st.Batch) > 0:
	case len(candidates) > 0:
		var after time.Duration
		if wait, held, after = in.release(st, names, candidates, stages, spines); after > 0 {
			requeue = after
		}
	default:
		if lagging := in.notCompiled(names, stages, -1); len(lagging) > 0 {
			wait = &rolloutWait{api.FabricRolloutProgressing, api.FabricRolloutReasonWaitingForCompile,
				fmt.Sprintf("Waiting until the compiler has compiled %s against the current inputs", summarizeIDs(lagging))}
		}
	}
	in.countFailures(st, names)
	in.setPhase(st, len(candidates), pendingCount, wait)
	if len(held) > 0 {
		st.Message += "; held back: " + summarizeIDs(held)
	}
	if paused := in.pausedSwitches(releaseNames(st.Batch)); len(paused) > 0 {
		st.Message += "; paused by spec.paused, so not converging until resumed: " + summarizeIDs(paused)
	}
	if untracked != "" {
		st.Message += "; " + untracked
	}
	return st, requeue
}

// refusedUnsent returns the switches of list whose agent refused a push as
// switchlet (see refusesPush) while the manager never sent their written
// generation: a switchlet may apply it, or, if the agent was restarted as a
// push agent since, nothing does.
func (in *rolloutInput) refusedUnsent(list []string) []string {
	var out []string
	for _, n := range list {
		if sc := in.configs[n]; sc != nil && refusesPush(sc) && !switchConfigSent(sc) {
			out = append(out, n)
		}
	}
	return out
}

// prune drops failures once the switch's revision changes, and stalled
// switches once they converge, roll back (then they are listed as failed),
// are released again or leave the fabric. It returns the failures it cut
// from a list longer than maxFailedListed.
func (in *rolloutInput) prune(st *api.FabricRolloutStatus) []api.FabricRolloutRelease {
	st.Failed = slices.DeleteFunc(st.Failed, func(f api.FabricRolloutRelease) bool {
		sw := in.members[f.Switch]
		return sw == nil || sw.Status.SwitchConfigRevision != f.Revision
	})
	// A status written with a longer list (an older MaxItems) is cut down;
	// countFailures counts the rest.
	var cut []api.FabricRolloutRelease
	if len(st.Failed) > maxFailedListed {
		cut = slices.Clone(st.Failed[maxFailedListed:])
		st.Failed = st.Failed[:maxFailedListed]
	}
	sticky := stickyPause(st)
	st.Stalled = slices.DeleteFunc(st.Stalled, func(name string) bool {
		if in.members[name] == nil || in.configs[name] == nil {
			return true
		}
		if inBatch(st, name) {
			// While paused, the batch still lists the stalled switches.
			return !sticky
		}
		if sc := in.configs[name]; switchConfigFailed(sc) {
			addFailed(st, api.FabricRolloutRelease{Switch: name, Revision: switchConfigRevision(&sc.Spec)})
			return true
		}
		return !in.unconverged(name)
	})
	return cut
}

// failureRecord is what the previous status recorded about failures: the
// listed ones, and the number and digest of those not listed.
type failureRecord struct {
	listed          map[api.FabricRolloutRelease]bool
	notListed       int32
	notListedDigest string
}

// failures returns every member that rolled back the revision recorded on
// it (other than its first SwitchConfig, which is not staged), wherever it
// is: in the batch, stalled, or written by a compile that raced a withdrawn
// release.
func (in *rolloutInput) failures(names []string) []api.FabricRolloutRelease {
	var out []api.FabricRolloutRelease
	for _, name := range names {
		sw, sc := in.members[name], in.configs[name]
		if sc == nil || sc.Generation <= 1 || !switchConfigFailed(sc) {
			continue
		}
		if rev := switchConfigRevision(&sc.Spec); rev == sw.Status.SwitchConfigRevision {
			out = append(out, api.FabricRolloutRelease{Switch: name, Revision: rev})
		}
	}
	return out
}

// recordFailures lists the members' failures in status.rollout.failed as
// far as it has room, and returns the listed ones that were not reported
// before, how many others were not reported before and do not fit, and,
// when the failures that were not listed cannot be told from those reported
// before (then every one of them is taken as not reported before), why.
//
// A listed failure is known by its entry. The failures that do not fit are
// known by the number and digest of the set recorded in the previous step:
// when the failures now neither listed nor known by their entry are exactly
// that set, they were all reported before, and moving one into the list as
// room frees up does not report it again. That set changes only when a new
// failure does not fit into the list, or when a counted failure ends other
// than by a release (a counted switch whose newer revision is released is
// listed with the batch, see countFailures): it leaves the fabric or loses
// its SwitchConfig. The rollout then cannot tell new failures among them
// from those already reported, and reports them all. A status written
// before the digest existed is treated the same way once: see below.
func (in *rolloutInput) recordFailures(st *api.FabricRolloutStatus, names []string, prev failureRecord) ([]string, int, string) {
	var rest []api.FabricRolloutRelease
	for _, f := range in.failures(names) {
		if !prev.listed[f] && !slices.Contains(st.Failed, f) {
			rest = append(rest, f)
		}
	}
	// Without a digest, nothing was counted, or the status was written by a
	// manager that recorded only the number of the failures not listed. A
	// number says nothing about which switches they are: a counted failure
	// that ended and a new one in the same step keep it unchanged. So every
	// such failure is reported (once: the digest is written with this step),
	// unless there is none.
	reported := len(rest) == 0
	if prev.notListedDigest != "" {
		reported = failedDigest(rest) == prev.notListedDigest
	}
	known := func(f api.FabricRolloutRelease) bool { return prev.listed[f] || (reported && slices.Contains(rest, f)) }
	unlisted := 0
	for _, f := range rest {
		if !addFailed(st, f) && !reported {
			unlisted++
		}
	}
	var failedNow []string
	for _, f := range st.Failed {
		if !known(f) {
			failedNow = append(failedNow, f.Switch)
		}
	}
	var why string
	switch {
	case reported:
	case prev.notListedDigest != "":
		why = "The failures not listed in status.rollout.failed are no longer those reported before (a new failure did not fit into the list, or a switch with a counted failure left the fabric), so the rollout cannot tell the new ones among them"
	case prev.notListed > 0:
		why = "The status counted failures not listed in status.rollout.failed without failedNotListedDigest (written by an older manager), so the rollout cannot tell which of them were reported before"
	}
	return failedNow, unlisted, why
}

// pauseForFailures pauses the rollout, with pauseOnFailure, for the
// failures recordFailures returned as not reported before. While the
// rollout is already in a sticky pause (see stickyPause) it adds them to
// that pause's message instead. Either way the message names every one of
// them listed in status.rollout.failed, and counts the others (those that
// do not fit into the list; naming them could take the message, and the
// object, past any size): they count as reported from this step on, and
// the resume that ends the pause acknowledges them, so a resume
// acknowledges only failures a message named or counted. An aborted
// rollout does not pause for them (the phase Aborted lists them), but a
// sticky pause that replaced the phase Aborted still names them: its resume
// ends the abort as well.
func (in *rolloutInput) pauseForFailures(st *api.FabricRolloutStatus, failedNow []string, unlisted int, unknown string) {
	if (len(failedNow) == 0 && unlisted == 0) || !in.pauseOnFailure() || (st.Aborted && !stickyPause(st)) {
		return
	}
	failed := strings.Join(failedNow, ", ")
	switch {
	case unlisted > 0 && len(failedNow) > 0:
		failed = fmt.Sprintf("%s and %d more not listed in status.rollout.failed", failed, unlisted)
	case unlisted > 0:
		failed = fmt.Sprintf("%d switches not listed in status.rollout.failed", unlisted)
	}
	why := ""
	if unknown != "" {
		why = fmt.Sprintf(". %s, and reports all %d", unknown, len(failedNow)+unlisted)
	}
	if stickyPause(st) {
		noteFailureWhilePaused(st, fmt.Sprintf("While paused, %s rolled back the revision written for them%s; the resume acknowledges this as well", failed, why))
		return
	}
	st.Phase, st.Reason = api.FabricRolloutPaused, api.FabricRolloutReasonFailed
	st.Message = fmt.Sprintf("Batch %d: %s rolled back the revision released to them; resume the rollout to continue%s", st.BatchNumber, failed, why)
}

// maxStickyMessage bounds the message of a sticky pause, which grows by
// what noteWhilePaused adds while the rollout waits for an operator.
// Failures are named past it (see noteFailureWhilePaused).
const maxStickyMessage = 16 << 10

// stickyMessageFull ends a sticky pause's message that has no room for
// another note.
const stickyMessageFull = "; more happened while paused than this message holds: see status.rollout.failed, status.rollout.stalled and status.rollout.batch before you resume"

// noteWhilePaused adds to the message of a sticky pause what happened
// since the pause was set. The message stays until an operator resumes, and
// a resume acknowledges what it reports.
func noteWhilePaused(st *api.FabricRolloutStatus, note string) {
	switch {
	case strings.Contains(st.Message, stickyMessageFull):
	case len(st.Message)+2+len(note)+len(stickyMessageFull) > maxStickyMessage:
		st.Message += stickyMessageFull
	default:
		st.Message += ". " + note
	}
}

// noteFailureWhilePaused adds failures to the message of a sticky pause
// like noteWhilePaused, but also once the message reached
// maxStickyMessage: the resume acknowledges every failure recorded until
// then, so each must be named. Each note names only failures new in its
// step that fit into status.rollout.failed, and a failure is a switch and
// a revision written for it, so while the rollout is paused the notes are
// bounded by the members of the fabric.
func noteFailureWhilePaused(st *api.FabricRolloutStatus, note string) {
	if !strings.Contains(st.Message, stickyMessageFull) && len(st.Message)+2+len(note)+len(stickyMessageFull) > maxStickyMessage {
		st.Message += stickyMessageFull
	}
	st.Message += ". " + note
}

// countFailures lists the failures of switches in the batch, making room
// by moving other failures out of the list if needed, and records the
// number and digest of the failures not listed. A failure of a switch in
// the batch is one whose newer revision is released: listed, it is dropped
// once the switch's revision changes; counted, it would change the set of
// counted failures in a way the next step could not tell from a new one.
func (in *rolloutInput) countFailures(st *api.FabricRolloutStatus, names []string) {
	all := in.failures(names)
	for _, f := range all {
		if !inBatch(st, f.Switch) || slices.Contains(st.Failed, f) {
			continue
		}
		if len(st.Failed) >= maxFailedListed {
			i := slices.IndexFunc(st.Failed, func(l api.FabricRolloutRelease) bool { return !inBatch(st, l.Switch) })
			if i < 0 {
				break
			}
			st.Failed = slices.Delete(st.Failed, i, i+1)
		}
		st.Failed = append(st.Failed, f)
	}
	notListed := slices.DeleteFunc(all, func(f api.FabricRolloutRelease) bool { return slices.Contains(st.Failed, f) })
	st.FailedNotListed, st.FailedNotListedDigest = int32(len(notListed)), failedDigest(notListed)
}

// groupConflicts names, for each switch of list, the other members of its
// MLAG pairs and of the spines that are unsettled (see unsettled), with
// why: if the switch changes now, they may change at the same time.
func (in *rolloutInput) groupConflicts(st *api.FabricRolloutStatus, names, list []string) []string {
	_, spines, err := rolloutSelectors(in.spec)
	if err != nil {
		spines = labels.Nothing()
	}
	isSpine := func(name string) bool { return spines.Matches(labels.Set(in.members[name].Labels)) }
	var spineNames []string
	for _, name := range names {
		if in.members[name] != nil && isSpine(name) {
			spineNames = append(spineNames, name)
		}
	}
	var conflicts []string
	for _, name := range list {
		for _, g := range in.groupsOf(name, spineNames, isSpine) {
			for _, m := range g.members {
				if why := in.unsettled(st, m); m != name && why != "" {
					conflicts = append(conflicts, fmt.Sprintf("%s %s of %s %s", g.kind, m, name, why))
				}
			}
		}
	}
	return conflicts
}

// joinOutOfOrderApplies tracks each member that may be changing outside the
// order of the rollout while the rollout tracks it nowhere (neither in the
// batch nor as stalled), and reports it when that breaks a rule of the
// rollout. Two kinds of switch are tracked:
//
//   - a member a switchlet applies (see switchletApplies) whose written
//     generation has not converged while a newer revision is held for it. A
//     switchlet applies whatever its SwitchConfig carries, whatever is held.
//     It joins the batch: it keeps further batches back until it
//     converged, holds back its MLAG peer and the other spines, and passes
//     the progress deadline like any release.
//   - any other member that may be applying its written generation (see
//     mayBeApplying: a switchlet applies it, or the manager may have sent
//     it), when another member of its MLAG pair or of the spines is
//     unsettled. It is listed as stalled, which holds back the other
//     members as well; without such a member trackUnconverged lists it
//     silently.
//
// The state arises when spec.configDelivery changes to Switchlet while the
// SwitchConfig carries a generation the manager's push delivery never sent
// (it left its batch as superseded), when the switch's agent runs as
// switchlet while the spec says Push, when the generation was written
// before the Fabric had spec.rollout, or when the switch rejoins the fabric
// before it applied its generation (peers outside the fabric are not
// checked, so its peer may have been released meanwhile); the report says
// what the rollout sees, not which of these it was. A switch the rollout
// tracks already is not tracked again: gate releases no member next to a
// tracked switch that may be changing, and a stalled switch that is not
// changing is taken off the list (see trackUnconverged), so it is tracked
// nowhere once a switchlet starts applying its generation, and reported
// then. So every switch is reported at most once for one generation.
//
// The rollout cannot keep such a switch out of flight, only say so: when it
// takes the switches in flight past batchSize, or when another member of
// its MLAG pair or of the spines has not converged (both may now change at
// the same time), the rollout pauses with reason OutOfOrderApply and names
// them. While the rollout is already in a sticky pause, the report is added
// to its message instead. When the batch already lists maxBatchListed
// switches, a joining switch is listed as stalled instead, and reported the
// same way (it is in flight all the same). When the stalled list is full as
// well, the switch is counted by trackUnconverged; the rollout cannot record
// that it reported it, so it does not pause for it, but every step's message
// names it (the second return value) until it converged or the lists have
// room. While the rollout is aborted no switch joins the batch: each is
// treated like the second kind, listed as stalled and reported when another
// member of its group is unsettled (the pause, reason OutOfOrderApply, then
// replaces the phase Aborted; the resume ends both), and otherwise listed
// as stalled by trackUnconverged. It returns the switches added to the
// batch.
func (in *rolloutInput) joinOutOfOrderApplies(st *api.FabricRolloutStatus, names []string) ([]string, string) {
	var joined, overflow, listed, unlisted []string
	for _, name := range names {
		sw, sc := in.members[name], in.configs[name]
		if sc == nil || sc.Generation <= 1 || inBatch(st, name) || slices.Contains(st.Stalled, name) || !in.unconverged(name) {
			continue
		}
		if st.Aborted || !in.switchletApplies(sw, sc) || pendingRevision(sw, in.fabric) == "" {
			if !in.mayBeApplying(name) || len(in.groupConflicts(st, names, []string{name})) == 0 {
				continue
			}
			if addStalled(st, name) {
				listed = append(listed, name)
			} else {
				unlisted = append(unlisted, name)
			}
			continue
		}
		if len(st.Batch) >= maxBatchListed {
			// The status must stay valid against the CRD: a status write
			// it rejects would fail on every step. Listed as stalled, the
			// switch is reported once.
			if addStalled(st, name) {
				overflow = append(overflow, name)
			} else {
				unlisted = append(unlisted, name)
			}
			continue
		}
		// Joined: the compiler does not take it as a release. For a
		// generation the manager never sent, the compiler holds the written
		// revision itself, and would send it while the batch listed it,
		// next to the group members this join is reported for.
		st.Batch = append(st.Batch, api.FabricRolloutRelease{Switch: name, Revision: sw.Status.SwitchConfigRevision, Switchlet: true, Joined: true})
		joined = append(joined, name)
	}
	note := ""
	if len(unlisted) > 0 {
		note = fmt.Sprintf("%s may be applying a written generation the rollout did not release, outside the order of the rollout, and neither status.rollout.batch nor status.rollout.stalled has room to track it (it is counted in stalledNotListed); check these switches", summarizeIDs(unlisted))
	}
	if len(joined) == 0 && len(overflow) == 0 && len(listed) == 0 {
		return nil, note
	}
	if len(joined) > 0 && st.BatchStartedAt == nil {
		st.BatchNumber++
		st.BatchStartedAt = &metav1.Time{Time: in.now}
	}
	applying := slices.Concat(joined, overflow, listed)
	conflicts := in.groupConflicts(st, names, applying)
	if n := len(st.Batch) + len(overflow); (len(joined) > 0 || len(overflow) > 0) && n > in.batchSize() {
		// The switchlet applies the generation on its own: the rollout
		// cannot keep the switch out of flight, only say so.
		conflicts = append(conflicts, fmt.Sprintf("batch %d now has %d switches in flight, more than batchSize %d", st.BatchNumber, n, in.batchSize()))
	}
	if len(conflicts) == 0 {
		return joined, note
	}
	var tracked []string
	if len(joined) > 0 {
		tracked = append(tracked, fmt.Sprintf("tracks %s in batch %d", summarizeIDs(joined), st.BatchNumber))
	}
	if len(overflow) > 0 {
		tracked = append(tracked, fmt.Sprintf("lists %s in status.rollout.stalled, as the batch already lists %d switches, the most it holds", summarizeIDs(overflow), maxBatchListed))
	}
	if len(listed) > 0 {
		tracked = append(tracked, fmt.Sprintf("lists %s in status.rollout.stalled", summarizeIDs(listed)))
	}
	report := fmt.Sprintf("%s may be applying a written generation the rollout did not release, outside the order of the rollout, while %s. "+
		"Its SwitchConfig carries a generation that has not converged, which a switchlet applies or the manager may have sent, and the rollout tracked the switch nowhere else; "+
		"this happens when spec.configDelivery changes to Switchlet while the SwitchConfig carries a generation the manager's push delivery never sent, "+
		"when the switch's agent runs as switchlet while spec.configDelivery says Push (reason %s), "+
		"when the generation was written before the Fabric had spec.rollout, or when the switch rejoins the fabric before it applied it. "+
		"The rollout %s and releases nothing else meanwhile; check these switches",
		summarizeIDs(applying), strings.Join(conflicts, "; "), networkReasonSwitchletRefusesPush, strings.Join(tracked, ", and "))
	if stickyPause(st) {
		// Already paused until a resume: the resume acknowledges this as
		// well, so the pause's message reports it.
		noteWhilePaused(st, "While paused, "+report+"; the resume acknowledges this as well")
		return joined, note
	}
	resume := "then resume the rollout to continue"
	if st.Aborted {
		resume = "then resume the rollout, which also ends the abort, to continue"
	}
	st.Phase, st.Reason = api.FabricRolloutPaused, api.FabricRolloutReasonOutOfOrderApply
	st.Message = fmt.Sprintf("Batch %d: %s, %s", st.BatchNumber, report, resume)
	return joined, note
}

// withdrawUnsent takes out of the batch every release the manager has not
// sent yet (the compiler has not written it, or wrote it and the push
// delivery never sent it) while another member of the switch's MLAG pair or
// of the spines is more likely to be changing than the switch itself (see
// changeRank), and returns them. gate never releases a switch next to such a
// member, but one can appear after the release: a switch that rejoins the
// fabric while it applies a generation (peers outside the fabric are not
// checked), or a switchlet that applies a generation on its own, which
// joinOutOfOrderApplies reports. Sending the release would make the manager
// change a second member of the group, so the compiler holds it again (a
// written generation like a change, see rolloutDecision), and gate releases
// it after that member. A switch that may be changing whatever the manager
// sends (rank 0) is never withdrawn. The delivery checks the release again
// immediately before it records the attempt (see rolloutHoldsSend); only a
// step between that check and the record can still be followed by one send,
// as after an abort. The step reads the SwitchConfig and Switch of such a
// release without the cache first (confirmUnsent), so that a cache that lags
// behind a send that was recorded does not withdraw a release that was sent
// (#156).
func (in *rolloutInput) withdrawUnsent(st *api.FabricRolloutStatus, names []string) []string {
	var withdrawn []string
	st.Batch = slices.DeleteFunc(st.Batch, func(r api.FabricRolloutRelease) bool {
		sw, sc := in.members[r.Switch], in.configs[r.Switch]
		rank := in.changeRank(r.Switch)
		if r.Joined || sw == nil || rank == 0 {
			return false
		}
		writtenUnsent := in.pushes(sw) && sw.Status.SwitchConfigRevision == r.Revision && sc != nil &&
			switchConfigRevision(&sc.Spec) == r.Revision && !switchConfigSent(sc)
		if pendingRevision(sw, in.fabric) != r.Revision && !writtenUnsent {
			return false
		}
		if !in.groupMemberRankedBelow(r.Switch, rank, names) {
			return false
		}
		withdrawn = append(withdrawn, r.Switch)
		return true
	})
	if len(withdrawn) > 0 && len(st.Batch) == 0 {
		st.BatchStartedAt = nil
	}
	return withdrawn
}

// changeRank says how likely a member is to be changing without the manager
// sending it anything: 0 when it may be changing whatever the manager sends
// (see mayBeApplying: a switchlet applies its generation, or the manager may
// have sent it), 1 when only a refusal as switchlet recorded for an earlier
// round says it may be (see refusesPush and idleUnsent: if its agent runs as
// push agent again, nothing applies the generation until the manager sends
// it), and 2 when it is not changing. gate releases the members of a group
// by it (lowest first, then by name), the same in every group.
func (in *rolloutInput) changeRank(name string) int {
	switch {
	case !in.mayBeApplying(name):
		return 2
	case in.idleUnsent(name):
		return 1
	}
	return 0
}

// groupMemberRankedBelow reports whether another member of one of the
// switch's MLAG pairs or of the spines has a change rank below rank (see
// changeRank).
func (in *rolloutInput) groupMemberRankedBelow(name string, rank int, names []string) bool {
	_, spines, err := rolloutSelectors(in.spec)
	if err != nil {
		spines = labels.Nothing()
	}
	isSpine := func(n string) bool { return spines.Matches(labels.Set(in.members[n].Labels)) }
	var spineNames []string
	for _, n := range names {
		if in.members[n] != nil && isSpine(n) {
			spineNames = append(spineNames, n)
		}
	}
	for _, g := range in.groupsOf(name, spineNames, isSpine) {
		if slices.ContainsFunc(g.members, func(m string) bool { return m != name && in.changeRank(m) < rank }) {
			return true
		}
	}
	return false
}

// trackUnconverged lists as stalled every member outside the batch whose
// written revision (other than its first SwitchConfig) has not converged
// and that waits for no newer revision, was sent (it may be applying, and
// the compiler sends nothing more while it holds the newer one), or that a
// switchlet applies (which applies it whatever is held), and counts those
// the list has no room for. One that waits for a newer revision and may not
// be applying (see mayBeApplying) is taken off the list. Such a switch was sent its revision while the
// rollout no longer tracked it: a release withdrawn by an abort or
// superseded while the compiler acted on it, or a switch that rejoins the
// fabric before it applied what it was sent.
//
// A stalled switch's written generation that was never sent is sent by the
// compiler (see rolloutDecision), outside any batch, unless a newer
// revision is held for it. So a push switch whose generation nothing sent
// (see idleUnsent) and that waits for no newer revision is not listed, and
// is taken off the list, while another member of its MLAG pair or of the
// spines is unsettled: they would change at the same time. A switch whose
// SwitchConfig records a refusal as switchlet (see refusesPush) may stay
// listed: the compiler does not send a stalled switch's generation for it
// (see rolloutReleases). A switchlet that applies it anyway is reported by
// joinOutOfOrderApplies once the compiler holds it. The compiler then holds
// that generation like a change, and the rollout releases it in a batch,
// after the other member, by the rule of MLAG pairs and spines (gate).
// Meanwhile it is unsettled itself, as its SwitchConfig has not converged,
// so it holds back the other members as a stalled switch would. This
// happens when the switch rejoins the fabric with such a generation while
// another member changes.
func (in *rolloutInput) trackUnconverged(st *api.FabricRolloutStatus, names []string) {
	st.StalledNotListed = 0
	for _, name := range names {
		sw, sc := in.members[name], in.configs[name]
		if sc == nil || sc.Generation <= 1 || inBatch(st, name) || !in.unconverged(name) {
			continue
		}
		if in.idleUnsent(name) && pendingRevision(sw, in.fabric) == "" && len(in.groupConflicts(st, names, []string{name})) > 0 {
			st.Stalled = slices.DeleteFunc(st.Stalled, func(n string) bool { return n == name })
			continue
		}
		if pendingRevision(sw, in.fabric) != "" && !in.mayBeApplying(name) {
			// Nothing applies its generation, and the compiler sends nothing
			// while it holds the newer revision: not in flight. Unsettled, it
			// still holds back the other members of its groups (see gate).
			// Should a switchlet start applying it, the switch is tracked
			// nowhere and joinOutOfOrderApplies reports it.
			st.Stalled = slices.DeleteFunc(st.Stalled, func(n string) bool { return n == name })
			continue
		}
		if !addStalled(st, name) {
			st.StalledNotListed++
		}
	}
}

// operatorActions acts on a new spec.rollout.abort or resume value.
func (in *rolloutInput) operatorActions(st *api.FabricRolloutStatus) {
	if in.spec.Abort != st.ObservedAbort {
		st.ObservedAbort = in.spec.Abort
		if in.spec.Abort != "" {
			st.Aborted = true
			// Released switches the compiler has written keep their new
			// revision and are reported until they converge; the others
			// are pending and held with everything else.
			var written []string
			for _, r := range st.Batch {
				if sw := in.members[r.Switch]; sw != nil && sw.Status.SwitchConfigRevision == r.Revision && in.unconverged(r.Switch) {
					written = append(written, r.Switch)
				}
			}
			addStalledFirst(st, written...)
			st.Batch, st.BatchStartedAt = nil, nil
			st.Phase, st.Reason = api.FabricRolloutAborted, api.FabricRolloutReasonAborted
		}
	}
	if in.spec.Resume == st.ObservedResume {
		return
	}
	st.ObservedResume = in.spec.Resume
	if in.spec.Resume == "" {
		return
	}
	st.Aborted = false
	if stickyPause(st) {
		// Stalled switches stay released and converge when they can; the
		// rollout no longer waits for them, but keeps listing them until
		// they do.
		st.Batch = slices.DeleteFunc(st.Batch, func(r api.FabricRolloutRelease) bool { return slices.Contains(st.Stalled, r.Switch) })
		if len(st.Batch) > 0 {
			st.BatchStartedAt = &metav1.Time{Time: in.now}
		}
	}
	st.Phase, st.Reason = api.FabricRolloutProgressing, ""
}

// evaluateBatch removes converged, superseded, failed and departed switches
// from the batch, recording failures, and returns the switches it still
// waits for and those that cannot converge because their newer revision is
// held after the released one was sent.
func (in *rolloutInput) evaluateBatch(st *api.FabricRolloutStatus) ([]string, []string) {
	var waiting, blocked []string
	batch := st.Batch[:0:0]
	for _, r := range st.Batch {
		sw := in.members[r.Switch]
		if sw == nil {
			continue // deleted or left the fabric
		}
		// A release stored by an earlier build records the Switch's
		// generation instead; that build kept a release whose Switch changed
		// since in its batch. Converted once, then cleared.
		if r.SwitchGeneration != 0 {
			r.Switchlet = r.Switchlet || r.SwitchGeneration != sw.Generation
			r.SwitchGeneration = 0
		}
		// Remembered until the switch leaves the batch: its switchlet may
		// apply the released generation from now on. An agent that refused
		// a push as switchlet does the same, whatever the spec says.
		// The flag stays set when the agent answers as a push agent again
		// (reason AgentAcceptsPush, #120): the delivery then pushes again,
		// but the agent's current mode does not prove that its switchlet
		// never applied the released revision, so the release is still
		// treated as possibly applied until its deadline.
		r.Switchlet = r.Switchlet || sw.UsesSwitchlet() || refusesPush(in.configs[r.Switch])
		state := releaseState(sw, in.configs[r.Switch], r.Revision, in.fabric)
		if state == memberWaiting && in.pushes(sw) && supersededWritten(sw, in.configs[r.Switch], r.Revision, in.fabric) {
			switch {
			case switchConfigSent(in.configs[r.Switch]):
				blocked = append(blocked, r.Switch)
			case in.pushedSinceRelease(sw, r):
				// Nothing of the released revision reached the switch, so
				// it is superseded as if it had never been written. The
				// compiler holds the written revision again should the
				// change be reverted to it. Should a compile that read the
				// batch before this step send it all the same, the switch
				// is no longer pending then and is tracked as stalled.
				state = memberSuperseded
			}
			// Otherwise the switch was delivered by its switchlet since the
			// release, which reports a generation only once it confirmed
			// it: it may be applying the revision, and is waited for.
		}
		switch state {
		case memberDone, memberSuperseded:
		case memberFailed:
			addFailed(st, failure(r))
		default:
			waiting = append(waiting, r.Switch)
			batch = append(batch, r)
		}
	}
	st.Batch = batch
	if len(st.Batch) == 0 {
		st.BatchStartedAt = nil
	}
	return waiting, blocked
}

// candidates returns the pending switches that may be released next, and
// the number of pending switches.
// pausedSwitches returns the switches of list whose Switch has spec.paused:
// the compiler holds their revision (pauseHold), so a released one does not
// converge until it is resumed. The rollout releases them like any other
// switch and halts at the progress deadline; it does not skip them.
func (in *rolloutInput) pausedSwitches(list []string) []string {
	var out []string
	for _, name := range list {
		if sw := in.members[name]; sw != nil && sw.Spec.Paused {
			out = append(out, name)
		}
	}
	return out
}

func (in *rolloutInput) candidates(st *api.FabricRolloutStatus, names []string) ([]string, int) {
	var candidates []string
	pending := 0
	for _, name := range names {
		if pendingRevision(in.members[name], in.fabric) == "" {
			continue
		}
		pending++
		if !inBatch(st, name) {
			candidates = append(candidates, name)
		}
	}
	return candidates, pending
}

func (in *rolloutInput) setPhase(st *api.FabricRolloutStatus, candidates, pending int, wait *rolloutWait) {
	switch {
	case st.Aborted:
		st.Phase, st.Reason = api.FabricRolloutAborted, api.FabricRolloutReasonAborted
		st.Message = fmt.Sprintf("Aborted by spec.rollout.abort; no revision is released, and no written revision that was never sent is sent, until spec.rollout.resume is set to a new value; %d switches wait for a newer revision", pending)
	case in.spec.Paused && (candidates > 0 || len(st.Batch) > 0):
		st.Phase, st.Reason = api.FabricRolloutPaused, api.FabricRolloutReasonManual
		st.Message = fmt.Sprintf("Paused by spec.rollout.paused; %d switches wait for a newer revision", pending)
	case len(st.Batch) > 0:
		st.Phase, st.Reason = api.FabricRolloutProgressing, api.FabricRolloutReasonBatchReleased
		st.Message = fmt.Sprintf("Batch %d: %s; %d switches wait for a newer revision", st.BatchNumber, summarizeIDs(releaseNames(st.Batch)), pending)
	case wait != nil:
		st.Phase, st.Reason = wait.phase, wait.reason
		st.Message = fmt.Sprintf("%s; %d switches wait for a newer revision", wait.message, pending)
	case len(st.Stalled) > 0 || st.StalledNotListed > 0 || len(st.Failed) > 0 || st.FailedNotListed > 0:
		st.Phase, st.Reason = api.FabricRolloutDegraded, api.FabricRolloutReasonUnconverged
		st.Message = "No switch waits for a newer revision, but some have not applied the revision they were released with"
	default:
		st.Phase, st.Reason = api.FabricRolloutComplete, api.FabricRolloutReasonComplete
		st.Message = "No switch waits for a newer revision"
	}
	if len(st.Stalled) > 0 || st.StalledNotListed > 0 {
		stalled := summarizeIDs(st.Stalled)
		if st.StalledNotListed > 0 {
			stalled = fmt.Sprintf("%s and %d more not listed", stalled, st.StalledNotListed)
		}
		st.Message += "; stalled: " + stalled
	}
	if len(st.Failed) > 0 || st.FailedNotListed > 0 {
		failed := summarizeIDs(releaseNames(st.Failed))
		if st.FailedNotListed > 0 {
			failed = fmt.Sprintf("%s and %d more not listed", failed, st.FailedNotListed)
		}
		st.Message += "; failed: " + failed
	}
}

func rolloutSelectors(spec *api.FabricRollout) ([]labels.Selector, labels.Selector, error) {
	stages := make([]labels.Selector, 0, len(spec.Stages))
	for _, s := range spec.Stages {
		sel, err := metav1.LabelSelectorAsSelector(&s.Selector)
		if err != nil {
			return nil, nil, fmt.Errorf("stage %s: invalid selector: %w", s.Name, err)
		}
		stages = append(stages, sel)
	}
	spines := labels.Nothing()
	if spec.SpineSelector != nil {
		sel, err := metav1.LabelSelectorAsSelector(spec.SpineSelector)
		if err != nil {
			return nil, nil, fmt.Errorf("spineSelector: %w", err)
		}
		spines = sel
	}
	return stages, spines, nil
}

// releaseGroup is a set of members of which at most one may change at a
// time: an MLAG pair, or the spines of the fabric.
type releaseGroup struct {
	kind    string   // how a member names the others: "MLAG peer" or "spine"
	members []string // in name order, including the switch itself
}

// groupsOf returns the release groups of a member. MLAG peers outside the
// fabric are not checked.
func (in *rolloutInput) groupsOf(name string, spines []string, isSpine func(string) bool) []releaseGroup {
	var groups []releaseGroup
	for _, p := range in.peers[name] {
		if p == name || in.members[p] == nil {
			continue
		}
		pair := []string{name, p}
		sort.Strings(pair)
		groups = append(groups, releaseGroup{kind: "MLAG peer", members: pair})
	}
	if isSpine(name) {
		groups = append(groups, releaseGroup{kind: "spine", members: spines})
	}
	return groups
}

// gate applies the release rule of MLAG pairs and spines to candidate c, given
// the switches already picked for the batch. In each group of c:
//
//   - no other member is picked for the same batch;
//   - when no member is unsettled, c may go;
//   - when a member is unsettled and has no newer revision pending, or is in
//     the batch, nothing of the group goes: that member may still be
//     changing, or waits for a fix, and only it applying its revision, a
//     newer revision compiled for it, or it leaving the fabric clears this;
//   - when every unsettled member has a newer revision pending, only one of
//     them goes: the repair comes first and one at a time. That is the first
//     in name order of those that may be changing whatever the manager
//     sends (see mayBeApplying: a switchlet applies their generation
//     whatever is held, or the manager may have sent it), else of those
//     whose agent refused a push as switchlet in an earlier round and whose
//     generation the manager never sent (it may be applying it, or nothing
//     does until the manager sends it), else the first in name order (see
//     changeRank). Releasing the newer revision of a member that is
//     changing anyway changes nothing else; releasing any other member
//     would let two members change at the same time. The order (by rank,
//     then by name) is the same in every group, so the members that must go
//     first never wait for each other.
//
// It returns whether c may go; if not, the unsettled member that must be
// released before c, if any, and why c waits ("" when c merely waits for
// the next batch).
func (in *rolloutInput) gate(st *api.FabricRolloutStatus, c string, groups []releaseGroup, picked map[string]bool) (bool, string, string) {
	for _, g := range groups {
		var unsettled []string
		for _, m := range g.members {
			if m != c && picked[m] {
				return false, "", ""
			}
			if in.unsettled(st, m) != "" {
				unsettled = append(unsettled, m)
			}
		}
		for _, u := range unsettled {
			if pendingRevision(in.members[u], in.fabric) == "" || inBatch(st, u) {
				return false, "", fmt.Sprintf("%s (%s %s %s, and no newer revision is pending for it%s)", c, g.kind, u, in.unsettled(st, u), in.heldUnsentNote(c))
			}
		}
		if len(unsettled) == 0 {
			continue
		}
		first := unsettled[0]
		for _, u := range unsettled[1:] {
			if in.changeRank(u) < in.changeRank(first) {
				first = u
			}
		}
		if first != c {
			why := ""
			if in.mayBeApplying(first) {
				why = ", and may still be applying it"
			}
			// selectBatch completes the reason: whether first's newer
			// revision is released, or waits as well.
			return false, first, fmt.Sprintf("%s (%s %s %s%s; its newer revision must be released first", c, g.kind, first, in.unsettled(st, first), why)
		}
	}
	return true, "", ""
}

// heldUnsentNote says, for a switch whose written generation the push
// delivery never sent (see idleUnsent), that this push is what waits, and
// why the compiler does not send it while the switch is stalled; "" for
// any other switch.
func (in *rolloutInput) heldUnsentNote(name string) string {
	if !in.idleUnsent(name) {
		return ""
	}
	sc := in.configs[name]
	note := fmt.Sprintf("; %s's written generation %d was never sent, and the compiler holds it until %s is released", name, sc.Generation, name)
	if refusesPush(sc) {
		note += fmt.Sprintf(" (its agent refused a push as switchlet, reason %s, so it is not sent while %s is stalled)", networkReasonSwitchletRefusesPush, name)
	}
	return note
}

// selectBatch picks the next batch: at most batchSize switches from stage
// first, in name order, subject to gate. A switch of a later stage that
// gate must release before a switch of stage first (an unsettled MLAG peer
// or spine whose newer revision is pending) is released ahead of its stage,
// and before the others: without it the earlier switch could never go.
//
// Such a switch is released only once the compiler compiled it against its
// current inputs (release checks this for stage first and earlier): its
// held revision may have been compiled from inputs that changed since, for
// example before the change it rolled back was reverted. Until then it is
// held back, and with it the switches gate keeps behind it; the others of
// the batch go. The compiler would not write a stale revision anyway (it
// writes a held revision only while the batch lists the revision it just
// compiled, see rolloutDecision), but a release that can never be written
// would only take a place in the batch until it is superseded.
//
// It returns why candidates were left out, and the candidates held back
// because they are not compiled.
func selectBatch(in rolloutInput, st *api.FabricRolloutStatus, candidates []string, first int, stages []labels.Selector, spines labels.Selector) ([]api.FabricRolloutRelease, []string, []string) {
	isSpine := func(name string) bool { return spines.Matches(labels.Set(in.members[name].Labels)) }
	var spineNames []string
	for name := range in.members {
		if isSpine(name) {
			spineNames = append(spineNames, name)
		}
	}
	sort.Strings(spineNames)
	groups := map[string][]releaseGroup{}
	groupsOf := func(name string) []releaseGroup {
		if _, ok := groups[name]; !ok {
			groups[name] = in.groupsOf(name, spineNames, isSpine)
		}
		return groups[name]
	}

	// The switches of stage first, and those that must go before one of
	// them, and so on. The set only grows, so this ends.
	eligible := map[string]bool{}
	for _, c := range candidates {
		if in.stageOf(c, stages) == first {
			eligible[c] = true
		}
	}
	for added := true; added; {
		added = false
		for _, c := range candidates {
			if !eligible[c] {
				continue
			}
			if _, ahead, _ := in.gate(st, c, groupsOf(c), nil); ahead != "" && !eligible[ahead] && slices.Contains(candidates, ahead) {
				eligible[ahead], added = true, true
			}
		}
	}
	// Repairs first, then the others, each in name order.
	var order []string
	for _, repair := range []bool{true, false} {
		for _, c := range candidates {
			if eligible[c] && (in.unsettled(st, c) != "") == repair {
				order = append(order, c)
			}
		}
	}

	var batch []api.FabricRolloutRelease
	type waitReason struct{ c, reason, ahead string }
	var waits []waitReason
	picked := map[string]bool{}
	var uncompiled []string
	for _, c := range order {
		if len(batch) >= in.batchSize() {
			break
		}
		if !in.compiled(c) {
			uncompiled = append(uncompiled, c)
			waits = append(waits, waitReason{c: c, reason: fmt.Sprintf("%s (not compiled against its current inputs)", in.notCompiled([]string{c}, stages, -1)[0])})
			continue
		}
		ok, ahead, reason := in.gate(st, c, groupsOf(c), picked)
		if !ok {
			if reason != "" {
				waits = append(waits, waitReason{c, reason, ahead})
			}
			continue
		}
		picked[c] = true
		sw := in.members[c]
		batch = append(batch, api.FabricRolloutRelease{Switch: c, Revision: pendingRevision(sw, in.fabric), Switchlet: sw.UsesSwitchlet() || refusesPush(in.configs[c])})
	}
	waited := map[string]bool{}
	for _, w := range waits {
		waited[w.c] = true
	}
	why := make([]string, 0, len(waits))
	for _, w := range waits {
		switch {
		case w.ahead == "":
			why = append(why, w.reason)
		case waited[w.ahead]:
			why = append(why, fmt.Sprintf("%s, and its release waits as well, see %s)", w.reason, w.ahead))
		default:
			why = append(why, w.reason+", in a later batch)")
		}
	}
	return batch, why, uncompiled
}

// FabricRolloutReconciler runs the staged rollout of each Fabric with
// spec.rollout. It decides which switches the SwitchConfig compiler may
// write a held revision for, and records every decision in the Fabric's
// status; it holds no state of its own.
type FabricRolloutReconciler struct {
	client.Client
	// APIReader confirms, without the cache, that a released revision was
	// never sent before the rollout lets the switch leave its batch.
	// Defaults to Client.
	APIReader client.Reader
	// DeliversSwitchConfig is set when the manager's compiler delivers each
	// SwitchConfig itself (--deliver-switchconfig). The compiler then sends
	// nothing to a switch whose newer revision is held, so a released
	// revision that a newer one supersedes after it was written cannot
	// converge: if it was never sent, the switch leaves its batch; if it was
	// sent, the rollout pauses with reason Superseded at once. A switchlet
	// switch is waited for as without it: writing its SwitchConfig delivers
	// it.
	DeliversSwitchConfig bool
	// Namespace holds the SwitchConfigs. Defaults to sonic-switches.
	Namespace string
	// Now returns the current time. Defaults to time.Now.
	Now func() time.Time
}

// +kubebuilder:rbac:groups=sonic.k8c.io,resources=fabrics,verbs=get;list;watch
// +kubebuilder:rbac:groups=sonic.k8c.io,resources=fabrics/status,verbs=get;update;patch
// +kubebuilder:rbac:groups=sonic.k8c.io,resources=switches,verbs=get;list;watch
// +kubebuilder:rbac:groups=sonic.k8c.io,resources=switchconfigs,verbs=get;list;watch
// +kubebuilder:rbac:groups=sonic.k8c.io,resources=switchmlags,verbs=get;list;watch

func (r *FabricRolloutReconciler) namespace() string {
	if r.Namespace == "" {
		return api.SwitchConfigNamespace
	}
	return r.Namespace
}

func (r *FabricRolloutReconciler) now() time.Time {
	if r.Now == nil {
		return time.Now()
	}
	return r.Now()
}

func (r *FabricRolloutReconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	fabric := &api.Fabric{}
	if err := r.Get(ctx, req.NamespacedName, fabric); err != nil {
		return ctrl.Result{}, client.IgnoreNotFound(err)
	}
	if fabric.Spec.Rollout == nil || !fabric.DeletionTimestamp.IsZero() {
		if fabric.Status.Rollout == nil || !fabric.DeletionTimestamp.IsZero() {
			return ctrl.Result{}, nil
		}
		fabric.Status.Rollout = nil
		return ctrl.Result{}, client.IgnoreNotFound(r.Status().Update(ctx, fabric))
	}
	in := rolloutInput{
		fabric: fabric.Name, spec: fabric.Spec.Rollout, now: r.now(), push: r.DeliversSwitchConfig,
		members: map[string]*api.Switch{}, configs: map[string]*api.SwitchConfig{}, peers: map[string][]string{}, inputs: map[string]string{},
	}
	switches := &api.SwitchList{}
	if err := r.List(ctx, switches, client.MatchingLabels{api.FabricLabel: fabric.Name}); err != nil {
		return ctrl.Result{}, err
	}
	for i := range switches.Items {
		if sw := &switches.Items[i]; sw.DeletionTimestamp.IsZero() {
			in.members[sw.Name] = sw
		}
	}
	configs := &api.SwitchConfigList{}
	if err := r.List(ctx, configs, client.InNamespace(r.namespace())); err != nil {
		return ctrl.Result{}, err
	}
	for i := range configs.Items {
		if sc := &configs.Items[i]; in.members[sc.Name] != nil {
			in.configs[sc.Name] = sc
		}
	}
	// The same objects, read through the same cache, that the compiler
	// compiles: a digest that differs from the one recorded on the Switch
	// means the compiler has not reached the switch's current inputs.
	sources, err := listCompileSources(ctx, r.Client, newStepReader(r.reader()), func(sw string) bool { return in.members[sw] != nil })
	if err != nil {
		return ctrl.Result{}, err
	}
	for name := range in.members {
		var supported []int32
		if sc := in.configs[name]; sc != nil {
			supported = sc.Status.SupportedSchemaVersions
		}
		version, _ := selectSchemaVersion(supported)
		in.inputs[name] = compileInputs(version, sources[name])
	}
	mlags := &api.SwitchMLAGList{}
	if err := r.List(ctx, mlags); err != nil {
		return ctrl.Result{}, err
	}
	for _, m := range mlags.Items {
		a, b := m.Spec.SwitchRef.Name, m.Spec.PeerSwitchRef.Name
		in.peers[a] = append(in.peers[a], b)
		in.peers[b] = append(in.peers[b], a)
	}

	if err := r.confirmUnsent(ctx, &in, fabric.Status.Rollout); err != nil {
		return ctrl.Result{}, err
	}
	next, requeue := stepRollout(in, fabric.Status.Rollout)
	if !reflect.DeepEqual(fabric.Status.Rollout, next) {
		fabric.Status.Rollout = next
		// Update, not patch: the resourceVersion makes a decision based on
		// an outdated status fail instead of overwriting a newer one.
		if err := r.Status().Update(ctx, fabric); err != nil {
			if apierrors.IsConflict(err) {
				return ctrl.Result{Requeue: true}, nil
			}
			return ctrl.Result{}, fmt.Errorf("update Fabric rollout status: %w", err)
		}
	}
	return ctrl.Result{RequeueAfter: requeue}, nil
}

// stepReader serves repeated Gets of one object within one rollout step
// from the first read, so that an object the inputs of many switches refer
// to (a Subnet of their mappings) is read without the cache only once per
// step. NotFound is remembered too; other errors are not.
type stepReader struct {
	client.Reader
	got map[string]client.Object
	err map[string]error
}

func newStepReader(r client.Reader) *stepReader {
	return &stepReader{Reader: r, got: map[string]client.Object{}, err: map[string]error{}}
}

func (r *stepReader) Get(ctx context.Context, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
	k := fmt.Sprintf("%T/%s", obj, key)
	if o, ok := r.got[k]; ok {
		reflect.ValueOf(obj).Elem().Set(reflect.ValueOf(o.DeepCopyObject()).Elem())
		return nil
	}
	if err, ok := r.err[k]; ok {
		return err
	}
	if err := r.Reader.Get(ctx, key, obj, opts...); err != nil {
		if apierrors.IsNotFound(err) {
			r.err[k] = err
		}
		return err
	}
	r.got[k] = obj.DeepCopyObject().(client.Object)
	return nil
}

func (r *FabricRolloutReconciler) reader() client.Reader {
	if r.APIReader != nil {
		return r.APIReader
	}
	return r.Client
}

// confirmUnsent rereads, without the cache, each switch of the batch that
// the cache shows with a release the manager has not sent: a superseded
// revision that was never sent, or a release that withdrawUnsent may take
// out of the batch (not written yet, or written and not sent, #156). A
// switch whose revision was sent in the meantime then neither leaves its
// batch nor has its release withdrawn after the delivery recorded and sent
// it.
func (r *FabricRolloutReconciler) confirmUnsent(ctx context.Context, in *rolloutInput, st *api.FabricRolloutStatus) error {
	if !in.push || st == nil {
		return nil
	}
	for _, rel := range st.Batch {
		sw, sc := in.members[rel.Switch], in.configs[rel.Switch]
		if sw == nil || sc == nil || !in.pushedSinceRelease(sw, rel) {
			continue
		}
		unsent := !switchConfigSent(sc)
		superseded := unsent && supersededWritten(sw, sc, rel.Revision, in.fabric)
		// The cases of withdrawUnsent: the compiler holds the release (the
		// cached SwitchConfig may predate the generation that carries it), or
		// wrote it and the cache shows it unsent.
		withdrawable := !rel.Joined && (pendingRevision(sw, in.fabric) == rel.Revision ||
			(unsent && sw.Status.SwitchConfigRevision == rel.Revision && switchConfigRevision(&sc.Spec) == rel.Revision))
		if !superseded && !withdrawable {
			continue
		}
		freshSC, freshSW := &api.SwitchConfig{}, &api.Switch{}
		if err := r.reader().Get(ctx, client.ObjectKeyFromObject(sc), freshSC); err != nil {
			if apierrors.IsNotFound(err) {
				continue
			}
			return err
		}
		if err := r.reader().Get(ctx, client.ObjectKeyFromObject(sw), freshSW); err != nil {
			if apierrors.IsNotFound(err) {
				continue
			}
			return err
		}
		// The compiler clears the pending revision before it sends the
		// current generation again, so the Switch is read last: a pending
		// revision still recorded then means nothing was sent before the
		// SwitchConfig was read.
		in.configs[rel.Switch], in.members[rel.Switch] = freshSC, freshSW
	}
	return nil
}

func (r *FabricRolloutReconciler) SetupWithManager(mgr ctrl.Manager) error {
	switchFabric := func(sw *api.Switch) []reconcile.Request {
		if name := sw.Labels[api.FabricLabel]; name != "" {
			return []reconcile.Request{{NamespacedName: client.ObjectKey{Name: name}}}
		}
		return nil
	}
	bySwitchName := func(ctx context.Context, names ...string) []reconcile.Request {
		var reqs []reconcile.Request
		for _, name := range names {
			sw := &api.Switch{}
			if err := r.Get(ctx, client.ObjectKey{Name: name}, sw); err == nil {
				reqs = append(reqs, switchFabric(sw)...)
			}
		}
		return reqs
	}
	return ctrl.NewControllerManagedBy(mgr).Named("fabricrollout").
		For(&api.Fabric{}, builder.WithPredicates(predicate.GenerationChangedPredicate{})).
		// Old and new objects are both mapped, so a switch that moves to
		// another fabric updates both.
		Watches(&api.Switch{}, handler.EnqueueRequestsFromMapFunc(func(_ context.Context, obj client.Object) []reconcile.Request {
			return switchFabric(obj.(*api.Switch))
		})).
		Watches(&api.SwitchConfig{}, handler.EnqueueRequestsFromMapFunc(func(ctx context.Context, obj client.Object) []reconcile.Request {
			if obj.GetNamespace() != r.namespace() {
				return nil
			}
			return bySwitchName(ctx, obj.GetName())
		})).
		Watches(&api.SwitchMLAG{}, handler.EnqueueRequestsFromMapFunc(func(ctx context.Context, obj client.Object) []reconcile.Request {
			m := obj.(*api.SwitchMLAG)
			return bySwitchName(ctx, m.Spec.SwitchRef.Name, m.Spec.PeerSwitchRef.Name)
		})).
		Complete(r)
}

// rolloutSummary is the reason text of a held revision.
func rolloutSummary(fabric, revision string) string {
	return fmt.Sprintf("revision %s waits for its batch in the staged rollout of Fabric %s", revision, fabric)
}

// release picks the next batch from the candidates, or returns why it
// waits; the switches of the stage held back because a switch is not
// compiled yet, with the reason, when it released a batch all the same; and
// when the step must run again, or 0.
func (in *rolloutInput) release(st *api.FabricRolloutStatus, names, candidates []string, stages []labels.Selector, spines labels.Selector) (*rolloutWait, []string, time.Duration) {
	first := len(stages)
	for _, c := range candidates {
		first = min(first, in.stageOf(c, stages))
	}
	if lagging := in.notCompiled(names, stages, first); len(lagging) > 0 {
		// A switch of this or an earlier stage may still get a change:
		// releasing now could update a later stage first.
		return &rolloutWait{api.FabricRolloutProgressing, api.FabricRolloutReasonWaitingForCompile,
			fmt.Sprintf("Batch %d waits until the compiler has compiled %s against the current inputs", st.BatchNumber+1, summarizeIDs(lagging))}, nil, 0
	}
	if settled := in.newestPending().Add(in.settle()); in.now.Before(settled) {
		return &rolloutWait{api.FabricRolloutProgressing, api.FabricRolloutReasonSettling,
			fmt.Sprintf("Batch %d waits until no new revision was held for %s", st.BatchNumber+1, in.settle())}, nil, settled.Sub(in.now) + time.Second
	}
	batch, why, uncompiled := selectBatch(*in, st, candidates, first, stages, spines)
	switch {
	case len(batch) > 0:
	case len(uncompiled) > 0:
		return &rolloutWait{api.FabricRolloutProgressing, api.FabricRolloutReasonWaitingForCompile,
			fmt.Sprintf("Batch %d waits until the compiler has compiled %s against the current inputs: %s", st.BatchNumber+1, summarizeIDs(uncompiled), summarizeIDs(why))}, nil, 0
	default:
		return &rolloutWait{api.FabricRolloutPaused, api.FabricRolloutReasonBlocked,
			fmt.Sprintf("Batch %d waits: %s. This clears when the switch named in parentheses applies its revision, when a newer revision is compiled for it (for example by reverting the change), or when it leaves the fabric or its SwitchMLAG is removed", st.BatchNumber+1, summarizeIDs(why))}, nil, 0
	}
	st.Batch = batch
	// A stalled switch released again is tracked by its batch.
	st.Stalled = slices.DeleteFunc(st.Stalled, func(name string) bool { return inBatch(st, name) })
	st.BatchNumber++
	st.BatchStartedAt = &metav1.Time{Time: in.now}
	var held []string
	if len(uncompiled) > 0 {
		held = why
	}
	return nil, held, in.deadline() + time.Second
}
