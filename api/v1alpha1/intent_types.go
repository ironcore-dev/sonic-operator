// SPDX-FileCopyrightText: SAP SE or an SAP affiliate company and IronCore contributors
// SPDX-License-Identifier: Apache-2.0

package v1alpha1

import (
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
)

// Labels the intent compiler sets on every device object it creates. An
// object without them, or without a controller reference to the intent
// object, was not created by the intent compiler and is never changed by it.
const (
	// IntentKindLabel names the kind of the intent object (VPC, Subnet,
	// External) that produced a device object. A SwitchEVPN or SwitchEVPNPeer
	// can select the SwitchVLANVNIs produced by Subnets with
	// mappingSelector: {matchLabels: {sonic.k8c.io/intent: Subnet}}.
	IntentKindLabel = "sonic.k8c.io/intent"
	// IntentNameLabel names the intent object that produced a device object.
	IntentNameLabel = "sonic.k8c.io/intent-name"
)

// Condition types of intent objects. They aggregate the conditions of the
// device objects the intent object produced.
const (
	// IntentConditionCompiled is True when the intent object was turned into
	// device objects and every one of them is Compiled into its switch's
	// SwitchConfig.
	IntentConditionCompiled = "Compiled"
	// IntentConditionApplied is True when every produced device object is
	// Applied on its switch.
	IntentConditionApplied = "Applied"
	// SubnetConditionGateway reports whether the Subnet's gateway is
	// configured on the switches. It is False (reason IRBNotSupported) while
	// the switch agent refuses a VLAN interface on a VLAN with an L2VNI.
	SubnetConditionGateway = "Gateway"
	// IntentConditionProductPolicy is False while the manager does not find
	// the admission policy that reserves the intent layer's device objects
	// for it (config/intent-products) in force. The manager checks this at
	// startup and every minute. Without it, whoever may write device objects
	// may also change which ports are in a tenant's Subnet. It is absent
	// while the policy is in place.
	IntentConditionProductPolicy = "ProductPolicy"
	// SubnetConditionFinalized is True on a deleted Subnet once the manager
	// has released or held its SwitchVLANs and deleted its other device
	// objects. From then on nothing more is done for the Subnet while
	// another finalizer keeps it: the release group may delete the released
	// SwitchVLANs and placeholders, and they are never held again.
	SubnetConditionFinalized = "Finalized"
)

// IntentDeviceObject names one device object an intent object produced.
type IntentDeviceObject struct {
	// Kind is the device kind, for example SwitchVLAN.
	// +required
	Kind string `json:"kind"`
	// Name is the device object's name.
	// +required
	Name string `json:"name"`
	// Switch is the switch the device object configures.
	// +required
	Switch string `json:"switch"`
	// UID is the UID of the device object the intent compiler created. Only
	// the manager writes an intent object's status, so the UID recorded here
	// is the evidence that the intent compiler created (or took, see the
	// documentation) exactly that object; its name, labels and owner
	// references are no such evidence. A status written by an earlier version
	// lists objects without UID; the object of that name is then taken as the
	// product once and its UID recorded.
	// +optional
	UID types.UID `json:"uid,omitempty"`
}

// IntentCreation is the write-ahead record of a device object the intent
// compiler is about to create: it is written into the intent object's status
// before the object is created, so that the compiler recognizes its own
// object when the status write that records its UID fails (a crash, a
// conflict). An object it matches is taken as the product only when it
// carries no member the intent object did not ask for (see the
// documentation); its UID is then recorded and the record dropped.
type IntentCreation struct {
	// Kind is the device kind, for example SwitchVLAN.
	// +required
	Kind string `json:"kind"`
	// Switch is the switch the device object configures.
	// +required
	Switch string `json:"switch"`
	// Name is the name the object is created under, when it is created under
	// a fixed name.
	// +optional
	Name string `json:"name,omitempty"`
	// GenerateName is the generateName the object is created under, when it
	// is created under a generated name (the API server appends five
	// characters).
	// +optional
	GenerateName string `json:"generateName,omitempty"`
}

// IntentStatus is shared by the intent kinds.
type IntentStatus struct {
	// Creating lists the device objects the intent compiler started to create
	// and has not recorded in deviceObjects yet (write-ahead records, see
	// IntentCreation).
	// +optional
	// +listType=atomic
	Creating []IntentCreation `json:"creating,omitempty"`
	// ObservedGeneration is the generation the intent compiler last processed.
	// +optional
	ObservedGeneration int64 `json:"observedGeneration,omitempty"`
	// Switches lists the switches the intent object is compiled for, in name
	// order.
	// +optional
	// +listType=set
	Switches []string `json:"switches,omitempty"`
	// DeviceObjects lists the device objects produced for this intent object,
	// in kind and name order, with their UIDs. It is the intent compiler's
	// only record of which device objects are its products: an object that is
	// not listed here (by UID) is never treated as one, whatever its name,
	// labels or owner references.
	// +optional
	// +listType=atomic
	DeviceObjects []IntentDeviceObject `json:"deviceObjects,omitempty"`
	// Conditions are Compiled and Applied. Each aggregates the condition of
	// the same type of every produced device object; the message names the
	// objects that are not yet True.
	// +optional
	// +listType=map
	// +listMapKey=type
	Conditions []metav1.Condition `json:"conditions,omitempty"`
}

// VPCSpec is a tenant's routing domain: one VRF on every selected switch.
type VPCSpec struct {
	// SwitchSelector selects the switches (normally leaves) the VPC is
	// deployed to. Every Subnet of the VPC is configured on every selected
	// switch.
	// +required
	SwitchSelector metav1.LabelSelector `json:"switchSelector"`
}

// VPCStatus records the VRF allocated to the VPC.
type VPCStatus struct {
	IntentStatus `json:",inline"`
	// VRF is the VRF name allocated to the VPC on every switch. It is
	// allocated once and kept for the life of the VPC, also across manager
	// restarts.
	// +optional
	// +kubebuilder:validation:MaxLength=15
	VRF string `json:"vrf,omitempty"`
}

// +kubebuilder:object:root=true
// +kubebuilder:subresource:status
// +kubebuilder:resource:scope=Cluster
// +kubebuilder:printcolumn:name="VRF",type=string,JSONPath=`.status.vrf`
// +kubebuilder:printcolumn:name="Compiled",type=string,JSONPath=`.status.conditions[?(@.type=="Compiled")].status`
// +kubebuilder:printcolumn:name="Applied",type=string,JSONPath=`.status.conditions[?(@.type=="Applied")].status`
// +kubebuilder:printcolumn:name="Switches",type=string,JSONPath=`.status.switches`,priority=1
// +kubebuilder:printcolumn:name="Age",type=date,JSONPath=`.metadata.creationTimestamp`

// VPC is a tenant network: a VRF on the selected switches. The intent
// compiler (manager flag --enable-intent-compiler) produces one SwitchVRF per
// selected switch, in Manage policy and owned by the VPC.
type VPC struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`
	// +required
	Spec VPCSpec `json:"spec"`
	// +optional
	Status VPCStatus `json:"status,omitempty"`
}

// +kubebuilder:object:root=true

// VPCList contains a list of VPC.
type VPCList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`
	Items           []VPC `json:"items"`
}

// SubnetAttachment attaches one switch port or port channel to the Subnet.
type SubnetAttachment struct {
	// Switch is the name of a switch selected by the Subnet's VPC.
	// +required
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=253
	// +kubebuilder:validation:Pattern=`^[a-z0-9]([a-z0-9.-]*[a-z0-9])?$`
	Switch string `json:"switch"`
	// InterfaceName is the canonical SONiC Ethernet or PortChannel name.
	// +required
	// +kubebuilder:validation:Pattern=`^(Ethernet(0|[1-9][0-9]*)|PortChannel(0|[1-9][0-9]{0,3}))$`
	InterfaceName string `json:"interfaceName"`
	// Tagged carries the Subnet's VLAN tagged. Otherwise it is the port's
	// untagged VLAN.
	// +optional
	Tagged bool `json:"tagged,omitempty"`
}

// SubnetSpec is one Layer-2 segment inside a VPC.
// +kubebuilder:validation:XValidation:rule="!has(self.gateway) || cidr(self.prefix).containsIP(self.gateway)",message="gateway must be inside prefix"
// +kubebuilder:validation:XValidation:rule="!has(self.gateway) || ip(self.gateway).family() == cidr(self.prefix).ip().family()",message="gateway must match the prefix address family"
type SubnetSpec struct {
	// VPC is the name of the VPC the Subnet belongs to.
	// +required
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=253
	// +kubebuilder:validation:XValidation:rule="self == oldSelf",message="vpc is immutable"
	VPC string `json:"vpc"`
	// Prefix is the Subnet's network prefix.
	// +required
	// +kubebuilder:validation:XValidation:rule="self == oldSelf",message="prefix is immutable"
	Prefix NetworkPrefix `json:"prefix"`
	// Gateway is the anycast gateway address for the VLAN interface of every
	// switch of the VPC. Defaults to the first address of the prefix. It is
	// validated but not configured yet: the switch agent refuses a VLAN
	// interface on a VLAN with an L2VNI (IRB is not supported), so the
	// Subnet's Gateway condition is False with reason IRBNotSupported.
	// +optional
	Gateway NetworkIP `json:"gateway,omitempty"`
	// Attachments are the switch ports in the Subnet.
	// +optional
	// +kubebuilder:validation:MaxItems=512
	// +listType=atomic
	Attachments []SubnetAttachment `json:"attachments,omitempty"`
}

// SubnetStatus records the identifiers allocated to the Subnet.
type SubnetStatus struct {
	IntentStatus `json:",inline"`
	// VLANID is the VLAN allocated to the Subnet on every switch of its VPC.
	// It is allocated once and kept for the life of the Subnet, also across
	// manager restarts.
	// +optional
	VLANID uint32 `json:"vlanID,omitempty"`
	// VNI is the L2VNI allocated to the Subnet. Allocated like VLANID.
	// +optional
	VNI uint32 `json:"vni,omitempty"`
	// RouteTarget is the import and export route target of the Subnet's
	// L2VNI. Allocated like VLANID.
	// +optional
	RouteTarget RouteIdentifier `json:"routeTarget,omitempty"`
	// ReleasedVLANs records the SwitchVLANs with members that the intent
	// compiler released while the Subnet exists, for example because their
	// switch left the VPC. Only the intent compiler writes the Subnet's
	// status, so a record here proves that the SwitchVLAN object (by UID) is
	// one the Subnet itself released. The Subnet takes such a SwitchVLAN back
	// when its switch is in the VPC again and the object is unchanged since
	// the release.
	// +optional
	// +kubebuilder:validation:MaxItems=512
	// +listType=map
	// +listMapKey=name
	ReleasedVLANs []SubnetReleasedVLAN `json:"releasedVLANs,omitempty"`
	// VLANMembers records, per switch, every port the intent compiler has
	// decided to put into the Subnet's SwitchVLAN on that switch. A port is
	// recorded before the SwitchVLAN carries it, and stays recorded while it
	// may be in the VLAN on the switch: until the SwitchVLAN is released or,
	// with --deliver-switchconfig, until the switch confirmed that the port
	// is no longer a member. Only the intent compiler
	// writes the Subnet's status, so a member of the Subnet's SwitchVLAN that
	// is not recorded here was not put there by the intent compiler; a
	// recorded port is held by the Subnet even while its SwitchVLAN does not
	// exist.
	// +optional
	// +kubebuilder:validation:MaxItems=1024
	// +listType=map
	// +listMapKey=switch
	VLANMembers []SubnetVLANMembers `json:"vlanMembers,omitempty"`
	// VLANMembersRecorded is set by an intent compiler that records members
	// in VLANMembers, at its first write of the Subnet's status. A status
	// that lists device objects but does not have it was written by a
	// version without member records: only then are the members of the
	// Subnet's SwitchVLANs that the status lists and an attachment asks for
	// recorded from the SwitchVLANs. A Subnet whose status was lost never
	// re-learns members or values from device objects.
	// +optional
	VLANMembersRecorded bool `json:"vlanMembersRecorded,omitempty"`
}

// SubnetVLANMembers are the ports the intent compiler put into the Subnet's
// SwitchVLAN on one switch.
type SubnetVLANMembers struct {
	// Switch is the name of the switch.
	// +required
	Switch string `json:"switch"`
	// Members of the Subnet's SwitchVLAN on the switch.
	// +optional
	// +listType=atomic
	// +kubebuilder:validation:MaxItems=512
	Members []SwitchVLANMember `json:"members,omitempty"`
}

// SubnetReleasedVLAN is a SwitchVLAN as the intent compiler released it.
type SubnetReleasedVLAN struct {
	// Name of the SwitchVLAN.
	// +required
	Name string `json:"name"`
	// UID of the SwitchVLAN object.
	// +required
	UID types.UID `json:"uid"`
	// Switch the SwitchVLAN is on.
	// +required
	Switch string `json:"switch"`
	// VLANID of the SwitchVLAN.
	// +required
	VLANID uint32 `json:"vlanID"`
	// Members of the SwitchVLAN when it was released.
	// +optional
	// +listType=atomic
	// +kubebuilder:validation:MaxItems=512
	Members []SwitchVLANMember `json:"members,omitempty"`
}

// +kubebuilder:object:root=true
// +kubebuilder:subresource:status
// +kubebuilder:resource:scope=Cluster
// +kubebuilder:printcolumn:name="VPC",type=string,JSONPath=`.spec.vpc`
// +kubebuilder:printcolumn:name="Prefix",type=string,JSONPath=`.spec.prefix`
// +kubebuilder:printcolumn:name="VLAN",type=integer,JSONPath=`.status.vlanID`
// +kubebuilder:printcolumn:name="VNI",type=integer,JSONPath=`.status.vni`
// +kubebuilder:printcolumn:name="Compiled",type=string,JSONPath=`.status.conditions[?(@.type=="Compiled")].status`
// +kubebuilder:printcolumn:name="Applied",type=string,JSONPath=`.status.conditions[?(@.type=="Applied")].status`
// +kubebuilder:printcolumn:name="RT",type=string,JSONPath=`.status.routeTarget`,priority=1
// +kubebuilder:printcolumn:name="Age",type=date,JSONPath=`.metadata.creationTimestamp`

// Subnet is a Layer-2 segment of a VPC, stretched over EVPN. The intent
// compiler produces, per switch of the VPC, a SwitchVLAN and a SwitchVLANVNI,
// in Manage policy and owned by the Subnet. It produces no gateway VLAN
// interface while the switch agent does not support IRB (condition Gateway).
type Subnet struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`
	// +required
	Spec SubnetSpec `json:"spec"`
	// +optional
	Status SubnetStatus `json:"status,omitempty"`
}

// +kubebuilder:object:root=true

// SubnetList contains a list of Subnet.
type SubnetList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`
	Items           []Subnet `json:"items"`
}

// VPCPeeringSpec connects the routing domains of two VPCs.
// +kubebuilder:validation:XValidation:rule="self.vpcs[0] != self.vpcs[1]",message="a VPC cannot peer with itself"
type VPCPeeringSpec struct {
	// VPCs names the two peered VPCs.
	// +required
	// +kubebuilder:validation:MinItems=2
	// +kubebuilder:validation:MaxItems=2
	// +kubebuilder:validation:items:MinLength=1
	// +kubebuilder:validation:items:MaxLength=253
	// +kubebuilder:validation:XValidation:rule="self == oldSelf",message="vpcs is immutable"
	// +listType=atomic
	VPCs []string `json:"vpcs"`
}

// +kubebuilder:object:root=true
// +kubebuilder:subresource:status
// +kubebuilder:resource:scope=Cluster
// +kubebuilder:printcolumn:name="VPCs",type=string,JSONPath=`.spec.vpcs`
// +kubebuilder:printcolumn:name="Compiled",type=string,JSONPath=`.status.conditions[?(@.type=="Compiled")].status`
// +kubebuilder:printcolumn:name="Reason",type=string,JSONPath=`.status.conditions[?(@.type=="Compiled")].reason`
// +kubebuilder:printcolumn:name="Age",type=date,JSONPath=`.metadata.creationTimestamp`

// VPCPeering leaks routes between two VPCs. Schema version 1 of SwitchConfig
// cannot express route leaking between VRFs, so the intent compiler validates
// a VPCPeering and reports Compiled=False with reason NotRepresentable; it
// produces no device objects.
type VPCPeering struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`
	// +required
	Spec VPCPeeringSpec `json:"spec"`
	// +optional
	Status IntentStatus `json:"status,omitempty"`
}

// +kubebuilder:object:root=true

// VPCPeeringList contains a list of VPCPeering.
type VPCPeeringList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`
	Items           []VPCPeering `json:"items"`
}

// ExternalPeer is the external router's BGP session.
type ExternalPeer struct {
	// Address is the external router's address on the link.
	// +required
	Address NetworkIP `json:"address"`
	// ASN is the external router's autonomous system number.
	// +required
	// +kubebuilder:validation:Minimum=1
	// +kubebuilder:validation:Maximum=4294967295
	// +kubebuilder:validation:Format=int64
	ASN uint32 `json:"asn"`
}

// ExternalSpec connects one VPC to an external router through a routed port
// of one border switch.
// +kubebuilder:validation:XValidation:rule="cidr(self.address).ip().family() == ip(self.peer.address).family()",message="peer address must match the interface address family"
// +kubebuilder:validation:XValidation:rule="cidr(self.address).masked().containsIP(self.peer.address)",message="peer address must be on the link"
type ExternalSpec struct {
	// VPC is the name of the VPC whose routes are exchanged.
	// +required
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=253
	// +kubebuilder:validation:XValidation:rule="self == oldSelf",message="vpc is immutable"
	VPC string `json:"vpc"`
	// Switch is the border switch. It must be selected by the VPC and have a
	// managed default-VRF SwitchBGP, whose ASN and router ID the VPC's BGP
	// instance uses.
	// +required
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=253
	// +kubebuilder:validation:Pattern=`^[a-z0-9]([a-z0-9.-]*[a-z0-9])?$`
	// +kubebuilder:validation:XValidation:rule="self == oldSelf",message="switch is immutable"
	Switch string `json:"switch"`
	// InterfaceName is the routed port towards the external router. It is
	// bound to the VPC's VRF.
	// +required
	// +kubebuilder:validation:Pattern=`^(Ethernet(0|[1-9][0-9]*)|PortChannel(0|[1-9][0-9]{0,3}))$`
	// +kubebuilder:validation:XValidation:rule="self == oldSelf",message="interfaceName is immutable"
	InterfaceName string `json:"interfaceName"`
	// Address is the switch's interface address on the link, with its prefix
	// length.
	// +required
	Address NetworkInterfaceAddress `json:"address"`
	// Peer is the external router's BGP session.
	// +required
	Peer ExternalPeer `json:"peer"`
	// ImportPrefixes are the prefixes accepted from the external router, for
	// example 0.0.0.0/0. Empty accepts nothing.
	// +optional
	// +listType=set
	// +kubebuilder:validation:MaxItems=256
	ImportPrefixes []NetworkPrefix `json:"importPrefixes,omitempty"`
}

// +kubebuilder:object:root=true
// +kubebuilder:subresource:status
// +kubebuilder:resource:scope=Cluster
// +kubebuilder:printcolumn:name="VPC",type=string,JSONPath=`.spec.vpc`
// +kubebuilder:printcolumn:name="Switch",type=string,JSONPath=`.spec.switch`
// +kubebuilder:printcolumn:name="Peer",type=string,JSONPath=`.spec.peer.address`
// +kubebuilder:printcolumn:name="Compiled",type=string,JSONPath=`.status.conditions[?(@.type=="Compiled")].status`
// +kubebuilder:printcolumn:name="Applied",type=string,JSONPath=`.status.conditions[?(@.type=="Applied")].status`
// +kubebuilder:printcolumn:name="Age",type=date,JSONPath=`.metadata.creationTimestamp`

// External connects a VPC to an external router over eBGP. The intent
// compiler produces, on the border switch, a SwitchL3Interface for the routed
// port, a SwitchBGP instance in the VPC's VRF that advertises the VPC's Subnet
// prefixes, and a SwitchBGPPeer for the external router, in Manage policy and
// owned by the External.
type External struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`
	// +required
	Spec ExternalSpec `json:"spec"`
	// +optional
	Status IntentStatus `json:"status,omitempty"`
}

// +kubebuilder:object:root=true

// ExternalList contains a list of External.
type ExternalList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`
	Items           []External `json:"items"`
}

func init() {
	SchemeBuilder.Register(func(s *runtime.Scheme) error {
		s.AddKnownTypes(GroupVersion,
			&VPC{}, &VPCList{}, &Subnet{}, &SubnetList{},
			&VPCPeering{}, &VPCPeeringList{}, &External{}, &ExternalList{})
		return nil
	})
}
