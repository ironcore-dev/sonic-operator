// SPDX-License-Identifier: Apache-2.0
package controller

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"slices"
	"sort"
	"strings"
	"time"

	api "github.com/kubermatic-labs/sonic-operator/api/v1alpha1"
	"github.com/kubermatic-labs/sonic-operator/internal/artifact"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/util/validation"
	"k8s.io/client-go/tools/events"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	"sigs.k8s.io/controller-runtime/pkg/log"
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
	// Recorder reports status writes the API server rejects. Optional.
	Recorder events.EventRecorder
}

// statusRejected emits an Event when the API server refuses a status write as
// invalid. On API servers without CRD validation ratcheting, a rollout stored
// before a schema rule it breaks (an empty spineSelector) has every status
// write rejected, so the status cannot show why.
func (r *ArtifactRolloutReconciler) statusRejected(ro *api.SwitchArtifactRollout, err error) {
	if err != nil && apierrors.IsInvalid(err) && r.Recorder != nil {
		r.Recorder.Eventf(ro, nil, corev1.EventTypeWarning, "StatusRejected", "UpdateStatus", "the API server rejected the status: %s. Fix the spec (for example an empty spineSelector) so that it passes the current schema", truncateMessage(err.Error()))
	}
}

// +kubebuilder:rbac:groups=sonic.k8c.io,resources=switchartifactrollouts,verbs=get;list;watch
// +kubebuilder:rbac:groups=sonic.k8c.io,resources=switchartifactrollouts/status,verbs=get;update;patch
// +kubebuilder:rbac:groups=sonic.k8c.io,resources=switchartifacts,verbs=get;list;watch;create;update
// +kubebuilder:rbac:groups=sonic.k8c.io,resources=switches,verbs=get;list;watch
// +kubebuilder:rbac:groups=sonic.k8c.io,resources=switchmlags,verbs=get;list;watch
// +kubebuilder:rbac:groups=events.k8s.io,resources=events,verbs=create;patch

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
	// The spine and MLAG groups cover every Switch, selected or not: a spine
	// or an MLAG peer outside this rollout is changed by another
	// SwitchArtifact just the same.
	*artifactGroups
	// children are this rollout's SwitchArtifacts by switch, also of
	// switches that left the selection.
	children map[string]*api.SwitchArtifact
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

// artifactChanging is true when the SwitchArtifact has not been observed at
// its generation or is neither confirmed nor rolled back: its switch may be
// changing.
func artifactChanging(a *api.SwitchArtifact) bool {
	return a.Status.ObservedGeneration != a.Generation || !artifactConfirmed(a) && !artifactRolledBack(a)
}

// artifactLastSettled is true when the switch last confirmed or rolled back
// the SwitchArtifact's current generation. The artifact controller resets
// the reported phase when the Switch is gone, but not these generations.
func artifactLastSettled(a *api.SwitchArtifact) bool {
	return artifactConfirmed(a) || artifactRolledBack(a) ||
		a.Generation > 0 && (a.Status.ConfirmedGeneration == a.Generation || a.Status.RolledBackGeneration == a.Generation)
}

// switchReports is what the artifact controller last reported for the
// SwitchArtifact's current generation when it could not go on: a refusal of
// the switch or its supervisor, or a gate. Empty otherwise.
func switchReports(a *api.SwitchArtifact) string {
	if a == nil {
		return ""
	}
	c := meta.FindStatusCondition(a.Status.Conditions, "Ready")
	if c == nil || c.Status == metav1.ConditionTrue || c.ObservedGeneration != a.Generation || c.Message == "" {
		return ""
	}
	if c.Reason != "Blocked" && c.Reason != networkReasonSwitchletRefusesPush && c.Reason != artifactReasonWaitingForGroup && c.Reason != artifactReasonTLSSecretShared {
		return ""
	}
	return c.Message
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
		if in.deleted(r) {
			p += " (SwitchArtifact " + in.rollout.Namespace + "/" + r.Artifact + " was deleted while its candidate may be in flight; its groups are held until spec.resume)"
		} else if r.Message != "" && r.Reason == "" {
			p += " (last write error: " + r.Message + ")"
		}
		if c := in.children[r.Switch]; c != nil && r.Reason == "" && in.childRevision(r.Switch) == r.Revision && !artifactConfirmed(c) {
			if why := switchReports(c); why != "" {
				p += " (SwitchArtifact reports: " + truncateMessage(why) + ")"
			}
		}
		parts = append(parts, p)
	}
	return strings.Join(parts, ", ")
}

func (in *artifactRolloutInput) pauseOnFailure() bool {
	return in.rollout.Spec.PauseOnFailure == nil || *in.rollout.Spec.PauseOnFailure
}

// deleted is true for a release whose SwitchArtifact was written and is gone.
func (in *artifactRolloutInput) deleted(r api.SwitchArtifactRolloutRelease) bool {
	return r.Written && !in.names[in.rollout.Namespace+"/"+r.Artifact]
}

func (in *artifactRolloutInput) deadline() time.Duration {
	return artifactRolloutDeadline(&in.rollout.Spec)
}

func artifactRolloutDeadline(spec *api.SwitchArtifactRolloutSpec) time.Duration {
	if s := spec.ProgressDeadlineSeconds; s > 0 {
		return time.Duration(s) * time.Second
	}
	return 900 * time.Second
}

func (in *artifactRolloutInput) batchSize() int {
	return int(max(in.rollout.Spec.BatchSize, 1))
}

// artifactRolloutSticky is true for a pause that only a resume ends. An
// invalid spec reported during such a pause keeps its reason, with phase
// Degraded (see recordInvalid).
func artifactRolloutSticky(st *api.SwitchArtifactRolloutStatus) bool {
	return (st.Phase == api.ArtifactRolloutPaused || st.Phase == api.ArtifactRolloutDegraded) && (st.Reason == api.ArtifactRolloutReasonFailed || st.Reason == api.ArtifactRolloutReasonDeadlineExceeded)
}

// artifactRolloutStillPaused separates the invalid-spec report from the pause
// message it keeps.
const artifactRolloutStillPaused = "; the rollout stays paused: "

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
	} else if st.Phase == api.ArtifactRolloutDegraded {
		// The spec is valid again: back to the pause it interrupted.
		st.Phase = api.ArtifactRolloutPaused
		if i := strings.Index(st.Message, artifactRolloutStillPaused); i >= 0 {
			st.Message = st.Message[i+len(artifactRolloutStillPaused):]
		}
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
		// The resume acknowledges the releases whose SwitchArtifact was
		// deleted in flight: they are no longer waited for.
		kept := st.Stalled[:0:0]
		for _, r := range st.Stalled {
			if !in.deleted(r) {
				kept = append(kept, r)
			}
		}
		st.Stalled = kept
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
		if in.deleted(r) {
			// Deleted in flight: nothing reports when the switch settles,
			// so it is waited for until spec.resume.
			stalled = append(stalled, r)
			continue
		}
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
	var deleted []api.SwitchArtifactRolloutRelease
	for _, r := range st.Batch {
		if in.deleted(r) {
			// Written and then deleted: the switch may still run the
			// candidate, and nothing reports when it settles. Waited for in
			// the batch until the progress deadline, then in status.stalled
			// until spec.resume; never recreated (a new SwitchArtifact has a
			// UID the switch refuses).
			if pastDeadline {
				deleted = append(deleted, r)
				st.Stalled = appendBounded(st.Stalled, r)
				continue
			}
			batch = append(batch, r)
			continue
		}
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
		r.Message, r.Written = "", true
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
	if len(deleted) > 0 {
		pauseArtifactRollout(&st, sticky, api.ArtifactRolloutReasonDeadlineExceeded, fmt.Sprintf("not confirmed within %s: %s. Check that the switches settled (confirmed or rolled back), then set spec.resume to continue", in.deadline(), in.describe(deleted)))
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
			c := in.children[sw]
			if artifactConfirmed(c) {
				updated++
				continue
			}
			// Declares the revision, unconfirmed and tracked nowhere: a write
			// the client saw fail that the server committed later, or a
			// SwitchArtifact handed over mid-flight. Not complete: tracked as
			// stalled until it is confirmed or rolls back.
			rev := in.childRevision(sw)
			if !inBatch[sw] && findRelease(st.Stalled, sw, rev) < 0 && findRelease(st.Failed, sw, rev) < 0 {
				st.Stalled = appendBounded(st.Stalled, api.SwitchArtifactRolloutRelease{Switch: sw, Artifact: c.Name, Revision: rev, Written: true,
					Spine: c.Annotations[api.SwitchArtifactSpineAnnotation] == "true", MLAGGroup: c.Annotations[api.SwitchArtifactMLAGGroupAnnotation]})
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
		release = append(release, api.SwitchArtifactRolloutRelease{Switch: sw, Artifact: name, Revision: in.revision, Spine: in.selectorSpine[sw], MLAGGroup: in.mlagGroup(sw)})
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

// gate applies the rule of MLAG pairs and spines to a release of this
// rollout (see artifactGroups.waitFor).
//
// Two rollouts that each select one member of a group do not race: the
// controller runs with one worker, and a SwitchArtifact written by one
// rollout's step has an unobserved generation when the next step reads it
// without the cache.
func (in *artifactRolloutInput) gate(sw string, picked map[string]bool) string {
	return in.waitFor(sw, picked, nil)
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
		if errors.Is(err, reconcile.TerminalError(nil)) {
			return ctrl.Result{}, r.recordInvalid(ctx, ro, err)
		}
		return ctrl.Result{}, err
	}
	next, writes, requeue := stepArtifactRollout(in, ro.Status)
	next.ObservedGeneration = ro.Generation
	if len(next.Stalled) >= artifactRolloutMaxList {
		// appendBounded drops the oldest entries beyond this: a dropped
		// release is no longer waited for, nor held in flight if its
		// SwitchArtifact was deleted.
		log.FromContext(ctx).Info("status.stalled is full; the oldest entries are dropped", "limit", artifactRolloutMaxList)
	}
	if !reflect.DeepEqual(ro.Status, next) {
		ro.Status = next
		// Update, not patch: the resourceVersion makes a decision based on an
		// outdated status fail instead of overwriting a newer one. The batch is
		// recorded before any SwitchArtifact is written.
		if err := r.Status().Update(ctx, ro); err != nil {
			r.statusRejected(ro, err)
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
				r.statusRejected(ro, r.Status().Update(ctx, ro))
			}
			return ctrl.Result{}, err
		}
	}
	if len(refused) > 0 {
		return ctrl.Result{Requeue: true}, r.recordRefused(ctx, ro, in, refused)
	}
	return ctrl.Result{RequeueAfter: requeue}, nil
}

// recordInvalid reports a spec the rollout cannot apply as Degraded. A pause
// that only a resume ends keeps its reason, so that fixing the spec does not
// end it.
func (r *ArtifactRolloutReconciler) recordInvalid(ctx context.Context, ro *api.SwitchArtifactRollout, cause error) error {
	if inner := errors.Unwrap(cause); inner != nil {
		cause = inner
	}
	st := ro.Status.DeepCopy()
	msg := "the spec cannot be applied, fix it: " + cause.Error()
	if artifactRolloutSticky(&ro.Status) {
		prev := st.Message
		if i := strings.Index(prev, artifactRolloutStillPaused); i >= 0 {
			prev = prev[i+len(artifactRolloutStillPaused):]
		}
		msg += artifactRolloutStillPaused + prev
	} else {
		st.Reason = api.ArtifactRolloutReasonInvalidSpec
	}
	st.Phase, st.Message = api.ArtifactRolloutDegraded, truncateMessage(msg)
	st.ObservedGeneration = ro.Generation
	if reflect.DeepEqual(&ro.Status, st) {
		return nil
	}
	ro.Status = *st
	if err := r.Status().Update(ctx, ro); err != nil && !apierrors.IsConflict(err) {
		r.statusRejected(ro, err)
		return fmt.Errorf("update SwitchArtifactRollout status: %w", err)
	}
	return nil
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
		r.statusRejected(ro, err)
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
	// The groups go with the SwitchArtifact: the gate reads them from it for
	// as long as it exists, whatever happens to this rollout's selectors or
	// to the SwitchMLAG.
	annotate := func(c *api.SwitchArtifact) {
		if c.Annotations == nil {
			c.Annotations = map[string]string{}
		}
		c.Annotations[api.SwitchArtifactRolloutRevisionAnnotation] = w.Revision
		if in.selectorSpine[w.Switch] {
			c.Annotations[api.SwitchArtifactSpineAnnotation] = "true"
		} else {
			delete(c.Annotations, api.SwitchArtifactSpineAnnotation)
		}
		if g := in.mlagGroup(w.Switch); g != "" {
			c.Annotations[api.SwitchArtifactMLAGGroupAnnotation] = g
		} else {
			delete(c.Annotations, api.SwitchArtifactMLAGGroupAnnotation)
		}
	}
	if c := in.children[w.Switch]; c != nil {
		c = c.DeepCopy()
		c.Spec = *desired.DeepCopy()
		annotate(c)
		return r.Update(ctx, c)
	}
	c := &api.SwitchArtifact{
		ObjectMeta: metav1.ObjectMeta{
			Name: w.Artifact, Namespace: ro.Namespace,
			Labels: map[string]string{api.SwitchArtifactRolloutLabel: ro.Name},
		},
		Spec: *desired.DeepCopy(),
	}
	annotate(c)
	return r.Create(ctx, c)
}

// input reads the switches, the SwitchArtifacts and the MLAG pairs.
func (r *ArtifactRolloutReconciler) input(ctx context.Context, ro *api.SwitchArtifactRollout) (*artifactRolloutInput, error) {
	in := &artifactRolloutInput{
		now: r.now(), rollout: ro, revision: artifactRolloutRevision(&ro.Spec.Template),
		stage: map[string]int{}, children: map[string]*api.SwitchArtifact{},
		desired: map[string]*api.SwitchArtifactSpec{}, held: map[string]string{},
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
	// changes on other switches. The SwitchArtifacts too: the claim check
	// of the ArtifactReconciler reads them so, and a SwitchArtifact created
	// by the last step must not be created twice.
	if in.artifactGroups, err = readArtifactGroups(ctx, r.reader(), ro); err != nil {
		return nil, err
	}
	for i := range in.switches {
		sw := &in.switches[i]
		set := labels.Set(sw.Labels)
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

	foreign := map[string][]string{}
	for sw, list := range in.artifacts {
		for _, a := range list {
			if a.Namespace == ro.Namespace && a.Labels[api.SwitchArtifactRolloutLabel] == ro.Name && in.children[sw] == nil {
				in.children[sw] = a
				continue
			}
			foreign[sw] = append(foreign[sw], a.Namespace+"/"+a.Name)
		}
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
	return in, nil
}

// artifactGroups is what the spine and MLAG gate reads: every SwitchArtifact,
// every Switch, the spines and the MLAG pairs. The SwitchArtifactRollout
// controller gates its releases with it, and the artifact controller its
// staging, so that both apply the same groups.
type artifactGroups struct {
	switches []api.Switch
	// artifacts are all SwitchArtifacts by switch, of any namespace and
	// owner, in namespace and name order.
	artifacts map[string][]*api.SwitchArtifact
	// names holds "namespace/name" of every SwitchArtifact.
	names map[string]bool
	// exists holds the switches that have a Switch object. A SwitchArtifact
	// of any other switch is in every group: its labels and MLAG pairs are
	// unknown.
	exists map[string]bool
	// selectorSpine and mlagPeers are what the selectors and SwitchMLAGs
	// say now; a rollout records them on the SwitchArtifacts it writes.
	selectorSpine map[string]bool
	mlagPeers     map[string][]string
	// spine and peers are what the gate applies: the above, and the
	// annotations of every SwitchArtifact.
	spine map[string]bool
	peers map[string][]string
	// inflight says, by switch, why a switch whose SwitchArtifact was
	// deleted while a rollout's batch waited for it may still be changing.
	inflight map[string]string
}

// readArtifactGroups reads the groups without the cache. own, when set, is
// the rollout that asks: its spineSelector must be valid.
//
//nolint:gocyclo // One read of each kind; the rules are documented inline.
func readArtifactGroups(ctx context.Context, reader client.Reader, own *api.SwitchArtifactRollout) (*artifactGroups, error) {
	g := &artifactGroups{
		artifacts: map[string][]*api.SwitchArtifact{}, names: map[string]bool{}, exists: map[string]bool{},
		selectorSpine: map[string]bool{}, mlagPeers: map[string][]string{},
		spine: map[string]bool{}, peers: map[string][]string{}, inflight: map[string]string{},
	}
	var spines []labels.Selector
	if own != nil {
		if own.Spec.SpineSelector == nil {
			return nil, reconcile.TerminalError(fmt.Errorf("spec.spineSelector is required"))
		}
		sel, err := metav1.LabelSelectorAsSelector(own.Spec.SpineSelector)
		if err != nil {
			return nil, reconcile.TerminalError(fmt.Errorf("spec.spineSelector: %w", err))
		}
		if sel.Empty() {
			// Refused by the API server since it matches every Switch; an
			// object stored before that is not applied.
			return nil, reconcile.TerminalError(fmt.Errorf("spec.spineSelector must not be empty: it matches every Switch; for a fabric without spines select a label no Switch carries"))
		}
		spines = append(spines, sel)
	}
	// The spineSelector of every rollout, so that a switch is a spine for all
	// rollouts as soon as one of them says so.
	rollouts := &api.SwitchArtifactRolloutList{}
	if err := reader.List(ctx, rollouts); err != nil {
		return nil, err
	}
	for i := range rollouts.Items {
		o := &rollouts.Items[i]
		if (own == nil || o.UID != own.UID) && o.Spec.SpineSelector != nil {
			// An invalid selector is that rollout's error; an empty one
			// (stored before the API server refused it) makes every switch
			// a spine: the safe direction.
			if sel, err := metav1.LabelSelectorAsSelector(o.Spec.SpineSelector); err == nil {
				spines = append(spines, sel)
			}
		}
	}

	switches := &api.SwitchList{}
	if err := reader.List(ctx, switches); err != nil {
		return nil, err
	}
	g.switches = switches.Items
	for i := range switches.Items {
		sw := &switches.Items[i]
		g.exists[sw.Name] = true
		for _, sel := range spines {
			if sel.Matches(labels.Set(sw.Labels)) {
				g.selectorSpine[sw.Name] = true
				g.spine[sw.Name] = true
			}
		}
	}

	mlags := &api.SwitchMLAGList{}
	if err := reader.List(ctx, mlags); err != nil {
		return nil, err
	}
	for _, m := range mlags.Items {
		a, b := m.Spec.SwitchRef.Name, m.Spec.PeerSwitchRef.Name
		g.mlagPeers[a] = append(g.mlagPeers[a], b)
		g.mlagPeers[b] = append(g.mlagPeers[b], a)
		g.peers[a] = append(g.peers[a], b)
		g.peers[b] = append(g.peers[b], a)
	}

	artifacts := &api.SwitchArtifactList{}
	if err := reader.List(ctx, artifacts); err != nil {
		return nil, err
	}
	sort.Slice(artifacts.Items, func(i, j int) bool {
		a, b := &artifacts.Items[i], &artifacts.Items[j]
		return a.Namespace < b.Namespace || a.Namespace == b.Namespace && a.Name < b.Name
	})
	for i := range artifacts.Items {
		a := &artifacts.Items[i]
		sw := a.Spec.SwitchName
		g.artifacts[sw] = append(g.artifacts[sw], a)
		g.names[a.Namespace+"/"+a.Name] = true
		// The groups recorded when the SwitchArtifact was written still
		// hold: a rollout edited or deleted since, or a SwitchMLAG deleted
		// since, does not take the switch out of its group.
		if a.Annotations[api.SwitchArtifactSpineAnnotation] == "true" {
			g.spine[sw] = true
		}
		g.addMLAGGroup(a.Annotations[api.SwitchArtifactMLAGGroupAnnotation])
	}

	// A written release whose SwitchArtifact is gone may still be in flight:
	// nothing reports when its switch settles. It stays a member of the
	// groups recorded with the release, whatever the selectors and
	// SwitchMLAGs say now, until that rollout's spec.resume.
	for i := range rollouts.Items {
		o := &rollouts.Items[i]
		for _, b := range slices.Concat(o.Status.Batch, o.Status.Stalled) {
			if !b.Written || g.names[o.Namespace+"/"+b.Artifact] {
				continue
			}
			g.inflight[b.Switch] = fmt.Sprintf("SwitchArtifact %s/%s was deleted while rollout %s/%s waited for it, and its candidate may still be in flight; check the switch, then set spec.resume of that rollout", o.Namespace, b.Artifact, o.Namespace, o.Name)
			if b.Spine {
				g.spine[b.Switch] = true
			}
			g.addMLAGGroup(b.MLAGGroup)
		}
	}
	return g, nil
}

// addMLAGGroup makes the switches of a recorded MLAG group peers.
func (g *artifactGroups) addMLAGGroup(group string) {
	if group == "" {
		return
	}
	members := strings.Split(group, ",")
	for _, x := range members {
		for _, y := range members {
			if x != "" && y != "" && x != y {
				g.peers[x] = append(g.peers[x], y)
			}
		}
	}
}

// mlagGroup is the value of the MLAG group annotation for a switch: the
// switch and its peers from the SwitchMLAG objects, in name order.
func (g *artifactGroups) mlagGroup(sw string) string {
	if len(g.mlagPeers[sw]) == 0 {
		return ""
	}
	members := append([]string{sw}, g.mlagPeers[sw]...)
	sort.Strings(members)
	return strings.Join(slices.Compact(members), ",")
}

// group lists the other members of the switch's groups: its MLAG peers, the
// other spines if it is a spine, and every switch that has a SwitchArtifact
// but no Switch.
func (g *artifactGroups) group(sw string) []string {
	var group []string
	for _, p := range g.peers[sw] {
		if p != sw {
			group = append(group, p)
		}
	}
	if g.spine[sw] {
		for m, isSpine := range g.spine {
			if m != sw && isSpine {
				group = append(group, m)
			}
		}
	}
	for m := range g.artifacts {
		if m != sw && !g.exists[m] {
			group = append(group, m)
		}
	}
	sort.Strings(group)
	return slices.Compact(group)
}

// waitFor applies the rule of MLAG pairs and spines: no two members of a
// group in one batch (picked), and no change of a member while any
// SwitchArtifact of another member, of any rollout or owner, selected or
// not, may still be changing. The switch's own SwitchArtifacts may be
// changing: its new declaration changes nothing else. A SwitchArtifact of a
// switch without a Switch holds back every group until it was last
// confirmed or rolled back. An Observe SwitchArtifact changes nothing on its
// switch: it counts only while a Manage SwitchArtifact of the same switch is
// changing too. yield, when set, lets a SwitchArtifact that would hold back
// the change go first. It returns why the switch waits, or "".
func (g *artifactGroups) waitFor(sw string, picked map[string]bool, yield func(*api.SwitchArtifact) bool) string {
	for _, m := range g.group(sw) {
		if picked[m] {
			return "waits for the next batch: " + m + " is released in this one"
		}
		if why := g.inflight[m]; why != "" {
			return "waits for " + m + " (" + why + ")"
		}
		if why := g.blocker(m, yield); why != "" {
			return "waits for " + m + why
		}
	}
	return ""
}

// blocker returns why the SwitchArtifacts of switch m hold back a change of
// another member of its groups, or "".
func (g *artifactGroups) blocker(m string, yield func(*api.SwitchArtifact) bool) string {
	unsettled := func(a *api.SwitchArtifact) bool {
		if !g.exists[m] {
			return !artifactLastSettled(a)
		}
		return artifactChanging(a)
	}
	manageChanging := false
	for _, a := range g.artifacts[m] {
		if a.Spec.ManagementPolicy == "Manage" && unsettled(a) {
			manageChanging = true
		}
	}
	for _, a := range g.artifacts[m] {
		key := a.Namespace + "/" + a.Name
		observe := a.Spec.ManagementPolicy != "Manage"
		if observe && !manageChanging || !unsettled(a) || yield != nil && yield(a) {
			continue
		}
		switch {
		case !g.exists[m]:
			return ": Switch " + m + " does not exist; delete the SwitchArtifact " + key + " once the device is gone" + lastReported(a)
		case observe:
			return " (SwitchArtifact " + key + ": Observe declaration not running on the switch; set Manage or delete it)" + lastReported(a)
		default:
			return " (SwitchArtifact " + key + ") to be confirmed or rolled back" + lastReported(a)
		}
	}
	return ""
}

// lastReported is the Ready condition the artifact controller last wrote for
// the SwitchArtifact's current generation, for a gate message.
func lastReported(a *api.SwitchArtifact) string {
	c := meta.FindStatusCondition(a.Status.Conditions, "Ready")
	if c == nil || c.ObservedGeneration != a.Generation || c.Reason == "" {
		return ""
	}
	if c.Message == "" {
		return "; it reports " + c.Reason
	}
	return "; it reports " + c.Reason + ": " + truncateMessage(c.Message)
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
