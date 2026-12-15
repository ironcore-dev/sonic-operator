// SPDX-FileCopyrightText: SAP SE or an SAP affiliate company and IronCore contributors
// SPDX-License-Identifier: Apache-2.0

package v1alpha1

import (
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
)

const (
	// SwitchConfigNamespace is the namespace that holds one SwitchConfig, one
	// Secret, one Lease and one SwitchCommand per switch, each named after the
	// switch.
	SwitchConfigNamespace = "sonic-switches"

	// SwitchConfigSchemaVersion is the newest spec schema version described by
	// these types. The compiler never emits a version that the switch's
	// status.supportedSchemaVersions does not list.
	SwitchConfigSchemaVersion int32 = 1

	// SwitchConfigSizeBudget is the largest serialized SwitchConfig, in bytes,
	// that the compiler may write. Above it the switch is marked Compiled=False.
	SwitchConfigSizeBudget = 512 * 1024
)

// SwitchConfig condition types. Each is reported for status.attemptedGeneration.
const (
	// SwitchConfigConditionConfigured is True when the generation was written
	// to the device configuration and confirmed.
	SwitchConfigConditionConfigured = "Configured"
	// SwitchConfigConditionRunning is True when runtime state reflects the
	// generation and the required daemons are healthy.
	SwitchConfigConditionRunning = "Running"
	// SwitchConfigConditionPersisted is True when the generation was saved so
	// that it survives a reboot.
	SwitchConfigConditionPersisted = "Persisted"
)

// SwitchConfig condition reasons that the switch side reports.
const (
	// SwitchConfigReasonRolledBack means the generation was rolled back and is
	// latched in status.failedGeneration until the spec changes.
	SwitchConfigReasonRolledBack = "RolledBack"
	// SwitchConfigReasonOwnershipUnknown means the switch lost its record of the
	// previously owned keys and deletes nothing until an operator confirms.
	SwitchConfigReasonOwnershipUnknown = "OwnershipUnknown"
	// SwitchConfigReasonForeignConflict means owned configuration conflicts with
	// foreign configuration that the switch leaves untouched.
	SwitchConfigReasonForeignConflict = "ForeignConflict"
	// SwitchConfigReasonUnsupportedSchema means spec.schemaVersion is not in
	// status.supportedSchemaVersions.
	SwitchConfigReasonUnsupportedSchema = "UnsupportedSchemaVersion"
)

// SwitchSecretKey names a key in the switch's own Secret: the Secret in the
// SwitchConfig's namespace with the SwitchConfig's name. Secret values are
// never inlined in a SwitchConfig.
// +kubebuilder:validation:MinLength=1
// +kubebuilder:validation:MaxLength=253
// +kubebuilder:validation:Pattern=`^[-._a-zA-Z0-9]+$`
type SwitchSecretKey string

// VLANRange is one VLAN ID or an inclusive ascending range such as 100-599.
// +kubebuilder:validation:MaxLength=9
// +kubebuilder:validation:Pattern=`^(409[0-4]|40[0-8][0-9]|[1-3][0-9]{3}|[1-9][0-9]{0,2})(-(409[0-4]|40[0-8][0-9]|[1-3][0-9]{3}|[1-9][0-9]{0,2}))?$`
// +kubebuilder:validation:XValidation:rule="!self.contains('-') || int(self.split('-')[0]) < int(self.split('-')[1])",message="VLAN range must be ascending"
type VLANRange string

// SwitchConfigSpec is the vendor-neutral model of a whole switch, compiled from
// the device resources. Every key present in the spec is owned by the operator;
// spec.ownership lists only observed keys and shared fields.
//
// An optional field that is omitted is not written by the switch. It does not
// reset the native value.
// +kubebuilder:validation:XValidation:rule="!has(self.vlans) || !self.vlans.exists(v, has(v.l2vni)) || has(self.vxlan)",message="VLANs with an L2VNI require vxlan"
// +kubebuilder:validation:XValidation:rule="!has(self.evpnPeers) || size(self.evpnPeers) == 0 || has(self.vxlan)",message="evpnPeers require vxlan"
type SwitchConfigSpec struct {
	// SchemaVersion is the version of this spec's schema, set by the compiler.
	// +required
	// +kubebuilder:validation:Minimum=1
	SchemaVersion int32 `json:"schemaVersion"`

	// System holds host-level settings.
	// +optional
	System *SwitchConfigSystem `json:"system,omitempty"`

	// Management configures the out-of-band management interface.
	// +optional
	Management *SwitchConfigManagement `json:"management,omitempty"`

	// Breakouts set the layout of parent ports. They are applied before Ports.
	// +optional
	// +listType=map
	// +listMapKey=port
	// +kubebuilder:validation:MaxItems=256
	Breakouts []SwitchConfigBreakout `json:"breakouts,omitempty"`

	// Ports configures front-panel Ethernet interfaces.
	// +optional
	// +listType=map
	// +listMapKey=name
	// +kubebuilder:validation:MaxItems=512
	Ports []SwitchConfigPort `json:"ports,omitempty"`

	// PortChannels configures LACP link aggregation groups.
	// +optional
	// +listType=map
	// +listMapKey=name
	// +kubebuilder:validation:MaxItems=512
	PortChannels []SwitchConfigPortChannel `json:"portChannels,omitempty"`

	// VLANs declares the VLANs on the switch. Membership is set per port and
	// port channel, as VLAN ranges.
	// +optional
	// +listType=map
	// +listMapKey=id
	// +kubebuilder:validation:MaxItems=4094
	VLANs []SwitchConfigVLAN `json:"vlans,omitempty"`

	// VRFs declares the non-default VRFs.
	// +optional
	// +listType=map
	// +listMapKey=name
	// +kubebuilder:validation:MaxItems=512
	VRFs []SwitchConfigVRF `json:"vrfs,omitempty"`

	// L3Interfaces binds Ethernet, PortChannel, VLAN and Loopback interfaces to
	// a VRF and assigns addresses.
	// +optional
	// +listType=map
	// +listMapKey=name
	// +kubebuilder:validation:MaxItems=2048
	L3Interfaces []SwitchConfigL3Interface `json:"l3Interfaces,omitempty"`

	// StaticRoutes declares static routes per VRF.
	// +optional
	// +listType=map
	// +listMapKey=vrf
	// +listMapKey=prefix
	// +kubebuilder:validation:MaxItems=2048
	StaticRoutes []SwitchConfigStaticRoute `json:"staticRoutes,omitempty"`

	// BGP declares one BGP instance per VRF.
	// +optional
	// +listType=map
	// +listMapKey=vrf
	// +kubebuilder:validation:MaxItems=256
	BGP []SwitchConfigBGP `json:"bgp,omitempty"`

	// BGPPeers declares BGP neighbors. Each refers to the BGP instance of its VRF.
	// +optional
	// +listType=map
	// +listMapKey=vrf
	// +listMapKey=address
	// +kubebuilder:validation:MaxItems=512
	BGPPeers []SwitchConfigBGPPeer `json:"bgpPeers,omitempty"`

	// VXLAN configures the local VTEP and global EVPN advertisement.
	// +optional
	VXLAN *SwitchConfigVXLAN `json:"vxlan,omitempty"`

	// EVPNPeers enables the L2VPN EVPN address family on BGP neighbors of the
	// default VRF.
	// +optional
	// +listType=map
	// +listMapKey=address
	// +kubebuilder:validation:MaxItems=256
	EVPNPeers []SwitchConfigEVPNPeer `json:"evpnPeers,omitempty"`

	// MLAG configures the multi-chassis LAG domain shared with one peer switch.
	// +optional
	MLAG *SwitchConfigMLAG `json:"mlag,omitempty"`

	// ACLTables declares access control tables and the interfaces they are
	// bound to.
	// +optional
	// +listType=map
	// +listMapKey=name
	// +kubebuilder:validation:MaxItems=64
	ACLTables []SwitchConfigACLTable `json:"aclTables,omitempty"`

	// QoS declares classification maps and schedulers. Ports bind them.
	// +optional
	QoS *SwitchConfigQoS `json:"qos,omitempty"`

	// Buffers declares buffer pools and profiles. Ports bind profiles.
	// +optional
	Buffers *SwitchConfigBuffers `json:"buffers,omitempty"`

	// Ownership lists the keys that are observed rather than owned, and the
	// owned fields of keys shared with foreign configuration. Every other key
	// present in this spec is owned; anything else on the device is foreign.
	// +optional
	Ownership *SwitchConfigOwnership `json:"ownership,omitempty"`
}

// SwitchConfigSystem holds host-level settings.
type SwitchConfigSystem struct {
	// Hostname is the switch's host name.
	// +optional
	// +kubebuilder:validation:Pattern=`^[a-z0-9]([-a-z0-9]*[a-z0-9])?(\.[a-z0-9]([-a-z0-9]*[a-z0-9])?)*$`
	// +kubebuilder:validation:MaxLength=253
	Hostname string `json:"hostname,omitempty"`

	// FRRMode is the routing configuration framework: Unified (frrcfgd) or
	// Traditional (bgpcfgd).
	// +optional
	// +kubebuilder:validation:Enum=Unified;Traditional
	FRRMode string `json:"frrMode,omitempty"`

	// NTP configures time synchronisation.
	// +optional
	NTP *SystemNTP `json:"ntp,omitempty"`

	// SNMP configures the read-only SNMP agent.
	// +optional
	SNMP *SwitchConfigSNMP `json:"snmp,omitempty"`
}

// SwitchConfigSNMP configures the read-only SNMP agent. Secrets are referenced
// by key in the switch's own Secret.
type SwitchConfigSNMP struct {
	// +required
	// +kubebuilder:validation:MaxLength=256
	Location string `json:"location"`
	// +optional
	// +kubebuilder:validation:MaxLength=256
	Contact string `json:"contact,omitempty"`
	// CommunitySecretKey supplies the sole read-only community. Omission
	// declares no communities.
	// +optional
	CommunitySecretKey SwitchSecretKey `json:"communitySecretKey,omitempty"`
	// Users is the complete set of read-only SNMPv3 USM users.
	// +optional
	// +kubebuilder:validation:MaxItems=8
	// +listType=map
	// +listMapKey=name
	Users []SwitchConfigSNMPUser `json:"users,omitempty"`
}

// SwitchConfigSNMPUser is a read-only SNMPv3 user.
// +kubebuilder:validation:XValidation:rule="self.securityLevel != 'authPriv' || has(self.privPasswordSecretKey)",message="authPriv requires privPasswordSecretKey"
// +kubebuilder:validation:XValidation:rule="self.securityLevel != 'authNoPriv' || (!has(self.privPasswordSecretKey) && !has(self.privProtocol))",message="authNoPriv must not declare privacy settings"
type SwitchConfigSNMPUser struct {
	// +required
	// +kubebuilder:validation:MinLength=4
	// +kubebuilder:validation:MaxLength=32
	// +kubebuilder:validation:Pattern=`^[A-Za-z0-9._-]+$`
	Name string `json:"name"`
	// +required
	// +kubebuilder:validation:Enum=authNoPriv;authPriv
	SecurityLevel string `json:"securityLevel"`
	// +required
	// +kubebuilder:validation:Enum=SHA
	AuthProtocol string `json:"authProtocol"`
	// +required
	AuthPasswordSecretKey SwitchSecretKey `json:"authPasswordSecretKey"`
	// +optional
	// +kubebuilder:validation:Enum=AES
	PrivProtocol string `json:"privProtocol,omitempty"`
	// +optional
	PrivPasswordSecretKey SwitchSecretKey `json:"privPasswordSecretKey,omitempty"`
}

// SwitchConfigManagement configures the out-of-band management interface.
type SwitchConfigManagement struct {
	// +required
	// +kubebuilder:validation:Enum=eth0
	Interface string `json:"interface"`
	// +required
	// +kubebuilder:validation:MinItems=1
	// +kubebuilder:validation:MaxItems=8
	// +listType=map
	// +listMapKey=prefix
	Addresses []ManagementAddress `json:"addresses"`
	// MAC overrides the management interface MAC only.
	// +optional
	// +kubebuilder:validation:Pattern=`^([0-9a-f]{2}:){5}[0-9a-f]{2}$`
	MAC string `json:"mac,omitempty"`
	// RollbackSeconds is the commit-confirm deadline of a management change:
	// the switch rolls the change back unless it is confirmed in time.
	// +required
	// +kubebuilder:validation:Minimum=30
	// +kubebuilder:validation:Maximum=600
	RollbackSeconds int32 `json:"rollbackSeconds"`
}

// SwitchConfigBreakout sets the layout of one parent port.
type SwitchConfigBreakout struct {
	// +required
	// +kubebuilder:validation:MaxLength=32
	// +kubebuilder:validation:Pattern=`^Ethernet(0|[1-9][0-9]*)$`
	Port string `json:"port"`
	// Mode is a breakout mode supported by the switch profile, e.g. 4x25G.
	// +required
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=128
	Mode string `json:"mode"`
	// ChildAdminState is the admin state given to child ports this breakout
	// creates. Child ports that already exist keep their state.
	// +required
	// +kubebuilder:validation:Enum=Up;Down
	ChildAdminState AdminState `json:"childAdminState"`
}

// SwitchConfigVLANMembership is the VLAN membership of one port or port
// channel. Tagged membership is stored as ranges, never one entry per VLAN.
// +kubebuilder:validation:XValidation:rule="has(self.untagged) || (has(self.tagged) && size(self.tagged) > 0)",message="at least one untagged or tagged VLAN is required"
type SwitchConfigVLANMembership struct {
	// Untagged is the access or native VLAN.
	// +optional
	// +kubebuilder:validation:Minimum=1
	// +kubebuilder:validation:Maximum=4094
	Untagged *uint32 `json:"untagged,omitempty"`
	// Tagged lists VLAN IDs and ranges carried tagged.
	// +optional
	// +listType=set
	// +kubebuilder:validation:MaxItems=256
	Tagged []VLANRange `json:"tagged,omitempty"`
}

// SwitchConfigPort configures one front-panel Ethernet interface.
type SwitchConfigPort struct {
	// Name is the canonical native interface name.
	// +required
	// +kubebuilder:validation:MaxLength=32
	// +kubebuilder:validation:Pattern=`^Ethernet(0|[1-9][0-9]*)$`
	Name string `json:"name"`
	// +optional
	// +kubebuilder:validation:Enum=Up;Down
	AdminState AdminState `json:"adminState,omitempty"`
	// Speed is in Mbit/s and must be supported by the switch profile.
	// +optional
	// +kubebuilder:validation:Minimum=1
	// +kubebuilder:validation:Maximum=1600000
	Speed *uint32 `json:"speed,omitempty"`
	// +optional
	// +kubebuilder:validation:Minimum=1280
	// +kubebuilder:validation:Maximum=9216
	MTU *uint32 `json:"mtu,omitempty"`
	// +optional
	// +kubebuilder:validation:Enum=none;rs;fc
	FEC string `json:"fec,omitempty"`
	// VLANs is the port's VLAN membership. A port that is a port channel
	// member or an L3 interface has none.
	// +optional
	VLANs *SwitchConfigVLANMembership `json:"vlans,omitempty"`
	// QoS binds classification maps and queue schedulers.
	// +optional
	QoS *SwitchConfigPortQoS `json:"qos,omitempty"`
	// Buffers binds buffer profiles to priority groups and queues.
	// +optional
	Buffers *SwitchConfigPortBuffers `json:"buffers,omitempty"`
}

// SwitchConfigPortChannel configures one LACP link aggregation group.
// +kubebuilder:validation:XValidation:rule="!has(self.minLinks) || self.minLinks <= size(self.members)",message="minLinks must not exceed the member count"
type SwitchConfigPortChannel struct {
	// +required
	// +kubebuilder:validation:MaxLength=15
	// +kubebuilder:validation:Pattern=`^PortChannel(0|[1-9][0-9]{0,3})$`
	Name string `json:"name"`
	// +required
	// +listType=set
	// +kubebuilder:validation:MinItems=1
	// +kubebuilder:validation:MaxItems=64
	// +kubebuilder:validation:items:MaxLength=32
	// +kubebuilder:validation:items:Pattern=`^Ethernet(0|[1-9][0-9]*)$`
	Members []string `json:"members"`
	// +optional
	// +kubebuilder:validation:Minimum=1
	// +kubebuilder:validation:Maximum=64
	MinLinks *uint32 `json:"minLinks,omitempty"`
	// +optional
	// +kubebuilder:validation:Enum=active
	LACPMode string `json:"lacpMode,omitempty"`
	// +optional
	FastRate *bool `json:"fastRate,omitempty"`
	// +optional
	// +kubebuilder:validation:Minimum=1280
	// +kubebuilder:validation:Maximum=9216
	MTU *uint32 `json:"mtu,omitempty"`
	// +optional
	// +kubebuilder:validation:Enum=Up;Down
	AdminState AdminState `json:"adminState,omitempty"`
	// VLANs is the port channel's VLAN membership.
	// +optional
	VLANs *SwitchConfigVLANMembership `json:"vlans,omitempty"`
}

// SwitchConfigVLAN declares one VLAN.
type SwitchConfigVLAN struct {
	// +required
	// +kubebuilder:validation:Minimum=1
	// +kubebuilder:validation:Maximum=4094
	ID uint32 `json:"id"`
	// L2VNI maps the VLAN to a VXLAN network identifier.
	// +optional
	L2VNI *SwitchConfigL2VNI `json:"l2vni,omitempty"`
	// DHCPRelay relays DHCP from the VLAN interface.
	// +optional
	DHCPRelay *SwitchConfigDHCPRelay `json:"dhcpRelay,omitempty"`
}

// SwitchConfigL2VNI maps a VLAN to an L2VNI with explicit EVPN route policy.
type SwitchConfigL2VNI struct {
	// +required
	// +kubebuilder:validation:Minimum=1
	// +kubebuilder:validation:Maximum=16777215
	VNI uint32 `json:"vni"`
	// +required
	RouteDistinguisher RouteIdentifier `json:"routeDistinguisher"`
	// +required
	// +kubebuilder:validation:MinItems=1
	// +kubebuilder:validation:MaxItems=8
	// +listType=set
	ImportRouteTargets []RouteIdentifier `json:"importRouteTargets"`
	// +required
	// +kubebuilder:validation:MinItems=1
	// +kubebuilder:validation:MaxItems=8
	// +listType=set
	ExportRouteTargets []RouteIdentifier `json:"exportRouteTargets"`
	// Advertise includes this VNI in EVPN advertisement when vxlan.evpnAdminState is Up.
	// +optional
	Advertise bool `json:"advertise,omitempty"`
}

// SwitchConfigDHCPRelay relays DHCP requests from a VLAN interface.
// +kubebuilder:validation:XValidation:rule="(has(self.ipv4Servers) && size(self.ipv4Servers) > 0) || (has(self.ipv6Servers) && size(self.ipv6Servers) > 0)",message="at least one relay server is required"
type SwitchConfigDHCPRelay struct {
	// +optional
	// +listType=set
	// +kubebuilder:validation:MaxItems=16
	// +kubebuilder:validation:items:MaxLength=15
	// +kubebuilder:validation:XValidation:rule="self.all(a, isIP(a) && ip(a).family() == 4)",message="ipv4Servers must contain IPv4 addresses"
	IPv4Servers []string `json:"ipv4Servers,omitempty"`
	// +optional
	// +listType=set
	// +kubebuilder:validation:MaxItems=16
	// +kubebuilder:validation:items:MaxLength=45
	// +kubebuilder:validation:XValidation:rule="self.all(a, isIP(a) && ip(a).family() == 6)",message="ipv6Servers must contain IPv6 addresses"
	IPv6Servers []string `json:"ipv6Servers,omitempty"`
}

// SwitchConfigVRF declares one non-default VRF.
type SwitchConfigVRF struct {
	// +required
	// +kubebuilder:validation:MaxLength=15
	// +kubebuilder:validation:Pattern=`^Vrf[A-Za-z0-9_-]{1,12}$`
	Name string `json:"name"`
}

// SwitchConfigL3Interface binds an interface to a VRF and assigns addresses.
type SwitchConfigL3Interface struct {
	// +required
	// +kubebuilder:validation:MaxLength=32
	// +kubebuilder:validation:Pattern=`^(Ethernet(0|[1-9][0-9]*)|PortChannel(0|[1-9][0-9]{0,3})|Vlan[1-9][0-9]{0,3}|Loopback(0|[1-9][0-9]{0,3}))$`
	// +kubebuilder:validation:XValidation:rule="!self.startsWith('Vlan') || int(self.substring(4)) <= 4094",message="VLAN interface ID must be 1..4094"
	// +kubebuilder:validation:XValidation:rule="!self.startsWith('Loopback') || int(self.substring(8)) <= 4095",message="Loopback interface ID must be 0..4095"
	Name string `json:"name"`
	// +required
	VRF NetworkVRFName `json:"vrf"`
	// Addresses keep their host bits.
	// +optional
	// +listType=set
	// +kubebuilder:validation:MaxItems=64
	Addresses []NetworkInterfaceAddress `json:"addresses,omitempty"`
}

// SwitchConfigStaticRoute declares one static route.
// +kubebuilder:validation:XValidation:rule="self.nextHops.all(n, ip(n.address).family() == cidr(self.prefix).ip().family())",message="next hops must match the prefix address family"
type SwitchConfigStaticRoute struct {
	// +required
	VRF NetworkVRFName `json:"vrf"`
	// +required
	Prefix NetworkPrefix `json:"prefix"`
	// +required
	// +listType=map
	// +listMapKey=address
	// +kubebuilder:validation:MinItems=1
	// +kubebuilder:validation:MaxItems=64
	NextHops []StaticRouteNextHop `json:"nextHops"`
}

// SwitchConfigBGP declares the BGP instance of one VRF.
type SwitchConfigBGP struct {
	// +required
	VRF NetworkVRFName `json:"vrf"`
	// +required
	// +kubebuilder:validation:Minimum=1
	// +kubebuilder:validation:Maximum=4294967295
	// +kubebuilder:validation:Format=int64
	LocalASN uint32 `json:"localASN"`
	// +required
	// +kubebuilder:validation:MaxLength=15
	// +kubebuilder:validation:XValidation:rule="isIP(self) && ip(self).family() == 4",message="routerID must be IPv4"
	RouterID string `json:"routerID"`
	// Prefixes is the advertisement allowlist; empty advertises nothing.
	// +optional
	// +listType=set
	// +kubebuilder:validation:MaxItems=256
	Prefixes []NetworkPrefix `json:"prefixes,omitempty"`
}

// SwitchConfigBGPPeer declares one BGP neighbor.
// +kubebuilder:validation:XValidation:rule="!has(self.localAddress) || ip(self.localAddress).family() == ip(self.address).family()",message="localAddress must match the peer address family"
type SwitchConfigBGPPeer struct {
	// +required
	VRF NetworkVRFName `json:"vrf"`
	// +required
	Address NetworkIP `json:"address"`
	// +required
	// +kubebuilder:validation:Minimum=1
	// +kubebuilder:validation:Maximum=4294967295
	// +kubebuilder:validation:Format=int64
	RemoteASN uint32 `json:"remoteASN"`
	// +optional
	LocalAddress NetworkIP `json:"localAddress,omitempty"`
	// AddressFamilies lists the unicast families. EVPN is set in evpnPeers.
	// +optional
	// +listType=set
	// +kubebuilder:validation:MaxItems=2
	// +kubebuilder:validation:items:Enum=ipv4Unicast;ipv6Unicast
	AddressFamilies []string `json:"addressFamilies,omitempty"`
	// +required
	// +kubebuilder:validation:Enum=Up;Down
	AdminState AdminState `json:"adminState"`
	// +optional
	// +kubebuilder:validation:Minimum=1
	// +kubebuilder:validation:Maximum=4294967295
	// +kubebuilder:validation:Format=int64
	MaxPrefixes *uint32 `json:"maxPrefixes,omitempty"`
	// ImportPrefixes is the inbound allowlist; empty accepts nothing.
	// +optional
	// +listType=set
	// +kubebuilder:validation:MaxItems=256
	ImportPrefixes []NetworkPrefix `json:"importPrefixes,omitempty"`
	// PasswordSecretKey refers to the session password in the switch's Secret.
	// +optional
	PasswordSecretKey SwitchSecretKey `json:"passwordSecretKey,omitempty"`
}

// SwitchConfigVXLAN configures the local VTEP.
type SwitchConfigVXLAN struct {
	// +required
	TunnelName RedundancyName `json:"tunnelName"`
	// +required
	SourceAddress RedundancyIPv4 `json:"sourceAddress"`
	// +required
	EVPNNVO RedundancyName `json:"evpnNVO"`
	// EVPNAdminState enables EVPN advertisement of the VNIs marked advertise.
	// +required
	// +kubebuilder:validation:Enum=Up;Down
	EVPNAdminState AdminState `json:"evpnAdminState"`
}

// SwitchConfigEVPNPeer enables the EVPN address family on a BGP neighbor of
// the default VRF, which must also be listed in bgpPeers.
// +kubebuilder:validation:XValidation:rule="ip(self.address).family() == ip(self.localAddress).family()",message="localAddress must match peer address family"
type SwitchConfigEVPNPeer struct {
	// +required
	Address NetworkIP `json:"address"`
	// +required
	LocalAddress NetworkIP `json:"localAddress"`
	// Role distinguishes local VTEP participation from spine transit.
	// +required
	// +kubebuilder:validation:Enum=Leaf;Transit
	Role string `json:"role"`
	// +required
	// +kubebuilder:validation:Enum=Up;Down
	AdminState AdminState `json:"adminState"`
	// +optional
	// +kubebuilder:validation:MaxItems=16
	// +listType=set
	ImportRouteTargets []RouteIdentifier `json:"importRouteTargets,omitempty"`
	// +optional
	// +kubebuilder:validation:MaxItems=16
	// +listType=set
	ExportRouteTargets []RouteIdentifier `json:"exportRouteTargets,omitempty"`
}

// SwitchConfigMLAG configures the MLAG domain.
// +kubebuilder:validation:XValidation:rule="self.localAddress != self.peerAddress",message="peer and local addresses must differ"
// +kubebuilder:validation:XValidation:rule="self.members.all(m, m != self.peerLink)",message="peerLink cannot be an MLAG member"
// +kubebuilder:validation:XValidation:rule="self.sessionTimeout >= 3 * self.keepaliveInterval",message="sessionTimeout must be at least three keepalive intervals"
type SwitchConfigMLAG struct {
	// +required
	// +kubebuilder:validation:Minimum=1
	// +kubebuilder:validation:Maximum=4095
	DomainID uint32 `json:"domainID"`
	// +required
	LocalAddress RedundancyIPv4 `json:"localAddress"`
	// +required
	PeerAddress RedundancyIPv4 `json:"peerAddress"`
	// +required
	PeerLink MLAGPortChannel `json:"peerLink"`
	// +required
	// +kubebuilder:validation:MinItems=1
	// +kubebuilder:validation:MaxItems=256
	// +listType=set
	Members []MLAGPortChannel `json:"members"`
	// KeepaliveInterval is in seconds.
	// +required
	// +kubebuilder:validation:Minimum=1
	// +kubebuilder:validation:Maximum=60
	KeepaliveInterval uint32 `json:"keepaliveInterval"`
	// SessionTimeout is in seconds.
	// +required
	// +kubebuilder:validation:Minimum=2
	// +kubebuilder:validation:Maximum=3600
	SessionTimeout uint32 `json:"sessionTimeout"`
}

// SwitchConfigACLTable is an ACL table, its rules and its bindings. Rule
// priorities must be unique; the compiler checks this.
// +kubebuilder:validation:XValidation:rule="self.rules.all(r, !has(r.source) || (isCIDR(r.source) && cidr(r.source).ip().family() == (self.family == 'IPv4' ? 4 : 6)))",message="source must match table family"
// +kubebuilder:validation:XValidation:rule="self.rules.all(r, !has(r.destination) || (isCIDR(r.destination) && cidr(r.destination).ip().family() == (self.family == 'IPv4' ? 4 : 6)))",message="destination must match table family"
type SwitchConfigACLTable struct {
	// +required
	Name TrafficPolicyName `json:"name"`
	// +required
	// +kubebuilder:validation:Enum=IPv4;IPv6
	Family string `json:"family"`
	// +required
	// +kubebuilder:validation:Enum=Ingress;Egress
	Stage string `json:"stage"`
	// DefaultAction is the action of the priority-1 catchall rule.
	// +required
	DefaultAction ACLAction `json:"defaultAction"`
	// +required
	// +kubebuilder:validation:MaxItems=2048
	// +listType=map
	// +listMapKey=name
	Rules []ACLRule `json:"rules"`
	// Interfaces the table is bound to.
	// +optional
	// +listType=set
	// +kubebuilder:validation:MaxItems=512
	// +kubebuilder:validation:items:MaxLength=32
	// +kubebuilder:validation:items:Pattern=`^(Ethernet(0|[1-9][0-9]*)|PortChannel(0|[1-9][0-9]{0,3}))$`
	Interfaces []string `json:"interfaces,omitempty"`
}

// SwitchConfigQoS declares classification maps and schedulers.
type SwitchConfigQoS struct {
	// +optional
	// +listType=map
	// +listMapKey=name
	// +kubebuilder:validation:MaxItems=64
	Maps []SwitchConfigQoSMap `json:"maps,omitempty"`
	// +optional
	// +listType=map
	// +listMapKey=name
	// +kubebuilder:validation:MaxItems=64
	Schedulers []SwitchConfigScheduler `json:"schedulers,omitempty"`
}

// SwitchConfigQoSMap is one classification or queue map.
// +kubebuilder:validation:XValidation:rule="self.entries.all(e, self.type == 'DSCPToTC' ? e.from <= 63 : (self.type == 'Dot1pToTC' ? e.from <= 7 : true))",message="DSCP inputs must be 0..63 and dot1p inputs 0..7"
// +kubebuilder:validation:XValidation:rule="self.type != 'TCToPriorityGroup' || self.entries.all(e, e.from <= 15 && e.to <= 7)",message="TC-to-PG schema ceilings are TC 15 and PG 7"
type SwitchConfigQoSMap struct {
	// +required
	Name QoSPolicyName `json:"name"`
	// +required
	// +kubebuilder:validation:Enum=DSCPToTC;Dot1pToTC;TCToQueue;TCToPriorityGroup
	Type string `json:"type"`
	// +required
	// +kubebuilder:validation:MinItems=1
	// +kubebuilder:validation:MaxItems=64
	// +listType=map
	// +listMapKey=from
	Entries []QoSMapEntry `json:"entries"`
}

// SwitchConfigScheduler configures scheduling and optional shaping. Rates and
// bursts are bytes or packets per second according to meterType.
// +kubebuilder:validation:XValidation:rule="self.algorithm == 'STRICT' ? !has(self.weight) : has(self.weight)",message="STRICT forbids weight; WRR and DWRR require weight"
// +kubebuilder:validation:XValidation:rule="!has(self.peakRate) || (has(self.committedRate) && self.peakRate >= self.committedRate)",message="peakRate requires committedRate and must be >= committedRate"
// +kubebuilder:validation:XValidation:rule="!has(self.committedBurst) || has(self.committedRate)",message="committedBurst requires committedRate"
// +kubebuilder:validation:XValidation:rule="!has(self.peakBurst) || has(self.peakRate)",message="peakBurst requires peakRate"
type SwitchConfigScheduler struct {
	// +required
	Name QoSPolicyName `json:"name"`
	// +required
	// +kubebuilder:validation:Enum=STRICT;WRR;DWRR
	Algorithm string `json:"algorithm"`
	// +optional
	// +kubebuilder:validation:Minimum=1
	// +kubebuilder:validation:Maximum=100
	Weight *uint32 `json:"weight,omitempty"`
	// +optional
	// +kubebuilder:validation:Enum=Bytes;Packets
	MeterType string `json:"meterType,omitempty"`
	// +optional
	// +kubebuilder:validation:Minimum=1
	// +kubebuilder:validation:Format=int64
	CommittedRate *int64 `json:"committedRate,omitempty"`
	// +optional
	// +kubebuilder:validation:Minimum=1
	// +kubebuilder:validation:Format=int64
	PeakRate *int64 `json:"peakRate,omitempty"`
	// +optional
	// +kubebuilder:validation:Minimum=1
	// +kubebuilder:validation:Format=int64
	CommittedBurst *int64 `json:"committedBurst,omitempty"`
	// +optional
	// +kubebuilder:validation:Minimum=1
	// +kubebuilder:validation:Format=int64
	PeakBurst *int64 `json:"peakBurst,omitempty"`
}

// SwitchConfigPortQoS binds maps and schedulers to one port.
type SwitchConfigPortQoS struct {
	// +optional
	DSCPToTC QoSPolicyName `json:"dscpToTC,omitempty"`
	// +optional
	Dot1pToTC QoSPolicyName `json:"dot1pToTC,omitempty"`
	// +optional
	TCToQueue QoSPolicyName `json:"tcToQueue,omitempty"`
	// +optional
	TCToPriorityGroup QoSPolicyName `json:"tcToPriorityGroup,omitempty"`
	// +optional
	// +kubebuilder:validation:MaxItems=16
	// +listType=map
	// +listMapKey=index
	Queues []QoSQueueBinding `json:"queues,omitempty"`
}

// SwitchConfigBuffers declares buffer pools and profiles.
type SwitchConfigBuffers struct {
	// +optional
	// +listType=map
	// +listMapKey=name
	// +kubebuilder:validation:MaxItems=16
	Pools []SwitchConfigBufferPool `json:"pools,omitempty"`
	// +optional
	// +listType=map
	// +listMapKey=name
	// +kubebuilder:validation:MaxItems=64
	Profiles []SwitchConfigBufferProfile `json:"profiles,omitempty"`
}

// SwitchConfigBufferPool is one buffer pool. Sizes are in bytes.
// +kubebuilder:validation:XValidation:rule="!has(self.xoff) || (self.type == 'ingress' && self.xoff <= self.size)",message="shared headroom requires ingress pool and cannot exceed size"
type SwitchConfigBufferPool struct {
	// +required
	Name BufferName `json:"name"`
	// +required
	// +kubebuilder:validation:Enum=ingress;egress
	Type string `json:"type"`
	// +required
	// +kubebuilder:validation:Enum=static;dynamic
	Mode string `json:"mode"`
	// +required
	// +kubebuilder:validation:Minimum=1
	// +kubebuilder:validation:Format=int64
	Size int64 `json:"size"`
	// Xoff is shared headroom.
	// +optional
	// +kubebuilder:validation:Minimum=0
	// +kubebuilder:validation:Format=int64
	Xoff *int64 `json:"xoff,omitempty"`
}

// SwitchConfigBufferProfile is one buffer profile. Sizes are in bytes.
// +kubebuilder:validation:XValidation:rule="has(self.dynamicThreshold) != has(self.staticThreshold)",message="exactly one threshold is required"
type SwitchConfigBufferProfile struct {
	// +required
	Name BufferName `json:"name"`
	// +required
	Pool BufferName `json:"pool"`
	// Size is reserved buffer, including an explicit zero.
	// +required
	// +kubebuilder:validation:Minimum=0
	// +kubebuilder:validation:Format=int64
	Size int64 `json:"size"`
	// +optional
	// +kubebuilder:validation:Minimum=-8
	// +kubebuilder:validation:Maximum=7
	DynamicThreshold *int32 `json:"dynamicThreshold,omitempty"`
	// +optional
	// +kubebuilder:validation:Minimum=0
	// +kubebuilder:validation:Format=int64
	StaticThreshold *int64 `json:"staticThreshold,omitempty"`
	// +optional
	// +kubebuilder:validation:Minimum=0
	// +kubebuilder:validation:Format=int64
	Xon *int64 `json:"xon,omitempty"`
	// +optional
	// +kubebuilder:validation:Minimum=0
	// +kubebuilder:validation:Format=int64
	Xoff *int64 `json:"xoff,omitempty"`
	// +optional
	// +kubebuilder:validation:Minimum=0
	// +kubebuilder:validation:Format=int64
	XonOffset *int64 `json:"xonOffset,omitempty"`
}

// SwitchConfigPortBuffers binds buffer profiles on one port.
type SwitchConfigPortBuffers struct {
	// PriorityGroups binds ingress profiles to priority groups.
	// +optional
	// +listType=map
	// +listMapKey=range
	// +kubebuilder:validation:MaxItems=8
	PriorityGroups []SwitchConfigPriorityGroupBuffer `json:"priorityGroups,omitempty"`
	// Queues binds egress profiles to queues.
	// +optional
	// +listType=map
	// +listMapKey=range
	// +kubebuilder:validation:MaxItems=16
	Queues []SwitchConfigQueueBuffer `json:"queues,omitempty"`
}

// SwitchConfigPriorityGroupBuffer binds a profile to a priority group range.
type SwitchConfigPriorityGroupBuffer struct {
	// Range is one index or an inclusive ascending range, e.g. 3-4.
	// +required
	// +kubebuilder:validation:MaxLength=3
	// +kubebuilder:validation:Pattern=`^[0-7](-[0-7])?$`
	// +kubebuilder:validation:XValidation:rule="!self.contains('-') || int(self.split('-')[0]) < int(self.split('-')[1])",message="range must be ascending"
	Range string `json:"range"`
	// +required
	Profile BufferName `json:"profile"`
}

// SwitchConfigQueueBuffer binds a profile to a queue range.
type SwitchConfigQueueBuffer struct {
	// Range is one index or an inclusive ascending range, e.g. 0-2.
	// +required
	// +kubebuilder:validation:MaxLength=7
	// +kubebuilder:validation:Pattern=`^(0|[1-9][0-9]{0,2})(-(0|[1-9][0-9]{0,2}))?$`
	// +kubebuilder:validation:XValidation:rule="self.split('-').all(n, int(n) <= 255)",message="queue schema ceiling is 255"
	// +kubebuilder:validation:XValidation:rule="!self.contains('-') || int(self.split('-')[0]) < int(self.split('-')[1])",message="range must be ascending"
	Range string `json:"range"`
	// +required
	Profile BufferName `json:"profile"`
}

// OwnershipTable is a table name in the driver's native key space, such as PORT.
// +kubebuilder:validation:MinLength=1
// +kubebuilder:validation:MaxLength=64
// +kubebuilder:validation:Pattern=`^[A-Z][A-Z0-9_]*$`
type OwnershipTable string

// OwnershipKey is a key within an ownership table, such as Ethernet0 or
// Vlan10|Ethernet0.
// +kubebuilder:validation:MinLength=1
// +kubebuilder:validation:MaxLength=256
// +kubebuilder:validation:Pattern=`^[^\s]+$`
type OwnershipKey string

// SwitchConfigOwnership lists the exceptions to implied ownership. Tables and
// keys are in the driver's native key space because they also name foreign
// configuration that the model does not describe.
type SwitchConfigOwnership struct {
	// Observed tables and keys are reported, never changed.
	// +optional
	// +listType=map
	// +listMapKey=table
	// +kubebuilder:validation:MaxItems=128
	Observed []SwitchConfigObservedTable `json:"observed,omitempty"`
	// Shared keys are owned only in the listed fields; all other fields of the
	// key are foreign.
	// +optional
	// +listType=map
	// +listMapKey=table
	// +listMapKey=key
	// +kubebuilder:validation:MaxItems=4096
	Shared []SwitchConfigSharedKey `json:"shared,omitempty"`
}

// SwitchConfigObservedTable marks a whole table, or some of its keys, observed.
type SwitchConfigObservedTable struct {
	// +required
	Table OwnershipTable `json:"table"`
	// Keys limits the observation to these keys. Empty means the whole table.
	// +optional
	// +listType=set
	// +kubebuilder:validation:MaxItems=4096
	Keys []OwnershipKey `json:"keys,omitempty"`
}

// SwitchConfigSharedKey lists the owned fields of a key shared with foreign
// configuration.
type SwitchConfigSharedKey struct {
	// +required
	Table OwnershipTable `json:"table"`
	// +required
	Key OwnershipKey `json:"key"`
	// Fields are the owned fields, such as mtu.
	// +required
	// +listType=set
	// +kubebuilder:validation:MinItems=1
	// +kubebuilder:validation:MaxItems=64
	// +kubebuilder:validation:items:MaxLength=64
	// +kubebuilder:validation:items:Pattern=`^[A-Za-z0-9_.@-]+$`
	Fields []string `json:"fields"`
}

// SwitchConfigDriverStatus describes the driver that applies the config.
type SwitchConfigDriverStatus struct {
	// Name is the driver name, such as sonic-community.
	// +optional
	Name string `json:"name,omitempty"`
	// Version is the driver version.
	// +optional
	Version string `json:"version,omitempty"`
	// Capabilities lists the driver's capabilities, such as evpn-l2vni.
	// +optional
	// +listType=set
	Capabilities []string `json:"capabilities,omitempty"`
}

// SwitchConfigStatus is written by the switch. It carries generations,
// conditions and slow-changing facts only; counters are exported as metrics
// and the heartbeat is the switch's Lease.
type SwitchConfigStatus struct {
	// AppliedGeneration is the last generation that was applied, verified,
	// confirmed and persisted. The switch has converged when it equals
	// metadata.generation.
	// +optional
	AppliedGeneration int64 `json:"appliedGeneration,omitempty"`
	// AttemptedGeneration is the generation the switch is applying or last
	// tried to apply. Writing it over a fresh connection confirms the apply.
	// The manager's push delivery (--deliver-switchconfig) raises it to N
	// only immediately before its first call for N that can change the
	// switch (ApplySwitchConfig), after the agent answered a read-only call
	// on the same connection, and persists it before that call goes out; it
	// also raises it when it finds N applied without a send. It never lowers
	// it. So attemptedGeneration >= N if and only if such a call for N may
	// have been issued (or N is applied): a round that provably sent nothing
	// (no connection, the agent did not answer the read-only call, the Switch
	// could not be read, the switch is blocked as not transactional) leaves
	// it unchanged, while a call the agent refused (it runs as switchlet, or
	// does not serve ApplySwitchConfig) or whose outcome is unknown counts.
	// +optional
	AttemptedGeneration int64 `json:"attemptedGeneration,omitempty"`
	// OwnershipAcceptedGeneration is the last generation whose ownership
	// claims the switch's agent accepted in a push delivery with
	// --switchconfig-ownership: it answered the delivery without a
	// generation error and did not report its ownership record lost. Only a
	// resend of the claims of a generation recorded here, after a manager
	// restart, may fail without an answer and leave the generation reported
	// applied.
	// +optional
	OwnershipAcceptedGeneration int64 `json:"ownershipAcceptedGeneration,omitempty"`
	// FailedGeneration is the last generation that was rolled back or crashed
	// the switch twice. It is not retried until the generation changes.
	// +optional
	FailedGeneration int64 `json:"failedGeneration,omitempty"`
	// SupportedSchemaVersions lists the spec.schemaVersion values the switch
	// can apply.
	// +optional
	// +listType=set
	SupportedSchemaVersions []int32 `json:"supportedSchemaVersions,omitempty"`
	// Driver describes the driver and its capabilities.
	// +optional
	Driver *SwitchConfigDriverStatus `json:"driver,omitempty"`
	// Conditions are Configured, Running and Persisted, each for
	// attemptedGeneration.
	// +optional
	// +listType=map
	// +listMapKey=type
	Conditions []metav1.Condition `json:"conditions,omitempty"`
}

// +kubebuilder:object:root=true
// +kubebuilder:subresource:status
// +kubebuilder:resource:scope=Namespaced,shortName=swcfg
// +kubebuilder:printcolumn:name="Generation",type=integer,JSONPath=`.metadata.generation`
// +kubebuilder:printcolumn:name="Applied",type=integer,JSONPath=`.status.appliedGeneration`
// +kubebuilder:printcolumn:name="Configured",type=string,JSONPath=`.status.conditions[?(@.type=="Configured")].status`
// +kubebuilder:printcolumn:name="Running",type=string,JSONPath=`.status.conditions[?(@.type=="Running")].status`
// +kubebuilder:printcolumn:name="Persisted",type=string,JSONPath=`.status.conditions[?(@.type=="Persisted")].status`
// +kubebuilder:printcolumn:name="Attempted",type=integer,JSONPath=`.status.attemptedGeneration`,priority=1
// +kubebuilder:printcolumn:name="Failed",type=integer,JSONPath=`.status.failedGeneration`,priority=1
// +kubebuilder:printcolumn:name="Schema",type=integer,JSONPath=`.spec.schemaVersion`,priority=1
// +kubebuilder:printcolumn:name="Reason",type=string,JSONPath=`.status.conditions[?(@.type=="Configured")].reason`,priority=1
// +kubebuilder:printcolumn:name="Age",type=date,JSONPath=`.metadata.creationTimestamp`

// SwitchConfig is the compiled configuration of one switch. There is one per
// switch, named after the switch, in the sonic-switches namespace. It is
// written by the compiler only; metadata.generation is its version.
type SwitchConfig struct {
	metav1.TypeMeta `json:",inline"`

	// metadata is a standard object metadata
	// +optional
	metav1.ObjectMeta `json:"metadata,omitempty,omitzero"`

	// spec is the desired configuration of the switch.
	// +required
	Spec SwitchConfigSpec `json:"spec"`

	// status is reported by the switch.
	// +optional
	Status SwitchConfigStatus `json:"status,omitempty,omitzero"`
}

// +kubebuilder:object:root=true

// SwitchConfigList contains a list of SwitchConfig.
type SwitchConfigList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`
	Items           []SwitchConfig `json:"items"`
}

func init() {
	SchemeBuilder.Register(func(s *runtime.Scheme) error {
		s.AddKnownTypes(GroupVersion, &SwitchConfig{}, &SwitchConfigList{})
		return nil
	})
}
