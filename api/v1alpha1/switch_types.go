// SPDX-FileCopyrightText: SAP SE or an SAP affiliate company and IronCore contributors
// SPDX-License-Identifier: Apache-2.0

package v1alpha1

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"

	v1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
)

var (
	SwitchFinalizer = "sonic.k8c.io/sonic-operator"
)

type PortSpec struct {
	Name string `json:"name"`
}

type Management struct {
	Host        string             `json:"host"`
	Port        string             `json:"port"`
	Credentials v1.ObjectReference `json:"credentials"`
}

// ZTPConfigMapReference identifies the ConfigMap entry containing a switch's
// complete ZTP script. The referenced ConfigMap may be in a provisioning
// namespace chosen by the cluster administrator.
type ZTPConfigMapReference struct {
	Namespace string `json:"namespace"`
	Name      string `json:"name"`
	Key       string `json:"key"`
}

// ZTP defines how a switch is identified while it is requesting its initial
// ZTP script. SourceAddress is the address observed by the provisioning server,
// which can differ from the management address used after provisioning.
type ZTP struct {
	SourceAddress string `json:"sourceAddress"`

	// ScriptRef identifies the complete script served when --ztp-mode=configmap.
	// It is not used by --ztp-mode=generated.
	// +optional
	ScriptRef *ZTPConfigMapReference `json:"scriptRef,omitempty"`
}

// Container declares a Docker container that the provisioning server starts on
// the switch during generated ZTP provisioning.
type Container struct {
	// Name is both the Docker container name and its stable identity on the switch.
	// +kubebuilder:validation:Pattern=`^[a-z0-9]([-a-z0-9]*[a-z0-9])?$`
	// +kubebuilder:validation:MaxLength=63
	Name string `json:"name"`

	// Image is the container image pulled by Docker on the switch.
	// +kubebuilder:validation:MinLength=1
	Image string `json:"image"`

	// Command overrides the image entrypoint.
	// +optional
	Command []string `json:"command,omitempty"`

	// Args are appended after Command, or after the image entrypoint when Command is empty.
	// +optional
	Args []string `json:"args,omitempty"`

	// VolumeMounts describes the volumes mounted into the container. Each mount
	// name must refer to an entry in SwitchSpec.Volumes.
	// +optional
	VolumeMounts []VolumeMount `json:"volumeMounts,omitempty"`

	// HostPID controls whether the container shares the SONiC host PID namespace.
	// +optional
	HostPID bool `json:"hostPID,omitempty"`

	// SecurityContext configures the Unix identity used to run the container.
	// +optional
	SecurityContext *ContainerSecurityContext `json:"securityContext,omitempty"`

	// InjectControlKubeconfig mounts the operator's configured control kubeconfig
	// into this container and sets KUBECONFIG to its in-container path. A
	// securityContext with runAsUser is required so the generated script can
	// grant access to a private, per-container credential file.
	// +optional
	InjectControlKubeconfig bool `json:"injectControlKubeconfig,omitempty"`
}

// ContainerSecurityContext is the supported subset of Kubernetes
// container securityContext for generated Docker containers.
type ContainerSecurityContext struct {
	// Privileged runs the container with full access to the SONiC host.
	// +optional
	Privileged bool `json:"privileged,omitempty"`

	// RunAsUser is the numeric Unix user ID used by the container.
	// +optional
	// +kubebuilder:validation:Minimum=0
	RunAsUser *int64 `json:"runAsUser,omitempty"`

	// RunAsGroup is the numeric Unix group ID used by the container. It requires
	// runAsUser to be set as well.
	// +optional
	// +kubebuilder:validation:Minimum=0
	RunAsGroup *int64 `json:"runAsGroup,omitempty"`
}

// Volume represents a named storage volume made available to Switch containers.
// It follows the Kubernetes Pod volume model. Generated ZTP currently supports
// hostPath volumes only.
type Volume struct {
	// Name is the stable volume identity referenced by Container.VolumeMounts.
	// +kubebuilder:validation:Pattern=`^[a-z0-9]([-a-z0-9]*[a-z0-9])?$`
	// +kubebuilder:validation:MaxLength=63
	Name string `json:"name"`

	// HostPath represents a pre-existing file or directory on the SONiC host.
	// +optional
	HostPath *HostPathVolumeSource `json:"hostPath,omitempty"`
}

// HostPathVolumeSource represents a host directory or file mounted into a
// Switch container.
type HostPathVolumeSource struct {
	// Path is the absolute path on the SONiC host.
	Path string `json:"path"`

	// Type describes the expected host-path type, following the Kubernetes Pod
	// hostPath API. Generated ZTP does not create missing paths.
	// +optional
	Type *v1.HostPathType `json:"type,omitempty"`
}

// VolumeMount describes a volume mounted into a Switch container. It follows
// the Kubernetes Pod volumeMount API.
type VolumeMount struct {
	Name      string `json:"name"`
	MountPath string `json:"mountPath"`
	ReadOnly  bool   `json:"readOnly,omitempty"`
}

// NextBootMode describes the desired behavior of the switch's next boot.
// Providers translate this high-level intent to their platform-specific boot
// mechanism. For SONiC, InstallOS enters ONIE install discovery.
type NextBootMode string

const (
	// NextBootModeNone leaves the normal installed network OS boot path intact.
	NextBootModeNone NextBootMode = "None"
	// NextBootModeInstallOS enters the platform's OS installation/discovery flow.
	NextBootModeInstallOS NextBootMode = "InstallOS"
)

// EnrollmentApproval selects how an enrollment certificate request of a
// switch is approved.
type EnrollmentApproval string

const (
	// EnrollmentApprovalAutomatic lets the manager's approver approve the
	// request while the provisioning window is open.
	EnrollmentApprovalAutomatic EnrollmentApproval = "Automatic"
	// EnrollmentApprovalManual holds the request until an operator approves
	// it, for sites that do not trust the provisioning network.
	EnrollmentApprovalManual EnrollmentApproval = "Manual"
)

// Enrollment condition types and identity on the Switch.
const (
	// SwitchConditionProvisioningWindowOpen is True while the switch can
	// fetch and redeem a join token.
	SwitchConditionProvisioningWindowOpen = "ProvisioningWindowOpen"
	// SwitchConditionEnrollmentConflict is True when a second party holds a
	// join token of the current window: the redeemed token was presented
	// again with a different request, a token a later ZTP response replaced
	// was presented, or the ZTP script was requested again after redemption.
	// Either the switch retried or lost its key, or someone else tried to
	// enroll in its place. It is cleared when a new window opens.
	SwitchConditionEnrollmentConflict = "EnrollmentConflict"
	// SwitchConditionAccessRevocationIncomplete is True while a per-switch
	// RBAC object needs an operator. With the reason
	// AccessRevocationIncomplete, revoking the access of an identity of the
	// switch (after a bump of spec.provisioningGeneration, or the Switch's
	// deletion) left it behind, typically one that someone else's finalizer
	// keeps and whose per-switch labels were removed. With the reason
	// AccessGrantBlocked, an object that is not the switch's occupies a name
	// of the current identity's access, which is therefore not written. The
	// message names the objects. It is removed once they are gone.
	SwitchConditionAccessRevocationIncomplete = "AccessRevocationIncomplete"

	// SwitchIdentityGroup is the group of every switch client certificate.
	SwitchIdentityGroup = "sonic-operator:switches"
)

// SwitchIdentityTagLength is the length of the object tag in a switch identity.
const SwitchIdentityTagLength = 12

// SwitchIdentityMaxLength is the longest switch identity: the user name is
// the certificate's common name, which X.509 (RFC 5280) limits to 64
// characters. switch:<name>:<tag>:<provisioningGeneration> leaves the name
// and the generation's digits 43 characters together; admission rejects an
// enrolling Switch whose identity would be longer. The rule (on the Switch
// type) applies on create and when spec.provisioningGeneration changes, not
// on every update: a Switch created before the rule existed must still
// accept status, label and finalizer writes and its deletion.
const SwitchIdentityMaxLength = 64

// SwitchIdentityTag returns the tag of a Switch object in its identity: the
// first 12 hex characters of the SHA-256 of its UID. kube-apiserver assigns a
// new UID to every object, so a Switch that is deleted and created again
// under the same name gets a different tag, and no certificate of the earlier
// object matches an identity of the later one.
func SwitchIdentityTag(uid types.UID) string {
	sum := sha256.Sum256([]byte(uid))
	return hex.EncodeToString(sum[:])[:SwitchIdentityTagLength]
}

// SwitchIdentityUsername is the client certificate user name of a switch:
// switch:<name>:<tag>:<provisioningGeneration>, where tag is
// SwitchIdentityTag of the Switch's UID. The name keeps it readable, the tag
// makes it unique per Switch object, and the generation per enrollment of
// that object.
func SwitchIdentityUsername(switchName string, uid types.UID, provisioningGeneration int64) string {
	return fmt.Sprintf("switch:%s:%s:%d", switchName, SwitchIdentityTag(uid), provisioningGeneration)
}

// ConfigDelivery selects how a switch receives its configuration.
type ConfigDelivery string

const (
	// ConfigDeliveryPush: the manager dials the switch's agent.
	ConfigDeliveryPush ConfigDelivery = "Push"
	// ConfigDeliverySwitchlet: the switch's agent watches its own
	// SwitchConfig in kube-apiserver; the manager never dials the switch.
	ConfigDeliverySwitchlet ConfigDelivery = "Switchlet"
)

// UsesSwitchlet reports whether spec.configDelivery asks for switchlet
// delivery. The manager honours it only with --enable-switchlet-delivery
// (switchutil.DeliveredBySwitchlet); without the flag the switch is
// delivered by push.
func (s *Switch) UsesSwitchlet() bool {
	return s != nil && s.Spec.ConfigDelivery == ConfigDeliverySwitchlet
}

// SwitchConditionSwitchletConnected is True while the switchlet of a Switch
// in ConfigDelivery Switchlet renews its Lease. It is False with a reason
// when the Lease lapsed or the switch's client certificate expired.
const SwitchConditionSwitchletConnected = "SwitchletConnected"

// SwitchConditionPaused is True while spec.paused is set: the manager starts
// no new write to the switch.
const SwitchConditionPaused = "Paused"

// SwitchReasonPaused is the reason of the Paused condition while the switch
// is paused, and of every condition that reports a write held by the pause:
// the Applied condition of the switch's objects, the SwitchConfig status, the
// Compiled condition of the Switch and the Ready and Synced conditions of
// the objects written by their own reconciler.
const SwitchReasonPaused = "SwitchPaused"

// SwitchReasonNotPaused is the reason of the Paused condition while
// spec.paused is not set.
const SwitchReasonNotPaused = "NotPaused"

// LeaseAnnotationClientCertificateNotAfter on a switch's Lease carries the
// expiry (RFC 3339) of the client certificate the switchlet renews it with,
// so that a lapsed Lease can be told apart from an expired certificate.
const LeaseAnnotationClientCertificateNotAfter = "sonic.k8c.io/client-certificate-not-after"

// SwitchEnrollment configures how a switch enrolls.
type SwitchEnrollment struct {
	// Approval selects how the switch's enrollment certificate request is
	// approved. Automatic (the default) approves only inside an open
	// provisioning window; Manual holds every request for an operator.
	// +optional
	// +kubebuilder:validation:Enum=Automatic;Manual
	// +kubebuilder:default=Automatic
	Approval EnrollmentApproval `json:"approval,omitempty"`

	// ReopenWindow reopens the provisioning window for the current
	// provisioningGeneration when it is set to a new value, for example a
	// timestamp. The switch can then re-enroll with its existing key, without
	// an ONIE reinstall, after its certificate has expired. The identity
	// stays the same; bump provisioningGeneration to replace it.
	// +optional
	// +kubebuilder:validation:MaxLength=63
	ReopenWindow string `json:"reopenWindow,omitempty"`
}

// SwitchSpec defines the desired state of Switch
// +kubebuilder:validation:XValidation:rule="!has(oldSelf.provisioningGeneration) || (has(self.provisioningGeneration) && self.provisioningGeneration >= oldSelf.provisioningGeneration)",message="provisioningGeneration must not decrease"
type SwitchSpec struct {
	// Hostname is configured on the switch by --ztp-mode=generated. If omitted,
	// the generated script uses the Switch object name.
	// +optional
	// +kubebuilder:validation:Pattern=`^[a-z0-9]([-a-z0-9]*[a-z0-9])?(\.[a-z0-9]([-a-z0-9]*[a-z0-9])?)*$`
	// +kubebuilder:validation:MaxLength=253
	Hostname string `json:"hostname,omitempty"`

	Management Management `json:"management,omitempty"`

	// ZTP identifies the switch while it requests its initial provisioning script.
	// +optional
	ZTP *ZTP `json:"ztp,omitempty"`

	// Containers are started with host networking and Docker's unless-stopped
	// restart policy by --ztp-mode=generated.
	// +optional
	// +listType=map
	// +listMapKey=name
	Containers []Container `json:"containers,omitempty"`

	// Volumes are named storage sources available to containers. Generated ZTP
	// currently supports hostPath volumes only.
	// +optional
	// +listType=map
	// +listMapKey=name
	Volumes []Volume `json:"volumes,omitempty"`

	// NextBootMode declares the desired behavior of the next boot. The default
	// is None. It is configured by --ztp-mode=generated.
	// +optional
	// +kubebuilder:validation:Enum=None;InstallOS
	NextBootMode NextBootMode `json:"nextBootMode,omitempty"`

	// MacAddress is the MAC address assigned to this interface.
	MacAddress string `json:"macAddress"`

	// SerialNumber is the hardware serial number of the switch. Enrollment
	// binds the join token to it and to MacAddress, so both are required
	// once provisioningGeneration is set.
	// +optional
	// +kubebuilder:validation:MaxLength=128
	SerialNumber string `json:"serialNumber,omitempty"`

	// ProvisioningGeneration identifies the switch's current enrolled
	// identity. Setting it to a positive value, or increasing it, opens a
	// provisioning window in which the switch can redeem a single-use join
	// token for a client certificate named switch:<name>:<tag>:<generation>,
	// where tag is derived from the Switch's UID (see SwitchIdentityTag), so
	// an identity never outlives the Switch object it was issued for. Zero,
	// the default, leaves the switch out of enrollment. It must not decrease.
	// Enrollment is active only when the manager runs with --enable-enrollment.
	// +optional
	// +kubebuilder:validation:Minimum=0
	ProvisioningGeneration int64 `json:"provisioningGeneration,omitempty"`

	// Enrollment configures how the switch enrolls.
	// +optional
	Enrollment *SwitchEnrollment `json:"enrollment,omitempty"`

	// ConfigDelivery selects how the switch receives its configuration.
	// Push (the default) lets the manager dial the switch's agent. Switchlet
	// means the switch's agent watches its own SwitchConfig in kube-apiserver
	// with its enrolled client certificate: the manager then opens no
	// connection to the switch, neither to deliver SwitchConfig generations
	// nor for any per-kind write or observation. The manager honours
	// Switchlet only when it runs with --enable-switchlet-delivery (off by
	// default); without it the switch is delivered by push.
	// +optional
	// +kubebuilder:validation:Enum=Push;Switchlet
	ConfigDelivery ConfigDelivery `json:"configDelivery,omitempty"`

	// Paused stops the manager from starting any new write to this switch:
	// no new SwitchConfig generation is written or sent, and no per-kind
	// write, recovery, VLAN authority change, breakout, host configuration
	// or artifact stage reaches the switch. Reads continue. A SwitchConfig
	// generation, host transaction or artifact candidate the switch already
	// applied is still confirmed, or rolled back by the switch at its
	// deadline. Deletions of the switch's objects are held: their
	// finalizers stay until the switch is resumed. The Switch reports the
	// pause in its Paused condition, and every held object in its
	// conditions with reason SwitchPaused. Set it to false to resume.
	// +optional
	Paused bool `json:"paused,omitempty"`

	// PauseReason is a free-text note on why the switch is paused, for
	// example a change ticket. It is shown in the Paused condition and in
	// the message of every hold. It has no effect on its own.
	// +optional
	// +kubebuilder:validation:MaxLength=256
	PauseReason string `json:"pauseReason,omitempty"`

	// Ports the physical ports available on the Switch.
	Ports []PortSpec `json:"ports,omitempty"`
}

// SwitchState represents the high-level state of the Switch.
type SwitchState string

const (
	SwitchStatePending SwitchState = "Pending"
	SwitchStateReady   SwitchState = "Ready"
	SwitchStateFailed  SwitchState = "Failed"
)

// PortStatus defines the observed state of a port on the Switch.
type PortStatus struct {
	// Name is the name of the port.
	Name string `json:"name"`
	// InterfaceRefs lists the references to Interfaces connected to this port.
	InterfaceRefs []v1.LocalObjectReference `json:"interfaceRefs,omitempty"`
}

// SwitchEnrollmentStatus reports the provisioning window and the enrollment
// of the switch's current provisioning generation.
type SwitchEnrollmentStatus struct {
	// ProvisioningGeneration is the generation the current window was opened for.
	// +optional
	ProvisioningGeneration int64 `json:"provisioningGeneration,omitempty"`

	// ReopenWindow is the spec.enrollment.reopenWindow value the current
	// window was opened for.
	// +optional
	ReopenWindow string `json:"reopenWindow,omitempty"`

	// WindowOpenedAt is when the current provisioning window opened.
	// +optional
	WindowOpenedAt *metav1.Time `json:"windowOpenedAt,omitempty"`

	// WindowExpiresAt is when the current provisioning window closes. No join
	// token is issued or redeemed after it.
	// +optional
	WindowExpiresAt *metav1.Time `json:"windowExpiresAt,omitempty"`

	// TokenIssuedAt is when the provisioning server last issued a join token
	// in this window.
	// +optional
	TokenIssuedAt *metav1.Time `json:"tokenIssuedAt,omitempty"`

	// RedeemedAt is when the join token of this window was redeemed.
	// +optional
	RedeemedAt *metav1.Time `json:"redeemedAt,omitempty"`

	// CertificateSigningRequest is the name of the CertificateSigningRequest
	// created when the join token was redeemed.
	// +optional
	CertificateSigningRequest string `json:"certificateSigningRequest,omitempty"`
}

// PendingEnrollmentGrant names the enrollment certificate request for which
// the CSR approver recorded status.enrolledProvisioningGeneration before it
// approved the request.
type PendingEnrollmentGrant struct {
	// CertificateSigningRequest is the name of the request.
	// +required
	// +kubebuilder:validation:MaxLength=253
	CertificateSigningRequest string `json:"certificateSigningRequest"`
	// UID is the UID of the request.
	// +required
	// +kubebuilder:validation:MaxLength=128
	UID string `json:"uid"`
	// ProvisioningGeneration is the generation recorded for the request.
	// +required
	ProvisioningGeneration int64 `json:"provisioningGeneration"`
	// PreviousEnrolledProvisioningGeneration is
	// status.enrolledProvisioningGeneration before it was recorded for the
	// request; it is set back to it if the request is denied.
	// +optional
	PreviousEnrolledProvisioningGeneration int64 `json:"previousEnrolledProvisioningGeneration,omitempty"`
}

// PendingSwitchConfig describes a SwitchConfig revision that waits for its
// rollout batch.
type PendingSwitchConfig struct {
	// Revision is the held revision.
	// +required
	// +kubebuilder:validation:MaxLength=64
	Revision string `json:"revision"`
	// Fabric is the Fabric whose rollout holds it.
	// +required
	// +kubebuilder:validation:MaxLength=253
	Fabric string `json:"fabric"`
	// Since is when the compiler first held this revision.
	// +required
	Since metav1.Time `json:"since"`
}

// SwitchStatus defines the observed state of Switch.
type SwitchStatus struct {
	// State represents the high-level state of the Switch.
	// +optional
	State SwitchState `json:"state,omitempty"`

	// Ports represents the status of each port on the Switch.
	// +optional
	Ports []PortStatus `json:"ports,omitempty"`

	// MACAddress is the MAC address assigned to this switch.
	MACAddress string `json:"macAddress,omitempty"`

	// FirmwareVersion is the firmware version running on this switch.
	FirmwareVersion string `json:"firmwareVersion,omitempty"`

	// SKU is the stock keeping unit of this switch.
	SKU string `json:"sku,omitempty"`

	// SwitchConfigGeneration is the generation of the switch's SwitchConfig.
	// It is written only while SwitchConfig delivery is enabled.
	// +optional
	SwitchConfigGeneration int64 `json:"switchConfigGeneration,omitempty"`

	// AppliedSwitchConfigGeneration is the last SwitchConfig generation the
	// switch applied completely. It is written only while SwitchConfig
	// delivery is enabled.
	// +optional
	AppliedSwitchConfigGeneration int64 `json:"appliedSwitchConfigGeneration,omitempty"`

	// SwitchConfigRevision is the revision of the spec of the switch's
	// SwitchConfig: a hash the staged rollout uses to track releases. It is
	// written only while the switch belongs to a Fabric with spec.rollout and
	// the manager runs with --switchconfig-staged-rollout.
	// +optional
	// +kubebuilder:validation:MaxLength=64
	SwitchConfigRevision string `json:"switchConfigRevision,omitempty"`

	// SwitchConfigInputs is a digest of the inputs the compiler last
	// compiled for this switch (its device objects and the schema version),
	// whether it wrote the result or holds it as pendingSwitchConfig. The
	// staged rollout compares it with the digest of the current inputs to
	// tell a switch the compiler has not reached yet from one without a
	// change. It is written only while switchConfigRevision is.
	// +optional
	// +kubebuilder:validation:MaxLength=64
	SwitchConfigInputs string `json:"switchConfigInputs,omitempty"`

	// PendingSwitchConfig is set while the compiler holds back a newer
	// revision of the switch's SwitchConfig until the switch's batch of the
	// Fabric's staged rollout is released. The switch keeps its current
	// SwitchConfig meanwhile.
	// +optional
	PendingSwitchConfig *PendingSwitchConfig `json:"pendingSwitchConfig,omitempty"`

	// Enrollment reports the provisioning window and enrollment of the
	// current provisioning generation. It is written only while enrollment
	// is enabled.
	// +optional
	Enrollment *SwitchEnrollmentStatus `json:"enrollment,omitempty"`

	// EnrolledProvisioningGeneration is the provisioning generation whose
	// enrollment certificate request was approved, by the manager's approver
	// or by an operator. While it equals spec.provisioningGeneration, the
	// manager grants the identity switch:<name>:<generation> access to the
	// switch's own objects in sonic-switches. Bumping
	// spec.provisioningGeneration or deleting the Switch removes that access.
	// It is written only while the CSR approver is enabled.
	// +optional
	EnrolledProvisioningGeneration int64 `json:"enrolledProvisioningGeneration,omitempty"`

	// PendingEnrollmentGrant is set while enrolledProvisioningGeneration was
	// recorded for an enrollment certificate request that is not approved
	// yet: the approver records it, and writes the identity's access, just
	// before it approves the request. If the request is denied, fails or is
	// deleted before a certificate was issued for it (the approver restarted
	// in between and the request no longer passes its checks, someone else
	// denied or deleted it, or the signer failed it after its approval),
	// enrolledProvisioningGeneration is set back, so that it never names a
	// generation for which no certificate was issued. It is removed once the
	// request is approved, denied, failed or deleted; a request for which a
	// certificate was issued keeps the generation. It is written only while
	// the CSR approver is enabled.
	// +optional
	PendingEnrollmentGrant *PendingEnrollmentGrant `json:"pendingEnrollmentGrant,omitempty"`

	// The status of each condition is one of True, False, or Unknown.
	// +listType=map
	// +listMapKey=type
	// +optional
	Conditions []metav1.Condition `json:"conditions,omitempty"`
}

// +kubebuilder:object:root=true
// +kubebuilder:subresource:status
// +kubebuilder:resource:scope=Cluster
// +kubebuilder:printcolumn:name="Host",type=string,JSONPath=`.spec.management.host`
// +kubebuilder:printcolumn:name="MACAddress",type=string,JSONPath=`.status.macAddress`
// +kubebuilder:printcolumn:name="SKU",type=string,JSONPath=`.status.sku`
// +kubebuilder:printcolumn:name="Firmware",type=string,JSONPath=`.status.firmwareVersion`
// +kubebuilder:printcolumn:name="Status",type=string,JSONPath=`.status.state`
// +kubebuilder:printcolumn:name="Hostname",type=string,JSONPath=`.spec.hostname`,priority=1
// +kubebuilder:printcolumn:name="ZTPSource",type=string,JSONPath=`.spec.ztp.sourceAddress`,priority=1
// +kubebuilder:printcolumn:name="NextBoot",type=string,JSONPath=`.spec.nextBootMode`,priority=1
// +kubebuilder:printcolumn:name="Config",type=integer,JSONPath=`.status.switchConfigGeneration`
// +kubebuilder:printcolumn:name="Applied",type=integer,JSONPath=`.status.appliedSwitchConfigGeneration`
// +kubebuilder:printcolumn:name="Pending",type=string,JSONPath=`.status.pendingSwitchConfig.revision`
// +kubebuilder:printcolumn:name="Paused",type=boolean,JSONPath=`.spec.paused`
// +kubebuilder:printcolumn:name="Fabric",type=string,JSONPath=`.metadata.labels.sonic\.k8c\.io/fabric`,priority=1
// +kubebuilder:printcolumn:name="ProvGen",type=integer,JSONPath=`.spec.provisioningGeneration`,priority=1
// +kubebuilder:printcolumn:name="Age",type=date,JSONPath=`.metadata.creationTimestamp`
// +kubebuilder:ac:generate=false
// +kubebuilder:validation:XValidation:rule="(oldSelf.hasValue() && oldSelf.value().?spec.?provisioningGeneration.orValue(0) == self.?spec.?provisioningGeneration.orValue(0)) || self.?spec.?provisioningGeneration.orValue(0) == 0 || size(self.metadata.name) + size(string(self.spec.provisioningGeneration)) <= 43",optionalOldSelf=true,message="the switch identity switch:<name>:<tag>:<provisioningGeneration> must fit the 64 characters of a certificate common name: metadata.name and the digits of spec.provisioningGeneration may have at most 43 characters together (42 for generations 1 to 9)"
// Switch is the Schema for the switch API
type Switch struct {
	metav1.TypeMeta `json:",inline"`

	// metadata is a standard object metadata
	// +optional
	metav1.ObjectMeta `json:"metadata,omitempty,omitzero"`

	// spec defines the desired state of Switch
	// +required
	Spec SwitchSpec `json:"spec"`

	// status defines the observed state of Switch
	// +optional
	Status SwitchStatus `json:"status,omitempty,omitzero"`
}

// +kubebuilder:object:root=true

// SwitchList contains a list of Switch
type SwitchList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`
	Items           []Switch `json:"items"`
}

func init() {
	SchemeBuilder.Register(func(s *runtime.Scheme) error {
		s.AddKnownTypes(GroupVersion, &Switch{}, &SwitchList{})
		return nil
	})
}
