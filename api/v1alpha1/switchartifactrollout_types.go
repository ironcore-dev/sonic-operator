// SPDX-License-Identifier: Apache-2.0
package v1alpha1

import (
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
)

// Labels and annotations of the SwitchArtifacts a SwitchArtifactRollout writes.
const (
	// SwitchArtifactRolloutLabel names the SwitchArtifactRollout, in the same
	// namespace, that owns a SwitchArtifact. Setting it on an existing
	// SwitchArtifact hands that SwitchArtifact over to the rollout, which
	// keeps its UID and with it the owner binding the switch recorded.
	SwitchArtifactRolloutLabel = "sonic.k8c.io/artifact-rollout"
	// SwitchArtifactRolloutRevisionAnnotation is the rollout revision a
	// SwitchArtifact was last written with.
	SwitchArtifactRolloutRevisionAnnotation = "sonic.k8c.io/artifact-rollout-revision"
	// SwitchArtifactSpineAnnotation, set to "true", marks the SwitchArtifact
	// of a spine. A rollout sets it when it writes the SwitchArtifact of a
	// switch that the spineSelector of any rollout matches. The spine and
	// MLAG gate takes the switch as a spine while any of its SwitchArtifacts
	// carries it, whatever the selectors say now: a rollout that is edited or
	// deleted while its spine is changing does not release another spine.
	SwitchArtifactSpineAnnotation = "sonic.k8c.io/artifact-spine"
	// SwitchArtifactMLAGGroupAnnotation lists, comma-separated in name order,
	// the switch of a SwitchArtifact and its MLAG peers. A rollout sets it
	// from the SwitchMLAG objects when it writes the SwitchArtifact. The gate
	// takes the switches it lists as MLAG peers, also when the SwitchMLAG is
	// gone.
	SwitchArtifactMLAGGroupAnnotation = "sonic.k8c.io/artifact-mlag-group"
)

// Phases of a SwitchArtifactRollout.
const (
	ArtifactRolloutProgressing = "Progressing"
	ArtifactRolloutPaused      = "Paused"
	ArtifactRolloutAborted     = "Aborted"
	ArtifactRolloutDegraded    = "Degraded"
	ArtifactRolloutComplete    = "Complete"
)

// Reasons of a SwitchArtifactRollout phase.
const (
	ArtifactRolloutReasonBatchReleased    = "BatchReleased"
	ArtifactRolloutReasonFailed           = "Failed"
	ArtifactRolloutReasonDeadlineExceeded = "ProgressDeadlineExceeded"
	ArtifactRolloutReasonManual           = "Manual"
	ArtifactRolloutReasonAborted          = "Aborted"
	ArtifactRolloutReasonBlocked          = "Blocked"
	ArtifactRolloutReasonHeld             = "Held"
	ArtifactRolloutReasonUnconverged      = "Unconverged"
	ArtifactRolloutReasonComplete         = "Complete"
	// ArtifactRolloutReasonInvalidSpec is the reason of a Degraded rollout
	// whose spec cannot be applied (an invalid selector).
	ArtifactRolloutReasonInvalidSpec = "InvalidSpec"
	// ArtifactRolloutFailureRolledBack is the reason of a failure whose
	// switch rolled back the declaration it was released with.
	ArtifactRolloutFailureRolledBack = "RolledBack"
	// ArtifactRolloutFailureRejected is the reason of a failure whose
	// SwitchArtifact the API server refused to write.
	ArtifactRolloutFailureRejected = "Rejected"
)

// SwitchArtifactTemplateSpec is a SwitchArtifact spec without the switch.
// The rollout writes it, with spec.switchName set, to the SwitchArtifact of
// each switch it releases.
// +kubebuilder:validation:XValidation:rule="!has(self.managementPolicy) || self.managementPolicy != 'Manage' || has(self.bootstrap)",message="Manage requires a declared immutable bootstrap baseline"
// +kubebuilder:validation:XValidation:rule="!has(self.agent) || !has(self.agent.hostConfig) || !self.agent.hostConfig || (has(self.bootstrap) && has(self.bootstrap.hostRecovery) && has(self.agent.hostGuard) && self.agent.hostGuard)",message="HostConfig requires a complete host baseline and HostGuard"
// +kubebuilder:validation:XValidation:rule="!has(self.bootstrap) || !has(self.bootstrap.hostRecovery) || (has(self.agent) && has(self.agent.hostGuard) && self.agent.hostGuard)",message="host bootstrap requires retained HostGuard"
// +kubebuilder:validation:XValidation:rule="!has(self.agent) || !has(self.agent.switchConfigTransactions) || !self.agent.switchConfigTransactions || (has(self.bootstrap) && has(self.bootstrap.hostRecovery) && self.bootstrap.hostRecovery.journalLayout == 'FleetHostV2')",message="switchConfigTransactions requires bootstrap.hostRecovery with journalLayout FleetHostV2, whose rollback watchdog watches the transaction journal; a switch bootstrapped with FleetHostV1 keeps that layout and cannot enable transactions in place (see Switches bootstrapped with FleetHostV1 in docs/usage/agent.md)"
type SwitchArtifactTemplateSpec struct {
	// +optional
	Bootstrap *ArtifactBootstrapSpec `json:"bootstrap,omitempty"`
	// BootstrapMigrationFrom is written to each SwitchArtifact as
	// spec.bootstrapMigrationFrom. The SwitchArtifact's own rules apply: a
	// SwitchArtifact whose bootstrap would change without it is refused by the
	// API server, and the rollout records that switch as failed.
	// +kubebuilder:validation:Pattern=`^[a-f0-9]{64}$`
	// +optional
	BootstrapMigrationFrom string `json:"bootstrapMigrationFrom,omitempty"`
	// +optional
	RetireLegacyHook bool `json:"retireLegacyHook,omitempty"`
	// +kubebuilder:default=AgentRestart
	// +kubebuilder:validation:Enum=AgentRestart;PlatformNextBoot
	Activation string `json:"activation,omitempty"`
	// +kubebuilder:validation:MinLength=1
	Baseline string `json:"baseline"`
	// +kubebuilder:default=Observe
	// +kubebuilder:validation:Enum=Observe;Manage
	ManagementPolicy string `json:"managementPolicy,omitempty"`
	// +kubebuilder:validation:MinItems=1
	// +kubebuilder:validation:MaxItems=64
	// +listType=map
	// +listMapKey=slot
	Files []ArtifactFile `json:"files"`
	// +optional
	Agent *ArtifactAgentOptions `json:"agent,omitempty"`
}

// SwitchArtifactRolloutStage selects the switches of one rollout stage.
type SwitchArtifactRolloutStage struct {
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=63
	// +kubebuilder:validation:Pattern=`^[a-z0-9]([-a-z0-9]*[a-z0-9])?$`
	Name string `json:"name"`
	// Selector selects the switches of this stage by label. A switch belongs
	// to the first stage whose selector matches it.
	Selector metav1.LabelSelector `json:"selector"`
}

// SwitchArtifactRolloutSpec releases one artifact declaration to the
// switches a label selector selects, in batches, and pauses when a switch
// rolls the declaration back.
// +kubebuilder:validation:XValidation:rule="!has(self.retainSlots) || self.template.files.all(f, !(f.slot in self.retainSlots))",message="a retained slot cannot be declared in the template"
// +kubebuilder:validation:XValidation:rule="self.template.files.all(f, f.slot != 'AgentCertificate' && f.slot != 'AgentKey')",message="the agent's TLS pair is per switch: retain AgentCertificate and AgentKey (retainSlots) instead of declaring them in the template"
type SwitchArtifactRolloutSpec struct {
	// Selector selects the Switches the rollout manages by label.
	Selector metav1.LabelSelector `json:"selector"`
	// Template is the SwitchArtifact spec released to each switch.
	Template SwitchArtifactTemplateSpec `json:"template"`
	// RetainSlots are taken from each switch's existing SwitchArtifact
	// instead of the template, for per-switch content. The agent's TLS pair
	// (AgentCertificate, AgentKey) can never be declared in the template, so
	// a bundle that carries it must retain it. A switch without a
	// SwitchArtifact that declares every retained slot is held back.
	// +kubebuilder:validation:MaxItems=3
	// +kubebuilder:validation:items:Enum=AgentCertificate;AgentKey;AgentCA
	// +listType=set
	// +optional
	RetainSlots []string `json:"retainSlots,omitempty"`
	// BatchSize is the largest number of switches released together.
	// +kubebuilder:default=1
	// +kubebuilder:validation:Minimum=1
	// +kubebuilder:validation:Maximum=500
	// +optional
	BatchSize int32 `json:"batchSize,omitempty"`
	// Stages orders the rollout. Every switch of a stage is updated before
	// any switch of a later stage; switches no stage selects come last.
	// Within a stage, switches are released in name order.
	// +kubebuilder:validation:MaxItems=16
	// +listType=atomic
	// +optional
	Stages []SwitchArtifactRolloutStage `json:"stages,omitempty"`
	// SpineSelector selects the spines among all Switches, selected by this
	// rollout or not. It is required and must not be empty: an empty
	// selector matches every Switch. For a fabric without spines, select a
	// label no Switch carries, for example
	// matchLabels: {sonic.k8c.io/no-spines: "true"}. A switch is taken as a
	// spine when the spineSelector of any SwitchArtifactRollout in the
	// cluster matches it, so that all rollouts agree, or when one of its
	// SwitchArtifacts carries sonic.k8c.io/artifact-spine=true. At most one
	// spine is released per batch, and none while a SwitchArtifact of another
	// spine, of any owner, has not been confirmed or rolled back. The two
	// members of an MLAG pair (from SwitchMLAG objects, and from the
	// sonic.k8c.io/artifact-mlag-group annotation) are handled the same way.
	// +required
	// +kubebuilder:validation:XValidation:rule="(has(self.matchLabels) && size(self.matchLabels) > 0) || (has(self.matchExpressions) && size(self.matchExpressions) > 0)",message="spineSelector must not be empty: an empty selector matches every Switch; for a fabric without spines select a label no Switch carries"
	SpineSelector *metav1.LabelSelector `json:"spineSelector"`
	// PauseOnFailure pauses the rollout when a switch rolls back the
	// declaration it was released with, or its SwitchArtifact cannot be
	// written. Without it the failure is recorded and the rollout continues.
	// +kubebuilder:default=true
	// +optional
	PauseOnFailure *bool `json:"pauseOnFailure,omitempty"`
	// ProgressDeadlineSeconds is how long a batch may take to be confirmed.
	// The switch-local supervisor rolls an unconfirmed candidate back five
	// minutes after it was staged, so the default leaves room for that.
	// +kubebuilder:default=900
	// +kubebuilder:validation:Minimum=60
	// +kubebuilder:validation:Maximum=86400
	// +optional
	ProgressDeadlineSeconds int32 `json:"progressDeadlineSeconds,omitempty"`
	// Paused stops the release of further batches while it is true. A batch
	// that is already released still converges.
	// +optional
	Paused bool `json:"paused,omitempty"`
	// Resume continues a rollout paused by a failure or the progress
	// deadline, and ends an abort, when it is set to a new value.
	// +kubebuilder:validation:MaxLength=63
	// +optional
	Resume string `json:"resume,omitempty"`
	// Abort stops the rollout when it is set to a new value. Until it is
	// resumed no batch is released. Switches already released keep their
	// declaration.
	// +kubebuilder:validation:MaxLength=63
	// +optional
	Abort string `json:"abort,omitempty"`
}

// SwitchArtifactRolloutRelease is a switch released with a revision.
type SwitchArtifactRolloutRelease struct {
	// +kubebuilder:validation:MaxLength=253
	Switch string `json:"switch"`
	// Artifact is the name of the switch's SwitchArtifact.
	// +kubebuilder:validation:MaxLength=253
	Artifact string `json:"artifact"`
	// +kubebuilder:validation:MaxLength=64
	Revision string `json:"revision"`
	// Identity is, for a failure, the artifact identity the switch rolled
	// back (SwitchArtifact status.identity).
	// +kubebuilder:validation:MaxLength=64
	// +optional
	Identity string `json:"identity,omitempty"`
	// Reason is, for a failure, RolledBack or Rejected.
	// +kubebuilder:validation:MaxLength=64
	// +optional
	Reason string `json:"reason,omitempty"`
	// Message is, for a failure, what the API server reported; for a release
	// in the batch that is not written yet, the last write error.
	// +kubebuilder:validation:MaxLength=1024
	// +optional
	Message string `json:"message,omitempty"`
	// Written is set, for a release in the batch, once the rollout has seen
	// its SwitchArtifact carry it. A written release whose SwitchArtifact is
	// deleted may still be in flight on the switch: it is waited for in the
	// batch until the progress deadline and then in stalled until
	// spec.resume, and until then no rollout or SwitchArtifact changes
	// another member of its groups.
	// +optional
	Written bool `json:"written,omitempty"`
	// Spine records that the switch was a spine when it was released.
	// +optional
	Spine bool `json:"spine,omitempty"`
	// MLAGGroup records the switch and its MLAG peers, comma-separated in
	// name order, when it was released.
	// +kubebuilder:validation:MaxLength=1024
	// +optional
	MLAGGroup string `json:"mlagGroup,omitempty"`
}

type SwitchArtifactRolloutStatus struct {
	// +optional
	ObservedGeneration int64 `json:"observedGeneration,omitempty"`
	// Revision is a digest of spec.template.
	// +optional
	Revision string `json:"revision,omitempty"`
	// Phase is Progressing, Paused, Aborted, Degraded or Complete.
	// +optional
	Phase string `json:"phase,omitempty"`
	// +optional
	Reason string `json:"reason,omitempty"`
	// +optional
	Message string `json:"message,omitempty"`
	// Batch lists the switches of the current batch. A switch leaves it when
	// its SwitchArtifact is confirmed, rolled back, or the progress deadline
	// passes.
	// +listType=atomic
	// +kubebuilder:validation:MaxItems=500
	// +optional
	Batch []SwitchArtifactRolloutRelease `json:"batch,omitempty"`
	// +optional
	BatchNumber int64 `json:"batchNumber,omitempty"`
	// +optional
	BatchStartedAt *metav1.Time `json:"batchStartedAt,omitempty"`
	// PendingSwitches counts the selected switches whose SwitchArtifact does
	// not declare the current revision yet.
	// +optional
	PendingSwitches int32 `json:"pendingSwitches,omitempty"`
	// UpdatedSwitches counts the selected switches that confirmed the current
	// revision.
	// +optional
	UpdatedSwitches int32 `json:"updatedSwitches,omitempty"`
	// Failed lists switches that rolled back the revision they were released
	// with, or whose SwitchArtifact could not be written. It is also the
	// record of failures already reported: a failure listed here does not
	// pause the rollout again.
	// +listType=atomic
	// +kubebuilder:validation:MaxItems=500
	// +optional
	Failed []SwitchArtifactRolloutRelease `json:"failed,omitempty"`
	// Stalled lists released switches the rollout no longer waits for (past
	// the progress deadline, or taken out of the batch by a resume or an
	// abort) until they are confirmed or roll back.
	// +listType=atomic
	// +kubebuilder:validation:MaxItems=500
	// +optional
	Stalled []SwitchArtifactRolloutRelease `json:"stalled,omitempty"`
	// +optional
	Aborted bool `json:"aborted,omitempty"`
	// +optional
	ObservedResume string `json:"observedResume,omitempty"`
	// +optional
	ObservedAbort string `json:"observedAbort,omitempty"`
}

// SwitchArtifactRollout releases one SwitchArtifact declaration to many
// switches in batches. It writes one SwitchArtifact per switch, labelled
// sonic.k8c.io/artifact-rollout, and never deletes one.
// +kubebuilder:object:root=true
// +kubebuilder:subresource:status
// +kubebuilder:resource:scope=Namespaced
// +kubebuilder:printcolumn:name="Phase",type=string,JSONPath=`.status.phase`
// +kubebuilder:printcolumn:name="Reason",type=string,JSONPath=`.status.reason`
// +kubebuilder:printcolumn:name="Batch",type=integer,JSONPath=`.status.batchNumber`
// +kubebuilder:printcolumn:name="Pending",type=integer,JSONPath=`.status.pendingSwitches`
// +kubebuilder:printcolumn:name="Updated",type=integer,JSONPath=`.status.updatedSwitches`
// +kubebuilder:printcolumn:name="Revision",type=string,JSONPath=`.status.revision`,priority=1
// +kubebuilder:printcolumn:name="Message",type=string,JSONPath=`.status.message`,priority=1
// +kubebuilder:printcolumn:name="Age",type=date,JSONPath=`.metadata.creationTimestamp`
type SwitchArtifactRollout struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`
	Spec              SwitchArtifactRolloutSpec `json:"spec"`
	// +optional
	Status SwitchArtifactRolloutStatus `json:"status,omitempty"`
}

// +kubebuilder:object:root=true
type SwitchArtifactRolloutList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`
	Items           []SwitchArtifactRollout `json:"items"`
}

func init() {
	SchemeBuilder.Register(func(s *runtime.Scheme) error {
		s.AddKnownTypes(GroupVersion, &SwitchArtifactRollout{}, &SwitchArtifactRolloutList{})
		return nil
	})
}
