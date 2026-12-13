// SPDX-FileCopyrightText: SAP SE or an SAP affiliate company and IronCore contributors
// SPDX-License-Identifier: Apache-2.0

package v1alpha1

import (
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
)

// SwitchCommandName is one command of the fixed allowlist. Each command maps
// to a fixed read on the switch, or to a reboot; there is no shell and no
// free-form command line.
// +kubebuilder:validation:Enum=ShowVersion;ShowInterfaces;ShowInterface;ShowPorts;ShowBGPSummary;ShowIPRoute;Diff;Reboot
type SwitchCommandName string

const (
	// SwitchCommandShowVersion reports the device, platform and SONiC version.
	SwitchCommandShowVersion SwitchCommandName = "ShowVersion"
	// SwitchCommandShowInterfaces lists the interfaces and their state.
	SwitchCommandShowInterfaces SwitchCommandName = "ShowInterfaces"
	// SwitchCommandShowInterface reports one interface (spec.request.interface)
	// and its LLDP neighbor.
	SwitchCommandShowInterface SwitchCommandName = "ShowInterface"
	// SwitchCommandShowPorts lists the front panel ports.
	SwitchCommandShowPorts SwitchCommandName = "ShowPorts"
	// SwitchCommandShowBGPSummary reports the BGP summary of every VRF.
	SwitchCommandShowBGPSummary SwitchCommandName = "ShowBGPSummary"
	// SwitchCommandShowIPRoute reports the IPv4 routing table of the default
	// VRF or of spec.request.vrf.
	SwitchCommandShowIPRoute SwitchCommandName = "ShowIPRoute"
	// SwitchCommandDiff compares the switch's SwitchConfig, as the switchlet
	// translates it, with the running configuration of each entry.
	SwitchCommandDiff SwitchCommandName = "Diff"
	// SwitchCommandReboot cold-reboots the switch. It is a write and runs only
	// if the switch's local write ceiling includes the group "reboot".
	SwitchCommandReboot SwitchCommandName = "Reboot"
)

// SwitchCommandPhase is the state of the request named in status.requestID.
// +kubebuilder:validation:Enum=Running;Succeeded;Failed;Refused
type SwitchCommandPhase string

const (
	// SwitchCommandRunning: the switch started the request.
	SwitchCommandRunning SwitchCommandPhase = "Running"
	// SwitchCommandSucceeded: the request finished.
	SwitchCommandSucceeded SwitchCommandPhase = "Succeeded"
	// SwitchCommandFailed: the request ran and failed, timed out, or was
	// interrupted.
	SwitchCommandFailed SwitchCommandPhase = "Failed"
	// SwitchCommandRefused: the switch did not run the request.
	SwitchCommandRefused SwitchCommandPhase = "Refused"
)

// SwitchCommand reasons that the switch reports in status.reason.
const (
	SwitchCommandReasonCompleted           = "Completed"
	SwitchCommandReasonCommandFailed       = "CommandFailed"
	SwitchCommandReasonTimeout             = "Timeout"
	SwitchCommandReasonInterrupted         = "Interrupted"
	SwitchCommandReasonInvalidRequest      = "InvalidRequest"
	SwitchCommandReasonOutsideWriteCeiling = "OutsideWriteCeiling"
	SwitchCommandReasonNotSupported        = "NotSupported"
	// SwitchCommandReasonNotForThisSwitch: the SwitchCommand is not
	// controlled by the Switch object the switch's identity belongs to.
	SwitchCommandReasonNotForThisSwitch = "NotForThisSwitch"
	// SwitchCommandReasonRebooted: a Reboot found running after the
	// switchlet restarted, and the switch booted after the request started.
	SwitchCommandReasonRebooted = "Rebooted"
	// SwitchCommandReasonTransactionInFlight: a Reboot was refused because a
	// SwitchConfig transaction or its confirmation window was in flight.
	SwitchCommandReasonTransactionInFlight = "TransactionInFlight"
	// SwitchCommandReasonExpired: the switch did not run the request because
	// its clock was past spec.request.notAfter when it first saw the request,
	// or because a Reboot carried no validity.
	SwitchCommandReasonExpired = "Expired"
	// SwitchCommandReasonNotYetValid: the switch did not run the request
	// because spec.request.issuedAt lies further in the future on the
	// switch's clock than the clock skew it tolerates.
	SwitchCommandReasonNotYetValid = "NotYetValid"
	// SwitchCommandReasonAlreadyRun: the switch did not run the request
	// because its own record of executed requests holds its id: it already
	// started a request with that id, possibly from an earlier
	// SwitchCommand object or before another request was written in
	// between.
	SwitchCommandReasonAlreadyRun = "AlreadyRun"
	// SwitchCommandReasonRecordUnavailable: the switch did not run a Reboot
	// because its record of executed requests could not be read or written,
	// or is full, so it cannot guarantee that the id runs at most once.
	SwitchCommandReasonRecordUnavailable = "RecordUnavailable"
	// SwitchCommandReasonClockMismatch: the switch did not run a Reboot
	// because its clock and kube-apiserver's disagree by more than the
	// clock skew it tolerates, or kube-apiserver's clock could not be read.
	SwitchCommandReasonClockMismatch = "ClockMismatch"
)

// SwitchCommandMaxValidity bounds spec.request.notAfter - issuedAt.
const SwitchCommandMaxValidity = time.Hour

// SwitchCommandRequest is one operator command. A request is immutable: a new
// command is a new request with a new id.
// +kubebuilder:validation:XValidation:rule="self.command == 'ShowInterface' ? has(self.interface) : !has(self.interface)",message="interface is required for ShowInterface and not allowed for any other command"
// +kubebuilder:validation:XValidation:rule="!has(self.vrf) || self.command == 'ShowIPRoute'",message="vrf is allowed only for ShowIPRoute"
// +kubebuilder:validation:XValidation:rule="has(self.issuedAt) == has(self.notAfter)",message="issuedAt and notAfter are set together"
// +kubebuilder:validation:XValidation:rule="!has(self.notAfter) || (self.notAfter > self.issuedAt && self.notAfter - self.issuedAt <= duration('1h'))",message="notAfter must lie after issuedAt, by at most 1h"
// +kubebuilder:validation:XValidation:rule="self.command != 'Reboot' || has(self.notAfter)",message="a Reboot needs issuedAt and notAfter, so that it cannot run at an unplanned time"
type SwitchCommandRequest struct {
	// ID identifies the request. The switch runs each id at most once and
	// reports it in status.requestID. For a Reboot the switch keeps a
	// durable record of the ids it started, until an hour after their
	// notAfter, and refuses an id it holds (reason AlreadyRun), also from a
	// re-created SwitchCommand or after other requests ran in between.
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=63
	// +kubebuilder:validation:Pattern=`^[a-z0-9]([-a-z0-9]*[a-z0-9])?$`
	// +required
	ID string `json:"id"`
	// Command is one command of the allowlist.
	// +required
	Command SwitchCommandName `json:"command"`
	// Interface is the interface of ShowInterface, for example Ethernet0,
	// PortChannel1, Vlan100, Loopback0 or Ethernet0.10.
	// +kubebuilder:validation:MaxLength=24
	// +kubebuilder:validation:Pattern=`^(Ethernet|PortChannel|Vlan|Loopback|Eth|Po)[0-9]{1,5}(\.[0-9]{1,4})?$`
	// +optional
	Interface string `json:"interface,omitempty"`
	// VRF selects the routing table of ShowIPRoute: default, mgmt or a VRF
	// whose name starts with Vrf.
	// +kubebuilder:validation:MaxLength=15
	// +kubebuilder:validation:Pattern=`^(default|mgmt|Vrf[A-Za-z0-9_-]{1,12})$`
	// +optional
	VRF string `json:"vrf,omitempty"`
	// TimeoutSeconds bounds the run of the command on the switch.
	// +kubebuilder:validation:Minimum=1
	// +kubebuilder:validation:Maximum=300
	// +kubebuilder:default=30
	// +optional
	TimeoutSeconds int32 `json:"timeoutSeconds,omitempty"`
	// IssuedAt is when the request was issued, on the issuer's clock. The
	// switch refuses a request issued more than its clock skew tolerance
	// (2m) in the future (reason NotYetValid). Set together with notAfter.
	// +optional
	IssuedAt *metav1.Time `json:"issuedAt,omitempty"`
	// NotAfter is the last time the switch may start the request: a request
	// the switch first sees later is refused (reason Expired) and never
	// runs. At most 1h after issuedAt. Required for Reboot; a request of
	// another command without it is valid until it is removed.
	// +optional
	NotAfter *metav1.Time `json:"notAfter,omitempty"`
}

// SwitchCommandSpec holds at most one pending request.
type SwitchCommandSpec struct {
	// Request is the pending request. Removing it does not stop a request the
	// switch already started.
	// +optional
	Request *SwitchCommandRequest `json:"request,omitempty"`
}

// SwitchCommandStatus is written by the switch.
type SwitchCommandStatus struct {
	// RequestID is the id of the request this status describes.
	// +kubebuilder:validation:MaxLength=63
	// +kubebuilder:validation:Pattern=`^[a-z0-9]([-a-z0-9]*[a-z0-9])?$`
	// +optional
	RequestID string `json:"requestID,omitempty"`
	// Command is the command of that request.
	// +optional
	Command SwitchCommandName `json:"command,omitempty"`
	// Phase is the request's state.
	// +optional
	Phase SwitchCommandPhase `json:"phase,omitempty"`
	// Reason is a CamelCase reason for the phase.
	// +kubebuilder:validation:MaxLength=64
	// +kubebuilder:validation:Pattern=`^[A-Za-z][A-Za-z0-9]*$`
	// +optional
	Reason string `json:"reason,omitempty"`
	// Message explains the phase.
	// +kubebuilder:validation:MaxLength=4096
	// +optional
	Message string `json:"message,omitempty"`
	// StartTime is when the switch started the request.
	// +optional
	StartTime *metav1.Time `json:"startTime,omitempty"`
	// CompletionTime is when the request finished, failed or was refused.
	// +optional
	CompletionTime *metav1.Time `json:"completionTime,omitempty"`
	// Output is the command's output, cut at the switch's output limit.
	// +kubebuilder:validation:MaxLength=262144
	// +optional
	Output string `json:"output,omitempty"`
	// OutputBytes is the size of the whole output, also of the part that was
	// cut.
	// +optional
	OutputBytes int64 `json:"outputBytes,omitempty"`
	// OutputTruncated is true when the output was cut at the limit.
	// +optional
	OutputTruncated bool `json:"outputTruncated,omitempty"`
	// ExecutedBy is the identity of the switch that ran the request,
	// switch:<name>:<tag>:<generation>.
	// +kubebuilder:validation:MaxLength=320
	// +kubebuilder:validation:Pattern=`^[!-~]*$`
	// +optional
	ExecutedBy string `json:"executedBy,omitempty"`
	// BootID is the switch's kernel boot ID when it started the request. A
	// Reboot found Running after the switchlet restarted is reported as
	// Rebooted only if the switch now runs in another boot.
	// +kubebuilder:validation:MaxLength=64
	// +kubebuilder:validation:Pattern=`^[A-Za-z0-9-]*$`
	// +optional
	BootID string `json:"bootID,omitempty"`
}

// SwitchCommandTerminal reports whether a phase is final.
func SwitchCommandTerminal(p SwitchCommandPhase) bool {
	return p == SwitchCommandSucceeded || p == SwitchCommandFailed || p == SwitchCommandRefused
}

// +kubebuilder:object:root=true
// +kubebuilder:subresource:status
// +kubebuilder:resource:scope=Namespaced,shortName=swcmd
// +kubebuilder:printcolumn:name="Request",type=string,JSONPath=`.spec.request.id`
// +kubebuilder:printcolumn:name="Command",type=string,JSONPath=`.spec.request.command`
// +kubebuilder:printcolumn:name="Status Request",type=string,JSONPath=`.status.requestID`,priority=1
// +kubebuilder:printcolumn:name="Phase",type=string,JSONPath=`.status.phase`
// +kubebuilder:printcolumn:name="Reason",type=string,JSONPath=`.status.reason`
// +kubebuilder:printcolumn:name="Age",type=date,JSONPath=`.metadata.creationTimestamp`
// +kubebuilder:validation:XValidation:rule="!has(self.spec) || !has(self.spec.request) || !has(oldSelf.spec) || !has(oldSelf.spec.request) || self.spec.request.id != oldSelf.spec.request.id || self.spec.request == oldSelf.spec.request",message="a request is immutable; issue a new command with a new id"
// +kubebuilder:validation:XValidation:rule="!has(self.spec) || !has(self.spec.request) || !has(self.status) || !has(self.status.requestID) || self.spec.request.id != self.status.requestID || (has(oldSelf.spec) && has(oldSelf.spec.request) && oldSelf.spec.request.id == self.spec.request.id)",message="the switch already reported a request with this id; issue a new command with a new id"
// +kubebuilder:validation:XValidation:rule="!has(self.spec) || !has(self.spec.request) || !has(oldSelf.spec) || !has(oldSelf.spec.request) || self.spec.request.id == oldSelf.spec.request.id || (has(self.status) && has(self.status.requestID) && has(self.status.phase) && self.status.requestID == oldSelf.spec.request.id && self.status.phase in ['Succeeded', 'Failed', 'Refused'])",message="the previous request has not finished; wait for it, or remove spec.request first"

// SwitchCommand holds the one pending operator command of a switch. There is
// one per switch, named after the switch, in the sonic-switches namespace,
// with a controller owner reference to the Switch: the switch runs requests
// only from a SwitchCommand controlled by its own Switch object, so that a
// request left behind by a deleted Switch never reaches a new switch of the
// same name.
// Users write spec; the switch runs the request and writes status. RBAC on
// this object decides who may run commands on the switch, and the API audit
// log records who did.
type SwitchCommand struct {
	metav1.TypeMeta `json:",inline"`

	// metadata is a standard object metadata
	// +optional
	metav1.ObjectMeta `json:"metadata,omitempty,omitzero"`

	// spec holds the pending request.
	// +optional
	Spec SwitchCommandSpec `json:"spec,omitempty,omitzero"`

	// status is reported by the switch.
	// +optional
	Status SwitchCommandStatus `json:"status,omitempty,omitzero"`
}

// +kubebuilder:object:root=true

// SwitchCommandList contains a list of SwitchCommand.
type SwitchCommandList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`
	Items           []SwitchCommand `json:"items"`
}

func init() {
	SchemeBuilder.Register(func(s *runtime.Scheme) error {
		s.AddKnownTypes(GroupVersion, &SwitchCommand{}, &SwitchCommandList{})
		return nil
	})
}
