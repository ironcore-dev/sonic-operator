// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"slices"
	"sort"

	api "github.com/kubermatic-labs/sonic-operator/api/v1alpha1"
	switchutil "github.com/kubermatic-labs/sonic-operator/internal/switch_util"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/util/workqueue"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/event"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"
)

// compiledReasonRolloutPending is the Compiled reason on a Switch whose
// newer revision waits for its rollout batch.
const compiledReasonRolloutPending = "RolloutPending"

// compileInputs is a digest of what the compiled SwitchConfig of a switch
// depends on, other than the content of referenced Secrets: the schema
// version and, for each source object, its identity, generation, whether it
// is being deleted, the annotations the compiler reads and, for an
// FRRMigration, the published evidence its approval gate reads. For a
// SwitchVLANVNI that a mappingSelector of the switch may select, it also
// covers what selection reads besides the spec: whether the mapping is a
// verified Subnet product (its owner reference, name and labels and the
// Subnet's status, see verifySubnetMapping) and, for a verified one, its
// labels. The compiler records it on the Switch with each result; the
// staged rollout computes it from the same objects to tell a switch the
// compiler has not reached yet from one without a change. Only spec changes
// bump an object's generation, so the compiler's own status writes on the
// sources do not change it.
func compileInputs(schemaVersion int32, sources []compileSource) string {
	type input struct {
		Kind, Name, UID string
		Generation      int64
		Deleting        bool
		ManageAdmin     string            `json:",omitempty"`
		Evidence        string            `json:",omitempty"`
		SubnetProduct   bool              `json:",omitempty"`
		Labels          map[string]string `json:",omitempty"`
	}
	list := make([]input, 0, len(sources))
	for _, s := range sources {
		if s.Obj == nil {
			continue
		}
		in := input{
			Kind: s.Kind, Name: s.Obj.GetName(), UID: string(s.Obj.GetUID()), Generation: s.Obj.GetGeneration(),
			Deleting: !s.Obj.GetDeletionTimestamp().IsZero(), ManageAdmin: s.Obj.GetAnnotations()[interfaceManageAdminAnnotation],
		}
		if s.SubnetProduct {
			in.SubnetProduct, in.Labels = true, s.Obj.GetLabels()
		}
		if m, ok := s.Obj.(*api.SwitchFRRMigration); ok {
			st := m.Status
			sum := sha256.Sum256(st.Observed.Raw)
			in.Evidence = fmt.Sprintf("%d/%t/%t/%t/%t/%x", st.ObservedGeneration, st.Exists, st.ConfigurationVerified, st.RuntimeVerified, st.PersistenceVerified, sum[:8])
		}
		list = append(list, in)
	}
	sort.Slice(list, func(i, j int) bool {
		if list[i].Kind != list[j].Kind {
			return list[i].Kind < list[j].Kind
		}
		return list[i].Name < list[j].Name
	})
	data, err := json.Marshal(struct {
		SchemaVersion int32
		Sources       []input
	}{schemaVersion, list})
	if err != nil {
		return ""
	}
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])[:16]
}

// listCompileSources lists the compiler's source objects of the switches
// keep accepts, by switch, and verifies their selectable mappings with
// verify as the compiler does (see markSubnetProducts).
func listCompileSources(ctx context.Context, c, verify client.Reader, keep func(string) bool) (map[string][]compileSource, error) {
	out := map[string][]compileSource{}
	for _, kind := range compileSourceKinds {
		_, list := compileObjects(kind)
		if err := c.List(ctx, list); err != nil {
			return nil, fmt.Errorf("list %s: %w", kind, err)
		}
		if err := meta.EachListItem(list, func(item runtime.Object) error {
			obj := item.(client.Object)
			if sw := compileSourceSwitch(obj); sw != "" && keep(sw) {
				out[sw] = append(out[sw], compileSource{Kind: kind, Obj: obj})
			}
			return nil
		}); err != nil {
			return nil, err
		}
	}
	for sw := range out {
		if err := markSubnetProducts(ctx, verify, sw, out[sw]); err != nil {
			return nil, err
		}
	}
	return out, nil
}

// rolloutDecision returns the staged Fabric of the switch, or "", and the
// revision the compiler must hold back, or "". Without StagedRollout both
// are always empty. The first SwitchConfig of a switch has no previous
// revision to keep, so only changes are staged. With Delivery, a written
// generation that was never sent is staged like a change: it reaches the
// switch only while it is released, or while the rollout lists the switch
// as stalled, is not aborted and no agent of the switch refused a push as
// switchlet (see rolloutReleases). While the rollout is aborted every change
// and every unsent generation is held. Whether a revision is released, and the
// current SwitchConfig it replaces, are read without the cache.
func (r *SwitchConfigReconciler) rolloutDecision(ctx context.Context, sw *api.Switch, current *api.SwitchConfig, exists bool, desired *api.SwitchConfig) (string, string, error) {
	if !r.StagedRollout {
		return "", "", nil
	}
	name := sw.Labels[api.FabricLabel]
	if name == "" {
		return "", "", nil
	}
	changed := exists && !specEqual(&current.Spec, &desired.Spec)
	unsent := exists && r.unsentGeneration(sw, current)
	var reader client.Reader = r.Client
	if changed || unsent {
		reader = r.reader()
	}
	fabric := &api.Fabric{}
	if err := reader.Get(ctx, client.ObjectKey{Name: name}, fabric); err != nil {
		if apierrors.IsNotFound(err) {
			return "", "", nil
		}
		return "", "", fmt.Errorf("get Fabric %s: %w", name, err)
	}
	// A Fabric without a rollout releases everything, as no Fabric does.
	if fabric.Spec.Rollout == nil || !fabric.DeletionTimestamp.IsZero() {
		return "", "", nil
	}
	if !changed && !unsent {
		return name, "", nil
	}
	// The cache may still serve an older SwitchConfig than the compiler
	// wrote last. The revision kept is recorded on the Switch, and the
	// rollout reads a revision recorded there as written, so it must be
	// the one the switch has.
	fresh := &api.SwitchConfig{}
	if err := r.reader().Get(ctx, client.ObjectKeyFromObject(current), fresh); err != nil {
		return "", "", fmt.Errorf("get SwitchConfig %s/%s: %w", current.Namespace, current.Name, err)
	}
	*current = *fresh
	changed = !specEqual(&current.Spec, &desired.Spec)
	unsent = r.unsentGeneration(sw, current)
	if !changed && !unsent {
		return name, "", nil
	}
	// Unchanged, desired is the current spec.
	revision := switchConfigRevision(&desired.Spec)
	if rolloutReleases(fabric.Status.Rollout, sw.Name, revision, changed, current) {
		return name, "", nil
	}
	return name, revision, nil
}

// rolloutReleases reports whether the rollout status st lets the compiler
// write revision for the switch name, or, unless changed, send its written
// generation sc that was never sent (see rolloutDecision). A switch that
// joined the batch (see joinOutOfOrderApplies) was not released: the batch
// tracks it because it may be applying its generation on its own, maybe next
// to a changing member of its MLAG pair or of the spines. A stalled switch
// whose agent refused a push as switchlet (see refusesPush) is not sent its
// generation either: whether that agent still runs as switchlet is unknown,
// and a push agent would apply it next to whatever else of its groups is
// changing; the rollout releases it in a batch instead, after them (gate).
func rolloutReleases(st *api.FabricRolloutStatus, name, revision string, changed bool, sc *api.SwitchConfig) bool {
	if st == nil || st.Aborted {
		return false
	}
	released := slices.ContainsFunc(st.Batch, func(r api.FabricRolloutRelease) bool {
		return r.Switch == name && r.Revision == revision && !r.Joined
	})
	return released || (!changed && slices.Contains(st.Stalled, name) && !refusesPush(sc))
}

// rolloutHoldsSend says why the push delivery must not send the written
// generation of sc now, or "": the compiler released it from a rollout
// status it read before the delivery connected, and the rollout may have
// withdrawn the release or aborted since. The Fabric and the SwitchConfig
// are read again without the cache and decided as rolloutDecision would
// decide a written generation that was never sent. A generation the
// delivery may have sent already is retried, as by rolloutDecision. What
// remains is the time between this read and the persisted attempt.
func (r *SwitchConfigReconciler) rolloutHoldsSend(ctx context.Context, sw *api.Switch, sc *api.SwitchConfig) (string, error) {
	name := sw.Labels[api.FabricLabel]
	if !r.StagedRollout || name == "" {
		return "", nil
	}
	fresh := &api.SwitchConfig{}
	if err := r.reader().Get(ctx, client.ObjectKeyFromObject(sc), fresh); err != nil {
		return "", fmt.Errorf("get SwitchConfig %s/%s: %w", sc.Namespace, sc.Name, err)
	}
	if fresh.Generation != sc.Generation || !r.unsentGeneration(sw, fresh) {
		// A newer generation is delivered by its own round.
		return "", nil
	}
	fabric := &api.Fabric{}
	if err := r.reader().Get(ctx, client.ObjectKey{Name: name}, fabric); err != nil {
		if apierrors.IsNotFound(err) {
			return "", nil
		}
		return "", fmt.Errorf("get Fabric %s: %w", name, err)
	}
	if fabric.Spec.Rollout == nil || !fabric.DeletionTimestamp.IsZero() {
		return "", nil
	}
	revision := switchConfigRevision(&fresh.Spec)
	if rolloutReleases(fabric.Status.Rollout, sw.Name, revision, false, fresh) {
		return "", nil
	}
	return fmt.Sprintf("the %s: the rollout withdrew the release or was aborted before the generation was sent, so generation %d was not sent", rolloutSummary(name, revision), sc.Generation), nil
}

// unsentGeneration reports whether the delivery never sent a changed
// SwitchConfig generation, nor reported it applied. A switchlet switch
// watches its SwitchConfig, so for it writing a generation is sending it.
// The rollout uses the same predicate (see unsentPushGeneration).
func (r *SwitchConfigReconciler) unsentGeneration(sw *api.Switch, sc *api.SwitchConfig) bool {
	return unsentPushGeneration(r.Delivery != nil, sw, sc)
}

// holdBack keeps the switch's current SwitchConfig and Secret, sends nothing
// to the switch, and reports the held revision. The delivery is skipped as
// well: it stages the current source objects, which already carry the held
// change.
func (r *SwitchConfigReconciler) holdBack(ctx context.Context, sw *api.Switch, sources []compileSource, result compileResult, fabric, revision, inputs string, current *api.SwitchConfig) (ctrl.Result, error) {
	pending := &api.PendingSwitchConfig{Revision: revision, Fabric: fabric, Since: metav1.Now()}
	if p := sw.Status.PendingSwitchConfig; p != nil && p.Revision == revision && p.Fabric == fabric {
		pending.Since = p.Since
	}
	held := rolloutSummary(fabric, revision)
	if r.Delivery != nil {
		// No delivery round runs while the generation is held, so a refusal
		// as switchlet that a round recorded stays; it is cleared once the
		// agent answers as a push agent (#120).
		if err := r.Delivery.clearStaleRefusal(ctx, sw, current); err != nil {
			ctrl.LoggerFrom(ctx).Info("could not ask the agent whether its refusal as switchlet is stale", "switch", sw.Name, "error", err.Error())
		}
	}
	errs := []error{
		r.setSwitchRollout(ctx, sw, fabric, switchConfigRevision(&current.Spec), inputs, pending),
		r.setSwitchCompiled(ctx, sw, metav1.ConditionTrue, compiledReasonRolloutPending,
			fmt.Sprintf("The %s; SwitchConfig %s/%s keeps generation %d", held, current.Namespace, current.Name, current.Generation)),
	}
	for _, s := range sources {
		outcome, ok := result.Outcomes[sourceID(s.Kind, s.Obj.GetName())]
		if !ok {
			continue
		}
		if outcome.Compiled {
			outcome.Message = fmt.Sprintf("%s; the switch's %s", outcome.Message, held)
		}
		// Applied keeps describing the SwitchConfig the switch has.
		errs = append(errs, r.setSourceConditions(ctx, s.Obj, compiledCondition(outcome), nil))
	}
	return ctrl.Result{RequeueAfter: resyncAfter(result)}, errors.Join(errs...)
}

// pauseHolds returns the pause message when the compiler must not write
// desired because the switch is paused (spec.paused), or "". It asks only
// when desired would be a new generation: a new SwitchConfig, or a spec
// that differs from the current one. The Switch is read without the cache,
// so that a pause set just before is honoured also for a switch in
// switchlet delivery, which applies whatever generation is written.
func (r *SwitchConfigReconciler) pauseHolds(ctx context.Context, sw *api.Switch, current *api.SwitchConfig, exists bool, desired *api.SwitchConfig) (string, error) {
	if exists && specEqual(&current.Spec, &desired.Spec) {
		return "", nil
	}
	err := pausedNow(ctx, r.reader(), sw.Name)
	if held, paused := switchPaused(err); paused {
		return held, nil
	}
	return "", err
}

// pauseHold keeps the switch's current SwitchConfig and Secret while the
// switch is paused, and reports the held change with reason SwitchPaused.
// Nothing new is written for the switch, so a switchlet gets no new
// generation either. A push delivery round still runs for the current
// generation: it sends nothing new (pauseLine), but confirms a generation
// the switch applied and awaits confirmation for.
//
// Inside a Fabric with a staged rollout the held revision is recorded as
// pending, as holdBack does: the rollout releases the switch like any
// other, and a released switch that stays paused does not converge, so the
// rollout halts at its progress deadline and lists it as stalled.
func (r *SwitchConfigReconciler) pauseHold(ctx context.Context, sw *api.Switch, sources []compileSource, result compileResult, fabric, inputs string, current *api.SwitchConfig, exists bool, desired *api.SwitchConfig, held string) (ctrl.Result, error) {
	var errs []error
	keeps := "no SwitchConfig is written"
	if exists {
		keeps = fmt.Sprintf("SwitchConfig %s/%s keeps generation %d", current.Namespace, current.Name, current.Generation)
		if fabric != "" {
			revision := switchConfigRevision(&desired.Spec)
			pending := &api.PendingSwitchConfig{Revision: revision, Fabric: fabric, Since: metav1.Now()}
			if p := sw.Status.PendingSwitchConfig; p != nil && p.Revision == revision && p.Fabric == fabric {
				pending.Since = p.Since
			}
			errs = append(errs, r.setSwitchRollout(ctx, sw, fabric, switchConfigRevision(&current.Spec), inputs, pending))
		}
	}
	var report *deliveryReport
	requeue := resyncAfter(result)
	if requeue <= 0 || requeue > switchPausedRetry {
		requeue = switchPausedRetry
	}
	if exists && r.Delivery != nil && !switchutil.DeliveredBySwitchlet(sw) {
		var err error
		report, err = r.Delivery.deliverGated(ctx, current, sources, result, func(ctx context.Context, sc *api.SwitchConfig) (string, error) {
			return r.rolloutHoldsSend(ctx, sw, sc)
		})
		if err != nil {
			return ctrl.Result{}, err
		}
		errs = append(errs, r.setSwitchGenerations(ctx, sw, current))
	}
	errs = append(errs, r.setSwitchCompiled(ctx, sw, metav1.ConditionTrue, reasonSwitchPaused,
		truncateMessage(fmt.Sprintf("The compiled change is held, %s: %s", keeps, held))))
	for _, s := range sources {
		id := sourceID(s.Kind, s.Obj.GetName())
		outcome, ok := result.Outcomes[id]
		if !ok {
			continue
		}
		if outcome.Compiled {
			outcome.Message = truncateMessage(fmt.Sprintf("%s; held: Switch %s is paused (spec.paused), %s", outcome.Message, sw.Name, keeps))
		}
		var applied *metav1.Condition
		if state, delivered := report.source(id); delivered {
			applied = state.condition()
		}
		if report != nil {
			// The delivery may have updated the object since it was listed.
			if err := r.reader().Get(ctx, client.ObjectKeyFromObject(s.Obj), s.Obj); err != nil {
				errs = append(errs, client.IgnoreNotFound(err))
				continue
			}
		}
		errs = append(errs, r.setSourceConditions(ctx, s.Obj, compiledCondition(outcome), applied))
	}
	return ctrl.Result{RequeueAfter: requeue}, errors.Join(errs...)
}

// setSwitchRollout records the revision of the switch's SwitchConfig, the
// digest of the inputs it was compiled from and the held revision, if any,
// on the Switch, in one write. Outside a staged Fabric it clears them.
func (r *SwitchConfigReconciler) setSwitchRollout(ctx context.Context, sw *api.Switch, fabric, revision, inputs string, pending *api.PendingSwitchConfig) error {
	if fabric == "" {
		revision, inputs, pending = "", "", nil
	}
	if sw.Status.SwitchConfigRevision == revision && sw.Status.SwitchConfigInputs == inputs && reflect.DeepEqual(sw.Status.PendingSwitchConfig, pending) {
		return nil
	}
	original := sw.DeepCopy()
	sw.Status.SwitchConfigRevision, sw.Status.SwitchConfigInputs, sw.Status.PendingSwitchConfig = revision, inputs, pending
	if err := r.Status().Patch(ctx, sw, client.MergeFromWithOptions(original, client.MergeFromWithOptimisticLock{})); err != nil {
		return fmt.Errorf("update Switch rollout status: %w", err)
	}
	return nil
}

// recordRollout records the revision of the written SwitchConfig on the
// Switch, and clears a held one. Without StagedRollout it does nothing.
// When the compiler wrote nothing, written comes from the cache, which may
// still serve an older SwitchConfig; a revision that differs from the one
// recorded is therefore read without the cache first.
func (r *SwitchConfigReconciler) recordRollout(ctx context.Context, sw *api.Switch, fabric, inputs string, written *api.SwitchConfig) error {
	if !r.StagedRollout {
		return nil
	}
	revision := switchConfigRevision(&written.Spec)
	if fabric != "" && revision != sw.Status.SwitchConfigRevision {
		fresh := &api.SwitchConfig{}
		if err := r.reader().Get(ctx, client.ObjectKeyFromObject(written), fresh); err != nil {
			return fmt.Errorf("get SwitchConfig %s/%s: %w", written.Namespace, written.Name, err)
		}
		revision = switchConfigRevision(&fresh.Spec)
	}
	return r.setSwitchRollout(ctx, sw, fabric, revision, inputs, nil)
}

// clearRollout removes the rollout status a manager with StagedRollout
// recorded on the Switch, and marks the rollout of its Fabric inactive, once
// the manager runs without it: every revision is then written at once. With
// StagedRollout, or for a Switch without that status, it does nothing, so a
// cluster that never used staged rollout sees no new reads or writes.
func (r *SwitchConfigReconciler) clearRollout(ctx context.Context, sw *api.Switch) error {
	if r.StagedRollout || (sw.Status.SwitchConfigRevision == "" && sw.Status.SwitchConfigInputs == "" && sw.Status.PendingSwitchConfig == nil) {
		return nil
	}
	var fabrics []string
	if name := sw.Labels[api.FabricLabel]; name != "" {
		fabrics = append(fabrics, name)
	}
	if p := sw.Status.PendingSwitchConfig; p != nil && p.Fabric != "" && !slices.Contains(fabrics, p.Fabric) {
		fabrics = append(fabrics, p.Fabric)
	}
	// The Fabric first: a failure retries both, as the Switch keeps its
	// status until then.
	for _, name := range fabrics {
		if err := r.deactivateRollout(ctx, name); err != nil {
			return err
		}
	}
	return r.setSwitchRollout(ctx, sw, "", "", "", nil)
}

// deactivateRollout replaces a Fabric's rollout status with phase Inactive.
// Only the batch number and the last resume and abort values are kept, so
// that a manager started with StagedRollout again does not act on a resume
// or abort value it already acted on.
func (r *SwitchConfigReconciler) deactivateRollout(ctx context.Context, name string) error {
	fabric := &api.Fabric{}
	if err := r.reader().Get(ctx, client.ObjectKey{Name: name}, fabric); err != nil {
		if apierrors.IsNotFound(err) || meta.IsNoMatchError(err) {
			return nil
		}
		return fmt.Errorf("get Fabric %s: %w", name, err)
	}
	st := fabric.Status.Rollout
	if st == nil || st.Phase == api.FabricRolloutInactive {
		return nil
	}
	fabric.Status.Rollout = &api.FabricRolloutStatus{
		Phase: api.FabricRolloutInactive, Reason: api.FabricRolloutReasonDisabled,
		Message:     "The manager runs without --switchconfig-staged-rollout: every SwitchConfig revision is written at once",
		BatchNumber: st.BatchNumber, ObservedResume: st.ObservedResume, ObservedAbort: st.ObservedAbort,
	}
	if err := r.Status().Update(ctx, fabric); err != nil {
		return fmt.Errorf("mark the rollout of Fabric %s inactive: %w", name, err)
	}
	return nil
}

// enqueueFabricSwitches maps Fabric events to the switches the compiler
// must revisit: every member when the Fabric appears, disappears or its spec
// changes, and otherwise the members of the released batch and the stalled
// switches, before and after the change: a switch listed as stalled, or no
// longer listed, may now be sent, or held, a written generation that was
// never sent.
func (r *SwitchConfigReconciler) enqueueFabricSwitches() handler.EventHandler {
	members := func(ctx context.Context, fabric string, q workqueue.TypedRateLimitingInterface[reconcile.Request]) {
		list := &api.SwitchList{}
		if err := r.List(ctx, list, client.MatchingLabels{api.FabricLabel: fabric}); err != nil {
			return
		}
		for _, sw := range list.Items {
			q.Add(reconcile.Request{NamespacedName: client.ObjectKey{Name: sw.Name}})
		}
	}
	batch := func(obj client.Object, q workqueue.TypedRateLimitingInterface[reconcile.Request]) {
		f, ok := obj.(*api.Fabric)
		if !ok || f.Status.Rollout == nil {
			return
		}
		for _, rel := range f.Status.Rollout.Batch {
			q.Add(reconcile.Request{NamespacedName: client.ObjectKey{Name: rel.Switch}})
		}
		for _, name := range f.Status.Rollout.Stalled {
			q.Add(reconcile.Request{NamespacedName: client.ObjectKey{Name: name}})
		}
	}
	return handler.Funcs{
		CreateFunc: func(ctx context.Context, e event.CreateEvent, q workqueue.TypedRateLimitingInterface[reconcile.Request]) {
			members(ctx, e.Object.GetName(), q)
		},
		DeleteFunc: func(ctx context.Context, e event.DeleteEvent, q workqueue.TypedRateLimitingInterface[reconcile.Request]) {
			members(ctx, e.Object.GetName(), q)
		},
		UpdateFunc: func(ctx context.Context, e event.UpdateEvent, q workqueue.TypedRateLimitingInterface[reconcile.Request]) {
			if e.ObjectOld.GetGeneration() != e.ObjectNew.GetGeneration() || !slices.Equal(e.ObjectOld.GetFinalizers(), e.ObjectNew.GetFinalizers()) ||
				!e.ObjectOld.GetDeletionTimestamp().Equal(e.ObjectNew.GetDeletionTimestamp()) {
				members(ctx, e.ObjectNew.GetName(), q)
				return
			}
			batch(e.ObjectOld, q)
			batch(e.ObjectNew, q)
		},
	}
}
