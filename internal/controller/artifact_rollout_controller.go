// SPDX-License-Identifier: Apache-2.0
package controller

import (
	"context"
	"encoding/json"
	"fmt"
	"reflect"
	"slices"
	"sort"
	"strings"
	"time"

	api "github.com/kubermatic-labs/sonic-operator/api/v1alpha1"
	"github.com/kubermatic-labs/sonic-operator/internal/artifact"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/util/validation"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"
)

// ArtifactRolloutReconciler releases the template of a SwitchArtifactRollout
// to the SwitchArtifacts of the selected switches in batches. It never talks
// to a switch: the ArtifactReconciler stages, confirms and observes each
// SwitchArtifact, and the switch-local supervisor rolls back what is not
// confirmed. The rollout only decides when a SwitchArtifact gets the new
// declaration, and stops when a switch rolls it back.
type ArtifactRolloutReconciler struct {
	client.Client
	APIReader client.Reader
	Now       func() time.Time
}

// +kubebuilder:rbac:groups=sonic.k8c.io,resources=switchartifactrollouts,verbs=get;list;watch
// +kubebuilder:rbac:groups=sonic.k8c.io,resources=switchartifactrollouts/status,verbs=get;update;patch
// +kubebuilder:rbac:groups=sonic.k8c.io,resources=switchartifacts,verbs=get;list;watch;create;update
// +kubebuilder:rbac:groups=sonic.k8c.io,resources=switches,verbs=get;list;watch
// +kubebuilder:rbac:groups=sonic.k8c.io,resources=switchmlags,verbs=get;list;watch

const (
	artifactRolloutPoll     = 15 * time.Second
	artifactRolloutIdle     = time.Minute
	artifactRolloutMaxList  = 500
	artifactRolloutMaxNames = 10
)

func (r *ArtifactRolloutReconciler) now() time.Time {
	if r.Now != nil {
		return r.Now()
	}
	return time.Now()
}

func (r *ArtifactRolloutReconciler) reader() client.Reader {
	if r.APIReader != nil {
		return r.APIReader
	}
	return r.Client
}

// artifactRolloutRevision is a digest of the template.
func artifactRolloutRevision(t *api.SwitchArtifactTemplateSpec) string {
	data, _ := json.Marshal(t)
	return artifact.Digest(data)[:20]
}

// artifactSpecKey normalizes a SwitchArtifact spec for comparison: files are
// a map by slot, so their order does not matter.
func artifactSpecKey(spec *api.SwitchArtifactSpec) string {
	s := spec.DeepCopy()
	sort.Slice(s.Files, func(i, j int) bool { return s.Files[i].Slot < s.Files[j].Slot })
	data, _ := json.Marshal(s)
	return string(data)
}

// desiredArtifactSpec renders the template for a switch. Retained slots are
// taken from the switch's existing SwitchArtifact.
func desiredArtifactSpec(ro *api.SwitchArtifactRollout, sw string, child *api.SwitchArtifact) (*api.SwitchArtifactSpec, string) {
	t := ro.Spec.Template.DeepCopy()
	spec := &api.SwitchArtifactSpec{
		Bootstrap: t.Bootstrap, BootstrapMigrationFrom: t.BootstrapMigrationFrom, RetireLegacyHook: t.RetireLegacyHook,
		Activation: t.Activation, SwitchName: sw, Baseline: t.Baseline, ManagementPolicy: t.ManagementPolicy,
		Files: t.Files, Agent: t.Agent,
	}
	for _, slot := range ro.Spec.RetainSlots {
		found := false
		if child != nil {
			for _, f := range child.Spec.Files {
				if f.Slot == slot {
					spec.Files = append(spec.Files, *f.DeepCopy())
					found = true
				}
			}
		}
		if !found {
			return nil, fmt.Sprintf("no SwitchArtifact of the switch declares the retained slot %s", slot)
		}
	}
	return spec, ""
}

func artifactRolloutChildName(ro, sw string) (string, string) {
	name := ro + "-" + sw
	if errs := validation.IsDNS1123Subdomain(name); len(errs) > 0 {
		return "", fmt.Sprintf("SwitchArtifact name %q is not valid", name)
	}
	return name, ""
}

// artifactConfirmed is true when the switch confirmed the child's current
// declaration and reports it healthy: the identity of the generation, or of
// an earlier generation with identical content.
func artifactConfirmed(a *api.SwitchArtifact) bool {
	s := a.Status
	return s.ObservedGeneration == a.Generation && s.RecoveryPhase == "Confirmed" && s.ConfigurationVerified && s.RuntimeVerified && s.PersistenceVerified
}

// artifactRolledBack is true when the switch rolled back the child's current
// declaration.
func artifactRolledBack(a *api.SwitchArtifact) bool {
	return a.Status.ObservedGeneration == a.Generation && a.Status.RolledBackGeneration == a.Generation
}

type artifactRolloutInput struct {
	now      time.Time
	rollout  *api.SwitchArtifactRollout
	revision string
	// members are the selected switches, in name order.
	members []string
	stage   map[string]int
	// spine and peers cover every Switch, selected or not: a spine or an
	// MLAG peer outside this rollout is changed by another SwitchArtifact
	// just the same.
	spine map[string]bool
	peers map[string][]string
	// children are this rollout's SwitchArtifacts by switch, also of
	// switches that left the selection.
	children map[string]*api.SwitchArtifact
	// artifacts are all SwitchArtifacts by switch, of any namespace and owner.
	artifacts map[string][]*api.SwitchArtifact
	// exists holds the switches that have a Switch object. A SwitchArtifact
	// of any other switch is in every release group: its labels and MLAG
	// pairs are unknown.
	exists map[string]bool
	// desired is the rendered spec of each member that can be released.
	desired map[string]*api.SwitchArtifactSpec
	// held says why a member cannot be released.
	held map[string]string
}

func (in *artifactRolloutInput) isMember(sw string) bool {
	_, ok := in.stage[sw]
	return ok
}

func (in *artifactRolloutInput) childRevision(sw string) string {
	if c := in.children[sw]; c != nil {
		return c.Annotations[api.SwitchArtifactRolloutRevisionAnnotation]
	}
	return ""
}

// atRevision is true when the member's SwitchArtifact declares the current
// template.
func (in *artifactRolloutInput) atRevision(sw string) bool {
	c, d := in.children[sw], in.desired[sw]
	return c != nil && d != nil && artifactSpecKey(&c.Spec) == artifactSpecKey(d)
}

// changing is true when any SwitchArtifact of the switch, of any owner, has
// not been observed at its generation or is neither confirmed nor rolled
// back: the switch may be changing.
func (in *artifactRolloutInput) changing(sw string) string {
	for _, a := range in.artifacts[sw] {
		if a.Status.ObservedGeneration != a.Generation || !artifactConfirmed(a) && !artifactRolledBack(a) {
			return a.Namespace + "/" + a.Name
		}
	}
	return ""
}

// describe lists releases by switch, marking those that left the selection.
func (in *artifactRolloutInput) describe(list []api.SwitchArtifactRolloutRelease) string {
	parts := []string{}
	for i, r := range list {
		if i == artifactRolloutMaxNames {
			parts = append(parts, fmt.Sprintf("and %d more", len(list)-i))
			break
		}
		p := r.Switch
		if !in.isMember(r.Switch) {
			p += " (left the selection; waited for until it settles)"
		}
		if r.Message != "" && r.Reason == "" {
			p += " (last write error: " + r.Message + ")"
		}
		parts = append(parts, p)
	}
	return strings.Join(parts, ", ")
}

func (in *artifactRolloutInput) pauseOnFailure() bool {
	return in.rollout.Spec.PauseOnFailure == nil || *in.rollout.Spec.PauseOnFailure
}

func (in *artifactRolloutInput) deadline() time.Duration {
	if s := in.rollout.Spec.ProgressDeadlineSeconds; s > 0 {
		return time.Duration(s) * time.Second
	}
	return 900 * time.Second
}

func (in *artifactRolloutInput) batchSize() int {
	return int(max(in.rollout.Spec.BatchSize, 1))
}

func artifactRolloutSticky(st *api.SwitchArtifactRolloutStatus) bool {
	return st.Phase == api.ArtifactRolloutPaused && (st.Reason == api.ArtifactRolloutReasonFailed || st.Reason == api.ArtifactRolloutReasonDeadlineExceeded)
}

func findRelease(list []api.SwitchArtifactRolloutRelease, sw, revision string) int {
	for i, r := range list {
		if r.Switch == sw && (revision == "" || r.Revision == revision) {
			return i
		}
	}
	return -1
}

// appendBounded appends r and keeps at most artifactRolloutMaxList entries,
// dropping the oldest. A dropped failure may pause the rollout once more:
// the safe direction.
func appendBounded(list []api.SwitchArtifactRolloutRelease, r api.SwitchArtifactRolloutRelease) []api.SwitchArtifactRolloutRelease {
	list = append(list, r)
	if len(list) > artifactRolloutMaxList {
		list = list[len(list)-artifactRolloutMaxList:]
	}
	return list
}

func describeFailure(r api.SwitchArtifactRolloutRelease) string {
	if r.Reason == api.ArtifactRolloutFailureRejected {
		return fmt.Sprintf("SwitchArtifact %s of switch %s was refused (revision %s): %s", r.Artifact, r.Switch, r.Revision, r.Message)
	}
	return fmt.Sprintf("switch %s rolled back artifact %s (SwitchArtifact %s, revision %s)", r.Switch, r.Identity, r.Artifact, r.Revision)
}

// pause records a sticky pause; reasons found in one step are joined.
func pauseArtifactRollout(st *api.SwitchArtifactRolloutStatus, wasSticky bool, reason, message string) {
	if wasSticky && artifactRolloutSticky(st) && st.Message != "" && !strings.Contains(st.Message, message) {
		message = st.Message + "; " + message
	}
	st.Phase, st.Reason, st.Message = api.ArtifactRolloutPaused, reason, truncateMessage(message)
}

// stepArtifactRollout computes the next status from the current state. It
// returns the releases whose SwitchArtifacts must be written, in order.
//
//nolint:gocyclo // One decision sequence; each branch is covered by tests.
func stepArtifactRollout(in *artifactRolloutInput, prev api.SwitchArtifactRolloutStatus) (api.SwitchArtifactRolloutStatus, []api.SwitchArtifactRolloutRelease, time.Duration) {
	st := *prev.DeepCopy()
	st.Revision = in.revision
	spec := &in.rollout.Spec
	sticky := artifactRolloutSticky(&prev)
	if !sticky {
		st.Phase, st.Reason, st.Message = "", "", ""
	}

	// Operator actions. A resume ends an abort.
	if spec.Abort != "" && spec.Abort != st.ObservedAbort {
		st.ObservedAbort = spec.Abort
		st.Aborted = true
		for _, r := range st.Batch {
			st.Stalled = appendBounded(st.Stalled, r)
		}
		st.Batch = nil
	}
	if spec.Resume != "" && spec.Resume != st.ObservedResume {
		st.ObservedResume = spec.Resume
		st.Aborted = false
		sticky = false
		st.Phase, st.Reason, st.Message = "", "", ""
		for _, r := range st.Batch {
			st.Stalled = appendBounded(st.Stalled, r)
		}
		st.Batch = nil
	}

	// Failures stay recorded until the switch leaves or gets another
	// revision; a refused write only while its revision is current.
	failed := st.Failed[:0:0]
	for _, f := range st.Failed {
		if !in.isMember(f.Switch) {
			continue
		}
		if f.Reason == api.ArtifactRolloutFailureRejected {
			if f.Revision != in.revision {
				continue
			}
		} else if in.childRevision(f.Switch) != f.Revision {
			continue
		}
		failed = append(failed, f)
	}
	st.Failed = failed

	var newFailures []api.SwitchArtifactRolloutRelease
	fail := func(r api.SwitchArtifactRolloutRelease) {
		c := in.children[r.Switch]
		r.Reason, r.Identity, r.Message = api.ArtifactRolloutFailureRolledBack, c.Status.Identity, ""
		if findRelease(st.Failed, r.Switch, r.Revision) >= 0 {
			return
		}
		st.Failed = appendBounded(st.Failed, r)
		newFailures = append(newFailures, r)
	}
	// written is true when the release's SwitchArtifact carries it.
	written := func(r api.SwitchArtifactRolloutRelease) bool {
		return in.children[r.Switch] != nil && in.childRevision(r.Switch) == r.Revision
	}

	// A released switch that left the selection (or whose Switch was deleted)
	// is kept until its SwitchArtifact settles: it may still be changing.
	stalled := st.Stalled[:0:0]
	for _, r := range st.Stalled {
		if !written(r) || artifactConfirmed(in.children[r.Switch]) {
			continue
		}
		if artifactRolledBack(in.children[r.Switch]) {
			fail(r)
			continue
		}
		stalled = append(stalled, r)
	}
	st.Stalled = stalled

	var writes, retry []api.SwitchArtifactRolloutRelease
	var expired, unwritten []api.SwitchArtifactRolloutRelease
	batch := st.Batch[:0:0]
	pastDeadline := st.BatchStartedAt != nil && !in.now.Before(st.BatchStartedAt.Add(in.deadline()))
	for _, r := range st.Batch {
		if !written(r) {
			// Released, not written yet (the manager stopped in between, or
			// the write failed): write it now, unless the switch left, the
			// template moved on or it is held. Nothing of it reached the
			// switch, so dropping it is safe.
			if !in.isMember(r.Switch) || r.Revision != in.revision || in.held[r.Switch] != "" {
				continue
			}
			if pastDeadline {
				unwritten = append(unwritten, r)
				continue
			}
			// Decided below, after this step's failures: a recorded release
			// is written only if it would still be released now.
			retry = append(retry, r)
			continue
		}
		r.Message = ""
		c := in.children[r.Switch]
		if artifactConfirmed(c) {
			continue
		}
		if artifactRolledBack(c) {
			fail(r)
			continue
		}
		if pastDeadline {
			expired = append(expired, r)
			st.Stalled = appendBounded(st.Stalled, r)
			continue
		}
		batch = append(batch, r)
	}
	st.Batch = batch
	started := st.BatchStartedAt
	if len(st.Batch) == 0 {
		st.BatchStartedAt = nil
	}

	if len(newFailures) > 0 && in.pauseOnFailure() {
		msgs := make([]string, 0, len(newFailures))
		for _, f := range newFailures {
			msgs = append(msgs, describeFailure(f))
		}
		pauseArtifactRollout(&st, sticky, api.ArtifactRolloutReasonFailed, strings.Join(msgs, "; ")+". Fix the template or set spec.resume to continue")
		sticky = true
	}
	if len(expired) > 0 {
		pauseArtifactRollout(&st, sticky, api.ArtifactRolloutReasonDeadlineExceeded, fmt.Sprintf("not confirmed within %s: %s. Set spec.resume to continue without them", in.deadline(), in.describe(expired)))
		sticky = true
	}
	if len(unwritten) > 0 {
		pauseArtifactRollout(&st, sticky, api.ArtifactRolloutReasonDeadlineExceeded, fmt.Sprintf("SwitchArtifact not written within %s: %s. Set spec.resume to continue", in.deadline(), in.describe(unwritten)))
		sticky = true
	}
	// A release recorded in an earlier step but not written (the write failed,
	// or the manager stopped in between) passes the same checks as a new one:
	// in the gap another rollout, or a hand-written SwitchArtifact, may have
	// started changing its MLAG peer or another spine, and a failure may have
	// paused the rollout. A release that no longer passes is dropped: nothing
	// of it reached the switch, and the switch stays pending.
	if len(retry) > 0 && !sticky && !st.Aborted && !spec.Paused {
		picked := map[string]bool{}
		for _, r := range retry {
			if in.gate(r.Switch, picked) != "" {
				continue
			}
			picked[r.Switch] = true
			writes = append(writes, r)
			st.Batch = append(st.Batch, r)
		}
		if len(st.Batch) > 0 {
			// The deadline still counts from the release.
			st.BatchStartedAt = started
		}
	}

	// Pending: members whose SwitchArtifact does not declare the template.
	inBatch := map[string]bool{}
	for _, r := range st.Batch {
		inBatch[r.Switch] = true
	}
	var pending []string
	updated := int32(0)
	for _, sw := range in.members {
		if in.atRevision(sw) {
			if artifactConfirmed(in.children[sw]) {
				updated++
			}
			continue
		}
		if !inBatch[sw] {
			pending = append(pending, sw)
		}
	}
	st.PendingSwitches = int32(len(pending))
	st.UpdatedSwitches = updated
	// A failure resumed past no longer holds back its stage.
	open := []string{}
	for _, sw := range pending {
		if findRelease(st.Failed, sw, in.revision) < 0 {
			open = append(open, sw)
		}
	}
	sort.SliceStable(open, func(i, j int) bool { return in.stage[open[i]] < in.stage[open[j]] })

	requeue := artifactRolloutIdle
	if len(st.Batch) > 0 {
		requeue = artifactRolloutPoll
		if st.BatchStartedAt != nil {
			requeue = min(requeue, max(st.BatchStartedAt.Add(in.deadline()).Sub(in.now), time.Second))
		}
	}

	switch {
	case st.Aborted:
		st.Phase, st.Reason = api.ArtifactRolloutAborted, api.ArtifactRolloutReasonAborted
		st.Message = "aborted; set spec.resume to continue"
		return st, writes, requeue
	case sticky:
		return st, writes, requeue
	case spec.Paused:
		st.Phase, st.Reason, st.Message = api.ArtifactRolloutPaused, api.ArtifactRolloutReasonManual, "spec.paused is set"
		return st, writes, requeue
	case len(st.Batch) > 0:
		st.Phase, st.Reason = api.ArtifactRolloutProgressing, api.ArtifactRolloutReasonBatchReleased
		st.Message = fmt.Sprintf("batch %d waits for confirmation: %s", st.BatchNumber, in.describe(st.Batch))
		return st, writes, requeue
	}

	if len(open) == 0 {
		if len(st.Stalled) > 0 || findFailedAt(st.Failed, in.revision) {
			st.Phase, st.Reason = api.ArtifactRolloutDegraded, api.ArtifactRolloutReasonUnconverged
			st.Message = fmt.Sprintf("not confirmed: %s", in.describe(append(append([]api.SwitchArtifactRolloutRelease(nil), st.Stalled...), st.Failed...)))
			return st, writes, requeue
		}
		st.Phase, st.Reason, st.Message = api.ArtifactRolloutComplete, api.ArtifactRolloutReasonComplete, fmt.Sprintf("%d switches declare revision %s", len(in.members), in.revision)
		return st, writes, requeue
	}

	// Release the next batch from the earliest stage with open switches.
	first := in.stage[open[0]]
	picked := map[string]bool{}
	var release []api.SwitchArtifactRolloutRelease
	var held, blocked []string
	for _, sw := range open {
		if in.stage[sw] != first || len(release) == in.batchSize() {
			break
		}
		if why := in.held[sw]; why != "" {
			held = append(held, fmt.Sprintf("%s (%s)", sw, why))
			continue
		}
		if why := in.gate(sw, picked); why != "" {
			blocked = append(blocked, fmt.Sprintf("%s (%s)", sw, why))
			continue
		}
		picked[sw] = true
		var name string
		if c := in.children[sw]; c != nil {
			name = c.Name
		} else {
			name, _ = artifactRolloutChildName(in.rollout.Name, sw)
		}
		release = append(release, api.SwitchArtifactRolloutRelease{Switch: sw, Artifact: name, Revision: in.revision})
	}
	if len(release) == 0 {
		reason, parts := api.ArtifactRolloutReasonBlocked, blocked
		if len(held) > 0 {
			reason, parts = api.ArtifactRolloutReasonHeld, append(held, blocked...)
		}
		if len(parts) > artifactRolloutMaxNames {
			parts = append(parts[:artifactRolloutMaxNames], fmt.Sprintf("and %d more", len(parts)-artifactRolloutMaxNames))
		}
		st.Phase, st.Reason = api.ArtifactRolloutPaused, reason
		st.Message = truncateMessage("batch " + fmt.Sprint(st.BatchNumber+1) + " waits: " + strings.Join(parts, "; "))
		return st, writes, requeue
	}
	st.Batch = release
	st.PendingSwitches -= int32(len(release))
	// A release replaces the failure it repairs.
	failed = st.Failed[:0:0]
	for _, f := range st.Failed {
		if findRelease(release, f.Switch, "") < 0 {
			failed = append(failed, f)
		}
	}
	st.Failed = failed
	st.BatchNumber++
	t := metav1.NewTime(in.now)
	st.BatchStartedAt = &t
	st.Phase, st.Reason = api.ArtifactRolloutProgressing, api.ArtifactRolloutReasonBatchReleased
	st.Message = fmt.Sprintf("batch %d released: %s", st.BatchNumber, in.describe(release))
	return st, append(writes, release...), artifactRolloutPoll
}

func findFailedAt(list []api.SwitchArtifactRolloutRelease, revision string) bool {
	for _, f := range list {
		if f.Revision == revision {
			return true
		}
	}
	return false
}

// gate applies the rule of MLAG pairs and spines: no two members of a group
// in one batch, and none while any SwitchArtifact of another member, of any
// rollout or owner and selected or not, may still be changing. The spines
// are the switches any rollout's spineSelector matches; a switch that has a
// SwitchArtifact but no Switch is in every group. The switch's
// own SwitchArtifact may be changing: its new declaration changes nothing
// else.
//
// Two rollouts that each select one member of a group do not race: the
// controller runs with one worker, and a SwitchArtifact written by one
// rollout's step has an unobserved generation when the next step reads it
// without the cache.
func (in *artifactRolloutInput) gate(sw string, picked map[string]bool) string {
	var group []string
	for _, p := range in.peers[sw] {
		if p != sw {
			group = append(group, p)
		}
	}
	if in.spine[sw] {
		for m, isSpine := range in.spine {
			if m != sw && isSpine {
				group = append(group, m)
			}
		}
	}
	for m := range in.artifacts {
		if m != sw && !in.exists[m] {
			group = append(group, m)
		}
	}
	sort.Strings(group)
	group = slices.Compact(group)
	for _, m := range group {
		if picked[m] {
			return "waits for the next batch: " + m + " is released in this one"
		}
		if a := in.changing(m); a != "" {
			return "waits for " + m + " (SwitchArtifact " + a + ") to be confirmed or rolled back"
		}
	}
	return ""
}

func (r *ArtifactRolloutReconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	ro := &api.SwitchArtifactRollout{}
	if err := r.reader().Get(ctx, req.NamespacedName, ro); err != nil {
		return ctrl.Result{}, client.IgnoreNotFound(err)
	}
	if !ro.DeletionTimestamp.IsZero() {
		// The SwitchArtifacts stay: they carry the owner binding the switches
		// recorded.
		return ctrl.Result{}, nil
	}
	in, err := r.input(ctx, ro)
	if err != nil {
		return ctrl.Result{}, err
	}
	next, writes, requeue := stepArtifactRollout(in, ro.Status)
	next.ObservedGeneration = ro.Generation
	if !reflect.DeepEqual(ro.Status, next) {
		ro.Status = next
		// Update, not patch: the resourceVersion makes a decision based on an
		// outdated status fail instead of overwriting a newer one. The batch is
		// recorded before any SwitchArtifact is written.
		if err := r.Status().Update(ctx, ro); err != nil {
			if apierrors.IsConflict(err) {
				return ctrl.Result{Requeue: true}, nil
			}
			return ctrl.Result{}, fmt.Errorf("update SwitchArtifactRollout status: %w", err)
		}
	}
	var refused []api.SwitchArtifactRolloutRelease
	for _, w := range writes {
		if err := r.write(ctx, ro, in, w); err != nil {
			if apierrors.IsInvalid(err) || apierrors.IsForbidden(err) || apierrors.IsAlreadyExists(err) {
				w.Reason, w.Message = api.ArtifactRolloutFailureRejected, err.Error()
				if len(w.Message) > 1024 {
					w.Message = w.Message[:1021] + "..."
				}
				refused = append(refused, w)
				continue
			}
			// Keep the last error with the release; the progress deadline
			// reports it if the write never succeeds.
			if i := findRelease(ro.Status.Batch, w.Switch, w.Revision); i >= 0 {
				msg := err.Error()
				if len(msg) > 1024 {
					msg = msg[:1021] + "..."
				}
				ro.Status.Batch[i].Message = msg
				_ = r.Status().Update(ctx, ro)
			}
			return ctrl.Result{}, err
		}
	}
	if len(refused) > 0 {
		return ctrl.Result{Requeue: true}, r.recordRefused(ctx, ro, in, refused)
	}
	return ctrl.Result{RequeueAfter: requeue}, nil
}

// recordRefused takes refused writes out of the batch and records them as
// failures, pausing with pauseOnFailure.
func (r *ArtifactRolloutReconciler) recordRefused(ctx context.Context, ro *api.SwitchArtifactRollout, in *artifactRolloutInput, refused []api.SwitchArtifactRolloutRelease) error {
	st := &ro.Status
	wasSticky := artifactRolloutSticky(st)
	msgs := make([]string, 0, len(refused))
	for _, f := range refused {
		if i := findRelease(st.Batch, f.Switch, f.Revision); i >= 0 {
			st.Batch = slices.Delete(st.Batch, i, i+1)
		}
		if findRelease(st.Failed, f.Switch, f.Revision) < 0 {
			st.Failed = appendBounded(st.Failed, f)
		}
		msgs = append(msgs, describeFailure(f))
	}
	if len(st.Batch) == 0 {
		st.BatchStartedAt = nil
	}
	if in.pauseOnFailure() {
		pauseArtifactRollout(st, wasSticky, api.ArtifactRolloutReasonFailed, strings.Join(msgs, "; ")+". Fix the template or set spec.resume to continue")
	}
	if err := r.Status().Update(ctx, ro); err != nil && !apierrors.IsConflict(err) {
		return fmt.Errorf("update SwitchArtifactRollout status: %w", err)
	}
	return nil
}

// write gives the switch's SwitchArtifact the current template.
func (r *ArtifactRolloutReconciler) write(ctx context.Context, ro *api.SwitchArtifactRollout, in *artifactRolloutInput, w api.SwitchArtifactRolloutRelease) error {
	desired := in.desired[w.Switch]
	if desired == nil {
		return nil
	}
	if c := in.children[w.Switch]; c != nil {
		c = c.DeepCopy()
		c.Spec = *desired.DeepCopy()
		if c.Annotations == nil {
			c.Annotations = map[string]string{}
		}
		c.Annotations[api.SwitchArtifactRolloutRevisionAnnotation] = w.Revision
		return r.Update(ctx, c)
	}
	c := &api.SwitchArtifact{
		ObjectMeta: metav1.ObjectMeta{
			Name: w.Artifact, Namespace: ro.Namespace,
			Labels:      map[string]string{api.SwitchArtifactRolloutLabel: ro.Name},
			Annotations: map[string]string{api.SwitchArtifactRolloutRevisionAnnotation: w.Revision},
		},
		Spec: *desired.DeepCopy(),
	}
	return r.Create(ctx, c)
}

// input reads the switches, the SwitchArtifacts and the MLAG pairs.
func (r *ArtifactRolloutReconciler) input(ctx context.Context, ro *api.SwitchArtifactRollout) (*artifactRolloutInput, error) {
	in := &artifactRolloutInput{
		now: r.now(), rollout: ro, revision: artifactRolloutRevision(&ro.Spec.Template),
		stage: map[string]int{}, spine: map[string]bool{}, peers: map[string][]string{},
		children: map[string]*api.SwitchArtifact{}, artifacts: map[string][]*api.SwitchArtifact{},
		desired: map[string]*api.SwitchArtifactSpec{}, held: map[string]string{}, exists: map[string]bool{},
	}
	selector, err := metav1.LabelSelectorAsSelector(&ro.Spec.Selector)
	if err != nil {
		return nil, reconcile.TerminalError(fmt.Errorf("spec.selector: %w", err))
	}
	stages := make([]labels.Selector, len(ro.Spec.Stages))
	for i, s := range ro.Spec.Stages {
		if stages[i], err = metav1.LabelSelectorAsSelector(&s.Selector); err != nil {
			return nil, reconcile.TerminalError(fmt.Errorf("spec.stages[%d].selector: %w", i, err))
		}
	}
	// Everything is read without the cache: the decisions below gate
	// changes on other switches.
	spines, err := r.spineSelectors(ctx, ro)
	if err != nil {
		return nil, err
	}
	switches := &api.SwitchList{}
	if err := r.reader().List(ctx, switches); err != nil {
		return nil, err
	}
	for i := range switches.Items {
		sw := &switches.Items[i]
		set := labels.Set(sw.Labels)
		in.exists[sw.Name] = true
		for _, sel := range spines {
			if sel.Matches(set) {
				in.spine[sw.Name] = true
			}
		}
		if !sw.DeletionTimestamp.IsZero() || selector.Empty() || !selector.Matches(set) {
			continue
		}
		in.members = append(in.members, sw.Name)
		in.stage[sw.Name] = len(stages)
		for j, s := range stages {
			if s.Matches(set) {
				in.stage[sw.Name] = j
				break
			}
		}
	}
	sort.Strings(in.members)

	// Read the SwitchArtifacts without the cache: the claim check of the
	// ArtifactReconciler does, and a SwitchArtifact created by the last step
	// must not be created twice.
	artifacts := &api.SwitchArtifactList{}
	if err := r.reader().List(ctx, artifacts); err != nil {
		return nil, err
	}
	foreign := map[string][]string{}
	for i := range artifacts.Items {
		a := &artifacts.Items[i]
		sw := a.Spec.SwitchName
		in.artifacts[sw] = append(in.artifacts[sw], a)
		if a.Namespace == ro.Namespace && a.Labels[api.SwitchArtifactRolloutLabel] == ro.Name {
			if in.children[sw] != nil {
				foreign[sw] = append(foreign[sw], a.Namespace+"/"+a.Name)
				continue
			}
			in.children[sw] = a
			continue
		}
		foreign[sw] = append(foreign[sw], a.Namespace+"/"+a.Name)
	}
	for _, sw := range in.members {
		if f := foreign[sw]; len(f) > 0 {
			sort.Strings(f)
			in.held[sw] = "another SwitchArtifact declares the switch: " + strings.Join(f, ", ") + "; label it " + api.SwitchArtifactRolloutLabel + "=" + ro.Name + " to hand it over, or delete it"
			continue
		}
		if in.children[sw] == nil {
			if _, why := artifactRolloutChildName(ro.Name, sw); why != "" {
				in.held[sw] = why
				continue
			}
		}
		d, why := desiredArtifactSpec(ro, sw, in.children[sw])
		if why != "" {
			in.held[sw] = why
			continue
		}
		in.desired[sw] = d
	}

	mlags := &api.SwitchMLAGList{}
	if err := r.reader().List(ctx, mlags); err != nil {
		return nil, err
	}
	for _, m := range mlags.Items {
		a, b := m.Spec.SwitchRef.Name, m.Spec.PeerSwitchRef.Name
		in.peers[a] = append(in.peers[a], b)
		in.peers[b] = append(in.peers[b], a)
	}
	return in, nil
}

// spineSelectors returns the spineSelector of every rollout in the cluster, so
// that a switch is a spine for all rollouts as soon as one of them says so.
func (r *ArtifactRolloutReconciler) spineSelectors(ctx context.Context, ro *api.SwitchArtifactRollout) ([]labels.Selector, error) {
	if ro.Spec.SpineSelector == nil {
		return nil, reconcile.TerminalError(fmt.Errorf("spec.spineSelector is required"))
	}
	own, err := metav1.LabelSelectorAsSelector(ro.Spec.SpineSelector)
	if err != nil {
		return nil, reconcile.TerminalError(fmt.Errorf("spec.spineSelector: %w", err))
	}
	spines := []labels.Selector{own}
	rollouts := &api.SwitchArtifactRolloutList{}
	if err := r.reader().List(ctx, rollouts); err != nil {
		return nil, err
	}
	for i := range rollouts.Items {
		o := &rollouts.Items[i]
		if o.UID == ro.UID || !o.DeletionTimestamp.IsZero() || o.Spec.SpineSelector == nil {
			continue
		}
		if sel, err := metav1.LabelSelectorAsSelector(o.Spec.SpineSelector); err == nil {
			spines = append(spines, sel)
		}
	}
	return spines, nil
}

func (r *ArtifactRolloutReconciler) SetupWithManager(mgr ctrl.Manager) error {
	all := handler.EnqueueRequestsFromMapFunc(func(ctx context.Context, _ client.Object) []reconcile.Request {
		list := &api.SwitchArtifactRolloutList{}
		if err := mgr.GetClient().List(ctx, list); err != nil {
			return nil
		}
		reqs := make([]reconcile.Request, 0, len(list.Items))
		for _, ro := range list.Items {
			reqs = append(reqs, reconcile.Request{NamespacedName: client.ObjectKeyFromObject(&ro)})
		}
		return reqs
	})
	return ctrl.NewControllerManagedBy(mgr).For(&api.SwitchArtifactRollout{}).
		// One worker, always: the gate of one rollout reads, without the cache,
		// the SwitchArtifacts another rollout's step wrote, and that is only a
		// serial order when no two steps run at once. This also needs a single
		// active manager (--leader-elect when more than one replica runs).
		WithOptions(controller.Options{MaxConcurrentReconciles: 1}).
		// Any SwitchArtifact may conflict with a rollout's switch.
		Watches(&api.SwitchArtifact{}, all).
		Watches(&api.Switch{}, all).
		Watches(&api.SwitchMLAG{}, all).
		Complete(r)
}
