// SPDX-FileCopyrightText: SAP SE or an SAP affiliate company and IronCore contributors
// SPDX-License-Identifier: Apache-2.0

package v1alpha1

import (
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
)

// FabricLabel on a Switch names the Fabric the switch belongs to. A label has
// one value, so a switch belongs to at most one Fabric.
const FabricLabel = "sonic.k8c.io/fabric"

// FabricRolloutPhase is the state of a Fabric's staged rollout.
type FabricRolloutPhase string

const (
	// FabricRolloutComplete means no switch of the fabric waits for a newer
	// SwitchConfig revision.
	FabricRolloutComplete FabricRolloutPhase = "Complete"
	// FabricRolloutProgressing means a batch is released or the next batch
	// is about to be.
	FabricRolloutProgressing FabricRolloutPhase = "Progressing"
	// FabricRolloutPaused means no further batch is released until the
	// cause clears (Manual) or an operator resumes the rollout (Failed,
	// ProgressDeadlineExceeded, Superseded).
	FabricRolloutPaused FabricRolloutPhase = "Paused"
	// FabricRolloutDegraded means no switch waits for a batch, but a switch
	// listed in status.rollout.stalled or status.rollout.failed has not
	// applied the revision it was released with.
	FabricRolloutDegraded FabricRolloutPhase = "Degraded"
	// FabricRolloutInactive means the manager runs without
	// --switchconfig-staged-rollout: every revision is written at once and
	// the rest of the status is no longer kept.
	FabricRolloutInactive FabricRolloutPhase = "Inactive"
	// FabricRolloutAborted means an operator aborted the rollout: no
	// revision is released, and no written revision that was never sent is
	// sent, until the rollout is resumed.
	FabricRolloutAborted FabricRolloutPhase = "Aborted"
)

// Reasons of a Fabric rollout phase.
const (
	FabricRolloutReasonManual           = "Manual"
	FabricRolloutReasonFailed           = "Failed"
	FabricRolloutReasonDeadlineExceeded = "ProgressDeadlineExceeded"
	FabricRolloutReasonAborted          = "Aborted"
	FabricRolloutReasonBatchReleased    = "BatchReleased"
	FabricRolloutReasonComplete         = "Complete"
	// FabricRolloutReasonSuperseded pauses a rollout whose batch has a
	// switch that was sent its released revision without applying it, and
	// whose newer revision is now held: the compiler does not send the
	// current generation again while a newer one is held, so that switch
	// cannot converge.
	FabricRolloutReasonSuperseded = "Superseded"
	// FabricRolloutReasonUnconverged is the reason of phase Degraded.
	FabricRolloutReasonUnconverged = "Unconverged"
	// FabricRolloutReasonWaitingForCompile keeps the next batch while a
	// switch of its stage or of an earlier stage has not been compiled
	// against its current inputs (Switch status.switchConfigInputs), so
	// that a change the compiler has not reached yet cannot be overtaken by
	// a later stage. The message names those switches.
	FabricRolloutReasonWaitingForCompile = "WaitingForCompile"
	// FabricRolloutReasonSettling keeps the next batch until no switch of
	// the fabric got a new pending revision for spec.rollout.settleSeconds.
	FabricRolloutReasonSettling = "Settling"
	// FabricRolloutReasonBlocked pauses a rollout whose next switches cannot
	// be released because their MLAG peer, or another spine, has not
	// applied its revision or rolled it back, and no newer revision is
	// pending for it. It clears when that switch applies its revision, when
	// a newer revision is compiled for it (that switch is then released
	// first), or when it leaves the fabric or the SwitchMLAG is removed.
	FabricRolloutReasonBlocked = "Blocked"
	// FabricRolloutReasonOutOfOrderApply pauses a rollout when the switchlet
	// of a switch applies a written generation the rollout did not release
	// (for example after the switch's spec.configDelivery changed to
	// Switchlet while its SwitchConfig carried a generation that was never
	// sent), while another member of its MLAG pair or another spine has not
	// converged, or while it takes the batch past batchSize. Resume
	// continues.
	FabricRolloutReasonOutOfOrderApply = "OutOfOrderApply"
	// FabricRolloutReasonDeliveryChanged is the earlier name of
	// FabricRolloutReasonOutOfOrderApply. A rollout a previous manager
	// paused with it stays paused until an operator resumes.
	//
	// Deprecated: the manager no longer sets it; use
	// FabricRolloutReasonOutOfOrderApply.
	FabricRolloutReasonDeliveryChanged = "DeliveryChanged"
	// FabricRolloutReasonDisabled is the reason of phase Inactive.
	FabricRolloutReasonDisabled = "StagedRolloutDisabled"
)

// FabricRolloutStage selects the switches of one rollout stage.
type FabricRolloutStage struct {
	// Name identifies the stage in status and events.
	// +required
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=63
	// +kubebuilder:validation:Pattern=`^[a-z0-9]([-a-z0-9]*[a-z0-9])?$`
	Name string `json:"name"`

	// Selector selects the switches of this stage by label. A switch belongs
	// to the first stage whose selector matches it.
	// +required
	Selector metav1.LabelSelector `json:"selector"`
}

// FabricRollout releases new SwitchConfig revisions to the switches of a
// fabric in batches. A switch whose batch is not released keeps its current
// SwitchConfig.
// +kubebuilder:validation:XValidation:rule="!has(self.stages) || self.stages.all(s, self.stages.exists_one(t, t.name == s.name))",message="stage names must be unique"
type FabricRollout struct {
	// BatchSize is the largest number of switches released together.
	// +optional
	// +kubebuilder:default=1
	// +kubebuilder:validation:Minimum=1
	// +kubebuilder:validation:Maximum=500
	BatchSize int32 `json:"batchSize,omitempty"`

	// Stages orders the rollout. Every switch of a stage is updated before
	// any switch of a later stage; switches that no stage selects come last.
	// Within a stage, switches are released in name order. A batch is
	// released only when every switch of its stage and of earlier stages
	// has been compiled against its current inputs. The two members of an
	// MLAG pair (from SwitchMLAG objects) are never released in the same
	// batch, and a switch is not released while its MLAG peer has not
	// applied its revision or rolled it back.
	// +optional
	// +kubebuilder:validation:MaxItems=16
	// +listType=atomic
	Stages []FabricRolloutStage `json:"stages,omitempty"`

	// SpineSelector selects the spines. At most one of them is released per
	// batch, and none while another spine has not applied its revision or
	// rolled it back.
	// +optional
	SpineSelector *metav1.LabelSelector `json:"spineSelector,omitempty"`

	// PauseOnFailure pauses the rollout when a switch of the fabric rolls
	// back a revision it was released with (failedGeneration), whether it
	// is in the current batch or listed as stalled. Later batches then keep
	// their previous SwitchConfig until an operator resumes the rollout; a
	// failure resumed past does not pause the rollout again. Without it a
	// failed switch is recorded and the rollout continues.
	// +optional
	// +kubebuilder:default=true
	PauseOnFailure *bool `json:"pauseOnFailure,omitempty"`

	// ProgressDeadlineSeconds is how long a batch may take to converge. A
	// batch that has not converged by then, for example because a switch is
	// unreachable, pauses the rollout with reason ProgressDeadlineExceeded
	// and lists the switches in status.rollout.stalled.
	// +optional
	// +kubebuilder:default=600
	// +kubebuilder:validation:Minimum=1
	// +kubebuilder:validation:Maximum=86400
	ProgressDeadlineSeconds int32 `json:"progressDeadlineSeconds,omitempty"`

	// SettleSeconds is how long the rollout waits, before it releases a
	// batch, after the newest pending revision of the fabric appeared. The
	// objects of one change reach the API server one by one; without this
	// wait the first switch compiled could be released before the change
	// reached an earlier stage. Objects of one change that are applied more
	// than SettleSeconds apart are two changes to the rollout.
	// +optional
	// +kubebuilder:default=10
	// +kubebuilder:validation:Minimum=0
	// +kubebuilder:validation:Maximum=3600
	SettleSeconds *int32 `json:"settleSeconds,omitempty"`

	// Paused stops the release of further batches while it is true. A batch
	// that is already released still converges.
	// +optional
	Paused bool `json:"paused,omitempty"`

	// Resume continues a rollout paused by a failure, the progress deadline
	// or a superseded revision, and ends an abort, when it is set to a new
	// value, for example a timestamp. The failed and stalled switches of the
	// current batch are left as they are.
	// +optional
	// +kubebuilder:validation:MaxLength=63
	Resume string `json:"resume,omitempty"`

	// Abort stops the rollout when it is set to a new value. Until the
	// rollout is resumed, no batch is released, including revisions compiled
	// after the abort, and no written revision that was never sent to its
	// switch is sent. Switches that were already sent their new revision
	// keep it; to undo it, revert the change and resume.
	// +optional
	// +kubebuilder:validation:MaxLength=63
	Abort string `json:"abort,omitempty"`
}

// FabricSpec defines the desired state of a Fabric. Switches join a Fabric
// with the label sonic.k8c.io/fabric=<fabric name>.
type FabricSpec struct {
	// Rollout releases new SwitchConfig revisions in batches. Without it,
	// each switch gets a new revision as soon as it is compiled. It takes
	// effect only while the manager runs with --switchconfig-staged-rollout.
	// +optional
	Rollout *FabricRollout `json:"rollout,omitempty"`
}

// FabricRolloutRelease names one switch and one revision of its SwitchConfig.
type FabricRolloutRelease struct {
	// Switch is the name of the Switch.
	// +required
	// +kubebuilder:validation:MaxLength=253
	Switch string `json:"switch"`
	// Revision is the SwitchConfig revision (see Switch
	// status.switchConfigRevision).
	// +required
	// +kubebuilder:validation:MaxLength=64
	Revision string `json:"revision"`
	// Switchlet is set, in the batch, when the Switch's spec.configDelivery
	// was Switchlet when the revision was released, or at any rollout step
	// since. A switchlet applies whatever its SwitchConfig carries, so the
	// manager can tell that a revision was never applied only for a switch
	// whose spec.configDelivery was Push throughout.
	// +optional
	Switchlet bool `json:"switchlet,omitempty"`
	// Joined is set when the rollout did not release the revision but
	// tracks the switch in the batch because it may be applying its written
	// generation on its own, outside the order of the rollout (a switchlet,
	// or an agent that refused a push as switchlet). The compiler does not
	// take such an entry as a release: it neither writes nor sends anything
	// for it.
	// +optional
	Joined bool `json:"joined,omitempty"`
	// SwitchGeneration is the Switch's metadata.generation at the release,
	// as an earlier build recorded it in the batch. It is kept in the schema
	// only so that the first rollout step of this build can read it (the
	// API server drops fields its schema does not know, also on read): a
	// release whose Switch changed since is converted to switchlet, as the
	// earlier build kept such a release in its batch, and the field is
	// cleared. This build never sets it.
	// +optional
	SwitchGeneration int64 `json:"switchGeneration,omitempty"`
}

// FabricRolloutStatus is the state of a Fabric's staged rollout. It is all
// the state the rollout has: a restarted manager continues from it.
type FabricRolloutStatus struct {
	// Phase is Complete, Progressing, Paused, Aborted, Degraded or Inactive.
	// +optional
	Phase FabricRolloutPhase `json:"phase,omitempty"`
	// Reason explains the phase.
	// +optional
	Reason string `json:"reason,omitempty"`
	// Message describes the phase for humans.
	// +optional
	Message string `json:"message,omitempty"`

	// Batch lists the switches and revisions of the current batch. The
	// compiler writes a held revision only while it is listed here. A
	// switch leaves the batch when it has applied the revision with
	// healthy conditions, when a newer revision supersedes it before the
	// revision was sent to the switch, or when it leaves the fabric.
	// +optional
	// +listType=atomic
	// +kubebuilder:validation:MaxItems=500
	Batch []FabricRolloutRelease `json:"batch,omitempty"`
	// BatchNumber counts the batches released by this Fabric.
	// +optional
	BatchNumber int64 `json:"batchNumber,omitempty"`
	// BatchStartedAt is when the current batch was released, or resumed.
	// +optional
	BatchStartedAt *metav1.Time `json:"batchStartedAt,omitempty"`

	// PendingSwitches counts the switches that wait for a newer revision.
	// +optional
	PendingSwitches int32 `json:"pendingSwitches,omitempty"`

	// Failed lists switches that rolled back the revision they were
	// released with, until the switch's revision changes or the switch
	// leaves the fabric. With failedNotListedDigest it is also the record of
	// failures already reported: a failure recorded in neither pauses the
	// rollout (with pauseOnFailure). It lists at most 500 failures;
	// failedNotListed counts the others.
	// +optional
	// +listType=atomic
	// +kubebuilder:validation:MaxItems=500
	Failed []FabricRolloutRelease `json:"failed,omitempty"`
	// FailedNotListed counts the switches that rolled back the revision
	// they were released with and do not fit into failed.
	// +optional
	FailedNotListed int32 `json:"failedNotListed,omitempty"`
	// FailedNotListedDigest is a digest of the failures counted in
	// failedNotListed (switch and revision of each). The rollout pauses
	// (with pauseOnFailure) when the failures not listed in failed differ
	// from those it recorded here, and moves a counted failure into failed
	// without pausing again while they do not.
	// +optional
	// +kubebuilder:validation:MaxLength=64
	FailedNotListedDigest string `json:"failedNotListedDigest,omitempty"`
	// Stalled lists switches that were sent a revision and have not applied
	// it, and that the rollout does not wait for: those of a batch that
	// passed the progress deadline or was paused as Superseded, those an
	// abort took out of the batch, and any other switch whose written
	// revision (other than its first) has not converged. A resume keeps
	// them here; a switch leaves the list when it applies its revision, rolls
	// it back (it is then listed in failed), is released again or leaves the
	// fabric. It lists at most 500 switches; stalledNotListed counts the
	// others.
	// +optional
	// +listType=atomic
	// +kubebuilder:validation:MaxItems=500
	Stalled []string `json:"stalled,omitempty"`
	// StalledNotListed counts the stalled switches that do not fit into
	// stalled.
	// +optional
	StalledNotListed int32 `json:"stalledNotListed,omitempty"`
	// Aborted is set by a new spec.rollout.abort value and cleared by a new
	// spec.rollout.resume value. While it is set no revision is released.
	// +optional
	Aborted bool `json:"aborted,omitempty"`

	// ObservedResume is the spec.rollout.resume value last acted on.
	// +optional
	ObservedResume string `json:"observedResume,omitempty"`
	// ObservedAbort is the spec.rollout.abort value last acted on.
	// +optional
	ObservedAbort string `json:"observedAbort,omitempty"`
}

// FabricStatus defines the observed state of a Fabric.
type FabricStatus struct {
	// Rollout reports the staged rollout. It is written only while the
	// manager runs with --switchconfig-staged-rollout and spec.rollout is set.
	// +optional
	Rollout *FabricRolloutStatus `json:"rollout,omitempty"`
}

// +kubebuilder:object:root=true
// +kubebuilder:subresource:status
// +kubebuilder:resource:scope=Cluster
// +kubebuilder:printcolumn:name="Phase",type=string,JSONPath=`.status.rollout.phase`
// +kubebuilder:printcolumn:name="Reason",type=string,JSONPath=`.status.rollout.reason`
// +kubebuilder:printcolumn:name="Batch",type=integer,JSONPath=`.status.rollout.batchNumber`
// +kubebuilder:printcolumn:name="Pending",type=integer,JSONPath=`.status.rollout.pendingSwitches`
// +kubebuilder:printcolumn:name="BatchSize",type=integer,JSONPath=`.spec.rollout.batchSize`,priority=1
// +kubebuilder:printcolumn:name="Message",type=string,JSONPath=`.status.rollout.message`,priority=1
// +kubebuilder:printcolumn:name="Age",type=date,JSONPath=`.metadata.creationTimestamp`

// Fabric groups switches for fabric-wide operations, today the staged
// rollout of SwitchConfig revisions. A Switch belongs to the Fabric named by
// its label sonic.k8c.io/fabric.
type Fabric struct {
	metav1.TypeMeta `json:",inline"`

	// metadata is a standard object metadata
	// +optional
	metav1.ObjectMeta `json:"metadata,omitempty,omitzero"`

	// spec defines the desired state of the Fabric.
	// +optional
	Spec FabricSpec `json:"spec,omitempty"`

	// status defines the observed state of the Fabric.
	// +optional
	Status FabricStatus `json:"status,omitempty,omitzero"`
}

// +kubebuilder:object:root=true

// FabricList contains a list of Fabric.
type FabricList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`
	Items           []Fabric `json:"items"`
}

func init() {
	SchemeBuilder.Register(func(s *runtime.Scheme) error {
		s.AddKnownTypes(GroupVersion, &Fabric{}, &FabricList{})
		return nil
	})
}
